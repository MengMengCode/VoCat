package server

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/exportproxy"
	"vocat/internal/modem"
	"vocat/internal/store"
)

type cellularDataTaskController struct {
	registrationTaskController
}

func (c *cellularDataTaskController) Refresh(context.Context, string) (device.Snapshot, error) {
	c.actions = append(c.actions, "refresh")
	return device.Snapshot{ICCID: "test-card", RegistrationStatus: 5, PSAttached: true}, nil
}

func TestCellularDataTaskExecution(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fetchErr error
	}{
		{name: "success"},
		{name: "request failed", fetchErr: errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := blockedRegionServer(t, "310260123456789")
			s.vowifi = nil
			controller := &cellularDataTaskController{registrationTaskController{
				fakeDeviceController: fakeDeviceController{entry: device.Device{
					ID: "dev1", Discovered: true, Snapshot: &device.Snapshot{ICCID: "test-card"},
					Candidate: modem.Candidate{NetworkInterface: "wwan1"},
				}},
			}}
			s.devices = controller
			s.cellularFetch = func(_ context.Context, networkInterface, url string) (exportproxy.FetchResult, error) {
				controller.actions = append(controller.actions, "fetch:"+networkInterface+":"+url)
				return exportproxy.FetchResult{Host: "example.com", StatusCode: 200, BodyBytes: 2048}, tc.fetchErr
			}
			// The saved interface is stale; the live modem interface must win.
			if err := s.store.UpsertDevice(context.Background(), store.Device{ID: "dev1", Name: "Modem", Interface: "wlan0"}); err != nil {
				t.Fatal(err)
			}
			if err := s.store.UpsertCardPolicy(context.Background(), store.CardPolicy{ICCID: "test-card", AirplaneEnabled: true, Source: "user"}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			output, err := s.executeAutomaticTask(ctx, store.AutomaticTask{
				DeviceID: "dev1", ProfileICCID: "test-card", TaskType: "cellular_data", Environment: "cellular",
				Payload: []byte(`{"url":"https://example.com/"}`),
			}, func(string) {})
			if tc.fetchErr == nil {
				if err != nil || output != "已通过蜂窝网卡 wwan1 访问 example.com · HTTP 200 · 响应正文 2.0 KB" {
					t.Fatalf("output=%q error=%v", output, err)
				}
			} else if !errors.Is(err, tc.fetchErr) || output != "" {
				t.Fatalf("output=%q error=%v", output, err)
			}
			// Data is on only around the request, and the saved policy returns
			// even when the request fails.
			want := []string{"flight:false", "automatic:true", "register", "refresh", "refresh", "data:true", "fetch:wwan1:https://example.com/", "data:false", "flight:true"}
			if !reflect.DeepEqual(controller.actions, want) {
				t.Fatalf("actions=%v, want %v", controller.actions, want)
			}
			restored, err := s.store.CardPolicy(context.Background(), "test-card")
			if err != nil || restored.NetworkEnabled || !restored.AirplaneEnabled || restored.Source != "user" {
				t.Fatalf("restored=%+v error=%v", restored, err)
			}
			config, err := s.store.Device(context.Background(), "dev1")
			if err != nil || config.NetworkEnabled {
				t.Fatalf("device=%+v error=%v", config, err)
			}
		})
	}
}

func TestCellularDataTaskValidation(t *testing.T) {
	s := blockedRegionServer(t, "310260123456789")
	for _, tc := range []struct {
		deviceType, environment, url string
		wantError                    bool
	}{
		{store.DeviceTypePCIeEC20EC25, "cellular", "https://example.com/", false},
		{store.DeviceTypePCIeEC20EC25, "vowifi", "https://example.com/", true},
		{store.DeviceTypePCIeEC20EC25, "cellular", "http://example.com/", true},
		{store.DeviceTypePCIeEC20EC25, "cellular", "", true},
		{store.DeviceTypeUSBSIMReader, "cellular", "https://example.com/", true},
	} {
		if err := s.store.UpsertDevice(context.Background(), store.Device{ID: "dev1", Name: "Modem", DeviceType: tc.deviceType}); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"name":"Data","device_id":"dev1","profile_iccid":"test-card","task_type":"cellular_data","environment":%q,"interval_days":90,"start_date":"2026-10-02","run_time":"12:00","timezone":"UTC","payload":{"url":%q}}`, tc.environment, tc.url)
		task, err := s.decodeAutomaticTask(httptest.NewRequest("POST", "/api/automatic-tasks", strings.NewReader(body)), 0)
		if (err != nil) != tc.wantError {
			t.Fatalf("case=%+v error=%v", tc, err)
		}
		if err == nil {
			saved, err := s.store.SaveAutomaticTask(context.Background(), task)
			if err != nil || string(saved.Payload) != `{"url":"https://example.com/"}` {
				t.Fatalf("saved=%+v error=%v", saved, err)
			}
		}
	}
}
