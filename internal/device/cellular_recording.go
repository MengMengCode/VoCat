package device

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"vocat/internal/modem"
)

var ErrCellularRecordingUnavailable = errors.New("no verified downlink recorder on this modem")

// EC2x / EG9x / EG2x-G AT Commands Manual section 12.17. The last argument
// must be 1 (downlink). Format 13 is mono PCM16 WAV at 8 or 16 kHz.
var recordingModes = regexp.MustCompile(`^\+QAUDRD:\((?:0,1|0-1)\),"FILENAME",\(([0-9,]+)\),\((?:0,1|0-1)\)$`)

const maxModuleWAV = 5 << 20

type moduleRecording struct {
	manager           *Manager
	device            *managedDevice
	candidate         modem.Candidate
	name              string
	id, iccid         string
	call              cellularCall
	duration          time.Duration
	answered, started bool
}

// RecordIncomingCellular reserves the module recorder for one incoming leg.
// The shared AT port remains available to the call monitor during capture.
// A remote hangup cancels ctx, but finalization and transfer must still run.
func (m *Manager) RecordIncomingCellular(ctx context.Context, physicalID, iccid string, index int, caller string, persist func([]byte) error) error {
	iccid = strings.TrimRight(strings.TrimSpace(iccid), "Ff")
	if !decimalDigits(iccid, 18, 22) || index < 1 || persist == nil {
		return ErrCellularCallNotMatched
	}
	state, err := m.lookup(physicalID)
	if err != nil {
		return err
	}
	if !state.voiceRecordingMu.TryLock() {
		return ErrCellularRecordingUnavailable
	}
	defer state.voiceRecordingMu.Unlock()
	unlock, err := m.lockProfileSwitchRead(ctx, physicalID, state)
	if err != nil {
		return err
	}
	defer unlock()
	c := m.candidateFor(state)
	if !c.HasATPort() || !modem.ResolveATProfile(c).Identity.SupportsCLCC() ||
		!(strings.EqualFold(c.VendorID, "2c7c") || modem.IsDJI4GUSB(c.VendorID, c.ProductID) || strings.EqualFold(c.Manufacturer, "Quectel")) {
		return ErrCellularRecordingUnavailable
	}
	var nonce [8]byte
	rand.Read(nonce[:])
	r := moduleRecording{manager: m, device: state, candidate: c, name: fmt.Sprintf("vocat_%x.wav", nonce),
		id: physicalID, iccid: iccid, call: cellularCall{index: index, caller: strings.TrimSpace(caller), state: 4, voice: true, incoming: true}}
	startCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	err = r.start(startCtx)
	cancel()
	if !r.answered {
		return err
	}
	if err == nil {
		limit := time.NewTimer(r.duration)
		select {
		case <-ctx.Done():
		case <-limit.C:
		}
		limit.Stop()
	}
	return errors.Join(err, r.finish(context.WithoutCancel(ctx), persist))
}

func (r *moduleRecording) match() error {
	if err := r.manager.validateActive(r.id, r.device); err != nil {
		return err
	}
	now := r.manager.candidateFor(r.device)
	old := r.candidate
	if !sameUSBIdentity(old, now) || old.USBGeneration != now.USBGeneration || old.ATPort.OpenPath() != now.ATPort.OpenPath() || old.QMIControl != now.QMIControl {
		return errors.New("recording modem changed")
	}
	return nil
}

