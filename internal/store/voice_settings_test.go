package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	voiceTestAccount = "aaaaaaaabbbbbbbbccccccccdddddddd"
	voiceTestAudio   = "#!AMR\n\x7c"
)

func beginVoiceCall(t *testing.T, db *Store, at time.Time) int64 {
	t.Helper()
	id, err := db.CreateIncomingCall(t.Context(), IncomingCall{
		DeviceID: "modem", Environment: "vowifi", ReceivedAt: at,
		Action: IncomingCallRecord, Status: IncomingCallRecording,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func saveVoiceRecording(t *testing.T, db *Store, at time.Time) int64 {
	t.Helper()
	id := beginVoiceCall(t, db, at)
	if err := db.CompleteIncomingCall(t.Context(), id, IncomingCallRecorded, []byte(voiceTestAudio)); err != nil {
		t.Fatal(err)
	}
	return id
}

func checkVoiceRecording(t *testing.T, db *Store, id int64, wantAudio bool, status, transcript string) {
	t.Helper()
	ctx := t.Context()
	rows, err := db.ListIncomingCalls(ctx, id+1, 1)
	if err != nil || len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("call %d missing: %v", id, err)
	}
	call := rows[0]
	if call.Status != IncomingCallRecorded || call.HasAudio != wantAudio || call.TranscriptionStatus != status || call.Transcript != transcript {
		t.Fatalf("unexpected call after processing: %+v", call)
	}
	audio, format, err := db.IncomingCallAudio(ctx, id)
	if wantAudio {
		if err != nil || string(audio) != voiceTestAudio || format != "amr" || call.AudioFormat != format {
			t.Fatalf("call %d lost its recording: %v", id, err)
		}
	} else if !errors.Is(err, ErrNotFound) || len(audio) != 0 || call.AudioFormat != "" || call.DurationMS != 0 {
		t.Fatalf("call %d still exposes recording metadata or audio: %v", id, err)
	}
}

func claimVoiceRecording(t *testing.T, db *Store, at time.Time, wantID int64) VoiceJob {
	t.Helper()
	job, err := db.ClaimVoiceJob(t.Context(), at)
	if err != nil || job.ID != wantID || job.Format != "amr" || string(job.Audio) != voiceTestAudio {
		t.Fatalf("claim at %s returned job %d, want %d with intact recording: %v", at, job.ID, wantID, err)
	}
	return job
}

func TestVoiceSettingsRejectInvalidValuesWithoutChangingState(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	settings := VoiceSettings{AudioDays: 3650, HistoryDays: 1, Enabled: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "test-token"); err != nil {
		t.Fatal(err)
	}
	settings.HasToken = true
	for _, tc := range []struct {
		settings VoiceSettings
		token    string
	}{
		{VoiceSettings{AudioDays: -1}, ""},
		{VoiceSettings{AudioDays: 3651}, ""},
		{VoiceSettings{HistoryDays: -1}, ""},
		{VoiceSettings{HistoryDays: 3651}, ""},
		{VoiceSettings{Enabled: true}, ""},
		{VoiceSettings{AccountID: strings.Repeat("z", 32)}, "token"},
		{VoiceSettings{AccountID: voiceTestAccount}, "invalid\nheader"},
		{VoiceSettings{}, "orphan-token"},
	} {
		if err := db.UpdateVoiceSettings(ctx, tc.settings, tc.token); !errors.Is(err, ErrInvalidVoiceSettings) {
			t.Fatalf("expected invalid settings for %+v: %v", tc.settings, err)
		}
	}
	if got, err := db.VoiceSettings(ctx); err != nil || got != settings {
		t.Fatalf("invalid updates changed settings: %+v: %v", got, err)
	}
}

func TestVoiceRetentionAudioExpiryKeepsTranscript(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	settings := VoiceSettings{AudioDays: 30, Enabled: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "test-token"); err != nil {
		t.Fatal(err)
	}

	completed := saveVoiceRecording(t, db, cutoff)
	claimVoiceRecording(t, db, now.Add(-time.Millisecond), completed)
	if err := db.FinishVoiceJob(ctx, completed, "  saved text\n"); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, completed, true, "completed", "saved text")

	processing := saveVoiceRecording(t, db, cutoff)
	claimVoiceRecording(t, db, now.Add(-time.Millisecond), processing)
	pending := saveVoiceRecording(t, db, cutoff)
	fresh := saveVoiceRecording(t, db, cutoff.Add(time.Millisecond))
	// The queue must skip an expired file even before periodic cleanup runs.
	claimVoiceRecording(t, db, now, fresh)
	if err := db.PruneVoiceHistory(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishVoiceJob(ctx, processing, "late result"); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, completed, false, "completed", "saved text")
	checkVoiceRecording(t, db, processing, false, "failed", "")
	checkVoiceRecording(t, db, pending, false, "failed", "")
	checkVoiceRecording(t, db, fresh, true, "processing", "")
	rows, err := db.ListFilteredIncomingCalls(ctx, IncomingCallFilter{Status: IncomingCallRecorded})
	if err != nil || len(rows) != 1 || rows[0].ID != fresh {
		t.Fatalf("recordings filter returned %+v: %v", rows, err)
	}
}

func TestVoiceRetentionHistoryExpiryProtectsActiveCalls(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	settings := VoiceSettings{HistoryDays: 30, Enabled: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "test-token"); err != nil {
		t.Fatal(err)
	}
	expired := saveVoiceRecording(t, db, cutoff)
	claimVoiceRecording(t, db, now.Add(-time.Millisecond), expired)
	if err := db.FinishVoiceJob(ctx, expired, "removed with call"); err != nil {
		t.Fatal(err)
	}
	saveVoiceRecording(t, db, cutoff)
	if _, err := db.ClaimVoiceJob(ctx, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired history offered for transcription: %v", err)
	}
	active := beginVoiceCall(t, db, cutoff.Add(-time.Hour))
	fresh := saveVoiceRecording(t, db, cutoff.Add(time.Millisecond))
	if err := db.PruneVoiceHistory(ctx, now); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListIncomingCalls(ctx, 0, 50)
	if err != nil || len(rows) != 2 || rows[0].ID != fresh || rows[1].ID != active || rows[1].Status != IncomingCallRecording {
		t.Fatalf("wrong survivors at history cutoff: %+v: %v", rows, err)
	}
	if _, _, err := db.IncomingCallAudio(ctx, expired); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired recording returned %v", err)
	}
	checkVoiceRecording(t, db, fresh, true, "pending", "")
	if err := db.CompleteIncomingCall(ctx, active, IncomingCallRecorded, []byte(voiceTestAudio)); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneVoiceHistory(ctx, now.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	rows, err = db.ListIncomingCalls(ctx, 0, 50)
	if err != nil || len(rows) != 0 {
		t.Fatalf("ended calls still retained: %+v: %v", rows, err)
	}
}

func TestVoiceTranscriptionAppliesOnlyToNewCallsOnSameAccount(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	now := time.Now()
	if initial, err := db.VoiceSettings(ctx); err != nil || initial != (VoiceSettings{}) {
		t.Fatalf("unexpected defaults: %+v: %v", initial, err)
	}
	old := saveVoiceRecording(t, db, now)
	ringing := beginVoiceCall(t, db, now)
	settings := VoiceSettings{Enabled: true, DeleteAfter: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "first-token"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteIncomingCall(ctx, ringing, IncomingCallRecorded, []byte(voiceTestAudio)); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, old, true, "", "")
	checkVoiceRecording(t, db, ringing, true, "", "")

	processing := saveVoiceRecording(t, db, now)
	pending := saveVoiceRecording(t, db, now)
	ringing = beginVoiceCall(t, db, now)
	settings.HistoryDays = 3650
	if err := db.UpdateVoiceSettings(ctx, settings, ""); err != nil {
		t.Fatal(err)
	}
	first := claimVoiceRecording(t, db, now, processing)
	if first.AccountID != voiceTestAccount || first.Token != "first-token" {
		t.Fatal("same-account update lost credentials")
	}
	settings.AccountID = strings.Repeat("1", 32)
	if err := db.UpdateVoiceSettings(ctx, settings, ""); !errors.Is(err, ErrInvalidVoiceSettings) {
		t.Fatalf("switched accounts without a new token: %v", err)
	}
	checkVoiceRecording(t, db, pending, true, "pending", "")
	if err := db.UpdateVoiceSettings(ctx, settings, "second-token"); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishVoiceJob(ctx, processing, "response from previous account"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteIncomingCall(ctx, ringing, IncomingCallRecorded, []byte(voiceTestAudio)); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, processing, true, "failed", "")
	checkVoiceRecording(t, db, pending, true, "failed", "")
	checkVoiceRecording(t, db, ringing, true, "", "")

	processing = saveVoiceRecording(t, db, now)
	pending = saveVoiceRecording(t, db, now)
	second := claimVoiceRecording(t, db, now, processing)
	if second.AccountID != settings.AccountID || second.Token != "second-token" {
		t.Fatal("unexpected account or credential on new job")
	}
	settings.Enabled = false
	if err := db.UpdateVoiceSettings(ctx, settings, ""); err != nil {
		t.Fatal(err)
	}
	disabled := saveVoiceRecording(t, db, now)
	settings.Enabled = true
	if err := db.UpdateVoiceSettings(ctx, settings, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishVoiceJob(ctx, processing, "response after opt-out"); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, processing, true, "failed", "")
	checkVoiceRecording(t, db, pending, true, "failed", "")
	checkVoiceRecording(t, db, disabled, true, "", "")
	if _, err := db.ClaimVoiceJob(ctx, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("queued an old recording after re-enabling: %v", err)
	}
	if err := db.UpdateVoiceSettings(ctx, VoiceSettings{}, ""); err != nil {
		t.Fatal(err)
	}
	if cleared, err := db.VoiceSettings(ctx); err != nil || cleared.HasToken || cleared.AccountID != "" {
		t.Fatalf("clearing credentials failed: %v", err)
	}
}

func TestVoiceDeleteOnlyAfterSuccessfulTranscription(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	now := time.Now()
	settings := VoiceSettings{Enabled: true, DeleteAfter: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "test-token"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", " \t\n", "bad\x00text", strings.Repeat("a", 65537)} {
		id := saveVoiceRecording(t, db, now)
		claimVoiceRecording(t, db, now, id)
		if err := db.FinishVoiceJob(ctx, id, invalid); err != nil {
			t.Fatal(err)
		}
		checkVoiceRecording(t, db, id, true, "failed", "")
	}
	interrupted := saveVoiceRecording(t, db, now)
	pending := saveVoiceRecording(t, db, now)
	claimVoiceRecording(t, db, now, interrupted)
	if err := db.FailInterruptedTranscriptions(ctx); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, interrupted, true, "failed", "")
	checkVoiceRecording(t, db, pending, true, "pending", "")
	claimVoiceRecording(t, db, now, pending)
	if err := db.FinishVoiceJob(ctx, pending, "留言"); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneVoiceHistory(ctx, now.Add(4000*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkVoiceRecording(t, db, pending, false, "completed", "留言")
	checkVoiceRecording(t, db, interrupted, true, "failed", "")
}

func TestVoiceDeletionUsesSettingAtTranscriptionCompletion(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, ":memory:")
	settings := VoiceSettings{Enabled: true, AccountID: voiceTestAccount}
	if err := db.UpdateVoiceSettings(ctx, settings, "test-token"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, deleteAfter := range []bool{true, false} {
		id := saveVoiceRecording(t, db, now)
		claimVoiceRecording(t, db, now, id)
		settings.DeleteAfter = deleteAfter
		if err := db.UpdateVoiceSettings(ctx, settings, ""); err != nil {
			t.Fatal(err)
		}
		if err := db.FinishVoiceJob(ctx, id, "message"); err != nil {
			t.Fatal(err)
		}
		checkVoiceRecording(t, db, id, !deleteAfter, "completed", "message")
	}
}

func TestVoiceMigrationFrom32PreservesRecordingAndSequence(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "voice32.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for v := 1; v <= 32; v++ {
		for _, statement := range migrationStatements(v) {
			if _, err := raw.ExecContext(ctx, statement); err != nil {
				t.Fatalf("baseline migration %d: %v", v, err)
			}
		}
	}
	if _, err := raw.ExecContext(ctx, `
        INSERT INTO incoming_calls (id,device_id,iccid,caller,received_at,environment,action,status,audio,audio_format)
        VALUES (17,'modem','8901234567890123456','caller',123456,'cellular','record','recorded',?,'amr')`, []byte(voiceTestAudio)); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"INSERT INTO incoming_calls (id,device_id,received_at,environment,action,status) VALUES (49,'modem',123457,'vowifi','ignore','received')",
		"DELETE FROM incoming_calls WHERE id=49",
		"INSERT INTO incoming_call_policies VALUES ('8901234567890123456','record')",
		"PRAGMA user_version=32",
	} {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db := openTestStore(t, path)
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema %d: %v", version, err)
	}
	checkVoiceRecording(t, db, 17, true, "", "")
	rows, err := db.ListIncomingCalls(ctx, 0, 50)
	if err != nil || len(rows) != 1 || rows[0].Environment != "cellular" || rows[0].Caller != "caller" || rows[0].ReceivedAt.UnixMilli() != 123456 {
		t.Fatalf("migration changed call: %+v: %v", rows, err)
	}
	if action, err := db.IncomingCallAction(ctx, rows[0].ICCID); err != nil || action != IncomingCallRecord {
		t.Fatalf("lost card policy: %s: %v", action, err)
	}
	if id := saveVoiceRecording(t, db, time.Now()); id != 50 {
		t.Fatalf("next ID=%d, want 50 after prior deletion", id)
	}
}
