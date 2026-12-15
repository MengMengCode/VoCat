package server

import (
	"context"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi/integration"
)

type cellularTarget struct {
	key    cellularIncomingKey
	entry  device.Device
	config store.Device
}

func cellularICCID(entry device.Device) string {
	if entry.Snapshot == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(entry.Snapshot.ICCID), "Ff")
}

func cellularSource(entry device.Device, config store.Device) cellularIncomingKey {
	return cellularIncomingKey{physicalID: entry.ID, deviceID: config.ID, generation: entry.Candidate.USBGeneration, iccid: cellularICCID(entry)}
}

func cellularRadioOff(entry device.Device) bool {
	return entry.Snapshot != nil && (entry.Snapshot.FlightMode || entry.Snapshot.RadioOff)
}

// Resolve every configured modem against the same discovery snapshot. A live
// IMEI takes precedence over reused Linux device nodes. If two configurations
// resolve to one physical modem neither may answer on behalf of the other.
func (s *Server) cellularTargets(ctx context.Context) (map[string]cellularTarget, error) {
	configs, err := s.store.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]cellularTarget)
	if s.devices == nil {
		return targets, nil
	}
	entries := s.devices.List()
	claimed := make(map[string]bool)
	for _, config := range configs {
		kind := store.NormalizeDeviceType(config.DeviceType)
		if kind == store.DeviceTypeUSBSIMReader {
			continue
		}
		entry, err := integration.MatchPhysicalDevice(config, entries)
		if err != nil || entry.ID == "" || cellularRadioOff(entry) {
			continue
		}
		if config.ModemIMEI != "" && entry.Snapshot != nil && entry.Snapshot.IMEI != "" && config.ModemIMEI != entry.Snapshot.IMEI {
			continue
		}
		if kind == store.DeviceTypeWiFi410 && !entry.Candidate.HasATPort() {
			if _, ok := s.devices.(nativeCallReader); !ok || entry.Candidate.QMIControl == "" {
				continue
			}
		}
		if claimed[entry.ID] {
			delete(targets, entry.ID)
			continue
		}
		claimed[entry.ID] = true
		targets[entry.ID] = cellularTarget{key: cellularSource(entry, config), entry: entry, config: config}
	}
	return targets, nil
}

// Only the monitor loop owns the tracking maps. It never waits for a modem
// command. Each physical device has at most one outstanding query, even when
// the device ignores cancellation or repeated RING events arrive.
type cellularMonitor struct {
	server  *Server
	active  map[string]*cellularPoll
	results chan cellularPollResult
}

type cellularPoll struct {
	target cellularTarget
	signal *pendingCellularSignal
	cancel context.CancelFunc
	again  bool
	stale  bool
}

type cellularPollResult struct {
	poll                       *cellularPoll
	dual, skipped, unsupported bool
	response                   modem.Response
	err                        error
}

func newCellularMonitor(s *Server) *cellularMonitor {
	return &cellularMonitor{server: s, active: make(map[string]*cellularPoll), results: make(chan cellularPollResult)}
}

// StartCellularCallMonitor listens for ringing indications and periodically
// reconciles the current calls of physical modems.
func (s *Server) StartCellularCallMonitor(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	var signals <-chan device.CellularCallSignal
	if source, ok := s.devices.(interface {
		CellularCallSignals() <-chan device.CellularCallSignal
	}); ok {
		signals = source.CellularCallSignals()
	}
	monitor := newCellularMonitor(s)
	ticker := time.NewTicker(cellularCallMonitorInterval)
	defer ticker.Stop()
	defer s.stopUnobservedCellularCalls(nil)
	wake := time.NewTimer(cellularSignalBatchWindow)
	wake.Stop()
	defer wake.Stop()
	var wakeChannel <-chan time.Time
	queued := make(map[string]struct{})
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			monitor.scan(ctx, nil)
		case result := <-monitor.results:
			monitor.receive(ctx, result)
		case event, open := <-signals:
			if !open {
				signals = nil
				continue
			}
			if s.queueCellularSignal(ctx, event) {
				queued[event.PhysicalID] = struct{}{}
				if wakeChannel == nil {
					wake.Reset(cellularSignalBatchWindow)
					wakeChannel = wake.C
				}
			}
		case <-wakeChannel:
			wakeChannel = nil
			monitor.scan(ctx, queued)
			clear(queued)
		}
	}
}

func (m *cellularMonitor) scan(ctx context.Context, ringing map[string]struct{}) {
	s := m.server
	targets, err := s.cellularTargets(ctx)
	if err != nil {
		return
	}
	// A disappearing modem or changed subscription invalidates only that
	// device's calls and outstanding results. Never cancel another recorder
	// just because it did not participate in this wake-up.
	tracking := make(map[string]bool)
	for key, call := range s.cellularIncoming {
		if target, ok := targets[key.physicalID]; !ok || target.key != key.source() {
			call.cancel()
			delete(s.cellularIncoming, key)
		} else {
			tracking[key.physicalID] = true
		}
	}
	for id, job := range m.active {
		if t, ok := targets[id]; !ok || t.key != job.target.key {
			job.stale = true
			job.cancel()
		}
	}
	for id := range s.cellularSignals {
		if _, ok := targets[id]; !ok {
			delete(s.cellularSignals, id)
		}
	}
	for id := range s.cellularDualPoll {
		if _, ok := targets[id]; !ok {
			delete(s.cellularDualPoll, id)
		}
	}
	for id, target := range targets {
		signal := s.pendingCellularSignal(ctx, target)
		urgent := signal != nil && !signal.filed
		if ringing != nil {
			if _, ok := ringing[id]; !ok || !urgent {
				continue
			}
		}
		if active := m.active[id]; active != nil {
			active.again = active.again || active.stale || (urgent && active.signal != signal)
			continue
		}
		throttle := !tracking[id] && !urgent && time.Since(s.cellularDualPoll[id]) < 12*time.Second
		pollCtx, cancel := context.WithTimeout(ctx, cellularCallMonitorInterval)
		job := &cellularPoll{target: target, signal: signal, cancel: cancel}
		m.active[id] = job
		go m.query(ctx, pollCtx, job, throttle)
	}
}