func (r *moduleRecording) start(ctx context.Context) error {
	if err := lockMutexContext(ctx, &r.device.opMu); err != nil {
		return err
	}
	defer r.device.opMu.Unlock()
	if err := r.match(); err != nil {
		return err
	}
	m := r.manager
	client, err := m.clientLocked(ctx, r.device, r.candidate)
	if err != nil {
		return err
	}
	if _, ok := client.(modem.FileDownloader); !ok || r.device.useQMIVoice {
		return ErrCellularRecordingUnavailable
	}
	query := func(cmd string) string {
		response, err := m.checkedCellularCallCommand(ctx, client, cmd)
		if err != nil || len(response.Lines) != 1 {
			return ""
		}
		return strings.ToUpper(strings.Join(strings.Fields(response.Lines[0]), ""))
	}
	modes := recordingModes.FindStringSubmatch(query("AT+QAUDRD=?"))
	if len(modes) != 2 || !slices.Contains(strings.Split(modes[1], ","), "13") || query("AT+QAUDRD?") != "+QAUDRD:0" {
		return ErrCellularRecordingUnavailable
	}
	space, ok := strings.CutPrefix(query(`AT+QFLDS="UFS"`), "+QFLDS:")
	free, _, found := strings.Cut(space, ",")
	n, parseErr := strconv.ParseInt(free, 10, 64)
	if !ok || !found || parseErr != nil || n < 512<<10 {
		return ErrCellularRecordingUnavailable
	}
	// Leave room for filesystem housekeeping, the WAV header and stop latency.
	r.duration = time.Duration((min(n, maxModuleWAV)-(256<<10))/32000) * time.Second
	for _, cmd := range []string{"AT+QFLST=?", "AT+QFDWL=?", "AT+QFDEL=?"} {
		if _, err := m.checkedCellularCallCommand(ctx, client, cmd); err != nil {
			return ErrCellularRecordingUnavailable
		}
	}
	identity := modem.ResolveATProfile(r.candidate).Identity
	live, err := m.cellularCallICCID(ctx, r.candidate, client, identity)
	if err != nil || live != r.iccid {
		return ErrCellularCallNotMatched
	}
	calls, err := m.readCellularCalls(ctx, client)
	if err != nil {
		return err
	}
	if len(calls) != 1 || calls[0] != r.call {
		return ErrCellularCallNotMatched
	}
	if err := r.match(); err != nil {
		return err
	}
	if _, err = m.checkedCellularCallCommand(ctx, client, "ATA"); err != nil {
		return err
	}
	r.answered = true
	if err = m.confirmCellularCallAction(ctx, client, r.call, true); err != nil {
		return err
	}
	if err := r.match(); err != nil {
		return err
	}
	if _, err = m.checkedCellularCallCommand(ctx, client, `AT+QAUDRD=1,"`+r.name+`",13,1`); err != nil {
		return err
	}
	r.started = true
	if query("AT+QAUDRD?") != "+QAUDRD:1" {
		return errors.New("downlink recording not confirmed")
	}
	return nil
}

func (r *moduleRecording) finish(base context.Context, persist func([]byte) error) (result error) {
	ctx, cancel := context.WithTimeout(base, 12*time.Second)
	defer cancel()
	if err := lockMutexContext(ctx, &r.device.opMu); err != nil {
		return err
	}
	defer r.device.opMu.Unlock()
	if err := r.match(); err != nil {
		return err
	}
	m := r.manager
	client, err := m.clientLocked(ctx, r.device, r.candidate)
	if err != nil {
		return err
	}
	if r.started {
		if _, err = m.checkedCellularCallCommand(ctx, client, "AT+QAUDRD=0"); err != nil {
			// Some firmware stops automatically when the caller hangs up.
			status, readErr := m.checkedCellularCallCommand(ctx, client, "AT+QAUDRD?")
			if readErr != nil || len(status.Lines) != 1 || strings.ReplaceAll(status.Lines[0], " ", "") != "+QAUDRD:0" {
				result = errors.New("could not verify recording stop")
			}
		}
	}
	endCtx, endCancel := context.WithTimeout(base, 6*time.Second)
	if err = r.match(); err == nil {
		err = m.applyCellularCallLocked(endCtx, r.id, r.device, r.iccid, r.call.index, r.call.caller, 0, false)
	}
	endCancel()
	if err != nil && !errors.Is(err, ErrCellularCallNotMatched) {
		result = errors.Join(result, err)
	}
	if !r.started {
		return result
	}
	if err := r.match(); err != nil {
		return errors.Join(result, err)
	}
	defer func() {
		// Never delete by wildcard, even on a corrupt or empty transfer.
		if err := r.match(); err != nil {
			result = errors.Join(result, err)
			return
		}
		deleteCtx, stop := context.WithTimeout(base, 5*time.Second)
		defer stop()
		if _, err := m.checkedCellularCallCommand(deleteCtx, client, `AT+QFDEL="`+r.name+`"`); err != nil {
			result = errors.Join(result, errors.New("could not remove the temporary modem recording"))
		}
	}()
	downloader, ok := client.(modem.FileDownloader)
	if !ok {
		return errors.Join(result, ErrCellularRecordingUnavailable)
	}
	downloadCtx, stop := context.WithTimeout(base, 45*time.Second)
	defer stop()
	wav, err := downloader.DownloadFile(downloadCtx, r.name, maxModuleWAV)
	if err != nil {
		return errors.Join(result, err)
	}
	audio, err := normalizeModuleWAV(wav)
	if err != nil {
		return errors.Join(result, err)
	}
	return errors.Join(result, persist(audio))
}
