package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	// Reject out-of-range TTL.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPut, "/api/settings/sms", strings.NewReader(`{"auto_delete_otp_ttl_minutes":1}`))
	badReq.Header.Set("Content-Type", "application/json")
	srv.handleSMSSettings(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid TTL, got %d: %s", badRec.Code, badRec.Body.String())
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
