package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const otpRetentionBatchSize = 200

type otpRetentionCandidate struct {
	id         int64
	messageID  string
	deviceID   string
	modemIMEI  string
	iccid      string
	imsi       string
	direction  string
	source     string
	body       string
	extra      string
	partsTotal int
}

// PruneExpiredVerificationSMS removes completed text messages that match isOTP.
// Both the message timestamp and the original local receipt must be expired.
func (s *Store) PruneExpiredVerificationSMS(ctx context.Context, cutoff time.Time, isOTP func(string) bool) (int64, error) {
	if isOTP == nil {
		return 0, nil
	}
	var cursor, totalDeleted int64
	for {
		candidates, err := s.otpRetentionCandidates(ctx, cutoff.Unix(), cursor)
		if err != nil {
			return totalDeleted, err
		}
		if len(candidates) == 0 {
			return totalDeleted, nil
		}
		cursor = candidates[len(candidates)-1].id
		matches := make(map[int64][]string)
		for _, candidate := range candidates {
			if records, eligible := candidate.modemRecordsForPruning(); eligible && isOTP(candidate.body) {
				matches[candidate.id] = records
			}
		}
		if len(matches) != 0 {
			deleted, err := s.pruneSMSBatch(ctx, cutoff.Unix(), candidates, matches)
			totalDeleted += deleted
			if err != nil {
				return totalDeleted, err
			}
		}
		if len(candidates) < otpRetentionBatchSize {
			return totalDeleted, nil
		}
	}
}

