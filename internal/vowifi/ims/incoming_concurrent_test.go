package ims

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

type recordingTestTunnel struct {
	evidenceTunnel
	incomingTestRegistrar
}

// Use identical SIP and RTP identifiers on two subscriptions, even the same
// remote address. Only the receiving session and its media port distinguish them.
func TestConcurrentIncomingRecordingsAreSessionScoped(t *testing.T) {
	t.Run("udp", func(t *testing.T) { testConcurrentIncomingRecordings(t, false) })
	t.Run("userspace", func(t *testing.T) { testConcurrentIncomingRecordings(t, true) })
}

func testConcurrentIncomingRecordings(t *testing.T, userspace bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	remote, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	source := remote.LocalAddr().(*net.UDPAddr)
	// The sending port can differ from SDP, for instance behind NAT.
	offeredPort := source.Port%65535 + 1
	offer := fmt.Sprintf("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio %d RTP/AVP 8\r\n", offeredPort)
	const callID = "shared-call"
	type leg struct {
		session   *Session
		responses <-chan *sipResponse
		request   func(*sipRequest)
		tunnel    recordingTestTunnel
		local     *net.UDPAddr
		to        string
		results   chan IncomingCallResult
	}
	a, b := &leg{results: make(chan IncomingCallResult, 2)}, &leg{results: make(chan IncomingCallResult, 2)}
	devices := map[string]*leg{"device-a": a, "device-b": b}
	started := make(chan ReceivedCall, 2)
	release := make(chan struct{})
	provider := &Provider{config: Config{IncomingCallPolicy: func(_ context.Context, call ReceivedCall) IncomingCallDecision {
		select {
		case started <- call:
		case <-ctx.Done():
			return IncomingCallDecision{}
		}
		select {
		case <-release:
		case <-ctx.Done():
			return IncomingCallDecision{}
		}
		return IncomingCallDecision{Action: IncomingCallAnswerAndRecord, Finish: func(_ context.Context, r IncomingCallResult) {
			devices[call.DeviceID].results <- r
		}}
	}}}
	for id, l := range devices {
		l.session, l.responses, l.request = newIncomingTestSession(t, nil)
		l.session.provider = provider
		l.session.request.DeviceID = id
		l.session.request.Identity.ICCID = "sim-" + id
		if userspace {
			l.tunnel.evidence.Established = true
			l.tunnel.evidence.DataplaneMode = "userspace"
			l.session.request.Tunnel = &l.tunnel
		}
		l.request(testIncomingRequest("INVITE", callID, "initial", "<sip:subscriber@example.test>", 3, offer))
		waitIncomingResponse(t, l.responses, "INVITE", 180)
	}
	// Both policies must be able to run before either one returns.
	seen := map[string]bool{}
	for range devices {
		select {
		case call := <-started:
			if devices[call.DeviceID] == nil || seen[call.DeviceID] || call.ICCID != "sim-"+call.DeviceID || call.CallID != callID {
				t.Fatalf("misrouted incoming call: %+v", call)
			}
			seen[call.DeviceID] = true
		case <-ctx.Done():
			t.Fatal("one policy blocked the other session")
		}
	}
	close(release)
	for _, l := range devices {
		answer := waitIncomingResponse(t, l.responses, "INVITE", 200)
		ip, port, _, _, err := parseAudioSDP(answer.Body)
		if err != nil {
			t.Fatal(err)
		}
		l.local = &net.UDPAddr{IP: ip, Port: port}
		l.to = answer.value("To")
		l.request(testIncomingRequest("ACK", callID, "ack", l.to, 3, ""))
		if userspace && (l.tunnel.deliver == nil || l.tunnel.local.String() != l.local.String()) {
			t.Fatal("tunnel receiver does not match the SDP endpoint")
		}
	}
	if a.local.Port == b.local.Port || a.to == b.to {
		t.Fatal("sessions shared an RTP port or dialog tag")
	}
	send := func(l *leg, seq, sample byte) {
		t.Helper()
		media, err := l.session.CallMedia(ctx, callID)
		if err != nil {
			t.Fatal(err)
		}
		pkt := []byte{0x80, 8, 0, seq, 0, 0, 0, seq, 0, 0, 0, 1, sample}
		if userspace {
			if l.tunnel.deliver == nil || !l.tunnel.deliver(source, pkt) {
				t.Fatal("tunnel lost an active receiver")
			}
		} else if _, err = remote.WriteToUDP(pkt, l.local); err != nil {
			t.Fatal(err)
		}
		if _, err = media.ReadPCM(ctx); err != nil {
			t.Fatal(err)
		}
	}
	send(a, 1, 0xd5)
	send(b, 1, 0x55)
	// A's BYE cannot end B, even with the same Call-ID and peer tag.
	bye := testIncomingRequest("BYE", callID, "bye", a.to, 4, "")
	b.request(bye)
	waitIncomingResponse(t, b.responses, "BYE", 481)
	finish := func(l *leg, request *sipRequest, want []byte) {
		t.Helper()
		l.request(request)
		waitIncomingResponse(t, l.responses, "BYE", 200)
		audio := waitIncomingResult(t, l.results, IncomingCallRecorded)
		if len(audio) != 44+len(want) || !bytes.Equal(audio[44:], want) {
			t.Fatalf("unexpected recording %x, want only PCM %x", audio, want)
		}
		if l.tunnel.deliver != nil {
			t.Fatal("ended call still receives tunnel audio")
		}
	}
	finish(a, bye, []byte{8, 0})
	send(b, 2, 0x55)
	finish(b, testIncomingRequest("BYE", callID, "bye", b.to, 4, ""), []byte{0xf8, 0xff, 0xf8, 0xff})
}
