package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi/ims"
)

const concurrentCaller = "+15555550123"

type simulatedCallModem struct {
	id, iccid                              string
	sample                                 byte
	mu                                     sync.Mutex
	state                                  string
	blocked                                chan struct{}
	polls, recordings, completed, rejected int
}

func (m *simulatedCallModem) wave() []byte {
	return cellularPCMToWAV(bytes.Repeat([]byte{m.sample, 0, 0, 0}, 64))
}
func (m *simulatedCallModem) setState(state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = state
}

type concurrentCallDevices struct {
	fakeDeviceController
	events chan device.CellularCallSignal
	modems [2]*simulatedCallModem
}

func (c *concurrentCallDevices) CellularCallSignals() <-chan device.CellularCallSignal {
	return c.events
}
func (c *concurrentCallDevices) lookup(id string) *simulatedCallModem {
	for _, m := range c.modems {
		if m.id == id {
			return m
		}
	}
	panic("unexpected modem")
}
func (c *concurrentCallDevices) List() []device.Device {
	var entries []device.Device
	for _, m := range c.modems {
		entry, _ := c.Get(m.id)
		entries = append(entries, entry)
	}
	return entries
}
func (c *concurrentCallDevices) Get(id string) (device.Device, error) {
	m := c.lookup(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	return device.Device{ID: id, Discovered: true, Candidate: modem.Candidate{ID: id, USBGeneration: "gen-" + id}, Snapshot: &device.Snapshot{ICCID: m.iccid}}, nil
}
func (c *concurrentCallDevices) ring(m *simulatedCallModem) {
	c.events <- device.CellularCallSignal{PhysicalID: m.id, USBGeneration: "gen-" + m.id, Caller: concurrentCaller, ReceivedAt: time.Now()}
}

func (c *concurrentCallDevices) ExecuteAT(_ context.Context, id, command string) (modem.Response, error) {
	if command != "AT+CLCC" {
		panic("unexpected command")
	}
	m := c.lookup(id)
	m.mu.Lock()
	m.polls++
	blocked, state := m.blocked, m.state
	m.mu.Unlock()
	if blocked != nil {
		<-blocked
	} // Deliberately ignore cancellation like a stuck USB driver.
	reply := modem.Response{Final: "OK"}
	switch state {
	case "ring":
		reply.Lines = []string{`+CLCC: 1,1,4,0,0,"` + concurrentCaller + `",145`}
	case "active":
		reply.Lines = []string{`+CLCC: 1,1,0,0,0,"` + concurrentCaller + `",145`}
	case "busy":
		return modem.Response{}, errors.New("temporary USB error")
	}
	return reply, nil
}
func (c *concurrentCallDevices) RecordIncomingCellular(ctx context.Context, id, iccid string, index int, caller string, save func([]byte) error) error {
	m := c.lookup(id)
	m.mu.Lock()
	if m.iccid != iccid || index != 1 || caller != concurrentCaller {
		panic("wrong recording target")
	}
	m.recordings++
	m.state = "active"
	m.mu.Unlock()
	<-ctx.Done()
	err := save(m.wave())
	m.mu.Lock()
	m.completed++
	m.mu.Unlock()
	return err
}
func (c *concurrentCallDevices) ApplyIncomingCellularCallAction(_ context.Context, id, iccid string, index int, caller string, answer bool) error {
	m := c.lookup(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.iccid != iccid || index != 1 || caller != concurrentCaller || answer {
		panic("wrong rejection target")
	}
	m.rejected++
	m.state = "ended"
	return nil
}
func (c *concurrentCallDevices) EndRecordedCellularCall(context.Context, string, string, int, string) error {
	panic("unexpected end")
}

func dualCallFixture(t *testing.T, secondAction store.IncomingCallAction) (*Server, *concurrentCallDevices, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	db, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	c := &concurrentCallDevices{events: make(chan device.CellularCallSignal, 10), modems: [2]*simulatedCallModem{
		{id: "dji", iccid: "8900000000000000001", sample: 25, state: "ring"},
		{id: "ec20", iccid: "8900000000000000002", sample: 91, state: "ring"},
	}}
	for i, m := range c.modems {
		action := store.IncomingCallRecord
		if i == 1 {
			action = secondAction
		}
		if err := db.UpsertDevice(ctx, store.Device{ID: m.id, Name: m.id}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetIncomingCallAction(ctx, m.iccid, action); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{devices: c, store: db, logger: slog.New(slog.DiscardHandler)}
	go s.StartCellularCallMonitor(ctx)
	return s, c, func() { cancel(); synctest.Wait(); _ = db.Close() }
}

func checkDualHistory(t *testing.T, s *Server, c *concurrentCallDevices, want map[string]store.IncomingCallStatus) {
	t.Helper()
	ctx := context.Background()
	calls, err := s.store.ListIncomingCalls(ctx, 0, 10)
	if err != nil || len(calls) != len(want) {
		t.Fatalf("history rows=%d want=%d err=%v", len(calls), len(want), err)
	}
	for _, call := range calls {
		m := c.lookup(call.DeviceID)
		if call.Status != want[m.id] || call.ICCID != m.iccid || call.Caller != concurrentCaller {
			t.Fatalf("wrong call assignment or status on %s: %s", m.id, call.Status)
		}
		delete(want, m.id)
		if call.Status == store.IncomingCallRecorded {
			wave, format, err := s.store.IncomingCallAudio(ctx, call.ID)
			if err != nil || format != "wav" || !bytes.Equal(wave, m.wave()) {
				t.Fatalf("incorrect audio for %s", m.id)
			}
		} else if call.HasAudio {
			t.Fatalf("unexpected audio for %s", m.id)
		}
	}
}

func TestConcurrentCellularRingsRecordSeparately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c, closeFixture := dualCallFixture(t, store.IncomingCallRecord)
		defer closeFixture()
		a, b := c.modems[0], c.modems[1]
		c.ring(a)
		c.ring(b)
		c.ring(b)
		c.ring(a)
		time.Sleep(2 * cellularSignalBatchWindow)
		synctest.Wait()
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecording, b.id: store.IncomingCallRecording})
		a.setState("busy")
		b.setState("ended")
		time.Sleep(cellularCallMonitorInterval)
		synctest.Wait()
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecording, b.id: store.IncomingCallRecorded})
		a.setState("ended")
		time.Sleep(cellularCallMonitorInterval)
		synctest.Wait()
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecorded, b.id: store.IncomingCallRecorded})
		for _, m := range c.modems {
			if m.recordings != 1 || m.completed != 1 {
				t.Fatal("duplicate or lost recording", m.id)
			}
		}
	})
}

