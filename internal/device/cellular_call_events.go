package device

import (
	"context"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
)

// CellularCallSignal carries an unsolicited modem indication. It identifies a
// physical session but does not establish the current SIM or a call index.
type CellularCallSignal struct {
	PhysicalID    string
	USBGeneration string
	Caller        string
	ReceivedAt    time.Time
	Ended         bool
}

func (manager *Manager) CellularCallSignals() <-chan CellularCallSignal {
	return manager.cellularCallSignals
}

func (manager *Manager) openObservedAT(ctx context.Context, candidate modem.Candidate) (modem.Client, error) {
	opener, ok := manager.opener.(modem.SerialOpener)
	if !ok || manager.cellularCallSignals == nil {
		return manager.opener.Open(ctx, candidate.ATPort)
	}
	previous := opener.SessionOptions.OnURC
	opener.SessionOptions.OnURC = func(line string) {
		if previous != nil {
			previous(line)
		}
		signal, ok := parseCellularCallSignal(line)
		if !ok {
			return
		}
		signal.PhysicalID = candidate.ID
		signal.USBGeneration = candidate.USBGeneration
		signal.ReceivedAt = time.Now().UTC()
		select {
		case manager.cellularCallSignals <- signal:
		default:
			// An overdue consumer must not prevent AT transactions from completing.
		}
	}
	return opener.Open(ctx, candidate.ATPort)
}

func parseCellularCallSignal(line string) (CellularCallSignal, bool) {
	line = strings.TrimSpace(line)
	upper := strings.ToUpper(line)
	switch {
	case upper == "RING" || (strings.HasPrefix(upper, "+CRING:") && strings.TrimSpace(upper[len("+CRING:"):]) == "VOICE"):
		return CellularCallSignal{}, true
	case upper == "NO CARRIER":
		return CellularCallSignal{Ended: true}, true
	case strings.HasPrefix(upper, "+CLIP:"):
		fields := csvValues(strings.TrimSpace(line[len("+CLIP:"):]))
		if len(fields) >= 2 {
			return CellularCallSignal{Caller: fields[0]}, true
		}
	case strings.HasPrefix(upper, "+CCWA:"):
		fields := csvValues(strings.TrimSpace(line[len("+CCWA:"):]))
		if len(fields) >= 3 {
			service, err := strconv.Atoi(fields[2])
			if err == nil && service > 0 && service&1 != 0 {
				return CellularCallSignal{Caller: fields[0]}, true
			}
		}
	}
	return CellularCallSignal{}, false
}
