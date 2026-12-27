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
	"net/http/httptest"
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
	"vocat/internal/vowifi"
	vowifiruntime "vocat/internal/vowifi/runtime"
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
	Text        string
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
		if len(updates) == 0 {
			continue
		}
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
		}
		// Reload fresh config (bypassing the 3s cache) after the long poll
		// returns so a revoked admin or disabled bot cannot run commands
		// received during the poll window.
		freshConfig, freshEnabled, freshErr := bot.loadConfigFresh(ctx)
		if freshErr != nil {
			bot.warn("reload Telegram bot configuration", freshErr)
			continue
		}
		if !freshEnabled || freshConfig.AdminID <= 0 || freshConfig.Token != activeToken {
			activeToken = ""
			offset = 0
			continue
		}
		for _, update := range updates {
			update := update
			go bot.handleUpdate(ctx, freshConfig, update)
		}
	}
}

// bootstrap discards stale Telegram updates. Replaying an old /sms or
// /switch command after a service restart would be unsafe even though each
// command has its own confirmation step.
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
	case "wfc", "wificalling":
		parts := strings.Fields(remainder)
		if len(parts) == 0 {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "wfc")
			return
		}
		if len(parts) == 1 {
			bot.sendVoWiFiMenu(ctx, config, message.Chat.ID, message.From.ID, parts[0])
			return
		}
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/wfc <设备ID> <status|on|off|reconnect>", bot.homeKeyboard())
			return
		}
		bot.handleVoWiFi(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1])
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
			bot.sendCallHistory(ctx, config, message.Chat.ID, message.From.ID, "", 0, 0, "")
		} else {
			bot.executeSimpleCallAction(ctx, config, message.Chat.ID, message.From.ID, strings.TrimSpace(remainder), "status")
		}
	case "at":
		parts := splitTelegramArguments(remainder, 2)
		if len(parts) == 0 {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "at")
			return
		}
		if len(parts) == 1 {
			bot.beginInput(ctx, config, message.Chat.ID, message.From.ID, parts[0], "at", "🔧 请直接发送一条 AT 指令，例如 AT+CSQ：")
			return
		}
		if len(parts) != 2 {
			bot.sendText(ctx, config, message.Chat.ID, "用法：/at <设备ID> <AT指令>\n示例：/at EC20 AT+CSQ", bot.homeKeyboard())
			return
		}
		bot.handleATCommand(ctx, config, message.Chat.ID, message.From.ID, parts[0], parts[1])
	case "ussd":
		parts := strings.Fields(remainder)
		if len(parts) == 0 {
			bot.sendDevicePicker(ctx, config, message.Chat.ID, message.From.ID, "ussd")
			return
		}
		if len(parts) == 1 {
			bot.beginInput(ctx, config, message.Chat.ID, message.From.ID, parts[0], "ussd", "🔢 请直接发送 USSD 代码，例如 *100#：")
			return
		}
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
	// Callbacks triggered from an SMS notification message (ns:/nd:) must send
	// a new message rather than editing the notification in place, so the SMS
	// text and verification code are never overwritten.
	fromNotification := strings.HasPrefix(data, "ns:") || strings.HasPrefix(data, "nd:")
	if !fromNotification {
		ctx = context.WithValue(ctx, telegramMenuMessageContextKey{}, callback.Message.MessageID)
	}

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
		bot.sendCallHistory(ctx, config, chatID, adminID, "", 0, 0, "")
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
		case "d", "nd":
			if action.Kind != "menu_device" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.dispatchDeviceChoice(ctx, config, chatID, adminID, action.DeviceID, operation)
		case "w":
			if action.Kind != "menu_device" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.handleVoWiFi(ctx, config, chatID, adminID, action.DeviceID, operation)
		case "call":
			if action.Kind != "menu_device" {
				bot.sendExpiredMenu(ctx, config, chatID)
				return
			}
			bot.dispatchCallAction(ctx, config, chatID, adminID, action.DeviceID, operation)
		case "es":
			bot.dispatchESIMCallback(ctx, config, chatID, adminID, action, operation)
		case "sms", "ns":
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
	case "d", "nd", "w", "call", "es", "dur", "uc", "sms", "ns", "cl":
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

func tgEsc(value string) string  { return html.EscapeString(value) }
func tgCode(value string) string { return "<code>" + html.EscapeString(value) + "</code>" }
func tgBold(value string) string { return "<b>" + html.EscapeString(value) + "</b>" }

func telegramDeviceDisplayName(stored store.Device) string {
	name := strings.TrimSpace(stored.Name)
	id := strings.TrimSpace(stored.ID)
	if name == "" || name == id {
		return id
	}
	if id == "" {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, id)
}

func (bot *telegramBot) deviceLabel(ctx context.Context, deviceID string) string {
	if bot.server == nil || bot.server.store == nil || strings.TrimSpace(deviceID) == "" {
		return strings.TrimSpace(deviceID)
	}
	if stored, err := bot.server.store.Device(ctx, deviceID); err == nil {
		return telegramDeviceDisplayName(stored)
	}
	return strings.TrimSpace(deviceID)
}

func (bot *telegramBot) sendMainMenu(ctx context.Context, config telegramRuntimeConfig, chatID int64) {
	bot.clearInput(chatID, config.AdminID)
	totalDevices, onlineDevices, vowifiReady := 0, 0, 0
	if bot.server != nil && bot.server.store != nil {
		if configs, err := bot.server.store.ListDevices(ctx); err == nil {
			totalDevices = len(configs)
			for _, stored := range configs {
				if _, _, present := bot.server.physicalForConfig(stored); present {
					onlineDevices++
				}
				if bot.server.vowifi != nil && stored.VoWiFiEnabled {
					if state, stateErr := bot.server.vowifi.State(stored.ID); stateErr == nil && state.IMSReady {
						vowifiReady++
					}
				}
			}
		}
	}
	unreadSMS := 0
	if bot.server != nil && bot.server.store != nil {
		if contacts, err := bot.server.store.ListSMSContacts(ctx, store.SMSFilter{Limit: 100}); err == nil {
			for _, c := range contacts {
				unreadSMS += c.UnreadCount
			}
		}
	}
	summary := fmt.Sprintf("📱 设备 %d/%d 在线", onlineDevices, totalDevices)
	if vowifiReady > 0 {
		summary += fmt.Sprintf(" · 📶 VoWiFi %d", vowifiReady)
	}
	if unreadSMS > 0 {
		summary += fmt.Sprintf(" · 📩 未读 %d", unreadSMS)
	}
	bot.sendMenuHTML(ctx, config, chatID,
		fmt.Sprintf("🐱 %s\n\n%s", tgBold("VoCat 控制中心"), tgEsc(summary)),
		telegramKeyboard(
			[]map[string]string{
				telegramButton("💬 短信中心", "menu:sms"),
				telegramButton("📱 设备列表", "menu:devices"),
			},
			[]map[string]string{
				telegramButton("📊 状态总览", "menu:status"),
				telegramButton("❓ 使用帮助", "menu:help"),
			},
		),
	)
}

