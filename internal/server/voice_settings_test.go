package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vocat/internal/store"
)

const (
	testVoiceAccount = "1234567890abcdef1234567890abcdef"
	testVoiceToken   = "private-test-token_never_echo"
)

func TestVoiceSettingsAPI(t *testing.T) {
	app, auth, db := newBearerTestApplication(t)
	ctx := context.Background()
	writer, err := auth.CreateAPIToken(ctx, "voice-writer", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := auth.CreateAPIToken(ctx, "voice-reader", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, token, body string, status int) store.VoiceSettings {
		t.Helper()
		req := httptest.NewRequest(method, app.server.URL+"/api/calls/settings", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.server.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s settings status = %d, want %d", method, rec.Code, status)
		}
		if strings.Contains(rec.Body.String(), testVoiceToken) || strings.Contains(rec.Body.String(), `"cloudflare_token"`) {
			t.Fatal("voice settings response exposed credential")
		}
		if status != http.StatusOK {
			return store.VoiceSettings{}
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("voice settings must not be cached")
		}
		var response struct {
			Data *store.VoiceSettings `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Data == nil {
			t.Fatalf("missing settings: %v", err)
		}
		return *response.Data
	}
	const valid = `{"audio_retention_days":14,"history_retention_days":90,"delete_after_transcription":true,"transcription_enabled":true,"cloudflare_account_id":"` + testVoiceAccount + `","cloudflare_token":"` + testVoiceToken + `"}`
	request(http.MethodGet, "", "", http.StatusUnauthorized)
	request(http.MethodPut, "", valid, http.StatusUnauthorized)
	request(http.MethodPut, reader.Token, valid, http.StatusForbidden)
	request(http.MethodPost, writer.Token, valid, http.StatusMethodNotAllowed)
	if got := request(http.MethodGet, writer.Token, "", http.StatusOK); got.Enabled || got.HasToken || got.DeleteAfter {
		t.Fatal("transcription must be opt-in")
	}
	for _, body := range []string{
		`{"audio_retention_days":7}`,
		strings.Replace(valid, testVoiceAccount, "../../account", 1),
		strings.Replace(valid, testVoiceAccount, strings.Repeat("g", 32), 1),
		strings.Replace(valid, testVoiceToken, "", 1),
		strings.Replace(valid, testVoiceToken, "contains space", 1),
		strings.Replace(valid, ":14,", ":-1,", 1),
		strings.Replace(valid, ":90,", ":3651,", 1),
	} {
		request(http.MethodPut, writer.Token, body, http.StatusBadRequest)
	}
	want := store.VoiceSettings{AudioDays: 14, HistoryDays: 90, Enabled: true, DeleteAfter: true, AccountID: testVoiceAccount, HasToken: true}
	if got := request(http.MethodPut, writer.Token, valid, http.StatusOK); got != want {
		t.Fatalf("saved settings = %+v", got)
	}
	blank := strings.Replace(valid, testVoiceToken, "", 1)
	request(http.MethodPut, writer.Token, strings.Replace(blank, testVoiceAccount, strings.Repeat("1", 32), 1), http.StatusBadRequest)
	want.AudioDays = 7
	request(http.MethodPut, writer.Token, strings.Replace(blank, ":14,", ":7,", 1), http.StatusOK)
	if got := request(http.MethodGet, writer.Token, "", http.StatusOK); got != want {
		t.Fatalf("reloaded settings = %+v", got)
	}
	events, err := db.ListAuditEvents(ctx, store.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(events), testVoiceToken) {
		t.Fatal("audit log contains voice provider token")
	}
}

type voiceMockTransport func(*http.Request) (*http.Response, error)

func (f voiceMockTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestVoiceSettingsChangeDuringUpload(t *testing.T) {
	const otherAccount = "abcdef0123456789abcdef0123456789"
	for _, tc := range []struct {
		name    string
		enabled bool
		account string
		token   string
		status  int
		cancel  bool
	}{
		{"disable", false, testVoiceAccount, "", http.StatusOK, true},
		{"clear credentials", false, "", "", http.StatusOK, true},
		{"switch account", true, otherAccount, "new-token", http.StatusOK, true},
		{"adjust retention", true, " " + testVoiceAccount + " ", "", http.StatusOK, false},
		{"invalid switch", true, otherAccount, "", http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsAPITest(t)
			ctx := t.Context()
			if err := f.database.UpdateVoiceSettings(ctx, store.VoiceSettings{Enabled: true, AccountID: testVoiceAccount}, testVoiceToken); err != nil {
				t.Fatal(err)
			}
			id, err := f.database.CreateIncomingCall(ctx, store.IncomingCall{
				DeviceID: "modem", Environment: "cellular", Action: store.IncomingCallRecord, Status: store.IncomingCallRecording,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.database.CompleteIncomingCall(ctx, id, store.IncomingCallRecorded, cellularPCMToWAV([]byte{1, 2})); err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: voiceMockTransport(func(upload *http.Request) (*http.Response, error) {
				defer upload.Body.Close()
				// Apply the settings while the old account's request is in flight.
				body := fmt.Sprintf(`{"audio_retention_days":7,"history_retention_days":30,"delete_after_transcription":false,"transcription_enabled":%t,"cloudflare_account_id":%q,"cloudflare_token":%q}`, tc.enabled, tc.account, tc.token)
				req := httptest.NewRequest(http.MethodPut, "/api/calls/settings", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				f.server.handleVoiceSettings(w, req)
				if w.Code != tc.status {
					t.Fatalf("settings HTTP status = %d, want %d", w.Code, tc.status)
				}
				if canceled := errors.Is(upload.Context().Err(), context.Canceled); canceled != tc.cancel {
					t.Fatalf("upload canceled = %t, want %t", canceled, tc.cancel)
				}
				if tc.cancel {
					return nil, upload.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"success":true,"result":{"text":"saved"}}`))}, nil
			})}
			if err := f.server.transcribeNextCall(ctx, client); err != nil {
				t.Fatal(err)
			}
			status, text := "completed", "saved"
			if tc.cancel {
				status, text = "failed", ""
			}
			calls, err := f.database.ListIncomingCalls(ctx, 0, 1)
			if err != nil || len(calls) != 1 || !calls[0].HasAudio || calls[0].TranscriptionStatus != status || calls[0].Transcript != text {
				t.Fatalf("unexpected recording after settings update: %+v, %v", calls, err)
			}
		})
	}
}

