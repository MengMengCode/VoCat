package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"vocat/internal/store"
)

const telegramCallsPageSize = 6

func telegramPushCursor(stack string, cursor int64) string {
	item := strconv.FormatInt(cursor, 10)
	if stack == "" {
		return item
	}
	return stack + "," + item
}

func telegramPopCursor(stack string) (int64, string, bool) {
	if stack == "" {
		return 0, "", false
	}
	idx := strings.LastIndexByte(stack, ',')
	var tail, rest string
	if idx < 0 {
		tail = stack
	} else {
		rest = stack[:idx]
		tail = stack[idx+1:]
	}
	val, err := strconv.ParseInt(tail, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return val, rest, true
}

func (bot *telegramBot) sendCallHistory(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
	page int,
	beforeID int64,
	prevStack string,
) {
	if page < 0 {
		page = 0
		beforeID = 0
		prevStack = ""
	}
	filter := store.IncomingCallFilter{
		DeviceID: deviceID,
		BeforeID: beforeID,
		Limit:    telegramCallsPageSize + 1,
	}
	calls, err := bot.server.store.ListFilteredIncomingCalls(ctx, filter)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取来电记录失败："+err.Error(), bot.homeKeyboard())
		return
	}
	hasNext := len(calls) > telegramCallsPageSize
	pageItems := calls
	if hasNext {
		pageItems = calls[:telegramCallsPageSize]
	}

	title := "📞 " + tgBold("历史来电记录")
	if deviceID != "" {
		title = fmt.Sprintf("📞 %s · 历史来电", tgBold(bot.deviceLabel(ctx, deviceID)))
	}
	if page > 0 {
		title += fmt.Sprintf("（第 %d 页）", page+1)
	}
	lines := []string{title}
	var rows [][]map[string]string
	if len(pageItems) == 0 {
		lines = append(lines, "\n暂无来电记录。")
	} else {
		lines = append(lines, "")
		for _, c := range pageItems {
			badge := telegramIncomingCallStatusBadge(c.Status)
			caller := firstNonEmpty(c.Caller, "未知号码")
			stamp := c.ReceivedAt.Local().Format("01-02 15:04")
			line := fmt.Sprintf("%s %s · %s", badge, tgBold(caller), tgEsc(stamp))
			if c.HasAudio && c.DurationMS > 0 {
				line += fmt.Sprintf(" · %ds", (c.DurationMS+500)/1000)
			}
			lines = append(lines, line)
			if token, tokenErr := bot.putPending(telegramPendingAction{
				Kind: "menu_call_item", DeviceID: deviceID, NumericID: c.ID, Page: page,
				Argument: strconv.FormatInt(beforeID, 10), Extra: prevStack,
				ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
			}); tokenErr == nil {
				btnLabel := fmt.Sprintf("%s %s · %s", badge, caller, stamp)
				rows = append(rows, []map[string]string{telegramButton(truncateTelegramButton(btnLabel), "cl:"+token+":view")})
			}
		}
	}

	var navRow []map[string]string
	if page > 0 {
		prevBeforeID, nextPrevStack, ok := telegramPopCursor(prevStack)
		if !ok {
			prevBeforeID = 0
			nextPrevStack = ""
		}
		if prevToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_call_page", DeviceID: deviceID, Page: page - 1,
			NumericID: prevBeforeID, Extra: nextPrevStack,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			navRow = append(navRow, telegramButton("⬅️ 上一页", "cl:"+prevToken+":page"))
		}
	}
	if hasNext && len(pageItems) > 0 {
		nextBeforeID := pageItems[len(pageItems)-1].ID
		if nextToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_call_page", DeviceID: deviceID, Page: page + 1,
			NumericID: nextBeforeID, Extra: telegramPushCursor(prevStack, beforeID),
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			navRow = append(navRow, telegramButton("➡️ 下一页", "cl:"+nextToken+":page"))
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
					telegramButton("✅ 接听来电", "call:"+devToken+":answer"),
					telegramButton("🔴 挂断通话", "call:"+devToken+":hangup"),
				},
				[]map[string]string{
					telegramButton("⬅️ 返回设备", "d:"+devToken+":menu"),
					telegramButton("🏠 主菜单", "menu:home"),
				},
			)
		}
	} else {
		rows = append(rows, []map[string]string{
			telegramButton("🔄 刷新记录", "menu:calls"),
			telegramButton("🏠 主菜单", "menu:home"),
		})
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
}

func (bot *telegramBot) dispatchCallHistoryCallback(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	action telegramPendingAction,
	operation string,
) {
	switch operation {
	case "page":
		if action.Kind != "menu_call_page" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendCallHistory(ctx, config, chatID, adminID, action.DeviceID, action.Page, action.NumericID, action.Extra)
	case "view":
		if action.Kind != "menu_call_item" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		backBeforeID, _ := strconv.ParseInt(action.Argument, 10, 64)
		bot.sendCallHistoryDetail(ctx, config, chatID, adminID, action.NumericID, action.DeviceID, action.Page, backBeforeID, action.Extra)
	case "audio":
		if action.Kind != "menu_call_item" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendCallRecordingAudio(ctx, config, chatID, action.NumericID)
	case "del":
		if action.Kind != "menu_call_item" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.askConfirmation(ctx, config, telegramPendingAction{
			Kind: "call_delete", DeviceID: action.DeviceID, NumericID: action.NumericID,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}, fmt.Sprintf("⚠️ 确认删除来电记录 #%d（含录音）？", action.NumericID))
	default:
		bot.sendExpiredMenu(ctx, config, chatID)
	}
}

