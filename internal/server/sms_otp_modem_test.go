package server

import (
	"testing"
	"time"

	"vocat/internal/developer"
	"vocat/internal/device"
	"vocat/internal/smsdecode"
)

func TestOTPPruningSuppressesPreservedModemRecords(t *testing.T) {
	single, nextSingle := multipartSegment(7, 1, "Your verification code is 123456", nil),
		multipartSegment(7, 1, "A new message", nil)
	single.Concat, nextSingle.Concat = nil, nil
	for _, tc := range []struct {
		name        string
		expired     []device.SMSMessage
		replacement []device.SMSMessage
		wantBody    string
	}{
		{
			name: "single", expired: []device.SMSMessage{single},
			replacement: []device.SMSMessage{nextSingle}, wantBody: "A new message",
		},
		{
			name: "multipart",
			expired: []device.SMSMessage{
				multipartSegment(7, 1, "Your verification code is ", nil),
				multipartSegment(8, 2, "123456", nil),
			},
			replacement: []device.SMSMessage{
				multipartSegment(7, 1, "A new ", nil),
				multipartSegment(8, 2, "multipart message", nil),
			},
			wantBody: "A new multipart message",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMultipartSyncFixture(t, tc.expired...)
			if err := developer.SetAutoClearModemStorage(fixture.ctx, fixture.database, false); err != nil {
				t.Fatal(err)
			}
			if cleared := fixture.scan(); len(cleared) != 0 {
				t.Fatalf("cleared modem slots = %v", cleared)
			}
			rows := fixture.stored()
			if len(rows) != 1 {
				t.Fatalf("stored messages = %+v", rows)
			}
			oldID := rows[0].ID
			cutoff := rows[0].CreatedAt.Add(time.Minute)
			deleted, err := fixture.database.PruneExpiredVerificationSMS(fixture.ctx, cutoff, smsdecode.IsVerificationCodeSMS)
			if err != nil || deleted != 1 {
				t.Fatalf("prune deleted %d, error %v", deleted, err)
			}
			if cleared := fixture.scan(); len(cleared) != 0 || len(fixture.stored()) != 0 {
				t.Fatalf("old OTP survived rescan or modem policy was ignored; cleared %v", cleared)
			}
			if after, err := fixture.database.ListInboundSMSAfterID(fixture.ctx, oldID, 100); err != nil || len(after) != 0 {
				t.Fatalf("rescanned OTP was queued for notification: %+v (%v)", after, err)
			}

			fixture.controller.mu.Lock()
			fixture.controller.storedMessages = tc.replacement
			fixture.controller.mu.Unlock()
			fixture.scan()
			rows = fixture.stored()
			if len(rows) != 1 || rows[0].Body != tc.wantBody || rows[0].ID <= oldID {
				t.Fatalf("new message in reused modem slot was not stored: %+v", rows)
			}
		})
	}
}
