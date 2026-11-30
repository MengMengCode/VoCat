package ims

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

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


func TestRTPMediaPrefersG711AndSendsRFC4733DTMF(t *testing.T) {
	local, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatalf("newRTPMedia: %v", err)
	}
	defer local.Close()

	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer peer.Close()

	remoteSDP := fmt.Sprintf(
		"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n"+
			"m=audio %d RTP/AVP 104 0 101\r\n"+
			"a=rtpmap:104 AMR-WB/16000\r\n"+
			"a=rtpmap:0 PCMU/8000\r\n"+
			"a=rtpmap:101 telephone-event/8000\r\n",
		peer.LocalAddr().(*net.UDPAddr).Port,
	)
	if err := local.configureRemote([]byte(remoteSDP)); err != nil {
		t.Fatalf("configureRemote: %v", err)
	}
	if local.Codec() != "PCMU" {
		t.Fatalf("Codec() = %q, want PCMU", local.Codec())
	}
	answer := string(local.answerSDP(net.IPv4(127, 0, 0, 1)))
	if !strings.Contains(answer, "a=rtpmap:101 telephone-event/8000") {
		t.Fatalf("answerSDP missing telephone-event: %s", answer)
	}
	if err := local.SendDTMF('#'); err != nil {
		t.Fatalf("SendDTMF: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	n, _, err := peer.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("ReadFromUDP: %v", err)
	}
	if n != 16 || buf[1] != (0x80|101) || buf[12] != 11 {
		t.Fatalf("unexpected first DTMF packet: len=%d pt=0x%x event=%d", n, buf[1], buf[12])
	}
}

func TestRTPMediaDTMFRejectsUnnegotiatedTelephoneEvent(t *testing.T) {
	local, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatalf("newRTPMedia: %v", err)
	}
	defer local.Close()
	remoteSDP := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio 40000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n"
	if err := local.configureRemote([]byte(remoteSDP)); err != nil {
		t.Fatalf("configureRemote: %v", err)
	}
	if err := local.SendDTMF('1'); !errors.Is(err, ErrDTMFUnsupported) {
		t.Fatalf("SendDTMF error = %v, want ErrDTMFUnsupported", err)
	}
}

func TestRTPMediaDTMFAdvancesTimestampAcrossInterDigitSilence(t *testing.T) {
	local, err := newRTPMedia(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatalf("newRTPMedia: %v", err)
	}
	defer local.Close()
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer peer.Close()
	remoteSDP := fmt.Sprintf(
		"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n"+
			"m=audio %d RTP/AVP 0 101\r\na=rtpmap:0 PCMU/8000\r\na=rtpmap:101 telephone-event/8000\r\n",
		peer.LocalAddr().(*net.UDPAddr).Port,
	)
	if err := local.configureRemote([]byte(remoteSDP)); err != nil {
		t.Fatalf("configureRemote: %v", err)
	}
	if err := local.SendDTMF('1'); err != nil {
		t.Fatalf("first SendDTMF: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := local.SendDTMF('1'); err != nil {
		t.Fatalf("second SendDTMF: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	var ts1, ts2 uint32
	for i := range 12 {
		n, _, err := peer.ReadFromUDP(buf)
		if err != nil || n != 16 {
			t.Fatalf("packet %d: n=%d err=%v", i, n, err)
		}
		if i == 0 {
			ts1 = binary.BigEndian.Uint32(buf[4:8])
		}
		if i == 6 {
			ts2 = binary.BigEndian.Uint32(buf[4:8])
		}
	}
	if delta := ts2 - ts1; delta <= 640+160 {
		t.Fatalf("second DTMF timestamp delta = %d, want > %d (including inter-digit silence)", delta, 640+160)
	}
}