func (bot *telegramBot) sendCallHistoryDetail(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	callID int64,
	backDeviceID string,
	backPage int,
	backBeforeID int64,
	backPrevStack string,
) {
	calls, err := bot.server.store.ListFilteredIncomingCalls(ctx, store.IncomingCallFilter{
		DeviceID: backDeviceID,
		BeforeID: callID + 1,
		Limit:    10,
	})
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取来电详情失败："+err.Error(), bot.homeKeyboard())
		return
	}
	var found *store.IncomingCall
	for i := range calls {
		if calls[i].ID == callID {
			found = &calls[i]
			break
		}
	}
	if found == nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 未找到该来电记录。", bot.homeKeyboard())
		return
	}
	env := "VoWiFi"
	if found.Environment == "cellular" {
		env = "基站直连"
	}
	lines := []string{
		fmt.Sprintf("📞 %s #%d", tgBold("来电详情"), found.ID),
		"设备：" + tgEsc(bot.deviceLabel(ctx, found.DeviceID)),
		"来电：" + tgCode(firstNonEmpty(found.Caller, "未知号码")),
		"时间：" + tgEsc(found.ReceivedAt.Local().Format("2006-01-02 15:04:05")),
		"通道：" + env + " · 状态：" + telegramIncomingCallStatusLabel(found.Status),
	}
	if found.DurationMS > 0 {
		lines = append(lines, fmt.Sprintf("录音时长：%d 秒", (found.DurationMS+500)/1000))
	}
	if strings.TrimSpace(found.Transcript) != "" {
		lines = append(lines, "\n📝 语音转写：\n"+tgEsc(truncateTelegramText(strings.TrimSpace(found.Transcript), 1500)))
	}

	var rows [][]map[string]string
	if itemToken, err := bot.putPending(telegramPendingAction{
		Kind: "menu_call_item", DeviceID: backDeviceID, NumericID: found.ID, Page: backPage,
		Argument: strconv.FormatInt(backBeforeID, 10), Extra: backPrevStack,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}); err == nil {
		var actionRow []map[string]string
		if found.HasAudio {
			actionRow = append(actionRow, telegramButton("🎧 发送录音", "cl:"+itemToken+":audio"))
		}
		actionRow = append(actionRow, telegramButton("🗑 删除记录", "cl:"+itemToken+":del"))
		rows = append(rows, actionRow)
	}
	if backToken, err := bot.putPending(telegramPendingAction{
		Kind: "menu_call_page", DeviceID: backDeviceID, Page: backPage,
		NumericID: backBeforeID, Extra: backPrevStack,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}); err == nil {
		rows = append(rows, []map[string]string{
			telegramButton("⬅️ 返回列表", "cl:"+backToken+":page"),
			telegramButton("🏠 主菜单", "menu:home"),
		})
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
}

func (bot *telegramBot) sendCallRecordingAudio(ctx context.Context, config telegramRuntimeConfig, chatID, callID int64) {
	audio, format, err := bot.server.store.IncomingCallAudio(ctx, callID)
	if err != nil {
		bot.sendText(ctx, config, chatID, "❌ 读取录音失败："+err.Error(), bot.homeKeyboard())
		return
	}
	if format == "" {
		format = "wav"
	}
	filename := fmt.Sprintf("vocat-call-%d.%s", callID, format)
	if err := bot.sendDocument(ctx, config, chatID, filename, audio, fmt.Sprintf("🎧 来电录音 #%d", callID)); err != nil {
		bot.sendText(ctx, config, chatID, "❌ 发送录音失败："+err.Error(), bot.homeKeyboard())
	}
}

func (bot *telegramBot) executeDeleteIncomingCall(ctx context.Context, callID int64) (string, error) {
	if err := bot.server.store.DeleteIncomingCall(ctx, callID); err != nil {
		return "", err
	}
	bot.server.stopVoiceUpload(callID)
	return fmt.Sprintf("已删除来电记录 #%d。", callID), nil
}

func telegramIncomingCallStatusBadge(status store.IncomingCallStatus) string {
	switch status {
	case store.IncomingCallRecorded:
		return "🎙"
	case store.IncomingCallRecording:
		return "🔴"
	case store.IncomingCallRejected:
		return "🚫"
	case store.IncomingCallFailed:
		return "❌"
	default:
		return "📞"
	}
}

func telegramIncomingCallStatusLabel(status store.IncomingCallStatus) string {
	switch status {
	case store.IncomingCallRecorded:
		return "🎙 已录音"
	case store.IncomingCallRecording:
		return "🔴 录音中"
	case store.IncomingCallRejected:
		return "🚫 已拒接"
	case store.IncomingCallCanceled:
		return "⚪ 对方挂断"
	case store.IncomingCallUnsupported:
		return "⚠️ 不支持录音"
	case store.IncomingCallFailed:
		return "❌ 失败"
	default:
		return "📞 已收到"
	}
}
