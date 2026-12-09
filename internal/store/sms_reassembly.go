package store

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"vocat/internal/smsdecode"
)

// ConcatMessageIDPrefix marks the stable message id that ingest points assign to
// every segment of one concatenated (long) SMS. Unlike the per-segment modem/IMS
// ids (which embed a storage slot, PDU hash, or RP reference), this id is shared
// by all segments of the message, so SaveSMSMessage folds them into a single row.
const ConcatMessageIDPrefix = "concat:"

// isConcatSMSMessageID reports whether a message id addresses a whole
// concatenated SMS rather than one physical segment.
func isConcatSMSMessageID(messageID string) bool {
	return strings.HasPrefix(messageID, ConcatMessageIDPrefix)
}

// ConcatSMSReadyToNotify reports whether an inbound SMS row is ready to surface
// to a notification consumer. A plain message is always ready; a concatenated
// (long) SMS row is ready only once every segment has merged (concat_complete).
// Until then consumers should hold the notification but still advance their
// cursor — the completed message re-enters as a fresh durable id.
func ConcatSMSReadyToNotify(messageID string, extra json.RawMessage) bool {
	if !isConcatSMSMessageID(messageID) {
		return true
	}
	document, err := decodeJSONObject(extra)
	if err != nil {
		return false
	}
	complete, _ := document["concat_complete"].(bool)
	return complete
}

// SMSDecodeError exposes safe parser status without exposing raw SMS bytes.
func SMSDecodeError(extra json.RawMessage) string {
	document, err := decodeJSONObject(extra)
	if err != nil {
		return ""
	}
	value, _ := document["decode_error"].(string)
	return strings.TrimSpace(value)
}

func concatSMSKeepsDurableID(extra json.RawMessage) bool {
	document, err := decodeJSONObject(extra)
	if err != nil {
		return false
	}
	keep, _ := document["keep_durable_id_on_rescan"].(bool)
	return keep
}

// StableConcatMessageID builds the message id shared by every segment of one
// concatenated SMS. The UDH concat reference is only unique per sender, so the
// hardware identity and peer scope it; total is folded in to further separate the
// rare reference reuse between two different long messages from the same peer.
// The hardware identity matches the row lookup in saveSMSMessage, so a segment
// always finds the row its siblings started.
func StableConcatMessageID(source, modemIMEI, deviceID, peer string, reference, total int) string {
	return ConcatMessageIDPrefix + source + ":" + smsHardwareKey(modemIMEI, deviceID) + ":" + peer + ":" +
		strconv.Itoa(reference) + ":" + strconv.Itoa(total)
}