func (m *cellularMonitor) query(ctx, pollCtx context.Context, job *cellularPoll, throttle bool) {
	defer job.cancel()
	target := job.target
	result := cellularPollResult{poll: job, dual: m.server.callTransport(target.config.ID) == "vowifi"}
	switch {
	case result.dual && throttle:
		result.skipped = true
	case !m.server.supportsCLCC(pollCtx, target.entry.ID):
		result.unsupported = true
	default:
		result.response, result.err = m.server.cellularCallList(pollCtx, target.entry.ID)
		if pollCtx.Err() != nil {
			result.err = pollCtx.Err()
		}
	}
	select {
	case <-ctx.Done():
	case m.results <- result:
	}
}

func (m *cellularMonitor) receive(ctx context.Context, result cellularPollResult) {
	s := m.server
	job := result.poll
	target := job.target
	entry, config, key := target.entry, target.config, target.key
	id := key.physicalID
	delete(m.active, id)
	if ctx.Err() != nil {
		return
	}
	if job.again {
		m.scan(ctx, map[string]struct{}{id: {}})
		return
	}
	if job.stale || result.skipped {
		return
	}
	// A SIM switch or USB re-enumeration can finish while CLCC is in flight.
	current, err := s.devices.Get(id)
	if err != nil {
		return
	}
	if !current.Discovered || cellularRadioOff(current) || cellularSource(current, config) != key {
		if job.signal != nil && s.cellularSignals[id] == job.signal {
			s.fileUnconfirmedCellularSignal(ctx, entry, config, key, job.signal)
			delete(s.cellularSignals, id)
		}
		s.stopCellularCallsFor(id, nil)
		return
	}
	signal := s.pendingCellularSignal(ctx, target)
	if signal != job.signal && signal != nil {
		// A newer ring arrived during a previous poll. Its own wake-up
		// will reconcile it, not the snapshot from before it rang.
		return
	}
	if result.unsupported {
		s.fileUnconfirmedCellularSignal(ctx, entry, config, key, signal)
		return
	}
	if result.dual {
		if s.cellularDualPoll == nil {
			s.cellularDualPoll = make(map[string]time.Time)
		}
		s.cellularDualPoll[id] = time.Now()
	}
	if result.err != nil || !result.response.OK() {
		// Timeouts are not evidence that a call was disconnected.
		s.fileAfterCallListCheck(ctx, entry, config, key, signal)
		return
	}
	s.reconcileCellularCalls(ctx, target, signal, result)
}

func (s *Server) reconcileCellularCalls(ctx context.Context, target cellularTarget, signal *pendingCellularSignal, result cellularPollResult) {
	entry, config, key := target.entry, target.config, target.key
	observed := make(map[cellularIncomingKey]bool)
	calls := parseCLCC(result.response)
	legs := calls[:0]
	for _, call := range calls {
		raw, _ := call["raw"].(string)
		if !modem.IsPacketDataCLCC(raw) {
			legs = append(legs, call)
		}
	}
	calls = legs
	signalMatched := false
	for _, call := range calls {
		index, _ := call["index"].(int)
		if index < 1 || !isIncomingVoiceCLCC(call) {
			continue
		}
		key.index = index
		caller, _ := call["number"].(string)
		state, _ := call["state"].(int)
		ringing := state == 4 || state == 5
		if !ringing {
			// A different caller may have replaced the leg between polls.
			if previous, exists := s.cellularIncoming[key]; exists {
				if previous.caller != "" && caller != "" && previous.caller != caller {
					continue
				}
				if signal != nil && !signal.Ended && caller != "" && signal.Caller == caller {
					signal.filed = true
				}
			}
			observed[key] = true
			continue
		}
		observed[key] = true
		receivedAt := time.Now().UTC()
		alreadyFiled := false
		confirmed := len(calls) == 1 && state == 4
		// A generic ring can be paired only with a sole CLCC leg.
		if signal != nil && !signalMatched && (!signal.Ended || !signal.filed) &&
			((len(calls) == 1 && (signal.Caller == "" || caller == "")) || (signal.Caller != "" && signal.Caller == caller)) {
			receivedAt, alreadyFiled = signal.ReceivedAt, signal.filed
			// The caller can hang up while a slow CLCC response is still in
			// flight. File the attempt once, without acting on the stale leg.
			confirmed = confirmed && !signal.Ended && time.Since(signal.lastRing) < cellularSignalRingInterval
			signal.filed, signalMatched = true, true
			if caller == "" && signal.Caller != "" {
				caller = signal.Caller
				confirmed = false // CLCC has not verified this caller.
			}
		}
		if s.observeCellularIncomingCall(ctx, key, config, caller, receivedAt, confirmed, result.dual, alreadyFiled) {
			s.notifyCellularIncomingCall(ctx, entry, config, caller, receivedAt)
		}
	}
	key.index = 0
	s.fileAfterCallListCheck(ctx, entry, config, key, signal)
	s.stopCellularCallsFor(key.physicalID, observed)
}
