package server

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

const qqBotControlTestOpenID = "user-openid-1"

// saveQQBotControlSetting 保存一份已绑定、开启远程控制的 QQ 机器人配置。
func saveQQBotControlSetting(t *testing.T, database *store.Store, extra map[string]any) {
	t.Helper()
	config := map[string]any{
		"app_id": qqBotTestAppID, "app_secret": qqBotTestSecret,
		"target_openid": qqBotControlTestOpenID, "control_enabled": true,
	}
	for key, value := range extra {
		config[key] = value
	}
	encoded, _ := json.Marshal(config)
	if err := database.UpsertNotificationSetting(context.Background(), store.NotificationSetting{
		Channel: "qqbot", Enabled: true, Config: encoded,
		SensitiveFields: store.DefaultNotificationSensitiveFields("qqbot"),
	}); err != nil {
		t.Fatal(err)
	}
}

func useQQBotControlPollInterval(t *testing.T) {
	t.Helper()
	previous := qqBotControlPollInterval
	qqBotControlPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { qqBotControlPollInterval = previous })
}

// startQQBotControlTest 连接假网关并启动远程控制，返回假网关和设置测试环境。
func startQQBotControlTest(t *testing.T) (*qqBotFakeGateway, settingsAPITest) {
	t.Helper()
	gateway := newQQBotFakeGateway(t)
	useQQBotControlPollInterval(t)
	api := newSettingsAPITest(t)
	saveQQBotControlSetting(t, api.database, nil)
	ctx, cancel := context.WithCancel(context.Background())
	api.server.StartQQBotControl(ctx)
	t.Cleanup(func() {
		cancel()
		api.server.StopQQBotBinding()
	})
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 1 && len(g.logins) >= 1 })
	return gateway, api
}

func waitQQBotGateway(t *testing.T, gateway *qqBotFakeGateway, done func(*qqBotFakeGateway) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gateway.mu.Lock()
		ok := done(gateway)
		gateway.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			gateway.mu.Lock()
			defer gateway.mu.Unlock()
			t.Fatalf("gateway condition not met: active=%d logins=%v replies=%v", gateway.active, gateway.logins, gateway.replies)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pushQQBotMessage(gateway *qqBotFakeGateway, id, openID, content string) {
	payload, _ := json.Marshal(map[string]any{
		"id": id, "content": content, "author": map[string]string{"user_openid": openID},
	})
	gateway.push("C2C_MESSAGE_CREATE", string(payload))
}

func TestQQBotControlRepliesOnlyToBoundUser(t *testing.T) {
	gateway, _ := startQQBotControlTest(t)
	gateway.mu.Lock()
	login := gateway.logins[0]
	gateway.mu.Unlock()
	if login["op"] != 2 {
		t.Fatalf("first login = %#v, want Identify", login)
	}

	pushQQBotMessage(gateway, "m1", "someone-else", "/help")
	pushQQBotMessage(gateway, "m2", qqBotControlTestOpenID, "/help")
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return len(g.replies) >= 1 })
	time.Sleep(50 * time.Millisecond)

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.replies) != 1 {
		t.Fatalf("replies = %#v, want only the bound user's", gateway.replies)
	}
	reply := gateway.replies[0]
	if reply["path"] != "/v2/users/"+qqBotControlTestOpenID+"/messages" || reply["msg_id"] != "m2" ||
		reply["msg_seq"] != float64(1) || !strings.Contains(fmt.Sprint(reply["content"]), "/status") {
		t.Fatalf("reply = %#v", reply)
	}
}

func TestQQBotControlAnswersCallAsReceiveOnly(t *testing.T) {
	gateway, _ := startQQBotControlTest(t)
	pushQQBotMessage(gateway, "m1", qqBotControlTestOpenID, "/call 10086")
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return len(g.replies) >= 1 })
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.replies[0]["content"] != telegramVoiceReceiveOnly {
		t.Fatalf("reply = %#v", gateway.replies[0])
	}
}

func TestQQBotControlResumesAfterReconnect(t *testing.T) {
	gateway, _ := startQQBotControlTest(t)
	gateway.events <- qqBotGatewayFrame{Op: 7}
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return len(g.logins) >= 2 && g.active == 1 })
	gateway.mu.Lock()
	resume := gateway.logins[1]
	gateway.mu.Unlock()
	data, _ := resume["d"].(map[string]any)
	if resume["op"] != 6 || data["session_id"] != "s" || data["token"] != "QQBot gateway-token" {
		t.Fatalf("second login = %#v, want Resume of session s", resume)
	}
}

func TestQQBotControlDisconnectsWhenDisabled(t *testing.T) {
	gateway, api := startQQBotControlTest(t)
	saveQQBotControlSetting(t, api.database, map[string]any{"control_enabled": false})
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 0 })
	time.Sleep(100 * time.Millisecond)
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.active != 0 || len(gateway.logins) != 1 {
		t.Fatalf("active=%d logins=%d after disabling control", gateway.active, len(gateway.logins))
	}
}