// mergeConcatSegment folds one incoming segment into the progressively merged
// body of a concatenated SMS. existingExtra is the stored row's Extra (empty for
// the first segment); segmentBody/segmentExtra are the incoming segment's text
// and Extra, the latter carrying "concat" ({reference,total,sequence}).
//
// Each segment's text is kept under "concat_parts" keyed by its UDH sequence and
// the body is rebuilt by joining the parts in ascending sequence order with no
// separator — exactly how a phone reassembles a long message, and correct for any
// arrival order. The merge is idempotent: redelivering an already-folded sequence
// reports changed=false so callers can skip the write and avoid id churn.
// "concat_complete" flips true once Total segments are present.
func mergeConcatSegment(
	existingExtra json.RawMessage,
	segmentBody string,
	segmentExtra json.RawMessage,
) (body string, extra json.RawMessage, changed bool, err error) {
	segment, err := decodeJSONObject(segmentExtra)
	if err != nil {
		return "", nil, false, fmt.Errorf("decode segment extra: %w", err)
	}
	concat, _ := segment["concat"].(map[string]any)
	sequence := numberAsInt(concat["sequence"])
	total := numberAsInt(concat["total"])
	if sequence < 1 {
		// No usable UDH sequence: keep the incoming segment as the whole body.
		return segmentBody, json.RawMessage(segmentExtra), true, nil
	}

	// Seed the per-segment texts from the previously stored parts so an
	// out-of-order arrival always rebuilds in sequence order.
	parts := map[int]string{}
	decodeErrors := map[string]string{}
	modemRecords := map[string][]string{}
	var existingBinary, existingNonText bool
	if len(existingExtra) > 0 {
		if existing, derr := decodeJSONObject(existingExtra); derr == nil {
			existingBinary, _ = existing["concat_has_binary"].(bool)
			existingEncoding, _ := existing["encoding"].(string)
			existingNonText = !isSMSRetentionTextEncoding(existingEncoding)
			if records, ok := existing["concat_modem_records"].(map[string]any); ok {
				for part, value := range records {
					recordIDs, _ := value.([]any)
					for _, raw := range recordIDs {
						if id, ok := raw.(string); ok {
							modemRecords[part] = append(modemRecords[part], id)
						}
					}
				}
			}
			if storedErrors, ok := existing["concat_decode_errors"].(map[string]any); ok {
				for key, value := range storedErrors {
					if text, ok := value.(string); ok && text != "" {
						decodeErrors[key] = text
					}
				}
			}
			if stored, ok := existing["concat_parts"].(map[string]any); ok {
				for key, value := range stored {
					n, aerr := strconv.Atoi(key)
					if aerr != nil || n < 1 {
						continue
					}
					if text, ok := value.(string); ok {
						parts[n] = text
					}
				}
			}
		}
	}
	// Some IMS stacks hand us a cumulative segment: sequence 2 contains the
	// already-decoded text of sequence 1 followed by its own payload. Keep a
	// snapshot so normalizing that representation remains idempotent on a later
	// redelivery of the same segment.
	previousParts := maps.Clone(parts)
	previousErrors := maps.Clone(decodeErrors)
	if decodeError, _ := segment["decode_error"].(string); decodeError != "" {
		decodeErrors[strconv.Itoa(sequence)] = decodeError
	} else {
		delete(decodeErrors, strconv.Itoa(sequence))
	}
	normalizeCumulativeConcatParts(previousParts)
	parts[sequence] = segmentBody
	normalizeCumulativeConcatParts(parts)
	changed = !maps.Equal(previousParts, parts) || !maps.Equal(previousErrors, decodeErrors)
	part := strconv.Itoa(sequence)
	if previousParts[sequence] != parts[sequence] {
		delete(modemRecords, part)
	}
	if modemRecordID, _ := segment["modem_record_id"].(string); isPhysicalModemSMSRecordID(modemRecordID) {
		if !slices.Contains(modemRecords[part], modemRecordID) {
			modemRecords[part] = append(modemRecords[part], modemRecordID)
			changed = true
		}
	}

	sequences := make([]int, 0, len(parts))
	for n := range parts {
		sequences = append(sequences, n)
	}
	sort.Ints(sequences)

	var joined strings.Builder
	stored := make(map[string]string, len(parts))
	for _, n := range sequences {
		joined.WriteString(parts[n])
		stored[strconv.Itoa(n)] = parts[n]
	}
	complete := total > 0 && len(parts) >= total
	bodyText := joined.String()
	merged := map[string]any{
		"concat":          concat,
		"concat_parts":    stored,
		"concat_received": len(parts),
		"concat_complete": complete,
	}
	if len(modemRecords) > 0 {
		merged["concat_modem_records"] = modemRecords
	}
	segmentEncoding, _ := segment["encoding"].(string)
	segmentNonText := !isSMSRetentionTextEncoding(segmentEncoding)
	if existingBinary || existingNonText || segmentNonText {
		merged["concat_has_binary"] = true
		changed = changed || (!existingBinary && !existingNonText && segmentNonText)
	}
	if len(decodeErrors) > 0 {
		merged["concat_decode_errors"] = decodeErrors
		var descriptions []string
		for _, n := range sequences {
			if text := decodeErrors[strconv.Itoa(n)]; text != "" {
				descriptions = append(descriptions, fmt.Sprintf("part %d: %s", n, text))
			}
		}
		merged["decode_error"] = strings.Join(descriptions, "; ")
	}
	// Preserve non-concat metadata from the latest segment for context.
	for _, key := range []string{"encoding", "storage", "transport", "source", "keep_durable_id_on_rescan"} {
		if value, ok := segment[key]; ok {
			merged[key] = value
		}
	}
	// Concatenated WAP Push MMS notifications arrive as hex 8-bit segments.
	// Decode the joined payload so the inbox and notifications show the
	// subject instead of the raw WSP/MMS bytes. concat_parts stay hex so a
	// later segment can still reassemble.
	if text, ok := smsdecode.DecodeHexDisplayText(bodyText); ok {
		bodyText = text
		merged["encoding"] = "wap_push"
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return "", nil, false, fmt.Errorf("encode merged concat extra: %w", err)
	}
	return bodyText, json.RawMessage(encoded), changed, nil
}

// normalizeCumulativeConcatParts converts cumulative IMS segment bodies back
// into ordinary per-segment bodies. It only removes an exact, non-empty prefix
// assembled from every preceding sequence starting at 1, and only when the
// current value also contains additional text. That deliberately leaves equal
// repeated segments and incomplete/out-of-order prefixes untouched.
func normalizeCumulativeConcatParts(parts map[int]string) {
	var prefix strings.Builder
	for sequence := 1; ; sequence++ {
		text, ok := parts[sequence]
		if !ok {
			return
		}
		assembled := prefix.String()
		if assembled != "" && len(text) > len(assembled) && strings.HasPrefix(text, assembled) {
			text = strings.TrimPrefix(text, assembled)
			parts[sequence] = text
		}
		prefix.WriteString(text)
	}
}
