package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vocat/internal/store"
	"vocat/internal/vowifi/ims"
)

func TestIncomingCallPolicyKeepsSIMOutOfLogsAndAudit(t *testing.T) {
	fixture := newSettingsAPITest(t)
	var logs bytes.Buffer
	fixture.server.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	iccid := "89" + strings.Repeat("0", 30)
	path := "/api/cards/" + iccid + "/incoming-call-policy"
	handler := fixture.server.logUserOperation(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.server.routeSettingsAPI(w, r, strings.TrimPrefix(r.URL.Path, "/api/"))
	}))
	r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"incoming_call_action":"ignore"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("save policy returned %d", w.Code)
	}
	if strings.Contains(logs.String(), iccid) || !strings.Contains(logs.String(), "cards/{iccid}/incoming-call-policy") {
		t.Fatal("expected the card route without the SIM identifier in operation logs")
	}
	events, err := fixture.database.ListAuditEvents(t.Context(), store.AuditFilter{Action: "cards.incoming_call_policy.update"})
	if err != nil || len(events) != 1 || events[0].EntityID != "" {
		t.Fatal("expected a policy audit event without a SIM identifier")
	}
}

func TestIncomingCallNotificationKeepsNumbersOutOfLogs(t *testing.T) {
	fixture := newSettingsAPITest(t)
	var logs bytes.Buffer
	fixture.server.logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	call := IncomingCallNotification{DeviceID: "log-privacy", Caller: "+12025550101", Called: "+12025550102"}
	fixture.server.NotifyIncomingCall(t.Context(), call)
	fixture.server.NotifyIncomingCall(t.Context(), call)
	if !strings.Contains(logs.String(), "call.incoming") || strings.Contains(logs.String(), call.Caller) || strings.Contains(logs.String(), call.Called) {
		t.Fatal("expected call detection logs without caller or destination numbers")
	}
}

