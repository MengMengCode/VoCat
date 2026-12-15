package device

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
	"vocat/internal/pcsc"
)

var (
	ErrCellularCallControlUnavailable = errors.New("cellular call control requires modem call-list support")
	ErrCellularCallNotMatched         = errors.New("the requested call is no longer the sole matching incoming voice call")
)

type cellularCall struct {
	index      int
	incoming   bool
	state      int
	voice      bool
	multiparty bool
	caller     string
}

// ApplyIncomingCellularCallAction controls the sole ringing voice leg after
// verifying that the modem still has the subscription and call observed by the monitor.
func (manager *Manager) ApplyIncomingCellularCallAction(
	ctx context.Context, physicalID, expectedICCID string, index int, caller string, answer bool,
) error {
	return manager.applyObservedCellularCallAction(ctx, physicalID, expectedICCID, index, caller, 4, answer)
}

// EndRecordedCellularCall hangs up only the active incoming call being recorded.
func (manager *Manager) EndRecordedCellularCall(
	ctx context.Context, physicalID, expectedICCID string, index int, caller string,
) error {
	return manager.applyObservedCellularCallAction(ctx, physicalID, expectedICCID, index, caller, 0, false)
}

func (manager *Manager) applyObservedCellularCallAction(
	ctx context.Context, physicalID, expectedICCID string, index int, caller string, callState int, answer bool,
) error {
	expectedICCID = strings.TrimRight(strings.TrimSpace(expectedICCID), "Ff")
	if !decimalDigits(expectedICCID, 18, 22) || index < 1 {
		return errors.New("automated cellular call control requires a known subscription and call index")
	}
	return manager.applyCellularCallAction(ctx, physicalID, expectedICCID, index, strings.TrimSpace(caller), callState, answer)
}

// ApplyManualCellularCallAction controls the sole incoming voice leg. An index
// of zero selects the current call, as used by Telegram's device-level commands.
func (manager *Manager) ApplyManualCellularCallAction(ctx context.Context, physicalID string, index int, answer bool) error {
	callState := -1 // Manual hangup allows the sole active or ringing incoming call.
	if answer {
		callState = 4
	}
	return manager.applyCellularCallAction(ctx, physicalID, "", index, "", callState, answer)
}

func (manager *Manager) applyCellularCallAction(
	ctx context.Context, physicalID, expectedICCID string, index int, caller string, callState int, answer bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := manager.lookup(physicalID)
	if err != nil {
		return err
	}
	unlockProfile, err := manager.lockProfileSwitchRead(ctx, physicalID, state)
	if err != nil {
		return err
	}
	defer unlockProfile()
	if err := lockMutexContext(ctx, &state.opMu); err != nil {
		return err
	}
	defer state.opMu.Unlock()

	return manager.applyCellularCallLocked(ctx, physicalID, state, expectedICCID, index, caller, callState, answer)
}

func (manager *Manager) applyCellularCallLocked(ctx context.Context, physicalID string, state *managedDevice, expectedICCID string, index int, caller string, callState int, answer bool) error {
	if err := manager.validateActive(physicalID, state); err != nil {
		return err
	}
	candidate := manager.candidateFor(state)
	if isNativeQMICandidate(candidate) && (!candidate.HasATPort() || state.useQMIVoice) {
		manual := expectedICCID == ""
		if manual {
			manager.mu.RLock()
			if state.snapshot != nil {
				expectedICCID = strings.TrimRight(strings.TrimSpace(state.snapshot.ICCID), "Ff")
			}
			manager.mu.RUnlock()
		}
		return manager.applyNativeCellularCallAction(ctx, candidate, expectedICCID, index, caller, callState, answer, manual)
	}
	identity := modem.ResolveATProfile(candidate).Identity
	if candidate.HardwareKind == pcsc.HardwareKind || !identity.SupportsCLCC() {
		return ErrCellularCallControlUnavailable
	}
	client, err := manager.clientLocked(ctx, state, candidate)
	if err != nil {
		return fmt.Errorf("open cellular modem: %w", err)
	}
	if expectedICCID != "" {
		liveICCID, err := manager.cellularCallICCID(ctx, candidate, client, identity)
		if err != nil {
			return fmt.Errorf("verify cellular call subscription: %w", err)
		}
		if liveICCID != expectedICCID {
			return errors.New("cellular call subscription changed")
		}
	}
	calls, err := manager.readCellularCalls(ctx, client)
	if err != nil {
		return err
	}
	if len(calls) == 0 && expectedICCID != "" && callState == 0 {
		// The remote party has already ended the recording's call.
		return nil
	}
	if len(calls) != 1 {
		return ErrCellularCallNotMatched
	}
	call := calls[0]
	if !call.incoming || !call.voice || call.multiparty ||
		(index != 0 && index != call.index) ||
		(expectedICCID != "" && call.caller != caller) ||
		(callState >= 0 && call.state != callState) ||
		(callState < 0 && call.state != 0 && call.state != 4) {
		return ErrCellularCallNotMatched
	}
	if err := manager.validateActive(physicalID, state); err != nil {
		return err
	}
	current := manager.candidateFor(state)
	if !sameUSBIdentity(candidate, current) || candidate.USBGeneration != current.USBGeneration ||
		candidate.ATPort.OpenPath() != current.ATPort.OpenPath() || candidate.QMIControl != current.QMIControl {
		return errors.New("cellular modem changed while verifying call state")
	}
	if answer {
		if _, err := manager.checkedCellularCallCommand(ctx, client, "ATA"); err != nil {
			return err
		}
		if expectedICCID != "" {
			return nil // Start recording as soon as the modem accepts the answer.
		}
		return manager.confirmCellularCallAction(ctx, client, call, true)
	}
	return manager.hangupCellularCall(ctx, client, call)
}

