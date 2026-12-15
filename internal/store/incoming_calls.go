package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type IncomingCallAction string

const (
	IncomingCallIgnore IncomingCallAction = "ignore"
	IncomingCallReject IncomingCallAction = "reject"
	IncomingCallRecord IncomingCallAction = "record"
)

func (action IncomingCallAction) Valid() bool {
	return action == IncomingCallIgnore || action == IncomingCallReject || action == IncomingCallRecord
}

type IncomingCallStatus string

const (
	IncomingCallReceived    IncomingCallStatus = "received"
	IncomingCallRejected    IncomingCallStatus = "rejected"
	IncomingCallRecording   IncomingCallStatus = "recording"
	IncomingCallRecorded    IncomingCallStatus = "recorded"
	IncomingCallUnsupported IncomingCallStatus = "unsupported"
	IncomingCallCanceled    IncomingCallStatus = "canceled"
	IncomingCallFailed      IncomingCallStatus = "failed"
)

const maxIncomingCallAudioBytes = 5 * 1024 * 1024

const incomingCallInProgressSQL = `(status='recording' OR (status='received' AND action IN ('reject','record')))`

var ErrIncomingCallInProgress = errors.New("store: incoming call is in progress")

type IncomingCall struct {
	ID                  int64              `json:"id"`
	DeviceID            string             `json:"device_id"`
	ICCID               string             `json:"iccid,omitempty"`
	Caller              string             `json:"caller,omitempty"`
	ReceivedAt          time.Time          `json:"received_at"`
	Environment         string             `json:"environment"`
	Action              IncomingCallAction `json:"action"`
	Status              IncomingCallStatus `json:"status"`
	HasAudio            bool               `json:"has_audio"`
	AudioFormat         string             `json:"audio_format,omitempty"`
	DurationMS          int64              `json:"duration_ms,omitempty"`
	TranscriptionStatus string             `json:"transcription_status,omitempty"`
	Transcript          string             `json:"transcript,omitempty"`
}

// FailInterruptedIncomingRecordings runs when the exclusive server instance
// starts. Opening SQLite from a separate management command must not run it.
func (s *Store) FailInterruptedIncomingRecordings(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE incoming_calls SET status='failed' WHERE `+incomingCallInProgressSQL)
	return err
}

// The call preference is independent of the radio policy and survives automatic
// tasks that temporarily replace or roll back a card's radio settings.
func (s *Store) IncomingCallAction(ctx context.Context, iccid string) (IncomingCallAction, error) {
	var action IncomingCallAction
	err := s.db.QueryRowContext(ctx, `SELECT action FROM incoming_call_policies WHERE iccid = ?`, iccid).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return IncomingCallIgnore, nil
	}
	return action, err
}

func (s *Store) SetIncomingCallAction(ctx context.Context, iccid string, action IncomingCallAction) error {
	iccid = strings.TrimSpace(iccid)
	if iccid == "" || !action.Valid() {
		return errors.New("invalid incoming call policy")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO incoming_call_policies (iccid, action) VALUES (?, ?)
		ON CONFLICT(iccid) DO UPDATE SET action=excluded.action
	`, iccid, action)
	return err
}

func (s *Store) CreateIncomingCall(ctx context.Context, call IncomingCall) (int64, error) {
	if call.ReceivedAt.IsZero() {
		call.ReceivedAt = time.Now()
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO incoming_calls (device_id, iccid, caller, received_at, environment, action, status)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		RETURNING id
	`, call.DeviceID, call.ICCID, call.Caller, call.ReceivedAt.UnixMilli(),
		call.Environment, call.Action, call.Status).Scan(&id)
	return id, err
}

func (s *Store) CompleteIncomingCall(ctx context.Context, id int64, status IncomingCallStatus, audio []byte) error {
	var payload any
	format := ""
	switch status {
	case IncomingCallRejected, IncomingCallUnsupported, IncomingCallCanceled, IncomingCallFailed:
	case IncomingCallRecorded:
		if len(audio) > maxIncomingCallAudioBytes {
			return errors.New("incoming call recording exceeds its size limit")
		}
		switch {
		case len(audio) > 44 && bytes.HasPrefix(audio, []byte("RIFF")) && string(audio[8:12]) == "WAVE":
			format = "wav"
		case len(audio) > len("#!AMR\n") && bytes.HasPrefix(audio, []byte("#!AMR\n")):
			format = "amr"
		case len(audio) > len("#!AMR-WB\n") && bytes.HasPrefix(audio, []byte("#!AMR-WB\n")):
			format = "awb"
		default:
			return errors.New("invalid incoming call recording")
		}
		payload = audio
	default:
		return fmt.Errorf("invalid incoming call result %q", status)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE incoming_calls SET status=?, audio=?, audio_format=?,
			transcription_status=CASE WHEN ?='recorded' AND EXISTS (
				SELECT 1 FROM voice_settings WHERE enabled=1 AND incoming_calls.id > after_call_id
			) THEN 'pending' ELSE '' END
		WHERE id=? AND status IN ('received','recording')
	`, status, payload, format, status, id)
	if err != nil {
		return err
	}
	return requireAffected(result)
}

