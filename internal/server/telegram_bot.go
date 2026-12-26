package server

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
)

const (
	telegramPollInterval       = 3 * time.Second
	telegramPollLongTimeoutSec = 25
	telegramNotificationPeriod = 2 * time.Second
	telegramConfirmationTTL    = 2 * time.Minute
	telegramMenuTTL            = 30 * time.Minute
	telegramInputTTL           = 10 * time.Minute
	telegramDNSCacheTTL        = 60 * time.Second
	telegramConfigCacheTTL     = 3 * time.Second
	telegramESIMCacheTTL       = 20 * time.Second
	telegramVoiceReceiveOnly   = "语音通话仅支持接听来电。可用 /calls 查看当前通话。"
)

var telegramTokenInURLPattern = regexp.MustCompile(`bot[0-9]{5,20}:[A-Za-z0-9_-]{20,128}`)

type telegramRuntimeConfig struct {
	Token     string
	ChatID    string
	AdminID   int64
	BaseURL   string
	Proxy     string
	DeviceIDs []string
}

type telegramDNSCacheEntry struct {
	expiresAt time.Time
}

type telegramESIMCacheEntry struct {
	inventory []device.EsimInventoryEntry
	fetchedAt time.Time
}

type telegramBot struct {
	server *Server

	clientMu        sync.Mutex
	clientProxy     string
	pollClientProxy string
	clientManaged   bool
	client          *http.Client
	pollClient      *http.Client

	dnsMu    sync.Mutex
	dnsCache map[string]telegramDNSCacheEntry

	configMu      sync.Mutex
	cachedConfig  telegramRuntimeConfig
	cachedEnabled bool
	cachedAt      time.Time

	esimCacheMu sync.Mutex
	esimCache   map[string]telegramESIMCacheEntry

	pendingMu sync.Mutex
	pending   map[string]telegramPendingAction

	logMu       sync.Mutex
	lastLogTime time.Time
	lastLogText string

	inputMu sync.Mutex
	inputs  map[string]telegramInputState
}

type telegramPendingAction struct {
	Kind        string
	DeviceID    string
	Argument    string
	Text        string
	ChatID      int64
	AdminID     int64
	CreatedAt   time.Time
	TargetAID   string
	TargetICCID string
	TargetName  string
	Page        int
	NumericID   int64
	Extra       string
}

type telegramInputState struct {
	Kind        string
	DeviceID    string
	Argument    string
	ChatID      int64
	AdminID     int64
	CreatedAt   time.Time
	TargetAID   string
	TargetICCID string
}

type telegramAPIResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

type telegramUpdate struct {
	UpdateID      int64                  `json:"update_id"`
	Message       *telegramMessage       `json:"message"`
	CallbackQuery *telegramCallbackQuery `json:"callback_query"`
}

type telegramMessage struct {
	MessageID int64         `json:"message_id"`
	From      *telegramUser `json:"from"`
	Chat      telegramChat  `json:"chat"`
	Text      string        `json:"text"`
}

type telegramUser struct {
	ID int64 `json:"id"`
}

type telegramChat struct {
	ID int64 `json:"id"`
}

type telegramCallbackQuery struct {
	ID      string           `json:"id"`
	From    telegramUser     `json:"from"`
	Message *telegramMessage `json:"message"`
	Data    string           `json:"data"`
}

type telegramMenuMessageContextKey struct{}

// StartTelegramBot starts both the Telegram command poller and durable inbound
// SMS notifier. Configuration is reloaded between polls, so saving Settings
// takes effect without restarting vocat.
func (s *Server) StartTelegramBot(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	bot := &telegramBot{
		server:    s,
		pending:   make(map[string]telegramPendingAction),
		inputs:    make(map[string]telegramInputState),
		dnsCache:  make(map[string]telegramDNSCacheEntry),
		esimCache: make(map[string]telegramESIMCacheEntry),
	}
	go bot.poll(ctx)
	go bot.notifyInboundSMS(ctx)
}

func (bot *telegramBot) poll(ctx context.Context) {
	activeToken := ""
	var offset int64
	for ctx.Err() == nil {
		config, enabled, err := bot.loadConfig(ctx)
		if err != nil {
			bot.warn("load Telegram bot configuration", err)
			if !waitTelegram(ctx, telegramPollInterval) {
				return
			}
			continue
		}
		if !enabled || config.AdminID <= 0 {
			activeToken = ""
			offset = 0
			if !waitTelegram(ctx, telegramPollInterval) {
				return
			}
			continue
		}
		if config.Token != activeToken {
			offset, err = bot.bootstrap(ctx, config)
			if err != nil {
				bot.warn("start Telegram bot polling", err)
				if !waitTelegram(ctx, telegramPollInterval) {
					return
				}
				continue
			}
			activeToken = config.Token
		}
		pollContext, cancel := context.WithTimeout(ctx, time.Duration(telegramPollLongTimeoutSec+10)*time.Second)
		updates, pollErr := bot.getUpdates(pollContext, config, offset, telegramPollLongTimeoutSec)
		cancel()
		if pollErr != nil {
			if ctx.Err() != nil {
				return
			}
			bot.warn("poll Telegram updates", pollErr)
			if !waitTelegram(ctx, telegramPollInterval) {
				return
			}
			continue
		}
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			update := update
			go bot.handleUpdate(ctx, config, update)
		}
	}
}