func (manager *Manager) hangupCellularCall(ctx context.Context, client modem.Client, call cellularCall) error {
	// ATH can report OK without disconnecting voice under +CVHU. Prefer
	// +CHUP and use ATH only on a definite command rejection, after a recheck.
	_, err := manager.checkedCellularCallCommand(ctx, client, "AT+CHUP")
	var commandErr *modem.CommandError
	if errors.As(err, &commandErr) {
		switch strings.ToUpper(strings.TrimSpace(commandErr.Final)) {
		case "ERROR", "+CME ERROR: 4", "+CME ERROR: OPERATION NOT SUPPORTED":
			calls, readErr := manager.readCellularCalls(ctx, client)
			if readErr != nil {
				return readErr
			}
			if len(calls) == 0 {
				return nil
			}
			if len(calls) != 1 || calls[0] != call {
				return ErrCellularCallNotMatched
			}
			_, err = manager.checkedCellularCallCommand(ctx, client, "ATH")
		case "NO CARRIER":
			err = nil // Still verify the selected call has ended.
		}
	}
	if err != nil {
		return err
	}
	return manager.confirmCellularCallAction(ctx, client, call, false)
}

func (manager *Manager) confirmCellularCallAction(ctx context.Context, client modem.Client, target cellularCall, answer bool) error {
	for attempt := 0; attempt < 4; attempt++ {
		if attempt != 0 {
			delay := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				delay.Stop()
				return ctx.Err()
			case <-delay.C:
			}
		}
		calls, err := manager.readCellularCalls(ctx, client)
		if err != nil {
			return err
		}
		matchingCall := false
		for _, call := range calls {
			if call.index != target.index || call.caller != target.caller || !call.incoming || !call.voice {
				continue
			}
			if answer && call.state == 0 && len(calls) == 1 && !call.multiparty {
				return nil
			}
			matchingCall = true
			break
		}
		if !matchingCall {
			if answer {
				return ErrCellularCallNotMatched
			}
			return nil
		}
	}
	if answer {
		return errors.New("the modem accepted the answer but did not confirm that the call connected")
	}
	return errors.New("the modem accepted the hangup but the selected call is still present")
}

func (manager *Manager) readCellularCalls(ctx context.Context, client modem.Client) ([]cellularCall, error) {
	response, err := manager.checkedCellularCallCommand(ctx, client, "AT+CLCC")
	if err != nil {
		return nil, fmt.Errorf("read cellular call state: %w", err)
	}
	const prefix = "+CLCC:"
	var calls []cellularCall
	for _, line := range response.Lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(line), prefix) || modem.IsPacketDataCLCC(line) {
			continue
		}
		fields := csvValues(strings.TrimSpace(line[len(prefix):]))
		if len(fields) < 5 {
			return nil, errors.New("modem returned an invalid cellular call list")
		}
		values := [5]int{}
		for i := range values {
			value, err := strconv.Atoi(fields[i])
			if err != nil || value < 0 {
				return nil, errors.New("modem returned an invalid cellular call list")
			}
			values[i] = value
		}
		if values[0] == 0 || values[1] > 1 || values[4] > 1 {
			return nil, errors.New("modem returned an invalid cellular call list")
		}
		call := cellularCall{
			index: values[0], incoming: values[1] == 1, state: values[2],
			voice: values[3] == 0, multiparty: values[4] == 1,
		}
		if len(fields) > 5 {
			call.caller = fields[5]
		}
		calls = append(calls, call)
	}
	return calls, nil
}

func (manager *Manager) cellularCallICCID(ctx context.Context, candidate modem.Candidate, client modem.Client, identity modem.IdentityATProfile) (string, error) {
	if isNativeQMICandidate(candidate) {
		return manager.readNativeQMIICCID(ctx, candidate)
	}
	var lastErr error
	for _, command := range identity.ICCIDCommands() {
		response, err := manager.checkedCellularCallCommand(ctx, client, command)
		if err != nil {
			// Try another vendor query only after a definite AT rejection.
			if !definiteATRejection(err) {
				return "", err
			}
			lastErr = err
			continue
		}
		if iccid := parseICCIDIdentifier(response, iccidResponsePrefixes, 18, 22); iccid != "" {
			return iccid, nil
		}
		lastErr = fmt.Errorf("%s returned no valid ICCID", command)
	}
	if lastErr == nil {
		lastErr = errors.New("modem has no ICCID query")
	}
	return "", lastErr
}

func (manager *Manager) checkedCellularCallCommand(ctx context.Context, client modem.Client, command string) (modem.Response, error) {
	if err := ctx.Err(); err != nil {
		return modem.Response{}, err
	}
	response, err := manager.command(ctx, client, command)
	var commandErr *modem.CommandError
	if errors.As(err, &commandErr) {
		// The command final is useful for diagnosis. Response lines can
		// contain the caller's number or the subscription identifier.
		return response, &modem.CommandError{Command: command, Final: commandErr.Final}
	}
	if err == nil && !response.OK() {
		final := strings.TrimSpace(response.Final)
		if final == "" {
			final = "missing final response"
		}
		err = &modem.CommandError{Command: command, Final: final}
	}
	return response, err
}
