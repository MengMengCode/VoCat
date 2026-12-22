package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type MMSStatus string

const (
	MMSPending MMSStatus = "pending"
	MMSReady   MMSStatus = "ready"
	MMSFailed  MMSStatus = "failed"
	MMSExpired MMSStatus = "expired"
)

// MMSMessage tracks the multimedia content announced by one stored SMS.
type MMSMessage struct {
	SMSID           int64
	Status          MMSStatus
	ContentLocation string
	TransactionID   string
	Sender          string
	Subject         string
	Size            int64
	ExpiresAt       time.Time // zero when unknown
	Attempts        int
	NextAttemptAt   time.Time
	Requested       bool   // a person asked for this download
	Reason          string // machine-readable cause of the current state
	Error           string
	Parts           []MMSPart
}

// MMSPart is one piece of retrieved content. Listings leave Data empty.
type MMSPart struct {
	ID          int64
	ContentType string
	Name        string
	Text        string
	Size        int64
	Data        []byte
}

// UntrackedWAPPushSMS returns received WAP Push messages after afterID that
// have no MMS record yet, oldest first.
func (s *Store) UntrackedWAPPushSMS(ctx context.Context, afterID int64, limit int) ([]SMSMessage, error) {
	rows, err := s.db.QueryContext(ctx, smsMessageSelect+`
		WHERE id > ? AND direction IN ('inbound', 'received')
			AND extra_json LIKE '%"wap_push"%'
			AND NOT EXISTS (SELECT 1 FROM mms_messages WHERE sms_id = sms_messages.id)
		ORDER BY id LIMIT ?`, afterID, normalizedLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list WAP Push SMS: %w", err)
	}
	defer rows.Close()
	var values []SMSMessage
	for rows.Next() {
		value, err := scanSMSMessage(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// TrackMMS records an announced message once; an existing record is kept.
func (s *Store) TrackMMS(ctx context.Context, value MMSMessage) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO mms_messages (
			sms_id, status, content_location, transaction_id, sender, subject, size, expires_at, reason
		) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM sms_messages WHERE id = ?)
		ON CONFLICT(sms_id) DO NOTHING`,
		value.SMSID, value.Status, value.ContentLocation, value.TransactionID, value.Sender,
		value.Subject, value.Size, mmsUnix(value.ExpiresAt), value.Reason, value.SMSID)
	if err != nil {
		return fmt.Errorf("track MMS: %w", err)
	}
	return nil
}

const mmsMessageSelect = `SELECT sms_id, status, content_location, transaction_id, sender, subject,
	size, expires_at, attempts, next_attempt_at, requested, reason, error FROM mms_messages`

// DueMMS returns pending downloads whose next attempt is not in the future.
// Downloads a person asked for come first.
func (s *Store) DueMMS(ctx context.Context, now time.Time, limit int) ([]MMSMessage, error) {
	return s.listMMS(ctx, ` WHERE status = 'pending' AND next_attempt_at <= ?
		ORDER BY requested DESC, sms_id DESC LIMIT ?`, now.Unix(), normalizedLimit(limit))
}

func (s *Store) listMMS(ctx context.Context, clause string, arguments ...any) ([]MMSMessage, error) {
	rows, err := s.db.QueryContext(ctx, mmsMessageSelect+clause, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list MMS: %w", err)
	}
	defer rows.Close()
	var values []MMSMessage
	for rows.Next() {
		var value MMSMessage
		var expiresAt, nextAttempt int64
		if err := rows.Scan(&value.SMSID, &value.Status, &value.ContentLocation, &value.TransactionID,
			&value.Sender, &value.Subject, &value.Size, &expiresAt, &value.Attempts, &nextAttempt,
			&value.Requested, &value.Reason, &value.Error); err != nil {
			return nil, fmt.Errorf("scan MMS: %w", err)
		}
		if expiresAt > 0 {
			value.ExpiresAt = time.Unix(expiresAt, 0).UTC()
		}
		value.NextAttemptAt = time.Unix(nextAttempt, 0).UTC()
		values = append(values, value)
	}
	return values, rows.Err()
}

// MMSForSMS returns the MMS records of the given SMS rows, keyed by SMS id,
// with part descriptions but not their data.
func (s *Store) MMSForSMS(ctx context.Context, smsIDs []int64) (map[int64]MMSMessage, error) {
	result := make(map[int64]MMSMessage)
	if len(smsIDs) == 0 {
		return result, nil
	}
	clause := ` WHERE sms_id IN (?` + strings.Repeat(",?", len(smsIDs)-1) + `)`
	arguments := make([]any, len(smsIDs))
	for index, id := range smsIDs {
		arguments[index] = id
	}
	messages, err := s.listMMS(ctx, clause, arguments...)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		result[message.SMSID] = message
	}
	if len(result) == 0 {
		return result, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT sms_id, id, content_type, name, text, length(data) FROM mms_parts`+
		clause+` ORDER BY sms_id, id`, arguments...)
	if err != nil {
		return nil, fmt.Errorf("list MMS parts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var smsID int64
		var part MMSPart
		if err := rows.Scan(&smsID, &part.ID, &part.ContentType, &part.Name, &part.Text, &part.Size); err != nil {
			return nil, fmt.Errorf("scan MMS part: %w", err)
		}
		message := result[smsID]
		message.Parts = append(message.Parts, part)
		result[smsID] = message
	}
	return result, rows.Err()
}

// MMSPart returns one part including its data.
func (s *Store) MMSPart(ctx context.Context, id int64) (MMSPart, error) {
	part := MMSPart{ID: id}
	err := s.db.QueryRowContext(ctx, `SELECT content_type, name, text, data FROM mms_parts WHERE id = ?`, id).
		Scan(&part.ContentType, &part.Name, &part.Text, &part.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return MMSPart{}, ErrNotFound
	}
	if err != nil {
		return MMSPart{}, fmt.Errorf("read MMS part: %w", err)
	}
	part.Size = int64(len(part.Data))
	return part, nil
}

// UpdateMMSProgress stores the outcome of an attempt that retrieved nothing.
func (s *Store) UpdateMMSProgress(ctx context.Context, value MMSMessage) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mms_messages SET
			status = ?, attempts = ?, next_attempt_at = ?, requested = ?, reason = ?, error = ?
		WHERE sms_id = ? AND status <> 'ready'`,
		value.Status, value.Attempts, mmsUnix(value.NextAttemptAt), boolInt(value.Requested),
		value.Reason, value.Error, value.SMSID)
	if err != nil {
		return fmt.Errorf("update MMS: %w", err)
	}
	return nil
}

// RequestMMS queues an immediate download on a person's behalf. ErrNotFound
// means the message has no content left to retrieve.
func (s *Store) RequestMMS(ctx context.Context, smsID int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE mms_messages SET
			status = 'pending', attempts = 0, next_attempt_at = 0, requested = 1, reason = '', error = ''
		WHERE sms_id = ? AND status <> 'ready'`, smsID)
	if err != nil {
		return fmt.Errorf("request MMS: %w", err)
	}
	return requireAffected(result)
}

// CompleteMMS stores retrieved content. ErrNotFound means the message was
// deleted, or completed, while it was downloading.
func (s *Store) CompleteMMS(ctx context.Context, smsID int64, sender, subject string, parts []MMSPart) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin MMS update: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE mms_messages SET status = 'ready', reason = '', error = '', requested = 0,
			sender = CASE WHEN ? <> '' THEN ? ELSE sender END,
			subject = CASE WHEN ? <> '' THEN ? ELSE subject END
		WHERE sms_id = ? AND status <> 'ready'`, sender, sender, subject, subject, smsID)
	if err != nil {
		return fmt.Errorf("complete MMS: %w", err)
	}
	if err := requireAffected(result); err != nil {
		return err
	}
	for _, part := range parts {
		data := part.Data
		if data == nil {
			data = []byte{}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mms_parts (sms_id, content_type, name, text, data)
			VALUES (?, ?, ?, ?, ?)`, smsID, part.ContentType, part.Name, part.Text, data); err != nil {
			return fmt.Errorf("save MMS part: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit MMS update: %w", err)
	}
	return nil
}

func mmsUnix(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.Unix()
}