// bootstrap discards stale Telegram updates and registers the command menu.
func (bot *telegramBot) bootstrap(ctx context.Context, config telegramRuntimeConfig) (int64, error) {
	requestContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	updates, err := bot.getUpdates(requestContext, config, -1, 0)
	if err != nil {
		return 0, err
	}
	var offset int64
	for _, update := range updates {
		if update.UpdateID >= offset {
			offset = update.UpdateID + 1
		}
	}
	commands := []map[string]string{
		{"command": "menu", "description": "🏠 打开控制中心"},
		{"command": "sms", "description": "💬 短信收发"},
		{"command": "esim", "description": "📲 eSIM 管理"},
		{"command": "status", "description": "📊 设备状态"},
		{"command": "cancel", "description": "❌ 取消当前操作"},
	}
	go func() {
		cmdCtx, cmdCancel := context.WithTimeout(ctx, 10*time.Second)
		defer cmdCancel()
		if err := bot.call(cmdCtx, config, "setMyCommands", map[string]any{"commands": commands}, nil); err != nil {
			bot.warn("register Telegram command menu", err)
		}
	}()
	return offset, nil
}

func (bot *telegramBot) getUpdates(
	ctx context.Context,
	config telegramRuntimeConfig,
	offset int64,
	timeout int,
) ([]telegramUpdate, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         timeout,
		"allowed_updates": []string{"message", "callback_query"},
	}
	var updates []telegramUpdate
	if err := bot.callWithClient(ctx, config, true, "getUpdates", payload, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

func (bot *telegramBot) handleUpdate(ctx context.Context, config telegramRuntimeConfig, update telegramUpdate) {
	if callback := update.CallbackQuery; callback != nil {
		if callback.Message == nil || !bot.authorized(config, callback.Message.Chat.ID, callback.From.ID) {
			go func() { _ = bot.answerCallback(context.Background(), config, callback.ID, "⛔ 无权限") }()
			return
		}
		toast := telegramCallbackToast(callback.Data)
		go func() { _ = bot.answerCallback(context.Background(), config, callback.ID, toast) }()
		bot.handleCallback(ctx, config, callback)
		return
	}
	message := update.Message
	if message == nil || message.From == nil || !bot.authorized(config, message.Chat.ID, message.From.ID) {
		return
	}
	command, remainder := parseTelegramCommand(message.Text)
	if command == "call" {
		bot.sendText(ctx, config, message.Chat.ID, telegramVoiceReceiveOnly, bot.homeKeyboard())
		return
	}
	if _, waiting := bot.input(message.Chat.ID, message.From.ID); waiting &&
		command != "menu" && command != "start" && command != "cancel" {
		bot.handleInputMessage(ctx, config, message)
		return
	}
	if command == "" {
		bot.handleInputMessage(ctx, config, message)
		return
	}
	switch command {
	case "start", "menu":
		bot.sendMainMenu(ctx, config, message.Chat.ID)
	case "help":
		bot.sendHelp(ctx, config, message.Chat.ID)
	case "cancel":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.sendText(ctx, config, message.Chat.ID, "✅ 已取消当前输入或操作。", bot.homeKeyboard())
	case "status", "devices":
		bot.sendDeviceStatus(ctx, config, message.Chat.ID, strings.TrimSpace(remainder))
	case "esim":
		deviceID := strings.TrimSpace(remainder)
		if deviceID == "" {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "esim")
		} else {
			bot.sendESIMProfiles(ctx, config, message.Chat.ID, message.From.ID, deviceID, false)
		}
	case "switch":
		parts := strings.Fields(remainder)
		if len(parts) == 0 {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "esim")
			return
		}
		if len(parts) == 1 {
			bot.sendESIMProfiles(ctx, config, message.Chat.ID, message.From.ID, parts[0], false)
			return
		}
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/switch <设备ID> <目标ICCID>", bot.homeKeyboard())
			return
		}
		bot.confirmESIMSwitch(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1], "", "")
	case "sms":
		parts := splitTelegramArguments(remainder, 3)
		if len(parts) == 0 {
			bot.sendSMSInbox(ctx, config, message.Chat.ID, message.From.ID, "", 0)
			return
		}
		if len(parts) == 1 {
			bot.beginInput(ctx, config, message.Chat.ID, message.From.ID, parts[0], "sms_phone", "📱 请输入收件人号码：")
			return
		}
		if len(parts) != 3 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/sms <设备ID> <号码> <短信内容>", bot.homeKeyboard())
			return
		}
		bot.confirmSMS(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1], parts[2])
	case "answer":
		if strings.TrimSpace(remainder) == "" {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "answer")
		} else {
			bot.executeSimpleCallAction(ctx, config, message.Chat.ID, message.From.ID, strings.TrimSpace(remainder), "answer")
		}
	case "hangup":
		if strings.TrimSpace(remainder) == "" {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "hangup")
		} else {
			bot.executeSimpleCallAction(ctx, config, message.Chat.ID, message.From.ID, strings.TrimSpace(remainder), "hangup")
		}
	case "calls":
		if strings.TrimSpace(remainder) == "" {
			bot.sendCallHistory(ctx, config, message.Chat.ID, message.From.ID, "", 0)
		} else {
			bot.executeSimpleCallAction(ctx, config, message.Chat.ID, message.From.ID, strings.TrimSpace(remainder), "status")
		}
	case "at":
		parts := splitTelegramArguments(remainder, 2)
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/at <设备ID> <AT指令>\n示例：/at EC20 AT+CSQ", bot.homeKeyboard())
			return
		}
		bot.handleATCommand(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1])
	case "ussd":
		parts := strings.Fields(remainder)
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/ussd <设备ID> <USSD代码>\n示例：/ussd EC20 *100#", bot.homeKeyboard())
			return
		}
		bot.handleUSSDCommand(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1])
	case "ussd_reply":
		parts := splitTelegramArguments(remainder, 2)
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/ussd_reply <会话ID> <回复内容>", bot.homeKeyboard())
			return
		}
		bot.handleUSSDReply(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1])
	case "ussd_cancel":
		sessionID := strings.TrimSpace(remainder)
		if sessionID == "" || strings.ContainsAny(sessionID, " \t\r\n") {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/ussd_cancel <会话ID>", bot.homeKeyboard())
			return
		}
		bot.handleUSSDCancel(ctx, config, message.Chat.ID, message.From.ID, sessionID)
	default:
		bot.sendText(ctx, config, message.Chat.ID, "未知命令，请使用下方控制菜单。", bot.homeKeyboard())
	}
}

