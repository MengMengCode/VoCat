package ims

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vocat/internal/vowifi"
)

func newIncomingTestSession(t *testing.T, policy func(context.Context, ReceivedCall) IncomingCallDecision) (*Session, <-chan *sipResponse, func(*sipRequest)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	connection, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	session := &Session{
		provider: &Provider{config: Config{IncomingCallPolicy: policy}},
		conn:     connection, transport: "udp", fromTag: "local-tag", refreshContext: ctx,
		identity: identitySet{user: "subscriber"}, request: vowifi.IMSRequest{
			DeviceID: "reader",
			Identity: vowifi.SIMIdentity{ICCID: "test-iccid"},
		},
	}
	t.Cleanup(func() {
		cancel()
		_ = connection.Close()
		session.callMu.Lock()
		defer session.callMu.Unlock()
		for _, call := range session.calls {
			if call.media != nil {
				_ = call.media.Close()
			}
		}
	})
	responses := make(chan *sipResponse, 16)
	return session, responses, func(request *sipRequest) {
		t.Helper()
		if !session.handleCallRequest(request, func(wire []byte) error {
			packet, err := parseSIPPacket(wire)
			if err != nil {
				return err
			}
			select {
			case responses <- packet.Response:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}) {
			t.Fatalf("unexpected unhandled %s", request.Method)
		}
	}
}

func testIncomingRequest(method, callID, branch, to string, cseq int, sdp string) *sipRequest {
	headers := map[string][]string{
		"via":     {"SIP/2.0/UDP 127.0.0.1:5060;branch=" + branch},
		"from":    {"<tel:+447700900001>;tag=caller-tag"},
		"to":      {to},
		"call-id": {callID},
		"cseq":    {fmt.Sprintf("%d %s", cseq, method)},
		"contact": {"<sip:peer@127.0.0.1>"},
	}
	if sdp != "" {
		headers["content-type"] = []string{"application/sdp"}
	}
	return &sipRequest{Method: method, URI: "sip:subscriber@example.test", Headers: headers, Body: []byte(sdp)}
}

func waitIncomingResponse(t *testing.T, responses <-chan *sipResponse, method string, code int) *sipResponse {
	t.Helper()
	select {
	case response := <-responses:
		_, actualMethod, _ := cseqNumber(response.value("CSeq"))
		if response.StatusCode != code || actualMethod != method {
			t.Fatalf("got %s %d, want %s %d", actualMethod, response.StatusCode, method, code)
		}
		return response
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s %d", method, code)
		return nil
	}
}

func waitIncomingResult(t *testing.T, results <-chan IncomingCallResult, want IncomingCallStatus) []byte {
	t.Helper()
	select {
	case result := <-results:
		if result.Status != want {
			t.Fatalf("incoming result = %s, want %s", result.Status, want)
		}
		return result.Audio
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", want)
		return nil
	}
}

func TestIncomingCallPrunesExpiredDialogsWithoutPolling(t *testing.T) {
	session, responses, request := newIncomingTestSession(t, nil)
	past := time.Now().Add(-2 * terminalCallRetention)
	session.calls = map[string]*imsCall{"old": {public: vowifi.Call{EndedAt: &past}}}
	request(testIncomingRequest("INVITE", "new", "first", "<sip:subscriber@example.test>", 1, ""))
	waitIncomingResponse(t, responses, "INVITE", 180)
	if len(session.calls) != 1 || session.calls["old"] != nil {
		t.Fatal("expired dialog retained without a live call list reader")
	}
}

func TestIncomingPolicyStartsEvenWhenRingingResponseStalls(t *testing.T) {
	seen := make(chan ReceivedCall, 1)
	session, _, _ := newIncomingTestSession(t, func(_ context.Context, call ReceivedCall) IncomingCallDecision {
		seen <- call
		return IncomingCallDecision{}
	})
	request := testIncomingRequest("INVITE", "slow", "via", "<sip:subscriber@example.test>", 1, "")
	session.dispatchPacket(sipPacket{Request: request}, func([]byte) error {
		select {
		case call := <-seen:
			if call.CallID != "slow" {
				t.Fatal("wrong call was persisted")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("incoming call was not reported until after network write")
		}
		return net.ErrClosed
	})
	if session.Calls()[0].State != "failed" {
		t.Fatal("broken connection must not leave an actionable call")
	}
}

func TestSIPOptionsAdvertisesVoiceWithoutCreatingCall(t *testing.T) {
	session, _, _ := newIncomingTestSession(t, nil)
	request := testIncomingRequest("OPTIONS", "probe", "via", "<sip:subscriber@example.test>", 1, "")
	var reply []byte
	session.dispatchPacket(sipPacket{Request: request}, func(response []byte) error {
		reply = response
		return nil
	})
	response, err := parseSIPResponse(reply)
	if err != nil || response.StatusCode != 200 || !strings.Contains(response.value("Allow"), "INVITE") ||
		!strings.Contains(response.value("Contact"), ";audio") || !strings.Contains(response.value("Accept"), "application/sdp") {
		t.Fatalf("missing incoming voice capabilities: %s, %v", reply, err)
	}
	if len(session.Calls()) > 0 {
		t.Fatal("OPTIONS probe was treated as an incoming call")
	}
}

func TestIncomingCallPolicyRejectMatchesOnlyInitialTransaction(t *testing.T) {
	results := make(chan IncomingCallResult, 1)
	var checked atomic.Int32
	session, responses, request := newIncomingTestSession(t, func(_ context.Context, call ReceivedCall) IncomingCallDecision {
		if call.ICCID != "test-iccid" || call.DeviceID != "reader" {
			t.Errorf("unexpected call identity: %+v", call)
		}
		checked.Add(1)
		return IncomingCallDecision{Action: IncomingCallReject, Finish: func(_ context.Context, result IncomingCallResult) {
			results <- result
		}}
	})
	const to = "<sip:subscriber@example.test>"
	invite := testIncomingRequest("INVITE", "reject", "initial", to, 3, "")
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	final := waitIncomingResponse(t, responses, "INVITE", 486)
	waitIncomingResult(t, results, IncomingCallRejected)
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 486)
	request(testIncomingRequest("CANCEL", "reject", "wrong", to, 3, ""))
	waitIncomingResponse(t, responses, "CANCEL", 481)
	request(testIncomingRequest("CANCEL", "reject", "initial", to, 3, ""))
	waitIncomingResponse(t, responses, "CANCEL", 200)
	request(testIncomingRequest("ACK", "reject", "initial", final.value("To"), 3, ""))
	if checked.Load() != 1 || session.Calls()[0].State != "ended" {
		t.Fatalf("retransmission re-ran the policy or reopened the call")
	}
}

func TestIncomingCallPolicyCancelWhileDeciding(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	results := make(chan IncomingCallResult, 1)
	session, responses, request := newIncomingTestSession(t, func(ctx context.Context, _ ReceivedCall) IncomingCallDecision {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return IncomingCallDecision{Action: IncomingCallAnswerAndRecord, Finish: func(_ context.Context, result IncomingCallResult) {
			results <- result
		}}
	})
	const to = "<sip:subscriber@example.test>"
	invite := testIncomingRequest("INVITE", "cancel", "initial", to, 3, "")
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("policy did not start")
	}
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	request(testIncomingRequest("CANCEL", "cancel", "initial", to, 3, ""))
	waitIncomingResponse(t, responses, "CANCEL", 200)
	final := waitIncomingResponse(t, responses, "INVITE", 487)
	request(testIncomingRequest("ACK", "cancel", "initial", final.value("To"), 3, ""))
	close(release)
	waitIncomingResult(t, results, IncomingCallCanceled)
	if session.Calls()[0].State != "ended" {
		t.Fatal("canceled call did not end")
	}
}

