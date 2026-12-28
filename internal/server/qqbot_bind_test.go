package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"vocat/internal/store"
)

// qqBotFakeGateway 模拟令牌接口、/gateway、WebSocket 网关和消息接口。
type qqBotFakeGateway struct {
	t        *testing.T
	server   *httptest.Server
	events   chan qqBotGatewayFrame
	mu       sync.Mutex
	identify map[string]any
	replies  []map[string]any
	// logins 记录每次连接的登录帧（op 2 Identify 或 op 6 Resume）；active 是当前连接数。
	logins     []map[string]any
	loginTimes []time.Time
	active     int
	// resumeClose 非零时网关用该关闭码拒绝 Resume。
	resumeClose websocket.StatusCode
	// invalidSession 为真时网关在 Identify 后返回 op 9。
	invalidSession bool
	// connects 是建立过的连接数，heartbeats 是收到的心跳数。
	connects   int
	heartbeats int
	// heartbeatInterval 是 Hello 中的心跳间隔（毫秒）；ignoreHeartbeats 为真时不确认心跳；
	// silent 为真时连接后什么都不发。
	heartbeatInterval int
	ignoreHeartbeats  bool
	silent            bool
	// 扫码绑定：每个任务的密钥、轮询次数，以及决定轮询结果的函数。
	qrKeys   map[string][]byte
	qrTasks  int
	qrPolls  map[string]int
	qrResult func(taskID string, poll int, key []byte) map[string]any
}

func newQQBotFakeGateway(t *testing.T) *qqBotFakeGateway {
	t.Helper()
	gateway := &qqBotFakeGateway{
		t: t, events: make(chan qqBotGatewayFrame, 4), heartbeatInterval: 5000,
		qrKeys: map[string][]byte{}, qrPolls: map[string]int{},
	}
	gateway.server = httptest.NewServer(http.HandlerFunc(gateway.serve))
	t.Cleanup(gateway.server.Close)

	previousTokens := qqBotTokens
	qqBotTokens = &qqBotTokenCache{entries: map[string]qqBotToken{}, now: time.Now}
	previousEnv := qqBotBindEnvironment
	qqBotBindEnvironment = func(context.Context, map[string]any) (qqBotBindEnv, error) {
		return qqBotBindEnv{
			client: gateway.server.Client(),
			endpoints: qqBotEndpoints{
				TokenURL: gateway.server.URL + "/app/getAppAccessToken", APIBase: gateway.server.URL,
				ConnectBase: gateway.server.URL,
			},
			checkGateway: func(_ context.Context, raw string) (string, error) { return raw, nil },
			retryDelay:   10 * time.Millisecond,
			pollInterval: 10 * time.Millisecond,
		}, nil
	}
	t.Cleanup(func() {
		qqBotTokens = previousTokens
		qqBotBindEnvironment = previousEnv
	})
	return gateway
}

func (gateway *qqBotFakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/app/getAppAccessToken":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["appId"] != qqBotTestAppID || body["clientSecret"] != qqBotTestSecret {
			_, _ = w.Write([]byte(`{"code":100016,"message":"invalid appid or secret"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"gateway-token","expires_in":"7200"}`))
	case "/gateway":
		if r.Header.Get("Authorization") != "QQBot gateway-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"url": "ws" + strings.TrimPrefix(gateway.server.URL, "http") + "/ws"})
	case "/ws":
		gateway.serveWebSocket(w, r)
	case "/lite/create_bind_task":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		key, err := base64.StdEncoding.DecodeString(body["key"])
		if err != nil || len(key) != 32 {
			_, _ = w.Write([]byte(`{"retcode":1,"msg":"bad key"}`))
			return
		}
		gateway.mu.Lock()
		gateway.qrTasks++
		id := fmt.Sprintf("task-%d", gateway.qrTasks)
		gateway.qrKeys[id] = key
		gateway.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"retcode":0,"msg":"ok","data":{"task_id":%q}}`, id)
	case "/lite/poll_bind_result":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		gateway.mu.Lock()
		key, ok := gateway.qrKeys[body["task_id"]]
		gateway.qrPolls[body["task_id"]]++
		poll := gateway.qrPolls[body["task_id"]]
		result := gateway.qrResult
		gateway.mu.Unlock()
		if !ok {
			_, _ = w.Write([]byte(`{"retcode":2,"msg":"unknown task"}`))
			return
		}
		data := map[string]any{"status": qqBotQRPending}
		if result != nil {
			data = result(body["task_id"], poll, key)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"retcode": 0, "msg": "ok", "data": data})
	default:
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["path"] = r.URL.Path
		gateway.mu.Lock()
		gateway.replies = append(gateway.replies, body)
		gateway.mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"reply-1"}`))
	}
}

