package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iniwex5/quectel-qmi-go/pkg/qmi"

	"vocat/internal/modem"
)

// Keep the native WWAN voice interface limited to inspection and handling
// existing calls. VOICE is allocated only when a call operation needs it.
type nativeCellularVoice interface {
	GetAllCallInfo(context.Context) (*qmi.VoiceAllCallInfo, error)
	AnswerCall(context.Context, uint8) (uint8, error)
	EndCall(context.Context, uint8) (uint8, error)
	Close() error
}

type nativeVoiceProvider interface {
	openCellularVoice(context.Context) (nativeCellularVoice, error)
}

func (session *productionQMIRadioSession) openCellularVoice(ctx context.Context) (nativeCellularVoice, error) {
	return qmi.NewVOICEServiceWithContext(ctx, session.client)
}

// Both UIM and VOICE must use the same exclusive QMI port lease.
func (manager *Manager) withNativeCellularVoice(ctx context.Context, candidate modem.Candidate, fn func(qmiRadioSession, nativeCellularVoice) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isNativeQMICandidate(candidate) || manager.qmiRadioOpener == nil {
		return ErrCellularCallControlUnavailable
	}
	radio, err := manager.qmiRadioOpener(ctx, candidate.QMIControl)
	if err != nil {
		return err
	}
	if radio == nil {
		return ErrCellularCallControlUnavailable
	}
	defer radio.Close()
	provider, ok := radio.(nativeVoiceProvider)
	if !ok {
		return ErrCellularCallControlUnavailable
	}
	voice, err := provider.openCellularVoice(ctx)
	if err != nil {
		return err
	}
	if voice == nil {
		return ErrCellularCallControlUnavailable
	}
	defer voice.Close()
	return fn(radio, voice)
}

// QMI VOICE values follow libqmi's qmi-enums-voice.h. The Go bindings
// expose their wire values without named constants.
const (
	qmiVoiceMT      qmi.VoiceCallDirection = 0x02
	qmiVoiceMO      qmi.VoiceCallDirection = 0x01
	qmiVoiceEnded   qmi.VoiceCallState     = 0x09
	qmiCallTypeCS   uint8                  = 0x00
	qmiCallTypeVoIP uint8                  = 0x02
)

func qmiCLCCState(state qmi.VoiceCallState) int {
	switch state {
	case 0x01, 0x04: // originating or call control in progress
		return 2
	case 0x02: // incoming
		return 4
	case 0x03: // conversation
		return 0
	case 0x05: // alerting
		return 3
	case 0x06: // held
		return 1
	case 0x07: // waiting
		return 5
	default:
		// Setup, pre-alerting and disconnecting have no CLCC equivalent.
		// Keep them in the count so they cannot authorize a sole-call action.
		return -1
	}
}

func readNativeCellularCalls(ctx context.Context, voice nativeCellularVoice) ([]cellularCall, error) {
	info, err := voice.GetAllCallInfo(ctx)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, errors.New("QMI VOICE returned an empty response")
	}
	numbers := make(map[uint8]string, len(info.RemotePartyNumbers))
	for _, party := range info.RemotePartyNumbers {
		if _, exists := numbers[party.CallID]; exists {
			return nil, errors.New("QMI VOICE returned duplicate remote numbers")
		}
		number := ""
		// Do not expose a restricted or unavailable calling number. Only
		// dialable digits can be included in the synthetic CLCC text.
		if party.PresentationIndicator == 0 || party.PresentationIndicator == 4 {
			number = strings.TrimSpace(party.Number)
			if number != "" && !decimalDigits(strings.TrimPrefix(number, "+"), 1, 64) {
				return nil, errors.New("QMI VOICE returned an invalid remote number")
			}
		}
		numbers[party.CallID] = number
	}
	calls := make([]cellularCall, 0, len(info.Calls))
	seen := make(map[uint8]bool, len(info.Calls))
	for _, leg := range info.Calls {
		if leg.State == qmiVoiceEnded {
			continue
		}
		if leg.ID == 0 || seen[leg.ID] || (leg.Direction != qmiVoiceMT && leg.Direction != qmiVoiceMO) {
			return nil, errors.New("QMI VOICE returned an invalid call list")
		}
		seen[leg.ID] = true
		calls = append(calls, cellularCall{
			index: int(leg.ID), incoming: leg.Direction == qmiVoiceMT,
			state: qmiCLCCState(leg.State), voice: leg.Type == qmiCallTypeCS || leg.Type == qmiCallTypeVoIP,
			multiparty: leg.Multipart, caller: numbers[leg.ID],
		})
	}
	return calls, nil
}