func TestIncomingCallPolicyUnsupportedOfferLeavesCallRinging(t *testing.T) {
	results := make(chan IncomingCallResult, 1)
	session, responses, request := newIncomingTestSession(t, func(context.Context, ReceivedCall) IncomingCallDecision {
		return IncomingCallDecision{Action: IncomingCallAnswerAndRecord, Finish: func(_ context.Context, result IncomingCallResult) {
			results <- result
		}}
	})
	const to = "<sip:subscriber@example.test>"
	invite := testIncomingRequest("INVITE", "unsupported", "initial", to, 3,
		"v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 5000 RTP/AVP 96\r\na=rtpmap:96 AMR/8000\r\na=fmtp:96 octet-align=1;crc=1\r\n")
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	waitIncomingResult(t, results, IncomingCallUnsupported)
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	if session.Calls()[0].State != "ringing" {
		t.Fatal("unsupported offer must remain available for manual handling")
	}
}

func TestIncomingCallPolicyIgnoresAndAcknowledgesReliableRinging(t *testing.T) {
	seen := make(chan struct{}, 1)
	session, responses, request := newIncomingTestSession(t, func(context.Context, ReceivedCall) IncomingCallDecision {
		seen <- struct{}{}
		return IncomingCallDecision{Action: IncomingCallIgnore}
	})
	const to = "<sip:subscriber@example.test>"
	invite := testIncomingRequest("INVITE", "ring", "initial", to, 3, "")
	invite.Headers["require"] = []string{"100rel"}
	request(invite)
	ringing := waitIncomingResponse(t, responses, "INVITE", 180)
	if ringing.value("RSeq") == "" || ringing.value("Require") != "100rel" {
		t.Fatalf("180 did not support the required provisional acknowledgment: %+v", ringing.Headers)
	}
	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		t.Fatal("ignore policy was not called")
	}
	if !strings.Contains(string(ringing.Body), "m=audio ") {
		t.Fatal("offerless INVITE requires an SDP offer in reliable ringing")
	}
	if _, err := session.AnswerCall(context.Background(), "ring"); err != ErrCallState {
		t.Fatalf("accepted call before the SDP answer arrived: %v", err)
	}
	prack := testIncomingRequest("PRACK", "ring", "prack", ringing.value("To"), 4, "v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 5100 RTP/AVP 8\r\n")
	prack.Headers["rack"] = []string{ringing.value("RSeq") + " 3 INVITE"}
	request(prack)
	waitIncomingResponse(t, responses, "PRACK", 200)
	request(prack)
	waitIncomingResponse(t, responses, "PRACK", 200)
	duplicate := testIncomingRequest("PRACK", "ring", "other", ringing.value("To"), 5, "")
	duplicate.Headers["rack"] = prack.Headers["rack"]
	request(duplicate)
	waitIncomingResponse(t, responses, "PRACK", 481)
	session.expireUnacknowledgedRinging(session.calls["ring"])
	if session.Calls()[0].State != "ringing" {
		t.Fatal("ignore policy ended the incoming call")
	}
	answered, err := session.AnswerCall(context.Background(), "ring")
	if err != nil || !answered.MediaReady || answered.Codec != "PCMA" {
		t.Fatalf("PRACK negotiation was not retained: %+v, %v", answered, err)
	}
	answer := waitIncomingResponse(t, responses, "INVITE", 200)
	if len(answer.Body) != 0 {
		t.Fatal("final response generated another offer")
	}
	request(testIncomingRequest("ACK", "ring", "ack", answer.value("To"), 3, ""))
	request(testIncomingRequest("BYE", "ring", "bye", answer.value("To"), 5, ""))
	waitIncomingResponse(t, responses, "BYE", 200)
}