func telegramCallbackToast(data string) string {
	switch {
	case strings.HasSuffix(data, ":esim_refresh"):
		return "⏳ 正在读取 eUICC…"
	case strings.HasSuffix(data, ":refresh"):
		return "🔄 正在刷新状态…"
	default:
		return ""
	}
}

func (bot *telegramBot) handleCallback(ctx context.Context, config telegramRuntimeConfig, callback *telegramCallbackQuery) {
	data := strings.TrimSpace(callback.Data)
	chatID, adminID := callback.Message.Chat.ID, callback.From.ID
	ctx = context.WithValue(ctx, telegramMenuMessageContextKey{}, callback.Message.MessageID)

	// Top-level stateless menu routes never expire.
	switch data {
	case "menu:home":
		bot.sendMainMenu(ctx, config, chatID)
		return
	case "menu:devices":
		bot.sendDevicePicker(ctx, config, chatID, adminID, "")
		return
	case "menu:status":
		bot.sendDeviceStatus(ctx, config, chatID, "")
		return
	case "menu:sms":
		bot.sendSMSInbox(ctx, config, chatID, adminID, "", 0)
		return
	case "menu:calls":
		bot.sendCallHistory(ctx, config, chatID, adminID, "", 0)
		return
	case "menu:help":
		bot.sendHelp(ctx, config, chatID)
		return
	case "input:cancel":
		bot.clearInput(chatID, adminID)
		bot.sendMenuText(ctx, config, chatID, "✅ 已取消当前输入。", bot.homeKeyboard())
		return
	}

	if strings.HasPrefix(data, "pick:") {
		action, ok := bot.getPending(strings.TrimPrefix(data, "pick:"), chatID, adminID)
		if !ok || action.Kind != "menu_pick" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.dispatchDeviceChoice(ctx, config, chatID, adminID, action.DeviceID, action.Argument)
		return
	}

	if prefix, token, operation, ok := parseTelegramMenuCallback(data); ok {
		if prefix == "dur" || (prefix == "call" && operation == "dial") {
			bot.sendText(ctx, config, chatID, telegramVoiceReceiveOnly, bot.homeKeyboard())
			return
		}
		action, found := bot.getPending(token, chatID, adminID)
		if !found {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		switch prefix {
		case "d":
			if action.Kind != "menu_device" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.dispatchDeviceChoice(ctx, config, chatID, adminID, action.DeviceID, operation)
		case "call":
			if action.Kind != "menu_device" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.dispatchCallAction(ctx, config, chatID, adminID, action.DeviceID, operation)
		case "es":
			bot.dispatchESIMCallback(ctx, config, chatID, adminID, action, operation)
		case "sms":
			bot.dispatchSMSCallback(ctx, config, chatID, adminID, action, operation)
		case "cl":
			bot.dispatchCallHistoryCallback(ctx, config, chatID, adminID, action, operation)
		case "uc":
			if action.Kind != "menu_ussd_session" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.handleUSSDCancel(ctx, config, chatID, adminID, action.Argument)
		}
		return
	}

	decision, token, found := strings.Cut(data, ":")
	if !found || (decision != "confirm" && decision != "cancel") {
		return
	}
	action, ok := bot.takePending(token, chatID, adminID)
	if !ok {
		bot.sendMenuText(ctx, config, chatID, "⏰ 该确认已过期或已处理。", bot.homeKeyboard())
		return
	}
	if decision == "cancel" {
		bot.sendMenuText(ctx, config, chatID, "✅ 操作已取消。", bot.homeKeyboard())
		return
	}
	bot.executeConfirmedAction(ctx, config, action)
}

func (bot *telegramBot) executeConfirmedAction(ctx context.Context, config telegramRuntimeConfig, action telegramPendingAction) {
	switch action.Kind {
	case "sms":
		bot.sendMenuText(ctx, config, action.ChatID, "⏳ 正在发送短信…", nil)
		result, err := bot.executeSMS(ctx, action)
		bot.finishAction(ctx, config, action, "telegram.sms.send", result, err)
	case "esim_switch":
		bot.sendMenuText(ctx, config, action.ChatID, "⏳ 正在切换 Profile 并等待模块恢复…", nil)
		result, err := bot.executeESIMSwitch(ctx, action)
		bot.finishAction(ctx, config, action, "telegram.esim.switch", result, err)
	case "esim_disable":
		bot.sendMenuText(ctx, config, action.ChatID, "⏳ 正在停用 Profile…", nil)
		result, err := bot.executeESIMDisable(ctx, action)
		bot.finishAction(ctx, config, action, "telegram.esim.disable", result, err)
	case "esim_delete":
		bot.sendMenuText(ctx, config, action.ChatID, "⏳ 正在删除 Profile…", nil)
		result, err := bot.executeESIMDelete(ctx, action)
		bot.finishAction(ctx, config, action, "telegram.esim.delete", result, err)
	case "esim_download":
		bot.sendMenuText(ctx, config, action.ChatID, "⏳ 正在下载并写入 eSIM Profile（可能需要 30-90 秒）…", nil)
		result, err := bot.executeESIMDownload(ctx, action)
		bot.finishAction(ctx, config, action, "telegram.esim.download", result, err)
	case "sms_delete":
		result, err := bot.executeDeleteSMS(ctx, action.NumericID)
		bot.finishAction(ctx, config, action, "telegram.sms.delete", result, err)
	case "call_delete":
		result, err := bot.executeDeleteIncomingCall(ctx, action.NumericID)
		bot.finishAction(ctx, config, action, "telegram.call.delete", result, err)
	case "call":
		bot.sendText(ctx, config, action.ChatID, telegramVoiceReceiveOnly, bot.homeKeyboard())
	}
}

func parseTelegramMenuCallback(data string) (prefix, token, operation string, ok bool) {
	parts := strings.SplitN(data, ":", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	switch parts[0] {
	case "d", "call", "es", "dur", "uc", "sms", "cl":
		return parts[0], parts[1], parts[2], true
	default:
		return "", "", "", false
	}
}

func telegramKeyboard(rows ...[]map[string]string) map[string]any {
	filtered := make([][]map[string]string, 0, len(rows))
	for _, row := range rows {
		if len(row) > 0 {
			filtered = append(filtered, row)
		}
	}
	return map[string]any{"inline_keyboard": filtered}
}

func telegramButton(text, data string) map[string]string {
	return map[string]string{"text": text, "callback_data": data}
}

func (bot *telegramBot) homeKeyboard() map[string]any {
	return telegramKeyboard([]map[string]string{
		telegramButton("📱 设备列表", "menu:devices"),
		telegramButton("🏠 主菜单", "menu:home"),
	})
}

func (bot *telegramBot) sendExpiredMenu(ctx context.Context, config telegramRuntimeConfig, chatID int64) {
	bot.sendMenuText(ctx, config, chatID, "⏰ 该菜单已过期，请重新打开。", bot.homeKeyboard())
}

func truncateTelegramButton(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= 44 {
		return value
	}
	return string(runes[:43]) + "…"
}

func tgEsc(value string) string {
	return html.EscapeString(value)
}

func tgCode(value string) string {
	return "<code>" + html.EscapeString(value) + "</code>"
}

func tgBold(value string) string {
	return "<b>" + html.EscapeString(value) + "</b>"
}

func telegramInputKey(chatID, adminID int64) string {
	return strconv.FormatInt(chatID, 10) + ":" + strconv.FormatInt(adminID, 10)
}

func (bot *telegramBot) beginInput(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, kind, prompt string,
) {
	if deviceID != "" {
		if _, _, _, err := bot.device(deviceID); err != nil {
			bot.sendMenuText(ctx, config, chatID, "❌ 设备不可用："+err.Error(), bot.homeKeyboard())
			return
		}
	}
	bot.setInput(telegramInputState{
		Kind: kind, DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	body := prompt
	if deviceID != "" {
		body += "\n\n设备：" + bot.deviceLabel(ctx, deviceID)
	}
	bot.sendMenuText(ctx, config, chatID, body,
		telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
}

func (bot *telegramBot) setInput(state telegramInputState) {
	bot.inputMu.Lock()
	defer bot.inputMu.Unlock()
	if bot.inputs == nil {
		bot.inputs = make(map[string]telegramInputState)
	}
	state.CreatedAt = time.Now()
	bot.inputs[telegramInputKey(state.ChatID, state.AdminID)] = state
}

func (bot *telegramBot) clearInput(chatID, adminID int64) {
	bot.inputMu.Lock()
	defer bot.inputMu.Unlock()
	delete(bot.inputs, telegramInputKey(chatID, adminID))
}

func (bot *telegramBot) input(chatID, adminID int64) (telegramInputState, bool) {
	bot.inputMu.Lock()
	defer bot.inputMu.Unlock()
	state, ok := bot.inputs[telegramInputKey(chatID, adminID)]
	if ok && time.Since(state.CreatedAt) > telegramInputTTL {
		delete(bot.inputs, telegramInputKey(chatID, adminID))
		return telegramInputState{}, false
	}
	return state, ok
}

func (bot *telegramBot) handleInputMessage(ctx context.Context, config telegramRuntimeConfig, message *telegramMessage) {
	state, ok := bot.input(message.Chat.ID, message.From.ID)
	if !ok {
		bot.sendMainMenu(ctx, config, message.Chat.ID)
		return
	}
	value := strings.TrimSpace(message.Text)
	if value == "" {
		return
	}
	switch state.Kind {
	case "sms_phone":
		if blocked, reason := device.BlockedSMSDestination(value); blocked {
			bot.sendText(ctx, config, message.Chat.ID, "❌ 号码不可用："+reason+"\n请重新输入收件人号码：",
				telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
			return
		}
		state.Kind = "sms_text"
		state.Argument = value
		bot.setInput(state)
		bot.sendText(ctx, config, message.Chat.ID, "✏️ 请输入短信内容：\n\n收件人："+value,
			telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
	case "sms_text":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.confirmSMS(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, state.Argument, value)
	case "esim_rename":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.executeESIMRename(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, state.TargetICCID, state.TargetAID, value)
	case "esim_download":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.confirmESIMDownload(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, value)
	case "ussd_reply":
		bot.handleUSSDReply(ctx, config, message.Chat.ID, message.From.ID, state.Argument, value)
	default:
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.sendMainMenu(ctx, config, message.Chat.ID)
	}
}

func (bot *telegramBot) putPending(action telegramPendingAction) (string, error) {
	raw := make([]byte, 8)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	bot.pendingMu.Lock()
	defer bot.pendingMu.Unlock()
	now := time.Now()
	if bot.pending == nil {
		bot.pending = make(map[string]telegramPendingAction)
	}
	for key, value := range bot.pending {
		if now.Sub(value.CreatedAt) > telegramPendingLifetime(value.Kind) {
			delete(bot.pending, key)
		}
	}
	bot.pending[token] = action
	return token, nil
}

func telegramPendingLifetime(kind string) time.Duration {
	if strings.HasPrefix(kind, "menu_") {
		return telegramMenuTTL
	}
	return telegramConfirmationTTL
}

func (bot *telegramBot) getPending(token string, chatID, adminID int64) (telegramPendingAction, bool) {
	bot.pendingMu.Lock()
	defer bot.pendingMu.Unlock()
	action, ok := bot.pending[token]
	if !ok || action.ChatID != chatID || action.AdminID != adminID || time.Since(action.CreatedAt) > telegramPendingLifetime(action.Kind) {
		if ok {
			delete(bot.pending, token)
		}
		return telegramPendingAction{}, false
	}
	return action, true
}

func (bot *telegramBot) takePending(token string, chatID, adminID int64) (telegramPendingAction, bool) {
	bot.pendingMu.Lock()
	defer bot.pendingMu.Unlock()
	action, ok := bot.pending[token]
	if ok {
		delete(bot.pending, token)
	}
	if !ok || action.ChatID != chatID || action.AdminID != adminID || time.Since(action.CreatedAt) > telegramPendingLifetime(action.Kind) {
		return telegramPendingAction{}, false
	}
	return action, true
}

func (bot *telegramBot) askConfirmation(ctx context.Context, config telegramRuntimeConfig, action telegramPendingAction, text string) {
	token, err := bot.putPending(action)
	if err != nil {
		bot.sendMenuText(ctx, config, action.ChatID, "❌ 创建确认失败："+err.Error(), bot.homeKeyboard())
		return
	}
	keyboard := telegramKeyboard([]map[string]string{
		telegramButton("✅ 确认执行", "confirm:"+token),
		telegramButton("❌ 取消", "cancel:"+token),
	})
	bot.sendMenuText(ctx, config, action.ChatID, text, keyboard)
}

func (bot *telegramBot) finishAction(ctx context.Context, config telegramRuntimeConfig, action telegramPendingAction, auditAction, result string, err error) {
	outcome := "success"
	var keyboard map[string]any
	if action.DeviceID != "" {
		if token, tokenErr := bot.putPending(telegramPendingAction{
			Kind: "menu_device", DeviceID: action.DeviceID, ChatID: action.ChatID, AdminID: action.AdminID, CreatedAt: time.Now(),
		}); tokenErr == nil {
			keyboard = telegramKeyboard([]map[string]string{
				telegramButton("⬅️ 设备面板", "d:"+token+":menu"),
				telegramButton("🏠 主菜单", "menu:home"),
			})
		}
	}
	if keyboard == nil {
		keyboard = bot.homeKeyboard()
	}
	if err != nil {
		outcome = "failure"
		bot.sendMenuText(ctx, config, action.ChatID, "❌ 操作失败："+err.Error(), keyboard)
	} else {
		bot.sendMenuText(ctx, config, action.ChatID, "✅ "+result, keyboard)
	}
	if bot.server != nil {
		bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", action.AdminID), auditAction, "device", action.DeviceID, outcome, "telegram")
	}
}

func (bot *telegramBot) device(deviceID string) (store.Device, device.Device, string, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return store.Device{}, device.Device{}, "", errors.New("设备 ID 不能为空")
	}
	stored, err := bot.server.store.Device(context.Background(), deviceID)
	if err != nil {
		return store.Device{}, device.Device{}, "", err
	}
	entry, physicalID, present := bot.server.physicalForConfig(stored)
	if !present {
		return stored, entry, "", errors.New("设备不在线")
	}
	return stored, entry, physicalID, nil
}

func (bot *telegramBot) deviceLabel(ctx context.Context, deviceID string) string {
	if bot.server == nil || bot.server.store == nil || strings.TrimSpace(deviceID) == "" {
		return strings.TrimSpace(deviceID)
	}
	if stored, err := bot.server.store.Device(ctx, deviceID); err == nil {
		return firstNonEmpty(stored.Name, stored.ID)
	}
	return strings.TrimSpace(deviceID)
}

func (bot *telegramBot) authorized(config telegramRuntimeConfig, chatID, userID int64) bool {
	return config.AdminID > 0 && userID == config.AdminID && strconv.FormatInt(chatID, 10) == config.ChatID
}

func (bot *telegramBot) loadConfig(ctx context.Context) (telegramRuntimeConfig, bool, error) {
	bot.configMu.Lock()
	if !bot.cachedAt.IsZero() && time.Since(bot.cachedAt) < telegramConfigCacheTTL {
		cfg, enabled := bot.cachedConfig, bot.cachedEnabled
		bot.configMu.Unlock()
		return cfg, enabled, nil
	}
	bot.configMu.Unlock()

	setting, err := bot.server.store.NotificationSetting(ctx, "telegram")
	if errors.Is(err, store.ErrNotFound) {
		bot.storeConfigCache(telegramRuntimeConfig{}, false)
		return telegramRuntimeConfig{}, false, nil
	}
	if err != nil {
		return telegramRuntimeConfig{}, false, err
	}
	if !setting.Enabled {
		bot.storeConfigCache(telegramRuntimeConfig{}, false)
		return telegramRuntimeConfig{}, false, nil
	}
	var raw map[string]any
	if err := json.Unmarshal(setting.Config, &raw); err != nil {
		return telegramRuntimeConfig{}, false, fmt.Errorf("decode Telegram config: %w", err)
	}
	config := telegramRuntimeConfig{
		Token:     configString(raw, "bot_token"),
		ChatID:    configString(raw, "chat_id"),
		BaseURL:   configString(raw, "base_url"),
		Proxy:     configString(raw, "proxy"),
		DeviceIDs: configStrings(raw, "device_ids"),
	}
	if config.BaseURL == "" {
		config.BaseURL = defaultTelegramBaseURL
	}
	if admin := configString(raw, "admin_id"); admin != "" {
		config.AdminID, err = strconv.ParseInt(admin, 10, 64)
		if err != nil || config.AdminID <= 0 {
			return telegramRuntimeConfig{}, false, errors.New("telegram.admin_id must be a positive integer")
		}
	}
	if !telegramTokenPattern.MatchString(config.Token) || config.ChatID == "" {
		return telegramRuntimeConfig{}, false, errors.New("Telegram bot token or chat id is invalid")
	}
	bot.storeConfigCache(config, true)
	return config, true, nil
}

func (bot *telegramBot) storeConfigCache(config telegramRuntimeConfig, enabled bool) {
	bot.configMu.Lock()
	bot.cachedConfig = config
	bot.cachedEnabled = enabled
	bot.cachedAt = time.Now()
	bot.configMu.Unlock()
}

// resolveEndpoint parses and validates the Telegram endpoint while caching DNS
// verification for 60s so every button click does not stall on repeated lookups.
func (bot *telegramBot) resolveEndpoint(ctx context.Context, config telegramRuntimeConfig, method string) (*url.URL, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parsed, err := telegramAPIURL(config.BaseURL, config.Token, method)
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(parsed.Hostname()), "."))
	if strings.TrimSpace(config.Proxy) != "" {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			return nil, fmt.Errorf("%w: %s", errUnsafeDestination, host)
		}
		if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
			if !notificationAddressAllowed(ctx, literal.Unmap()) {
				return nil, fmt.Errorf("%w: %s", errUnsafeDestination, literal)
			}
		}
		return parsed, nil
	}

	now := time.Now()
	bot.dnsMu.Lock()
	if bot.dnsCache != nil {
		if entry, ok := bot.dnsCache[host]; ok && now.Before(entry.expiresAt) {
			bot.dnsMu.Unlock()
			return parsed, nil
		}
	}
	bot.dnsMu.Unlock()

	if _, err := resolvePublicAddresses(ctx, host); err != nil {
		return nil, err
	}

	bot.dnsMu.Lock()
	if bot.dnsCache == nil {
		bot.dnsCache = make(map[string]telegramDNSCacheEntry)
	}
	bot.dnsCache[host] = telegramDNSCacheEntry{expiresAt: now.Add(telegramDNSCacheTTL)}
	bot.dnsMu.Unlock()
	return parsed, nil
}

func (bot *telegramBot) call(ctx context.Context, config telegramRuntimeConfig, method string, payload any, result any) error {
	return bot.callWithClient(ctx, config, false, method, payload, result)
}

func (bot *telegramBot) callWithClient(
	ctx context.Context,
	config telegramRuntimeConfig,
	longPoll bool,
	method string,
	payload any,
	result any,
) error {
	ctx = bot.notificationDestinationContext(ctx)
	base, err := bot.resolveEndpoint(ctx, config, method)
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var client *http.Client
	if longPoll {
		client, err = bot.pollHTTPClient(ctx, config.Proxy)
	} else {
		client, err = bot.httpClient(ctx, config.Proxy)
	}
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base.String(), bytes.NewReader(body))
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "vocat-telegram-bot/2")
	response, err := client.Do(request)
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return err
	}
	var envelope telegramAPIResponse
	if err := json.Unmarshal(responseBody, &envelope); err != nil {
		return fmt.Errorf("decode Telegram response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK {
		return fmt.Errorf("Telegram %s failed: HTTP %d %s", method, response.StatusCode, envelope.Description)
	}
	if result != nil && len(envelope.Result) != 0 {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			return fmt.Errorf("decode Telegram %s result: %w", method, err)
		}
	}
	return nil
}