func TestConcurrentCellularBlockedModemDoesNotDelayPeer(t *testing.T) {
	for _, slow := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			s, c, closeFixture := dualCallFixture(t, store.IncomingCallRecord)
			defer closeFixture()
			a, b := c.modems[slow], c.modems[1-slow]
			a.blocked = make(chan struct{})
			defer close(a.blocked)
			c.ring(a)
			time.Sleep(2 * cellularSignalBatchWindow)
			synctest.Wait()
			if a.polls != 1 {
				t.Fatal("first modem never entered poll")
			}
			c.ring(b)
			time.Sleep(2 * cellularSignalBatchWindow)
			synctest.Wait()
			checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{b.id: store.IncomingCallRecording})
			b.setState("ended")
			time.Sleep(2 * cellularCallMonitorInterval)
			synctest.Wait()
			if a.polls != 1 || a.recordings != 0 || b.completed != 1 {
				t.Fatal("blocked device duplicated a probe or delayed peer cleanup")
			}
			checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{b.id: store.IncomingCallRecorded})
		})
	}
}

func TestConcurrentCellularLateRingSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c, closeFixture := dualCallFixture(t, store.IncomingCallReject)
		defer closeFixture()
		a, b := c.modems[0], c.modems[1]
		a.blocked = make(chan struct{})
		c.ring(a)
		c.ring(b)
		time.Sleep(2 * cellularSignalBatchWindow)
		synctest.Wait()
		c.events <- device.CellularCallSignal{PhysicalID: a.id, USBGeneration: "gen-" + a.id, Ended: true, ReceivedAt: time.Now()}
		synctest.Wait()
		close(a.blocked)
		synctest.Wait()
		if b.rejected != 1 || a.recordings != 0 {
			t.Fatal("acted on an expired snapshot or lost the other rejection")
		}
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallUnsupported, b.id: store.IncomingCallRejected})
	})
}