func (gateway *qqBotFakeGateway) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		gateway.t.Errorf("accept: %v", err)
		return
	}
	defer conn.CloseNow()
	gateway.mu.Lock()
	gateway.active++
	gateway.connects++
	gateway.mu.Unlock()
	defer func() {
		gateway.mu.Lock()
		gateway.active--
		gateway.mu.Unlock()
	}()
	ctx := r.Context()
	send := func(frame qqBotGatewayFrame) {
		payload, _ := json.Marshal(frame)
		_ = conn.Write(ctx, websocket.MessageText, payload)
	}
	if gateway.silent {
		_, _, _ = conn.Read(ctx)
		return
	}
	send(qqBotGatewayFrame{Op: 10, D: json.RawMessage(fmt.Sprintf(`{"heartbeat_interval":%d}`, gateway.heartbeatInterval))})
	_, raw, err := conn.Read(ctx)
	if err != nil {
		return
	}
	var identify struct {
		Op int            `json:"op"`
		D  map[string]any `json:"d"`
	}
	_ = json.Unmarshal(raw, &identify)
	gateway.mu.Lock()
	gateway.identify = identify.D
	gateway.logins = append(gateway.logins, map[string]any{"op": identify.Op, "d": identify.D})
	gateway.loginTimes = append(gateway.loginTimes, time.Now())
	gateway.mu.Unlock()
	if identify.Op == 6 && gateway.resumeClose != 0 {
		_ = conn.Close(gateway.resumeClose, "")
		return
	}
	if gateway.invalidSession {
		send(qqBotGatewayFrame{Op: 9, D: json.RawMessage(`false`)})
		return
	}
	sequence := int64(1)
	if identify.Op == 6 {
		if resumed, ok := identify.D["seq"].(float64); ok {
			sequence = int64(resumed) + 1
		}
		send(qqBotGatewayFrame{Op: 0, S: &sequence, T: "RESUMED", D: json.RawMessage(`""`)})
	} else {
		send(qqBotGatewayFrame{Op: 0, S: &sequence, T: "READY", D: json.RawMessage(`{"session_id":"s"}`)})
	}
	// 后台读取心跳，避免阻塞客户端写入；连接关闭时通知下面的循环退出。
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame qqBotGatewayFrame
			if json.Unmarshal(raw, &frame) != nil || frame.Op != 1 {
				continue
			}
			gateway.mu.Lock()
			gateway.heartbeats++
			gateway.mu.Unlock()
			if !gateway.ignoreHeartbeats {
				send(qqBotGatewayFrame{Op: 11})
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closed:
			return
		case frame := <-gateway.events:
			sequence++
			frame.S = &sequence
			send(frame)
		}
	}
}

func (gateway *qqBotFakeGateway) push(kind, data string) {
	gateway.events <- qqBotGatewayFrame{Op: 0, T: kind, D: json.RawMessage(data)}
}