func TestVoiceTranscriptionWorker(t *testing.T) {
	ctx := context.Background()
	fixture := newSettingsAPITest(t)
	db := fixture.database
	makeCall := func() int64 {
		t.Helper()
		id, err := db.CreateIncomingCall(ctx, store.IncomingCall{
			DeviceID: "private-device", Caller: "+15550123456", ICCID: "8900000000000000001", Environment: "cellular",
			Action: store.IncomingCallRecord, Status: store.IncomingCallRecording,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	complete := func(id int64, audio []byte) {
		t.Helper()
		if err := db.CompleteIncomingCall(ctx, id, store.IncomingCallRecorded, audio); err != nil {
			t.Fatal(err)
		}
	}
	// Enabling transcription must not enqueue completed or in-progress historical calls.
	oldAudio := cellularPCMToWAV([]byte{1, 2})
	complete(makeCall(), oldAudio)
	inProgress := makeCall()
	cfg := store.VoiceSettings{Enabled: true, AccountID: testVoiceAccount}
	if err := db.UpdateVoiceSettings(ctx, cfg, testVoiceToken); err != nil {
		t.Fatal(err)
	}
	complete(inProgress, oldAudio)
	expectIdle := func() {
		t.Helper()
		client := &http.Client{Transport: voiceMockTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected cloud request for historical or already processed audio")
			return nil, nil
		})}
		if err := fixture.server.transcribeNextCall(ctx, client); err != nil {
			t.Fatal(err)
		}
	}
	expectIdle()
	for _, tc := range []struct {
		name        string
		deleteAfter bool
		status      int
		response    string
		wantText    string
	}{
		{"Chinese with deletion", true, 200, `{"success":true,"errors":[],"result":{"text":"  明天请回电。  "}}`, "明天请回电。"},
		{"English with retention", false, 200, `{"success":true,"result":{"text":"Please call back."}}`, "Please call back."},
		{"whitespace", true, 200, `{"success":true,"result":{"text":"  \n "}}`, ""},
		{"HTTP error", true, 429, testVoiceToken, ""},
		{"provider rejected", true, 200, `{"success":false,"result":{"text":"ignore this"}}`, ""},
		{"provider errors", true, 200, `{"success":true,"errors":[{"message":"` + testVoiceToken + `"}],"result":{"text":"ignore this"}}`, ""},
		{"malformed response", true, 200, "{", ""},
		{"transport failure", true, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.DeleteAfter = tc.deleteAfter
			if err := db.UpdateVoiceSettings(ctx, cfg, ""); err != nil {
				t.Fatal(err)
			}
			id := makeCall()
			wav := cellularPCMToWAV(bytes.Repeat([]byte{0x10, 0x20}, 160))
			complete(id, wav)
			requests := 0
			client := &http.Client{Transport: voiceMockTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				defer req.Body.Close()
				if req.Method != http.MethodPost || req.URL.String() != "https://api.cloudflare.com/client/v4/accounts/"+testVoiceAccount+"/ai/run/@cf/openai/whisper-large-v3-turbo" || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Authorization") != "Bearer "+testVoiceToken {
					t.Fatal("unexpected cloud endpoint, method, content type or authorization")
				}
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				// Only the audio and recognition options belong in the upload.
				if len(body) != 4 || body["task"] != "transcribe" || body["vad_filter"] != true || body["condition_on_previous_text"] != false || body["audio"] != base64.StdEncoding.EncodeToString(wav) {
					t.Fatal("wrong audio, recognition options or private metadata in upload")
				}
				if tc.status == 0 {
					return nil, errors.New(testVoiceToken)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})}
			err := fixture.server.transcribeNextCall(ctx, client)
			if requests != 1 || (err != nil) != (tc.wantText == "") {
				t.Fatalf("requests = %d, error present = %v", requests, err != nil)
			}
			if err != nil && strings.Contains(err.Error(), testVoiceToken) {
				t.Fatal("worker error leaked private data")
			}
			calls, err := db.ListIncomingCalls(ctx, 0, 1)
			if err != nil || len(calls) != 1 {
				t.Fatalf("call query failed: %v", err)
			}
			call := calls[0]
			status := "completed"
			if tc.wantText == "" {
				status = "failed"
			}
			keep := tc.wantText == "" || !tc.deleteAfter
			if call.ID != id || call.Status != store.IncomingCallRecorded || call.TranscriptionStatus != status || call.Transcript != tc.wantText || call.HasAudio != keep {
				t.Fatalf("unexpected transcript or audio availability for call %d", id)
			}
			saved, format, err := db.IncomingCallAudio(ctx, id)
			if keep {
				if err != nil || format != "wav" || !bytes.Equal(saved, wav) {
					t.Fatal("original audio not preserved")
				}
			} else if !errors.Is(err, store.ErrNotFound) || call.AudioFormat != "" {
				t.Fatal("deleted audio is still retrievable")
			}
		})
	}
	expectIdle()
}
