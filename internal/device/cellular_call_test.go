package device

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/modem"
)

func TestRawCellularVoiceDialStopsBeforeOpeningModem(t *testing.T) {
	manager := &Manager{}
	for _, execute := range []func(context.Context, string, string) (modem.Response, error){
		manager.ExecuteAT, manager.ExecuteSensitiveAT,
	} {
		_, err := execute(context.Background(), "unused-device", "ATE0D5551234;")
		if !errors.Is(err, modem.ErrOutboundVoiceDisabled) {
			t.Fatalf("voice dial error = %v, want outbound voice disabled", err)
		}
	}
}

const (
	callTestICCID  = "8944100000000000001"
	callTestCaller = "+15555550123"
	callTestRing   = "+CLCC: 1,1,4,0,0,\"+15555550123\",145"
	callTestActive = "+CLCC: 1,1,0,0,0,\"+15555550123\",145"
)

func TestManagerControlsOnlyMatchingIncomingCellularCall(t *testing.T) {
	for _, tc := range []struct {
		name    string
		call    string
		command string
		run     func(*Manager, string) error
	}{
		{
			name: "answer", call: callTestRing, command: "ATA",
			run: func(manager *Manager, id string) error {
				return manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, callTestCaller, true)
			},
		},
		{
			name: "reject", call: callTestRing, command: "AT+CHUP",
			run: func(manager *Manager, id string) error {
				return manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, callTestCaller, false)
			},
		},
		{
			name: "end recording", call: callTestActive, command: "AT+CHUP",
			run: func(manager *Manager, id string) error {
				return manager.EndRecordedCellularCall(context.Background(), id, callTestICCID, 1, callTestCaller)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: []clientStep{
				{command: "AT+CCID", response: okResponse("+CCID: " + callTestICCID + "F")},
				{command: "AT+CLCC", response: okResponse("RING", tc.call)},
				{command: tc.command, response: okResponse()},
			}}
			if tc.command == "AT+CHUP" {
				client.steps = append(client.steps, clientStep{command: "AT+CLCC", response: okResponse()})
			}
			manager, id := newStartedTestManager(t, client)
			if err := tc.run(manager, id); err != nil {
				t.Fatal(err)
			}
			client.assertDone(t)
		})
	}
}

func TestManagerRejectsChangedOrAmbiguousIncomingCellularCall(t *testing.T) {
	for _, tc := range []struct {
		name      string
		iccid     string
		callLines []string
		skipCLCC  bool
		endActive bool
	}{
		{name: "subscription changed", iccid: "8944100000000000002", skipCLCC: true},
		{name: "call no longer exists", iccid: callTestICCID},
		{name: "caller changed", iccid: callTestICCID, callLines: []string{"+CLCC: 1,1,4,0,0,\"+15555550124\",145"}},
		{name: "anonymous live caller", iccid: callTestICCID, callLines: []string{"+CLCC: 1,1,4,0,0"}},
		{name: "index changed", iccid: callTestICCID, callLines: []string{"+CLCC: 2,1,4,0,0,\"+15555550123\",145"}},
		{name: "already active", iccid: callTestICCID, callLines: []string{callTestActive}},
		{name: "still ringing when ending", iccid: callTestICCID, callLines: []string{callTestRing}, endActive: true},
		{name: "outgoing", iccid: callTestICCID, callLines: []string{"+CLCC: 1,0,4,0,0,\"+15555550123\",145"}},
		{name: "waiting", iccid: callTestICCID, callLines: []string{"+CLCC: 1,1,5,0,0,\"+15555550123\",145"}},
		{name: "data", iccid: callTestICCID, callLines: []string{"+CLCC: 1,1,4,1,0,\"+15555550123\",145"}},
		{name: "multiparty", iccid: callTestICCID, callLines: []string{"+CLCC: 1,1,4,0,1,\"+15555550123\",145"}},
		{name: "separate held call", iccid: callTestICCID, callLines: []string{callTestRing, "+CLCC: 2,0,1,0,0"}},
		{name: "separate waiting call when ending", iccid: callTestICCID, callLines: []string{callTestActive, "+CLCC: 2,1,5,0,0"}, endActive: true},
		{name: "malformed call", iccid: callTestICCID, callLines: []string{callTestRing, "+CLCC: malformed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: []clientStep{
				{command: "AT+CCID", response: okResponse("+CCID: " + tc.iccid)},
			}}
			if !tc.skipCLCC {
				client.steps = append(client.steps, clientStep{command: "AT+CLCC", response: okResponse(tc.callLines...)})
			}
			manager, id := newStartedTestManager(t, client)
			var err error
			if tc.endActive {
				err = manager.EndRecordedCellularCall(context.Background(), id, callTestICCID, 1, callTestCaller)
			} else {
				err = manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, callTestCaller, true)
			}
			if err == nil {
				t.Fatal("unsafe cellular call action succeeded")
			}
			client.assertDone(t)
		})
	}
}

