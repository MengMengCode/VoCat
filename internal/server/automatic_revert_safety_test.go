package server

import (
	"context"
	"errors"
	"testing"

	"vocat/internal/device"
	"vocat/internal/store"
)

type unsafeRevertController struct {
	revertTestController
	failSwitch  bool
	wrongCard   bool
	failFlight  bool
	failForward bool
	failList    bool
	recovering  bool
	waited      bool
}

var errLostForwardReply = errors.New("switch response lost after activating task profile")
var errProfileListUnavailable = errors.New("profile list unavailable")

func (c *unsafeRevertController) ESIMListProfiles(ctx context.Context, id string) (device.EsimInfo, error) {
	if c.failList {
		return device.EsimInfo{}, errProfileListUnavailable
	}
	return c.revertTestController.ESIMListProfiles(ctx, id)
}

func (c *unsafeRevertController) SetFlight(ctx context.Context, id string, enabled bool) (device.FlightResult, error) {
	if c.recovering {
		return device.FlightResult{}, errors.New("profile recovery is still running")
	}
	if c.failFlight && enabled && c.currentICCID == "card-task" {
		return device.FlightResult{}, errors.New("restore radio transition failed")
	}
	return c.revertTestController.SetFlight(ctx, id, enabled)
}

func (c *unsafeRevertController) ESIMSwitchProfile(ctx context.Context, id, iccid, aid string) error {
	if iccid == "card-initial" {
		if c.failSwitch {
			return errors.New("restore eUICC temporarily unavailable")
		}
		if c.wrongCard {
			return nil
		}
	}
	err := c.revertTestController.ESIMSwitchProfile(ctx, id, iccid, aid)
	if err == nil && c.failForward && iccid == "card-task" {
		c.recovering = true
		return errLostForwardReply
	}
	return err
}

func (c *unsafeRevertController) WaitESIMRecovery(context.Context, string) error {
	c.waited, c.recovering = true, false
	return nil
}

