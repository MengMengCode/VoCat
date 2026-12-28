package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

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
	filter := store.SMSFilter{}
	if deviceID != "" {
		filter = bot.server.smsStoreFilter(ctx, deviceID, "")
	}
	filter.Limit = telegramSMSPageSize + 1
	filter.Offset = page * telegramSMSPageSize
	pageItems, err := bot.server.store.ListSMSMessages(ctx, filter)
	if err == nil && len(pageItems) == 0 && page > 0 {
		page, filter.Offset = 0, 0
		pageItems, err = bot.server.store.ListSMSMessages(ctx, filter)
	}
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取短信失败："+err.Error(), bot.homeKeyboard())
		return
	}
	hasNext := len(pageItems) > telegramSMSPageSize
	if hasNext {
		pageItems = pageItems[:telegramSMSPageSize]
	}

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
		bot.beginSMSReply(ctx, config, chatID, adminID, action.NumericID)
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

// dispatchSMSNotificationCallback handles the buttons under an SMS notification,
// which name the stored SMS instead of a menu token.
func (bot *telegramBot) dispatchSMSNotificationCallback(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	rawID, operation string,
) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		bot.sendExpiredMenu(ctx, config, chatID)
		return
	}
	if operation == "reply" {
		bot.beginSMSReply(ctx, config, chatID, adminID, id)
		return
	}
	msg, err := bot.server.store.SMSMessage(ctx, id)
	if err != nil {
		bot.sendSMSLookupError(ctx, config, chatID, err)
		return
	}
	bot.sendDeviceMenu(ctx, config, chatID, adminID, bot.server.newSMSNotification(ctx, msg).DeviceID)
}

func (bot *telegramBot) sendSMSLookupError(ctx context.Context, config telegramRuntimeConfig, chatID int64, err error) {
	text := "❌ 读取短信失败：" + err.Error()
	if errors.Is(err, store.ErrNotFound) {
		text = "❌ 这条短信已被删除。"
	}
	bot.sendMenuText(ctx, config, chatID, text, bot.homeKeyboard())
}

// beginSMSReply asks for the text of a reply to a stored SMS.
func (bot *telegramBot) beginSMSReply(ctx context.Context, config telegramRuntimeConfig, chatID, adminID, messageID int64) {
	msg, err := bot.server.store.SMSMessage(ctx, messageID)
	if err != nil {
		bot.sendSMSLookupError(ctx, config, chatID, err)
		return
	}
	target, repliable := botSMSReplyTargetOf(bot.server.newSMSNotification(ctx, msg))
	if !repliable {
		bot.sendMenuText(ctx, config, chatID, "❌ 该号码不能接收短信回复。", bot.homeKeyboard())
		return
	}
	if _, _, problem := bot.server.botReplySIM(target); problem != "" {
		bot.sendMenuText(ctx, config, chatID, "❌ "+problem, bot.homeKeyboard())
		return
	}
	bot.setInput(telegramInputState{
		Kind: "sms_text", DeviceID: target.DeviceID, Argument: target.Phone, Reply: &target,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	bot.sendMenuHTML(ctx, config, chatID,
		fmt.Sprintf("↩️ %s\n\n设备：%s\n收件人：%s\n\n请直接发送回复内容：",
			tgBold("快捷回复短信"), tgEsc(bot.deviceLabel(ctx, target.DeviceID)), tgCode(target.Phone)),
		telegramKeyboard([]map[string]string{telegramButton("❌ 取消回复", "input:cancel")}))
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
	if _, repliable := botSMSReplyTargetOf(bot.server.newSMSNotification(ctx, msg)); repliable {
		if replyToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_sms_reply", NumericID: msg.ID,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			label := "↩️ 回复发件人"
			if msg.Direction != "inbound" && msg.Direction != "received" {
				label = "✉️ 再次发送"
			}
			actionRow = append(actionRow, telegramButton(label, "sms:"+replyToken+":reply"))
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

func (bot *telegramBot) executeDeleteSMS(ctx context.Context, messageID int64) (string, error) {
	msg, err := bot.server.store.SMSMessage(ctx, messageID)
	if err != nil {
		return "", err
	}
	if err := bot.server.deleteSMSMessages(ctx, []store.SMSMessage{msg}); err != nil {
		return "", err
	}
	return fmt.Sprintf("已删除短信 #%d。", messageID), nil
}
