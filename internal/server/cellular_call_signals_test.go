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
	"vocat/internal/vowifi"
)

type cellularSignalTestController struct {
	fakeDeviceController
	events       chan device.CellularCallSignal
	supportsCLCC bool
	actions      int
}

func (controller *cellularSignalTestController) CellularCallSignals() <-chan device.CellularCallSignal {
	return controller.events
}

func (controller *cellularSignalTestController) SupportsCLCC(context.Context, string) (bool, error) {
	return controller.supportsCLCC, nil
}

func (controller *cellularSignalTestController) ApplyIncomingCellularCallAction(_ context.Context, _ string, _ string, _ int, _ string, _ bool) error {
	controller.actions++
	return nil
}

func (controller *cellularSignalTestController) EndRecordedCellularCall(context.Context, string, string, int, string) error {
	return nil
}

func TestCellularCallSignalWakesMonitorAndFilesShortCalls(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		hasCLCC, flightMode   bool
		wantRows, wantQueries int
		queuedAge             time.Duration
	}{
		{name: "ended before CLCC", hasCLCC: true, wantRows: 1, wantQueries: 1},
		{name: "firmware without CLCC", wantRows: 1},
		{name: "busy monitor retained a queued URC", hasCLCC: true, wantRows: 1, wantQueries: 1, queuedAge: 20 * time.Second},
		{name: "flight mode", hasCLCC: true, flightMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				database, err := store.Open(ctx, ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer database.Close()
				const id = "signal-monitor"
				const iccid = "8901234567890123456"
				if err := database.UpsertDevice(ctx, store.Device{ID: id, Name: "Signal monitor"}); err != nil {
					t.Fatal(err)
				}
				if err := database.SetIncomingCallAction(ctx, iccid, store.IncomingCallReject); err != nil {
					t.Fatal(err)
				}
				queries := 0
				controller := &cellularSignalTestController{
					events:       make(chan device.CellularCallSignal, 4),
					supportsCLCC: tc.hasCLCC,
					fakeDeviceController: fakeDeviceController{
						entry: device.Device{ID: id, Discovered: true, Snapshot: &device.Snapshot{ICCID: iccid, FlightMode: tc.flightMode}},
						atHandler: func(command string) (modem.Response, error) {
							if command != "AT+CLCC" {
								t.Fatalf("unexpected command %q", command)
							}
							queries++
							return modem.Response{Final: "OK"}, nil
						},
					},
				}
				server := &Server{devices: controller, store: database, logger: slog.New(slog.DiscardHandler)}
				go server.StartCellularCallMonitor(ctx)
				defer func() { cancel(); synctest.Wait() }()
				at := time.Now().Add(-tc.queuedAge)
				controller.events <- device.CellularCallSignal{PhysicalID: id, ReceivedAt: at}
				controller.events <- device.CellularCallSignal{PhysicalID: id, ReceivedAt: at, Caller: "+15555550123"}
				controller.events <- device.CellularCallSignal{PhysicalID: id, ReceivedAt: at, Ended: true}
				time.Sleep(2 * cellularSignalBatchWindow)
				synctest.Wait()
				calls, err := database.ListIncomingCalls(ctx, 0, 10)
				if err != nil || len(calls) != tc.wantRows || queries != tc.wantQueries || controller.actions != 0 {
					t.Fatalf("calls=%+v error=%v queries=%d actions=%d", calls, err, queries, controller.actions)
				}
				if tc.wantRows != 0 && (calls[0].Caller != "+15555550123" || calls[0].Status != store.IncomingCallUnsupported) {
					t.Fatalf("unconfirmed call was not recorded with the right caller and status: %+v", calls[0])
				}
			})
		})
	}
}

func TestDualRegisteredCellularCallActsOnlyOnConfirmedDistinctIncomingLeg(t *testing.T) {
	for _, tc := range []struct {
		name, caller, imsCaller string
		withIMS                 bool
		wantActions             int
	}{
		{name: "known caller without matching IMS", caller: "+15555550123", wantActions: 1},
		{name: "same caller on both paths", caller: "+15555550123", imsCaller: "15555550123", withIMS: true},
		{name: "anonymous caller cannot be correlated"},
		{name: "private label cannot be correlated", caller: "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				database, err := store.Open(ctx, ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer database.Close()
				const id = "dual-signal-monitor"
				const iccid = "8901234567890123456"
				if err := database.UpsertDevice(ctx, store.Device{ID: id, Name: "Dual signal monitor", VoWiFiEnabled: true}); err != nil {
					t.Fatal(err)
				}
				if err := database.SetIncomingCallAction(ctx, iccid, store.IncomingCallReject); err != nil {
					t.Fatal(err)
				}
				if tc.withIMS {
					if _, err := database.CreateIncomingCall(ctx, store.IncomingCall{
						DeviceID: id, ICCID: iccid, Caller: tc.imsCaller, ReceivedAt: time.Now(),
						Environment: "vowifi", Action: store.IncomingCallReject, Status: store.IncomingCallReceived,
					}); err != nil {
						t.Fatal(err)
					}
				}
				queries := 0
				controller := &cellularSignalTestController{supportsCLCC: true, fakeDeviceController: fakeDeviceController{
					entry: device.Device{ID: id, Discovered: true, Snapshot: &device.Snapshot{ICCID: iccid}},
					atHandler: func(command string) (modem.Response, error) {
						if command != "AT+CLCC" {
							t.Fatalf("unexpected command %q", command)
						}
						queries++
						return modem.Response{Final: "OK", Lines: []string{`+CLCC: 1,1,4,0,0,"` + tc.caller + `",145`}}, nil
					},
				}}
				server := &Server{devices: controller, store: database, logger: slog.New(slog.DiscardHandler), vowifi: &fakeVoWiFiController{state: vowifi.State{IMSReady: true}}}
				defer server.stopUnobservedCellularCalls(nil)
				server.pollCellularCalls(ctx)
				time.Sleep(2*time.Second + 100*time.Millisecond)
				synctest.Wait()
				calls, err := database.ListIncomingCalls(ctx, 0, 10)
				if err != nil || len(calls) != 1 || controller.actions != tc.wantActions || queries != 1 {
					t.Fatalf("calls=%+v error=%v actions=%d queries=%d", calls, err, controller.actions, queries)
				}
				wantEnvironment := "cellular"
				if tc.withIMS {
					wantEnvironment = "vowifi"
				}
				if calls[0].Environment != wantEnvironment {
					t.Fatalf("call transport=%q, want %q", calls[0].Environment, wantEnvironment)
				}
			})
		})
	}
}
