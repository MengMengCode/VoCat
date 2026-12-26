package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/modem"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

const telegramCallsPageSize = 6

func (bot *telegramBot) dispatchCallAction(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, operation string) {
	switch operation {
	case "answer", "hangup", "status":
		bot.executeSimpleCallAction(ctx, config, chatID, adminID, deviceID, operation)
	default:
		bot.sendCallHistory(ctx, config, chatID, adminID, deviceID, 0)
	}
}

func (bot *telegramBot) sendCallHistory(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
	page int,
) {
	if page < 0 {
		page = 0
	}
	filter := store.IncomingCallFilter{
		DeviceID: deviceID,
		Limit:    (page+1)*telegramCallsPageSize + 1,
	}
	calls, err := bot.server.store.ListFilteredIncomingCalls(ctx, filter)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取来电记录失败："+err.Error(), bot.homeKeyboard())
		return
	}
	start := page * telegramCallsPageSize
	if start >= len(calls) && page > 0 {
		page = 0
		start = 0
	}
	end := start + telegramCallsPageSize
	hasNext := len(calls) > end
	if end > len(calls) {
		end = len(calls)
	}
	pageItems := calls[start:end]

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
				ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
			}); tokenErr == nil {
				btnLabel := fmt.Sprintf("%s %s · %s", badge, caller, stamp)
				rows = append(rows, []map[string]string{telegramButton(truncateTelegramButton(btnLabel), "cl:"+token+":view")})
			}
		}
	}

	var navRow []map[string]string
	if page > 0 {
		if prevToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_call_page", DeviceID: deviceID, Page: page - 1,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		}); err == nil {
			navRow = append(navRow, telegramButton("⬅️ 上一页", "cl:"+prevToken+":page"))
		}
	}
	if hasNext {
		if nextToken, err := bot.putPending(telegramPendingAction{
			Kind: "menu_call_page", DeviceID: deviceID, Page: page + 1,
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
		bot.sendCallHistory(ctx, config, chatID, adminID, action.DeviceID, action.Page)
	case "view":
		if action.Kind != "menu_call_item" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendCallHistoryDetail(ctx, config, chatID, adminID, action.NumericID, action.DeviceID, action.Page)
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
) {
	calls, err := bot.server.store.ListFilteredIncomingCalls(ctx, store.IncomingCallFilter{DeviceID: backDeviceID, Limit: 200})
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

func (bot *telegramBot) executeSimpleCallAction(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, action string) {
	if deviceID == "" {
		bot.sendMenuText(ctx, config, chatID, fmt.Sprintf("用法：/%s <设备ID>", map[string]string{"status": "calls", "answer": "answer", "hangup": "hangup"}[action]), bot.homeKeyboard())
		return
	}
	stored, entry, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 通话操作失败："+err.Error(), bot.homeKeyboard())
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
	token, _ := bot.putPending(telegramPendingAction{
		Kind: "menu_device", DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	kb := bot.homeKeyboard()
	if token != "" {
		kb = telegramKeyboard(
			[]map[string]string{
				telegramButton("⬅️ 来电记录", "d:"+token+":call"),
				telegramButton("🏠 主菜单", "menu:home"),
			},
		)
	}
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendMenuText(ctx, config, chatID, "❌ 通话操作失败："+err.Error(), kb)
	} else {
		bot.sendMenuText(ctx, config, chatID, result, kb)
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.call."+action, "device", deviceID, outcome, firstNonEmpty(transport, "unknown"))
}

func (bot *telegramBot) telegramCallTransport(stored store.Device, entry device.Device) (string, VoWiFiCallController, error) {
	if stored.VoWiFiEnabled {
		if bot.server.vowifi == nil {
			return "", nil, errors.New("设备处于 VoWiFi 模式，但 VoWiFi 运行时不可用")
		}
		state, err := bot.server.vowifi.State(stored.ID)
		if err != nil {
			return "", nil, fmt.Errorf("读取 VoWiFi 通话状态失败: %w", err)
		}
		if !state.IMSReady {
			detail := firstNonEmpty(state.LastError, state.LastReason, "IMS 尚未注册")
			return "", nil, fmt.Errorf("设备处于 VoWiFi 模式，但 IMS 未就绪（%s）：%s", firstNonEmpty(string(state.Phase), "idle"), detail)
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
		return "振铃中"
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
		return fmt.Sprintf("📞 已通过 VoWiFi 接听 %s。", firstNonEmpty(call.Number, "未知号码")), nil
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
		return fmt.Sprintf("🔴 已通过 VoWiFi 挂断 %d 路通话。", count), nil
	default:
		return "", errors.New("未知通话操作")
	}
}

func formatTelegramIMSCalls(calls []vowifi.Call) string {
	if len(calls) == 0 {
		return "📞 VoWiFi：当前没有活动通话。"
	}
	lines := []string{"📞 VoWiFi 当前通话："}
	for _, call := range calls {
		direction := map[bool]string{true: "来电", false: "去电"}[call.Direction == "incoming"]
		lines = append(lines, fmt.Sprintf("• %s · %s · %s%s", firstNonEmpty(call.Number, "未知号码"), direction, telegramIMSStateLabel(call.State), telegramSIPDiagnostic(call)))
	}
	return strings.Join(lines, "\n")
}

func (bot *telegramBot) executeSimpleCellularCallAction(ctx context.Context, physicalID, action string) (string, error) {
	switch action {
	case "status":
		calls, err := bot.telegramCellularCalls(ctx, physicalID)
		if err != nil {
			if final, ok := telegramCallFinalError(err); ok && final == "NO CARRIER" {
				return "📞 基站直连：当前没有活动通话。", nil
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
			return "🔴 已挂断蜂窝通话。", nil
		}
	default:
		return "", errors.New("未知通话操作")
	}
}

func formatTelegramCellularCalls(calls []map[string]any) string {
	if len(calls) == 0 {
		return "📞 基站直连：当前没有活动通话。"
	}
	lines := []string{"📞 基站直连通话："}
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
