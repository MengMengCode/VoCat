package server

import (
	"context"
	"encoding/json"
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
}

func (c *countingESIMController) ESIMInventory(_ context.Context, _ string) ([]device.EsimInventoryEntry, error) {
	c.inventoryCalls++
	return c.inventory, nil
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
		store:     db,
		devices:   devCtrl,
		vowifi:    wfcCtrl,
		startedAt: time.Now().Add(-2 * time.Hour),
		publicIPs: make(map[string]cachedPublicIP),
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

func TestTelegramStatusOverviewIsCompactWithoutRawNoise(t *testing.T) {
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
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: snap},
	}, wfc)
	if err := db.UpsertDevice(context.Background(), store.Device{
		ID: "EC20", Name: "英国主力卡", VoWiFiEnabled: true, DeviceBackend: "AT",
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
	for _, useful := range []string{"英国主力卡", "+447386125520", "VoWiFi 就绪"} {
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
	devButtons := tr.allButtons(tr.last())
	for _, btn := range devButtons {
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
		Peer:      "Apple",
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
	if !strings.Contains(inboxText, "Apple") || !strings.Contains(inboxText, "482910") {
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
	if !ok || state.Kind != "sms_text" || state.DeviceID != "EC20" || state.Argument != "Apple" {
		t.Fatalf("quick reply did not prime sms_text input: %+v, ok=%t", state, ok)
	}
}

func TestTelegramESIMCacheAvoidsRedundantHardwareReads(t *testing.T) {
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
	bot.sendESIMProfiles(ctx, cfg, 100, 200, "EC20", false)
	if esimCtrl.inventoryCalls != 1 {
		t.Fatalf("inventoryCalls after cached open = %d, want 1", esimCtrl.inventoryCalls)
	}
	bot.confirmESIMSwitch(ctx, cfg, 100, 200, "EC20", "89441000400128013904", "A0000005591010FFFFFFFF8900000100", "HK Club")
	if esimCtrl.inventoryCalls != 1 {
		t.Fatalf("inventoryCalls after cached confirm = %d, want 1", esimCtrl.inventoryCalls)
	}
	bot.sendESIMProfiles(ctx, cfg, 100, 200, "EC20", true)
	if esimCtrl.inventoryCalls != 2 {
		t.Fatalf("inventoryCalls after force refresh = %d, want 2", esimCtrl.inventoryCalls)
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

func TestParseTelegramLPA(t *testing.T) {
	tests := []struct {
		raw       string
		smdp      string
		matching  string
		confirm   string
		wantValid bool
	}{
		{"LPA:1$smdp.example.com$ABC-123", "smdp.example.com", "ABC-123", "", true},
		{"lpa:1$smdp.example.com$ABC-123$1.2.3$9999", "smdp.example.com", "ABC-123", "9999", true},
		{"smdp.example.com MATCH-456 7777", "smdp.example.com", "MATCH-456", "7777", true},
		{"not-an-lpa", "", "", "", false},
	}
	for _, tc := range tests {
		smdp, matching, confirm, ok := parseTelegramLPA(tc.raw)
		if ok != tc.wantValid || smdp != tc.smdp || matching != tc.matching || confirm != tc.confirm {
			t.Errorf("parseTelegramLPA(%q) = (%q,%q,%q,%t), want (%q,%q,%q,%t)",
				tc.raw, smdp, matching, confirm, ok, tc.smdp, tc.matching, tc.confirm, tc.wantValid)
		}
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

func TestTelegramStreamlinedCallHistoryAndDetail(t *testing.T) {
	snap := &device.Snapshot{SIMReady: true, ICCID: "89441000400128013903"}
	bot, tr, db, cfg := newTestBotWithStore(t, fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: snap},
	}, nil)
	ctx := context.Background()
	if err := db.UpsertDevice(ctx, store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}
	callID, err := db.CreateIncomingCall(ctx, store.IncomingCall{
		DeviceID: "EC20", ICCID: snap.ICCID, Caller: "+447700900123",
		ReceivedAt: time.Now(), Environment: "vowifi",
		Action: store.IncomingCallRecord, Status: store.IncomingCallRecorded,
	})
	if err != nil {
		t.Fatal(err)
	}
	bot.dispatchDeviceChoice(ctx, cfg, 100, 200, "EC20", "call")
	histReq := tr.last()
	histText, _ := histReq.Payload["text"].(string)
	if !strings.Contains(histText, "+447700900123") {
		t.Fatalf("call history missing caller:\n%s", histText)
	}
	for _, btn := range tr.allButtons(histReq) {
		label, _ := btn["text"].(string)
		for _, removed := range []string{"来电策略", "当前通话"} {
			if strings.Contains(label, removed) {
				t.Fatalf("streamlined call view still contains removed button %q", label)
			}
		}
	}
	bot.sendCallHistoryDetail(ctx, cfg, 100, 200, callID, "EC20", 0)
	detailText, _ := tr.last().Payload["text"].(string)
	if !strings.Contains(detailText, "来电详情") || !strings.Contains(detailText, "+447700900123") {
		t.Fatalf("call detail missing info:\n%s", detailText)
	}
}
