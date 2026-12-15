package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
)

type VoiceSettings struct {
	AudioDays   int    `json:"audio_retention_days"`
	HistoryDays int    `json:"history_retention_days"`
	DeleteAfter bool   `json:"delete_after_transcription"`
	Enabled     bool   `json:"transcription_enabled"`
	AccountID   string `json:"cloudflare_account_id"`
	HasToken    bool   `json:"has_cloudflare_token"`
}

var ErrInvalidVoiceSettings = errors.New("invalid voice retention or transcription settings")
var voiceAccount = regexp.MustCompile("^[a-fA-F0-9]{32}$")
var voiceToken = regexp.MustCompile("^[A-Za-z0-9_.-]{1,512}$")

func (s *Store) VoiceSettings(ctx context.Context) (VoiceSettings, error) {
	var v VoiceSettings
	err := s.db.QueryRowContext(ctx, `SELECT audio_days,history_days,delete_after,enabled,account_id,token<>'' FROM voice_settings WHERE id=1`).
		Scan(&v.AudioDays, &v.HistoryDays, &v.DeleteAfter, &v.Enabled, &v.AccountID, &v.HasToken)
	return v, err
}

// UpdateVoiceSettings preserves a blank credential only for the same account.
// Clear the account and disable transcription to remove the stored token.
func (s *Store) UpdateVoiceSettings(ctx context.Context, v VoiceSettings, token string) error {
	v.AccountID, token = strings.TrimSpace(v.AccountID), strings.TrimSpace(token)
	if v.AudioDays < 0 || v.AudioDays > 3650 || v.HistoryDays < 0 || v.HistoryDays > 3650 ||
		(v.AccountID != "" && !voiceAccount.MatchString(v.AccountID)) ||
		(token != "" && (!voiceToken.MatchString(token) || v.AccountID == "")) {
		return ErrInvalidVoiceSettings
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var account, previous string
	var enabled bool
	if err = tx.QueryRowContext(ctx, `SELECT account_id,token,enabled FROM voice_settings WHERE id=1`).Scan(&account, &previous, &enabled); err != nil {
		return err
	}
	if token == "" && account == v.AccountID && account != "" {
		token = previous
	}
	if v.Enabled && (token == "" || v.AccountID == "") {
		return ErrInvalidVoiceSettings
	}
	// Do not send existing jobs to a different account or requeue them after
	// opting out. Keep the original recording in either case.
	changed := account != v.AccountID || enabled != v.Enabled
	if changed {
		if _, err = tx.ExecContext(ctx, `UPDATE incoming_calls SET transcription_status='failed'
            WHERE transcription_status IN ('pending','processing')`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE voice_settings SET audio_days=?,history_days=?,delete_after=?,enabled=?,account_id=?,token=?,
        after_call_id=CASE WHEN ? THEN COALESCE((SELECT MAX(id) FROM incoming_calls),0) ELSE after_call_id END WHERE id=1`,
		v.AudioDays, v.HistoryDays, v.DeleteAfter, v.Enabled, v.AccountID, token, changed)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// PruneVoiceHistory expires the entire row first. An independent audio
// deadline only removes the file. A call still recording is never touched.
func (s *Store) PruneVoiceHistory(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var history, audio int
	if err = tx.QueryRowContext(ctx, `SELECT history_days,audio_days FROM voice_settings WHERE id=1`).Scan(&history, &audio); err != nil {
		return err
	}
	cutoff := func(days int) int64 { return now.Add(-time.Duration(days) * 24 * time.Hour).UnixMilli() }
	if history > 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM incoming_calls WHERE received_at<=? AND status<>'recording'`, cutoff(history)); err != nil {
			return err
		}
	}
	if audio > 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE incoming_calls SET audio=NULL,audio_format='',
            transcription_status=CASE WHEN transcription_status IN ('pending','processing') THEN 'failed' ELSE transcription_status END
            WHERE received_at<=? AND status='recorded' AND audio IS NOT NULL`, cutoff(audio)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type VoiceJob struct {
	ID        int64
	AccountID string
	Token     string `json:"-"`
	Format    string
	Audio     []byte `json:"-"`
}

// Do not retry an upload whose final response was lost on restart.
func (s *Store) FailInterruptedTranscriptions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE incoming_calls SET transcription_status='failed' WHERE transcription_status='processing'`)
	return err
}

// ClaimVoiceJob finishes database access before the caller makes a network request.
func (s *Store) ClaimVoiceJob(ctx context.Context, now time.Time) (VoiceJob, error) {
	var j VoiceJob
	err := s.db.QueryRowContext(ctx, `UPDATE incoming_calls SET transcription_status='processing'
        WHERE id=(SELECT c.id FROM incoming_calls c CROSS JOIN voice_settings v
          WHERE c.transcription_status='pending' AND c.audio IS NOT NULL AND v.enabled=1
            AND (v.audio_days=0 OR c.received_at > ?-86400000*v.audio_days)
            AND (v.history_days=0 OR c.received_at > ?-86400000*v.history_days)
          ORDER BY c.id LIMIT 1)
        RETURNING id,audio_format,audio,(SELECT account_id FROM voice_settings),(SELECT token FROM voice_settings)`,
		now.UnixMilli(), now.UnixMilli()).Scan(&j.ID, &j.Format, &j.Audio, &j.AccountID, &j.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	return j, err
}

// An empty or failed recognition must never trigger audio deletion. The
// transcript and any requested removal commit as a single SQL statement.
func (s *Store) FinishVoiceJob(ctx context.Context, id int64, transcript string) error {
	transcript = strings.TrimSpace(transcript)
	if transcript == "" || len(transcript) > 65536 || strings.IndexByte(transcript, 0) >= 0 {
		_, err := s.db.ExecContext(ctx, `UPDATE incoming_calls SET transcription_status='failed' WHERE id=? AND transcription_status='processing'`, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE incoming_calls SET transcript=?,transcription_status='completed',
        audio=CASE WHEN (SELECT delete_after FROM voice_settings) THEN NULL ELSE audio END,
        audio_format=CASE WHEN (SELECT delete_after FROM voice_settings) THEN '' ELSE audio_format END
        WHERE id=? AND transcription_status='processing' AND audio IS NOT NULL AND (SELECT enabled FROM voice_settings)`,
		transcript, id)
	return err
}