func waitQQBotBind(t *testing.T, api settingsAPITest, want qqBotBindStatus) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response := api.request(t, http.MethodGet, "/api/settings/notifications/qqbot/bind", "")
		data, _ := decodeSettingsResponse(t, response)["data"].(map[string]any)
		if data != nil && data["status"] == string(want) {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("bind status = %#v, want %s", data, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func beginQQBotBind(t *testing.T, api settingsAPITest, body string) map[string]any {
	t.Helper()
	response := api.request(t, http.MethodPost, "/api/settings/notifications/qqbot/bind", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("start bind: %d %s", response.Code, response.Body)
	}
	// 先停止并等待后台协程退出，再由 newQQBotFakeGateway 的 cleanup 恢复全局变量。
	t.Cleanup(api.server.StopQQBotBinding)
	data, _ := decodeSettingsResponse(t, response)["data"].(map[string]any)
	return data
}

var qqBotBindCodePattern = regexp.MustCompile(`^VOCAT-[2-9A-HJKMNP-Z]{5}-[2-9A-HJKMNP-Z]{5}$`)

func checkQQBotBindCode(t *testing.T, data map[string]any) string {
	t.Helper()
	code, _ := data["code"].(string)
	if data["mode"] != "code" || !qqBotBindCodePattern.MatchString(code) {
		t.Fatalf("bind = %#v", data)
	}
	return code
}

func startQQBotBind(t *testing.T, api settingsAPITest, body string) string {
	t.Helper()
	return checkQQBotBindCode(t, beginQQBotBind(t, api, body))
}

func storedQQBotConfig(t *testing.T, api settingsAPITest) (store.NotificationSetting, map[string]any) {
	t.Helper()
	setting, err := api.database.NotificationSetting(context.Background(), "qqbot")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(setting.Config, &config); err != nil {
		t.Fatal(err)
	}
	return setting, config
}

const qqBotBindDraft = `{"enabled":true,"app_id":"102000001","app_secret":"test-secret-value"}`

func TestQQBotBindsDirectMessageSender(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	code := startQQBotBind(t, api, qqBotBindDraft)
	waitQQBotBind(t, api, qqBotBindWaiting)

	gateway.mu.Lock()
	identify := gateway.identify
	gateway.mu.Unlock()
	if identify["token"] != "QQBot gateway-token" || identify["intents"] != float64(qqBotGatewayIntents) {
		t.Fatalf("identify = %#v", identify)
	}

	// 不含绑定码的消息被忽略。
	gateway.push("C2C_MESSAGE_CREATE", `{"id":"m0","content":"hello","author":{"user_openid":"OTHER"}}`)
	gateway.push("C2C_MESSAGE_CREATE", `{"id":"m1","content":" `+strings.ToLower(code)+` ","author":{"user_openid":"USER_OPENID_1"}}`)
	data := waitQQBotBind(t, api, qqBotBindBound)
	if data["mode"] != "code" || strings.Contains(mustString(t, data), "USER_OPENID_1") {
		t.Fatalf("status = %#v", data)
	}

	setting, config := storedQQBotConfig(t, api)
	// 完成绑定后自动启用通道。
	if !setting.Enabled || config["target_openid"] != "USER_OPENID_1" ||
		config["app_id"] != qqBotTestAppID || config["app_secret"] != qqBotTestSecret {
		t.Fatalf("stored enabled=%v config=%#v", setting.Enabled, config)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		gateway.mu.Lock()
		replies := append([]map[string]any(nil), gateway.replies...)
		gateway.mu.Unlock()
		if len(replies) == 1 {
			reply := replies[0]
			if reply["path"] != "/v2/users/USER_OPENID_1/messages" || reply["msg_id"] != "m1" || reply["content"] != qqBotBindReply {
				t.Fatalf("reply = %#v", reply)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replies = %#v", replies)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustString(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestQQBotBindKeepsSavedSettings(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	if response := api.request(t, http.MethodPut, "/api/settings/notifications",
		`{"qqbot":{"enabled":true,"app_id":"102000001","app_secret":"test-secret-value","target_openid":"OLD","device_ids":["a"]}}`); response.Code != http.StatusOK {
		t.Fatalf("save: %d %s", response.Code, response.Body)
	}
	// 表单回传掩码，使用已保存的 AppSecret。
	code := startQQBotBind(t, api, `{"app_id":"102000001","app_secret":"`+store.SecretMask+`"}`)
	waitQQBotBind(t, api, qqBotBindWaiting)
	gateway.push("C2C_MESSAGE_CREATE", `{"id":"m2","content":"`+code+`","author":{"user_openid":"USER_OPENID_2"}}`)
	waitQQBotBind(t, api, qqBotBindBound)

	setting, config := storedQQBotConfig(t, api)
	ids, _ := config["device_ids"].([]any)
	if !setting.Enabled || config["target_openid"] != "USER_OPENID_2" || config["app_secret"] != qqBotTestSecret || len(ids) != 1 {
		t.Fatalf("stored enabled=%v config=%#v", setting.Enabled, config)
	}
}

func TestQQBotBindRejectsBadCredentials(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	if response := api.request(t, http.MethodPost, "/api/settings/notifications/qqbot/bind", `{"app_id":"abc"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid app id: %d", response.Code)
	}
	startQQBotBind(t, api, `{"app_id":"102000001","app_secret":"wrong-secret"}`)
	data := waitQQBotBind(t, api, qqBotBindFailed)
	if text, _ := data["error"].(string); !strings.Contains(text, "100016") || strings.Contains(text, "wrong-secret") {
		t.Fatalf("error = %q", text)
	}
}

func TestQQBotBindReportsInvalidSessionAndCancels(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	gateway.invalidSession = true
	api := newSettingsAPITest(t)
	binding := beginQQBotBind(t, api, qqBotBindDraft)
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := decodeSettingsResponse(t, api.request(t, http.MethodGet, "/api/settings/notifications/qqbot/bind", ""))["data"].(map[string]any)
		if text, _ := data["error"].(string); strings.Contains(text, "rejected the session") {
			if data["status"] != string(qqBotBindConnecting) {
				t.Fatalf("status = %#v", data)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status = %#v", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	response := api.request(t, http.MethodDelete, "/api/settings/notifications/qqbot/bind?id="+binding["id"].(string), "")
	if response.Code != http.StatusOK {
		t.Fatalf("cancel: %d", response.Code)
	}
	waitQQBotBind(t, api, qqBotBindCanceled)
	if _, err := api.database.NotificationSetting(context.Background(), "qqbot"); err == nil {
		t.Fatal("canceled binding saved a setting")
	}
}

func TestQQBotBindMatchesOnlyMessagesWithCode(t *testing.T) {
	for _, test := range []struct {
		kind, data string
		ok         bool
	}{
		{"C2C_MESSAGE_CREATE", `{"content":"VOCAT-123456","author":{"user_openid":"U"}}`, true},
		{"C2C_MESSAGE_CREATE", `{"content":"VOCAT-654321","author":{"user_openid":"U"}}`, false},
		{"C2C_MESSAGE_CREATE", `{"content":"VOCAT-123456","author":{"user_openid":"a/b"}}`, false},
		// 只支持单聊：群消息即使包含绑定码也忽略。
		{"GROUP_AT_MESSAGE_CREATE", `{"content":"VOCAT-123456","group_openid":"G","author":{"user_openid":"U"}}`, false},
		{"AT_MESSAGE_CREATE", `{"content":"VOCAT-123456","author":{"user_openid":"U"}}`, false},
	} {
		if _, ok := matchQQBotBindEvent(test.kind, json.RawMessage(test.data), "VOCAT-123456"); ok != test.ok {
			t.Errorf("%s %s: ok=%v", test.kind, test.data, ok)
		}
	}
}

func TestQQBotGatewayURLMustBeWSS(t *testing.T) {
	for _, raw := range []string{"ws://api.sgroup.qq.com/websocket", "https://api.sgroup.qq.com/websocket", "wss://127.0.0.1/websocket"} {
		if _, err := checkQQBotGatewayURL(context.Background(), raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// sealQQBotSecret 按开放平台格式加密：12 字节 nonce + 密文 + 16 字节 tag。
func sealQQBotSecret(t *testing.T, key []byte, secret string) string {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(secret), nil))
}

func TestQQBotQRBindSavesScannedBotAndRecipient(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	gateway.qrResult = func(taskID string, poll int, key []byte) map[string]any {
		switch {
		case taskID == "task-1" && poll == 1:
			return map[string]any{"status": qqBotQRPending}
		case taskID == "task-1":
			// 第一个二维码过期，应自动换新。
			return map[string]any{"status": qqBotQRExpired}
		default:
			return map[string]any{
				"status": qqBotQRCompleted, "bot_appid": 102000001,
				"bot_encrypt_secret": sealQQBotSecret(t, key, qqBotTestSecret),
				"user_openid":        "USER_OPENID_QR",
			}
		}
	}
	api := newSettingsAPITest(t)
	// 已保存的设备过滤在扫码后保留，凭据和接收方被替换。
	if response := api.request(t, http.MethodPut, "/api/settings/notifications",
		`{"qqbot":{"enabled":true,"app_id":"1","app_secret":"old-secret","target_openid":"OLD","device_ids":["a"]}}`); response.Code != http.StatusOK {
		t.Fatalf("save: %d %s", response.Code, response.Body)
	}
	// 扫码不需要预先填写凭据。
	data := beginQQBotBind(t, api, `{"mode":"qr"}`)
	qrURL, _ := data["qr_url"].(string)
	if data["mode"] != "qr" || data["status"] != string(qqBotBindWaiting) ||
		!strings.Contains(qrURL, "/qqbot/openclaw/connect.html?") || !strings.Contains(qrURL, "task_id=task-1") {
		t.Fatalf("bind = %#v", data)
	}
	data = waitQQBotBind(t, api, qqBotBindBound)
	if text := mustString(t, data); strings.Contains(text, qqBotTestSecret) || strings.Contains(text, "USER_OPENID_QR") {
		t.Fatalf("status leaks binding: %s", text)
	}

	setting, config := storedQQBotConfig(t, api)
	ids, _ := config["device_ids"].([]any)
	if !setting.Enabled || config["app_id"] != qqBotTestAppID || config["app_secret"] != qqBotTestSecret ||
		config["target_openid"] != "USER_OPENID_QR" || len(ids) != 1 {
		t.Fatalf("stored enabled=%v config=%#v", setting.Enabled, config)
	}
	gateway.mu.Lock()
	tasks := gateway.qrTasks
	gateway.mu.Unlock()
	if tasks != 2 {
		t.Fatalf("tasks = %d, want 2 (expired QR refreshed)", tasks)
	}
	// 绑定后用扫到的凭据登录一次网关，让扫码页确认连接完成。
	deadline := time.Now().Add(5 * time.Second)
	for {
		gateway.mu.Lock()
		identify := gateway.identify
		gateway.mu.Unlock()
		if identify != nil {
			if identify["token"] != "QQBot gateway-token" {
				t.Fatalf("identify = %#v", identify)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bot did not log in to the gateway after QR binding")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestQQBotQRBindFallsBackToCodeWithoutOpenID(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	gateway.qrResult = func(_ string, _ int, key []byte) map[string]any {
		return map[string]any{
			"status": qqBotQRCompleted, "bot_appid": qqBotTestAppID,
			"bot_encrypt_secret": sealQQBotSecret(t, key, qqBotTestSecret),
		}
	}
	api := newSettingsAPITest(t)
	// 已有另一个机器人的绑定：拿到新接收方之前必须原样保留。
	if err := api.database.UpsertNotificationSetting(context.Background(), store.NotificationSetting{
		Channel: "qqbot", Enabled: true,
		Config:          json.RawMessage(`{"app_id":"999","app_secret":"old-secret","target_openid":"OLD_OPENID"}`),
		SensitiveFields: store.DefaultNotificationSensitiveFields("qqbot"),
	}); err != nil {
		t.Fatal(err)
	}
	beginQQBotBind(t, api, `{"mode":"qr"}`)
	data := waitQQBotBind(t, api, qqBotBindWaiting)
	if data["mode"] != "code" {
		// 首次轮询前状态也是 waiting，等到切换为绑定码。
		deadline := time.Now().Add(5 * time.Second)
		for data["mode"] != "code" || data["status"] != string(qqBotBindWaiting) {
			if time.Now().After(deadline) {
				t.Fatalf("bind = %#v", data)
			}
			time.Sleep(10 * time.Millisecond)
			data, _ = decodeSettingsResponse(t, api.request(t, http.MethodGet, "/api/settings/notifications/qqbot/bind", ""))["data"].(map[string]any)
		}
	}
	code := checkQQBotBindCode(t, data)
	// 扫码得到的新凭据只留在会话中，原有绑定不变。
	if setting, config := storedQQBotConfig(t, api); !setting.Enabled || config["app_id"] != "999" ||
		config["app_secret"] != "old-secret" || config["target_openid"] != "OLD_OPENID" {
		t.Fatalf("enabled=%v config=%#v", setting.Enabled, config)
	}
	gateway.push("C2C_MESSAGE_CREATE", `{"id":"m3","content":"`+code+`","author":{"user_openid":"USER_OPENID_3"}}`)
	waitQQBotBind(t, api, qqBotBindBound)
	// 新凭据与新接收方一起写入。
	if setting, config := storedQQBotConfig(t, api); !setting.Enabled || config["app_id"] != qqBotTestAppID ||
		config["app_secret"] != qqBotTestSecret || config["target_openid"] != "USER_OPENID_3" {
		t.Fatalf("config = %#v", config)
	}
}

func TestQQBotQRBindRejectsUndecryptableSecret(t *testing.T) {
	gateway := newQQBotFakeGateway(t)
	gateway.qrResult = func(_ string, _ int, _ []byte) map[string]any {
		wrong := make([]byte, 32)
		return map[string]any{
			"status": qqBotQRCompleted, "bot_appid": qqBotTestAppID,
			"bot_encrypt_secret": sealQQBotSecret(t, wrong, qqBotTestSecret), "user_openid": "U",
		}
	}
	api := newSettingsAPITest(t)
	beginQQBotBind(t, api, `{"mode":"qr"}`)
	waitQQBotBind(t, api, qqBotBindFailed)
	if _, err := api.database.NotificationSetting(context.Background(), "qqbot"); err == nil {
		t.Fatal("failed binding saved a setting")
	}
}

func TestQQBotGatewaySlotsAllowOneConnectionPerBot(t *testing.T) {
	var slots qqBotGatewaySlots
	ctx := context.Background()
	yielded := make(chan struct{})
	release, err := slots.acquire(ctx, "1", false, func() { close(yielded) })
	if err != nil {
		t.Fatal(err)
	}
	// 其他机器人不受影响。
	other, err := slots.acquire(ctx, "2", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	other()

	// 不抢占时只等待，ctx 结束后放弃，也不会请持有者让出。
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := slots.acquire(waitCtx, "1", false, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting acquire = %v", err)
	}
	select {
	case <-yielded:
		t.Fatal("a waiting acquire asked the holder to yield")
	default:
	}

	// 抢占时请持有者让出，但要等它释放之后才能取得。
	acquired := make(chan func(), 1)
	go func() {
		next, err := slots.acquire(ctx, "1", true, nil)
		if err != nil {
			t.Error(err)
		}
		acquired <- next
	}()
	select {
	case <-yielded:
	case <-time.After(5 * time.Second):
		t.Fatal("a preempting acquire did not ask the holder to yield")
	}
	select {
	case <-acquired:
		t.Fatal("acquired before the holder released")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	release() // 重复释放不影响新的持有者。
	next := <-acquired
	if _, held := slots.held["1"]; !held {
		t.Fatal("a repeated release dropped the new holder")
	}
	next()
}

// 扫码后的上线登录断开之前，远程控制不能用同一个机器人建立第二条连接。
func TestQQBotControlWaitsForOnlineLoginAfterQRBind(t *testing.T) {
	const hold = 300 * time.Millisecond
	gateway := newQQBotFakeGateway(t)
	useQQBotControlPollInterval(t)
	environment := qqBotBindEnvironment
	qqBotBindEnvironment = func(ctx context.Context, config map[string]any) (qqBotBindEnv, error) {
		env, err := environment(ctx, config)
		env.onlineHold = hold
		return env, err
	}
	t.Cleanup(func() { qqBotBindEnvironment = environment })
	gateway.qrResult = func(_ string, _ int, key []byte) map[string]any {
		return map[string]any{
			"status": qqBotQRCompleted, "bot_appid": qqBotTestAppID,
			"bot_encrypt_secret": sealQQBotSecret(t, key, qqBotTestSecret), "user_openid": qqBotControlTestOpenID,
		}
	}
	api := newSettingsAPITest(t)
	// 已开启远程控制但还没有绑定接收方：绑定完成后远程控制立即满足连接条件。
	saveQQBotControlSetting(t, api.database, map[string]any{"target_openid": ""})
	ctx, cancel := context.WithCancel(context.Background())
	api.server.StartQQBotControl(ctx)
	t.Cleanup(func() {
		cancel()
		api.server.StopQQBotBinding()
	})
	beginQQBotBind(t, api, `{"mode":"qr"}`)
	waitQQBotBind(t, api, qqBotBindBound)
	waitQQBotGateway(t, gateway, func(g *qqBotFakeGateway) bool { return len(g.logins) >= 2 && g.active == 1 })
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gap := gateway.loginTimes[1].Sub(gateway.loginTimes[0]); gap < hold {
		t.Fatalf("control logged in %s after the online login, want at least %s", gap, hold)
	}
}

func TestQQBotBindRejectsUnknownMode(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	if response := api.request(t, http.MethodPost, "/api/settings/notifications/qqbot/bind", `{"mode":"group"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("mode group: %d", response.Code)
	}
}

func TestQQBotBindHidesCodeAndQRFromReadOnlyTokens(t *testing.T) {
	newQQBotFakeGateway(t)
	app, authService, _ := newBearerTestApplication(t)
	write, err := authService.CreateAPIToken(context.Background(), "writer", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := authService.CreateAPIToken(context.Background(), "reader", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	bindingID := ""
	call := func(method, token, body string) (int, map[string]any) {
		t.Helper()
		target := app.server.URL + "/api/settings/notifications/qqbot/bind"
		if method == http.MethodDelete {
			target += "?id=" + bindingID
		}
		request, err := http.NewRequest(method, target, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var envelope struct {
			Data map[string]any `json:"data"`
		}
		_ = json.NewDecoder(response.Body).Decode(&envelope)
		return response.StatusCode, envelope.Data
	}

	// 只读令牌不能开始绑定。
	if status, _ := call(http.MethodPost, readOnly.Token, `{"mode":"qr"}`); status != http.StatusForbidden {
		t.Fatalf("read-only start: %d", status)
	}
	status, data := call(http.MethodPost, write.Token, `{"mode":"qr"}`)
	if status != http.StatusAccepted || data["qr_url"] == nil {
		t.Fatalf("start: %d %#v", status, data)
	}
	bindingID = data["id"].(string)
	t.Cleanup(func() { call(http.MethodDelete, write.Token, "") })
	t.Cleanup(app.server.Config.Handler.(*Server).StopQQBotBinding)

	if _, data := call(http.MethodGet, write.Token, ""); data["qr_url"] == nil || data["status"] != string(qqBotBindWaiting) {
		t.Fatalf("writer view = %#v", data)
	}
	_, data = call(http.MethodGet, readOnly.Token, "")
	if data["status"] != string(qqBotBindWaiting) || data["qr_url"] != nil || data["code"] != nil {
		t.Fatalf("read-only view = %#v", data)
	}
}

func TestQQBotBindRefreshesTokenRejectedByGateway(t *testing.T) {
	newQQBotFakeGateway(t)
	// 缓存中的令牌已被平台提前作废：网关查询返回 401 后应换新令牌重试。
	qqBotTokens.entries[qqBotTokenCacheKeyForTest(t)] = qqBotToken{
		value: "stale-token", expires: time.Now().Add(time.Hour), secret: qqBotTestSecret,
	}
	api := newSettingsAPITest(t)
	startQQBotBind(t, api, qqBotBindDraft)
	waitQQBotBind(t, api, qqBotBindWaiting)
}

func qqBotTokenCacheKeyForTest(t *testing.T) string {
	t.Helper()
	env, err := qqBotBindEnvironment(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return env.endpoints.TokenURL + "\x00" + qqBotTestAppID
}

func TestQQBotCancelDuringCommitDoesNotSave(t *testing.T) {
	api := newSettingsAPITest(t)
	session := &qqBotBindSession{Status: qqBotBindWaiting, cancel: func() {}}
	// 持有绑定锁，让写入等待；期间取消会话，模拟 DELETE 与写入交错。
	api.server.qqBotBindMu.Lock()
	api.server.qqBotBind = session
	type result struct {
		committed bool
		err       error
	}
	done := make(chan result, 1)
	go func() {
		committed, err := api.server.commitQQBotBind(context.Background(), session, qqBotTestConfig(nil), "USER_OPENID")
		done <- result{committed, err}
	}()
	select {
	case <-done:
		api.server.qqBotBindMu.Unlock()
		t.Fatal("commit did not wait for the binding lock")
	case <-time.After(50 * time.Millisecond):
	}
	session.Status = qqBotBindCanceled
	api.server.qqBotBindMu.Unlock()
	if got := <-done; got.err != nil || got.committed {
		t.Fatalf("committed=%v err=%v", got.committed, got.err)
	}
	if _, err := api.database.NotificationSetting(context.Background(), "qqbot"); err == nil {
		t.Fatal("canceled binding was saved")
	}
}

func TestQQBotCancelAfterCommitReportsBound(t *testing.T) {
	api := newSettingsAPITest(t)
	session := &qqBotBindSession{ID: "completed", Mode: "code", Status: qqBotBindWaiting, cancel: func() {}}
	api.server.qqBotBindMu.Lock()
	api.server.qqBotBind = session
	api.server.qqBotBindMu.Unlock()
	committed, err := api.server.commitQQBotBind(context.Background(), session, qqBotTestConfig(nil), "USER_OPENID")
	if err != nil || !committed {
		t.Fatalf("committed=%v err=%v", committed, err)
	}
	// 绑定完成后才到达的取消不改变结果，并返回实际状态，前端据此同步接收方。
	response := api.request(t, http.MethodDelete, "/api/settings/notifications/qqbot/bind?id=completed", "")
	data, _ := decodeSettingsResponse(t, response)["data"].(map[string]any)
	if response.Code != http.StatusOK || data["status"] != string(qqBotBindBound) {
		t.Fatalf("delete: %d %#v", response.Code, data)
	}
	if setting, config := storedQQBotConfig(t, api); !setting.Enabled || config["target_openid"] != "USER_OPENID" {
		t.Fatalf("config = %#v", config)
	}
}

func TestQQBotCanceledBindDoesNotSave(t *testing.T) {
	api := newSettingsAPITest(t)
	session := &qqBotBindSession{Status: qqBotBindCanceled, cancel: func() {}}
	api.server.qqBotBind = session
	committed, err := api.server.commitQQBotBind(context.Background(), session, qqBotTestConfig(nil), "USER_OPENID")
	if err != nil || committed {
		t.Fatalf("committed=%v err=%v", committed, err)
	}
	if _, err := api.database.NotificationSetting(context.Background(), "qqbot"); err == nil {
		t.Fatal("canceled binding was saved")
	}
}

func TestQQBotStopBindingWaitsForWorkers(t *testing.T) {
	api := newSettingsAPITest(t)
	release := make(chan struct{})
	api.server.startQQBotWork(func() { <-release })
	stopped := make(chan struct{})
	go func() {
		api.server.StopQQBotBinding()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("StopQQBotBinding returned before the worker exited")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopQQBotBinding did not return after the worker exited")
	}
	// 停止开始后不再登记新的协程。
	ran := make(chan struct{}, 1)
	api.server.startQQBotWork(func() { ran <- struct{}{} })
	select {
	case <-ran:
		t.Fatal("worker started after stop")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestQQBotStopBindingCancelsAndWaits(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	startQQBotBind(t, api, qqBotBindDraft)
	waitQQBotBind(t, api, qqBotBindWaiting)
	api.server.StopQQBotBinding()
	waitQQBotBind(t, api, qqBotBindCanceled)
	// 停止开始后拒绝新的绑定，不会在关闭后启动协程或访问存储。
	response := api.request(t, http.MethodPost, "/api/settings/notifications/qqbot/bind", qqBotBindDraft)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("start after stop: %d %s", response.Code, response.Body)
	}
}

func TestQQBotQRBindIgnoresDraftCredentials(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	if response := api.request(t, http.MethodPut, "/api/settings/notifications",
		`{"qqbot":{"enabled":true,"app_id":"999","app_secret":"old-secret","target_openid":"OLD"}}`); response.Code != http.StatusOK {
		t.Fatalf("save: %d %s", response.Code, response.Body)
	}
	// 扫码绑定不使用表单中的凭据：改过 AppID 也可以开始扫码。
	beginQQBotBind(t, api, `{"mode":"qr","app_id":"102000002","app_secret":"`+store.SecretMask+`"}`)
}

func TestQQBotCancelOnlyTargetsRequestedSession(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	old := beginQQBotBind(t, api, `{"mode":"qr"}`)
	current := beginQQBotBind(t, api, `{"mode":"qr"}`)
	oldID, currentID := old["id"].(string), current["id"].(string)
	if oldID == "" || currentID == "" || oldID == currentID {
		t.Fatalf("binding ids are not distinct: old=%q current=%q", oldID, currentID)
	}
	for _, query := range []string{"", "?id=", "?id=" + currentID + "&id=" + currentID} {
		response := api.request(t, http.MethodDelete, "/api/settings/notifications/qqbot/bind"+query, "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("cancel %q: %d %s", query, response.Code, response.Body)
		}
	}
	response := api.request(t, http.MethodDelete, "/api/settings/notifications/qqbot/bind?id="+oldID, "")
	if response.Code != http.StatusConflict {
		t.Fatalf("old cancel: %d %s", response.Code, response.Body)
	}
	if state := waitQQBotBind(t, api, qqBotBindWaiting); state["id"] != currentID {
		t.Fatalf("old cancel replaced current binding: %#v", state)
	}
	response = api.request(t, http.MethodDelete, "/api/settings/notifications/qqbot/bind?id="+currentID, "")
	if response.Code != http.StatusOK {
		t.Fatalf("current cancel: %d %s", response.Code, response.Body)
	}
	waitQQBotBind(t, api, qqBotBindCanceled)
}

func TestQQBotSettingsSaveInvalidatesPendingBinding(t *testing.T) {
	for _, body := range []string{
		`{"qqbot":{"enabled":false,"app_id":"","app_secret":"","target_openid":"","clear_secrets":true}}`,
		`{"qqbot":{"enabled":false,"app_id":"999","app_secret":"replacement-secret","target_openid":"NEW_RECIPIENT","device_ids":["new-device"]}}`,
	} {
		t.Run(body, func(t *testing.T) {
			newQQBotFakeGateway(t)
			api := newSettingsAPITest(t)
			beginQQBotBind(t, api, qqBotBindDraft)
			waitQQBotBind(t, api, qqBotBindWaiting)
			api.server.qqBotBindMu.Lock()
			old := api.server.qqBotBind
			api.server.qqBotBindMu.Unlock()
			response := api.request(t, http.MethodPut, "/api/settings/notifications", body)
			if response.Code != http.StatusOK {
				t.Fatalf("save: %d %s", response.Code, response.Body)
			}
			before, beforeConfig := storedQQBotConfig(t, api)
			committed, err := api.server.commitQQBotBind(context.Background(), old, qqBotTestConfig(nil), "OLD_RECIPIENT")
			if err != nil || committed {
				t.Fatalf("obsolete binding committed=%v err=%v", committed, err)
			}
			after, afterConfig := storedQQBotConfig(t, api)
			if after.Enabled != before.Enabled || mustString(t, afterConfig) != mustString(t, beforeConfig) {
				t.Fatalf("obsolete binding changed saved config: before=%#v after=%#v", beforeConfig, afterConfig)
			}
			waitQQBotBind(t, api, qqBotBindCanceled)
		})
	}
}

func TestQQBotFailedSettingsSavePreservesBinding(t *testing.T) {
	api := newSettingsAPITest(t)
	canceled := false
	session := &qqBotBindSession{ID: "active", Status: qqBotBindWaiting, cancel: func() { canceled = true }}
	api.server.qqBotBind = session
	// Invalid input is rejected before persistence and cannot cancel the binding.
	response := api.request(t, http.MethodPut, "/api/settings/notifications", `{"qqbot":{"enabled":false,"unknown":true}}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid save: %d %s", response.Code, response.Body)
	}
	// A canceled transaction likewise leaves the active task and revision intact.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := api.server.saveNotificationSettings(ctx, []store.NotificationSetting{{
		Channel: "qqbot", Config: json.RawMessage(`{}`),
		ClearSensitiveFields: store.DefaultNotificationSensitiveFields("qqbot"),
	}})
	if err == nil || canceled || session.Status != qqBotBindWaiting || api.server.qqBotConfigRevision != 0 {
		t.Fatalf("failed save changed binding: canceled=%v status=%s revision=%d err=%v", canceled, session.Status, api.server.qqBotConfigRevision, err)
	}
	committed, err := api.server.commitQQBotBind(context.Background(), session, qqBotTestConfig(nil), "RECIPIENT")
	if err != nil || !committed {
		t.Fatalf("binding no longer usable after failed save: committed=%v err=%v", committed, err)
	}
}

func TestQQBotSettingsChangeRejectsPreparingBinding(t *testing.T) {
	newQQBotFakeGateway(t)
	api := newSettingsAPITest(t)
	env, err := qqBotBindEnvironment(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	prepared, release := make(chan struct{}), make(chan struct{})
	qqBotBindEnvironment = func(context.Context, map[string]any) (qqBotBindEnv, error) {
		close(prepared)
		<-release
		return env, nil
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- api.request(t, http.MethodPost, "/api/settings/notifications/qqbot/bind", qqBotBindDraft)
	}()
	<-prepared
	response := api.request(t, http.MethodPut, "/api/settings/notifications", `{"qqbot":{"enabled":false,"clear_secrets":true}}`)
	close(release)
	if response.Code != http.StatusOK {
		t.Fatalf("save while preparing: %d %s", response.Code, response.Body)
	}
	response = <-done
	if response.Code != http.StatusConflict || api.server.qqBotBind != nil {
		t.Fatalf("stale draft started: status=%d body=%s session=%#v", response.Code, response.Body, api.server.qqBotBind)
	}
	setting, config := storedQQBotConfig(t, api)
	if setting.Enabled || config["app_secret"] != nil {
		t.Fatalf("preparing binding restored cleared configuration: %#v", config)
	}
}

func TestQQBotOtherChannelSaveKeepsBinding(t *testing.T) {
	api := newSettingsAPITest(t)
	session := &qqBotBindSession{ID: "active", Status: qqBotBindWaiting, cancel: func() { t.Error("unrelated save canceled QQ binding") }}
	api.server.qqBotBind = session
	response := api.request(t, http.MethodPut, "/api/settings/notifications", `{"email":{"enabled":false}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("save unrelated channel: %d %s", response.Code, response.Body)
	}
	committed, err := api.server.commitQQBotBind(context.Background(), session, qqBotTestConfig(nil), "RECIPIENT")
	if err != nil || !committed {
		t.Fatalf("unrelated save invalidated QQ binding: committed=%v err=%v", committed, err)
	}
}