func (bot *telegramBot) sendDocument(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID int64,
	filename string,
	data []byte,
	caption string,
) error {
	ctx = bot.notificationDestinationContext(ctx)
	base, err := bot.resolveEndpoint(ctx, config, "sendDocument")
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	target := config.ChatID
	if chatID != 0 {
		target = strconv.FormatInt(chatID, 10)
	}
	_ = writer.WriteField("chat_id", target)
	if strings.TrimSpace(caption) != "" {
		_ = writer.WriteField("caption", truncateTelegramText(caption, 900))
	}
	part, err := writer.CreateFormFile("document", filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	client, err := bot.httpClient(ctx, config.Proxy)
	if err != nil {
		return err
	}
	requestContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, base.String(), &buffer)
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("User-Agent", "vocat-telegram-bot/2")
	response, err := client.Do(request)
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return err
	}
	var envelope telegramAPIResponse
	if err := json.Unmarshal(responseBody, &envelope); err != nil {
		return fmt.Errorf("decode Telegram response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || !envelope.OK {
		return fmt.Errorf("Telegram sendDocument failed: HTTP %d %s", response.StatusCode, envelope.Description)
	}
	return nil
}

func (bot *telegramBot) httpClient(ctx context.Context, proxy string) (*http.Client, error) {
	proxy = strings.TrimSpace(proxy)
	bot.clientMu.Lock()
	defer bot.clientMu.Unlock()
	if bot.client != nil && (!bot.clientManaged || bot.clientProxy == proxy) {
		return bot.client, nil
	}
	client, err := newTelegramHTTPClient(ctx, 12*time.Second, 10*time.Second, proxy, 16, 8)
	if err != nil {
		return nil, err
	}
	if bot.client != nil {
		bot.client.CloseIdleConnections()
	}
	bot.clientProxy = proxy
	bot.clientManaged = true
	bot.client = client
	return client, nil
}