func TestConcurrentCellularSIMChangeInvalidatesLateResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c, closeFixture := dualCallFixture(t, store.IncomingCallRecord)
		defer closeFixture()
		a, b := c.modems[0], c.modems[1]
		a.blocked = make(chan struct{})
		c.ring(a)
		c.ring(b)
		time.Sleep(2 * cellularSignalBatchWindow)
		synctest.Wait()
		a.mu.Lock()
		original := a.iccid
		a.iccid = "8900000000000000003"
		a.state = "ended"
		a.mu.Unlock()
		close(a.blocked)
		synctest.Wait()
		check := func(bStatus store.IncomingCallStatus) {
			t.Helper()
			calls, err := s.store.ListIncomingCalls(context.Background(), 0, 10)
			if err != nil || len(calls) != 2 {
				t.Fatalf("expected exactly two rows, got %d, err=%v", len(calls), err)
			}
			byDevice := map[string]store.IncomingCall{}
			for _, call := range calls {
				byDevice[call.DeviceID] = call
			}
			if a.recordings != 0 || byDevice[a.id].ICCID != original || byDevice[a.id].Status != store.IncomingCallUnsupported || byDevice[b.id].Status != bStatus {
				t.Fatal("late result crossed a SIM boundary or affected the other modem")
			}
		}
		check(store.IncomingCallRecording)
		b.setState("ended")
		time.Sleep(cellularCallMonitorInterval)
		synctest.Wait()
		check(store.IncomingCallRecorded)
	})
}

func TestConcurrentIMSVoicemailPersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, c, closeFixture := dualCallFixture(t, store.IncomingCallRecord)
		defer closeFixture()
		ctx := context.Background()
		a, b := c.modems[0], c.modems[1]
		a.setState("ended")
		b.setState("ended")
		policy := IncomingIMSCallPolicy(s.store, s.logger)
		var decisions [2]ims.IncomingCallDecision
		var wg sync.WaitGroup
		at := time.Now()
		for i, m := range c.modems {
			wg.Go(func() {
				decisions[i] = policy(ctx, ims.ReceivedCall{DeviceID: m.id, ICCID: m.iccid, Caller: concurrentCaller, CallID: "identical", Timestamp: at})
			})
		}
		wg.Wait()
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecording, b.id: store.IncomingCallRecording})
		for i, m := range c.modems {
			if decisions[i].Action != ims.IncomingCallAnswerAndRecord || decisions[i].Finish == nil {
				t.Fatal("missing SIM decision")
			}
			wg.Go(func() {
				decisions[i].Finish(ctx, ims.IncomingCallResult{Status: ims.IncomingCallRecorded, Audio: m.wave()})
			})
		}
		wg.Wait()
		checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecorded, b.id: store.IncomingCallRecorded})
	})
}

func TestConcurrentCellularPoliciesAndIMSDoNotCollide(t *testing.T) {
	for _, policy := range []store.IncomingCallAction{store.IncomingCallIgnore, store.IncomingCallReject, store.IncomingCallRecord} {
		t.Run(string(policy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, c, closeFixture := dualCallFixture(t, policy)
				defer closeFixture()
				ctx := context.Background()
				a, b := c.modems[0], c.modems[1]
				a.setState("ended")
				d := IncomingIMSCallPolicy(s.store, s.logger)(ctx, ims.ReceivedCall{DeviceID: a.id, ICCID: a.iccid, CallID: "1", Caller: concurrentCaller, Timestamp: time.Now()})
				if d.Action != ims.IncomingCallAnswerAndRecord {
					t.Fatal("IMS policy not applied")
				}
				c.ring(b)
				time.Sleep(2 * cellularSignalBatchWindow)
				synctest.Wait()
				d.Finish(ctx, ims.IncomingCallResult{Status: ims.IncomingCallRecorded, Audio: a.wave()})
				want := store.IncomingCallReceived
				switch policy {
				case store.IncomingCallReject:
					want = store.IncomingCallRejected
					if b.rejected != 1 {
						t.Fatal("wrong reject count")
					}
				case store.IncomingCallRecord:
					b.setState("ended")
					time.Sleep(cellularCallMonitorInterval)
					synctest.Wait()
					want = store.IncomingCallRecorded
				}
				checkDualHistory(t, s, c, map[string]store.IncomingCallStatus{a.id: store.IncomingCallRecorded, b.id: want})
			})
		})
	}
}