func TestAutomaticTaskRestoresOriginalAfterUncertainForwardSwitch(t *testing.T) {
	s := blockedRegionServer(t, "310260123456789")
	s.vowifi = nil
	ctrl := &unsafeRevertController{
		failForward: true,
		revertTestController: revertTestController{
			registration: 1, currentICCID: "card-initial",
			fakeDeviceController: fakeDeviceController{entry: device.Device{
				ID: "dev1", Discovered: true, Snapshot: &device.Snapshot{ICCID: "card-initial"},
			}},
		},
	}
	s.devices = ctrl
	ctx := context.Background()
	if err := s.store.UpsertDevice(ctx, store.Device{ID: "dev1", Name: "Modem"}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertCardPolicy(ctx, store.CardPolicy{ICCID: "card-initial", Source: "user"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.executeAutomaticTask(ctx, store.AutomaticTask{
		DeviceID: "dev1", ProfileICCID: "card-task", TaskType: "cellular_attach",
		Environment: "cellular", RevertProfile: true, Payload: []byte(`{}`),
	}, func(string) {})
	var classified automaticTaskExecutionError
	if !errors.Is(err, errLostForwardReply) || !errors.As(err, &classified) || !classified.retryable ||
		!ctrl.waited || ctrl.currentICCID != "card-initial" || len(ctrl.switches) != 2 {
		t.Fatalf("uncertain forward switch must fail and restore the original profile: err=%v, profile=%q, switches=%d", err, ctrl.currentICCID, len(ctrl.switches))
	}
}

func TestAutomaticTaskDoesNotSwitchWithoutOriginalICCID(t *testing.T) {
	s := blockedRegionServer(t, "310260123456789")
	ctrl := &revertTestController{fakeDeviceController: fakeDeviceController{entry: device.Device{
		ID: "dev1", Discovered: true, Snapshot: &device.Snapshot{},
	}}}
	s.devices = ctrl
	ctx := context.Background()
	if err := s.store.UpsertDevice(ctx, store.Device{ID: "dev1", Name: "Modem", NetworkEnabled: true}); err != nil {
		t.Fatal(err)
	}
	_, err := s.executeAutomaticTask(ctx, store.AutomaticTask{
		DeviceID: "dev1", ProfileICCID: "card-task", TaskType: "cellular_attach",
		Environment: "cellular", RevertProfile: true,
	}, func(string) {})
	if err == nil || len(ctrl.switches) != 0 || len(ctrl.actions) != 1 || ctrl.actions[0] != "refresh" {
		t.Fatalf("expected a preflight failure without touching modem: err=%v, switches=%v, actions=%v", err, ctrl.switches, ctrl.actions)
	}
}

func TestAutomaticTaskDoesNotSwitchWithoutOriginalProfileList(t *testing.T) {
	s := blockedRegionServer(t, "310260123456789")
	ctrl := &unsafeRevertController{failList: true, revertTestController: revertTestController{
		currentICCID: "card-initial",
		fakeDeviceController: fakeDeviceController{entry: device.Device{
			ID: "dev1", Discovered: true, Snapshot: &device.Snapshot{ICCID: "card-initial"},
		}},
	}}
	s.devices = ctrl
	ctx := context.Background()
	if err := s.store.UpsertDevice(ctx, store.Device{ID: "dev1", Name: "Modem", NetworkEnabled: true}); err != nil {
		t.Fatal(err)
	}
	_, err := s.executeAutomaticTask(ctx, store.AutomaticTask{
		DeviceID: "dev1", ProfileICCID: "card-task", TaskType: "cellular_attach",
		Environment: "cellular", RevertProfile: true,
	}, func(string) {})
	if !errors.Is(err, errProfileListUnavailable) || len(ctrl.switches) != 0 ||
		len(ctrl.actions) != 1 || ctrl.actions[0] != "refresh" {
		t.Fatalf("expected a profile-list failure without touching modem: err=%v, switches=%v, actions=%v", err, ctrl.switches, ctrl.actions)
	}
}

func TestAutomaticTaskUnsafeRevertStopsRetries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failSwitch   bool
		wrongCard    bool
		failFlight   bool
		registration int
	}{
		{name: "revert failed after registration denial", failSwitch: true, registration: 3},
		{name: "successful action but wrong card after revert", wrongCard: true, registration: 1},
		{name: "revert radio transition failed", failFlight: true, registration: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := blockedRegionServer(t, "310260123456789")
			s.vowifi = nil
			ctrl := &unsafeRevertController{
				failSwitch: tc.failSwitch, wrongCard: tc.wrongCard, failFlight: tc.failFlight,
				revertTestController: revertTestController{
					registration: tc.registration, currentICCID: "card-initial",
					fakeDeviceController: fakeDeviceController{entry: device.Device{
						ID: "dev1", Discovered: true, Snapshot: &device.Snapshot{ICCID: "card-initial"},
					}},
				},
			}
			s.devices = ctrl
			ctx := context.Background()
			for _, err := range []error{
				s.store.UpsertDevice(ctx, store.Device{ID: "dev1", Name: "Modem"}),
				s.store.UpsertCardPolicy(ctx, store.CardPolicy{ICCID: "card-initial", Source: "user"}),
				s.store.UpsertCardPolicy(ctx, store.CardPolicy{ICCID: "card-task", Source: "user"}),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err := s.executeAutomaticTask(ctx, store.AutomaticTask{
				DeviceID: "dev1", ProfileICCID: "card-task", TaskType: "cellular_attach",
				Environment: "cellular", RevertProfile: true, Payload: []byte(`{}`),
			}, func(string) {})
			var classified automaticTaskExecutionError
			if err == nil || !errors.As(err, &classified) || classified.retryable {
				t.Fatalf("unsafe restore must stop scheduler retries; got %v", err)
			}
		})
	}
}
