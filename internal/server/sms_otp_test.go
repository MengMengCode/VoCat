package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vocat/internal/developer"
	"vocat/internal/store"
)

func TestSMSSettingsUnreadableOTPPolicy(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := developer.AutoDeleteOTP(canceled, database); !errors.Is(err, context.Canceled) {
		t.Fatalf("reading with a canceled context returned %v", err)
	}

	policy := store.AppSetting{Key: developer.AutoDeleteOTPKey, Value: json.RawMessage(`{"enabled":true}`)}
	if err := database.UpsertAppSetting(ctx, policy); err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: database, logger: regionTestLogger(), maxRequestBodyBytes: 4096}
	get := httptest.NewRecorder()
	srv.handleSMSSettings(get, httptest.NewRequest(http.MethodGet, "/api/settings/sms", nil))
	var response struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	_, hasEnabled := response.Data["auto_delete_otp_enabled"]
	_, hasTTL := response.Data["auto_delete_otp_ttl_minutes"]
	if get.Code != http.StatusOK || response.Data["auto_clear_modem_storage"] != true || hasEnabled || hasTTL {
		t.Fatalf("expected modem settings with unknown OTP settings omitted, got %d %s", get.Code, get.Body)
	}

	put := httptest.NewRecorder()
	srv.handleSMSSettings(put, httptest.NewRequest(http.MethodPut, "/api/settings/sms", strings.NewReader(`{"auto_delete_otp_enabled":true}`)))
	if put.Code != http.StatusInternalServerError {
		t.Fatalf("enable with unreadable policy returned %d: %s", put.Code, put.Body)
	}
	if err := srv.applySMSOtpRetention(ctx); err == nil {
		t.Fatal("expected pruning to stop on unreadable retention settings")
	}
}