// Release the SQLite connection before inspecting bodies so a large archive
// can be swept in bounded batches without blocking SMS ingest for the sweep.
func (s *Store) otpRetentionCandidates(ctx context.Context, cutoff, cursor int64) ([]otpRetentionCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, message_id, device_id, modem_imei, iccid, imsi, direction, source, body, extra_json, parts_total
		FROM sms_messages
		WHERE id > ? AND direction IN ('inbound', 'received') AND message_time <= ? AND created_at <= ?
		ORDER BY id ASC LIMIT ?
	`, cursor, cutoff, cutoff, otpRetentionBatchSize)
	if err != nil {
		return nil, fmt.Errorf("query candidate OTP SMS: %w", err)
	}
	defer rows.Close()
	var candidates []otpRetentionCandidate
	for rows.Next() {
		var candidate otpRetentionCandidate
		if err := rows.Scan(
			&candidate.id, &candidate.messageID, &candidate.deviceID, &candidate.modemIMEI, &candidate.iccid, &candidate.imsi, &candidate.direction,
			&candidate.source, &candidate.body, &candidate.extra, &candidate.partsTotal,
		); err != nil {
			return nil, fmt.Errorf("scan candidate OTP SMS: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate candidate OTP SMS: %w", err)
	}
	return candidates, nil
}

func (candidate otpRetentionCandidate) modemRecordsForPruning() ([]string, bool) {
	var metadata *struct {
		Encoding     string              `json:"encoding"`
		DecodeError  string              `json:"decode_error"`
		Complete     bool                `json:"concat_complete"`
		HasBinary    bool                `json:"concat_has_binary"`
		ModemRecords map[string][]string `json:"concat_modem_records"`
	}
	if err := json.Unmarshal([]byte(candidate.extra), &metadata); err != nil || metadata == nil ||
		strings.TrimSpace(metadata.DecodeError) != "" || metadata.HasBinary || !isSMSRetentionTextEncoding(metadata.Encoding) {
		return nil, false
	}
	concatenated := isConcatSMSMessageID(candidate.messageID)
	if concatenated && !metadata.Complete {
		return nil, false
	}
	if candidate.source != "cellular_at" {
		return nil, true
	}
	if strings.TrimSpace(metadata.Encoding) == "" {
		return nil, false
	}
	knownSIM := strings.TrimSpace(candidate.iccid) != "" || strings.TrimSpace(candidate.imsi) != ""
	if !concatenated {
		if !isPhysicalModemSMSRecordID(candidate.messageID) ||
			(!knownSIM && modemRecordOnSIM(candidate.messageID)) {
			return nil, false
		}
		return []string{candidate.messageID}, true
	}

	// The concat row ID embeds a slot and UDH reference that can be reused.
	// Persist the physical records instead, after every segment is known.
	var records []string
	for part := 1; part <= candidate.partsTotal; part++ {
		segmentRecords := metadata.ModemRecords[strconv.Itoa(part)]
		if len(segmentRecords) == 0 {
			return nil, false
		}
		for _, recordID := range segmentRecords {
			if !isPhysicalModemSMSRecordID(recordID) || (!knownSIM && modemRecordOnSIM(recordID)) {
				return nil, false
			}
			records = append(records, recordID)
		}
	}
	return records, true
}

func modemRecordOnSIM(recordID string) bool {
	return strings.HasPrefix(recordID, "modem:SM:")
}

func isPhysicalModemSMSRecordID(id string) bool {
	fields := strings.Split(id, ":")
	// Older rows may contain the digest of an empty RawPDU; it cannot
	// identify a physical modem record.
	const emptyPDUDigest = "e3b0c44298fc1c14"
	if len(fields) != 4 || fields[0] != "modem" || (fields[1] != "SM" && fields[1] != "ME") ||
		len(fields[3]) != 16 || fields[3] == emptyPDUDigest {
		return false
	}
	slot, slotErr := strconv.Atoi(fields[2])
	_, digestErr := hex.DecodeString(fields[3])
	return slotErr == nil && slot >= 0 && digestErr == nil
}

func isSMSRetentionTextEncoding(encoding string) bool {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "gsm7_text", "gsm7_pdu", "ucs2_pdu", "utf8_pdu", "gb18030_pdu", "latin1_pdu":
		return true
	default:
		return false
	}
}

func (s *Store) pruneSMSBatch(ctx context.Context, cutoff int64, candidates []otpRetentionCandidate, matches map[int64][]string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin OTP SMS pruning: %w", err)
	}
	defer tx.Rollback()
	var deleted int64
	for _, candidate := range candidates {
		records, ok := matches[candidate.id]
		if !ok {
			continue
		}
		// A modem rescan can replace content or decode metadata under the
		// same row ID. Only remove the snapshot that passed classification.
		result, err := tx.ExecContext(ctx, `
			DELETE FROM sms_messages
			WHERE id = ? AND message_id = ? AND device_id = ? AND modem_imei = ? AND iccid = ? AND imsi = ?
				AND direction = ? AND source = ? AND body = ? AND extra_json = ? AND parts_total = ?
				AND message_time <= ? AND created_at <= ?
		`, candidate.id, candidate.messageID, candidate.deviceID, candidate.modemIMEI, candidate.iccid, candidate.imsi, candidate.direction,
			candidate.source, candidate.body, candidate.extra, candidate.partsTotal, cutoff, cutoff)
		if err != nil {
			return 0, fmt.Errorf("delete expired OTP SMS: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("count expired OTP SMS: %w", err)
		}
		if affected == 0 {
			continue
		}
		for _, recordID := range records {
			var iccid, imsi string
			if modemRecordOnSIM(recordID) {
				iccid, imsi = strings.TrimSpace(candidate.iccid), strings.TrimSpace(candidate.imsi)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sms_pruned_modem_records (hardware_key, modem_record_id, iccid, imsi) VALUES (?, ?, ?, ?)
				ON CONFLICT DO NOTHING
			`, smsHardwareKey(candidate.modemIMEI, candidate.deviceID), recordID, iccid, imsi); err != nil {
				return 0, fmt.Errorf("mark modem SMS as pruned: %w", err)
			}
		}
		deleted += affected
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit OTP SMS pruning: %w", err)
	}
	return deleted, nil
}
