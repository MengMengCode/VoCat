package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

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

// 网关拒绝 Resume 时要重新 Identify，否则会一直重发同一个失效会话。
func TestQQBotControlIdentifiesAfterResumeRejected(t *testing.T) {
	for _, test := range []struct {
		code websocket.StatusCode
		want int
	}{
		{4006, 2}, {4007, 2}, {4900, 2}, {4913, 2}, {websocket.StatusNormalClosure, 2},
		{4008, 6}, {4009, 6},
	} {
		t.Run(fmt.Sprint(int(test.code)), func(t *testing.T) {
			gateway := newQQBotFakeGateway(t)
			gateway.resumeClose = test.code
			useQQBotControlPollInterval(t)
			api := newSettingsAPITest(t)
			saveQQBotControlSetting(t, api.database, nil)
			ctx, cancel := context.WithCancel(context.Background())
			api.server.StartQQBotControl(ctx)
			t.Cleanup(func() {
				cancel()
				api.server.StopQQBotBinding()
			})
			waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 1 && len(g.logins) == 1 })
			gateway.events <- qqBotGatewayFrame{Op: 7}
			waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return len(g.logins) >= 3 })
			gateway.mu.Lock()
			defer gateway.mu.Unlock()
			if gateway.logins[1]["op"] != 6 || gateway.logins[2]["op"] != test.want {
				t.Fatalf("logins after close %d = %v, want Resume then op %d", test.code, gateway.logins[1:3], test.want)
			}
		})
	}
}

// 绑定码需要连接时远程控制立即让出，不等下一次轮询，也不会同时保持两条连接。
func TestQQBotControlYieldsGatewayToCodeBinding(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	previous := qqBotControlPollInterval
	qqBotControlPollInterval = time.Minute
	t.Cleanup(func() { qqBotControlPollInterval = previous })
	api := newSettingsAPITest(t)
	saveQQBotControlSetting(t, api.database, nil)
	ctx, cancel := context.WithCancel(context.Background())
	api.server.StartQQBotControl(ctx)
	t.Cleanup(func() {
		cancel()
		api.server.StopQQBotBinding()
	})
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 1 && len(g.logins) == 1 })

	startQQBotBind(t, api, qqBotBindDraft)
	waitQQBotBind(t, api, qqBotBindWaiting)
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return g.active == 1 && len(g.logins) == 2 })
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

// useQQBotLatestSMS 隔离 /r 使用的最近一条短信。
func useQQBotLatestSMS(t *testing.T) {
	t.Helper()
	previous := qqBotLatestSMS
	qqBotLatestSMS = &qqBotLatestSMSTarget{now: time.Now}
	t.Cleanup(func() { qqBotLatestSMS = previous })
}

// captureQQBotNotifications 截获要发送的通知；*failure 非空时发送失败。
func captureQQBotNotifications(t *testing.T) (sent *[]string, failure *error) {
	t.Helper()
	sent, failure = new([]string), new(error)
	previous := qqBotNotificationSender
	qqBotNotificationSender = func(_ context.Context, _ map[string]any, title, text string) error {
		if *failure != nil {
			return *failure
		}
		*sent = append(*sent, qqBotContent(title, text))
		return nil
	}
	t.Cleanup(func() { qqBotNotificationSender = previous })
	return sent, failure
}

