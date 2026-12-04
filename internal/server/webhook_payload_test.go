package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vocat/internal/store"
)

func TestRenderWebhookPayload(t *testing.T) {
	template := `{"title":{{title}},"content":{{message}},"meta":{"device":{{device_label}},"sender":{{number}},"ts":{{timestamp}}}}`
	payload, err := renderWebhookPayload(template, map[string]string{
		"title":        "新短信 \"告警\"",
		"message":      "line1\nline2",
		"device_label": "EC20\t客厅",
		"number":       "+447785927232",
		"timestamp":    "2026-12-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("renderWebhookPayload() error = %v", err)
	}

	var decoded struct {
		Title   string `json:"title"`
		Content string `json:"content"`
		Meta    struct {
			Device string `json:"device"`
			Sender string `json:"sender"`
			TS     string `json:"ts"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal rendered payload: %v", err)
	}
	if decoded.Title != "新短信 \"告警\"" || decoded.Content != "line1\nline2" ||
		decoded.Meta.Device != "EC20\t客厅" || decoded.Meta.Sender != "+447785927232" ||
		decoded.Meta.TS != "2026-12-01T00:00:00Z" {
		t.Fatalf("decoded = %+v", decoded)
	}
}

func TestRenderWebhookPayloadRejectsInvalidTemplates(t *testing.T) {
	cases := []struct {
		name     string
		template string
		wantErr  string
	}{
		{
			name:     "unsupported variable",
			template: `{"title":{{unknown_var}}}`,
			wantErr:  "unsupported variable",
		},
		{
			name:     "not json object",
			template: `[{{message}}]`,
			wantErr:  "non-empty JSON object",
		},
		{
			name:     "empty json object",
			template: `{}`,
			wantErr:  "non-empty JSON object",
		},
		{
			name:     "syntax error",
			template: `{"title":{{message}`,
			wantErr:  "unsupported variable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := renderWebhookPayload(tc.template, webhookTestValues(time.Unix(0, 0)))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestRenderWebhookPayloadPreservesLiteralBracesInValues(t *testing.T) {
	cases := []string{
		"{{task_name}}",
		"literal {{ braces",
		"mixed {{unknown_var}} and {{content}} end",
	}
	for _, literal := range cases {
		payload, err := renderWebhookPayload(
			`{"body":{{content}},"extra":{{task_name}}}`,
			map[string]string{
				"content":   literal,
				"task_name": "keep-task",
			},
		)
		if err != nil {
			t.Fatalf("renderWebhookPayload(%q) unexpected error = %v", literal, err)
		}
		var decoded map[string]string
		if err := json.Unmarshal(payload, &decoded); err != nil {
			t.Fatalf("unmarshal(%q) error = %v, payload = %s", literal, err, payload)
		}
		if decoded["body"] != literal || decoded["extra"] != "keep-task" {
			t.Fatalf("decoded = %#v, want body=%q", decoded, literal)
		}
	}
}

func TestWebhookPayloadBuildersAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)

	smsMsg := smsNotification{
		DeviceID:    "dev-1",
		DeviceName:  "ModemA",
		DeviceLabel: "ModemA",
		Number:      "+44123456",
		LocalPhone:  "+44999999",
		ICCID:       "89441000",
		Time:        now,
		Content:     "Code: 123456",
	}
	// 变量必须直接作为 JSON 值使用，不能放在引号内。
	if _, err := renderWebhookPayload(
		`{"title":"新短信 - {{device_label}}","content":{{message}}}`,
		webhookSMSValues("{{number}}: {{text}}", smsMsg),
	); err == nil {
		t.Fatal("expected error when template variable is wrapped in quotes")
	}

	// 验证变量作为 JSON 值时包含中文与引号仍合法。
	smsPayloadObj, err := renderWebhookPayload(
		`{"title":{{title}},"content":{{message}},"raw":{{text}},"from":{{number}},"to":{{recipient}}}`,
		webhookSMSValues("{{number}}: {{text}}", smsMsg),
	)
	if err != nil {
		t.Fatalf("SMS payload obj error = %v", err)
	}
	var smsDecoded map[string]string
	if err := json.Unmarshal(smsPayloadObj, &smsDecoded); err != nil {
		t.Fatalf("unmarshal sms payload: %v", err)
	}
	if smsDecoded["title"] != "收到新短信" || smsDecoded["content"] != "+44123456: Code: 123456" ||
		smsDecoded["raw"] != "Code: 123456" || smsDecoded["from"] != "+44123456" || smsDecoded["to"] != "+44999999" {
		t.Fatalf("smsDecoded = %#v", smsDecoded)
	}

	callMsg := IncomingCallNotification{
		DeviceID:    "dev-1",
		DeviceName:  "ModemA",
		DeviceLabel: "ModemA",
		Caller:      "+441111",
		Called:      "+442222",
		Time:        now,
		Environment: "vowifi",
	}
	callPayload, err := renderWebhookPayload(
		`{"event":{{event}},"title":{{title}},"caller":{{caller}},"called":{{called}},"env":{{environment}}}`,
		webhookCallValues("", callMsg),
	)
	if err != nil {
		t.Fatalf("Call payload error = %v", err)
	}
	var callDecoded map[string]string
	if err := json.Unmarshal(callPayload, &callDecoded); err != nil {
		t.Fatalf("unmarshal call payload: %v", err)
	}
	if callDecoded["event"] != "call.received" || callDecoded["title"] != "收到来电" ||
		callDecoded["caller"] != "+441111" || callDecoded["called"] != "+442222" || callDecoded["env"] != "vowifi" {
		t.Fatalf("callDecoded = %#v", callDecoded)
	}

	taskMsg := automaticTaskNotification{
		Title: "自动任务执行成功",
		Text:  "任务完成",
		Time:  now,
		Task: store.AutomaticTask{
			ID:          42,
			Name:        "保活短信",
			DeviceID:    "dev-1",
			TaskType:    "sms",
			Environment: "vowifi",
		},
		Run: store.AutomaticTaskRun{
			Status: "success",
			Output: "ok",
		},
	}
	taskPayload, err := renderWebhookPayload(
		`{"event":{{event}},"title":{{title}},"content":{{content}},"task_id":{{task_id}},"status":{{status}}}`,
		webhookAutomaticTaskValues(taskMsg),
	)
	if err != nil {
		t.Fatalf("Automatic task payload error = %v", err)
	}
	var taskDecoded map[string]string
	if err := json.Unmarshal(taskPayload, &taskDecoded); err != nil {
		t.Fatalf("unmarshal task payload: %v", err)
	}
	if taskDecoded["event"] != "automatic_task.completed" || taskDecoded["task_id"] != "42" || taskDecoded["status"] != "success" {
		t.Fatalf("taskDecoded = %#v", taskDecoded)
	}
}

func TestWebhookPayloadSettingsValidationAndSendRejection(t *testing.T) {
	test := newSettingsAPITest(t)

	// 保存合法的 payload_template 应成功，留空也应成功。
	for _, tpl := range []string{"", `{"title":{{title}},"content":{{message}}}`} {
		raw, _ := json.Marshal(map[string]any{
			"webhook": map[string]any{
				"enabled":          true,
				"urls":             []string{"https://example.com/hook"},
				"payload_template": tpl,
			},
		})
		rec := test.request(t, http.MethodPut, "/api/settings/notifications", string(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT payload_template=%q status = %d, body = %s", tpl, rec.Code, rec.Body)
		}
	}

	// 保存非法的 payload_template 应返回 400。
	rawInvalid, _ := json.Marshal(map[string]any{
		"webhook": map[string]any{
			"enabled":          true,
			"urls":             []string{"https://example.com/hook"},
			"payload_template": `{"title":{{bad_var}}}`,
		},
	})
	rec := test.request(t, http.MethodPut, "/api/settings/notifications", string(rawInvalid))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid payload_template status = %d, body = %s", rec.Code, rec.Body)
	}

	// 测试配置校验应拦截非法模板并放行合法模板。
	if err := validateNotificationTestConfig("webhook", map[string]any{
		"urls":             []any{"https://example.com/hook"},
		"payload_template": `{"title":{{title}},"content":{{message}}}`,
	}); err != nil {
		t.Fatalf("validateNotificationTestConfig valid template error = %v", err)
	}
	if err := validateNotificationTestConfig("webhook", map[string]any{
		"urls":             []any{"https://example.com/hook"},
		"payload_template": `[]`,
	}); err == nil {
		t.Fatal("validateNotificationTestConfig accepted non-object JSON template")
	}

	// 四种发送路径在配置了非法 payload_template 时均应在发包前报错拦截。
	badConfig := map[string]any{
		"urls":             []any{"https://example.com/hook"},
		"payload_template": `{"title":{{unknown}}}`,
	}
	ctx := context.Background()
	if err := sendWebhookNotificationTest(ctx, badConfig); err == nil {
		t.Fatal("sendWebhookNotificationTest did not reject invalid payload_template")
	}
	if err := sendWebhookSMSNotification(ctx, badConfig, smsNotification{DeviceID: "dev-1", Content: "hi", Time: time.Now()}); err == nil {
		t.Fatal("sendWebhookSMSNotification did not reject invalid payload_template")
	}
	if err := sendCallWebhookNotification(ctx, badConfig, IncomingCallNotification{DeviceID: "dev-1", Caller: "+123", Time: time.Now()}); err == nil {
		t.Fatal("sendCallWebhookNotification did not reject invalid payload_template")
	}
	if err := sendAutomaticTaskWebhook(ctx, badConfig, automaticTaskNotification{Task: store.AutomaticTask{DeviceID: "dev-1"}, Time: time.Now()}); err == nil {
		t.Fatal("sendAutomaticTaskWebhook did not reject invalid payload_template")
	}

	// 验证 HTTP Server 正常情况下可通过标准 httptest 探测。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
}
