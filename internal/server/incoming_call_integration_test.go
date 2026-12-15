package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"vocat/internal/store"
	"vocat/internal/vowifi"
	"vocat/internal/vowifi/ims"
)

func TestIncomingIMSCallsReachHistoryAndRecordingAPI(t *testing.T) {
	const (
		iccid    = "8900000000000000001"
		deviceID = "loopback-modem"
		caller   = "+15550000001"
		target   = "sip:subscriber@example.test"
	)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	app, authService, database := newBearerTestApplication(t)
	credential, err := authService.CreateAPIToken(ctx, "loopback-ims", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string) ([]byte, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, app.server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+credential.Token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response, err := app.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s %s returned %d %s: %v", method, path, response.StatusCode, payload, err)
		}
		return payload, response.Header
	}
	checkPolicy := func(method, body string, want store.IncomingCallAction) {
		t.Helper()
		payload, _ := request(method, "/api/cards/"+iccid+"/incoming-call-policy", body)
		var response struct {
			Data struct {
				ICCID  string                   `json:"iccid"`
				Action store.IncomingCallAction `json:"incoming_call_action"`
			} `json:"data"`
		}
		if err := json.Unmarshal(payload, &response); err != nil {
			t.Fatal(err)
		}
		if response.Data.ICCID != iccid || response.Data.Action != want {
			t.Fatalf("call policy = %+v, want ICCID %s and action %s", response.Data, iccid, want)
		}
	}
	waitForCalls := func(count int, status store.IncomingCallStatus) []store.IncomingCall {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			payload, _ := request(http.MethodGet, "/api/calls?limit=50", "")
			var response struct {
				Items []store.IncomingCall `json:"items"`
			}
			if err := json.Unmarshal(payload, &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Items) == count && response.Items[0].Status == status {
				return response.Items
			}
			select {
			case <-ctx.Done():
				t.Fatalf("wanted %d calls with newest status %s, got %s", count, status, payload)
			case <-ticker.C:
			}
		}
	}

	signaling := listenIncomingTestUDP(t)
	deadline, _ := ctx.Deadline()
	if err := signaling.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	peer := signaling.LocalAddr().String()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider, err := ims.NewProvider(incomingTestAKA{}, ims.Config{
		PCSCF: peer, Transport: "udp", SecurityMode: ims.SecurityDisabled,
		TransactionTimeout: 2 * time.Second, Logger: logger,
		IncomingCallPolicy: IncomingIMSCallPolicy(database, logger),
	})
	if err != nil {
		t.Fatal(err)
	}
	type registration struct {
		session vowifi.IMSSession
		err     error
	}
	registered := make(chan registration, 1)
	go func() {
		session, err := provider.Start(ctx, vowifi.IMSRequest{
			DeviceID: deviceID,
			Identity: vowifi.SIMIdentity{IMSI: "001010123456789", ICCID: iccid, HomeMCC: "001", HomeMNC: "01"},
			Tunnel: incomingTestTunnel{vowifi.TunnelEvidence{
				Established: true, LocalIPv4: "127.0.0.1", PCSCF: []string{peer},
			}},
		})
		registered <- registration{session, err}
	}()

	start, headers, _, client := readIncomingTestSIP(t, signaling)
	if !strings.HasPrefix(start, "REGISTER ") {
		t.Fatalf("expected a REGISTER, got %q", start)
	}
	// This registrar lives on loopback and grants the test registration directly.
	sendIncomingTestSIP(t, signaling, client, []string{
		"SIP/2.0 200 OK",
		"Via: " + headers.Get("Via"),
		"From: " + headers.Get("From"),
		"To: " + headers.Get("To") + ";tag=loopback",
		"Call-ID: " + headers.Get("Call-ID"),
		"CSeq: " + headers.Get("CSeq"),
		"Contact: " + headers.Get("Contact") + ";expires=600",
	}, "")
	var session vowifi.IMSSession
	select {
	case result := <-registered:
		if result.err != nil {
			t.Fatal(result.err)
		}
		session = result.session
	case <-ctx.Done():
		t.Fatal("loopback IMS registration timed out")
	}
	t.Cleanup(func() {
		// No registrar goroutine handles teardown, so close the local sockets directly.
		closeContext, closeCancel := context.WithCancel(context.Background())
		closeCancel()
		_ = session.Close(closeContext)
	})

	callRequest := func(method, callID, branch, to string, cseq int, sdp string) {
		t.Helper()
		lines := []string{
			method + " " + target + " SIP/2.0",
			"Via: SIP/2.0/UDP " + peer + ";branch=z9hG4bK-" + branch,
			"Max-Forwards: 70",
			"From: <sip:" + caller + "@example.test>;tag=caller",
			"To: " + to,
			"Call-ID: " + callID,
			fmt.Sprintf("CSeq: %d %s", cseq, method),
			"Contact: <sip:" + caller + "@" + peer + ">",
		}
		if sdp != "" {
			lines = append(lines, "Content-Type: application/sdp")
		}
		sendIncomingTestSIP(t, signaling, client, lines, sdp)
	}
	response := func(status int, method, callID string) (textproto.MIMEHeader, string) {
		t.Helper()
		start, headers, body, remote := readIncomingTestSIP(t, signaling)
		if remote.String() != client.String() || !strings.HasPrefix(start, fmt.Sprintf("SIP/2.0 %d ", status)) ||
			headers.Get("Call-ID") != callID || !strings.HasSuffix(headers.Get("CSeq"), " "+method) {
			t.Fatalf("expected %d to %s for %s, got %q with headers %v from %s", status, method, callID, start, headers, remote)
		}
		return headers, body
	}

	to := "<" + target + ">"
	checkPolicy(http.MethodGet, "", store.IncomingCallIgnore)
	callRequest("INVITE", "ignored-call", "ignored-invite", to, 1, "")
	response(180, "INVITE", "ignored-call")
	ignored := waitForCalls(1, store.IncomingCallReceived)[0]
	if ignored.Action != store.IncomingCallIgnore || ignored.HasAudio || ignored.DeviceID != deviceID ||
		ignored.ICCID != iccid || ignored.Environment != "vowifi" || ignored.Caller != caller || ignored.ReceivedAt.IsZero() {
		t.Fatalf("unexpected default-policy record: %+v", ignored)
	}
	callRequest("CANCEL", "ignored-call", "ignored-invite", to, 1, "")
	response(200, "CANCEL", "ignored-call")
	final, _ := response(487, "INVITE", "ignored-call")
	callRequest("ACK", "ignored-call", "ignored-invite", final.Get("To"), 1, "")

	checkPolicy(http.MethodPut, `{"incoming_call_action":"record"}`, store.IncomingCallRecord)
	rtp := listenIncomingTestUDP(t)
	sdp := fmt.Sprintf("v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio %d RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n", rtp.LocalAddr().(*net.UDPAddr).Port)
	callRequest("INVITE", "recorded-call", "recorded-invite", to, 1, sdp)
	response(180, "INVITE", "recorded-call")
	answer, answerSDP := response(200, "INVITE", "recorded-call")
	if !strings.Contains(answerSDP, "a=recvonly\r\n") || !strings.Contains(answerSDP, "c=IN IP4 127.0.0.1\r\n") {
		t.Fatalf("expected receive-only loopback media, got %q", answerSDP)
	}
	var audioPort int
	for _, line := range strings.Split(answerSDP, "\r\n") {
		var port int
		if _, err := fmt.Sscanf(line, "m=audio %d RTP/AVP 8", &port); err == nil {
			audioPort = port
			break
		}
	}
	if audioPort < 1 || audioPort > 65535 {
		t.Fatalf("missing PCMA media port in %q", answerSDP)
	}
	callRequest("ACK", "recorded-call", "recorded-ack", answer.Get("To"), 1, "")
	recording := waitForCalls(2, store.IncomingCallRecording)[0]
	if recording.Action != store.IncomingCallRecord || recording.HasAudio || recording.ICCID != iccid {
		t.Fatalf("unexpected in-progress recording: %+v", recording)
	}
	mediaController, ok := session.(vowifi.CallMediaController)
	if !ok {
		t.Fatal("IMS session has no call media controller")
	}
	media, err := mediaController.CallMedia(ctx, "recorded-call")
	// The final SIP response can arrive before the session publishes the active media.
	for errors.Is(err, ims.ErrCallState) && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
		media, err = mediaController.CallMedia(ctx, "recorded-call")
	}
	if err != nil {
		t.Fatal(err)
	}
	packet := []byte{0x80, 8, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0xd5, 0x55}
	if _, err := rtp.WriteToUDP(packet, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: audioPort}); err != nil {
		t.Fatal(err)
	}
	// ReadPCM confirms the RTP receive loop processed the packet before BYE closes it.
	samples, err := media.ReadPCM(ctx)
	if err != nil || len(samples) != 2 || samples[0] != 8 || samples[1] != -8 {
		t.Fatalf("received PCM = %v, err = %v", samples, err)
	}
	callRequest("BYE", "recorded-call", "recorded-bye", answer.Get("To"), 2, "")
	response(200, "BYE", "recorded-call")

	calls := waitForCalls(2, store.IncomingCallRecorded)
	if calls[0].ID != recording.ID || !calls[0].HasAudio || calls[0].AudioFormat != "wav" || calls[1].ID != ignored.ID {
		t.Fatalf("unexpected final call history: %+v", calls)
	}
	wav, audioHeaders := request(http.MethodGet, fmt.Sprintf("/api/calls/%d/audio", recording.ID), "")
	if audioHeaders.Get("Content-Type") != "audio/wav" || len(wav) != 48 || string(wav[:4]) != "RIFF" ||
		string(wav[8:12]) != "WAVE" || binary.LittleEndian.Uint32(wav[24:28]) != 8000 ||
		!bytes.Equal(wav[44:], []byte{8, 0, 0xf8, 0xff}) {
		t.Fatalf("unexpected WAV response with headers %v: %x", audioHeaders, wav)
	}
}

