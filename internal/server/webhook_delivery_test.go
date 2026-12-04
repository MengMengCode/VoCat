package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"testing"
	"time"

	"vocat/internal/store"
)

func TestWebhookDeliverySendsCustomAndLegacyPayloads(t *testing.T) {
	const secret = "webhook-test-secret"
	const headerValue = "webhook-test-header"
	endpoint, received := newWebhookDeliveryReceiver(t)
	settings := newSettingsAPITest(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	const timestamp = "2026-12-01T08:30:00Z"

	sms := smsNotification{
		DeviceID: "modem-1", DeviceName: "Modem", DeviceLabel: "Modem \"客厅\"",
		Number: "+15555550111", LocalPhone: "+15555550112", ICCID: "89441000",
		Time: now, Content: "line 1\nline 2\\end",
	}
	call := IncomingCallNotification{
		DeviceID: "modem-1", DeviceName: "Modem", DeviceLabel: "Modem \"客厅\"",
		Caller: "+15555550113", Called: "+15555550112", Environment: "vowifi", Time: now,
	}
	task := automaticTaskNotification{
		Title: "自动任务执行成功", Text: "任务已完成", Time: now,
		Task: store.AutomaticTask{
			ID: 42, Name: "保活短信", DeviceID: "modem-1", TaskType: "sms", Environment: "vowifi",
		},
		Run: store.AutomaticTaskRun{Status: "success", Attempts: 2, Output: "ok"},
	}

	for _, tc := range []struct {
		name           string
		userAgent      string
		textTemplate   string
		customTemplate string
		customBody     map[string]any
		legacyBody     map[string]any
		send           func(*testing.T, map[string]any) error
	}{
		{
			name:           "settings test",
			userAgent:      "vocat-notification-test/1",
			customTemplate: `{"kind":"vocat {{event}}","content":{{message}}}`,
			customBody:     map[string]any{"kind": "vocat test", "content": "vocat notification test"},
			legacyBody:     map[string]any{"event": "test", "message": "vocat notification test"},
			send: func(t *testing.T, config map[string]any) error {
				raw, err := json.Marshal(config)
				if err != nil {
					return err
				}
				response := settings.request(t, http.MethodPost, "/api/settings/notifications/webhook/test", string(raw))
				if response.Code != http.StatusOK {
					return fmt.Errorf("settings test returned %d: %s", response.Code, response.Body.String())
				}
				return nil
			},
		},
		{
			name:           "SMS",
			userAgent:      "vocat-sms-notification/1",
			textTemplate:   "{{number}}: {{text}}",
			customTemplate: `{"title":"VoCat 新短信 - {{device_label}}","content":{{message}}}`,
			customBody: map[string]any{
				"title": "VoCat 新短信 - Modem \"客厅\"", "content": "+15555550111: line 1\nline 2\\end",
			},
			legacyBody: map[string]any{
				"event": "sms.received", "message": "+15555550111: line 1\nline 2\\end", "timestamp": timestamp,
				"device_id": "modem-1", "device_name": "Modem", "device_label": "Modem \"客厅\"",
				"number": "+15555550111", "local_phone": "+15555550112", "iccid": "89441000",
				"recipient": "+15555550112", "content": "line 1\nline 2\\end",
			},
			send: func(_ *testing.T, config map[string]any) error {
				return sendWebhookSMSNotification(ctx, config, sms)
			},
		},
		{
			name:           "call",
			userAgent:      "vocat-call-notification/1",
			textTemplate:   "{{caller}} -> {{called}}",
			customTemplate: `{"title":"{{title}} - {{device_label}}","content":{{message}}}`,
			customBody: map[string]any{
				"title": "收到来电 - Modem \"客厅\"", "content": "+15555550113 -> +15555550112",
			},
			legacyBody: map[string]any{
				"event": "call.received", "message": "+15555550113 -> +15555550112", "timestamp": timestamp,
				"device_id": "modem-1", "device_name": "Modem", "device_label": "Modem \"客厅\"",
				"caller": "+15555550113", "called": "+15555550112", "environment": "vowifi",
			},
			send: func(_ *testing.T, config map[string]any) error {
				return sendCallWebhookNotification(ctx, config, call)
			},
		},
		{
			name:           "automatic task",
			userAgent:      "vocat-automatic-task/1",
			customTemplate: `{"title":"{{title}} - {{task_name}}","output":{{output}}}`,
			customBody:     map[string]any{"title": "自动任务执行成功 - 保活短信", "output": "ok"},
			legacyBody: map[string]any{
				"event": "automatic_task.completed", "message": "任务已完成", "timestamp": timestamp,
				"task_id": float64(42), "task_name": "保活短信", "device_id": "modem-1", "task_type": "sms",
				"environment": "vowifi", "status": "success", "attempts": float64(2), "output": "ok", "error": "",
			},
			send: func(_ *testing.T, config map[string]any) error {
				return sendAutomaticTaskWebhook(ctx, config, task)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				name     string
				template string
				wantBody map[string]any
			}{
				{name: "custom", template: tc.customTemplate, wantBody: tc.customBody},
				{name: "omitted", wantBody: tc.legacyBody},
				{name: "blank", template: " \t\n", wantBody: tc.legacyBody},
			} {
				t.Run(mode.name, func(t *testing.T) {
					config := map[string]any{
						"urls": []string{endpoint}, "secret": secret,
						"headers": map[string]any{"X-Test-Webhook": headerValue},
					}
					if tc.textTemplate != "" {
						config["text_template"] = tc.textTemplate
					}
					if mode.name != "omitted" {
						config["payload_template"] = mode.template
					}
					before := time.Now().Truncate(time.Second)
					if err := tc.send(t, config); err != nil {
						t.Fatal(err)
					}
					var request webhookDeliveryRequest
					select {
					case request = <-received:
					default:
						t.Fatal("webhook endpoint did not receive a request")
					}
					if request.err != nil {
						t.Fatalf("read request body: %v", request.err)
					}
					if request.method != http.MethodPost || request.path != "/hook" {
						t.Errorf("request = %s %s, want POST /hook", request.method, request.path)
					}
					mac := hmac.New(sha256.New, []byte(secret))
					_, _ = mac.Write(request.body)
					for name, want := range map[string]string{
						"Content-Type": "application/json", "User-Agent": tc.userAgent,
						"X-Test-Webhook": headerValue, "X-Vocat-Signature": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
					} {
						if got := request.headers.Get(name); got != want {
							t.Errorf("%s = %q, want %q", name, got, want)
						}
					}

					var gotBody map[string]any
					if err := json.Unmarshal(request.body, &gotBody); err != nil {
						t.Fatalf("decode webhook body: %v", err)
					}
					if tc.name == "settings test" && mode.name != "custom" {
						value, _ := gotBody["timestamp"].(string)
						sent, err := time.Parse(time.RFC3339, value)
						if err != nil || sent.Before(before) || sent.After(time.Now()) {
							t.Errorf("test notification timestamp = %q, want current RFC3339 time", value)
						}
						delete(gotBody, "timestamp")
					}
					if !reflect.DeepEqual(gotBody, mode.wantBody) {
						t.Errorf("body = %#v, want %#v", gotBody, mode.wantBody)
					}
				})
			}
		})
	}
}

type webhookDeliveryRequest struct {
	method  string
	path    string
	headers http.Header
	body    []byte
	err     error
}

func newWebhookDeliveryReceiver(t *testing.T) (string, <-chan webhookDeliveryRequest) {
	t.Helper()
	// The notification client intentionally rejects loopback destinations.
	// Bind an ephemeral port on an allowed private address owned by this host.
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("cannot list local addresses: %v", err)
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.To4() == nil || !ip.IsPrivate() {
			continue
		}
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
		if err != nil {
			continue
		}
		requests := make(chan webhookDeliveryRequest, 1)
		server := &http.Server{
			ReadHeaderTimeout: 2 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
				select {
				case requests <- webhookDeliveryRequest{r.Method, r.URL.Path, r.Header.Clone(), body, err}:
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			}),
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = server.Serve(listener)
		}()
		t.Cleanup(func() {
			_ = server.Close()
			<-done
		})
		return "http://" + listener.Addr().String() + "/hook", requests
	}
	t.Skip("no available private IPv4 address for a local webhook receiver")
	return "", nil
}
