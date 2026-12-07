package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestPruneExpiredVerificationSMS_RespectsSafetyInvariants(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	cutoff := now.Add(-60 * time.Minute)
	expiredTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-15 * time.Minute)

	matchOTP := func(body string) bool {
		return body == "314159" || body == "Verification code: 223606"
	}

	// 1. Expired inbound pure-digit OTP -> MUST be deleted.
	expiredDigits, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m1", DeviceID: "dev1", Peer: "1001",
		Direction: "inbound", Body: "314159",
		Timestamp: expiredTime, CreatedAt: expiredTime, UpdatedAt: expiredTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Expired inbound template OTP -> MUST be deleted.
	expiredTemplate, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m2", DeviceID: "dev1", Peer: "ExampleAuth",
		Direction: "received", Body: "Verification code: 223606",
		Timestamp: expiredTime, CreatedAt: expiredTime, UpdatedAt: expiredTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Fresh inbound OTP within TTL -> MUST be kept.
	freshOTP, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m3", DeviceID: "dev1", Peer: "1001",
		Direction: "inbound", Body: "314159",
		Timestamp: freshTime, CreatedAt: freshTime, UpdatedAt: freshTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Delayed modem sync: old message_time (2h ago), but newly archived created_at (5m ago) -> MUST be kept.
	delayedSyncOTP, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m4", DeviceID: "dev1", Peer: "1001",
		Direction: "inbound", Body: "Verification code: 223606",
		Timestamp: expiredTime, CreatedAt: now.Add(-5 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 5. Outbound pure-digit message -> MUST be kept even when expired.
	outboundDigits, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m5", DeviceID: "dev1", Peer: "10086",
		Direction: "outbound", Body: "314159",
		Timestamp: expiredTime, CreatedAt: expiredTime, UpdatedAt: expiredTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 6. Expired non-OTP message -> MUST be kept.
	normalMsg, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m6", DeviceID: "dev1", Peer: "CarrierInfo",
		Direction: "inbound", Body: "Tips for Using Roaming while abroad",
		Timestamp: expiredTime, CreatedAt: expiredTime, UpdatedAt: expiredTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 7. Expired message with decode_error -> MUST be kept.
	decodeErrMsg, err := database.SaveSMSMessage(ctx, SMSMessage{
		MessageID: "m7", DeviceID: "dev1", Peer: "1001",
		Direction: "inbound", Body: "314159",
		Extra:     json.RawMessage(`{"decode_error":"truncated UCS2"}`),
		Timestamp: expiredTime, CreatedAt: expiredTime, UpdatedAt: expiredTime,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 8. Incomplete concatenated SMS -> MUST be kept.
	var incompleteID int64
	res, err := database.db.ExecContext(ctx, `
		INSERT INTO sms_messages (
			message_id, device_id, peer, direction, body, message_time,
			extra_json, created_at, updated_at
		) VALUES (?, 'dev1', '1001', 'inbound', '314159', ?, '{"concat_complete":false}', ?, ?)
	`, ConcatMessageIDPrefix+"test", expiredTime.Unix(), expiredTime.Unix(), expiredTime.Unix())
	if err != nil {
		t.Fatal(err)
	}
	incompleteID, _ = res.LastInsertId()

	deleted, err := database.PruneExpiredVerificationSMS(ctx, cutoff, matchOTP)
	if err != nil {
		t.Fatalf("PruneExpiredVerificationSMS() error = %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}

	for _, removedID := range []int64{expiredDigits.ID, expiredTemplate.ID} {
		if _, err := database.SMSMessage(ctx, removedID); err != ErrNotFound {
			t.Fatalf("expected message %d to be deleted, err = %v", removedID, err)
		}
	}
	for _, keptID := range []int64{
		freshOTP.ID, delayedSyncOTP.ID, outboundDigits.ID,
		normalMsg.ID, decodeErrMsg.ID, incompleteID,
	} {
		if _, err := database.SMSMessage(ctx, keptID); err != nil {
			t.Fatalf("expected message %d to be retained, err = %v", keptID, err)
		}
	}
}
