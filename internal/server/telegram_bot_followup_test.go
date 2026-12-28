package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vocat/internal/device"
	"vocat/internal/store"
)

type telegramFollowupController struct {
	fakeDeviceController
	inventory  []device.EsimInventoryEntry
	onRead     func()
	sent       []string
	renamed    []string
	downloaded []device.EsimDownloadParams
}

func (c *telegramFollowupController) ESIMInventory(context.Context, string) ([]device.EsimInventoryEntry, error) {
	inventory := c.inventory
	if c.onRead != nil {
		c.onRead()
	}
	return inventory, nil
}

func (c *telegramFollowupController) ESIMRenameProfile(_ context.Context, _, _, nickname, _ string) error {
	c.renamed = append(c.renamed, nickname)
	return nil
}

func (c *telegramFollowupController) ESIMDownloadProfile(_ context.Context, _ string, params device.EsimDownloadParams, _ func(device.EsimProgress)) (*device.EsimDownloadResult, error) {
	c.downloaded = append(c.downloaded, params)
	return &device.EsimDownloadResult{}, nil
}

func (c *telegramFollowupController) SendSMS(_ context.Context, _, to, body string) (device.SMSSendResult, error) {
	c.sent = append(c.sent, to+"|"+body)
	return device.SMSSendResult{To: to, PartsTotal: 1, PartsAttempted: 1, PartsAccepted: 1, AllPartsAccepted: true, SubmissionStatus: "accepted"}, nil
}

type telegramFollowup struct {
	*testing.T
	bot *telegramBot
	tr  *capturingTelegramTransport
	db  *store.Store
	cfg telegramRuntimeConfig
}

func newTelegramFollowup(t *testing.T, controller DeviceController) *telegramFollowup {
	t.Helper()
	bot, tr, db, cfg := newTestBotWithStore(t, controller, nil)
	if err := db.UpsertDevice(context.Background(), store.Device{ID: "EC20", Name: "主卡"}); err != nil {
		t.Fatal(err)
	}
	return &telegramFollowup{t, bot, tr, db, cfg}
}

func (f *telegramFollowup) press(data string) {
	f.Helper()
	if data == "" {
		f.Fatalf("button not found in %#v", f.tr.last())
	}
	f.bot.handleCallback(context.Background(), f.cfg, &telegramCallbackQuery{
		From: telegramUser{ID: 200}, Message: &telegramMessage{MessageID: 9, Chat: telegramChat{ID: 100}}, Data: data,
	})
}

func (f *telegramFollowup) say(text string) {
	f.bot.handleUpdate(context.Background(), f.cfg, telegramUpdate{Message: &telegramMessage{
		From: &telegramUser{ID: 200}, Chat: telegramChat{ID: 100}, Text: text,
	}})
}

func (f *telegramFollowup) text() string {
	text, _ := f.tr.last().Payload["text"].(string)
	return text
}

func (f *telegramFollowup) button(prefix, suffix string) string {
	for _, button := range f.tr.allButtons(f.tr.last()) {
		if data, _ := button["callback_data"].(string); strings.HasPrefix(data, prefix) && strings.HasSuffix(data, suffix) {
			return data
		}
	}
	return ""
}

func (f *telegramFollowup) saveSMS(iccid, peer string) store.SMSMessage {
	f.Helper()
	saved, err := f.db.SaveSMSMessage(context.Background(), store.SMSMessage{
		DeviceID: "EC20", ICCID: iccid, Peer: peer, Direction: "inbound", Body: "hi", Timestamp: time.Now(),
	})
	if err != nil {
		f.Fatal(err)
	}
	return saved
}

func TestTelegramSMSReplyUsesReceivingSIM(t *testing.T) {
	const cardA, cardB = "89441000400128013903", "89441000400128013904"
	snapshot := &device.Snapshot{ICCID: cardA, IMSI: "234330000000001"}
	controller := &telegramFollowupController{fakeDeviceController: fakeDeviceController{
		entry: device.Device{ID: "EC20", Discovered: true, Snapshot: snapshot},
	}}
	f := newTelegramFollowup(t, controller)
	saved := f.saveSMS(cardA, "+15551234567")
	if err := f.bot.sendSMSNotification(context.Background(), f.cfg, saved); err != nil {
		t.Fatal(err)
	}
	reply := f.button("ns:", ":reply")

	// A restart loses every menu token, but not the notification buttons.
	f.bot.pending = make(map[string]telegramPendingAction)
	f.press(reply)
	f.say("first")
	confirm := f.button("confirm:", "")
	snapshot.ICCID = cardB
	f.press(confirm)
	if len(controller.sent) != 0 || !strings.Contains(f.text(), "SIM 已变化") {
		t.Fatalf("SIM changed after the confirmation: sent=%v, text=%s", controller.sent, f.text())
	}
	f.press(reply)
	if _, waiting := f.bot.input(100, 200); waiting || !strings.Contains(f.text(), "没有发送") {
		t.Fatalf("reply from another SIM was offered: %s", f.text())
	}
	f.bot.sendSMSDetail(context.Background(), f.cfg, 100, 200, saved.ID, "", 0)
	f.press(f.button("sms:", ":reply"))
	if _, waiting := f.bot.input(100, 200); waiting {
		t.Fatal("SMS detail offered a reply from another SIM")
	}

	snapshot.ICCID = cardA
	f.press(reply)
	f.say("/second")
	f.press(f.button("confirm:", ""))
	if len(controller.sent) != 1 || controller.sent[0] != "+15551234567|/second" {
		t.Fatalf("sent = %v, last text %s", controller.sent, f.text())
	}
}

