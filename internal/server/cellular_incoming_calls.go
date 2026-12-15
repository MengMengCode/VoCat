package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"vocat/internal/device"
	"vocat/internal/store"
)

type cellularIncomingKey struct {
	physicalID string
	deviceID   string
	generation string
	iccid      string
	index      int
}

func (key cellularIncomingKey) source() cellularIncomingKey {
	key.index = 0
	return key
}

type observedCellularIncomingCall struct {
	caller string
	cancel context.CancelFunc
}

type cellularIncomingController interface {
	ApplyIncomingCellularCallAction(ctx context.Context, physicalID, iccid string, index int, caller string, answer bool) error
	EndRecordedCellularCall(ctx context.Context, physicalID, iccid string, index int, caller string) error
}

type cellularModuleRecorder interface {
	RecordIncomingCellular(context.Context, string, string, int, string, func([]byte) error) error
}

const (
	cellularRecordingRate = 8000
	cellularRecordingMax  = 5 * time.Minute
)

func (s *Server) stopUnobservedCellularCalls(observed map[cellularIncomingKey]bool) {
	s.stopCellularCallsFor("", observed)
}

func (s *Server) stopCellularCallsFor(physicalID string, observed map[cellularIncomingKey]bool) {
	for key, call := range s.cellularIncoming {
		if (physicalID == "" || key.physicalID == physicalID) && !observed[key] {
			call.cancel()
			delete(s.cellularIncoming, key)
		}
	}
}

func (s *Server) observeCellularIncomingCall(ctx context.Context, key cellularIncomingKey, config store.Device, caller string, receivedAt time.Time, confirmed, dualRegistered, alreadyFiled bool) bool {
	if previous, ok := s.cellularIncoming[key]; ok {
		if previous.caller == "" || caller == "" || previous.caller == caller {
			return false
		}
		previous.cancel()
	}
	if s.cellularIncoming == nil {
		s.cellularIncoming = make(map[cellularIncomingKey]observedCellularIncomingCall)
	}
	callCtx, cancel := context.WithCancel(ctx)
	s.cellularIncoming[key] = observedCellularIncomingCall{caller: caller, cancel: cancel}
	if !alreadyFiled {
		go s.handleCellularIncomingCall(callCtx, key, config, caller, receivedAt, confirmed, dualRegistered)
	}
	return !alreadyFiled
}

func (s *Server) handleCellularIncomingCall(ctx context.Context, key cellularIncomingKey, config store.Device, caller string, receivedAt time.Time, confirmed, dualRegistered bool) {
	confirmed = confirmed && ctx.Err() == nil
	dualRegistered = dualRegistered || s.callTransport(config.ID) == "vowifi"
	if dualRegistered {
		// Give a concurrent SIP INVITE a chance to persist first. The modem
		// manager rechecks the subscription and exact ringing leg after this wait.
		if delay := time.Until(receivedAt.Add(2 * time.Second)); delay > 0 {
			timer := time.NewTimer(delay)
			<-timer.C
		}
	}
	// Persist the detection even if a subsequent CLCC poll shows the call ended.
	eventCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if dualRegistered {
		confirmed = confirmed && key.iccid != "" && comparableCellularCaller(caller) && ctx.Err() == nil
		matched, err := s.store.HasMatchingVoWiFiIncomingCall(eventCtx, config.ID, key.iccid, caller, receivedAt.Add(-2*time.Second), receivedAt.Add(2*time.Second))
		if matched {
			return
		}
		if err != nil {
			confirmed = false
			if s.logger != nil {
				s.logger.Warn("check simultaneous VoWiFi incoming call", "device_id", config.ID, "error", err)
			}
		}
	}
	action := store.IncomingCallIgnore
	if key.iccid != "" {
		var err error
		action, err = s.store.IncomingCallAction(eventCtx, key.iccid)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("read cellular incoming call policy", "device_id", config.ID, "error", err)
			}
			action = store.IncomingCallIgnore
			confirmed = false
		}
	}
	status := store.IncomingCallReceived
	controller, supported := s.devices.(cellularIncomingController)
	recorder, canRecord := s.devices.(cellularModuleRecorder)
	audioDevice := strings.TrimSpace(config.AudioDevice)
	var arecord string
	var input cellularAudioInput
	sound := os.DirFS("/sys/class/sound")
	if action == store.IncomingCallRecord {
		if confirmed && runtime.GOOS == "linux" && supported && audioDevice != "" && key.iccid != "" {
			var release func()
			input, release = s.reserveCellularAudio(eventCtx, sound, config.ID, audioDevice)
			if release != nil {
				defer release()
				if path, err := exec.LookPath("arecord"); err == nil {
					arecord = path
				}
			}
		}
		if arecord == "" && !(confirmed && canRecord && audioDevice == "" && key.iccid != "") {
			status = store.IncomingCallUnsupported
		} else {
			status = store.IncomingCallRecording
		}
	} else if action == store.IncomingCallReject && (!confirmed || !supported || key.iccid == "") {
		status = store.IncomingCallUnsupported
	}
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	id, err := s.store.CreateIncomingCall(writeCtx, store.IncomingCall{
		DeviceID: config.ID, ICCID: key.iccid, Caller: caller, ReceivedAt: receivedAt,
		Environment: "cellular", Action: action, Status: status,
	})
	cancelWrite()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("save cellular incoming call", "device_id", config.ID, "error", err)
		}
		return
	}
	switch {
	case action == store.IncomingCallReject && status == store.IncomingCallReceived:
		actionCtx, cancelAction := context.WithTimeout(ctx, 5*time.Second)
		err := controller.ApplyIncomingCellularCallAction(actionCtx, key.physicalID, key.iccid, key.index, caller, false)
		cancelAction()
		result := store.IncomingCallRejected
		if err != nil {
			s.logger.Warn("decline cellular incoming call", "device_id", config.ID, "error", err)
			result = store.IncomingCallFailed
		}
		finishIncomingCall(ctx, s.store, s.logger, id, result, nil)
	case status == store.IncomingCallRecording && arecord == "":
		saved := false
		err := recorder.RecordIncomingCellular(ctx, key.physicalID, key.iccid, key.index, caller, func(wav []byte) error {
			writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			err := s.store.CompleteIncomingCall(writeCtx, id, store.IncomingCallRecorded, wav)
			saved = err == nil
			return err
		})
		if err != nil && s.logger != nil {
			s.logger.Warn("record incoming call on modem", "device_id", config.ID, "saved", saved, "error", err)
		}
		if !saved {
			status := store.IncomingCallFailed
			if errors.Is(err, device.ErrCellularRecordingUnavailable) {
				status = store.IncomingCallUnsupported
			}
			finishIncomingCall(ctx, s.store, s.logger, id, status, nil)
		}
	case status == store.IncomingCallRecording:
		answer := func(ctx context.Context) error {
			// The binding may have changed while arecord was starting.
			if !s.dedicatedCellularAudio(ctx, sound, config.ID, input) {
				return errCellularAudioConflict
			}
			return controller.ApplyIncomingCellularCallAction(ctx, key.physicalID, key.iccid, key.index, caller, true)
		}
		wav, answered, err := captureCellularIncomingAudio(ctx, arecord, audioDevice, answer)
		if answered {
			endCtx, cancelEnd := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			endErr := controller.EndRecordedCellularCall(endCtx, key.physicalID, key.iccid, key.index, caller)
			cancelEnd()
			if endErr != nil && !errors.Is(endErr, device.ErrCellularCallNotMatched) {
				s.logger.Warn("end cellular call after recording", "device_id", config.ID, "error", endErr)
			}
		}
		result := store.IncomingCallRecorded
		if errors.Is(err, errCellularAudioConflict) {
			result = store.IncomingCallUnsupported
		} else if len(wav) == 0 {
			result = store.IncomingCallFailed
			if err != nil {
				s.logger.Warn("record cellular incoming call", "device_id", config.ID, "error", err)
			}
		}
		finishIncomingCall(ctx, s.store, s.logger, id, result, wav)
	}
}