func (bot *telegramBot) sendDevicePicker(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	next string,
) {
	configs, err := bot.server.store.ListDevices(ctx)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取设备失败："+err.Error(), bot.homeKeyboard())
		return
	}
	rows := make([][]map[string]string, 0, len(configs)+1)
	for _, stored := range configs {
		entry, _, present := bot.server.physicalForConfig(stored)
		icon, badge := "⚫", "离线"
		if present {
			icon = "🟢"
			badge = bot.deviceShortBadge(stored, entry)
		}
		token, tokenErr := bot.putPending(telegramPendingAction{
			Kind: "menu_pick", DeviceID: stored.ID, Argument: next,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		})
		if tokenErr != nil {
			continue
		}
		label := fmt.Sprintf("%s %s · %s", icon, telegramDeviceDisplayName(stored), badge)
		rows = append(rows, []map[string]string{telegramButton(truncateTelegramButton(label), "pick:"+token)})
	}
	rows = append(rows, []map[string]string{telegramButton("🏠 主菜单", "menu:home")})
	if len(configs) == 0 {
		bot.sendMenuHTML(ctx, config, chatID, "📱 "+tgBold("设备列表")+"\n\n当前没有已配置设备。", telegramKeyboard(rows...))
		return
	}
	title := "📱 " + tgBold("选择设备")
	if label := telegramActionTitle(next); label != "" {
		title += " · " + tgEsc(label)
	}
	bot.sendMenuHTML(ctx, config, chatID, title, telegramKeyboard(rows...))
}

func telegramActionTitle(next string) string {
	switch next {
	case "esim":
		return "eSIM 管理"
	case "wfc":
		return "VoWiFi"
	case "sms", "sms_send":
		return "发送短信"
	case "at":
		return "AT 指令"
	case "ussd":
		return "USSD"
	case "answer":
		return "接听来电"
	case "hangup":
		return "挂断通话"
	case "calls":
		return "查看通话"
	default:
		return ""
	}
}

func (bot *telegramBot) deviceShortBadge(stored store.Device, entry device.Device) string {
	if stored.VoWiFiEnabled {
		if bot.server != nil && bot.server.vowifi != nil {
			if state, err := bot.server.vowifi.State(stored.ID); err == nil {
				switch {
				case state.IMSReady:
					return "VoWiFi 就绪"
				case state.LastError != "":
					return "VoWiFi 异常"
				default:
					return "VoWiFi 连接中"
				}
			}
		}
		return "VoWiFi"
	}
	if entry.Snapshot != nil {
		if entry.Snapshot.FlightMode || entry.Snapshot.RadioOff {
			return "飞行模式"
		}
		if entry.Snapshot.AccessTech != "" {
			return entry.Snapshot.AccessTech
		}
		if entry.Snapshot.RegistrationStatus == 1 || entry.Snapshot.RegistrationStatus == 5 {
			return "已驻网"
		}
	}
	return "在线"
}

func truncateTelegramButton(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= 44 {
		return value
	}
	return string(runes[:43]) + "…"
}

func (bot *telegramBot) sendDeviceMenu(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
) {
	stored, err := bot.server.store.Device(ctx, deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取设备失败："+err.Error(), bot.homeKeyboard())
		return
	}
	entry, _, present := bot.server.physicalForConfig(stored)
	token, err := bot.putPending(telegramPendingAction{
		Kind: "menu_device", DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 创建菜单失败："+err.Error(), bot.homeKeyboard())
		return
	}
	lines := []string{fmt.Sprintf("📡 %s", tgBold(telegramDeviceDisplayName(stored)))}
	if !present {
		lines = append(lines, "状态：⚫ 离线")
	} else {
		var wfcState *vowifi.State
		if bot.server.vowifi != nil {
			if st, stErr := bot.server.vowifi.State(deviceID); stErr == nil {
				wfcState = &st
			}
		}
		lines = append(lines, "状态：🟢 在线 · "+tgEsc(bot.devicePrimaryStateLine(stored, entry.Snapshot, wfcState)))
		if entry.Snapshot != nil {
			phone := bot.resolveDevicePhone(ctx, entry.Snapshot, wfcState)
			carrier := telegramSnapshotHomeCarrier(entry.Snapshot)
			if phone != "--" {
				info := "号码：" + tgCode(phone)
				if carrier != "--" {
					info += " · " + tgEsc(carrier)
				}
				lines = append(lines, info)
			} else if carrier != "--" {
				lines = append(lines, "运营商："+tgEsc(carrier))
			}
		}
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"),
		telegramKeyboard(
			[]map[string]string{
				telegramButton("💬 短信收发", "d:"+token+":sms"),
				telegramButton("📲 eSIM 管理", "d:"+token+":esim"),
			},
			[]map[string]string{
				telegramButton("📞 来电记录", "d:"+token+":call"),
				telegramButton("🔄 刷新状态", "d:"+token+":refresh"),
			},
			[]map[string]string{
				telegramButton("⬅️ 设备列表", "menu:devices"),
				telegramButton("🏠 主菜单", "menu:home"),
			},
		),
	)
}

func (bot *telegramBot) dispatchDeviceChoice(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, operation string,
) {
	switch operation {
	case "", "menu":
		bot.sendDeviceMenu(ctx, config, chatID, adminID, deviceID)
	case "refresh":
		bot.handleDeviceRefresh(ctx, config, chatID, adminID, deviceID)
	case "esim":
		bot.sendESIMProfiles(ctx, config, chatID, adminID, deviceID, false)
	case "esim_refresh":
		bot.sendESIMProfiles(ctx, config, chatID, adminID, deviceID, true)
	case "esim_dl":
		bot.beginInput(ctx, config, chatID, adminID, deviceID, "esim_download",
			"📥 请发送 eSIM 激活码：\n支持标准 LPA 字符串（如 LPA:1$smdp.example.com$MATCHING-ID），或直接发送「SM-DP+ 地址 空格 匹配码」。")
	case "wfc":
		bot.sendVoWiFiMenu(ctx, config, chatID, adminID, deviceID)
	case "sms":
		bot.sendSMSInbox(ctx, config, chatID, adminID, deviceID, 0)
	case "sms_send":
		bot.beginInput(ctx, config, chatID, adminID, deviceID, "sms_phone", "📱 请输入收件人号码：")
	case "call":
		bot.sendCallHistory(ctx, config, chatID, adminID, deviceID, 0, 0, "")
	case "at":
		bot.beginInput(ctx, config, chatID, adminID, deviceID, "at", "🔧 请直接发送一条 AT 指令，例如 AT+CSQ：")
	case "ussd":
		bot.beginInput(ctx, config, chatID, adminID, deviceID, "ussd", "🔢 请直接发送 USSD 代码，例如 *100#：")
	case "answer", "hangup", "calls":
		action := map[string]string{"answer": "answer", "hangup": "hangup", "calls": "status"}[operation]
		bot.executeSimpleCallAction(ctx, config, chatID, adminID, deviceID, action)
	default:
		bot.sendDeviceMenu(ctx, config, chatID, adminID, deviceID)
	}
}

func (bot *telegramBot) handleDeviceRefresh(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID string) {
	_, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 刷新失败："+err.Error(), bot.homeKeyboard())
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	_, err = bot.server.devices.Refresh(opCtx, physicalID)
	cancel()
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 刷新设备失败："+err.Error(), bot.homeKeyboard())
		return
	}
	bot.invalidateESIMCache(physicalID)
	bot.sendDeviceMenu(ctx, config, chatID, adminID, deviceID)
}