func TestQQBotControlPausesDuringBinding(t *testing.T) {
	gateway, api := startQQBotControlTest(t)
	session := &qqBotBindSession{Status: qqBotBindWaiting, cancel: func() {}}
	api.server.qqBotBindMu.Lock()
	api.server.qqBotBind = session
	api.server.qqBotBindMu.Unlock()
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 0 })

	api.server.qqBotBindMu.Lock()
	session.Status = qqBotBindBound
	api.server.qqBotBindMu.Unlock()
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 1 && len(g.logins) >= 2 })
}

// qqBotControllerTest 直接执行命令，不经过网关。
type qqBotControllerTest struct {
	controller *qqBotController
	config     qqBotControlConfig
	now        time.Time
}

func newQQBotControllerTest(t *testing.T, devices fakeDeviceController, deviceIDs ...string) *qqBotControllerTest {
	t.Helper()
	database, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	for _, id := range append([]string{"EC20"}, deviceIDs...) {
		if err := database.UpsertDevice(context.Background(), store.Device{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	devices.entry = device.Device{ID: "EC20", Discovered: true}
	test := &qqBotControllerTest{
		controller: newQQBotController(&Server{store: database, devices: devices}),
		config:     qqBotControlConfig{OpenID: qqBotControlTestOpenID, DeviceIDs: []string{"EC20"}},
		now:        time.Now(),
	}
	test.controller.now = func() time.Time { return test.now }
	return test
}

func (test *qqBotControllerTest) send(t *testing.T, text string) []string {
	t.Helper()
	var replies []string
	test.controller.execute(context.Background(), test.config, text, func(reply string) { replies = append(replies, reply) })
	return replies
}

var qqBotConfirmCodePattern = regexp.MustCompile(`确认 ([0-9]{4})`)

func qqBotConfirmCode(t *testing.T, replies []string) string {
	t.Helper()
	if len(replies) != 1 {
		t.Fatalf("replies = %q, want one confirmation prompt", replies)
	}
	match := qqBotConfirmCodePattern.FindStringSubmatch(replies[0])
	if match == nil {
		t.Fatalf("reply %q has no confirmation code", replies[0])
	}
	return match[1]
}

func TestQQBotControlATRequiresConfirmation(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{
		atResponse: modem.Response{Lines: []string{"+CSQ: 18,99"}, Final: "OK"},
	})
	code := qqBotConfirmCode(t, test.send(t, "/at AT+CSQ"))
	wrong := "0000"
	if code == wrong {
		wrong = "1111"
	}
	if replies := test.send(t, "确认 "+wrong); len(replies) != 1 || replies[0] != "确认码不正确。" {
		t.Fatalf("wrong code replies = %q", replies)
	}
	replies := test.send(t, "确认 "+code)
	if len(replies) != 1 || !strings.Contains(replies[0], "+CSQ: 18,99") {
		t.Fatalf("confirmed replies = %q", replies)
	}
	if replies := test.send(t, "确认 "+code); !strings.Contains(replies[0], "没有待确认的操作") {
		t.Fatalf("second confirmation replies = %q", replies)
	}
	if replies := test.send(t, "/at AT+CFUN=0"); !strings.Contains(replies[0], "AT 指令无效") {
		t.Fatalf("guarded AT replies = %q", replies)
	}
}

func TestQQBotControlSMSConfirmationCanBeCanceledAndExpires(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{})
	qqBotConfirmCode(t, test.send(t, "/sms 10086 查询余额"))
	if replies := test.send(t, "取消"); replies[0] != "已取消。" {
		t.Fatalf("cancel replies = %q", replies)
	}
	code := qqBotConfirmCode(t, test.send(t, "/sms EC20 10086 查询余额"))
	test.now = test.now.Add(qqBotControlConfirmTTL + time.Second)
	if replies := test.send(t, "确认 "+code); !strings.Contains(replies[0], "已过期") {
		t.Fatalf("expired confirmation replies = %q", replies)
	}
}

func TestQQBotControlSMSStepByStep(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{})
	if replies := test.send(t, "/sms"); !strings.Contains(replies[0], "收件号码") {
		t.Fatalf("replies = %q", replies)
	}
	if replies := test.send(t, "10086"); !strings.Contains(replies[0], "短信内容") {
		t.Fatalf("replies = %q", replies)
	}
	replies := test.send(t, "查询 余额")
	qqBotConfirmCode(t, replies)
	if !strings.Contains(replies[0], "10086") || !strings.Contains(replies[0], "查询 余额") {
		t.Fatalf("prompt = %q", replies[0])
	}
}