func TestSMSSettingsOTPRetentionLifecycle(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	srv := &Server{store: database, logger: regionTestLogger(), maxRequestBodyBytes: 4096}

	// Default GET reports auto_delete_otp_enabled=false and ttl=60.
	getRec := httptest.NewRecorder()
	srv.handleSMSSettings(getRec, httptest.NewRequest(http.MethodGet, "/api/settings/sms", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, body = %s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		Data struct {
			AutoClearModemStorage   bool `json:"auto_clear_modem_storage"`
			AutoDeleteOTPEnabled    bool `json:"auto_delete_otp_enabled"`
			AutoDeleteOTPTTLMinutes int  `json:"auto_delete_otp_ttl_minutes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if !getResp.Data.AutoClearModemStorage || getResp.Data.AutoDeleteOTPEnabled || getResp.Data.AutoDeleteOTPTTLMinutes != 60 {
		t.Fatalf("unexpected default SMS settings: %+v", getResp.Data)
	}

	// Reject out-of-range TTL before changing any other setting in the same write.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPut, "/api/settings/sms", strings.NewReader(`{"auto_clear_modem_storage":false,"auto_delete_otp_ttl_minutes":1}`))
	badReq.Header.Set("Content-Type", "application/json")
	srv.handleSMSSettings(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid TTL, got %d: %s", badRec.Code, badRec.Body.String())
	}
	if !developer.AutoClearModemStorage(ctx, database) {
		t.Fatal("invalid OTP TTL changed the modem auto-clear setting")
	}

	// Seed an expired OTP and a non-OTP message; enabling auto-delete prunes only the expired OTP.
	old := time.Now().UTC().Add(-2 * time.Hour)
	otpMsg, err := database.SaveSMSMessage(ctx, store.SMSMessage{
		MessageID: "otp-1", DeviceID: "dev1", Peer: "ExampleApp",
		Direction: "inbound", Body: "【ExampleApp】验证码：271828，请勿泄漏。",
		Timestamp: old, CreatedAt: old, UpdatedAt: old,
	})
	if err != nil {
		t.Fatal(err)
	}
	keepMsg, err := database.SaveSMSMessage(ctx, store.SMSMessage{
		MessageID: "keep-1", DeviceID: "dev1", Peer: "ExampleBank",
		Direction: "inbound", Body: "You have added your card ending 1234 to mobile wallet.",
		Timestamp: old, CreatedAt: old, UpdatedAt: old,
	})
	if err != nil {
		t.Fatal(err)
	}

	putRec := httptest.NewRecorder()
	putReq := httptest.NewRequest(
		http.MethodPut,
		"/api/settings/sms",
		strings.NewReader(`{"auto_delete_otp_enabled":true,"auto_delete_otp_ttl_minutes":30}`),
	)
	putReq.Header.Set("Content-Type", "application/json")
	srv.handleSMSSettings(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body = %s", putRec.Code, putRec.Body.String())
	}

	savedCfg, err := developer.AutoDeleteOTP(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	if !savedCfg.Enabled || savedCfg.TTLMinutes != 30 {
		t.Fatalf("saved OTP config = %+v, want enabled=true ttl=30", savedCfg)
	}
	if !developer.AutoClearModemStorage(ctx, database) {
		t.Fatal("partial OTP update must not alter auto_clear_modem_storage")
	}

	if _, err := database.SMSMessage(ctx, otpMsg.ID); err != store.ErrNotFound {
		t.Fatalf("expected expired OTP message to be pruned immediately on enable, err = %v", err)
	}
	if _, err := database.SMSMessage(ctx, keepMsg.ID); err != nil {
		t.Fatalf("expected non-OTP bank card message to remain, err = %v", err)
	}
}

func TestSMSSettingsRollBackMixedUpdateOnDatabaseFailure(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "settings.db")
	database, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(ctx, `
		CREATE TRIGGER reject_otp_setting BEFORE INSERT ON app_settings
		WHEN NEW.key = 'sms.auto_delete_otp'
		BEGIN
			SELECT RAISE(ABORT, 'simulated settings failure');
		END
	`); err != nil {
		t.Fatal(err)
	}

	srv := &Server{store: database, logger: regionTestLogger(), maxRequestBodyBytes: 4096}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/settings/sms",
		strings.NewReader(`{"auto_clear_modem_storage":false,"auto_delete_otp_enabled":true}`))
	srv.handleSMSSettings(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for failed write, got %d: %s", rec.Code, rec.Body)
	}
	if !developer.AutoClearModemStorage(ctx, database) {
		t.Fatal("failed database write changed the modem auto-clear setting")
	}
}

func TestSMSSettingsConcurrentOTPPartialUpdates(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	srv := &Server{store: database, logger: regionTestLogger(), maxRequestBodyBytes: 4096}

	for range 10 {
		reset := httptest.NewRecorder()
		srv.handleSMSSettings(reset, httptest.NewRequest(http.MethodPut, "/api/settings/sms",
			strings.NewReader(`{"auto_delete_otp_enabled":false,"auto_delete_otp_ttl_minutes":60}`)))
		if reset.Code != http.StatusOK {
			t.Fatalf("reset policy returned %d: %s", reset.Code, reset.Body)
		}

		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		for _, body := range []string{`{"auto_delete_otp_enabled":true}`, `{"auto_delete_otp_ttl_minutes":17}`} {
			go func() {
				<-start
				rec := httptest.NewRecorder()
				srv.handleSMSSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings/sms", strings.NewReader(body)))
				results <- rec
			}()
		}
		close(start)
		for range 2 {
			if rec := <-results; rec.Code != http.StatusOK {
				t.Fatalf("partial policy update returned %d: %s", rec.Code, rec.Body)
			}
		}

		saved, err := developer.AutoDeleteOTP(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		if !saved.Enabled || saved.TTLMinutes != 17 {
			t.Fatalf("concurrent successful updates saved %+v, want enabled=true ttl=17", saved)
		}
	}
}