func (bot *telegramBot) sendVoWiFiMenu(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID string) {
	stored, _, _, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ VoWiFi 不可用："+err.Error(), bot.homeKeyboard())
		return
	}
	if bot.server.vowifi == nil {
		bot.sendMenuText(ctx, config, chatID, "⚠️ VoWiFi 运行时不可用。", bot.homeKeyboard())
		return
	}
	state, stateErr := bot.server.vowifi.State(deviceID)
	if stateErr != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取 VoWiFi 状态失败："+stateErr.Error(), bot.homeKeyboard())
		return
	}
	token, err := bot.putPending(telegramPendingAction{Kind: "menu_device", DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now()})
	if err != nil {
		return
	}
	policyLabel := "已关闭"
	if stored.VoWiFiEnabled {
		policyLabel = "已启用"
	}
	lines := []string{
		fmt.Sprintf("📶 %s · VoWiFi", tgBold(telegramDeviceDisplayName(stored))),
		"策略：" + policyLabel,
		"状态：" + tgEsc(telegramVoWiFiCompactStatus(state)),
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"),
		telegramKeyboard(
			[]map[string]string{
				telegramButton("✅ 开启", "w:"+token+":on"),
				telegramButton("⛔ 关闭", "w:"+token+":off"),
			},
			[]map[string]string{
				telegramButton("🔄 重新连接", "w:"+token+":reconnect"),
				telegramButton("📊 刷新状态", "w:"+token+":status"),
			},
			[]map[string]string{
				telegramButton("⬅️ 返回设备", "d:"+token+":menu"),
				telegramButton("🏠 主菜单", "menu:home"),
			},
		),
	)
}

func (bot *telegramBot) dispatchCallAction(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, operation string) {
	switch operation {
	case "answer", "hangup", "status":
		bot.executeSimpleCallAction(ctx, config, chatID, adminID, deviceID, operation)
	default:
		bot.sendCallHistory(ctx, config, chatID, adminID, deviceID, 0, 0, "")
	}
}

func (bot *telegramBot) sendExpiredMenu(ctx context.Context, config telegramRuntimeConfig, chatID int64) {
	bot.sendMenuText(ctx, config, chatID, "⏰ 该菜单已过期，请重新打开。", bot.homeKeyboard())
}

func (bot *telegramBot) sendHelp(ctx context.Context, config telegramRuntimeConfig, chatID int64) {
	lines := []string{
		"❓ " + tgBold("VoCat 机器人使用指南"),
		"",
		"使用 /menu 打开按钮面板即可完成全部日常操作：",
		"",
		"• 💬 短信收发：查看收件箱、一键复制验证码、快捷回复、发送短信",
		"• 📲 eSIM 管理：查看/切换/停用/重命名/删除 Profile、粘贴 LPA 下载写卡",
		"• 📞 来电记录：查看来电与录音、快捷接听或挂断",
		"",
		"常用命令：/menu · /sms · /esim · /wfc · /at · /ussd · /status · /cancel",
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"),
		telegramKeyboard(
			[]map[string]string{
				telegramButton("💬 短信中心", "menu:sms"),
				telegramButton("📱 设备列表", "menu:devices"),
			},
			[]map[string]string{
				telegramButton("🏠 返回主菜单", "menu:home"),
			},
		),
	)
}

func (bot *telegramBot) sendDeviceStatus(ctx context.Context, config telegramRuntimeConfig, chatID int64, onlyID string) {
	configs, err := bot.server.store.ListDevices(ctx)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取设备失败："+err.Error(), bot.homeKeyboard())
		return
	}
	var blocks []string
	onlineCount := 0
	for _, stored := range configs {
		if onlyID != "" && stored.ID != onlyID {
			continue
		}
		entry, _, present := bot.server.physicalForConfig(stored)
		var wfcState *vowifi.State
		if bot.server.vowifi != nil {
			if state, stateErr := bot.server.vowifi.State(stored.ID); stateErr == nil {
				wfcState = &state
			}
		}
		name := telegramDeviceDisplayName(stored)
		if !present {
			blocks = append(blocks, fmt.Sprintf("⚫ %s\n  设备离线", tgBold(name)))
			continue
		}
		onlineCount++
		lines := []string{fmt.Sprintf("🟢 %s", tgBold(name))}
		if snapshot := entry.Snapshot; snapshot != nil {
			phone := bot.resolveDevicePhone(ctx, snapshot, wfcState)
			carrier := telegramSnapshotHomeCarrier(snapshot)
			if phone != "--" || carrier != "--" {
				parts := make([]string, 0, 2)
				if phone != "--" {
					parts = append(parts, tgCode(phone))
				}
				if carrier != "--" {
					parts = append(parts, tgEsc(carrier))
				}
				lines = append(lines, "  号码："+strings.Join(parts, " · "))
			}
		}
		lines = append(lines, "  网络："+tgEsc(bot.devicePrimaryStateLine(stored, entry.Snapshot, wfcState)))
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(blocks) == 0 {
		bot.sendMenuText(ctx, config, chatID, "❌ 未找到设备 "+onlyID, bot.homeKeyboard())
		return
	}
	header := fmt.Sprintf("📊 %s（%d/%d 在线）", tgBold("设备状态总览"), onlineCount, len(blocks))
	if onlyID != "" {
		header = "📊 " + tgBold("设备状态")
	}
	bot.sendMenuHTML(ctx, config, chatID, header+"\n\n"+strings.Join(blocks, "\n\n"),
		telegramKeyboard(
			[]map[string]string{
				telegramButton("🔄 刷新总览", "menu:status"),
				telegramButton("📱 设备列表", "menu:devices"),
			},
			[]map[string]string{telegramButton("🏠 主菜单", "menu:home")},
		),
	)
}

func (bot *telegramBot) resolveDevicePhone(ctx context.Context, snapshot *device.Snapshot, wfcState *vowifi.State) string {
	customNumber, associationNumber := "", ""
	if snapshot != nil && snapshot.ICCID != "" && bot.server != nil && bot.server.store != nil {
		if policy, err := bot.server.store.CardPolicy(ctx, snapshot.ICCID); err == nil {
			customNumber = policy.CustomPhoneNumber
		}
		if association, err := bot.server.store.PhoneAssociation(ctx, snapshot.ICCID); err == nil {
			associationNumber = association.Number
		}
	}
	return resolveTelegramPhoneNumber(customNumber, associationNumber, wfcState, snapshot)
}

func (bot *telegramBot) devicePrimaryStateLine(stored store.Device, snapshot *device.Snapshot, wfcState *vowifi.State) string {
	if stored.VoWiFiEnabled {
		if wfcState != nil {
			return "📶 " + telegramVoWiFiCompactStatus(*wfcState)
		}
		return "📶 VoWiFi 已启用"
	}
	if snapshot == nil {
		return "等待读取模块状态"
	}
	if snapshot.FlightMode || snapshot.RadioOff {
		return "✈️ 飞行模式"
	}
	if !snapshot.SIMReady {
		return "💳 SIM " + firstNonEmpty(snapshot.SIMStatus, "未就绪")
	}
	netText := telegramCurrentNetwork(snapshot)
	if sig := telegramCompactSignal(snapshot); sig != "" {
		netText += " · " + sig
	}
	return netText
}