func (bot *telegramBot) pollHTTPClient(ctx context.Context, proxy string) (*http.Client, error) {
	proxy = strings.TrimSpace(proxy)
	bot.clientMu.Lock()
	defer bot.clientMu.Unlock()
	if bot.client != nil && !bot.clientManaged {
		return bot.client, nil
	}
	if bot.pollClient != nil && bot.pollClientProxy == proxy {
		return bot.pollClient, nil
	}
	pollTimeout := time.Duration(telegramPollLongTimeoutSec+13) * time.Second
	headerTimeout := time.Duration(telegramPollLongTimeoutSec+10) * time.Second
	client, err := newTelegramHTTPClient(ctx, pollTimeout, headerTimeout, proxy, 4, 2)
	if err != nil {
		return nil, err
	}
	if bot.pollClient != nil {
		bot.pollClient.CloseIdleConnections()
	}
	bot.pollClientProxy = proxy
	bot.clientManaged = true
	bot.pollClient = client
	return client, nil
}

func newTelegramHTTPClient(
	ctx context.Context,
	totalTimeout time.Duration,
	headerTimeout time.Duration,
	proxy string,
	maxIdle int,
	maxIdlePerHost int,
) (*http.Client, error) {
	dialTimeout := 10 * time.Second
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           restrictedDialer(dialTimeout),
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     false,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}
	if strings.TrimSpace(proxy) != "" {
		parsed, err := validateNotificationProxyURL(ctx, proxy)
		if err != nil {
			return nil, fmt.Errorf("validate notification proxy: %w", err)
		}
		transport.Proxy = http.ProxyURL(parsed)
		transport.DialContext = notificationProxyDialer(dialTimeout)
	}
	return &http.Client{
		Transport: transport,
		Timeout:   totalTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("notification provider redirects are not allowed")
		},
	}, nil
}

