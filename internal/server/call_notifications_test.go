package server

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

func TestIncomingCallNotificationTextFormatting(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 30, 0, 0, time.UTC)
	notification := IncomingCallNotification{
		DeviceID:    "ec20-1",
		DeviceName:  "Main Router",
		DeviceLabel: "Main Router",
		Caller:      "+8613800138000",
		Called:      "+8613900139000",
		Time:        now,
		Environment: "vowifi",
	}

	if notification.Title() != "收到来电" {
		t.Errorf("Title() = %q, want '收到来电'", notification.Title())
	}

	text := notification.Text()
	for _, want := range []string{
		"📞 收到来电",
		"设备  Main Router",
		"来电号码  +861380138000"[:10],
		"被呼号码  +8613900139000",
		"网络  VoWiFi",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Text() omitted %q:\n%s", want, text)
		}
	}

	notification.Environment = "cellular"
	if !strings.Contains(notification.Text(), "网络  基站直连") {
		t.Errorf("Text() in cellular mode omitted '网络  基站直连':\n%s", notification.Text())
	}
}

func TestIncomingCallDeduplication(t *testing.T) {
	now := time.Now()
	key := "test-device:+8613800000000"

	// First call should not be suppressed
	if shouldSuppressDuplicateCall(key, now, time.Minute) {
		t.Fatal("first call unexpectedly suppressed")
	}

	// Immediate duplicate should be suppressed
	if !shouldSuppressDuplicateCall(key, now.Add(5*time.Second), time.Minute) {
		t.Fatal("duplicate call within window was not suppressed")
	}

	// Call after window should be allowed
	if shouldSuppressDuplicateCall(key, now.Add(70*time.Second), time.Minute) {
		t.Fatal("call after window was suppressed")
	}
}

func TestIncomingVoiceCLCCIgnoresDataSessions(t *testing.T) {
	tests := []struct {
		name string
		call map[string]any
		want bool
	}{
		{
			name: "incoming voice ringing",
			call: map[string]any{"direction": 1, "state": 4, "mode": 0},
			want: true,
		},
		{
			name: "incoming voice active",
			call: map[string]any{"direction": 1, "state": 0, "mode": 0},
			want: true,
		},
		{
			name: "incoming packet data active",
			call: map[string]any{"direction": 1, "state": 0, "mode": 1},
			want: false,
		},
		{
			name: "outgoing voice alerting",
			call: map[string]any{"direction": 0, "state": 3, "mode": 0},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isIncomingVoiceCLCC(test.call); got != test.want {
				t.Fatalf("isIncomingVoiceCLCC() = %v, want %v", got, test.want)
			}
		})
	}

	// EC20/EC25 firmware may expose an active packet-data session in CLCC.
	// It must not be treated as an incoming voice call.
	dataCalls := parseCLCC(modem.Response{
		Lines: []string{`+CLCC: 1,1,0,1,0,"",128`},
		Final: "OK",
	})
	if len(dataCalls) != 1 {
		t.Fatalf("parseCLCC() returned %d data calls, want 1", len(dataCalls))
	}
	if isIncomingVoiceCLCC(dataCalls[0]) {
		t.Fatal("active packet-data CLCC record was treated as an incoming voice call")
	}
}

type blockingCallNotificationLog struct {
	started chan struct{}
	release chan struct{}
}

func (log blockingCallNotificationLog) Enabled(context.Context, slog.Level) bool { return true }

func (log blockingCallNotificationLog) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "incoming call detected" {
		log.started <- struct{}{}
		<-log.release
	}
	return nil
}

func (log blockingCallNotificationLog) WithAttrs([]slog.Attr) slog.Handler { return log }

func (log blockingCallNotificationLog) WithGroup(string) slog.Handler { return log }

