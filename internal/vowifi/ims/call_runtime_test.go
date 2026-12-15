package ims

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vocat/internal/vowifi"
)

func TestSIPStreamDispatchesIncomingCallWithCompactHeaders(t *testing.T) {
	policyEvents := make(chan ReceivedCall, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &Session{
		provider: &Provider{config: Config{
			IncomingCallPolicy: func(_ context.Context, call ReceivedCall) IncomingCallDecision {
				policyEvents <- call
				return IncomingCallDecision{}
			},
		}},
		fromTag:        "local-tag",
		request:        vowifi.IMSRequest{DeviceID: "test-device"},
		refreshContext: ctx,
	}
	to := `"Subscriber ;tag=display" <sip:subscriber@example.test;tag=uri>`
	wire := strings.Join([]string{
		"", "",
		"INVITE sip:subscriber@example.test SIP/2.0",
		"v: SIP/2.0/TCP proxy.example.test;\t",
		" branch = z9hG4bK-first, SIP/2.0/TCP edge.example.test;branch=z9hG4bK-second",
		`f: "Caller ;tag=display" <tel:+447700900001>;tag`,
		"\t= remote",
		"t: " + to,
		"i: compact-incoming@example.test",
		"CSeq: 1 INVITE",
		"m: <sip:caller@proxy.example.test;transport=tcp>",
		"k: timer",
		"x: 1800;refresher=uac",
		"c: application/sdp",
		"l: 5", "", "v=0\r\n",
	}, "\r\n")
	stream := bufio.NewReader(strings.NewReader(wire))
	packet, err := readSIPPacket(stream)
	if err != nil {
		t.Fatal(err)
	}
	if packet.Request == nil || string(packet.Request.Body) != "v=0\r\n" ||
		packet.Request.value("Content-Type") != "application/sdp" ||
		packet.Request.value("Session-Expires") != "1800;refresher=uac" {
		t.Fatalf("unexpected compact INVITE: %#v", packet.Request)
	}
	var ringing []byte
	session.dispatchPacket(packet, func(response []byte) error {
		ringing = response
		return nil
	})
	pending := session.calls["compact-incoming@example.test"]
	if pending == nil || pending.target != "sip:caller@proxy.example.test;transport=tcp" ||
		pending.incoming.branch != "z9hG4bK-first" || pending.incoming.peerTag != "remote" {
		t.Fatalf("incoming dialog = %#v", pending)
	}
	response, err := parseSIPResponse(ringing)
	if err != nil {
		t.Fatalf("parse ringing response: %v", err)
	}
	if response.StatusCode != 180 || response.value("To") != to+";tag="+pending.incoming.localTag {
		t.Fatalf("ringing response = %q", ringing)
	}
	select {
	case event := <-policyEvents:
		if event.DeviceID != "test-device" || event.CallID != pending.callID || event.Caller != "+447700900001" {
			t.Fatalf("policy event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("incoming call policy was not invoked")
	}
}

func TestCallResponsePreservesExistingToTagWithWhitespace(t *testing.T) {
	to := `"Subscriber ;tag=display" <sip:subscriber@example.test;tag=uri>; TaG = local`
	request := &sipRequest{Method: "BYE", Headers: map[string][]string{
		"via":     {"SIP/2.0/TCP proxy.example.test;branch=z9hG4bK-bye"},
		"from":    {"<sip:caller@example.test>;tag=remote"},
		"to":      {to},
		"call-id": {"bye@example.test"},
		"cseq":    {"2 BYE"},
	}}
	wire, err := buildSIPResponseWithBody(request, 200, "another-tag", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := parseSIPResponse(wire)
	if err != nil {
		t.Fatal(err)
	}
	if got := response.value("To"); got != to || headerParameter(got, "tag") != "local" {
		t.Fatalf("To = %q, want %q", got, to)
	}
}

func TestHeaderParameterIgnoresQuotedValuesAndLaterViaHops(t *testing.T) {
	for _, test := range []struct{ header, parameter string }{
		{`"Caller \";tag=fake" <sip:caller@example.test>;note=";tag=hidden"`, "tag"},
		{`<sip:caller@example.test>;tag="not-a-token"`, "tag"},
		{`<sip:caller@example.test;tag=fake>`, "tag"},
		{`SIP/2.0/TCP top.example.test;received=192.0.2.1, SIP/2.0/TCP next.example.test;branch=z9hG4bK-later`, "branch"},
	} {
		if got := headerParameter(test.header, test.parameter); got != "" {
			t.Errorf("headerParameter(%q, %q) = %q", test.header, test.parameter, got)
		}
	}
}

func TestIncomingCallCanRingAndAnswerWithMediaOffer(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &Session{
		fromTag: "local-tag", calls: make(map[string]*imsCall), conn: client,
		identity: identitySet{user: "subscriber"}, transport: "udp", refreshContext: ctx,
	}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:subscriber@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-incoming",
		"From: <tel:+447700900001>;tag=remote",
		"To: <sip:subscriber@example.test>",
		"Call-ID: incoming-call@example.test",
		"CSeq: 1 INVITE",
		"Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	var responses [][]byte
	session.handleSIPRequest(packet.Request, func(response []byte) error {
		responses = append(responses, append([]byte(nil), response...))
		return nil
	})
	calls := session.Calls()
	if len(calls) != 1 || calls[0].Direction != "incoming" || calls[0].State != "ringing" || calls[0].Number != "+447700900001" {
		t.Fatalf("incoming Calls = %#v", calls)
	}
	if len(responses) != 1 || !strings.HasPrefix(string(responses[0]), "SIP/2.0 180 Ringing") {
		t.Fatalf("ringing response = %q", responses)
	}
	answered, err := session.AnswerCall(context.Background(), calls[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if answered.State != "active" || len(responses) != 2 || !strings.Contains(string(responses[1]), "a=sendrecv") {
		t.Fatalf("answered = %#v, response = %q", answered, responses[1])
	}
	if !strings.Contains(string(responses[1]), "Contact: <sip:subscriber@pipe;transport=udp>") {
		t.Fatalf("answer omitted dialog Contact: %q", responses[1])
	}
	defer session.finishCall(answered.ID, "ended", 0, "")
	answer, err := parseSIPPacket(responses[1])
	if err != nil || answer.Response == nil {
		t.Fatalf("parse answer: %v", err)
	}
	to := answer.Response.value("To")
	request, err := parseSIPPacket([]byte(strings.Join([]string{
		"UPDATE sip:subscriber@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-update",
		"From: <tel:+447700900001>;tag=remote", "To: " + to, "Call-ID: " + answered.ID,
		"CSeq: 2 UPDATE", "Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || request.Request == nil {
		t.Fatalf("parse in-dialog UPDATE: %v", err)
	}
	session.handleSIPRequest(request.Request, func(response []byte) error {
		updated, err := parseSIPPacket(response)
		if err != nil || updated.Response == nil || updated.Response.StatusCode != 200 || updated.Response.value("To") != to {
			t.Fatalf("in-dialog update changed the receiving dialog: %s", response)
		}
		return nil
	})
}

func TestIncomingCallCanBeRejected(t *testing.T) {
	session := &Session{fromTag: "local-tag", calls: make(map[string]*imsCall)}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:user@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-a",
		"From: <tel:+1>;tag=a", "To: <sip:user@example.test>",
		"Call-ID: reject-call", "CSeq: 1 INVITE", "Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	var response []byte
	session.handleCallRequest(packet.Request, func(value []byte) error { response = append([]byte(nil), value...); return nil })
	if err := session.HangupCall(context.Background(), "reject-call"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(response), "SIP/2.0 486 Busy Here") {
		t.Fatalf("reject response = %q", response)
	}
	calls := session.Calls()
	if len(calls) != 1 || calls[0].State != "ended" || calls[0].EndedAt == nil {
		t.Fatalf("terminal call status = %#v", calls)
	}
}

func TestIncomingCallTriggersOnIncomingCallCallback(t *testing.T) {
	var captured ReceivedCall
	called := make(chan struct{}, 1)
	provider := &Provider{
		config: Config{
			OnIncomingCall: func(_ context.Context, call ReceivedCall) error {
				captured = call
				called <- struct{}{}
				return nil
			},
		},
	}
	session := &Session{
		provider: provider,
		fromTag:  "local-tag",
		calls:    make(map[string]*imsCall),
		request: vowifi.IMSRequest{
			DeviceID: "ec20-test",
			Identity: vowifi.SIMIdentity{IMSI: "123456789012345"},
		},
		identity: identitySet{public: "sip:+447700900123@example.test"},
	}
	packet, err := parseSIPPacket([]byte(strings.Join([]string{
		"INVITE sip:user@example.test SIP/2.0",
		"Via: SIP/2.0/UDP 192.0.2.10:5060;branch=z9hG4bK-notify",
		"From: <tel:+447700999888>;tag=caller-tag",
		"To: <tel:+447700900123>",
		"Call-ID: notify-call-id",
		"CSeq: 1 INVITE",
		"Content-Length: 0", "", "",
	}, "\r\n")))
	if err != nil || packet.Request == nil {
		t.Fatalf("parse INVITE: %v", err)
	}
	session.handleCallRequest(packet.Request, func([]byte) error { return nil })

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("OnIncomingCall was not invoked within timeout")
	}

	if captured.DeviceID != "ec20-test" || captured.Caller != "+447700999888" || captured.Called != "+447700900123" || captured.CallID != "notify-call-id" {
		t.Fatalf("captured call = %#v", captured)
	}
}

func TestDialogRequestOmitsPAccessNetworkInfoWhenProfileDisablesPANI(t *testing.T) {
	profileDir := t.TempDir()
	profile := `{"version":1,"profiles":[{"id":"test-pani-disabled","match":{"home_plmns":["00101"]},"ims":{"pani_enabled":false}}]}`
	if err := os.WriteFile(filepath.Join(profileDir, "pani-disabled.json"), []byte(profile), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyProfileDir := t.TempDir()
	t.Cleanup(func() {
		if err := vowifi.LoadCarrierProfileDirectory(emptyProfileDir); err != nil {
			t.Errorf("clear external carrier profiles: %v", err)
		}
	})
	if err := vowifi.LoadCarrierProfileDirectory(profileDir); err != nil {
		t.Fatal(err)
	}

	identity := vowifi.SIMIdentity{HomeMCC: "001", HomeMNC: "01", IMSI: "001010123456789"}
	pani := resolveSessionPAccessNetworkInfo(identity, nil)
	if pani != "" {
		t.Fatalf("disabled profile PANI = %q, want empty", pani)
	}
	client, peer := net.Pipe()
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close client connection: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := peer.Close(); err != nil {
			t.Errorf("close peer connection: %v", err)
		}
	})
	session := &Session{
		request:   vowifi.IMSRequest{Identity: identity},
		transport: "tcp",
		conn:      client,
	}
	call := &imsCall{
		target: "sip:callee@example.test",
		from:   "<sip:caller@example.test>;tag=local",
		to:     "<sip:callee@example.test>;tag=remote",
		callID: "pani-disabled-call",
	}

	request := string(session.buildDialogRequest(call, "BYE", 2))
	if strings.Contains(request, "\r\nP-Access-Network-Info:") {
		t.Fatalf("BYE contains disabled P-Access-Network-Info header:\n%s", request)
	}
}

func TestVoWiFiVoiceDialIsDisabledWithoutASession(t *testing.T) {
	session := &Session{}
	call, err := session.DialCall(context.Background(), "+15550101000")
	if !errors.Is(err, vowifi.ErrOutboundVoiceDisabled) || call.ID != "" {
		t.Fatalf("voice dial = %+v, %v", call, err)
	}
}
