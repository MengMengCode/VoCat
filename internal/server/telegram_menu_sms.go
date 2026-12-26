package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/smsdecode"
	"vocat/internal/store"
)

const telegramSMSPageSize = 6

func (bot *telegramBot) sendSMSInbox(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
	page int,
) {
	if page < 0 {
		page = 0
	}
	filter := store.SMSFilter{Limit: (page+1)*telegramSMSPageSize + 1}
	if deviceID != "" {
		filter = bot.server.smsStoreFilter(ctx, deviceID, "")
		filter.Limit = (page+1)*telegramSMSPageSize + 1
	}
	messages, err := bot.server.store.ListSMSMessages(ctx, filter)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取短信失败："+err.Error(), bot.homeKeyboard())
		return
	}

	start := page * telegramSMSPageSize
	if start >= len(messages) && page > 0 {
		page = 0
		start = 0
	}
	end := start + telegramSMSPageSize
	hasNext := len(messages) > end
	if end > len(messages) {
		end = len(messages)
	}
	pageItems := messages[start:end]

	title := "💬 " + tgBold("短信中心")
	if deviceID != "" {
		title = fmt.Sprintf("💬 %s · 短信收件箱", tgBold(bot.deviceLabel(ctx, deviceID)))
	}
	if page > 0 {
		title += fmt.Sprintf("（第 %d 页）", page+1)
	}

	lines := []string{title}
	rows := make([][]map[string]string, 0, len(pageItems)+4)
	if len(pageItems) == 0 {
		lines = append(lines, "\n暂无短信记录。")
	} else {
		lines = append(lines, "")
		for _, msg := range pageItems {
			icon := "📩"
			if msg.Direction != "inbound" && msg.Direction != "received" {
				icon = "📤"
			} else if !msg.Read {
				icon = "🔵"
			}
			preview := strings.ReplaceAll(strings.TrimSpace(smsdecode.Preview(msg.Body)), "\n", " ")
			otp := smsdecode.ExtractVerificationCode(msg.Body)
			peer := firstNonEmpty(msg.Peer, "未知号码")
			stamp := msg.Timestamp.Local().Format("01-02 15:04")
			line := fmt.Sprintf("%s %s · %s", icon, tgBold(peer), tgEsc(stamp))
			if otp != "" {
				line += " · 🔑 " + tgCode(otp)
			}
			line += "\n  " + tgEsc(truncateTelegramText(preview, 44))
			lines = append(lines, line)

			if token, tokenErr := bot.putPending(telegramPendingAction{
				Kind: "menu_sms_msg", DeviceID: deviceID, NumericID: msg.ID, Page: page,
				ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
			}); tokenErr == nil {
				btnText := fmt.Sprintf("%s %s · %s", icon, peer, truncateTelegramText(preview, 18))
				rows = append(rows, []map[string]string{telegramButton(truncateTelegramButton(btnText), "sms:"+token+":view")})
			}
		}
	}

	var navRow []map[string]string
	if page > 0 {
		if prevToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_sms_page", DeviceID: deviceID, Page: page - 1,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			navRow = append(navRow, telegramButton("⬅️ 上一页", "sms:"+prevToken+":page"))
		}
	}
	if hasNext {
		if nextToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_sms_page", DeviceID: deviceID, Page: page + 1,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			navRow = append(navRow, telegramButton("➡️ 下一页", "sms:"+nextToken+":page"))
		}
	}
	if len(navRow) > 0 {
		rows = append(rows, navRow)
	}

	if deviceID != "" {
		if devToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_device", DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			rows = append(rows,
				[]map[string]string{
					telegramButton("✉️ 发送短信", "d:"+devToken+":sms_send"),
					telegramButton("🔄 刷新收件箱", "d:"+devToken+":sms"),
				},
				[]map[string]string{
					telegramButton("⬅️ 返回设备", "d:"+devToken+":menu"),
					telegramButton("🏠 主菜单", "menu:home"),
				},
			)
		}
	} else {
		sendToken, _ := bot.putPending(telegramPendingAction{
			Kind: "menu_sms_send_pick", ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		})
		actionRow := []map[string]string{telegramButton("🔄 刷新收件箱", "menu:sms")}
		if sendToken != "" {
			actionRow = append([]map[string]string{telegramButton("✉️ 发送短信", "sms:"+sendToken+":send")}, actionRow...)
		}
		rows = append(rows, actionRow, []map[string]string{telegramButton("🏠 主菜单", "menu:home")})
	}

	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
}

