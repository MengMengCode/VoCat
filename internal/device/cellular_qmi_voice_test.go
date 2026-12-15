package device

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/iniwex5/quectel-qmi-go/pkg/qmi"

	"vocat/internal/modem"
)

type fakeCellularVoice struct {
	statuses          []*qmi.VoiceAllCallInfo
	readErr           error
	answerIDs, endIDs []uint8
	replyID           uint8
	closed            int
}

func (voice *fakeCellularVoice) GetAllCallInfo(context.Context) (*qmi.VoiceAllCallInfo, error) {
	if voice.readErr != nil {
		return nil, voice.readErr
	}
	if len(voice.statuses) == 0 {
		return nil, errors.New("unexpected call status read")
	}
	next := voice.statuses[0]
	voice.statuses = voice.statuses[1:]
	return next, nil
}

func (voice *fakeCellularVoice) AnswerCall(_ context.Context, id uint8) (uint8, error) {
	voice.answerIDs = append(voice.answerIDs, id)
	return voice.replyID, nil
}

func (voice *fakeCellularVoice) EndCall(_ context.Context, id uint8) (uint8, error) {
	voice.endIDs = append(voice.endIDs, id)
	return voice.replyID, nil
}

func (voice *fakeCellularVoice) Close() error {
	voice.closed++
	return nil
}

type fakeCellularVoiceRadio struct {
	fakeNativeQMIRegistrationSession
	voice *fakeCellularVoice
	iccid string
}

func (radio *fakeCellularVoiceRadio) GetICCID(context.Context) (string, error) {
	return radio.iccid, nil
}

func (radio *fakeCellularVoiceRadio) openCellularVoice(context.Context) (nativeCellularVoice, error) {
	return radio.voice, nil
}

func nativeCellularFixture(t *testing.T, voice *fakeCellularVoice) (*Manager, modem.Candidate) {
	t.Helper()
	candidate := modem.Candidate{ID: "mhi-wwan0", QMIControl: "/dev/wwan0qmi0"}
	manager, err := NewManager(Options{Discoverer: staticDiscoverer{candidates: []modem.Candidate{candidate}}})
	if err != nil {
		t.Fatal(err)
	}
	radio := &fakeCellularVoiceRadio{voice: voice, iccid: callTestICCID + "F"}
	opened := 0
	manager.qmiRadioOpener = func(_ context.Context, path string) (qmiRadioSession, error) {
		if path != candidate.QMIControl || radio.closeCount != opened {
			t.Fatal("unexpected or nested QMI port lease")
		}
		opened++
		return radio, nil
	}
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = manager.Stop(context.Background())
		if radio.closeCount != opened || voice.closed != opened {
			t.Errorf("sessions opened %d, radio closed %d, voice closed %d", opened, radio.closeCount, voice.closed)
		}
	})
	return manager, candidate
}

func nativeCallSnapshot(state qmi.VoiceCallState) *qmi.VoiceAllCallInfo {
	return &qmi.VoiceAllCallInfo{
		Calls:              []qmi.VoiceCallInfo{{ID: 7, State: state, Direction: 2, Type: 2}},
		RemotePartyNumbers: []qmi.VoiceRemotePartyNumber{{CallID: 7, Number: callTestCaller}},
	}
}

