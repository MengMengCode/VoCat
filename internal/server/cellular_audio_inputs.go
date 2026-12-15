package server

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"vocat/internal/store"
)

var callAudioDevice = regexp.MustCompile(`^(plug)?hw:([A-Za-z0-9_-]{1,32},|CARD=[A-Za-z0-9_-]{1,32},DEV=)[0-9]{1,3}$`)
var errCellularAudioConflict = errors.New("cellular downlink input is no longer dedicated to this modem")

type cellularAudioInputs struct {
	mu     sync.Mutex
	active map[cellularAudioInput]bool
}

type cellularAudioInput struct {
	index  string
	id     string
	device int
}

// hw and plughw open the same PCM. The card may be specified by index or by
// its ALSA ID. Resolve the index on each check because USB ordering can change.
func parseCellularAudioInput(sound fs.FS, address string) (cellularAudioInput, bool) {
	address = strings.TrimSpace(address)
	if !callAudioDevice.MatchString(address) {
		return cellularAudioInput{}, false
	}
	_, args, _ := strings.Cut(address, ":")
	card, pcm, _ := strings.Cut(args, ",")
	card = strings.TrimPrefix(card, "CARD=")
	device, _ := strconv.Atoi(strings.TrimPrefix(pcm, "DEV="))
	index, err := strconv.Atoi(card)
	if err != nil {
		return cellularAudioInput{id: card, device: device}, true
	}
	if index < 0 {
		return cellularAudioInput{}, false
	}
	key := strconv.Itoa(index)
	id, _ := fs.ReadFile(sound, "card"+key+"/id")
	return cellularAudioInput{index: key, id: strings.TrimSpace(string(id)), device: device}, true
}

func (a cellularAudioInput) conflicts(b cellularAudioInput) bool {
	if a.device != b.device {
		return false
	}
	if a.index != "" && b.index != "" {
		return a.index == b.index
	}
	// A missing sysfs mapping cannot prove that a numeric and a named
	// reference to the same PCM number belong to different sound cards.
	return a.id == "" || b.id == "" || a.id == b.id
}

// A shared configuration is unsafe even when only one modem is ringing:
// neither the first nor the second caller should win a race to answer.
func (s *Server) dedicatedCellularAudio(ctx context.Context, sound fs.FS, deviceID string, input cellularAudioInput) bool {
	devices, err := s.store.ListDevices(ctx)
	if err != nil {
		return false
	}
	found := false
	for _, config := range devices {
		if store.NormalizeDeviceType(config.DeviceType) == store.DeviceTypeUSBSIMReader {
			continue
		}
		current, ok := parseCellularAudioInput(sound, config.AudioDevice)
		if config.ID == deviceID {
			found = ok && current == input
		} else if ok && current.conflicts(input) {
			return false
		}
	}
	return found
}

// Keep the input reserved until capture and call cleanup have both finished,
// including across configuration changes or a replacement call on this modem.
func (s *Server) reserveCellularAudio(ctx context.Context, sound fs.FS, deviceID, address string) (cellularAudioInput, func()) {
	input, ok := parseCellularAudioInput(sound, address)
	if !ok || !s.dedicatedCellularAudio(ctx, sound, deviceID, input) {
		return cellularAudioInput{}, nil
	}
	pool := &s.cellularAudio
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for active := range pool.active {
		if active.conflicts(input) {
			return cellularAudioInput{}, nil
		}
	}
	if pool.active == nil {
		pool.active = make(map[cellularAudioInput]bool)
	}
	pool.active[input] = true
	return input, func() {
		pool.mu.Lock()
		delete(pool.active, input)
		pool.mu.Unlock()
	}
}