func telegramCompactSignal(snapshot *device.Snapshot) string {
	if snapshot == nil || snapshot.FlightMode || snapshot.RadioOff {
		return ""
	}
	if snapshot.RSSIDBm != nil {
		return fmt.Sprintf("%d dBm", *snapshot.RSSIDBm)
	}
	if snapshot.RSRP != nil {
		return fmt.Sprintf("RSRP %d", *snapshot.RSRP)
	}
	return ""
}

func telegramVoWiFiCompactStatus(state vowifi.State) string {
	switch {
	case state.IMSReady && state.SMSReady:
		return "VoWiFi 就绪（语音+短信）"
	case state.IMSReady:
		return "VoWiFi 就绪"
	case state.LastError != "":
		return "VoWiFi 异常：" + truncateTelegramText(state.LastError, 40)
	case state.TunnelReady:
		return "VoWiFi 正在注册 IMS"
	case state.Enabled || state.Active:
		return "VoWiFi 连接中（" + telegramVoWiFiPhaseLabel(string(state.Phase)) + "）"
	default:
		return "VoWiFi 已关闭"
	}
}

func telegramVoWiFiPhaseLabel(phase string) string {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "", "idle":
		return "未启动"
	case "sim_wait":
		return "等待 SIM"
	case "ike_connecting", "tunnel_connecting":
		return "建立隧道中"
	case "tunnel_ready":
		return "隧道就绪"
	case "ims_registering":
		return "注册 IMS 中"
	case "ims_ready", "ready":
		return "已就绪"
	case "reconnecting":
		return "重连中"
	case "stopping":
		return "停止中"
	case "failed", "error":
		return "连接失败"
	default:
		return phase
	}
}

func resolveTelegramPhoneNumber(customNumber, associationNumber string, state *vowifi.State, snapshot *device.Snapshot) string {
	if usableTelegramPhoneNumber(customNumber) {
		return strings.TrimSpace(customNumber)
	}
	if usableTelegramPhoneNumber(associationNumber) {
		return strings.TrimSpace(associationNumber)
	}
	currentICCID := ""
	if snapshot != nil {
		currentICCID = strings.TrimSpace(snapshot.ICCID)
	}
	if state != nil && usableTelegramPhoneNumber(state.PhoneNumber) {
		stateICCID := strings.TrimSpace(state.ICCID)
		if currentICCID == "" || (stateICCID != "" && strings.EqualFold(currentICCID, stateICCID)) {
			return strings.TrimSpace(state.PhoneNumber)
		}
	}
	if snapshot != nil && usableTelegramPhoneNumber(snapshot.Phone.Number) {
		return strings.TrimSpace(snapshot.Phone.Number)
	}
	return "--"
}

func usableTelegramPhoneNumber(value string) bool {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "+") {
		value = value[1:]
	}
	var digits []byte
	for index := 0; index < len(value); index++ {
		switch character := value[index]; {
		case character >= '0' && character <= '9':
			digits = append(digits, character)
		case character == ' ' || character == '-' || character == '(' || character == ')':
			continue
		default:
			return false
		}
	}
	if len(digits) < 5 || len(digits) > 20 {
		return false
	}
	allSame := true
	for _, digit := range digits[1:] {
		if digit != digits[0] {
			allSame = false
			break
		}
	}
	return !allSame
}

func telegramHomeCarrier(imsi string, spn ...string) string {
	identity := device.CarrierIdentity{IMSI: imsi}
	if len(spn) > 0 {
		identity.SPN = spn[0]
	}
	return telegramResolvedHomeCarrier(identity)
}

func telegramSnapshotHomeCarrier(snapshot *device.Snapshot) string {
	if snapshot == nil {
		return "--"
	}
	return telegramResolvedHomeCarrier(device.CarrierIdentity{
		IMSI: snapshot.IMSI, ICCID: snapshot.ICCID, SPN: snapshot.SPN,
		GID1: snapshot.GID1, GID2: snapshot.GID2, MNCLength: snapshot.MNCLength,
	})
}

func telegramResolvedHomeCarrier(identity device.CarrierIdentity) string {
	plmn, name, country, ok := device.CarrierForSIM(identity)
	if !ok {
		if strings.TrimSpace(identity.SPN) != "" {
			return strings.TrimSpace(identity.SPN)
		}
		return "--"
	}
	return strings.TrimSpace(strings.Join([]string{telegramCountryFlag(country), name, "(" + plmn + ")"}, " "))
}

func telegramCurrentNetwork(snapshot *device.Snapshot) string {
	if snapshot == nil {
		return "--"
	}
	if snapshot.FlightMode || snapshot.RadioOff {
		return "--（飞行模式）"
	}
	operatorName := strings.TrimSpace(snapshot.OperatorName)
	country := ""
	if databaseName, databaseCountry, ok := device.CarrierForPLMN(snapshot.OperatorCode); ok {
		if operatorName == "" {
			operatorName = databaseName
		}
		country = databaseCountry
	}
	operator := firstNonEmpty(operatorName, strings.TrimSpace(snapshot.OperatorCode), "--")
	if flag := telegramCountryFlag(country); flag != "" && operator != "--" {
		operator = flag + " " + operator
	}
	parts := []string{operator, telegramRegistrationText(snapshot.RegistrationStatus)}
	if radio := strings.TrimSpace(strings.Join([]string{snapshot.AccessTech, snapshot.Band}, " ")); radio != "" {
		parts = append(parts, radio)
	}
	return strings.Join(parts, " · ")
}

func telegramRegistrationText(status int) string {
	switch status {
	case 1:
		return "已驻网"
	case 5:
		return "已驻网（漫游）"
	case 2:
		return "搜索中"
	case 3:
		return "驻网被拒绝"
	default:
		return "未驻网"
	}
}

func telegramCountryFlag(country string) string {
	country = strings.ToUpper(strings.TrimSpace(country))
	if len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z' {
		return ""
	}
	return string([]rune{
		rune(0x1F1E6) + rune(country[0]-'A'),
		rune(0x1F1E6) + rune(country[1]-'A'),
	})
}