type IncomingCallFilter struct {
	BeforeID int64
	Limit    int
	DeviceID string
	Query    string
	Status   IncomingCallStatus
}

func (s *Store) ListIncomingCalls(ctx context.Context, beforeID int64, limit int) ([]IncomingCall, error) {
	return s.ListFilteredIncomingCalls(ctx, IncomingCallFilter{BeforeID: beforeID, Limit: limit})
}

var callerSeparators = strings.NewReplacer(" ", "", "(", "", ")", "", "-", "")

func (s *Store) ListFilteredIncomingCalls(ctx context.Context, filter IncomingCallFilter) ([]IncomingCall, error) {
	limit := filter.Limit
	if limit < 1 || limit > 200 {
		limit = 50
	}
	// VoCat's WAV recordings use a 44-byte header and 8 kHz mono PCM16.
	// SQLite length(BLOB) reads the size without loading the recording.
	query := `SELECT id, device_id, iccid, caller, received_at, environment, action, status,
		audio IS NOT NULL, audio_format, transcription_status, transcript,
		CASE WHEN audio_format = 'wav' AND length(audio) > 44 THEN (length(audio) - 44) / 16 ELSE 0 END
		FROM incoming_calls`
	var clauses []string
	var args []any
	if filter.BeforeID > 0 {
		clauses = append(clauses, `id < ?`)
		args = append(args, filter.BeforeID)
	}
	if filter.DeviceID != "" {
		clauses = append(clauses, `device_id = ?`)
		args = append(args, filter.DeviceID)
	}
	if filter.Status != "" {
		clauses = append(clauses, `status = ?`)
		args = append(args, filter.Status)
		if filter.Status == IncomingCallRecorded {
			clauses = append(clauses, `audio IS NOT NULL`)
		}
	}
	if term := strings.TrimSpace(filter.Query); term != "" {
		// instr treats SQL wildcard characters literally. Only phone-like
		// searches get a second comparison against the unformatted caller.
		match := `instr(caller, ?) OR instr(iccid, ?) OR instr(device_id, ?)`
		args = append(args, term, term, term)
		number := callerSeparators.Replace(term)
		if digits := strings.TrimPrefix(number, "+"); digits != "" && strings.Trim(digits, "0123456789") == "" {
			match += ` OR instr(replace(replace(replace(replace(caller, ' ', ''), '(', ''), ')', ''), '-', ''), ?)`
			args = append(args, number)
		}
		clauses = append(clauses, "("+match+")")
	}
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	calls := make([]IncomingCall, 0, limit)
	for rows.Next() {
		var call IncomingCall
		var at int64
		if err := rows.Scan(&call.ID, &call.DeviceID, &call.ICCID, &call.Caller, &at, &call.Environment,
			&call.Action, &call.Status, &call.HasAudio, &call.AudioFormat, &call.TranscriptionStatus, &call.Transcript, &call.DurationMS); err != nil {
			return nil, err
		}
		call.ReceivedAt = time.UnixMilli(at).UTC()
		calls = append(calls, call)
	}
	return calls, rows.Err()
}

func (s *Store) IncomingCallAudio(ctx context.Context, id int64) ([]byte, string, error) {
	var audio []byte
	var format string
	err := s.db.QueryRowContext(ctx, `SELECT audio, audio_format FROM incoming_calls WHERE id = ? AND status = 'recorded' AND audio IS NOT NULL`, id).
		Scan(&audio, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	return audio, format, err
}

func (s *Store) DeleteIncomingCall(ctx context.Context, id int64) error {
	return s.deleteIncomingCall(ctx, id, false)
}

func (s *Store) DeleteIncomingCallAudio(ctx context.Context, id int64) error {
	return s.deleteIncomingCall(ctx, id, true)
}

func (s *Store) deleteIncomingCall(ctx context.Context, id int64, audioOnly bool) error {
	query := `DELETE FROM incoming_calls WHERE id=?`
	if audioOnly {
		// FinishVoiceJob only accepts processing jobs. Invalidate the job
		// together with the audio, leaving an existing transcript intact.
		query = `UPDATE incoming_calls SET audio=NULL, audio_format='',
			transcription_status=CASE WHEN transcription_status='completed' THEN 'completed' ELSE '' END
			WHERE id=? AND audio IS NOT NULL`
	}

	// Keep the guarded write and the reason for a missed row in one transaction.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, query+` AND NOT `+incomingCallInProgressSQL, id)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var busy bool
		check := `SELECT EXISTS(SELECT 1 FROM incoming_calls WHERE id=? AND ` + incomingCallInProgressSQL + `)`
		if err := tx.QueryRowContext(ctx, check, id).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrIncomingCallInProgress
		}
		return ErrNotFound
	}
	return tx.Commit()
}