// NativeCellularCalls presents a CLCC-compatible snapshot to the existing
// cellular monitor even when a native WWAN modem exposes no AT port.
func (manager *Manager) NativeCellularCalls(ctx context.Context, physicalID string) (modem.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	state, err := manager.lookup(physicalID)
	if err != nil {
		return modem.Response{}, err
	}
	if !isNativeQMICandidate(manager.candidateFor(state)) {
		return manager.ExecuteAT(ctx, physicalID, "AT+CLCC")
	}
	unlock, err := manager.lockProfileSwitchRead(ctx, physicalID, state)
	if err != nil {
		return modem.Response{}, err
	}
	defer unlock()
	if err := lockMutexContext(ctx, &state.opMu); err != nil {
		return modem.Response{}, err
	}
	defer state.opMu.Unlock()
	if err := manager.validateActive(physicalID, state); err != nil {
		return modem.Response{}, err
	}
	candidate := manager.candidateFor(state)
	// Some OpenStick kernels expose both wwan0at0 and wwan0qmi0, even
	// when firmware has no AT call-list implementation. Only switch after
	// a definite rejection and a successful QMI query. Never retry an
	// answer or hangup on a second interface.
	if candidate.HasATPort() && !state.useQMIVoice {
		client, err := manager.clientLocked(ctx, state, candidate)
		if err != nil {
			return modem.Response{}, err
		}
		response, err := manager.checkedCellularCallCommand(ctx, client, "AT+CLCC")
		if !definiteATRejection(err) {
			return response, err
		}
	}
	var calls []cellularCall
	err = manager.withNativeCellularVoice(ctx, candidate, func(_ qmiRadioSession, voice nativeCellularVoice) error {
		var readErr error
		calls, readErr = readNativeCellularCalls(ctx, voice)
		return readErr
	})
	if err != nil {
		return modem.Response{}, err
	}
	state.useQMIVoice = true
	response := modem.Response{Command: "AT+CLCC", Final: "OK"}
	for _, call := range calls {
		if call.state < 0 {
			continue
		}
		direction, mode, multiparty := 0, 0, 0
		if call.incoming {
			direction = 1
		}
		if !call.voice {
			mode = 9 // unknown, not an ordinary voice call
		}
		if call.multiparty {
			multiparty = 1
		}
		line := fmt.Sprintf("+CLCC: %d,%d,%d,%d,%d", call.index, direction, call.state, mode, multiparty)
		if call.caller != "" {
			numberType := 129
			if strings.HasPrefix(call.caller, "+") {
				numberType = 145
			}
			line += fmt.Sprintf(",\"%s\",%d", call.caller, numberType)
		}
		response.Lines = append(response.Lines, line)
	}
	return response, nil
}

// applyNativeCellularCallAction runs with the manager's profile and operation
// locks held. Manual actions may select the sole call without a caller/index.
// Both paths require the live subscription to match the expected ICCID.
func (manager *Manager) applyNativeCellularCallAction(ctx context.Context, candidate modem.Candidate, expectedICCID string,
	index int, caller string, callState int, answer, manual bool,
) error {
	expectedICCID = strings.TrimRight(strings.TrimSpace(expectedICCID), "Ff")
	if !decimalDigits(expectedICCID, 18, 22) || index < 0 || index > 255 || (!manual && index == 0) ||
		(answer && callState != 4) || (callState != 4 && callState != 0 && !(manual && callState == -1)) {
		return ErrCellularCallNotMatched
	}
	state, err := manager.lookup(candidate.ID)
	if err != nil {
		return err
	}
	return manager.withNativeCellularVoice(ctx, candidate, func(radio qmiRadioSession, voice nativeCellularVoice) error {
		reader, ok := radio.(nativeQMIICCIDSession)
		if !ok {
			return ErrCellularCallControlUnavailable
		}
		live, err := reader.GetICCID(ctx)
		if err != nil {
			return err
		}
		if parseICCIDIdentifier(modem.Response{Lines: []string{live}}, nil, 18, 22) != expectedICCID {
			return errors.New("cellular call subscription changed")
		}
		calls, err := readNativeCellularCalls(ctx, voice)
		if err != nil {
			return err
		}
		if len(calls) == 0 && !manual && callState == 0 {
			return nil // The recorded call has already ended.
		}
		if len(calls) != 1 {
			return ErrCellularCallNotMatched
		}
		call := calls[0]
		if !call.incoming || !call.voice || call.multiparty || (index != 0 && index != call.index) ||
			((!manual || caller != "") && caller != call.caller) ||
			(callState != -1 && callState != call.state) || (call.state != 0 && call.state != 4) {
			return ErrCellularCallNotMatched
		}
		if err := manager.validateActive(candidate.ID, state); err != nil {
			return err
		}
		current := manager.candidateFor(state)
		if !sameUSBIdentity(candidate, current) || current.QMIControl != candidate.QMIControl || current.USBGeneration != candidate.USBGeneration {
			return ErrCellularCallNotMatched
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		action := voice.EndCall
		if answer {
			action = voice.AnswerCall
		}
		id, err := action(ctx, uint8(call.index))
		if err != nil {
			return err
		}
		if int(id) != call.index {
			return ErrCellularCallNotMatched
		}
		return confirmNativeCellularCall(ctx, voice, call, answer)
	})
}

func confirmNativeCellularCall(ctx context.Context, voice nativeCellularVoice, target cellularCall, answer bool) error {
	for attempt := 0; attempt < 4; attempt++ {
		if attempt != 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		calls, err := readNativeCellularCalls(ctx, voice)
		if err != nil {
			return err
		}
		if !answer {
			present := false
			for _, call := range calls {
				present = present || call.index == target.index
			}
			if !present {
				return nil
			}
			continue
		}
		if len(calls) != 1 || calls[0].index != target.index || calls[0].caller != target.caller ||
			!calls[0].incoming || !calls[0].voice || calls[0].multiparty {
			return ErrCellularCallNotMatched
		}
		if calls[0].state == 0 {
			return nil
		}
	}
	return errors.New("QMI VOICE did not confirm the call action")
}