func (test *qqBotControllerTest) saveSMS(t *testing.T, direction, peer, body string) store.SMSMessage {
	t.Helper()
	message, err := test.controller.server.store.SaveSMSMessage(context.Background(), store.SMSMessage{
		DeviceID: "EC20", Peer: peer, Direction: direction, Body: body, Timestamp: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

// notify 按正式流程为一条已保存的短信发送 QQ 通知。
func (test *qqBotControllerTest) notify(message store.SMSMessage, config map[string]any) error {
	ctx := context.Background()
	return sendSMSNotification(ctx, "qqbot", config, test.controller.server.newSMSNotification(ctx, message))
}

func TestQQBotControlRepliesToTaggedSMS(t *testing.T) {
	useQQBotLatestSMS(t)
	sent, _ := captureQQBotNotifications(t)
	test := newQQBotControllerTest(t, fakeDeviceController{})
	enabled := map[string]any{"control_enabled": true}
	first := test.saveSMS(t, "inbound", "10086", "余额 10 元")
	second := test.saveSMS(t, "inbound", "10010", "流量 1 GB")
	outbound := test.saveSMS(t, "outbound", "10000", "查询")
	for _, message := range []store.SMSMessage{first, second} {
		if err := test.notify(message, enabled); err != nil {
			t.Fatal(err)
		}
	}
	tag := fmt.Sprintf("#%d", first.ID)
	if len(*sent) != 2 || !strings.HasSuffix((*sent)[0], "回复「"+tag+" 内容」即可回信。") {
		t.Fatalf("notifications = %q", *sent)
	}
	if err := test.notify(first, map[string]any{}); err != nil || strings.Contains((*sent)[2], "#") {
		t.Fatalf("notification without control = %q, %v", (*sent)[2], err)
	}

	for _, command := range []string{tag + " 收到", "/r " + tag + " 收到"} {
		replies := test.send(t, command)
		qqBotConfirmCode(t, replies)
		if !strings.Contains(replies[0], "向 10086 发送短信：\n收到\n") {
			t.Fatalf("%q prompt = %q", command, replies[0])
		}
	}
	replies := test.send(t, "/r 好的")
	qqBotConfirmCode(t, replies)
	if !strings.Contains(replies[0], "向 10010 发送短信：\n好的\n") {
		t.Fatalf("latest reply prompt = %q", replies[0])
	}
	for _, id := range []int64{outbound.ID, outbound.ID + 1, 0, -1} {
		if replies := test.send(t, fmt.Sprintf("#%d 收到", id)); !strings.Contains(replies[0], "找不到要回复的短信") {
			t.Fatalf("#%d replies = %q", id, replies)
		}
	}

	test.config.DeviceIDs = []string{"OTHER"}
	for _, command := range []string{tag + " 收到", "/r 好的"} {
		if replies := test.send(t, command); !strings.Contains(replies[0], "不在 QQ 机器人的设备范围内") {
			t.Fatalf("out of scope %q replies = %q", command, replies)
		}
	}
}

// /r 后面的纯数字是要发送的内容（如验证码），不是编号。
func TestQQBotControlReplySendsNumericText(t *testing.T) {
	useQQBotLatestSMS(t)
	captureQQBotNotifications(t)
	test := newQQBotControllerTest(t, fakeDeviceController{})
	enabled := map[string]any{"control_enabled": true}
	first := test.saveSMS(t, "inbound", "10086", "a")
	for _, message := range []store.SMSMessage{first, test.saveSMS(t, "inbound", "10010", "b")} {
		if err := test.notify(message, enabled); err != nil {
			t.Fatal(err)
		}
	}
	for _, content := range []string{"123456", fmt.Sprint(first.ID), "1 2"} {
		replies := test.send(t, "/r "+content)
		qqBotConfirmCode(t, replies)
		if !strings.Contains(replies[0], "向 10010 发送短信：\n"+content+"\n") {
			t.Fatalf("/r %s prompt = %q", content, replies[0])
		}
	}
}

// 编号在重启后仍指向原来的短信，删除后不会指向新的短信。
func TestQQBotControlSMSTagSurvivesRestart(t *testing.T) {
	useQQBotLatestSMS(t)
	sent, _ := captureQQBotNotifications(t)
	test := newQQBotControllerTest(t, fakeDeviceController{})
	enabled := map[string]any{"control_enabled": true}
	old := test.saveSMS(t, "inbound", "10086", "旧短信")
	if err := test.notify(old, enabled); err != nil {
		t.Fatal(err)
	}

	// 模拟重启：内存状态清空，只保留数据库。
	qqBotLatestSMS = &qqBotLatestSMSTarget{now: time.Now}
	restarted := newQQBotController(test.controller.server)
	restarted.now = test.controller.now
	test.controller = restarted
	if replies := test.send(t, "/r 好的"); !strings.Contains(replies[0], "没有最近 24 小时内可回复的短信") {
		t.Fatalf("/r after restart = %q", replies)
	}
	if err := test.notify(test.saveSMS(t, "inbound", "10010", "新短信"), enabled); err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf("#%d", old.ID)
	if strings.Contains((*sent)[1], "「"+tag+" ") {
		t.Fatalf("tag %s was reused: %q", tag, (*sent)[1])
	}
	if replies := test.send(t, tag+" 收到"); !strings.Contains(replies[0], "向 10086 发送短信") {
		t.Fatalf("old tag replies = %q", replies)
	}

	if err := test.controller.server.store.DeleteSMSMessage(context.Background(), old.ID); err != nil {
		t.Fatal(err)
	}
	test.saveSMS(t, "inbound", "10000", "再一条")
	if replies := test.send(t, tag+" 收到"); !strings.Contains(replies[0], "找不到要回复的短信") {
		t.Fatalf("deleted tag replies = %q", replies)
	}
}

// 没有送达的通知不会成为 /r 的回复对象。
func TestQQBotControlReplyIgnoresUndeliveredNotification(t *testing.T) {
	useQQBotLatestSMS(t)
	_, failure := captureQQBotNotifications(t)
	test := newQQBotControllerTest(t, fakeDeviceController{})
	enabled := map[string]any{"control_enabled": true}
	if err := test.notify(test.saveSMS(t, "inbound", "10086", "a"), enabled); err != nil {
		t.Fatal(err)
	}
	*failure = errors.New("provider down")
	undelivered := test.saveSMS(t, "inbound", "10010", "b")
	if err := test.notify(undelivered, enabled); !errors.Is(err, *failure) {
		t.Fatalf("failed notification = %v", err)
	}
	if replies := test.send(t, "/r 好的"); !strings.Contains(replies[0], "向 10086 发送短信") {
		t.Fatalf("replies after failure = %q", replies)
	}
	*failure = nil
	if err := test.notify(undelivered, enabled); err != nil {
		t.Fatal(err)
	}
	if replies := test.send(t, "/r 好的"); !strings.Contains(replies[0], "向 10010 发送短信") {
		t.Fatalf("replies after retry = %q", replies)
	}
}

// 超长短信截断正文，保留末尾的回复编号。
func TestQQBotSMSNotificationKeepsTagWhenTruncated(t *testing.T) {
	useQQBotLatestSMS(t)
	sent, _ := captureQQBotNotifications(t)
	test := newQQBotControllerTest(t, fakeDeviceController{})
	for _, length := range []int{1, 1800, 1950, 2000, 5000} {
		message := test.saveSMS(t, "inbound", "10086", strings.Repeat("字", length))
		if err := test.notify(message, map[string]any{"control_enabled": true}); err != nil {
			t.Fatal(err)
		}
		content := (*sent)[len(*sent)-1]
		if runes := len([]rune(content)); runes > maxQQBotContentRunes {
			t.Fatalf("%d-character SMS sent %d characters", length, runes)
		}
		if !strings.HasSuffix(content, fmt.Sprintf("回复「#%d 内容」即可回信。", message.ID)) {
			t.Fatalf("%d-character SMS lost its tag: …%s", length, string([]rune(content)[max(len([]rune(content))-40, 0):]))
		}
		if truncated := strings.Contains(content, "字…\n\n回复"); truncated != (length >= 1950) {
			t.Fatalf("%d-character SMS truncated = %v", length, truncated)
		}
	}
}

func TestQQBotLatestSMSExpires(t *testing.T) {
	now := time.Now()
	latest := &qqBotLatestSMSTarget{now: func() time.Time { return now }}
	if _, ok := latest.get(); ok {
		t.Fatal("empty target found")
	}
	latest.set(qqBotSMSReplyTarget{DeviceID: "EC20", Phone: "10086"})
	if target, ok := latest.get(); !ok || target.Phone != "10086" {
		t.Fatalf("target = %#v, %v", target, ok)
	}
	now = now.Add(qqBotSMSReplyTTL + time.Minute)
	if _, ok := latest.get(); ok {
		t.Fatal("expired target still found")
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

// qqBotUSSDDevices 记录发给网络的 USSD 回复和取消。
type qqBotUSSDDevices struct {
	fakeDeviceController
	inputs   *[]string
	canceled *int
}

func (devices qqBotUSSDDevices) ContinueUSSD(ctx context.Context, sessionID, input string) (device.USSDResult, error) {
	*devices.inputs = append(*devices.inputs, input)
	return devices.fakeDeviceController.ContinueUSSD(ctx, sessionID, input)
}

func (devices qqBotUSSDDevices) CancelUSSD(context.Context, string) error {
	*devices.canceled++
	return nil
}

// startQQBotUSSDTest 返回一个 USSD 会话正在等待回复的控制器。
func startQQBotUSSDTest(t *testing.T) (*qqBotControllerTest, qqBotUSSDDevices) {
	t.Helper()
	test := newQQBotControllerTest(t, fakeDeviceController{
		ussdResult: device.USSDResult{
			Code: "*100#", Text: "1. Balance", Status: "awaiting_input",
			SessionID: "0123456789abcdef", Continueable: true,
		},
	})
	devices := qqBotUSSDDevices{
		fakeDeviceController: test.controller.server.devices.(fakeDeviceController),
		inputs:               new([]string), canceled: new(int),
	}
	test.controller.server.devices = devices
	if replies := test.send(t, "/ussd *100#"); !strings.Contains(replies[0], "1. Balance") {
		t.Fatalf("ussd replies = %q", replies)
	}
	return test, devices
}

func TestQQBotControlKeepsUSSDSessionAcrossCommands(t *testing.T) {
	test, devices := startQQBotUSSDTest(t)
	for _, command := range []string{"/help", "/status", "/sms", "/sms 10086 hi", "取消"} {
		test.send(t, command)
	}
	if *devices.canceled != 0 {
		t.Fatal("canceling a pending SMS also canceled the USSD session")
	}
	if replies := test.send(t, "/ussd_reply 1"); !strings.Contains(replies[0], "1. Balance") {
		t.Fatalf("ussd_reply = %q", replies)
	}
	if replies := test.send(t, "2"); !strings.Contains(replies[0], "1. Balance") {
		t.Fatalf("plain reply = %q", replies)
	}
	if got := strings.Join(*devices.inputs, ","); got != "1,2" {
		t.Fatalf("USSD inputs = %q", got)
	}
	test.now = test.now.Add(qqBotControlInputTTL + time.Second)
	if replies := test.send(t, "/ussd_reply 3"); !strings.Contains(replies[0], "没有等待回复") {
		t.Fatalf("expired session replies = %q", replies)
	}
}

// 「取消」没有其他可放弃的操作时，在网络侧结束 USSD 会话。
func TestQQBotControlCancelEndsUSSDSession(t *testing.T) {
	test, devices := startQQBotUSSDTest(t)
	if replies := test.send(t, "取消"); replies[0] != "USSD 会话已取消。" || *devices.canceled != 1 {
		t.Fatalf("cancel replies = %q, network cancels = %d", replies, *devices.canceled)
	}
	if replies := test.send(t, "取消"); replies[0] != "没有进行中的操作。" {
		t.Fatalf("second cancel replies = %q", replies)
	}
}

// 等待确认时只回复了确认码，不能把它发给 USSD 网络。
func TestQQBotControlDoesNotSendConfirmCodeToUSSD(t *testing.T) {
	test, devices := startQQBotUSSDTest(t)
	code := qqBotConfirmCode(t, test.send(t, "/sms 10086 hi"))
	if replies := test.send(t, code); !strings.Contains(replies[0], "/help") || len(*devices.inputs) != 0 {
		t.Fatalf("replies = %q, USSD inputs = %q", replies, *devices.inputs)
	}
}

// 设备移出范围后，不能再通过已有会话操作它。
func TestQQBotControlUSSDRechecksDeviceScope(t *testing.T) {
	for _, command := range []string{"/ussd_reply 1", "/ussd_cancel", "1", "取消"} {
		t.Run(command, func(t *testing.T) {
			test, devices := startQQBotUSSDTest(t)
			test.config.DeviceIDs = []string{"OTHER"}
			if replies := test.send(t, command); !strings.Contains(replies[0], "EC20 已不在 QQ 机器人的设备范围内") {
				t.Fatalf("replies = %q", replies)
			}
			if len(*devices.inputs) != 0 || *devices.canceled != 0 {
				t.Fatalf("reached the device: inputs = %q, cancels = %d", *devices.inputs, *devices.canceled)
			}
			// 会话已丢弃，设备恢复到范围内也不会继续。
			test.config.DeviceIDs = []string{"EC20"}
			if replies := test.send(t, "/ussd_reply 1"); !strings.Contains(replies[0], "没有等待回复") {
				t.Fatalf("replies after restoring scope = %q", replies)
			}
		})
	}
}

// qqBotESIMDevices 返回两个 Profile，*enabled 是当前启用的下标。
type qqBotESIMDevices struct {
	fakeDeviceController
	enabled *int
}

func (devices qqBotESIMDevices) ESIMInventory(context.Context, string) ([]device.EsimInventoryEntry, error) {
	profiles := []device.EsimProfile{
		{ICCID: "8986000000000000001", Name: "A"},
		{ICCID: "8986000000000000002", Name: "B"},
	}
	profiles[*devices.enabled].State = 1
	return []device.EsimInventoryEntry{{Info: device.EsimInfo{EID: "89049032", AID: "A0", Profiles: profiles}}}, nil
}

// 列出 Profile 之后切换过，再按序号切换时要用最新的启用状态。
func TestQQBotControlSwitchUsesCurrentProfileState(t *testing.T) {
	test := newQQBotControllerTest(t, fakeDeviceController{})
	enabled := 0
	test.controller.server.devices = qqBotESIMDevices{test.controller.server.devices.(fakeDeviceController), &enabled}
	if replies := test.send(t, "/esim"); !strings.Contains(replies[0], "1. A · 当前启用") {
		t.Fatalf("esim replies = %q", replies)
	}
	if replies := test.send(t, "/switch 1"); !strings.Contains(replies[0], "已是当前启用") {
		t.Fatalf("switch to enabled profile = %q", replies)
	}
	enabled = 1
	replies := test.send(t, "/switch 1")
	qqBotConfirmCode(t, replies)
	if !strings.Contains(replies[0], "切换到 A（8986000000000000001）") {
		t.Fatalf("switch back prompt = %q", replies)
	}
	if replies := test.send(t, "/switch 2"); !strings.Contains(replies[0], "已是当前启用") {
		t.Fatalf("switch to newly enabled profile = %q", replies)
	}
	if replies := test.send(t, "/switch 3"); !strings.Contains(replies[0], "序号无效") {
		t.Fatalf("invalid index replies = %q", replies)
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
