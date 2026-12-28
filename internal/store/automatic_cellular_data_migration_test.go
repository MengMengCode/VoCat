package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestMigration34AddsCellularDataTasks(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v33.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	defer raw.Close()
	for version := 1; version <= 33; version++ {
		for _, statement := range migrationStatements(version) {
			if _, err := raw.ExecContext(ctx, statement); err != nil {
				t.Fatalf("schema %d: %v", version, err)
			}
		}
	}
	for _, statement := range []string{
		`PRAGMA user_version = 33`,
		`INSERT INTO devices (id, name, created_at, updated_at) VALUES ('d1', 'D1', 1, 1)`,
		`INSERT INTO automatic_tasks (
			id, name, enabled, device_id, profile_iccid, task_type, environment, interval_days,
			start_date, run_time, timezone, payload_json, next_run_at, created_at, updated_at, revert_profile
		) VALUES (7, 'Kept', 0, 'd1', 'card', 'sms', 'cellular', 3, '2026-10-02', '12:00', 'UTC', '{"phone":"1"}', 1000, 1, 1, 0)`,
		`INSERT INTO automatic_task_runs (task_id, device_id, scheduled_at, status, output, created_at, updated_at)
			VALUES (7, 'd1', 1, 'success', 'old result', 1, 1)`,
		// Deleted IDs must not be reused by the rebuilt AUTOINCREMENT tables.
		`UPDATE sqlite_sequence SET seq = 100 WHERE name IN ('automatic_tasks', 'automatic_task_runs')`,
	} {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	database := openTestStore(t, path)
	kept, err := database.AutomaticTask(ctx, 7)
	if err != nil || kept.Name != "Kept" || kept.Enabled || kept.RevertProfile || kept.IntervalDays != 3 || string(kept.Payload) != `{"phone":"1"}` {
		t.Fatalf("task=%+v error=%v", kept, err)
	}
	runs, err := database.ListAutomaticTaskRuns(ctx, 10)
	if err != nil || len(runs) != 1 || runs[0].TaskID != 7 || runs[0].Output != "old result" {
		t.Fatalf("runs=%+v error=%v", runs, err)
	}

	added := kept
	added.ID, added.Enabled, added.TaskType, added.Payload = 0, true, "cellular_data", []byte(`{"url":"https://example.com/"}`)
	added.NextRunAt = time.Now().Add(-time.Minute)
	added, err = database.SaveAutomaticTask(ctx, added)
	if err != nil || added.ID <= 100 {
		t.Fatalf("added=%+v error=%v", added, err)
	}
	claimed, err := database.ClaimDueAvailableAutomaticTasks(ctx, time.Now(), 10)
	if err != nil || len(claimed) != 1 || claimed[0].TaskID != added.ID || claimed[0].ID <= 100 {
		t.Fatalf("claimed=%+v error=%v", claimed, err)
	}
	var table string
	if err := database.db.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&table); err != sql.ErrNoRows {
		t.Fatalf("foreign key check=%v", err)
	}
	if err := database.DeleteAutomaticTask(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if runs, err = database.ListAutomaticTaskRuns(ctx, 10); err != nil || len(runs) != 1 || runs[0].TaskID != added.ID {
		t.Fatalf("cascade deletion: runs=%+v error=%v", runs, err)
	}
}