func (bot *telegramBot) notificationDestinationContext(ctx context.Context) context.Context {
	if bot.server == nil {
		return ctx
	}
	return bot.server.notificationDestinationContext(ctx)
}

func (bot *telegramBot) sendText(ctx context.Context, config telegramRuntimeConfig, chatID int64, text string, replyMarkup any) error {
	method, payload := telegramTextRequest("sendMessage", config.ChatID, chatID, 0, text, replyMarkup)
	requestContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return bot.call(requestContext, config, method, payload, nil)
}

func (bot *telegramBot) sendHTML(ctx context.Context, config telegramRuntimeConfig, chatID int64, htmlText string, replyMarkup any) error {
	method, payload := telegramTextRequest("sendMessage", config.ChatID, chatID, 0, htmlText, replyMarkup)
	payload["parse_mode"] = "HTML"
	requestContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return bot.call(requestContext, config, method, payload, nil)
}

func (bot *telegramBot) sendMenuText(ctx context.Context, config telegramRuntimeConfig, chatID int64, text string, replyMarkup any) error {
	return bot.sendMenuPayload(ctx, config, chatID, text, "", replyMarkup)
}

func (bot *telegramBot) sendMenuHTML(ctx context.Context, config telegramRuntimeConfig, chatID int64, htmlText string, replyMarkup any) error {
	return bot.sendMenuPayload(ctx, config, chatID, htmlText, "HTML", replyMarkup)
}