func TestIncomingReliableRingingStopsOnMissingPRACKOrAnswer(t *testing.T) {
	for _, code := range []int{504, 488} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			session, responses, request := newIncomingTestSession(t, nil)
			invite := testIncomingRequest("INVITE", "ring", "initial", "<sip:subscriber@example.test>", 3, "")
			invite.Headers["require"] = []string{"100rel"}
			request(invite)
			ringing := waitIncomingResponse(t, responses, "INVITE", 180)
			if code == 504 {
				session.expireUnacknowledgedRinging(session.calls["ring"])
			} else {
				prack := testIncomingRequest("PRACK", "ring", "prack", ringing.value("To"), 4, "")
				prack.Headers["rack"] = []string{ringing.value("RSeq") + " 3 INVITE"}
				request(prack)
				waitIncomingResponse(t, responses, "PRACK", 200)
			}
			final := waitIncomingResponse(t, responses, "INVITE", code)
			request(invite)
			waitIncomingResponse(t, responses, "INVITE", code)
			request(testIncomingRequest("ACK", "ring", "initial", final.value("To"), 3, ""))
			if session.Calls()[0].State != "failed" {
				t.Fatal("failure left the call ringing")
			}
			select {
			case <-session.calls["ring"].media.closed:
			default:
				t.Fatal("early media socket leaked")
			}
		})
	}
}

