package server

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

type recordingTestController struct {
	cellularSignalTestController
	native         bool
	polls, records int
}

func (c *recordingTestController) NativeCellularCalls(context.Context, string) (modem.Response, error) {
	c.polls++
	lines := []string{`+CLCC: 3,0,0,1,0,"",128`}
	if c.polls >= 2 {
		lines = append(lines, `+CLCC: 1,1,4,0,0,"+15555550123",145`)
	}
	return modem.Response{Final: "OK", Lines: lines}, nil
}

func (c *recordingTestController) RecordIncomingCellular(ctx context.Context, id, iccid string, index int, caller string, persist func([]byte) error) error {
	c.records++
	if c.native {
		return device.ErrCellularRecordingUnavailable
	}
	return persist(cellularPCMToWAV([]byte{1, 2, 3, 4}))
}

func TestCellularRingBeforeCallListAndModuleRecording(t *testing.T) {
	for _, kind := range []string{store.DeviceTypePCIeEC20EC25, store.DeviceTypeWiFi410} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				db, err := store.Open(ctx, ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				const id = "modem"
				const iccid = "8901234567890123456"
				if err := db.UpsertDevice(ctx, store.Device{ID: id, DeviceType: kind, Name: id}); err != nil {
					t.Fatal(err)
				}
				if err := db.SetIncomingCallAction(ctx, iccid, store.IncomingCallRecord); err != nil {
					t.Fatal(err)
				}
				c := &recordingTestController{native: kind == store.DeviceTypeWiFi410}
				c.supportsCLCC = true
				c.entry = device.Device{ID: id, Discovered: true, Snapshot: &device.Snapshot{ICCID: iccid}}
				if c.native {
					c.entry.Candidate.QMIControl = "/dev/wwan0qmi0"
				}
				c.atHandler = func(cmd string) (modem.Response, error) {
					if cmd != "AT+CLCC" || c.native {
						t.Fatalf("unexpected AT query %q", cmd)
					}
					return c.NativeCellularCalls(ctx, id)
				}
				s := &Server{devices: c, store: db, logger: slog.New(slog.DiscardHandler)}
				defer s.stopUnobservedCellularCalls(nil)
				s.queueCellularSignal(ctx, device.CellularCallSignal{PhysicalID: id, ReceivedAt: time.Now()})
				s.pollCellularCalls(ctx)
				synctest.Wait()
				time.Sleep(cellularCallMonitorInterval)
				s.pollCellularCalls(ctx)
				synctest.Wait()
				s.pollCellularCalls(ctx)
				synctest.Wait()
				calls, err := db.ListIncomingCalls(ctx, 0, 10)
				if err != nil || len(calls) != 1 || c.records != 1 || c.actions != 0 {
					t.Fatalf("calls=%d records=%d actions=%d err=%v", len(calls), c.records, c.actions, err)
				}
				want := store.IncomingCallRecorded
				if c.native {
					want = store.IncomingCallUnsupported
				}
				if calls[0].Status != want || calls[0].HasAudio == c.native {
					t.Fatalf("got status %s, audio=%t", calls[0].Status, calls[0].HasAudio)
				}
			})
		})
	}
}

func TestVoiceRecordingReservedCommandsAndDedicatedAudio(t *testing.T) {
	for _, cmd := range []string{`AT+QAUDRD=1,"idle.wav",13,0`, "at+qaudrd = 0", "AT+QFREAD=1", `AT+QFDWL="a"`, `ATE0;+QFDWL="b"`} {
		if validateATCommand(cmd, true) == nil {
			t.Errorf("manual recording/transfer allowed for %q", cmd)
		}
	}
	for _, input := range []string{"plughw:CARD=Modem,DEV=0", "hw:2,1", "plughw:USB-1,0"} {
		if !callAudioDevice.MatchString(input) {
			t.Errorf("did not allow %q", input)
		}
	}
	for _, input := range []string{"default", "pulse", "file:abc", "hw:1,0;test", "plughw:CARD=Modem,0"} {
		if callAudioDevice.MatchString(input) {
			t.Errorf("allowed %q", input)
		}
	}
}