func (bot *telegramBot) confirmSMS(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, phone, text string) {
	phone = strings.TrimSpace(phone)
	text = strings.TrimSpace(text)
	if _, _, _, err := bot.device(deviceID); err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 无法发送："+err.Error(), bot.homeKeyboard())
		return
	}
	if blocked, reason := device.BlockedSMSDestination(phone); blocked {
		bot.sendMenuText(ctx, config, chatID, "❌ 无法发送："+reason, bot.homeKeyboard())
		return
	}
	if text == "" {
		bot.sendMenuText(ctx, config, chatID, "⚠️ 短信内容不能为空。", bot.homeKeyboard())
		return
	}
	action := telegramPendingAction{
		Kind: "sms", DeviceID: deviceID, Argument: phone, Text: text,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}
	bot.askConfirmation(ctx, config, action,
		fmt.Sprintf("✉️ 确认发送短信？\n\n设备：%s\n收件人：%s\n内容：%s",
			bot.deviceLabel(ctx, deviceID), phone, truncateTelegramText(text, 800)))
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
			bot.sendText(ctx, config, message.Chat.ID, "号码不可用："+reason+"\n请重新输入号码。", telegramKeyboard([]map[string]string{telegramButton("❌ 取消", "input:cancel")}))
			return
		}
		state.Kind = "sms_text"
		state.Argument = value
		bot.setInput(state)
		bot.sendText(ctx, config, message.Chat.ID, "请输入短信内容：\n\n收件人："+value,
			telegramKeyboard([]map[string]string{telegramButton("❌ 取消", "input:cancel")}))
	case "sms_text":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.confirmSMS(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, state.Argument, value)
	case "esim_rename":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.executeESIMRename(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, state.TargetICCID, state.TargetAID, value)
	case "esim_download":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.confirmESIMDownload(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, value)
	case "esim_confirm_code":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.askESIMDownloadConfirmation(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, state.Argument, state.Text, value)
	case "call_number":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.sendText(ctx, config, message.Chat.ID, telegramVoiceReceiveOnly, bot.homeKeyboard())
	case "at":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.handleATCommand(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, value)
	case "ussd":
		bot.clearInput(message.Chat.ID, message.From.ID)
		bot.handleUSSDCommand(ctx, config, message.Chat.ID, message.From.ID, state.DeviceID, value)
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