type incomingTestAKA struct{}

func (incomingTestAKA) CheckReady(context.Context, vowifi.SIMIdentity) (vowifi.AKAEvidence, error) {
	return vowifi.AKAEvidence{Ready: true}, nil
}

func (incomingTestAKA) Authenticate(context.Context, vowifi.SIMIdentity, vowifi.AKAChallenge) (vowifi.AKAResult, error) {
	return vowifi.AKAResult{}, errors.New("unexpected AKA challenge in loopback test")
}

type incomingTestTunnel struct{ evidence vowifi.TunnelEvidence }

func (tunnel incomingTestTunnel) Evidence() vowifi.TunnelEvidence { return tunnel.evidence }
func (incomingTestTunnel) Close(context.Context) error            { return nil }

func listenIncomingTestUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readIncomingTestSIP(t *testing.T, conn *net.UDPConn) (string, textproto.MIMEHeader, string, *net.UDPAddr) {
	t.Helper()
	packet := make([]byte, 16*1024)
	count, remote, err := conn.ReadFromUDP(packet)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(bytes.NewReader(packet[:count]))
	message := textproto.NewReader(reader)
	start, err := message.ReadLine()
	if err != nil {
		t.Fatal(err)
	}
	headers, err := message.ReadMIMEHeader()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return start, headers, string(body), remote
}

func sendIncomingTestSIP(t *testing.T, conn *net.UDPConn, remote *net.UDPAddr, lines []string, body string) {
	t.Helper()
	lines = append(lines, "Content-Length: "+strconv.Itoa(len(body)), "", body)
	if _, err := conn.WriteToUDP([]byte(strings.Join(lines, "\r\n")), remote); err != nil {
		t.Fatal(err)
	}
}
