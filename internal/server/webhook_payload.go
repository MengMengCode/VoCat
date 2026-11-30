package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var webhookPayloadVariableNames = []string{
	"event",
	"title",
	"message",
	"text",
	"timestamp",
	"time",
	"content",
	"number",
	"caller",
	"called",
	"local_phone",
	"iccid",
	"recipient",
	"device_id",
	"device_name",
	"device_label",
	"environment",
	"task_id",
	"task_name",
	"task_type",
	"status",
	"output",
	"error",
}

// renderWebhookPayload 将通用 Webhook 的 JSON 模板渲染为合法的非空 JSON 对象。
func renderWebhookPayload(template string, values map[string]string) ([]byte, error) {
	for _, name := range webhookPayloadVariableNames {
		encoded, err := json.Marshal(values[name])
		if err != nil {
			return nil, fmt.Errorf("encode webhook template value %q: %w", name, err)
		}
		template = strings.ReplaceAll(template, "{{"+name+"}}", string(encoded))
	}
	if strings.Contains(template, "{{") {
		return nil, errors.New("webhook.payload_template contains an unsupported variable")
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(template), &payload); err != nil || len(payload) == 0 {
		return nil, errors.New("webhook.payload_template must render to a non-empty JSON object")
	}
	return []byte(template), nil
}

// webhookTestValues 构造测试通知使用的模板变量。
func webhookTestValues(now time.Time) map[string]string {
	return map[string]string{
		"event":     "test",
		"title":     "vocat",
		"message":   "vocat notification test",
		"text":      "vocat notification test",
		"content":   "vocat notification test",
		"timestamp": now.UTC().Format(time.RFC3339),
		"time":      now.Local().Format("2006-01-02 15:04:05"),
	}
}

// webhookSMSValues 构造短信通知使用的模板变量，message 复用 text_template 渲染结果。
func webhookSMSValues(textTemplate string, message smsNotification) map[string]string {
	rendered := message.Text()
	if strings.TrimSpace(textTemplate) != "" {
		rendered = renderSMSWebhookTemplate(textTemplate, message)
	}
	return map[string]string{
		"event":        "sms.received",
		"title":        "收到新短信",
		"message":      rendered,
		"text":         message.Content,
		"timestamp":    message.Time.UTC().Format(time.RFC3339),
		"time":         message.Time.Local().Format("2006-01-02 15:04:05"),
		"content":      message.Content,
		"number":       message.Number,
		"local_phone":  message.LocalPhone,
		"iccid":        message.ICCID,
		"recipient":    message.Recipient(),
		"device_id":    message.DeviceID,
		"device_name":  message.DeviceName,
		"device_label": message.DeviceLabel,
	}
}

// webhookCallValues 构造来电通知使用的模板变量。
func webhookCallValues(textTemplate string, message IncomingCallNotification) map[string]string {
	rendered := renderCallWebhookTemplate(textTemplate, message)
	return map[string]string{
		"event":        "call.received",
		"title":        message.Title(),
		"message":      rendered,
		"text":         rendered,
		"timestamp":    message.Time.UTC().Format(time.RFC3339),
		"time":         message.Time.Local().Format("2006-01-02 15:04:05"),
		"content":      message.DetailText(),
		"number":       message.Caller,
		"caller":       message.Caller,
		"called":       message.Called,
		"device_id":    message.DeviceID,
		"device_name":  message.DeviceName,
		"device_label": message.DeviceLabel,
		"environment":  message.Environment,
	}
}

// webhookAutomaticTaskValues 构造自动任务执行通知使用的模板变量。
func webhookAutomaticTaskValues(message automaticTaskNotification) map[string]string {
	return map[string]string{
		"event":       "automatic_task.completed",
		"title":       message.Title,
		"message":     message.Text,
		"text":        message.Text,
		"content":     message.Text,
		"timestamp":   message.Time.UTC().Format(time.RFC3339),
		"time":        message.Time.Local().Format("2006-01-02 15:04:05"),
		"device_id":   message.Task.DeviceID,
		"environment": message.Task.Environment,
		"task_id":     strconv.FormatInt(message.Task.ID, 10),
		"task_name":   message.Task.Name,
		"task_type":   message.Task.TaskType,
		"status":      message.Run.Status,
		"output":      message.Run.Output,
		"error":       message.Run.Error,
	}
}