func TestManagerCellularCallAllowsOnlyUnchangedAnonymousCall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		line     string
		end      bool
		wantSend bool
	}{
		{name: "answer when no number is supplied", line: "+CLCC: 1,1,4,0,0", wantSend: true},
		{name: "end when no number is supplied", line: "+CLCC: 1,1,0,0,0,\"\",129", end: true, wantSend: true},
		{name: "caller changed from anonymous to known", line: callTestRing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: []clientStep{
				{command: "AT+CCID", response: okResponse("+CCID: " + callTestICCID)},
				{command: "AT+CLCC", response: okResponse(tc.line)},
			}}
			command := "ATA"
			if tc.end {
				command = "AT+CHUP"
			}
			if tc.wantSend {
				client.steps = append(client.steps, clientStep{command: command, response: okResponse()})
				if tc.end {
					client.steps = append(client.steps, clientStep{command: "AT+CLCC", response: okResponse()})
				}
			}
			manager, id := newStartedTestManager(t, client)
			var err error
			if tc.end {
				err = manager.EndRecordedCellularCall(context.Background(), id, callTestICCID, 1, "")
			} else {
				err = manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, "", true)
			}
			if (err == nil) != tc.wantSend {
				t.Fatalf("end=%t, accepted=%t, want %t: %v", tc.end, err == nil, tc.wantSend, err)
			}
			client.assertDone(t)
		})
	}
}

func TestCellularHangupConfirmsFallbackActuallyEndedCall(t *testing.T) {
	failedCHUP := clientStep{command: "AT+CHUP", err: &modem.CommandError{Command: "AT+CHUP", Final: "+CME ERROR: 4"}}
	for _, tc := range []struct {
		name      string
		rest      []clientStep
		wantError string
	}{
		{
			name: "fallback disconnects",
			rest: []clientStep{
				{command: "AT+CLCC", response: okResponse(callTestRing)},
				{command: "ATH", response: okResponse()},
				{command: "AT+CLCC", response: okResponse()},
			},
		},
		{
			name:      "fallback cannot affect a replacement",
			rest:      []clientStep{{command: "AT+CLCC", response: okResponse("+CLCC: 1,1,4,0,0,\"+15555550124\",145")}},
			wantError: "no longer the sole matching",
		},
		{
			name: "ATH acknowledgement without disconnection",
			rest: []clientStep{
				{command: "AT+CLCC", response: okResponse(callTestRing)},
				{command: "ATH", response: okResponse()},
				{command: "AT+CLCC", response: okResponse(callTestRing)},
				{command: "AT+CLCC", response: okResponse(callTestRing)},
				{command: "AT+CLCC", response: okResponse(callTestRing)},
				{command: "AT+CLCC", response: okResponse(callTestRing)},
			},
			wantError: "selected call is still present",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &transcriptClient{steps: append([]clientStep{
					{command: "AT+CLCC", response: okResponse(callTestRing)}, failedCHUP,
				}, tc.rest...)}
				manager, id := newStartedTestManager(t, client)
				err := manager.ApplyManualCellularCallAction(context.Background(), id, 1, false)
				if (tc.wantError == "" && err != nil) || (tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError))) {
					t.Fatalf("hangup error = %v, want %q", err, tc.wantError)
				}
				client.assertDone(t)
			})
		})
	}
}

func TestManualCellularActionRequiresMatchingIndexAndSoleIncomingVoice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index int
		lines []string
	}{
		{name: "wrong call index", index: 2, lines: []string{callTestRing}},
		{name: "another active call", index: 1, lines: []string{callTestRing, "+CLCC: 2,1,0,0,0"}},
		{name: "active data connection", lines: []string{"+CLCC: 1,1,0,1,0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &transcriptClient{steps: []clientStep{{command: "AT+CLCC", response: okResponse(tc.lines...)}}}
			manager, id := newStartedTestManager(t, client)
			if err := manager.ApplyManualCellularCallAction(context.Background(), id, tc.index, false); !errors.Is(err, ErrCellularCallNotMatched) {
				t.Fatalf("manual hangup = %v, want mismatched call", err)
			}
			client.assertDone(t)
		})
	}
}

func TestManualCellularAnswerConfirmsTheSelectedCall(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CLCC", response: okResponse(callTestRing)},
		{command: "ATA", response: okResponse()},
		{command: "AT+CLCC", response: okResponse(callTestActive)},
	}}
	manager, id := newStartedTestManager(t, client)
	if err := manager.ApplyManualCellularCallAction(context.Background(), id, 1, true); err != nil {
		t.Fatal(err)
	}
	client.assertDone(t)
}

func TestManagerCellularCallCommandReportsOnlySafeModemError(t *testing.T) {
	client := &transcriptClient{steps: []clientStep{
		{command: "AT+CCID", response: okResponse("+CCID: " + callTestICCID)},
		{command: "AT+CLCC", response: okResponse(callTestRing)},
		{command: "ATA", response: modem.Response{Final: "+CME ERROR: 3"},
			err: &modem.CommandError{Command: "ATA", Final: "+CME ERROR: 3", Lines: []string{callTestRing}}},
	}}
	manager, id := newStartedTestManager(t, client)
	err := manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, callTestCaller, true)
	var commandErr *modem.CommandError
	if !errors.As(err, &commandErr) || commandErr.Command != "ATA" || commandErr.Final != "+CME ERROR: 3" ||
		strings.Contains(err.Error(), callTestCaller) {
		t.Fatalf("call action error = %v", err)
	}
	client.assertDone(t)
}

func TestManagerCellularCallActionWaitsForSafeOperationSlot(t *testing.T) {
	client := &transcriptClient{}
	manager, id := newStartedTestManager(t, client)
	state, err := manager.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	state.profileSwitchMu.Lock()
	err = manager.ApplyIncomingCellularCallAction(context.Background(), id, callTestICCID, 1, callTestCaller, true)
	state.profileSwitchMu.Unlock()
	if !errors.Is(err, errESIMRecovering) {
		t.Fatalf("call action during profile switch = %v", err)
	}

	state.opMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err = manager.EndRecordedCellularCall(ctx, id, callTestICCID, 1, callTestCaller)
	cancel()
	state.opMu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call action while modem occupied = %v", err)
	}
	client.assertDone(t)
}
