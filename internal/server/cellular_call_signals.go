package server

import (
	"context"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/store"
)

const cellularSignalBatchWindow = 300 * time.Millisecond
const cellularSignalRingInterval = 10 * time.Second

func comparableCellularCaller(caller string) bool {
	caller = strings.TrimPrefix(caller, "+")
	return caller != "" && strings.IndexFunc(caller, func(character rune) bool {
		return character < '0' || character > '9'
	}) < 0
}

type pendingCellularSignal struct {
	device.CellularCallSignal
	origin   device.Device
	lastRing time.Time
	filed    bool
}

// Keep successive RING/CLIP indications together until the modem reports the
// end or the regular ring cadence stops. A CLCC leg takes precedence when it
// can be reconciled with that indication.
func (s *Server) queueCellularSignal(ctx context.Context, event device.CellularCallSignal) bool {
	previous := s.cellularSignals[event.PhysicalID]
	entry, err := s.devices.Get(event.PhysicalID)
	if err != nil || !entry.Discovered || entry.Candidate.USBGeneration != event.USBGeneration || cellularRadioOff(entry) {
		return false
	}
	sameSIM := previous != nil && previous.USBGeneration == event.USBGeneration &&
		cellularICCID(previous.origin) == cellularICCID(entry)
	if event.Ended {
		if sameSIM {
			previous.Ended = true
		}
		return false
	}
	if previous != nil && previous.USBGeneration == event.USBGeneration {
		if sameSIM && !previous.Ended && event.ReceivedAt.Sub(previous.lastRing) < cellularSignalRingInterval &&
			(previous.Caller == "" || event.Caller == "" || previous.Caller == event.Caller) {
			previous.lastRing = event.ReceivedAt
			if previous.Caller == "" {
				previous.Caller = event.Caller
			}
			return false
		}
		if !previous.filed {
			// A rapid hangup and redial can precede the first scheduled scan.
			// File the earlier indication without acting on the new call.
			if targets, err := s.cellularTargets(ctx); err == nil {
				if target, ok := targets[event.PhysicalID]; ok && target.key.generation == previous.USBGeneration {
					s.fileUnconfirmedCellularSignal(ctx, previous.origin, target.config, cellularSource(previous.origin, target.config), previous)
				}
			}
		}
	}
	if s.cellularSignals == nil {
		s.cellularSignals = make(map[string]*pendingCellularSignal)
	}
	s.cellularSignals[event.PhysicalID] = &pendingCellularSignal{CellularCallSignal: event, origin: entry, lastRing: event.ReceivedAt}
	return true
}

func (s *Server) pendingCellularSignal(ctx context.Context, target cellularTarget) *pendingCellularSignal {
	entry, physicalID := target.entry, target.key.physicalID
	signal := s.cellularSignals[physicalID]
	if signal != nil && (signal.USBGeneration != entry.Candidate.USBGeneration ||
		(signal.filed && time.Since(signal.lastRing) >= cellularSignalRingInterval)) {
		delete(s.cellularSignals, physicalID)
		return nil
	}
	if signal != nil && cellularICCID(signal.origin) != target.key.iccid {
		// A SIM can change without USB re-enumeration. Never let a delayed
		// indication authorize a call action or take the new card's identity.
		s.fileUnconfirmedCellularSignal(ctx, signal.origin, target.config, cellularSource(signal.origin, target.config), signal)
		delete(s.cellularSignals, physicalID)
		return nil
	}
	return signal
}

// Some firmware emits RING before CLCC has populated the call. Give the
// regular monitor a chance to confirm it before filing a detection-only row.
func (s *Server) fileAfterCallListCheck(ctx context.Context, entry device.Device, config store.Device, key cellularIncomingKey, signal *pendingCellularSignal) {
	if signal != nil && !signal.Ended && time.Since(signal.ReceivedAt) < cellularCallMonitorInterval {
		return
	}
	s.fileUnconfirmedCellularSignal(ctx, entry, config, key, signal)
}

func (s *Server) fileUnconfirmedCellularSignal(ctx context.Context, entry device.Device, config store.Device, key cellularIncomingKey, signal *pendingCellularSignal) {
	if signal == nil || signal.filed {
		return
	}
	signal.filed = true
	go s.handleCellularIncomingCall(ctx, key, config, signal.Caller, signal.ReceivedAt, false, false)
	s.notifyCellularIncomingCall(ctx, entry, config, signal.Caller, signal.ReceivedAt)
}

func (s *Server) notifyCellularIncomingCall(ctx context.Context, entry device.Device, config store.Device, caller string, receivedAt time.Time) {
	called := ""
	if entry.Snapshot != nil {
		called = entry.Snapshot.Phone.Number
	}
	go s.NotifyIncomingCall(ctx, IncomingCallNotification{
		DeviceID:    config.ID,
		DeviceName:  strings.TrimSpace(config.Name),
		DeviceLabel: firstNonEmpty(config.Name, config.ID, "--"),
		Caller:      caller,
		Called:      firstNonEmpty(called, "--"),
		Time:        receivedAt,
		Environment: "cellular",
	})
}
