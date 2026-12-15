package ims

import (
	"bytes"
	"context"
	"math"
	"net"
	"strings"
	"testing"
	"time"
)

type incomingTestRegistrar struct {
	local   *net.UDPAddr
	deliver func(*net.UDPAddr, []byte) bool
}

func (r *incomingTestRegistrar) RegisterIncomingRTP(local *net.UDPAddr, deliver func(*net.UDPAddr, []byte) bool) (func(), bool) {
	r.local, r.deliver = local, deliver
	return func() { r.deliver = nil }, true
}

func TestIncomingTunnelRecordingUsesBoundPortAndAuthenticatedPeer(t *testing.T) {
	media, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	audio := &incomingAudio{first: make(chan struct{}), full: make(chan struct{})}
	if err := media.configureRecordingRemote([]byte("v=0\r\nc=IN IP4 192.0.2.1\r\nm=audio 4500 RTP/AVP 8\r\n"), audio); err != nil {
		t.Fatal(err)
	}
	tunnel := &incomingTestRegistrar{}
	if !media.attachIncomingRTP(tunnel) || tunnel.local.String() != media.conn.LocalAddr().String() {
		t.Fatal("recorder did not subscribe to its reserved local address")
	}
	source := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 4600}
	packet := []byte{0x80, 8, 0, 1, 0, 0, 0, 1, 0, 0, 0, 2, 0xd5, 0x55}
	if media.receivePacket(source, packet, false) || tunnel.deliver(source, packet[:10]) {
		t.Fatal("accepted unauthenticated source or short RTP packet")
	}
	if !tunnel.deliver(source, packet) {
		t.Fatal("did not accept authenticated RTP from the media server")
	}
	source.IP = net.IPv4(192, 0, 2, 3)
	packet[3], packet[7] = 2, 3
	if tunnel.deliver(source, packet) || media.remote.String() != "192.0.2.1:4500" {
		t.Fatal("unexpected source switch or change to peer destination")
	}
	if err := media.Close(); err != nil || tunnel.deliver != nil {
		t.Fatal("receiver not released")
	}
	if file := audio.encoded(); len(file) != 48 || !bytes.Equal(file[44:], []byte{8, 0, 0xf8, 0xff}) {
		t.Fatal("unexpected captured audio")
	}
}

func TestRTPMediaCarriesPCMOverPCMA(t *testing.T) {
	left, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer left.Close()
	right, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer right.Close()
	if err := left.configureRemote(right.offerSDP(net.IPv4(127, 0, 0, 1))); err != nil {
		t.Fatal(err)
	}
	if err := right.configureRemote(left.answerSDP(net.IPv4(127, 0, 0, 1))); err != nil {
		t.Fatal(err)
	}
	want := make([]int16, rtpPacketSamples)
	for index := range want {
		want[index] = int16(9000 * math.Sin(float64(index)*2*math.Pi/40))
	}
	if err := left.WritePCM(want); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := right.ReadPCM(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("received %d samples, want %d", len(got), len(want))
	}
	for index := range got {
		if difference := math.Abs(float64(got[index]) - float64(want[index])); difference > 700 {
			t.Fatalf("sample %d difference %.0f exceeds G.711 tolerance", index, difference)
		}
	}
}

func TestParseAudioSDPRejectsMissingEndpoint(t *testing.T) {
	if _, _, _, _, err := parseAudioSDP([]byte("v=0\r\nm=audio 0 RTP/AVP 8\r\n")); err == nil {
		t.Fatal("expected unusable SDP error")
	}
}

func TestManualCallNegotiatesOnlySupportedG711(t *testing.T) {
	local := net.IPv4(127, 0, 0, 1)
	media, err := newRTPMedia(local)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()

	_, _, formats, mappings, err := parseAudioSDP(media.offerSDP(local))
	if err != nil || strings.Join(formats, " ") != "8 0" || len(mappings) != 2 {
		t.Fatalf("unexpected manual media offer: formats=%v, mappings=%v, err=%v", formats, mappings, err)
	}

	for _, tc := range []struct {
		name string
		sdp  string
		want string
	}{
		{name: "AMR preferred but G.711 offered", sdp: "104 8\r\na=rtpmap:104 AMR-WB/16000\r\n", want: "PCMA"},
		{name: "dynamic mono G.711", sdp: "103\r\na=rtpmap:103 PCMU/8000/1\r\n", want: "PCMU"},
		{name: "AMR only", sdp: "104\r\na=rtpmap:104 AMR-WB/16000\r\n"},
		{name: "EVS only", sdp: "96\r\na=rtpmap:96 EVS/16000\r\n"},
		{name: "unmapped dynamic payload", sdp: "104\r\n"},
		{name: "unsupported G.711 rate", sdp: "104\r\na=rtpmap:104 PCMU/16000\r\n"},
		{name: "stereo G.711", sdp: "104\r\na=rtpmap:104 PCMA/8000/2\r\n"},
		{name: "DTMF only", sdp: "100\r\na=rtpmap:100 telephone-event/8000\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offer := []byte("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 4000 RTP/AVP " + tc.sdp)
			err := media.configureRemote(offer)
			if tc.want == "" {
				if err == nil {
					t.Fatal("unsupported audio was negotiated")
				}
				return
			}
			if err != nil || media.Codec() != tc.want {
				t.Fatalf("negotiation: codec=%q, err=%v, want %s", media.Codec(), err, tc.want)
			}
		})
	}
}
