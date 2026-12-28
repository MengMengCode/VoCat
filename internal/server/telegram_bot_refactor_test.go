package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/smsdecode"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

type capturedTelegramRequest struct {
	Method  string
	Payload map[string]any
}

type capturingTelegramTransport struct {
	mu       sync.Mutex
	requests []capturedTelegramRequest
}

func (tr *capturingTelegramTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	method := ""
	if len(parts) > 0 {
		method = parts[len(parts)-1]
	}
	var payload map[string]any
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		_ = json.NewDecoder(req.Body).Decode(&payload)
	}
	tr.mu.Lock()
	tr.requests = append(tr.requests, capturedTelegramRequest{Method: method, Payload: payload})
	tr.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`)),
	}, nil
}

func (tr *capturingTelegramTransport) last() capturedTelegramRequest {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.requests) == 0 {
		return capturedTelegramRequest{}
	}
	return tr.requests[len(tr.requests)-1]
}

func (tr *capturingTelegramTransport) snapshot() []capturedTelegramRequest {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]capturedTelegramRequest, len(tr.requests))
	copy(out, tr.requests)
	return out
}

func (tr *capturingTelegramTransport) allButtons(req capturedTelegramRequest) []map[string]any {
	rm, _ := req.Payload["reply_markup"].(map[string]any)
	rows, _ := rm["inline_keyboard"].([]any)
	var out []map[string]any
	for _, r := range rows {
		row, _ := r.([]any)
		for _, item := range row {
			if btn, ok := item.(map[string]any); ok {
				out = append(out, btn)
			}
		}
	}
	return out
}

type countingESIMController struct {
	fakeDeviceController
	inventoryCalls int
	inventory      []device.EsimInventoryEntry
	disableErr     error
}

func (c *countingESIMController) ESIMInventory(_ context.Context, _ string) ([]device.EsimInventoryEntry, error) {
	c.inventoryCalls++
	return c.inventory, nil
}

func (c *countingESIMController) ESIMDisableProfile(_ context.Context, _, _, _ string) error {
	return c.disableErr
}

type modemSMSFakeController struct {
	fakeDeviceController
	modemMessages []device.SMSMessage
	deleted       []string
	sendResult    device.SMSSendResult
	sendErr       error
}

func (c *modemSMSFakeController) ListSMS(_ context.Context, _ string) (device.SMSListing, error) {
	return device.SMSListing{Messages: c.modemMessages}, nil
}

func (c *modemSMSFakeController) DeleteSMSFromStorage(_ context.Context, _, storage string, index int) error {
	c.deleted = append(c.deleted, fmt.Sprintf("%s:%d", storage, index))
	return nil
}

func (c *modemSMSFakeController) SendSMS(_ context.Context, _, _, _ string) (device.SMSSendResult, error) {
	return c.sendResult, c.sendErr
}

func newTestBotWithStore(t *testing.T, devCtrl DeviceController, wfcCtrl VoWiFiController) (*telegramBot, *capturingTelegramTransport, *store.Store, telegramRuntimeConfig) {
	t.Helper()
	db, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	transport := &capturingTelegramTransport{}
	srv := &Server{
		store:               db,
		devices:             devCtrl,
		vowifi:              wfcCtrl,
		logger:              regionTestLogger(),
		maxRequestBodyBytes: 64 << 10,
		startedAt:           time.Now().Add(-2 * time.Hour),
		publicIPs:           make(map[string]cachedPublicIP),
	}
	bot := &telegramBot{
		server:    srv,
		client:    &http.Client{Transport: transport},
		pending:   make(map[string]telegramPendingAction),
		inputs:    make(map[string]telegramInputState),
		dnsCache:  make(map[string]telegramDNSCacheEntry),
		esimCache: make(map[string]telegramESIMCacheEntry),
	}
	cfg := telegramRuntimeConfig{
		Token:   "123456:test-token",
		BaseURL: "https://8.8.8.8",
		ChatID:  "100",
		AdminID: 200,
	}
	return bot, transport, db, cfg
}

func TestTelegramStatusOverviewIsCompactAndShowsDeviceIDs(t *testing.T) {
	rssi := -75
	rsrp := -98
	snap := &device.Snapshot{
		SIMReady:           true,
		IMEI:               "861234567890123",
		ICCID:              "89441000400128013903",
		IMSI:               "234330000000001",
		Manufacturer:       "Quectel",
		Model:              "EC20",
		Firmware:           "EC20CEHCLGR06A08M1G",
		OperatorCode:       "46001",
		RegistrationStatus: 5,
		AccessTech:         "LTE",
		Band:               "B3",
		RSSIDBm:            &rssi,
		RSRP:               &rsrp,
	}
	wfc := &telegramTestCallController{state: vowifi.State{
		Enabled: true, Phase: vowifi.PhaseIMSReady,
		TunnelReady: true, IMSReady: true, SMSReady: true,
		ICCID: snap.ICCID, PhoneNumber: "+447386125520",
	}}
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20-A", Discovered: true, Snapshot: snap},
	}, wfc)
	if err := db.UpsertDevice(context.Background(), store.Device{
		ID: "EC20-A", Name: "英国主力卡", VoWiFiEnabled: true, DeviceBackend: "AT",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertDevice(context.Background(), store.Device{
		ID: "EC20-B", Name: "英国主力卡", DeviceBackend: "AT",
	}); err != nil {
		t.Fatal(err)
	}

	bot.sendDeviceStatus(context.Background(), cfg, 100, "")
	overviewText, _ := tr.last().Payload["text"].(string)
	for _, noisy := range []string{"861234567890123", "89441000400128013903", "234330000000001", "EC20CEHCLGR06A08M1G", "Tunnel=true"} {
		if strings.Contains(overviewText, noisy) {
			t.Fatalf("compact status overview still leaked noisy field %q:\n%s", noisy, overviewText)
		}
	}
	for _, useful := range []string{"英国主力卡 (EC20-A)", "英国主力卡 (EC20-B)", "+447386125520", "VoWiFi 就绪"} {
		if !strings.Contains(overviewText, useful) {
			t.Fatalf("compact status overview missing %q:\n%s", useful, overviewText)
		}
	}
}

func TestTelegramStreamlinedMenusHaveEmojiButtonsOnly(t *testing.T) {
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: &device.Snapshot{SIMReady: true}},
	}, nil)
	if err := db.UpsertDevice(context.Background(), store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}

	bot.sendMainMenu(context.Background(), cfg, 100)
	mainReq := tr.last()
	mainText, _ := mainReq.Payload["text"].(string)
	if !strings.Contains(mainText, "VoCat 控制中心") || !strings.Contains(mainText, "1/1 在线") {
		t.Fatalf("unexpected main menu text: %s", mainText)
	}
	mainButtons := tr.allButtons(mainReq)
	if len(mainButtons) != 4 {
		t.Fatalf("expected 4 streamlined main menu buttons, got %d", len(mainButtons))
	}
	for _, btn := range mainButtons {
		label, _ := btn["text"].(string)
		if !strings.Contains(label, " ") {
			t.Errorf("button %q does not follow '<emoji> <text>' format", label)
		}
	}

	bot.sendDeviceMenu(context.Background(), cfg, 100, 200, "EC20")
	devReq := tr.last()
	devText, _ := devReq.Payload["text"].(string)
	if !strings.Contains(devText, "主卡 (EC20)") {
		t.Fatalf("device menu should display device ID alongside name:\n%s", devText)
	}
	for _, btn := range tr.allButtons(devReq) {
		label, _ := btn["text"].(string)
		if !strings.Contains(label, " ") {
			t.Errorf("device button %q does not follow '<emoji> <text>' format", label)
		}
		for _, removed := range []string{"高级工具", "硬件详情", "自动任务", "导出代理", "网络与飞行", "VoWiFi", "开启飞行", "关闭飞行"} {
			if strings.Contains(label, removed) {
				t.Errorf("streamlined device menu still contains removed item %q", label)
			}
		}
	}
}

// Regression test #1: Tapping buttons on an SMS notification (live or expired)
// must send a new message and never editMessageText over the SMS notification.
func TestTelegramNotificationButtonsDoNotOverwriteSMS(t *testing.T) {
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: &device.Snapshot{SIMReady: true}},
	}, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}

	saved, err := db.SaveSMSMessage(ctx, store.SMSMessage{
		DeviceID:  "EC20",
		Peer:      "+15551234567",
		Direction: "inbound",
		Body:      "验证码：482910",
		Timestamp: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := bot.sendSMSNotification(ctx, cfg, saved); err != nil {
		t.Fatal(err)
	}
	notifReq := tr.last()
	if notifReq.Method != "sendMessage" {
		t.Fatalf("notification used %s, want sendMessage", notifReq.Method)
	}
	var replyData, deviceData string
	for _, btn := range tr.allButtons(notifReq) {
		data, _ := btn["callback_data"].(string)
		if strings.HasPrefix(data, "ns:") && strings.HasSuffix(data, ":reply") {
			replyData = data
		}
		if strings.HasPrefix(data, "nd:") && strings.HasSuffix(data, ":menu") {
			deviceData = data
		}
	}
	if replyData == "" || deviceData == "" {
		t.Fatalf("expected ns:...:reply and nd:...:menu notification buttons, got %#v", tr.allButtons(notifReq))
	}

	notifMessage := &telegramMessage{MessageID: 777, Chat: telegramChat{ID: 100}}
	for _, cbData := range []string{replyData, deviceData, "ns:expiredtoken1234:reply", "nd:expiredtoken1234:menu"} {
		bot.handleCallback(ctx, cfg, &telegramCallbackQuery{
			From:    telegramUser{ID: 200},
			Message: notifMessage,
			Data:    cbData,
		})
	}

	for _, req := range tr.snapshot() {
		if req.Method == "editMessageText" {
			t.Fatalf("notification callback called editMessageText and would overwrite the SMS: %#v", req.Payload)
		}
	}
}

// Regression test #2: LPA parsing obeys SGP.22 confirmation-code-required flag,
// rejects bare 1$... strings missing LPA: prefix, and prompts for confirmation code.
func TestParseTelegramLPAAndConfirmationCodePrompt(t *testing.T) {
	tests := []struct {
		raw       string
		want      telegramLPACode
		wantValid bool
	}{
		{
			raw:       "LPA:1$smdp.example.com$ABC-123",
			want:      telegramLPACode{SMDP: "smdp.example.com", MatchingID: "ABC-123"},
			wantValid: true,
		},
		{
			raw:       "LPA:1$smdp.example.com$ABC$$1",
			want:      telegramLPACode{SMDP: "smdp.example.com", MatchingID: "ABC", ConfirmationCodeRequired: true},
			wantValid: true,
		},
		{
			raw:       "lpa:1$smdp.example.com$ABC$1.2.3$0",
			want:      telegramLPACode{SMDP: "smdp.example.com", MatchingID: "ABC", ConfirmationCodeRequired: false},
			wantValid: true,
		},
		{
			raw:       "LPA:1$smdp.example.com$ABC$$9999",
			wantValid: false,
		},
		{
			raw:       "1$smdp.example.com$ABC",
			wantValid: false,
		},
		{
			raw:       "smdp.example.com MATCH-456 7777",
			want:      telegramLPACode{SMDP: "smdp.example.com", MatchingID: "MATCH-456", ConfirmationCode: "7777"},
			wantValid: true,
		},
		{
			raw:       "not-an-lpa",
			wantValid: false,
		},
	}
	for _, tc := range tests {
		got, ok := parseTelegramLPA(tc.raw)
		if ok != tc.wantValid || got != tc.want {
			t.Errorf("parseTelegramLPA(%q) = (%+v, %t), want (%+v, %t)", tc.raw, got, ok, tc.want, tc.wantValid)
		}
	}

	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true},
	}, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}

	// Sending LPA:1$...$$1 must ask for confirmation code instead of submitting "1".
	bot.confirmESIMDownload(ctx, cfg, 100, 200, "EC20", "", "LPA:1$smdp.example.com$ABC$$1")
	state, ok := bot.input(100, 200)
	if !ok || state.Kind != "esim_confirm_code" || state.Argument != "smdp.example.com" || state.Text != "ABC" {
		t.Fatalf("expected esim_confirm_code prompt state, got %+v ok=%t", state, ok)
	}

	// User replies with actual confirmation code -> creates confirmation action with that code.
	bot.handleInputMessage(ctx, cfg, &telegramMessage{
		From: &telegramUser{ID: 200},
		Chat: telegramChat{ID: 100},
		Text: "MY-SECRET-CODE",
	})
	confirmReq := tr.last()
	var confirmToken string
	for _, btn := range tr.allButtons(confirmReq) {
		if data, _ := btn["callback_data"].(string); strings.HasPrefix(data, "confirm:") {
			confirmToken = strings.TrimPrefix(data, "confirm:")
		}
	}
	if confirmToken == "" {
		t.Fatalf("missing confirm button after entering confirmation code: %#v", confirmReq.Payload)
	}
	pending, found := bot.getPending(confirmToken, 100, 200)
	if !found || pending.Kind != "esim_download" || pending.Extra != "MY-SECRET-CODE" {
		t.Fatalf("pending download action = %+v found=%t, want confirmation code MY-SECRET-CODE", pending, found)
	}
}

// Regression test #3: Deleting an SMS via Telegram calls server.deleteSMSMessages
// so the modem storage copy is removed alongside the DB row.
func TestTelegramDeleteSMSRemovesModemCopy(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	modemMsg := device.SMSMessage{
		Storage:                "SM",
		Index:                  7,
		From:                   "+15551234567",
		Text:                   "hello from modem",
		ServiceCenterTimestamp: &now,
	}
	devCtrl := &modemSMSFakeController{
		fakeDeviceController: fakeDeviceController{
			entry: device.Device{ID: "EC20", Discovered: true, Snapshot: &device.Snapshot{IMEI: "861234567890123"}},
		},
		modemMessages: []device.SMSMessage{modemMsg},
	}
	bot, _, db, _ := newTestBotWithStore(t, devCtrl, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡", ModemIMEI: "861234567890123"}); err != nil {
		t.Fatal(err)
	}
	msgID := modemSMSMessageID(modemMsg, "861234567890123", "EC20", modemMsg.From, "")
	saved, err := db.SaveSMSMessage(ctx, store.SMSMessage{
		MessageID: msgID,
		DeviceID:  "EC20",
		ModemIMEI: "861234567890123",
		Peer:      modemMsg.From,
		Direction: "inbound",
		Body:      modemMsg.Text,
		Timestamp: now,
		Source:    "cellular_at",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := bot.executeDeleteSMS(ctx, saved.ID); err != nil {
		t.Fatalf("executeDeleteSMS failed: %v", err)
	}
	if len(devCtrl.deleted) != 1 || devCtrl.deleted[0] != "SM:7" {
		t.Fatalf("expected modem SMS SM:7 to be deleted, got %v", devCtrl.deleted)
	}
	if _, err := db.SMSMessage(ctx, saved.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected DB row to be deleted, got err=%v", err)
	}
}

type revokingPollTransport struct {
	mu       sync.Mutex
	db       *store.Store
	onPoll   func(db *store.Store)
	polled   bool
	outbound []string
}

func (tr *revokingPollTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	method := parts[len(parts)-1]
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if method == "getUpdates" {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		timeout, _ := body["timeout"].(float64)
		if timeout == 0 {
			// bootstrap call
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":[]}`)),
			}, nil
		}
		if !tr.polled {
			tr.polled = true
			if tr.onPoll != nil {
				tr.onPoll(tr.db)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`{"ok":true,"result":[{"update_id":42,"message":{"message_id":1,"from":{"id":200},"chat":{"id":100},"text":"/status"}}]}`,
				)),
			}, nil
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	tr.outbound = append(tr.outbound, method)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`)),
	}, nil
}

// Regression test #4: Changing Admin ID or disabling the bot while getUpdates is
// in flight must immediately block returned updates for the old admin (even
// within the 3-second config cache window).
func TestTelegramPollRejectsRevokedAdminAfterLongPoll(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newConfig map[string]any
		enabled   bool
	}{
		{
			name:    "admin id changed during poll",
			enabled: true,
			newConfig: map[string]any{
				"bot_token": "123456:AAAAAAAAAAAAAAAAAAAA",
				"chat_id":   "100",
				"admin_id":  "999",
				"base_url":  "https://8.8.8.8",
			},
		},
		{
			name:    "bot disabled during poll",
			enabled: false,
			newConfig: map[string]any{
				"bot_token": "123456:AAAAAAAAAAAAAAAAAAAA",
				"chat_id":   "100",
				"admin_id":  "200",
				"base_url":  "https://8.8.8.8",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(context.Background(), ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			initialCfg, _ := json.Marshal(map[string]any{
				"bot_token": "123456:AAAAAAAAAAAAAAAAAAAA",
				"chat_id":   "100",
				"admin_id":  "200",
				"base_url":  "https://8.8.8.8",
			})
			if err := db.UpsertNotificationSetting(context.Background(), store.NotificationSetting{
				Channel: "telegram", Enabled: true, Config: initialCfg,
			}); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tr := &revokingPollTransport{
				db: db,
				onPoll: func(database *store.Store) {
					updated, _ := json.Marshal(tc.newConfig)
					_ = database.UpsertNotificationSetting(context.Background(), store.NotificationSetting{
						Channel: "telegram", Enabled: tc.enabled, Config: updated,
					})
					go func() {
						time.Sleep(80 * time.Millisecond)
						cancel()
					}()
				},
			}
			srv := &Server{store: db, logger: regionTestLogger()}
			bot := &telegramBot{
				server:   srv,
				client:   &http.Client{Transport: tr},
				pending:  make(map[string]telegramPendingAction),
				inputs:   make(map[string]telegramInputState),
				dnsCache: make(map[string]telegramDNSCacheEntry),
			}
			bot.poll(ctx)

			tr.mu.Lock()
			defer tr.mu.Unlock()
			for _, m := range tr.outbound {
				if m == "sendMessage" || m == "editMessageText" {
					t.Fatalf("revoked admin command still triggered %s", m)
				}
			}
		})
	}
}

// Regression test #5: Partial multipart SMS (HTTP 202 + outcome="partial") must
// report the partial count and warn not to retry the whole message.
func TestTelegramExecuteSMSReportsPartialSendWarning(t *testing.T) {
	devCtrl := &modemSMSFakeController{
		fakeDeviceController: fakeDeviceController{
			entry: device.Device{ID: "EC20", Discovered: true, Snapshot: &device.Snapshot{IMEI: "861234567890123"}},
		},
		sendResult: device.SMSSendResult{
			To:               "+15551234567",
			Encoding:         "UCS2",
			PartsTotal:       3,
			PartsAttempted:   2,
			PartsAccepted:    1,
			AllPartsAccepted: false,
			SubmissionStatus: "partial",
			SubmittedAt:      time.Now().UTC(),
		},
		sendErr: errors.New("modem timeout on part 2"),
	}
	bot, tr, db, cfg := newTestBotWithStore(t, devCtrl, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡", ModemIMEI: "861234567890123"}); err != nil {
		t.Fatal(err)
	}

	action := telegramPendingAction{
		Kind:     "sms",
		DeviceID: "EC20",
		Argument: "+15551234567",
		Text:     "partial test message",
		ChatID:   100,
		AdminID:  200,
	}
	result, err := bot.executeSMS(ctx, action)
	if err != nil {
		t.Fatalf("executeSMS returned error for HTTP 202 partial: %v", err)
	}
	if strings.Contains(result, "短信已发送") {
		t.Fatalf("partial SMS must not claim sent: %s", result)
	}
	if !strings.Contains(result, "1/3") || !strings.Contains(result, "请勿整条重发") {
		t.Fatalf("partial SMS missing part count or do-not-retry warning: %s", result)
	}

	bot.finishAction(ctx, cfg, action, "telegram.sms.send", result, nil)
	replyText, _ := tr.last().Payload["text"].(string)
	if strings.HasPrefix(replyText, "✅") {
		t.Fatalf("partial SMS warning should not be prefixed with checkmark: %s", replyText)
	}
}

func TestTelegramSMSInboxExtractsOTPAndSupportsQuickReply(t *testing.T) {
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true},
	}, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}
	saved, err := db.SaveSMSMessage(ctx, store.SMSMessage{
		DeviceID:  "EC20",
		Peer:      "+15551234567",
		Direction: "inbound",
		Body:      "您的验证码：482910（5分钟内有效）。",
		Timestamp: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := smsdecode.ExtractVerificationCode(saved.Body); code != "482910" {
		t.Fatalf("ExtractVerificationCode = %q, want 482910", code)
	}

	bot.sendSMSInbox(ctx, cfg, 100, 200, "", 0)
	inboxReq := tr.last()
	inboxText, _ := inboxReq.Payload["text"].(string)
	if !strings.Contains(inboxText, "+15551234567") || !strings.Contains(inboxText, "482910") {
		t.Fatalf("SMS inbox missing sender or OTP:\n%s", inboxText)
	}

	bot.sendSMSDetail(ctx, cfg, 100, 200, saved.ID, "", 0)
	detailReq := tr.last()
	detailText, _ := detailReq.Payload["text"].(string)
	if !strings.Contains(detailText, "<code>482910</code>") {
		t.Fatalf("SMS detail did not render copyable OTP code:\n%s", detailText)
	}
	updated, err := db.SMSMessage(ctx, saved.ID)
	if err != nil || !updated.Read {
		t.Fatalf("SMS message should be marked read after viewing: %+v, %v", updated, err)
	}

	var replyData string
	for _, btn := range tr.allButtons(detailReq) {
		if data, _ := btn["callback_data"].(string); strings.HasPrefix(data, "sms:") && strings.HasSuffix(data, ":reply") {
			replyData = data
			break
		}
	}
	if replyData == "" {
		t.Fatal("missing quick reply button on SMS detail")
	}
	bot.handleCallback(ctx, cfg, &telegramCallbackQuery{
		From:    telegramUser{ID: 200},
		Message: &telegramMessage{MessageID: 9, Chat: telegramChat{ID: 100}},
		Data:    replyData,
	})
	state, ok := bot.input(100, 200)
	if !ok || state.Kind != "sms_text" || state.DeviceID != "EC20" || state.Argument != "+15551234567" {
		t.Fatalf("quick reply did not prime sms_text input: %+v, ok=%t", state, ok)
	}
}

func TestTelegramESIMCacheStateCheckAndErrorInvalidation(t *testing.T) {
	esimCtrl := &countingESIMController{
		fakeDeviceController: fakeDeviceController{
			entry: device.Device{ID: "EC20", Discovered: true},
		},
		inventory: []device.EsimInventoryEntry{{
			Chip: device.EsimChipInfo{EID: "89049032000000000000000000001234", HasFreeNvram: true, FreeNvramBytes: 204800},
			Info: device.EsimInfo{
				EID: "89049032000000000000000000001234",
				AID: "A0000005591010FFFFFFFF8900000100",
				Profiles: []device.EsimProfile{
					{ICCID: "89441000400128013903", Name: "UK EE", State: 1},
					{ICCID: "89441000400128013904", Name: "HK Club", State: 0},
				},
			},
		}},
		disableErr: errors.New("apdu timeout after card applied change"),
	}
	bot, tr, db, cfg := newTestBotWithStore(t, esimCtrl, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}

	bot.sendESIMProfiles(ctx, cfg, 100, 200, "EC20", false)
	if esimCtrl.inventoryCalls != 1 {
		t.Fatalf("inventoryCalls = %d, want 1", esimCtrl.inventoryCalls)
	}
	// Stale menu attempting to switch to an already-enabled profile must be blocked.
	bot.confirmESIMSwitch(ctx, cfg, 100, 200, "EC20", "89441000400128013903", "A0000005591010FFFFFFFF8900000100", "UK EE")
	if text, _ := tr.last().Payload["text"].(string); !strings.Contains(text, "已经处于启用状态") {
		t.Fatalf("expected already-enabled guard, got: %s", text)
	}
	// Every switch request reads the current state instead of the cached list.
	bot.confirmESIMSwitch(ctx, cfg, 100, 200, "EC20", "89441000400128013904", "A0000005591010FFFFFFFF8900000100", "HK Club")
	if esimCtrl.inventoryCalls != 3 {
		t.Fatalf("inventoryCalls after two switch requests = %d, want 3", esimCtrl.inventoryCalls)
	}

	// Failing ESIMDisableProfile must still invalidate the eSIM cache.
	if _, err := bot.executeESIMDisable(ctx, telegramPendingAction{
		DeviceID: "EC20", TargetICCID: "89441000400128013903", TargetAID: "A0000005591010FFFFFFFF8900000100",
	}); err == nil {
		t.Fatal("expected disable error")
	}
	bot.sendESIMProfiles(ctx, cfg, 100, 200, "EC20", false)
	if esimCtrl.inventoryCalls != 4 {
		t.Fatalf("inventoryCalls after failed disable = %d, want 4 (cache should be cleared)", esimCtrl.inventoryCalls)
	}
	listReq := tr.last()
	listText, _ := listReq.Payload["text"].(string)
	if strings.Contains(listText, "89441000400128013903") || !strings.Contains(listText, "…3903") {
		t.Fatalf("eSIM list should show compact tail digits:\n%s", listText)
	}
	for _, btn := range tr.allButtons(listReq) {
		label, _ := btn["text"].(string)
		for _, removed := range []string{"待上报通知", "芯片信息"} {
			if strings.Contains(label, removed) {
				t.Fatalf("streamlined eSIM menu still contains removed button %q", label)
			}
		}
	}
}

func TestTelegramCompatCommandsWFCATAndUSSD(t *testing.T) {
	wfc := &telegramTestCallController{state: vowifi.State{
		Enabled: true, Phase: vowifi.PhaseIMSReady, TunnelReady: true, IMSReady: true, SMSReady: true,
	}}
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: &device.Snapshot{SIMReady: true}},
	}, wfc)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡", VoWiFiEnabled: true}); err != nil {
		t.Fatal(err)
	}

	// /wfc EC20 opens VoWiFi menu with w:<token>:... buttons.
	bot.handleUpdate(ctx, cfg, telegramUpdate{Message: &telegramMessage{
		From: &telegramUser{ID: 200}, Chat: telegramChat{ID: 100}, Text: "/wfc EC20",
	}})
	wfcText, _ := tr.last().Payload["text"].(string)
	if !strings.Contains(wfcText, "VoWiFi") {
		t.Fatalf("/wfc EC20 did not open VoWiFi menu: %s", wfcText)
	}

	// /at EC20 starts step-by-step AT input.
	bot.handleUpdate(ctx, cfg, telegramUpdate{Message: &telegramMessage{
		From: &telegramUser{ID: 200}, Chat: telegramChat{ID: 100}, Text: "/at EC20",
	}})
	if state, ok := bot.input(100, 200); !ok || state.Kind != "at" || state.DeviceID != "EC20" {
		t.Fatalf("/at EC20 did not start interactive AT input: %+v ok=%t", state, ok)
	}

	// /ussd EC20 starts step-by-step USSD input.
	bot.clearInput(100, 200)
	bot.handleUpdate(ctx, cfg, telegramUpdate{Message: &telegramMessage{
		From: &telegramUser{ID: 200}, Chat: telegramChat{ID: 100}, Text: "/ussd EC20",
	}})
	if state, ok := bot.input(100, 200); !ok || state.Kind != "ussd" || state.DeviceID != "EC20" {
		t.Fatalf("/ussd EC20 did not start interactive USSD input: %+v ok=%t", state, ok)
	}
}

func TestTelegramCallHistoryPaginationPast200Records(t *testing.T) {
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true},
	}, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}
	var oldestID int64
	for i := 1; i <= 210; i++ {
		id, err := db.CreateIncomingCall(ctx, store.IncomingCall{
			DeviceID:    "EC20",
			Caller:      fmt.Sprintf("+4477009%05d", i),
			ReceivedAt:  time.Now().Add(time.Duration(i) * time.Second),
			Environment: "vowifi",
			Action:      store.IncomingCallIgnore,
			Status:      store.IncomingCallReceived,
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			oldestID = id
		}
	}

	// Paginate all the way to the oldest call (past record 198 / 200).
	bot.sendCallHistory(ctx, cfg, 100, 200, "EC20", 0, 0, "")
	pagesVisited := 1
	for pagesVisited < 50 {
		var nextData string
		for _, btn := range tr.allButtons(tr.last()) {
			label, _ := btn["text"].(string)
			if strings.Contains(label, "下一页") {
				nextData, _ = btn["callback_data"].(string)
			}
		}
		if nextData == "" {
			break
		}
		bot.handleCallback(ctx, cfg, &telegramCallbackQuery{
			From:    telegramUser{ID: 200},
			Message: &telegramMessage{MessageID: 12, Chat: telegramChat{ID: 100}},
			Data:    nextData,
		})
		pagesVisited++
	}
	if pagesVisited != 35 {
		t.Fatalf("expected 35 pages for 210 calls (6/page), visited %d", pagesVisited)
	}
	lastPageText, _ := tr.last().Payload["text"].(string)
	if !strings.Contains(lastPageText, "+447700900001") {
		t.Fatalf("last page did not reach oldest call #1:\n%s", lastPageText)
	}

	// Opening detail for the oldest call (beyond top 200) must also work.
	bot.sendCallHistoryDetail(ctx, cfg, 100, 200, oldestID, "EC20", 34, oldestID+6, "")
	detailText, _ := tr.last().Payload["text"].(string)
	if !strings.Contains(detailText, "+447700900001") || !strings.Contains(detailText, "来电详情") {
		t.Fatalf("oldest call detail failed:\n%s", detailText)
	}
}

func TestTelegramPollAndAPIClientsAreSeparateAndPersistent(t *testing.T) {
	bot := &telegramBot{}
	poll1, err := bot.pollHTTPClient(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	api1, err := bot.httpClient(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	poll2, err := bot.pollHTTPClient(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if poll1 == api1 {
		t.Fatal("pollHTTPClient and httpClient should be separate clients")
	}
	if poll1 != poll2 {
		t.Fatal("httpClient initialization clobbered pollHTTPClient for the same proxy")
	}
	if poll1.Timeout <= api1.Timeout {
		t.Fatalf("poll timeout (%v) should exceed interactive API timeout (%v)", poll1.Timeout, api1.Timeout)
	}
}