func TestNativeCellularCallsUseQMIWhenATListRejected(t *testing.T) {
	voice := &fakeCellularVoice{statuses: []*qmi.VoiceAllCallInfo{nativeCallSnapshot(2), nativeCallSnapshot(2), nativeCallSnapshot(3)}, replyID: 7}
	manager, candidate := nativeCellularFixture(t, voice)
	at := &transcriptClient{steps: []clientStep{{command: "AT+CLCC", response: modem.Response{Final: "+CME ERROR: 4"}}}}
	manager.mu.Lock()
	state := manager.devices[candidate.ID]
	state.candidate.ATPort = modem.Port{Path: "/dev/wwan0at0"}
	state.client = at
	manager.mu.Unlock()
	ctx := context.Background()
	response, err := manager.NativeCellularCalls(ctx, candidate.ID)
	if err != nil || len(response.Lines) != 1 {
		t.Fatalf("QMI fallback failed: %v", err)
	}
	if err := manager.ApplyIncomingCellularCallAction(ctx, candidate.ID, callTestICCID, 7, callTestCaller, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(voice.answerIDs, []uint8{7}) {
		t.Fatal("wrong QMI answer")
	}
	at.assertDone(t)
}

func TestNativeCellularCallsMapsCLCCWithoutAT(t *testing.T) {
	voice := &fakeCellularVoice{statuses: []*qmi.VoiceAllCallInfo{{
		Calls: []qmi.VoiceCallInfo{
			{ID: 7, State: 2, Direction: 2, Type: 2},
			{ID: 3, State: 7, Direction: 2, Type: 0},
			{ID: 4, State: 3, Direction: 2, Type: 0, Multipart: true},
			{ID: 5, State: 9, Direction: 2, Type: 0},
			{ID: 6, State: 3, Direction: 1, Type: 0},
			{ID: 8, State: 2, Direction: 2, Type: 9},
		},
		RemotePartyNumbers: []qmi.VoiceRemotePartyNumber{
			{CallID: 4, Number: "0123456"},
			{CallID: 3, Number: "private", PresentationIndicator: 1},
			{CallID: 7, Number: callTestCaller},
		},
	}}}
	manager, candidate := nativeCellularFixture(t, voice)
	response, err := manager.NativeCellularCalls(context.Background(), candidate.ID)
	want := []string{
		"+CLCC: 7,1,4,0,0,\"" + callTestCaller + "\",145",
		"+CLCC: 3,1,5,0,0",
		"+CLCC: 4,1,0,0,1,\"0123456\",129",
		"+CLCC: 6,0,0,0,0",
		"+CLCC: 8,1,4,9,0",
	}
	if err != nil || !response.OK() || !slices.Equal(response.Lines, want) || len(voice.answerIDs)+len(voice.endIDs) != 0 {
		t.Fatalf("calls=%v err=%v", response.Lines, err)
	}
}

func TestNativeCellularActionUsesSoleMatchingIncomingCall(t *testing.T) {
	for _, tc := range []struct {
		name           string
		manual, answer bool
		index          int
		callState      int
		states         []qmi.VoiceCallState
	}{
		{"answer", false, true, 7, 4, []qmi.VoiceCallState{2, 2, 3}},
		{"reject", false, false, 7, 4, []qmi.VoiceCallState{2, 8, 9}},
		{"end recording", false, false, 7, 0, []qmi.VoiceCallState{3, 9}},
		{"manual answer", true, true, 0, 4, []qmi.VoiceCallState{2, 3}},
		{"manual hangup", true, false, 0, -1, []qmi.VoiceCallState{3, 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				voice := &fakeCellularVoice{replyID: 7}
				for _, state := range tc.states {
					voice.statuses = append(voice.statuses, nativeCallSnapshot(state))
				}
				manager, candidate := nativeCellularFixture(t, voice)
				ctx := context.Background()
				var err error
				switch {
				case tc.manual:
					manager.mu.Lock()
					manager.devices[candidate.ID].snapshot = &Snapshot{ICCID: callTestICCID}
					manager.mu.Unlock()
					err = manager.ApplyManualCellularCallAction(ctx, candidate.ID, tc.index, tc.answer)
				case tc.callState == 0:
					err = manager.EndRecordedCellularCall(ctx, candidate.ID, callTestICCID, tc.index, callTestCaller)
				default:
					err = manager.ApplyIncomingCellularCallAction(ctx, candidate.ID, callTestICCID, tc.index, callTestCaller, tc.answer)
				}
				want, unexpected := voice.endIDs, voice.answerIDs
				if tc.answer {
					want, unexpected = unexpected, want
				}
				if err != nil || !slices.Equal(want, []uint8{7}) || len(unexpected) != 0 || len(voice.statuses) != 0 {
					t.Fatalf("answer=%v end=%v unread=%d err=%v", voice.answerIDs, voice.endIDs, len(voice.statuses), err)
				}
			})
		})
	}
}

func TestNativeCellularActionRefusesUnsafeTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*qmi.VoiceAllCallInfo)
	}{
		{"outgoing", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].Direction = 1 }},
		{"waiting", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].State = 7 }},
		{"setup", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].State = 10 }},
		{"not voice", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].Type = 9 }},
		{"multiparty", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].Multipart = true }},
		{"changed number", func(c *qmi.VoiceAllCallInfo) { c.RemotePartyNumbers[0].Number = "555" }},
		{"invalid number", func(c *qmi.VoiceAllCallInfo) { c.RemotePartyNumbers[0].Number = "123\"\r\nRING" }},
		{"changed index", func(c *qmi.VoiceAllCallInfo) { c.Calls[0].ID = 9 }},
		{"second leg", func(c *qmi.VoiceAllCallInfo) {
			c.Calls = append(c.Calls, qmi.VoiceCallInfo{ID: 9, Direction: 1, State: 10})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := nativeCallSnapshot(2)
			tc.change(info)
			voice := &fakeCellularVoice{statuses: []*qmi.VoiceAllCallInfo{info}}
			manager, candidate := nativeCellularFixture(t, voice)
			err := manager.applyNativeCellularCallAction(context.Background(), candidate, callTestICCID, 7, callTestCaller, 4, true, false)
			if err == nil || len(voice.answerIDs)+len(voice.endIDs) > 0 {
				t.Fatalf("unsafe action accepted: %v", err)
			}
		})
	}
}

func TestNativeCellularActionChecksSubscriptionAndConfirmsAnswer(t *testing.T) {
	voice := &fakeCellularVoice{replyID: 7, statuses: []*qmi.VoiceAllCallInfo{nativeCallSnapshot(2), nativeCallSnapshot(9)}}
	manager, candidate := nativeCellularFixture(t, voice)
	for _, iccid := range []string{"", "8900000000000000001"} {
		if err := manager.applyNativeCellularCallAction(context.Background(), candidate, iccid, 0, "", 4, true, true); err == nil || len(voice.answerIDs) != 0 || len(voice.statuses) != 2 {
			t.Fatal("manual action bypassed subscription check")
		}
	}
	if err := manager.applyNativeCellularCallAction(context.Background(), candidate, callTestICCID, 0, "", 4, true, false); err == nil || len(voice.answerIDs) != 0 {
		t.Fatal("automatic action accepted wildcard index")
	}
	if err := manager.applyNativeCellularCallAction(context.Background(), candidate, callTestICCID, 7, callTestCaller, 4, true, false); !errors.Is(err, ErrCellularCallNotMatched) || len(voice.answerIDs) != 1 || len(voice.statuses) != 0 {
		t.Fatal("answer not confirmed before reporting success")
	}
}