// Start capture before accepting the call and discard PCM until ATA succeeds.
// Some modem audio inputs only emit samples after the call connects.
func captureCellularIncomingAudio(ctx context.Context, arecord, audioDevice string, answer func(context.Context) error) ([]byte, bool, error) {
	captureCtx, cancel := context.WithTimeout(ctx, cellularRecordingMax)
	defer cancel()
	cmd := exec.CommandContext(captureCtx, arecord, "-q", "-N", "-D", audioDevice, "-t", "raw", "-f", "S16_LE", "-c", "1", "-r", "8000")
	output, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	var recording atomic.Bool
	firstPCM := make(chan struct{})
	captured := make(chan []byte, 1)
	go func() {
		const maxBytes = int(cellularRecordingMax/time.Second) * cellularRecordingRate * 2
		var samples []byte
		frame := make([]byte, 2048)
		for {
			n, readErr := output.Read(frame)
			if n > 0 && recording.Load() {
				if len(samples) == 0 {
					close(firstPCM)
				}
				samples = append(samples, frame[:min(n, maxBytes-len(samples))]...)
			}
			if readErr != nil || len(samples) >= maxBytes {
				break
			}
		}
		captured <- samples
	}()

	// Nonblocking open reports a busy or missing PCM device immediately.
	// Give arecord time to report startup errors without requiring early audio.
	startup := time.NewTimer(350 * time.Millisecond)
	defer startup.Stop()
	select {
	case <-captured:
		cancel()
		_ = cmd.Wait()
		return nil, false, errors.New("audio capture stopped before answer")
	case <-captureCtx.Done():
		<-captured
		_ = cmd.Wait()
		return nil, false, captureCtx.Err()
	case <-startup.C:
	}

	answerCtx, cancelAnswer := context.WithTimeout(captureCtx, 5*time.Second)
	err = answer(answerCtx)
	cancelAnswer()
	if err != nil {
		cancel()
		<-captured
		_ = cmd.Wait()
		return nil, false, err
	}
	recording.Store(true)
	var samples []byte
	mediaTimeout := time.NewTimer(5 * time.Second)
	defer mediaTimeout.Stop()
	select {
	case <-firstPCM:
		mediaTimeout.Stop()
		samples = <-captured
	case samples = <-captured:
	case <-mediaTimeout.C:
		cancel()
		samples = <-captured
	}
	cancel()
	_ = cmd.Wait()
	samples = samples[:len(samples)/2*2]
	if !device.HasCellularSamples(samples) {
		return nil, true, errors.New("no cellular audio received")
	}
	return cellularPCMToWAV(samples), true, nil
}

func cellularPCMToWAV(pcm []byte) []byte {
	return device.CellularPCMToWAV(pcm)
}