func (bot *telegramBot) sendMenuPayload(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID int64,
	text string,
	parseMode string,
	replyMarkup any,
) error {
	messageID, _ := ctx.Value(telegramMenuMessageContextKey{}).(int64)
	if messageID == 0 {
		if parseMode == "HTML" {
			return bot.sendHTML(ctx, config, chatID, text, replyMarkup)
		}
		return bot.sendText(ctx, config, chatID, text, replyMarkup)
	}
	method, payload := telegramTextRequest("editMessageText", config.ChatID, chatID, messageID, text, replyMarkup)
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	requestContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := bot.call(requestContext, config, method, payload, nil)
	cancel()
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "message is not modified") {
		return nil
	}
	bot.warn("edit Telegram menu message", err)
	if parseMode == "HTML" {
		return bot.sendHTML(ctx, config, chatID, text, replyMarkup)
	}
	return bot.sendText(ctx, config, chatID, text, replyMarkup)
}

func telegramTextRequest(method, configuredChatID string, chatID, messageID int64, text string, replyMarkup any) (string, map[string]any) {
	target := configuredChatID
	if chatID != 0 {
		target = strconv.FormatInt(chatID, 10)
	}
	payload := map[string]any{
		"chat_id": target,
		"text":    truncateTelegramText(text, 3900),
	}
	if method == "editMessageText" && messageID != 0 {
		payload["message_id"] = messageID
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	return method, payload
}

func (bot *telegramBot) answerCallback(ctx context.Context, config telegramRuntimeConfig, callbackID, text string) error {
	payload := map[string]any{"callback_query_id": callbackID}
	if text != "" {
		payload["text"] = text
	}
	requestContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return bot.call(requestContext, config, "answerCallbackQuery", payload, nil)
}

func (bot *telegramBot) warn(message string, err error) {
	if err == nil || bot.server == nil || bot.server.logger == nil {
		return
	}
	now := time.Now()
	text := redactTelegramText(err.Error(), "")
	bot.logMu.Lock()
	if text == bot.lastLogText && now.Sub(bot.lastLogTime) < time.Minute {
		bot.logMu.Unlock()
		return
	}
	bot.lastLogText, bot.lastLogTime = text, now
	bot.logMu.Unlock()
	bot.server.logger.Warn(message, "error", text)
}

func redactTelegramError(err error, token string) error {
	if err == nil {
		return nil
	}
	return errors.New(redactTelegramText(err.Error(), token))
}

func redactTelegramText(value, token string) string {
	if strings.TrimSpace(token) != "" {
		value = strings.ReplaceAll(value, token, "[REDACTED]")
	}
	return telegramTokenInURLPattern.ReplaceAllString(value, "bot[REDACTED]")
}

func parseTelegramCommand(text string) (string, string) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", ""
	}
	commandToken, remainder, _ := strings.Cut(text, " ")
	commandToken = strings.TrimPrefix(commandToken, "/")
	if at := strings.IndexByte(commandToken, '@'); at >= 0 {
		commandToken = commandToken[:at]
	}
	return strings.ToLower(strings.TrimSpace(commandToken)), strings.TrimSpace(remainder)
}

