package store

import (
	"errors"
	"testing"
	"time"
)

func TestDeleteIncomingCallIsolatedByID(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	if err := db.UpdateVoiceSettings(ctx, VoiceSettings{Enabled: true, AccountID: voiceTestAccount}, "test-token"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	save := func(device, iccid, message string) int64 {
		t.Helper()
		id, err := db.CreateIncomingCall(ctx, IncomingCall{
			DeviceID: device, ICCID: iccid, Caller: "+18005550100", ReceivedAt: now,
			Environment: "cellular", Action: IncomingCallRecord, Status: IncomingCallRecording,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteIncomingCall(ctx, id, IncomingCallRecorded, []byte(voiceTestAudio)); err != nil {
			t.Fatal(err)
		}
		claimVoiceRecording(t, db, now, id)
		if err := db.FinishVoiceJob(ctx, id, message); err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := save("dji", "8901", "第一条留言")
	b := save("ec20", "8902", "second message")
	if err := db.DeleteIncomingCallAudio(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteIncomingCallAudio(ctx, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing audio: %v", err)
	}
	checkVoiceRecording(t, db, a, false, "completed", "第一条留言")
	checkVoiceRecording(t, db, b, true, "completed", "second message")
	rows, err := db.ListFilteredIncomingCalls(ctx, IncomingCallFilter{Status: IncomingCallRecorded})
	if err != nil || len(rows) != 1 || rows[0].ID != b {
		t.Fatalf("recordings after deleting audio: %+v, %v", rows, err)
	}
	if err := db.DeleteIncomingCall(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.IncomingCallAudio(ctx, b); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read audio of deleted call: %v", err)
	}
	rows, err = db.ListIncomingCalls(ctx, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != a || rows[0].DeviceID != "dji" || rows[0].ICCID != "8901" ||
		rows[0].Caller != "+18005550100" || !rows[0].ReceivedAt.Equal(now) || rows[0].Transcript != "第一条留言" {
		t.Fatalf("unexpected remaining history: %+v, %v", rows, err)
	}
}

func TestDeleteIncomingCallProtectsInProgress(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	for _, tc := range []struct {
		action IncomingCallAction
		status IncomingCallStatus
	}{
		{IncomingCallRecord, IncomingCallRecording},
		{IncomingCallRecord, IncomingCallReceived},
		{IncomingCallReject, IncomingCallReceived},
		{IncomingCallIgnore, IncomingCallReceived},
	} {
		id, err := db.CreateIncomingCall(ctx, IncomingCall{
			DeviceID: "modem", Environment: "vowifi", Action: tc.action, Status: tc.status,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantAfterRestart := IncomingCallFailed
		if tc.action == IncomingCallIgnore {
			wantAfterRestart = IncomingCallReceived
			if err := db.DeleteIncomingCallAudio(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("ignored call has no audio: %v", err)
			}
		} else {
			if err := db.DeleteIncomingCallAudio(ctx, id); !errors.Is(err, ErrIncomingCallInProgress) {
				t.Fatalf("delete audio during %+v: %v", tc, err)
			}
			if err := db.DeleteIncomingCall(ctx, id); !errors.Is(err, ErrIncomingCallInProgress) {
				t.Fatalf("delete call during %+v: %v", tc, err)
			}
		}
		if err := db.FailInterruptedIncomingRecordings(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := db.ListIncomingCalls(ctx, 0, 10)
		if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].Status != wantAfterRestart {
			t.Fatalf("unexpected call after restart for %+v: %+v, %v", tc, rows, err)
		}
		if err := db.DeleteIncomingCall(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeleteIncomingCallCancelsTranscription(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	if err := db.UpdateVoiceSettings(ctx, VoiceSettings{Enabled: true, AccountID: voiceTestAccount}, "test-token"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, state := range []string{"pending", "processing", "failed"} {
		id := saveVoiceRecording(t, db, now)
		if state != "pending" {
			claimVoiceRecording(t, db, now, id)
		}
		if state == "failed" {
			if err := db.FinishVoiceJob(ctx, id, ""); err != nil {
				t.Fatal(err)
			}
		}
		checkVoiceRecording(t, db, id, true, state, "")
		if err := db.DeleteIncomingCallAudio(ctx, id); err != nil {
			t.Fatal(err)
		}
		for _, result := range []string{"late text", ""} {
			if err := db.FinishVoiceJob(ctx, id, result); err != nil {
				t.Fatal(err)
			}
			checkVoiceRecording(t, db, id, false, "", "")
		}
		if _, err := db.ClaimVoiceJob(ctx, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("claimed a job after audio deletion: %v", err)
		}
	}
	id := saveVoiceRecording(t, db, now)
	claimVoiceRecording(t, db, now, id)
	if err := db.DeleteIncomingCall(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishVoiceJob(ctx, id, "late text"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteIncomingCall(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("late callback restored deleted call: %v", err)
	}
}

func TestDeleteIncomingCallAfterExpiry(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	if err := db.UpdateVoiceSettings(ctx, VoiceSettings{AudioDays: 1, HistoryDays: 2}, ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	audioExpired := saveVoiceRecording(t, db, now.Add(-24*time.Hour))
	historyExpired := saveVoiceRecording(t, db, now.Add(-48*time.Hour))
	if err := db.PruneVoiceHistory(ctx, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{audioExpired, historyExpired} {
		if err := db.DeleteIncomingCallAudio(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete expired audio %d: %v", id, err)
		}
	}
	if err := db.DeleteIncomingCall(ctx, historyExpired); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete expired history: %v", err)
	}
	if err := db.DeleteIncomingCall(ctx, audioExpired); err != nil {
		t.Fatal(err)
	}
}
