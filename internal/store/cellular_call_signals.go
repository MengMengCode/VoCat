package store

import (
	"context"
	"time"
)

// HasMatchingVoWiFiIncomingCall checks recent attempts with a known matching
// device, SIM and caller. A missing identity cannot establish a duplicate.
func (s *Store) HasMatchingVoWiFiIncomingCall(ctx context.Context, deviceID, iccid, caller string, from, through time.Time) (bool, error) {
	if deviceID == "" || iccid == "" || caller == "" {
		return false, nil
	}
	var matched bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM (
				SELECT device_id, iccid, caller, environment, received_at
				FROM incoming_calls ORDER BY id DESC LIMIT 200
			) WHERE environment = 'vowifi' AND device_id = ? AND rtrim(iccid, 'Ff') = ?
			  AND ltrim(caller, '+') = ltrim(?, '+') AND received_at BETWEEN ? AND ?
		)
	`, deviceID, iccid, caller, from.UnixMilli(), through.UnixMilli()).Scan(&matched)
	return matched, err
}