func (bot *telegramBot) executeSMS(ctx context.Context, action telegramPendingAction) (string, error) {
	payload, _ := json.Marshal(map[string]string{
		"device_id": action.DeviceID,
		"phone":     action.Argument,
		"message":   action.Text,
	})
	request := httptest.NewRequest(http.MethodPost, "/api/sms/send", bytes.NewReader(payload)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	bot.server.handleSMSSend(recorder, request)
	var response struct {
		Data  map[string]any `json:"data"`
		Error *apiError      `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		return "", fmt.Errorf("decode SMS result: %w", err)
	}
	if recorder.Code >= http.StatusBadRequest || response.Error != nil {
		if response.Error != nil {
			return "", errors.New(response.Error.Message)
		}
		return "", fmt.Errorf("SMS submission returned HTTP %d", recorder.Code)
	}
	transport := fmt.Sprint(response.Data["transport"])
	switch strings.ToLower(transport) {
	case "vowifi", "ims":
		transport = "VoWiFi"
	case "cellular", "cellular_at", "modem":
		transport = "蜂窝基站"
	}
	outcome, _ := response.Data["outcome"].(string)
	partsAccepted := int(telegramAnyFloat(response.Data["parts_accepted"]))
	partsTotal := int(telegramAnyFloat(response.Data["parts_total"]))
	switch outcome {
	case "partial":
		return fmt.Sprintf("⚠️ 短信仅有 %d/%d 段被接受（通道：%s）。请勿整条重发，以免收件人收到重复分段。",
			partsAccepted, partsTotal, transport), nil
	case "delivered":
		return fmt.Sprintf("短信已确认送达 %s（通道：%s）。", action.Argument, transport), nil
	case "accepted_unconfirmed":
		return fmt.Sprintf("短信已提交到 %s（通道：%s，等待运营商送达确认）。", action.Argument, transport), nil
	case "rejected":
		return "", errors.New("短信未被模块或 IMS 接受")
	default:
		if partsTotal > 0 && partsAccepted > 0 && partsAccepted < partsTotal {
			return fmt.Sprintf("⚠️ 短信仅有 %d/%d 段被接受（通道：%s）。请勿整条重发，以免收件人收到重复分段。",
				partsAccepted, partsTotal, transport), nil
		}
		delivered := ""
		if ok, _ := response.Data["delivery_confirmed"].(bool); ok {
			delivered = " · 已收到送达回执"
		}
		return fmt.Sprintf("短信已发送到 %s（通道：%s%s）", action.Argument, transport, delivered), nil
	}
}

func telegramAnyFloat(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	default:
		return 0
	}
}

func (bot *telegramBot) executeSimpleCallAction(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, action string) {
	if deviceID == "" {
		bot.sendText(ctx, config, chatID, fmt.Sprintf("用法：/%s <设备ID>", map[string]string{"status": "calls", "answer": "answer", "hangup": "hangup"}[action]), nil)
		return
	}
	stored, entry, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendText(ctx, config, chatID, "通话操作失败："+err.Error(), nil)
		return
	}
	transport, controller, err := bot.telegramCallTransport(stored, entry)
	result := ""
	if err == nil {
		if transport == "vowifi" {
			result, err = bot.executeSimpleVoWiFiCallAction(ctx, deviceID, action, controller)
		} else {
			result, err = bot.executeSimpleCellularCallAction(ctx, physicalID, action)
		}
	}
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendText(ctx, config, chatID, "通话操作失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.sendText(ctx, config, chatID, result, bot.homeKeyboard())
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.call."+action, "device", deviceID, outcome, firstNonEmpty(transport, "unknown"))
}

func (bot *telegramBot) telegramCallTransport(stored store.Device, entry device.Device) (string, VoWiFiCallController, error) {
	if stored.VoWiFiEnabled {
		if bot.server.vowifi == nil {
			return "", nil, errors.New("设备卡片处于 VoWiFi 模式，但 VoWiFi 运行时不可用")
		}
		state, err := bot.server.vowifi.State(stored.ID)
		if err != nil {
			return "", nil, fmt.Errorf("读取 VoWiFi 通话状态失败: %w", err)
		}
		if !state.IMSReady {
			detail := firstNonEmpty(state.LastError, state.LastReason, "IMS 尚未注册")
			return "", nil, fmt.Errorf("设备卡片处于 VoWiFi 模式，但 IMS 未就绪（%s）：%s", firstNonEmpty(string(state.Phase), "idle"), detail)
		}
		controller, ok := bot.server.vowifi.(VoWiFiCallController)
		if !ok {
			return "", nil, errors.New("当前 VoWiFi 运行时不支持 IMS 通话信令")
		}
		return "vowifi", controller, nil
	}
	if entry.Snapshot != nil && entry.Snapshot.FlightMode {
		return "", nil, errors.New("设备处于飞行模式且 VoWiFi 未启用，无法处理蜂窝来电")
	}
	return "cellular", nil, nil
}

func telegramSIPDiagnostic(call vowifi.Call) string {
	parts := make([]string, 0, 2)
	if call.SIPCode != 0 {
		parts = append(parts, fmt.Sprintf("SIP %d", call.SIPCode))
	}
	if reason := strings.TrimSpace(call.Reason); reason != "" {
		parts = append(parts, reason)
	}
	if len(parts) == 0 {
		return ""
	}
	return "（" + strings.Join(parts, " · ") + "）"
}

func telegramIMSStateLabel(state string) string {
	switch state {
	case "dialing":
		return "正在建立通话"
	case "ringing":
		return "对端振铃"
	case "active":
		return "已接通"
	case "ended":
		return "已结束"
	case "failed":
		return "失败"
	default:
		return firstNonEmpty(state, "未知状态")
	}
}

func (bot *telegramBot) telegramCellularCalls(ctx context.Context, physicalID string) ([]map[string]any, error) {
	queryContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if !bot.server.supportsCLCC(queryContext, physicalID) {
		return nil, errors.New("该模块固件不支持 AT+CLCC 查询")
	}
	if err := queryContext.Err(); err != nil {
		return nil, err
	}
	response, err := bot.server.devices.ExecuteAT(queryContext, physicalID, "AT+CLCC")
	if err != nil {
		return nil, err
	}
	return parseCLCC(response), nil
}

func telegramCellularCallInt(call map[string]any, key string) int {
	value, _ := call[key].(int)
	return value
}

func telegramCLCCStateLabel(state int) string {
	switch state {
	case 0:
		return "已接通"
	case 1:
		return "保持中"
	case 2:
		return "正在建立通话"
	case 3:
		return "对端振铃"
	case 4:
		return "来电振铃"
	case 5:
		return "来电等待"
	default:
		return fmt.Sprintf("未知状态(%d)", state)
	}
}

func telegramCallFinalError(err error) (string, bool) {
	var commandErr *modem.CommandError
	if !errors.As(err, &commandErr) {
		return "", false
	}
	final := strings.ToUpper(strings.TrimSpace(commandErr.Final))
	switch final {
	case "NO CARRIER", "BUSY", "NO ANSWER":
		return final, true
	default:
		return "", false
	}
}

func (bot *telegramBot) executeSimpleVoWiFiCallAction(ctx context.Context, deviceID, action string, controller VoWiFiCallController) (string, error) {
	calls, err := controller.Calls(deviceID)
	if err != nil {
		return "", err
	}
	operationContext, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	switch action {
	case "status":
		return formatTelegramIMSCalls(calls), nil
	case "answer":
		callID, err := resolveVoWiFiCallID(controller, deviceID, "", "ringing")
		if err != nil {
			return "", err
		}
		call, err := controller.AnswerCall(operationContext, deviceID, callID)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("📞 已通过 VoWiFi IMS 接听 %s（%s）。", firstNonEmpty(call.Number, "未知号码"), call.ID), nil
	case "hangup":
		count := 0
		var failures []string
		for _, call := range calls {
			if call.State == "ended" || call.State == "failed" {
				continue
			}
			if err := controller.HangupCall(operationContext, deviceID, call.ID); err != nil {
				failures = append(failures, err.Error())
				continue
			}
			count++
		}
		if len(failures) > 0 {
			return "", errors.New(strings.Join(failures, "; "))
		}
		if count == 0 {
			return "", errors.New("当前没有可挂断的 VoWiFi 通话")
		}
		return fmt.Sprintf("已通过 VoWiFi IMS 挂断 %d 路通话。", count), nil
	default:
		return "", errors.New("未知通话操作")
	}
}

func formatTelegramIMSCalls(calls []vowifi.Call) string {
	if len(calls) == 0 {
		return "VoWiFi IMS：当前没有通话。"
	}
	lines := []string{"VoWiFi IMS 通话："}
	for _, call := range calls {
		direction := map[bool]string{true: "来电", false: "去电"}[call.Direction == "incoming"]
		lines = append(lines, fmt.Sprintf("• %s · %s · %s · %s%s", firstNonEmpty(call.Number, "未知号码"), direction, telegramIMSStateLabel(call.State), call.ID, telegramSIPDiagnostic(call)))
	}
	return strings.Join(lines, "\n")
}

func (bot *telegramBot) executeSimpleCellularCallAction(ctx context.Context, physicalID, action string) (string, error) {
	switch action {
	case "status":
		calls, err := bot.telegramCellularCalls(ctx, physicalID)
		if err != nil {
			if final, ok := telegramCallFinalError(err); ok && final == "NO CARRIER" {
				return "基站直连：当前没有活动通话。", nil
			}
			return "", err
		}
		return formatTelegramCellularCalls(calls), nil
	case "answer", "hangup":
		operationContext, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		answer := action == "answer"
		err := bot.server.applyManualCellularCallAction(operationContext, physicalID, 0, answer)
		switch {
		case errors.Is(err, device.ErrCellularCallControlUnavailable):
			return "", errors.New("该模块固件不支持 AT+CLCC，无法确认要操作的来电")
		case errors.Is(err, device.ErrCellularCallNotMatched):
			return "", errors.New("当前没有唯一匹配的蜂窝来电，请先查询通话状态")
		case err != nil:
			return "", err
		case answer:
			return "📞 基站来电已接通。", nil
		default:
			return "已确认蜂窝来电结束。", nil
		}
	default:
		return "", errors.New("未知通话操作")
	}
}

func formatTelegramCellularCalls(calls []map[string]any) string {
	if len(calls) == 0 {
		return "基站直连：当前没有活动通话。"
	}
	lines := []string{"基站直连通话："}
	for _, call := range calls {
		direction := map[bool]string{true: "来电", false: "去电"}[telegramCellularCallInt(call, "direction") == 1]
		number := strings.TrimSpace(fmt.Sprint(call["number"]))
		if number == "" || number == "<nil>" {
			number = "未知号码"
		}
		lines = append(lines, fmt.Sprintf("• #%d · %s · %s · %s", telegramCellularCallInt(call, "index"), number, direction, telegramCLCCStateLabel(telegramCellularCallInt(call, "state"))))
	}
	return strings.Join(lines, "\n")
}

func (bot *telegramBot) handleATCommand(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, command string) {
	result, err := bot.executeATCommand(ctx, deviceID, command)
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendText(ctx, config, chatID, "AT 指令执行失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.sendText(ctx, config, chatID, result, bot.homeKeyboard())
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.at.execute", "device", deviceID, outcome, "telegram")
}

func (bot *telegramBot) executeATCommand(ctx context.Context, deviceID, command string) (string, error) {
	command = strings.TrimSpace(command)
	if err := validateATCommand(command, false); err != nil {
		return "", err
	}
	_, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		return "", err
	}
	operationContext, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	response, err := bot.server.devices.ExecuteAT(operationContext, physicalID, command)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("设备：%s\n> %s\n\n%s", deviceID, command, formatTelegramAT(response)), nil
}

func (bot *telegramBot) handleUSSDCommand(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, code string) {
	result, err := bot.executeUSSDCommand(ctx, deviceID, code)
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendText(ctx, config, chatID, "USSD 指令执行失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.sendUSSDResult(ctx, config, chatID, adminID, deviceID, result)
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.ussd.start", "device", deviceID, outcome, "telegram")
}

func (bot *telegramBot) executeUSSDCommand(ctx context.Context, deviceID, code string) (device.USSDResult, error) {
	stored, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		return device.USSDResult{}, err
	}
	operationContext, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return bot.server.startUSSD(operationContext, stored, physicalID, code)
}

func (bot *telegramBot) handleUSSDReply(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, sessionID, input string) {
	deviceID, _ := bot.server.ussdSessionDevice(sessionID)
	if state, ok := bot.input(chatID, adminID); ok && state.Argument == strings.TrimSpace(sessionID) && deviceID == "" {
		deviceID = state.DeviceID
	}
	operationContext, cancel := context.WithTimeout(ctx, 90*time.Second)
	result, err := bot.server.continueUSSD(operationContext, strings.TrimSpace(sessionID), strings.TrimSpace(input))
	cancel()
	outcome := "success"
	if err != nil {
		outcome = "failure"
		if errors.Is(err, device.ErrUSSDSessionNotFound) || errors.Is(err, vowifi.ErrUSSISessionNotFound) {
			bot.clearUSSDInput(chatID, adminID, sessionID)
		}
		bot.sendText(ctx, config, chatID, "USSD 回复失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.sendUSSDResult(ctx, config, chatID, adminID, deviceID, result)
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.ussd.reply", "ussd_session", "interactive", outcome, "telegram")
}

func (bot *telegramBot) handleUSSDCancel(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, sessionID string) {
	operationContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := bot.server.cancelUSSD(operationContext, strings.TrimSpace(sessionID))
	cancel()
	outcome := "success"
	if err != nil {
		outcome = "failure"
		if errors.Is(err, device.ErrUSSDSessionNotFound) || errors.Is(err, vowifi.ErrUSSISessionNotFound) {
			bot.clearUSSDInput(chatID, adminID, sessionID)
		}
		bot.sendText(ctx, config, chatID, "取消 USSD 会话失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.clearUSSDInput(chatID, adminID, sessionID)
		bot.sendText(ctx, config, chatID, "USSD 会话已取消。", bot.homeKeyboard())
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.ussd.cancel", "ussd_session", "interactive", outcome, "telegram")
}

func (bot *telegramBot) clearUSSDInput(chatID, adminID int64, sessionID string) {
	if state, ok := bot.input(chatID, adminID); ok && state.Kind == "ussd_reply" && state.Argument == strings.TrimSpace(sessionID) {
		bot.clearInput(chatID, adminID)
	}
}

func (bot *telegramBot) sendUSSDResult(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
	result device.USSDResult,
) {
	if !result.Continueable || strings.TrimSpace(result.SessionID) == "" {
		bot.clearInput(chatID, adminID)
		bot.sendText(ctx, config, chatID, formatTelegramUSSD(deviceID, result), bot.homeKeyboard())
		return
	}
	sessionID := strings.TrimSpace(result.SessionID)
	bot.setInput(telegramInputState{
		Kind: "ussd_reply", DeviceID: deviceID, Argument: sessionID,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	token, err := bot.putPending(telegramPendingAction{
		Kind: "menu_ussd_session", Argument: sessionID,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	if err != nil {
		bot.sendText(ctx, config, chatID, formatTelegramUSSD(deviceID, result), bot.homeKeyboard())
		return
	}
	bot.sendText(ctx, config, chatID, formatTelegramUSSD(deviceID, result),
		telegramKeyboard(
			[]map[string]string{telegramButton("❌ 取消 USSD 会话", "uc:"+token+":cancel")},
			[]map[string]string{telegramButton("🏠 主菜单", "menu:home")},
		))
}

func formatTelegramUSSD(deviceID string, result device.USSDResult) string {
	lines := make([]string, 0, 7)
	if strings.TrimSpace(deviceID) != "" {
		lines = append(lines, "设备："+strings.TrimSpace(deviceID))
	}
	if strings.TrimSpace(result.Code) != "" {
		lines = append(lines, "USSD："+strings.TrimSpace(result.Code))
	}
	lines = append(lines, "状态："+firstNonEmpty(strings.TrimSpace(result.Status), "final"))
	if strings.TrimSpace(result.Text) != "" {
		lines = append(lines, "\n"+strings.TrimSpace(result.Text))
	} else if strings.TrimSpace(result.Raw) != "" {
		lines = append(lines, "\n"+strings.TrimSpace(result.Raw))
	} else {
		lines = append(lines, "\n网络未返回文本内容。")
	}
	if result.Continueable && strings.TrimSpace(result.SessionID) != "" {
		lines = append(lines,
			"\n网络正在等待输入。",
			"请直接发送回复内容，或点击下方按钮取消会话。",
		)
	}
	return strings.Join(lines, "\n")
}

func (bot *telegramBot) handleVoWiFi(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, operation string) {
	stored, entry, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendText(ctx, config, chatID, "VoWiFi 操作失败："+err.Error(), bot.homeKeyboard())
		return
	}
	if bot.server.vowifi == nil {
		bot.sendText(ctx, config, chatID, "VoWiFi runtime 不可用。", bot.homeKeyboard())
		return
	}
	operation = strings.ToLower(strings.TrimSpace(operation))
	if operation == "status" {
		bot.sendVoWiFiMenu(ctx, config, chatID, adminID, deviceID)
		return
	}
	var state vowifi.State
	switch operation {
	case "on", "off":
		enabled := operation == "on"
		if enabled && stored.NetworkEnabled {
			bot.sendText(ctx, config, chatID, "VoWiFi 操作失败：请先关闭漫游数据。", bot.homeKeyboard())
			return
		}
		if enabled && entry.Snapshot != nil {
			if reason := device.RegionBlockReason(entry.Snapshot.IMSI); reason != "" {
				bot.sendText(ctx, config, chatID, "VoWiFi 操作被拒绝："+reason, nil)
				return
			}
		}
		previous := stored.VoWiFiEnabled
		dataRuntime := bot.server.cellularDataRuntime()
		desiredData := stored.NetworkEnabled && !stored.VoWiFiEnabled
		maintenancePhase := "disabled"
		bot.server.clearPublicIP(stored.ID)
		if desiredData {
			maintenancePhase = "recovering"
		}
		dataRuntime.invalidateWithMaintenancePhase(stored.ID, desiredData, maintenancePhase, "", "vowifi")
		// Telegram follows the same fail-closed transaction as the web API:
		// RF is disabled before either starting or stopping VoWiFi. Stopping it
		// never implicitly permits cellular registration.
		if _, err = bot.server.devices.SetFlight(ctx, physicalID, true); err != nil {
			bot.sendText(ctx, config, chatID, "VoWiFi 操作失败：无法进入飞行模式："+err.Error(), bot.homeKeyboard())
			return
		}
		iccid := ""
		if entry.Snapshot != nil {
			iccid = strings.TrimSpace(entry.Snapshot.ICCID)
		}
		if iccid != "" {
			policy, policyErr := bot.server.store.CardPolicy(ctx, iccid)
			if errors.Is(policyErr, store.ErrNotFound) {
				policy = store.CardPolicy{ICCID: iccid, IPVersion: "IPV4V6"}
				policyErr = nil
			}
			if policyErr != nil {
				bot.sendText(ctx, config, chatID, "VoWiFi 操作失败："+policyErr.Error(), bot.homeKeyboard())
				return
			}
			policy.VoWiFiEnabled = enabled
			policy.AirplaneEnabled = true
			policy.NetworkEnabled = false
			policy.Source = "manual"
			if err = bot.server.store.UpsertCardPolicy(ctx, policy); err != nil {
				bot.sendText(ctx, config, chatID, "VoWiFi 操作失败："+err.Error(), bot.homeKeyboard())
				return
			}
		}
		stored.VoWiFiEnabled = enabled
		stored.NetworkEnabled = false
		if err = bot.server.store.UpsertDevice(ctx, stored); err == nil {
			dataRuntime.invalidate(stored.ID, false, "disabled", "")
			state, err = bot.server.vowifi.RequestEnabled(deviceID, enabled)
		}
		if err != nil {
			stored.VoWiFiEnabled = previous
			_ = bot.server.store.UpsertDevice(ctx, stored)
			if iccid != "" {
				if policy, policyErr := bot.server.store.CardPolicy(ctx, iccid); policyErr == nil {
					policy.VoWiFiEnabled = previous
					policy.AirplaneEnabled = true
					policy.NetworkEnabled = false
					_ = bot.server.store.UpsertCardPolicy(ctx, policy)
				}
			}
			if errors.Is(err, vowifiruntime.ErrOperationInProgress) && state.Enabled == enabled {
				err = nil
			}
		}
	case "reconnect":
		if !stored.VoWiFiEnabled {
			err = errors.New("请先启用 VoWiFi")
		} else {
			state, err = bot.server.vowifi.RequestReconnect(deviceID)
		}
	default:
		bot.sendText(ctx, config, chatID, "操作必须是 status、on、off 或 reconnect。", nil)
		return
	}
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendText(ctx, config, chatID, "VoWiFi 操作失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.sendText(ctx, config, chatID, "VoWiFi 操作已受理。\n"+formatTelegramVoWiFiState(state), bot.homeKeyboard())
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.vowifi."+operation, "device", deviceID, outcome, "telegram")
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
	} else if strings.HasPrefix(result, "⚠️") || strings.HasPrefix(result, "ℹ️") || strings.HasPrefix(result, "✅") {
		bot.sendMenuText(ctx, config, action.ChatID, result, keyboard)
	} else {
		bot.sendMenuText(ctx, config, action.ChatID, "✅ "+result, keyboard)
	}
	if bot.server != nil {
		bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", action.AdminID), auditAction, "device", action.DeviceID, outcome, "telegram")
	}
}

func (bot *telegramBot) sendSMSNotification(ctx context.Context, config telegramRuntimeConfig, message store.SMSMessage) error {
	notification := bot.server.newSMSNotification(ctx, message)
	if !notificationMatchesDevice(config.DeviceIDs, notification.DeviceID) {
		return nil
	}
	text := notification.TelegramText()
	var markup any
	if config.AdminID > 0 && notification.DeviceID != "" {
		if chatID, err := strconv.ParseInt(config.ChatID, 10, 64); err == nil {
			var row []map[string]string
			if notification.Number != "" && notification.Number != "--" {
				if replyToken, err := bot.putPending(telegramPendingAction{
					Kind: "menu_sms_reply", DeviceID: notification.DeviceID, Argument: notification.Number,
					ChatID: chatID, AdminID: config.AdminID, CreatedAt: time.Now(),
				}); err == nil {
					row = append(row, telegramButton("↩️ 快捷回复", "ns:"+replyToken+":reply"))
				}
			}
			if devToken, err := bot.putPending(telegramPendingAction{
				Kind: "menu_device", DeviceID: notification.DeviceID,
				ChatID: chatID, AdminID: config.AdminID, CreatedAt: time.Now(),
			}); err == nil {
				row = append(row, telegramButton("📱 设备面板", "nd:"+devToken+":menu"))
			}
			if len(row) > 0 {
				markup = telegramKeyboard(row)
			}
		}
	}
	return bot.sendText(ctx, config, 0, text, markup)
}

func (bot *telegramBot) notifyInboundSMS(ctx context.Context) {
	// Reading MAX(id) on the first tick would skip an SMS stored since Open.
	cursor := bot.server.store.StartupSMSMessageID()
	for ctx.Err() == nil {
		inserted := bot.server.store.SMSInserted() // before the pass, so none is missed
		config, enabled, err := bot.loadConfig(ctx)
		if err != nil {
			bot.warn("load Telegram SMS notification configuration", err)
		} else if !enabled {
			if latest, latestErr := bot.server.store.LatestSMSMessageID(ctx); latestErr == nil {
				cursor = latest
			}
		} else {
			messages, listErr := bot.server.store.ListInboundSMSAfterID(ctx, cursor, 100)
			if listErr != nil {
				bot.warn("list Telegram SMS notifications", listErr)
			} else {
				for _, message := range messages {
					if !smsMessageReadyToNotify(message) {
						// Empty decoded messages and multipart messages still waiting
						// for segments are not user-notifiable. Advance the cursor;
						// a completed multipart row re-enters with a fresh id.
						cursor = message.ID
						continue
					}
					if sendErr := bot.sendSMSNotification(ctx, config, message); sendErr != nil {
						bot.warn("send Telegram SMS notification", sendErr)
						break
					}
					if bot.server.logger != nil {
						bot.server.logger.Debug("SMS notification sent",
							"category", "sms", "channel", "telegram", "sms_id", message.ID)
					}
					cursor = message.ID
				}
			}
		}
		if !waitSMSInserted(ctx, telegramNotificationPeriod, inserted) {
			return
		}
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

func (bot *telegramBot) authorized(config telegramRuntimeConfig, chatID, userID int64) bool {
	return config.AdminID > 0 && userID == config.AdminID && strconv.FormatInt(chatID, 10) == config.ChatID
}

func (bot *telegramBot) loadConfig(ctx context.Context) (telegramRuntimeConfig, bool, error) {
	return bot.loadConfigWithCache(ctx, false)
}

func (bot *telegramBot) loadConfigFresh(ctx context.Context) (telegramRuntimeConfig, bool, error) {
	return bot.loadConfigWithCache(ctx, true)
}

func (bot *telegramBot) loadConfigWithCache(ctx context.Context, bypassCache bool) (telegramRuntimeConfig, bool, error) {
	if !bypassCache {
		bot.configMu.Lock()
		if !bot.cachedAt.IsZero() && time.Since(bot.cachedAt) < telegramConfigCacheTTL {
			cfg, enabled := bot.cachedConfig, bot.cachedEnabled
			bot.configMu.Unlock()
			return cfg, enabled, nil
		}
		bot.configMu.Unlock()
	}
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
	baseClient, err := bot.httpClient(ctx, config.Proxy)
	if err != nil {
		return err
	}
	uploadClient := &http.Client{
		Transport:     baseClient.Transport,
		Timeout:       35 * time.Second,
		CheckRedirect: baseClient.CheckRedirect,
	}
	requestContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, base.String(), &buffer)
	if err != nil {
		return redactTelegramError(err, config.Token)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("User-Agent", "vocat-telegram-bot/2")
	response, err := uploadClient.Do(request)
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
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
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

func (bot *telegramBot) sendMenuPayload(ctx context.Context, config telegramRuntimeConfig, chatID int64, text, parseMode string, replyMarkup any) error {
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
	if err == nil || bot.server.logger == nil {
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

func formatTelegramVoWiFiState(state vowifi.State) string {
	lines := []string{
		fmt.Sprintf("状态：%s", firstNonEmpty(string(state.Phase), "idle")),
		fmt.Sprintf("SIM=%t Access=%t Tunnel=%t IMS=%t SMS=%t", state.SIMReady, state.AccessReady, state.TunnelReady, state.IMSReady, state.SMSReady),
	}
	if state.LastReason != "" {
		lines = append(lines, "原因："+state.LastReason)
	}
	if state.LastError != "" {
		lines = append(lines, "错误："+state.LastError)
	}
	return strings.Join(lines, "\n")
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