func TestIncomingSessionTimerRespectsRefresher(t *testing.T) {
	for _, fixture := range []struct {
		header string
		role   string
		peer   bool
	}{
		{"1800", "uas", false},
		{"1800;refresher=uas", "uas", false},
		{"1800; Refresher = UAC", "uac", true},
	} {
		r := testIncomingRequest("INVITE", "timer", "inv", "<sip:subscriber@example.test>", 3, "")
		r.Headers["session-expires"] = []string{fixture.header}
		r.Headers["supported"] = []string{"100rel, timer"}
		wire, err := buildSIPResponseWithBody(r, 200, "timer", nil)
		if err != nil {
			t.Fatal(err)
		}
		seconds, peer := incomingSessionTimer(fixture.header)
		if seconds != 1800 || peer != fixture.peer || !bytes.Contains(wire, []byte("Session-Expires: 1800;refresher="+fixture.role+"\r\n")) ||
			!bytes.Contains(wire, []byte("Require: timer\r\n")) {
			t.Fatalf("timer negotiation for %q = %s", fixture.header, wire)
		}
	}
}

func TestIncomingCancelledTimerAndOfferlessReinvitePreserveMedia(t *testing.T) {
	session, responses, request := newIncomingTestSession(t, nil)
	invite := testIncomingRequest("INVITE", "timer", "inv", "<sip:subscriber@example.test>", 3,
		"v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 5100 RTP/AVP 8\r\n")
	request(invite)
	waitIncomingResponse(t, responses, "INVITE", 180)
	if _, err := session.AnswerCall(context.Background(), "timer"); err != nil {
		t.Fatal(err)
	}
	to := waitIncomingResponse(t, responses, "INVITE", 200).value("To")
	request(testIncomingRequest("ACK", "timer", "ack", to, 3, ""))
	reinvite := testIncomingRequest("INVITE", "timer", "reinvite", to, 4, "")
	request(reinvite)
	waitIncomingResponse(t, responses, "INVITE", 488)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	session.failSessionTimer(ctx, session.calls["timer"], "obsolete timer")
	if call := session.Calls()[0]; call.State != "active" || !call.MediaReady {
		t.Fatalf("lost existing call: %+v", call)
	}
	request(testIncomingRequest("BYE", "timer", "bye", to, 5, ""))
	waitIncomingResponse(t, responses, "BYE", 200)
}