func TestTelegramNotificationOmitsReplyForUnreachableSender(t *testing.T) {
	f := newTelegramFollowup(t, fakeDeviceController{entry: device.Device{ID: "EC20", Discovered: true}})
	saved := f.saveSMS("", "Apple")
	if err := f.bot.sendSMSNotification(context.Background(), f.cfg, saved); err != nil {
		t.Fatal(err)
	}
	if f.button("ns:", ":reply") != "" || f.button("nd:", ":menu") == "" {
		t.Fatalf("buttons = %v", f.tr.allButtons(f.tr.last()))
	}
	if err := f.db.DeleteSMSMessage(context.Background(), saved.ID); err != nil {
		t.Fatal(err)
	}
	f.press(f.button("nd:", ":menu"))
	if !strings.Contains(f.text(), "已被删除") {
		t.Fatalf("deleted SMS: %s", f.text())
	}
}

func TestTelegramAbandonedRenameDoesNotRename(t *testing.T) {
	controller := &telegramFollowupController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{ID: "EC20", Discovered: true}},
		inventory:            telegramTestInventory(1, 0),
	}
	f := newTelegramFollowup(t, controller)
	startRename := func() {
		f.say("/esim EC20")
		f.press(f.button("es:", ":menu"))
		f.press(f.button("es:", ":rename"))
	}
	startRename()
	f.press("menu:devices")
	f.say("hello")
	startRename()
	f.say("/status")
	if _, waiting := f.bot.input(100, 200); waiting || len(controller.renamed) != 0 {
		t.Fatalf("renamed = %q, still waiting = %t", controller.renamed, waiting)
	}
	startRename()
	f.say("Travel")
	if len(controller.renamed) != 1 || controller.renamed[0] != "Travel" {
		t.Fatalf("renamed = %q", controller.renamed)
	}
}

func TestTelegramMenusKeepOpenUSSDSession(t *testing.T) {
	f := newTelegramFollowup(t, fakeDeviceController{entry: device.Device{ID: "EC20", Discovered: true}})
	f.bot.setInput(telegramInputState{Kind: "ussd_reply", Argument: "session", ChatID: 100, AdminID: 200})
	f.press("menu:devices")
	if state, waiting := f.bot.input(100, 200); !waiting || state.Argument != "session" {
		t.Fatalf("USSD session was dropped: %+v", state)
	}
}

func telegramTestInventory(stateA, stateB int) []device.EsimInventoryEntry {
	return []device.EsimInventoryEntry{{Info: device.EsimInfo{AID: "A0", EID: "1111", Profiles: []device.EsimProfile{
		{ICCID: "89441000400128013903", Name: "A", State: stateA},
		{ICCID: "89441000400128013904", Name: "B", State: stateB},
	}}}}
}

func TestTelegramSwitchReadsCurrentProfileState(t *testing.T) {
	controller := &telegramFollowupController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{ID: "EC20", Discovered: true}},
		inventory:            telegramTestInventory(1, 0),
	}
	f := newTelegramFollowup(t, controller)
	f.say("/esim EC20")
	controller.inventory = telegramTestInventory(0, 1) // switched in the web UI
	f.say("/switch EC20 89441000400128013903")
	if f.button("confirm:", "") == "" {
		t.Fatalf("switch was refused from stale state: %s", f.text())
	}
}

func TestTelegramESIMReadDuringChangeIsNotCached(t *testing.T) {
	controller := &telegramFollowupController{inventory: telegramTestInventory(1, 0)}
	f := newTelegramFollowup(t, controller)
	controller.onRead = func() { f.bot.invalidateESIMCache("EC20") }
	if _, err := f.bot.getESIMInventoryCached(context.Background(), "EC20", false); err != nil {
		t.Fatal(err)
	}
	if len(f.bot.esimCache) != 0 {
		t.Fatal("an inventory read before the change was cached after it")
	}
}