func TestIncomingCallPolicyIsIndependentOfRadioPolicy(t *testing.T) {
	fixture := newSettingsAPITest(t)
	const iccid = "8900000000000000001"
	url := "/api/cards/" + iccid + "/incoming-call-policy"
	get := func(want string) {
		t.Helper()
		response := fixture.request(t, http.MethodGet, url, "")
		data, _ := decodeSettingsResponse(t, response)["data"].(map[string]any)
		if response.Code != http.StatusOK || data["incoming_call_action"] != want {
			t.Fatalf("call policy = %d %s, want %s", response.Code, response.Body, want)
		}
	}
	get("ignore")
	if bad := fixture.request(t, http.MethodPut, url, `{"incoming_call_action":"dial"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid call policy returned %d", bad.Code)
	}
	ok := fixture.request(t, http.MethodPut, url, `{"incoming_call_action":"record"}`)
	if ok.Code != http.StatusOK {
		t.Fatalf("store call policy: %d %s", ok.Code, ok.Body)
	}
	ctx := context.Background()
	if err := fixture.database.UpsertCardPolicy(ctx, store.CardPolicy{ICCID: iccid, Source: "automatic_task"}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.database.DeleteCardPolicy(ctx, iccid); err != nil {
		t.Fatal(err)
	}
	get("record")
}

func TestIncomingIMSCallPersistsAfterTransportCancellation(t *testing.T) {
	_, _, database := newBearerTestApplication(t)
	ctx, cancel := context.WithCancel(context.Background())
	event := ims.ReceivedCall{DeviceID: "reader", ICCID: "8900000000000000001", Timestamp: time.Now()}
	if err := database.SetIncomingCallAction(ctx, event.ICCID, store.IncomingCallRecord); err != nil {
		t.Fatal(err)
	}
	cancel()
	decision := IncomingIMSCallPolicy(database, slog.Default())(ctx, event)
	if decision.Action != ims.IncomingCallIgnore {
		t.Fatal("expired session should never be answered")
	}
	calls, err := database.ListIncomingCalls(context.Background(), 0, 5)
	if err != nil || len(calls) != 1 || calls[0].Status != store.IncomingCallFailed ||
		calls[0].Action != store.IncomingCallRecord || calls[0].HasAudio {
		t.Fatalf("canceled IMS session lost its history: %+v, %v", calls, err)
	}
}

func TestIncomingIMSDecisionAndAudioAPI(t *testing.T) {
	app, auth, database := newBearerTestApplication(t)
	ctx := context.Background()
	credential, err := auth.CreateAPIToken(ctx, "call-list", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	event := ims.ReceivedCall{
		ICCID: "8900000000000000001", DeviceID: "sim-1", CallID: "dialog-a",
		Caller: "+15550000001", Timestamp: time.Now().UTC(),
	}
	decide := IncomingIMSCallPolicy(database, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if result := decide(ctx, event); result.Action != ims.IncomingCallIgnore || result.Finish != nil {
		t.Fatalf("default incoming IMS decision = %+v", result)
	}
	if err := database.SetIncomingCallAction(ctx, event.ICCID, store.IncomingCallRecord); err != nil {
		t.Fatal(err)
	}
	event.CallID = "dialog-b"
	result := decide(ctx, event)
	if result.Action != ims.IncomingCallAnswerAndRecord || result.Finish == nil {
		t.Fatalf("recording decision = %+v", result)
	}
	wav := cellularPCMToWAV([]byte{0x12, 0x34, 0x56, 0x78})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	result.Finish(canceled, ims.IncomingCallResult{Status: ims.IncomingCallRecorded, Audio: wav})

	list := bearerRequest(t, http.MethodGet, app.server.URL+"/api/calls", credential.Token)
	var body struct {
		Items []store.IncomingCall `json:"items"`
	}
	if err := json.NewDecoder(list.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if list.StatusCode != http.StatusOK || len(body.Items) != 2 || !body.Items[0].HasAudio ||
		body.Items[0].Status != store.IncomingCallRecorded || body.Items[0].AudioFormat != "wav" ||
		body.Items[1].Status != store.IncomingCallReceived {
		t.Fatalf("call list status %d, items = %+v", list.StatusCode, body.Items)
	}
	url := fmt.Sprintf("%s/api/calls/%d/audio", app.server.URL, body.Items[0].ID)
	anonymous, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	anonymous.Body.Close()
	if anonymous.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous audio returned %d", anonymous.StatusCode)
	}
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+credential.Token)
	request.Header.Set("Range", "bytes=44-47")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	part, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Type") != "audio/wav" ||
		!bytes.Equal(part, wav[44:]) {
		t.Fatalf("audio response %d %v, bytes = %x, err = %v", response.StatusCode, response.Header, part, err)
	}

	encoded := []byte("#!AMR-WB\n\x7c")
	id, err := database.CreateIncomingCall(ctx, store.IncomingCall{
		DeviceID: "sim-1", Environment: "vowifi", Action: store.IncomingCallRecord, Status: store.IncomingCallRecording,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.CompleteIncomingCall(ctx, id, store.IncomingCallRecorded, encoded); err != nil {
		t.Fatal(err)
	}
	download := bearerRequest(t, http.MethodGet, fmt.Sprintf("%s/api/calls/%d/audio", app.server.URL, id), credential.Token)
	data, err := io.ReadAll(download.Body)
	if err != nil || download.StatusCode != http.StatusOK || download.Header.Get("Content-Type") != "audio/amr-wb" ||
		!strings.Contains(download.Header.Get("Content-Disposition"), ".awb") || !bytes.Equal(data, encoded) {
		t.Fatalf("AMR-WB response %d %v, bytes = %x, err = %v", download.StatusCode, download.Header, data, err)
	}
	preview := bearerRequest(t, http.MethodGet, fmt.Sprintf("%s/api/calls/%d/audio?inline=1", app.server.URL, id), credential.Token)
	defer preview.Body.Close()
	if !strings.HasPrefix(download.Header.Get("Content-Disposition"), "attachment;") ||
		!strings.HasPrefix(preview.Header.Get("Content-Disposition"), "inline;") ||
		preview.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("unexpected recording disposition: download %v, preview %v", download.Header, preview.Header)
	}
	event.CallID = "dialog-c"
	decide(ctx, event).Finish(ctx, ims.IncomingCallResult{Status: ims.IncomingCallCanceled})
	calls, err := database.ListIncomingCalls(ctx, 0, 1)
	if err != nil || len(calls) != 1 || calls[0].HasAudio || calls[0].Status != store.IncomingCallCanceled {
		t.Fatalf("caller canceled before answer: %+v, %v", calls, err)
	}
}