func TestIncomingCallPolicyCapturesWAVAndAMR(t *testing.T) {
	for _, fixture := range []struct {
		name, format, mapping, parameters string
		payload                           []byte
		want                              []byte
	}{
		{name: "PCMA", format: "8", payload: []byte{0xd5, 0x55}, want: []byte{8, 0, 0xf8, 0xff}},
		{name: "PCMU", format: "0", payload: []byte{0xff, 0x7f}, want: []byte{0, 0, 0, 0}},
		{name: "AMR", format: "97", mapping: "AMR/8000", parameters: "octet-align=1;mode-set=0",
			payload: append([]byte{0xf0, 4}, make([]byte, 12)...), want: append([]byte("#!AMR\n\x04"), make([]byte, 12)...)},
		{name: "AMR-WB", format: "98", mapping: "AMR-WB/16000", parameters: "octet-align=1",
			payload: append([]byte{0xf0, 4}, make([]byte, 17)...), want: append([]byte("#!AMR-WB\n\x04"), make([]byte, 17)...)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			remote, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer remote.Close()
			results := make(chan IncomingCallResult, 1)
			session, responses, request := newIncomingTestSession(t, func(context.Context, ReceivedCall) IncomingCallDecision {
				return IncomingCallDecision{Action: IncomingCallAnswerAndRecord, Finish: func(_ context.Context, result IncomingCallResult) {
					results <- result
				}}
			})
			sdp := fmt.Sprintf("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio %d RTP/AVP %s\r\n", remote.LocalAddr().(*net.UDPAddr).Port, fixture.format)
			if fixture.mapping != "" {
				sdp += fmt.Sprintf("a=rtpmap:%s %s\r\na=fmtp:%s %s\r\n", fixture.format, fixture.mapping, fixture.format, fixture.parameters)
			}
			const to = "<sip:subscriber@example.test>"
			invite := testIncomingRequest("INVITE", "record", "initial", to, 3, sdp)
			request(invite)
			waitIncomingResponse(t, responses, "INVITE", 180)
			answer := waitIncomingResponse(t, responses, "INVITE", 200)
			if !strings.Contains(string(answer.Body), "a=recvonly") {
				t.Fatalf("answer did not negotiate receive-only media: %s", answer.Body)
			}
			address, port, _, _, err := parseAudioSDP(answer.Body)
			if err != nil {
				t.Fatal(err)
			}
			request(invite)
			resent := waitIncomingResponse(t, responses, "INVITE", 200)
			if !bytes.Equal(resent.Body, answer.Body) {
				t.Fatal("INVITE retransmission produced a different SDP")
			}
			request(testIncomingRequest("CANCEL", "record", "initial", to, 3, ""))
			waitIncomingResponse(t, responses, "CANCEL", 200)
			ackTo := answer.value("To")
			request(testIncomingRequest("ACK", "record", "ack", ackTo, 3, ""))

			_, _, _, mappings, err := parseAudioSDP(answer.Body)
			if err != nil {
				t.Fatal(err)
			}
			var pt byte
			for value := range mappings {
				pt = byte(value)
			}
			packet := append([]byte{0xa0, pt, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}, fixture.payload...)
			packet = append(packet, 0, 2) // padding must not be recorded
			if _, err := remote.WriteToUDP(packet, &net.UDPAddr{IP: address, Port: port}); err != nil {
				t.Fatal(err)
			}
			session.callMu.Lock()
			audio := session.calls["record"].media.recording
			session.callMu.Unlock()
			deadline := time.Now().Add(time.Second)
			for {
				audio.mu.Lock()
				captured := len(audio.data) > 0
				audio.mu.Unlock()
				if captured {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("RTP was not captured")
				}
				time.Sleep(time.Millisecond)
			}
			bye := testIncomingRequest("BYE", "record", "bye", ackTo, 4, "")
			request(bye)
			waitIncomingResponse(t, responses, "BYE", 200)
			request(bye)
			waitIncomingResponse(t, responses, "BYE", 200)
			audioBytes := waitIncomingResult(t, results, IncomingCallRecorded)
			audio.mu.Lock()
			released := audio.data == nil
			audio.mu.Unlock()
			if !released {
				t.Fatal("finished recording still retained by SIP transaction")
			}
			if strings.HasPrefix(fixture.name, "PCM") {
				if len(audioBytes) != 48 || string(audioBytes[:4]) != "RIFF" || string(audioBytes[8:12]) != "WAVE" ||
					binary.LittleEndian.Uint32(audioBytes[24:]) != rtpClockRate {
					t.Fatalf("unexpected WAV header: %x", audioBytes)
				}
				audioBytes = audioBytes[44:]
			}
			if !bytes.Equal(audioBytes, fixture.want) {
				t.Fatalf("audio = %x, want %x", audioBytes, fixture.want)
			}
		})
	}
}