func TestTelegramDownloadTargetsChosenEUICC(t *testing.T) {
	controller := &telegramFollowupController{
		fakeDeviceController: fakeDeviceController{entry: device.Device{ID: "EC20", Discovered: true}},
		inventory: []device.EsimInventoryEntry{
			{Info: device.EsimInfo{AID: "A0", EID: "1111"}}, {Info: device.EsimInfo{AID: "B0", EID: "2222"}},
		},
	}
	f := newTelegramFollowup(t, controller)
	f.say("/esim EC20")
	var targets []string
	for _, button := range f.tr.allButtons(f.tr.last()) {
		if data, _ := button["callback_data"].(string); strings.HasSuffix(data, ":dl") {
			targets = append(targets, data)
		}
	}
	if len(targets) != 2 || f.button("d:", ":esim_dl") != "" {
		t.Fatalf("download buttons = %v", targets)
	}
	f.press(targets[1])
	f.say("LPA:1$smdp.example.com$ABC$$1")
	f.say("1234")
	f.press(f.button("confirm:", ""))
	if len(controller.downloaded) != 1 || controller.downloaded[0].AIDHex != "B0" || controller.downloaded[0].ConfirmationCode != "1234" {
		t.Fatalf("downloads = %+v", controller.downloaded)
	}
}

func TestTelegramSMSInboxPagesPastStoreLimit(t *testing.T) {
	f := newTelegramFollowup(t, fakeDeviceController{})
	for range 8 {
		f.saveSMS("", "+15551234567")
	}
	f.bot.sendSMSInbox(context.Background(), f.cfg, 100, 200, "", 1)
	views := 0
	for _, button := range f.tr.allButtons(f.tr.last()) {
		if data, _ := button["callback_data"].(string); strings.HasSuffix(data, ":view") {
			views++
		}
	}
	if views != 2 || !strings.Contains(f.text(), "第 2 页") {
		t.Fatalf("second page shows %d messages: %s", views, f.text())
	}
	if count, err := f.db.CountUnreadSMS(context.Background()); err != nil || count != 8 {
		t.Fatalf("unread = %d, %v", count, err)
	}
}

func TestTruncateTelegramHTML(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{"<b>abc</b>", "<b>abc</b>"},
		{"<b>abcd</b>", "<b>abc…</b>"},
		{"<b>a</b>&amp;&lt;b", "<b>a</b>&amp;&lt;…"},
		{"<b><code>短信内容</code></b>", "<b><code>短信内…</code></b>"},
	} {
		if got := truncateTelegramHTML(test.value, 3); got != test.want {
			t.Errorf("truncateTelegramHTML(%q) = %q, want %q", test.value, got, test.want)
		}
	}
}

// failingConfigPoll makes the first configuration read after a poll fail.
type failingConfigPoll struct {
	mu      sync.Mutex
	onPoll  func()
	offsets []float64
	replied chan struct{}
	once    sync.Once
}

func (tr *failingConfigPoll) RoundTrip(req *http.Request) (*http.Response, error) {
	result := `{}`
	switch {
	case strings.HasSuffix(req.URL.Path, "/getUpdates"):
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		result = `[]`
		if timeout, _ := body["timeout"].(float64); timeout > 0 {
			offset, _ := body["offset"].(float64)
			tr.mu.Lock()
			tr.offsets = append(tr.offsets, offset)
			if len(tr.offsets) == 1 {
				tr.onPoll()
			}
			tr.mu.Unlock()
			if offset > 42 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			result = `[{"update_id":42,"message":{"message_id":1,"from":{"id":200},"chat":{"id":100},"text":"/help"}}]`
		}
	case strings.HasSuffix(req.URL.Path, "/sendMessage"):
		tr.once.Do(func() { close(tr.replied) })
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + `}`))}, nil
}

func TestTelegramPollKeepsCommandsWhenConfigReadFails(t *testing.T) {
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "vocat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	save := func(adminID string) {
		config, _ := json.Marshal(map[string]any{
			"bot_token": "123456:AAAAAAAAAAAAAAAAAAAA", "chat_id": "100", "admin_id": adminID, "base_url": "https://8.8.8.8",
		})
		if err := db.UpsertNotificationSetting(context.Background(), store.NotificationSetting{Channel: "telegram", Enabled: true, Config: config}); err != nil {
			t.Error(err)
		}
	}
	save("200")
	tr := &failingConfigPoll{replied: make(chan struct{})}
	tr.onPoll = func() {
		save("invalid") // an unreadable configuration
		time.AfterFunc(500*time.Millisecond, func() { save("200") })
	}
	ctx, cancel := context.WithCancel(context.Background())
	bot := &telegramBot{server: &Server{store: db, logger: regionTestLogger()}, client: &http.Client{Transport: tr}}
	done := make(chan struct{})
	go func() { bot.poll(ctx); close(done) }()
	select {
	case <-tr.replied:
	case <-time.After(20 * time.Second):
		t.Error("command was lost after a failed configuration read")
	}
	cancel()
	<-done
}
