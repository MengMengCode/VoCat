package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"vocat/internal/store"
)

func TestSMSOTPCleanupOnlyDeletesEligibleText(t *testing.T) {
	fixture := newSettingsAPITest(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-2 * time.Hour)
	cases := []struct {
		name       string
		body       string
		extra      json.RawMessage
		wantPruned bool
		id         int64
	}{
		{name: "real OTP", body: "Your verification code is 742309. It expires in 5 minutes.", wantPruned: true},
		{name: "numeric text", body: "345678", extra: json.RawMessage(`{"encoding":"gsm7_pdu"}`), wantPruned: true},
		{name: "billing reminder", body: "账单提醒：账单编号 481257，请在官网查看详情。请勿向他人透露验证码。"},
		{name: "fraud alert", body: "Suspicious login blocked. Never share your verification code. Support case 482901."},
		{name: "reusable entry code", body: "Your door access code is 4829. Keep this code for future visits."},
		{name: "discount", body: "Your discount code is 8246. Use it for 20% off until Friday."},
		{name: "8-bit data", body: "31323334", extra: json.RawMessage(`{"encoding":"8bit_pdu","data_coding_scheme":4}`)},
	}
	for i := range cases {
		c := &cases[i]
		message, err := fixture.database.SaveSMSMessage(ctx, store.SMSMessage{
			MessageID: c.name, DeviceID: "test-device", Peer: "test-sender",
			Direction: "inbound", Body: c.body, Extra: c.extra,
			Timestamp: old, CreatedAt: old, UpdatedAt: old,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.id = message.ID
	}

	response := fixture.request(t, http.MethodPut, "/api/settings/sms", `{"auto_delete_otp_enabled":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("enable cleanup: status %d, body %s", response.Code, response.Body)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := fixture.database.SMSMessage(ctx, c.id)
			if c.wantPruned {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("expected old OTP to be pruned, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("expected original SMS to remain, got %v", err)
			}
		})
	}
}
