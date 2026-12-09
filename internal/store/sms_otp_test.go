package store

import (
	"context"
	"encoding/json"
	"path/filepath"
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

func TestPruneExpiredVerificationSMSPreservesBinary(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	old := time.Now().Add(-2 * time.Hour)
	for _, test := range []struct {
		encoding string
		deleted  bool
	}{
		{encoding: "gsm7_pdu", deleted: true},
		{encoding: "ucs2_pdu", deleted: true},
		{encoding: "8bit_pdu"},
		{encoding: "wap_push"},
		{encoding: "unknown"},
	} {
		t.Run(test.encoding, func(t *testing.T) {
			extra, err := json.Marshal(map[string]string{"encoding": test.encoding})
			if err != nil {
				t.Fatal(err)
			}
			row, err := database.SaveSMSMessage(ctx, SMSMessage{
				MessageID: test.encoding, DeviceID: "reader", Peer: "service", Direction: "inbound",
				Body: "123456", Timestamp: old, CreatedAt: old, Extra: extra,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.PruneExpiredVerificationSMS(ctx, old, func(body string) bool {
				return body == "123456"
			}); err != nil {
				t.Fatal(err)
			}
			_, err = database.SMSMessage(ctx, row.ID)
			if test.deleted && err != ErrNotFound || !test.deleted && err != nil {
				t.Fatalf("message deletion = %v, want deleted=%v", err, test.deleted)
			}
		})
	}
}

func TestPruneExpiredVerificationSMSPreservesMultipartWithBinarySegment(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	old := time.Now().Add(-2 * time.Hour)
	message := SMSMessage{
		MessageID: ConcatMessageIDPrefix + "mixed", DeviceID: "reader", Peer: "service",
		Source: "ims", Direction: "inbound", Body: "123", PartsTotal: 2, Timestamp: old, CreatedAt: old,
		Extra: json.RawMessage(`{"encoding":"8bit_pdu","concat":{"sequence":1,"total":2}}`),
	}
	if _, err := database.SaveSMSMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	message.Body = "456"
	message.Extra = json.RawMessage(`{"encoding":"gsm7_pdu","concat":{"sequence":2,"total":2}}`)
	saved, err := database.SaveSMSMessage(ctx, message)
	if err != nil || saved.Body != "123456" || !ConcatSMSReadyToNotify(saved.MessageID, saved.Extra) {
		t.Fatalf("assembled message = %+v, %v", saved, err)
	}
	if deleted, err := database.PruneExpiredVerificationSMS(ctx, old, func(string) bool { return true }); err != nil || deleted != 0 {
		t.Fatalf("prune deleted %d mixed multipart messages, error %v", deleted, err)
	}
}

func TestPruneExpiredVerificationSMSPreservesUpdatedRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	old := time.Now().Add(-2 * time.Hour)
	const modemRecordID = "modem:SM:7:1122334455667788"
	message := SMSMessage{
		MessageID: modemRecordID, DeviceID: "reader", ModemIMEI: "12345", ICCID: "card-one", IMSI: "12345678", Peer: "service",
		Source: "cellular_at", Direction: "inbound", Body: "123456", Timestamp: old, CreatedAt: old,
		Extra: json.RawMessage(`{"encoding":"gsm7_pdu"}`),
	}
	initial, err := database.SaveModemSMSMessage(ctx, message, modemRecordID)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := database.PruneExpiredVerificationSMS(ctx, old, func(body string) bool {
		// Model a rescan after the candidate was read, before its deletion.
		message.Body = "ordinary message"
		message.Extra = json.RawMessage(`{"decode_error":"truncated"}`)
		saved, err := database.SaveModemSMSMessage(ctx, message, modemRecordID)
		if err != nil || saved.Message.ID != initial.Message.ID || saved.Suppressed {
			t.Fatalf("modem update = %+v, %v", saved, err)
		}
		return body == "123456"
	})
	if err != nil || deleted != 0 {
		t.Fatalf("prune deleted %d, error %v", deleted, err)
	}
	saved, err := database.SaveModemSMSMessage(ctx, message, modemRecordID)
	if err != nil || saved.Suppressed || saved.Message.ID != initial.Message.ID || saved.Message.Body != message.Body {
		t.Fatalf("rescan did not find updated message: %+v, %v", saved, err)
	}
}

func TestOTPPrunedModemRecordRemainsSuppressedAfterReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "vocat.db")
	database, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	old := time.Now().Add(-2 * time.Hour)
	const modemRecordID = "modem:SM:7:1122334455667788"
	message := SMSMessage{
		MessageID: modemRecordID, DeviceID: "reader", ModemIMEI: "12345", ICCID: "card-one", IMSI: "12345678", Peer: "service",
		Source: "cellular_at", Direction: "inbound", Body: "123456", Timestamp: old, CreatedAt: old,
		Extra: json.RawMessage(`{"encoding":"gsm7_pdu"}`),
	}
	if saved, err := database.SaveModemSMSMessage(ctx, message, modemRecordID); err != nil || !saved.Inserted {
		t.Fatalf("initial modem save = %+v, %v", saved, err)
	}
	if deleted, err := database.PruneExpiredVerificationSMS(ctx, old, func(string) bool { return true }); err != nil || deleted != 1 {
		t.Fatalf("prune deleted %d, error %v", deleted, err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	message.DeviceID = "renamed-reader"
	if saved, err := reopened.SaveModemSMSMessage(ctx, message, modemRecordID); err != nil || !saved.Suppressed || saved.Inserted {
		t.Fatalf("modem rescan after reopening = %+v, %v", saved, err)
	}
	unknown := message
	unknown.ICCID, unknown.IMSI = "", ""
	if saved, err := reopened.SaveModemSMSMessage(ctx, unknown, modemRecordID); err != nil || !saved.Deferred || saved.Inserted {
		t.Fatalf("modem rescan without SIM identity = %+v, %v", saved, err)
	}
	message.ICCID = "card-two"
	if saved, err := reopened.SaveModemSMSMessage(ctx, message, modemRecordID); err != nil || saved.Suppressed || !saved.Inserted {
		t.Fatalf("same modem slot/PDU on a different SIM = %+v, %v", saved, err)
	}
}

func TestOTPPruningPreservesUnknownModemRecords(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	old := time.Now().Add(-2 * time.Hour)
	for _, record := range []SMSMessage{
		{MessageID: "modem:SM:7:1122334455667788", Extra: json.RawMessage(`{"encoding":"gsm7_pdu"}`)},
		{MessageID: "modem:ME:7:1122334455667788"},
	} {
		record.DeviceID, record.ModemIMEI, record.Peer = "reader", "12345", "service"
		record.Source, record.Direction, record.Body = "cellular_at", "inbound", "123456"
		record.Timestamp, record.CreatedAt = old, old
		if _, err := database.SaveModemSMSMessage(ctx, record, record.MessageID); err != nil {
			t.Fatal(err)
		}
	}
	if deleted, err := database.PruneExpiredVerificationSMS(ctx, old, func(string) bool { return true }); err != nil || deleted != 0 {
		t.Fatalf("prune deleted %d with missing metadata, error %v", deleted, err)
	}
}

func TestOTPPrunedModemMemorySurvivesSIMChange(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	old := time.Now().Add(-2 * time.Hour)
	const modemRecordID = "modem:ME:7:1122334455667788"
	message := SMSMessage{
		MessageID: modemRecordID, DeviceID: "reader", ModemIMEI: "12345", Peer: "service", ICCID: "card-one",
		Source: "cellular_at", Direction: "inbound", Body: "123456", Timestamp: old, CreatedAt: old,
		Extra: json.RawMessage(`{"encoding":"gsm7_pdu"}`),
	}
	if _, err := database.SaveModemSMSMessage(ctx, message, modemRecordID); err != nil {
		t.Fatal(err)
	}
	if deleted, err := database.PruneExpiredVerificationSMS(ctx, old, func(string) bool { return true }); err != nil || deleted != 1 {
		t.Fatalf("prune deleted %d, error %v", deleted, err)
	}
	message.ICCID = "card-two"
	if saved, err := database.SaveModemSMSMessage(ctx, message, modemRecordID); err != nil || !saved.Suppressed || saved.Inserted {
		t.Fatalf("modem memory after SIM change = %+v, %v", saved, err)
	}
}