func splitTelegramArguments(value string, count int) []string {
	fields := strings.Fields(value)
	if len(fields) == 0 || count <= 0 {
		return nil
	}
	if len(fields) <= count {
		return fields
	}
	result := append([]string(nil), fields[:count-1]...)
	return append(result, strings.Join(fields[count-1:], " "))
}

func formatTelegramAT(response modem.Response) string {
	parts := make([]string, 0, 2)
	if text := strings.TrimSpace(response.Text()); text != "" {
		parts = append(parts, text)
	}
	if final := strings.TrimSpace(response.Final); final != "" {
		parts = append(parts, final)
	}
	if len(parts) == 0 {
		return "模块没有返回结果"
	}
	return strings.Join(parts, "\n")
}

func truncateTelegramText(value string, maximum int) string {
	runes := []rune(value)
	if maximum <= 0 || len(runes) <= maximum {
		return value
	}
	return string(runes[:maximum]) + "…"
}

func tailDigits(value string, count int) string {
	value = strings.TrimSpace(value)
	if count <= 0 || len(value) <= count {
		return value
	}
	return value[len(value)-count:]
}

// waitSMSInserted waits for duration, returning early when inserted is closed
// (a nil channel waits the full duration). It reports false if ctx ends first.
func waitSMSInserted(ctx context.Context, duration time.Duration, inserted <-chan struct{}) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-inserted:
		return true
	case <-timer.C:
		return true
	}
}

func waitTelegram(ctx context.Context, duration time.Duration) bool {
	return waitSMSInserted(ctx, duration, nil)
}
