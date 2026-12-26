package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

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

	text := fmt.Sprintf("🐱 %s\n\n%s", tgBold("VoCat 控制中心"), tgEsc(summary))
	bot.sendMenuHTML(ctx, config, chatID, text,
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
		icon := "⚫"
		badge := "离线"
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
		name := firstNonEmpty(stored.Name, stored.ID)
		label := fmt.Sprintf("%s %s · %s", icon, name, badge)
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
	case "sms", "sms_send":
		return "发送短信"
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

	name := firstNonEmpty(stored.Name, deviceID)
	lines := []string{fmt.Sprintf("📡 %s", tgBold(name))}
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

	rows := [][]map[string]string{
		{
			telegramButton("💬 短信收发", "d:"+token+":sms"),
			telegramButton("📲 eSIM 管理", "d:"+token+":esim"),
		},
		{
			telegramButton("📞 来电记录", "d:"+token+":call"),
			telegramButton("🔄 刷新状态", "d:"+token+":refresh"),
		},
		{
			telegramButton("⬅️ 设备列表", "menu:devices"),
			telegramButton("🏠 主菜单", "menu:home"),
		},
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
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
	case "sms":
		bot.sendSMSInbox(ctx, config, chatID, adminID, deviceID, 0)
	case "sms_send":
		bot.beginInput(ctx, config, chatID, adminID, deviceID, "sms_phone", "📱 请输入收件人号码：")
	case "call":
		bot.sendCallHistory(ctx, config, chatID, adminID, deviceID, 0)
	case "answer", "hangup", "calls":
		action := map[string]string{"answer": "answer", "hangup": "hangup", "calls": "status"}[operation]
		bot.executeSimpleCallAction(ctx, config, chatID, adminID, deviceID, action)
	default:
		bot.sendDeviceMenu(ctx, config, chatID, adminID, deviceID)
	}
}

// sendDeviceStatus renders a clean, concise status overview without dumping
// raw IMEI/ICCID/IMSI/firmware/RSRP noise.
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
		name := firstNonEmpty(stored.Name, stored.ID)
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
	keyboard := telegramKeyboard(
		[]map[string]string{
			telegramButton("🔄 刷新总览", "menu:status"),
			telegramButton("📱 设备列表", "menu:devices"),
		},
		[]map[string]string{
			telegramButton("🏠 主菜单", "menu:home"),
		},
	)
	bot.sendMenuHTML(ctx, config, chatID, header+"\n\n"+strings.Join(blocks, "\n\n"), keyboard)
}

func (bot *telegramBot) handleDeviceRefresh(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID string,
) {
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
