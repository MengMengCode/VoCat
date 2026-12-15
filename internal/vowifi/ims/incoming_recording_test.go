package ims

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func TestIncomingWAVKeepsRTPTimelineAcrossWrap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	local := net.IPv4(127, 0, 0, 1)
	remote, err := net.ListenUDP("udp4", &net.UDPAddr{IP: local})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	media, err := newRTPMedia(local)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	audio := &incomingAudio{first: make(chan struct{}), full: make(chan struct{})}
	offer := fmt.Sprintf("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio %d RTP/AVP 8\r\n", remote.LocalAddr().(*net.UDPAddr).Port)
	if err := media.configureRecordingRemote([]byte(offer), audio); err != nil {
		t.Fatal(err)
	}

	for _, frame := range []struct {
		sequence  uint16
		timestamp uint32
		data      []byte
	}{
		{0xffff, 0xfffffffe, []byte{0xd5, 0x55}},
		{1, 3, []byte{0x55, 0xd5}},
	} {
		packet := make([]byte, 12+len(frame.data))
		packet[0], packet[1] = 0x80, 8
		binary.BigEndian.PutUint16(packet[2:], frame.sequence)
		binary.BigEndian.PutUint32(packet[4:], frame.timestamp)
		binary.BigEndian.PutUint32(packet[8:], 1)
		copy(packet[12:], frame.data)
		if _, err := remote.WriteToUDP(packet, media.conn.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
		if _, err := media.ReadPCM(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Last sample before RTP timestamp wrap is at 0xffffffff. The next
	// packet starts at 3 and must preserve three missing samples.
	file := audio.encoded()
	want := []byte{8, 0, 0xf8, 0xff, 0, 0, 0, 0, 0, 0, 0xf8, 0xff, 8, 0}
	if len(file) != 44+len(want) || !bytes.Equal(file[44:], want) {
		t.Fatalf("WAV %x does not contain the expected missing samples %x", file, want)
	}
	if size := binary.LittleEndian.Uint32(file[40:]); size != uint32(len(want)) {
		t.Fatalf("WAV header reports %d data bytes, want %d", size, len(want))
	}
}

func TestIncomingAMRRecordsMissingBlocksAndRejectsLatePackets(t *testing.T) {
	for _, codec := range []string{"AMR", "AMR-WB"} {
		t.Run(codec, func(t *testing.T) {
			format := recordingFormat{codec: codec}
			audio := &incomingAudio{format: format, first: make(chan struct{}), full: make(chan struct{})}
			frameSamples := format.samplesPerAMRFrame()
			sid := []byte{0x44, 0xab, 0xcd, 0xef, 1, 2}
			header := incomingAMRHeader
			if codec == "AMR-WB" {
				sid[0], header = 0x4c, incomingAMRWBHeader
			}
			const source = 77
			audio.appendRTP(source, 38, 100, frameSamples, sid)
			// Two 20 ms blocks are absent although RTP packet sequence
			// numbers are contiguous, as can happen during DTX.
			audio.appendRTP(source, 39, 100+uint32(3*frameSamples), frameSamples, sid)
			audio.appendRTP(source, 39, 100+uint32(3*frameSamples), frameSamples, sid)
			audio.appendRTP(source, 40, 100+uint32(frameSamples), frameSamples, sid)
			want := append(append(append([]byte(header), sid...), 0x78, 0x78), sid...)
			if got := audio.encoded(); !bytes.Equal(got, want) {
				t.Fatalf("AMR storage: got %x, want %x", got, want)
			}
		})
	}
}

func TestIncomingRecordingEnforcesGapAndDurationLimits(t *testing.T) {
	format := recordingFormat{codec: "AMR-WB"}
	audio := &incomingAudio{format: format, first: make(chan struct{}), full: make(chan struct{})}
	frameSamples := format.samplesPerAMRFrame()
	sampleLimit := format.sampleRate() * int(incomingRecordingLimit/time.Second)
	gapLimit := format.sampleRate() * int(incomingRecordingGapLimit/time.Second)
	data := []byte{0x4c, 1, 2, 3, 4, 5}
	audio.appendRTP(4, 1, 1000, frameSamples, data)
	audio.appendRTP(4, 2, 100000000, frameSamples, data)
	if audio.samples != gapLimit+2*frameSamples {
		t.Fatalf("large timestamp gap produced %d samples, want %d", audio.samples, gapLimit+2*frameSamples)
	}
	// Already near the total limit, a future packet must fit before silence.
	audio.samples = sampleLimit - 2*frameSamples
	audio.appendRTP(4, 3, 100000000+uint32(4*frameSamples), frameSamples, data)
	if audio.samples != sampleLimit || !bytes.HasSuffix(audio.data, append([]byte{0x78}, data...)) {
		t.Fatalf("at limit: samples=%d, data=%x", audio.samples, audio.data)
	}
	select {
	case <-audio.full:
	default:
		t.Fatal("recording did not stop at its sample limit")
	}
}

func TestIncomingRecordingRejectsEveryAMRInterleavingDeclaration(t *testing.T) {
	for _, format := range []string{"interleaving", "interleaving=0", "interleaving=1"} {
		if _, ok := parseRecordingAMRFormat("AMR", "octet-align=1;"+format); ok {
			t.Errorf("unsupported AMR packet layout accepted: %s", format)
		}
	}
	if _, ok := parseRecordingAMRFormat("AMR", "octet-align=1;crc=0;robust-sorting=0"); !ok {
		t.Fatal("plain octet-aligned AMR was rejected")
	}
	media := &rtpMedia{}
	offer := []byte("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 4000 RTP/AVP 97\r\na=rtpmap:97 AMR/8000\r\na=fmtp:97 octet-align=1;interleaving=0\r\n")
	for _, candidate := range [][]byte{
		offer,
		bytes.Replace(offer, []byte("a=fmtp:97 "), []byte("a=fmtp:97\t"), 1),
		append(bytes.Clone(offer), []byte("a=fmtp:97 octet-align=1\r\n")...),
	} {
		if err := media.configureRecordingRemote(candidate, &incomingAudio{}); !errors.Is(err, errIncomingMediaUnsupported) {
			t.Fatalf("interleaving was not rejected: %v", err)
		}
	}
	offer = bytes.Replace(offer, []byte("RTP/AVP 97"), []byte("RTP/AVP 97 8"), 1)
	if err := media.configureRecordingRemote(offer, &incomingAudio{}); err != nil || media.Codec() != "PCMA" {
		t.Fatalf("G.711 fallback failed: codec=%q, err=%v", media.Codec(), err)
	}
}