func (bot *telegramBot) dispatchSMSCallback(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	action telegramPendingAction,
	operation string,
) {
	switch operation {
	case "page":
		if action.Kind != "menu_sms_page" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendSMSInbox(ctx, config, chatID, adminID, action.DeviceID, action.Page)
	case "view":
		if action.Kind != "menu_sms_msg" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendSMSDetail(ctx, config, chatID, adminID, action.NumericID, action.DeviceID, action.Page)
	case "reply":
		if action.Kind != "menu_sms_reply" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		if _, _, _, err := bot.device(action.DeviceID); err != nil {
			bot.sendMenuText(ctx, config, chatID, "❌ 无法回复："+err.Error(), bot.homeKeyboard())
			return
		}
		bot.setInput(telegramInputState{
			Kind: "sms_text", DeviceID: action.DeviceID, Argument: action.Argument,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		})
		bot.sendMenuHTML(ctx, config, chatID,
			fmt.Sprintf("↩️ %s\n\n设备：%s\n收件人：%s\n\n请直接发送回复内容：",
				tgBold("快捷回复短信"), tgEsc(bot.deviceLabel(ctx, action.DeviceID)), tgCode(action.Argument)),
			telegramKeyboard([]map[string]string{telegramButton("❌ 取消回复", "input:cancel")}))
	case "del":
		if action.Kind != "menu_sms_msg" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.askConfirmation(ctx, config, telegramPendingAction{
			Kind: "sms_delete", DeviceID: action.DeviceID, NumericID: action.NumericID,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}, fmt.Sprintf("⚠️ 确认删除这条短信（#%d）？", action.NumericID))
	case "send":
		bot.sendDevicePicker(ctx, config, chatID, adminID, "sms_send")
	default:
		bot.sendExpiredMenu(ctx, config, chatID)
	}
}

func (bot *telegramBot) sendSMSDetail(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	messageID int64,
	backDeviceID string,
	backPage int,
) {
	msg, err := bot.server.store.SMSMessage(ctx, messageID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取短信详情失败："+err.Error(), bot.homeKeyboard())
		return
	}
	if !msg.Read && (msg.Direction == "inbound" || msg.Direction == "received") {
		_ = bot.server.store.MarkSMSMessagesRead(ctx, []int64{msg.ID})
	}

	dirLabel := "📩 收到短信"
	if msg.Direction != "inbound" && msg.Direction != "received" {
		dirLabel = "📤 已发短信"
	}
	body := smsdecode.Preview(msg.Body)
	otp := smsdecode.ExtractVerificationCode(msg.Body)
	lines := []string{
		tgBold(dirLabel),
		"设备：" + tgEsc(bot.deviceLabel(ctx, msg.DeviceID)),
		"号码：" + tgCode(firstNonEmpty(msg.Peer, "未知号码")),
	}
	if msg.LocalPhone != "" {
		lines = append(lines, "本机："+tgCode(msg.LocalPhone))
	}
	lines = append(lines, "时间："+tgEsc(msg.Timestamp.Local().Format("2006-01-02 15:04:05")))
	if otp != "" {
		lines = append(lines, "🔑 验证码："+tgCode(otp)+"（点击复制）")
	}
	lines = append(lines, "", tgEsc(truncateTelegramText(body, 2800)))

	var rows [][]map[string]string
	var actionRow []map[string]string
	if msg.DeviceID != "" && msg.Peer != "" {
		if replyToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_sms_reply", DeviceID: msg.DeviceID, Argument: msg.Peer,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			actionRow = append(actionRow, telegramButton("↩️ 回复发件人", "sms:"+replyToken+":reply"))
		}
	}
	if delToken, err := bot.putPending(telegramPendingAction{
		Kind: "menu_sms_msg", DeviceID: backDeviceID, NumericID: msg.ID, Page: backPage,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}); err == nil {
		actionRow = append(actionRow, telegramButton("🗑 删除短信", "sms:"+delToken+":del"))
	}
	if len(actionRow) > 0 {
		rows = append(rows, actionRow)
	}

	if backToken, err := bot.putPending(telegramPendingAction{
		Kind: "menu_sms_page", DeviceID: backDeviceID, Page: backPage,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}); err == nil {
		rows = append(rows, []map[string]string{
			telegramButton("⬅️ 返回收件箱", "sms:"+backToken+":page"),
			telegramButton("🏠 主菜单", "menu:home"),
		})
	} else {
		rows = append(rows, []map[string]string{telegramButton("🏠 主菜单", "menu:home")})
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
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
	case "cellular", "modem":
		transport = "蜂窝基站"
	}
	delivered := ""
	if ok, _ := response.Data["delivery_confirmed"].(bool); ok {
		delivered = " · 已收到送达回执"
	}
	return fmt.Sprintf("短信已发送到 %s（通道：%s%s）", action.Argument, transport, delivered), nil
}

func (bot *telegramBot) executeDeleteSMS(ctx context.Context, messageID int64) (string, error) {
	if err := bot.server.store.DeleteSMSMessage(ctx, messageID); err != nil {
		return "", err
	}
	return fmt.Sprintf("已删除短信 #%d。", messageID), nil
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
					row = append(row, telegramButton("↩️ 快捷回复", "sms:"+replyToken+":reply"))
				}
			}
			if devToken, err := bot.putPending(telegramPendingAction{
				Kind: "menu_device", DeviceID: notification.DeviceID,
				ChatID: chatID, AdminID: config.AdminID, CreatedAt: time.Now(),
			}); err == nil {
				row = append(row, telegramButton("📱 设备面板", "d:"+devToken+":menu"))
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
