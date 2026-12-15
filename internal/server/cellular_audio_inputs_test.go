package server

import (
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"vocat/internal/store"
)

func TestCellularAudioHardwareAliases(t *testing.T) {
	sound := fstest.MapFS{
		"card2/id": {Data: []byte("USB_2\n")},
		"card3/id": {Data: []byte("USB_3\n")},
	}
	for _, tc := range []struct {
		a, b     string
		conflict bool
	}{
		{"hw:Modem,0", "plughw:Modem,0", true},
		{"plughw:CARD=USB_2,DEV=0", "hw:2,0", true},
		{"hw:02,001", "plughw:CARD=2,DEV=1", true},
		{"hw:CARD=2,DEV=3", "plughw:USB_2,3", true},
		{"hw:2,0", "plughw:USB_2,1", false},
		{"hw:USB_2,0", "plughw:3,0", false},
		{"hw:USB_2,0", "plughw:USB_3,0", false},
		{"hw:2,0", "plughw:3,0", false},
		// No sysfs ID: two numbers are still distinct, but mixing an index with
		// a name cannot be shown to be safe when both request the same PCM.
		{"hw:6,0", "plughw:7,0", false},
		{"hw:6,0", "plughw:USB_2,0", true},
	} {
		a, okA := parseCellularAudioInput(sound, tc.a)
		b, okB := parseCellularAudioInput(sound, tc.b)
		if !okA || !okB || a.conflicts(b) != tc.conflict || b.conflicts(a) != tc.conflict {
			t.Errorf("%q and %q: expected conflict=%v, got %+v and %+v", tc.a, tc.b, tc.conflict, a, b)
		}
	}
}

func newAudioTestServer(t *testing.T, configs ...store.Device) *Server {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, config := range configs {
		if err := db.UpsertDevice(t.Context(), config); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{store: db, devices: &recordingTestController{}, logger: slog.New(slog.DiscardHandler)}
}

func TestCellularAudioSharedInputBlocksBothCalls(t *testing.T) {
	ctx := t.Context()
	configs := []store.Device{
		{ID: "dji", Name: "DJI", DeviceType: store.DeviceTypeDJI4G, AudioDevice: "hw:Modem,0"},
		{ID: "ec20", Name: "EC20", DeviceType: store.DeviceTypePCIeEC20EC25, AudioDevice: "plughw:CARD=Modem,DEV=0"},
	}
	s := newAudioTestServer(t, configs...)
	iccids := []string{"8901234567890123456", "8901234567890123457"}
	for i, c := range configs {
		if _, release := s.reserveCellularAudio(ctx, fstest.MapFS{}, c.ID, c.AudioDevice); release != nil {
			release()
			t.Fatalf("shared configuration allowed %s to reserve input", c.ID)
		}
		if err := s.store.SetIncomingCallAction(ctx, iccids[i], store.IncomingCallRecord); err != nil {
			t.Fatal(err)
		}
	}
	// A mistaken attempt to capture would find an unusable stub and fail,
	// instead of being classified as unsupported at configuration validation.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "arecord"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var wg sync.WaitGroup
	for i, c := range configs {
		wg.Go(func() {
			key := cellularIncomingKey{physicalID: c.ID, iccid: iccids[i], index: 1}
			s.handleCellularIncomingCall(ctx, key, c, "+15555550123", time.Now(), true, false)
		})
	}
	wg.Wait()
	controller := s.devices.(*recordingTestController)
	if controller.actions != 0 || controller.records != 0 {
		t.Fatalf("actions=%d module recordings=%d", controller.actions, controller.records)
	}
	calls, err := s.store.ListIncomingCalls(ctx, 0, 5)
	if err != nil || len(calls) != 2 || calls[0].DeviceID == calls[1].DeviceID {
		t.Fatalf("expected two distinct devices: %+v, %v", calls, err)
	}
	for _, call := range calls {
		if call.Action != store.IncomingCallRecord || call.Status != store.IncomingCallUnsupported || call.HasAudio {
			t.Fatalf("unexpected shared-input call %+v", call)
		}
	}
}

func TestCellularAudioConcurrentReservations(t *testing.T) {
	ctx := t.Context()
	configs := []store.Device{
		{ID: "a", Name: "a", AudioDevice: "hw:2,0"},
		{ID: "b", Name: "b", AudioDevice: "hw:3,0"},
	}
	s := newAudioTestServer(t, configs...)
	sound := fstest.MapFS{}
	start := make(chan struct{})
	held := make(chan cellularAudioInput, 8)
	var wg sync.WaitGroup
	for _, config := range configs {
		for range 4 {
			wg.Go(func() {
				<-start
				input, release := s.reserveCellularAudio(ctx, sound, config.ID, config.AudioDevice)
				if release != nil {
					t.Cleanup(release)
					held <- input
				}
			})
		}
	}
	close(start)
	wg.Wait()
	close(held)
	counts := make(map[string]int)
	for input := range held {
		counts[input.index]++
	}
	if counts["2"] != 1 || counts["3"] != 1 {
		t.Fatalf("expected one recording per input, got %v", counts)
	}
}

func TestCellularAudioReservationAcrossConfigChange(t *testing.T) {
	ctx := t.Context()
	sound := fstest.MapFS{"card2/id": {Data: []byte("Modem\n")}}
	a := store.Device{ID: "a", Name: "a", AudioDevice: "hw:2,0"}
	b := store.Device{ID: "b", Name: "b", AudioDevice: "plughw:Modem,1"}
	s := newAudioTestServer(t, a, b)
	input, release := s.reserveCellularAudio(ctx, sound, a.ID, a.AudioDevice)
	if release == nil {
		t.Fatal("first input unavailable")
	}
	_, releaseB := s.reserveCellularAudio(ctx, sound, b.ID, b.AudioDevice)
	if releaseB == nil {
		t.Fatal("independent PCM was blocked")
	}
	releaseB()
	if _, again := s.reserveCellularAudio(ctx, sound, a.ID, a.AudioDevice); again != nil {
		t.Fatal("overlapping call reserved an active input")
	}

	// A second binding appeared during capture startup. Do not answer either.
	b.AudioDevice = "plughw:CARD=Modem,DEV=0"
	if err := s.store.UpsertDevice(ctx, b); err != nil {
		t.Fatal(err)
	}
	if s.dedicatedCellularAudio(ctx, sound, a.ID, input) {
		t.Fatal("stale reservation allowed an answer")
	}
	if _, releaseB = s.reserveCellularAudio(ctx, sound, b.ID, b.AudioDevice); releaseB != nil {
		t.Fatal("alias reserved despite duplicate configuration")
	}

	// Moving the binding in the database cannot override an active capture.
	if err := s.store.DeleteDevice(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if s.dedicatedCellularAudio(ctx, sound, a.ID, input) {
		t.Fatal("deleted device allowed an answer")
	}
	if _, releaseB = s.reserveCellularAudio(ctx, sound, b.ID, b.AudioDevice); releaseB != nil {
		t.Fatal("alias reserved while original capture active")
	}
	release()
	_, releaseB = s.reserveCellularAudio(ctx, sound, b.ID, b.AudioDevice)
	if releaseB == nil {
		t.Fatal("input not released at end of call")
	}
	releaseB()
}