func TestCellularCallMonitorNotifiesFirstRingWithoutWaitingForDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		database, err := store.Open(ctx, ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		const deviceID = "notification-call-monitor"
		if err := database.UpsertDevice(ctx, store.Device{ID: deviceID, Name: "Monitor test", DeviceType: store.DeviceTypePCIeEC20EC25}); err != nil {
			t.Fatal(err)
		}
		active := `+CLCC: 1,1,0,0,0,"+15555550123",145`
		ringing := `+CLCC: 1,1,4,0,0,"+15555550123",145`
		line := active
		controller := fakeDeviceController{
			entry: device.Device{ID: deviceID, Discovered: true},
			atHandler: func(command string) (modem.Response, error) {
				if command != "AT+CLCC" {
					t.Fatalf("unexpected command: %s", command)
				}
				return modem.Response{Lines: []string{line}, Final: "OK"}, nil
			},
		}
		log := blockingCallNotificationLog{started: make(chan struct{}, 4), release: make(chan struct{})}
		defer close(log.release)
		s := &Server{store: database, devices: controller, logger: slog.New(log)}
		defer s.stopUnobservedCellularCalls(nil)

		s.pollCellularCalls(ctx)
		synctest.Wait()
		if len(log.started) != 0 {
			t.Fatal("active call generated a new incoming call notification")
		}

		line = ringing
		s.pollCellularCalls(ctx)
		synctest.Wait()
		if len(log.started) != 1 || len(s.cellularIncoming) != 1 {
			t.Fatalf("first ring: notifications=%d observed=%d", len(log.started), len(s.cellularIncoming))
		}
		time.Sleep(callDeduplicationWindow + time.Second)
		s.pollCellularCalls(ctx)
		line = active
		s.pollCellularCalls(ctx)
		synctest.Wait()
		if len(log.started) != 1 || len(s.cellularIncoming) != 1 {
			t.Fatalf("ongoing call: notifications=%d observed=%d", len(log.started), len(s.cellularIncoming))
		}

		line = `+CLCC: 1,1,0,0,0,"+15555550124",145`
		s.pollCellularCalls(ctx)
		synctest.Wait()
		if len(log.started) != 1 || len(s.cellularIncoming) != 0 {
			t.Fatalf("reused index: notifications=%d observed=%d", len(log.started), len(s.cellularIncoming))
		}
	})
}

func TestRenderCallWebhookTemplate(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 30, 0, 0, time.UTC)
	message := IncomingCallNotification{
		DeviceID:    "dev-1",
		DeviceName:  "Living Room",
		DeviceLabel: "EC20",
		Caller:      "+8613800000000",
		Called:      "+8613900000000",
		Time:        now,
		Environment: "vowifi",
	}

	got := renderCallWebhookTemplate("{{event}}|{{device_id}}|{{device_name}}|{{device_label}}|{{caller}}|{{called}}|{{environment}}", message)
	want := "call.received|dev-1|Living Room|EC20|+8613800000000|+8613900000000|vowifi"
	if got != want {
		t.Fatalf("renderCallWebhookTemplate() = %q, want %q", got, want)
	}
}

func TestWecomAndLarkCallValues(t *testing.T) {
	location := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 8, 20, 18, 0, 0, 0, location)
	message := IncomingCallNotification{
		DeviceID:    "dev-1",
		DeviceName:  "Office",
		DeviceLabel: "EC20-Office",
		Caller:      "+8613800138000",
		Called:      "+8613900139000",
		Time:        now,
		Environment: "cellular",
	}

	wecom := wecomCallValues(message)
	if wecom["event"] != "call.received" || wecom["title"] != "收到来电" || wecom["number"] != "+8613800138000" {
		t.Fatalf("wecomCallValues = %#v", wecom)
	}
	if !strings.Contains(wecom["message"], "网络  基站直连") {
		t.Fatalf("wecomCallValues message omitted network: %s", wecom["message"])
	}

	lark := larkCallValues(message)
	if lark["event"] != "call.received" || lark["title"] != "收到来电" || lark["device_label"] != "EC20-Office" {
		t.Fatalf("larkCallValues = %#v", lark)
	}
}