func TestQQBotControlRequiresDeviceWhenSeveralInScope(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{}, "EG25", "OUTSIDE")
	test.config.DeviceIDs = []string{"EC20", "EG25"}
	if replies := test.send(t, "/sms 10086 hi"); !strings.Contains(replies[0], "请在命令后指定设备 ID") {
		t.Fatalf("replies = %q", replies)
	}
	if replies := test.send(t, "/sms OUTSIDE 10086 hi"); !strings.Contains(replies[0], "不在 QQ 机器人的设备范围内") {
		t.Fatalf("replies = %q", replies)
	}
	qqBotConfirmCode(t, test.send(t, "/sms EC20 10086 hi"))
}

func TestQQBotControlRepliesToTaggedSMS(t *testing.T) {
	previous := qqBotSMSReplies
	qqBotSMSReplies = &qqBotSMSReplyRegistry{now: time.Now}
	t.Cleanup(func() { qqBotSMSReplies = previous })

	notification := smsNotification{DeviceID: "EC20", DeviceLabel: "EC20", Number: "10086", Content: "余额 10 元"}
	config := map[string]any{"control_enabled": true}
	text := qqBotSMSNotificationText(config, notification)
	if !strings.Contains(text, "回复「#1 内容」") {
		t.Fatalf("notification text = %q", text)
	}
	if plain := qqBotSMSNotificationText(map[string]any{}, notification); strings.Contains(plain, "#") {
		t.Fatalf("notification without control = %q", plain)
	}

	test := newQQBotControllerTest(t, fakeDeviceController{})
	replies := test.send(t, "#1 收到")
	qqBotConfirmCode(t, replies)
	if !strings.Contains(replies[0], "向 10086 发送短信") || !strings.Contains(replies[0], "收到") {
		t.Fatalf("tag reply prompt = %q", replies[0])
	}
	qqBotConfirmCode(t, test.send(t, "/r 好的"))
	if replies := test.send(t, "#9 收到"); !strings.Contains(replies[0], "找不到要回复的短信") {
		t.Fatalf("unknown tag replies = %q", replies)
	}

	test.config.DeviceIDs = []string{"OTHER"}
	if replies := test.send(t, "#1 收到"); !strings.Contains(replies[0], "不在 QQ 机器人的设备范围内") {
		t.Fatalf("out of scope replies = %q", replies)
	}
}

func TestQQBotSMSReplyRegistryExpires(t *testing.T) {
	now := time.Now()
	registry := &qqBotSMSReplyRegistry{now: func() time.Time { return now }}
	tag := registry.add("EC20", "10086")
	if _, ok := registry.lookup(tag); !ok {
		t.Fatal("tag not found")
	}
	now = now.Add(qqBotSMSReplyTTL + time.Minute)
	if _, ok := registry.lookup(tag); ok {
		t.Fatal("expired tag still found")
	}
	if _, ok := registry.latest(); ok {
		t.Fatal("expired latest still found")
	}
}

func TestQQBotControlInteractiveUSSD(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{
		ussdResult: device.USSDResult{
			Code: "*100#", Text: "1. Balance", Status: "awaiting_input",
			SessionID: "0123456789abcdef", Continueable: true,
		},
	})
	replies := test.send(t, "/ussd *100#")
	if len(replies) != 1 || !strings.Contains(replies[0], "1. Balance") || !strings.Contains(replies[0], "/ussd_cancel") {
		t.Fatalf("ussd replies = %q", replies)
	}
	if strings.Contains(replies[0], "点击下方按钮") {
		t.Fatalf("ussd reply mentions Telegram buttons: %q", replies[0])
	}
	if replies := test.send(t, "1"); !strings.Contains(replies[0], "1. Balance") {
		t.Fatalf("continued replies = %q", replies)
	}
	if replies := test.send(t, "/ussd_cancel"); replies[0] != "USSD 会话已取消。" {
		t.Fatalf("cancel replies = %q", replies)
	}
	if replies := test.send(t, "/ussd_reply 1"); !strings.Contains(replies[0], "没有等待回复") {
		t.Fatalf("reply after cancel = %q", replies)
	}
}

func TestQQBotControlSwitchNeedsProfileList(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{})
	if replies := test.send(t, "/switch 2"); !strings.Contains(replies[0], "序号无效") {
		t.Fatalf("replies = %q", replies)
	}
	if replies := test.send(t, "/switch"); !strings.Contains(replies[0], "用法") {
		t.Fatalf("replies = %q", replies)
	}
}

func TestSplitQQBotContentKeepsLinesUnderLimit(t *testing.T) {
	line := strings.Repeat("字", 900) + "\n"
	chunks := splitQQBotContent(strings.Repeat(line, 5), 2)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	for _, chunk := range chunks {
		if len([]rune(chunk)) > maxQQBotContentRunes {
			t.Fatalf("chunk has %d runes", len([]rune(chunk)))
		}
	}
	if !strings.HasSuffix(chunks[1], "…") {
		t.Fatalf("truncated chunk does not end with an ellipsis: %q", chunks[1][len(chunks[1])-10:])
	}
}
