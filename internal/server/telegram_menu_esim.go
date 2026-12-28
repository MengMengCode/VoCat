package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"vocat/internal/device"
)

func (bot *telegramBot) getESIMInventoryCached(ctx context.Context, physicalID string, forceRefresh bool) ([]device.EsimInventoryEntry, error) {
	bot.esimCacheMu.Lock()
	generation := bot.esimCacheGeneration
	bot.esimCacheMu.Unlock()
	if !forceRefresh {
		bot.esimCacheMu.Lock()
		if entry, ok := bot.esimCache[physicalID]; ok && time.Since(entry.fetchedAt) < telegramESIMCacheTTL {
			cached := entry.inventory
			bot.esimCacheMu.Unlock()
			return cached, nil
		}
		bot.esimCacheMu.Unlock()
	}
	readContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	inventory, err := bot.server.devices.ESIMInventory(readContext, physicalID)
	if err != nil {
		return nil, err
	}
	bot.esimCacheMu.Lock()
	if bot.esimCache == nil {
		bot.esimCache = make(map[string]telegramESIMCacheEntry)
	}
	// A change made during this read may already have made it outdated.
	if generation == bot.esimCacheGeneration {
		bot.esimCache[physicalID] = telegramESIMCacheEntry{inventory: inventory, fetchedAt: time.Now()}
	}
	bot.esimCacheMu.Unlock()
	return inventory, nil
}

func (bot *telegramBot) invalidateESIMCache(physicalID string) {
	bot.esimCacheMu.Lock()
	delete(bot.esimCache, physicalID)
	bot.esimCacheGeneration++
	bot.esimCacheMu.Unlock()
}

func (bot *telegramBot) sendESIMProfiles(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID string, forceRefresh bool) {
	if deviceID == "" {
		bot.sendMenuText(ctx, config, chatID, "用法：/esim <设备ID>", bot.homeKeyboard())
		return
	}
	stored, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取 eSIM 失败："+err.Error(), bot.homeKeyboard())
		return
	}
	if messageID, _ := ctx.Value(telegramMenuMessageContextKey{}).(int64); messageID != 0 {
		bot.esimCacheMu.Lock()
		cachedEntry, hasCached := bot.esimCache[physicalID]
		cacheFresh := !forceRefresh && hasCached && time.Since(cachedEntry.fetchedAt) < telegramESIMCacheTTL
		bot.esimCacheMu.Unlock()
		if !cacheFresh {
			_ = bot.sendMenuText(ctx, config, chatID, "⏳ 正在读取 eSIM Profile 列表…", nil)
		}
	}
	inventory, err := bot.getESIMInventoryCached(ctx, physicalID, forceRefresh)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 读取 eSIM 失败："+err.Error(), bot.homeKeyboard())
		return
	}
	devToken, _ := bot.putPending(telegramPendingAction{
		Kind: "menu_device", DeviceID: deviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})

	lines := []string{fmt.Sprintf("📲 %s · eSIM 管理", tgBold(telegramDeviceDisplayName(stored)))}
	rows := make([][]map[string]string, 0)
	profileCount := 0

	if len(inventory) == 0 {
		lines = append(lines, "\n未检测到可用的 eUICC 芯片。")
	} else {
		for index, group := range inventory {
			if len(inventory) > 1 {
				lines = append(lines, fmt.Sprintf("\n💳 eUICC #%d（…%s）", index+1, tgEsc(tailDigits(group.Info.EID, 4))))
			} else if group.Chip.HasFreeNvram {
				lines = append(lines, fmt.Sprintf("剩余空间：%.1f KB", float64(group.Chip.FreeNvramBytes)/1024))
			}
			for _, profile := range group.Info.Profiles {
				profileCount++
				icon := "⚪"
				stateText := "已停用"
				if profile.State == 1 {
					icon = "✅"
					stateText = "已启用"
				}
				name := firstNonEmpty(profile.Nickname, profile.Name, profile.ServiceProvider, "未命名 Profile")
				lines = append(lines, fmt.Sprintf("%s %s · %s（…%s）", icon, tgEsc(name), stateText, tgEsc(tailDigits(profile.ICCID, 4))))
				token, tokenErr := bot.putPending(telegramPendingAction{
					Kind:        "menu_esim_profile",
					DeviceID:    deviceID,
					TargetICCID: profile.ICCID,
					TargetAID:   group.Info.AID,
					TargetName:  name,
					Extra:       strconv.Itoa(profile.State),
					ChatID:      chatID,
					AdminID:     adminID,
					CreatedAt:   time.Now(),
				})
				if tokenErr == nil {
					label := fmt.Sprintf("%s %s · …%s", icon, name, tailDigits(profile.ICCID, 4))
					rows = append(rows, []map[string]string{telegramButton(truncateTelegramButton(label), "es:"+token+":menu")})
				}
			}
		}
		if profileCount == 0 {
			lines = append(lines, "\n当前 eUICC 尚无已安装 Profile。")
		}
	}

	if devToken != "" {
		actionRow := []map[string]string{telegramButton("📥 下载 eSIM", "d:"+devToken+":esim_dl")}
		if len(inventory) > 1 {
			// Several eUICCs: the button decides which one receives the profile.
			actionRow = nil
			for index, group := range inventory {
				token, tokenErr := bot.putPending(telegramPendingAction{
					Kind: "menu_esim_chip", DeviceID: deviceID, TargetAID: group.Info.AID,
					ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
				})
				if tokenErr == nil {
					rows = append(rows, []map[string]string{telegramButton(
						fmt.Sprintf("📥 下载到 eUICC #%d（…%s）", index+1, tailDigits(group.Info.EID, 4)), "es:"+token+":dl")})
				}
			}
		}
		rows = append(rows,
			append(actionRow, telegramButton("🔄 刷新列表", "d:"+devToken+":esim_refresh")),
			[]map[string]string{
				telegramButton("⬅️ 返回设备", "d:"+devToken+":menu"),
				telegramButton("🏠 主菜单", "menu:home"),
			},
		)
	} else {
		rows = append(rows, []map[string]string{telegramButton("🏠 主菜单", "menu:home")})
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
}

func (bot *telegramBot) dispatchESIMCallback(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	action telegramPendingAction,
	operation string,
) {
	switch operation {
	case "menu":
		if action.Kind != "menu_esim_profile" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.sendESIMProfileDetail(ctx, config, chatID, adminID, action)
	case "switch":
		if action.Kind != "menu_esim_profile" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.confirmESIMSwitch(ctx, config, chatID, adminID, action.DeviceID, action.TargetICCID, action.TargetAID, action.TargetName)
	case "disable":
		if action.Kind != "menu_esim_profile" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.confirmESIMDisable(ctx, config, chatID, adminID, action)
	case "rename":
		if action.Kind != "menu_esim_profile" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.setInput(telegramInputState{
			Kind: "esim_rename", DeviceID: action.DeviceID,
			TargetICCID: action.TargetICCID, TargetAID: action.TargetAID,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		})
		bot.sendMenuHTML(ctx, config, chatID,
			fmt.Sprintf("✏️ %s\n\n当前名称：%s\nICCID：%s\n\n请直接发送新的名称：",
				tgBold("重命名 eSIM Profile"), tgEsc(firstNonEmpty(action.TargetName, "未命名")), tgCode(action.TargetICCID)),
			telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
	case "dl":
		if action.Kind != "menu_esim_chip" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.beginESIMDownload(ctx, config, chatID, adminID, action.DeviceID, action.TargetAID)
	case "delete":
		if action.Kind != "menu_esim_profile" {
			bot.sendExpiredMenu(ctx, config, chatID)
			return
		}
		bot.confirmESIMDelete(ctx, config, chatID, adminID, action)
	default:
		bot.sendExpiredMenu(ctx, config, chatID)
	}
}

func (bot *telegramBot) sendESIMProfileDetail(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	action telegramPendingAction,
) {
	enabled := action.Extra == "1"
	stateLabel := "⚪ 已停用"
	if enabled {
		stateLabel = "✅ 已启用"
	}
	name := firstNonEmpty(action.TargetName, "未命名 Profile")
	lines := []string{
		fmt.Sprintf("📲 %s", tgBold(name)),
		"设备：" + tgEsc(bot.deviceLabel(ctx, action.DeviceID)),
		"状态：" + stateLabel,
		"ICCID：" + tgCode(action.TargetICCID),
	}
	profToken, _ := bot.putPending(telegramPendingAction{
		Kind: "menu_esim_profile", DeviceID: action.DeviceID,
		TargetICCID: action.TargetICCID, TargetAID: action.TargetAID,
		TargetName: name, Extra: action.Extra,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})
	devToken, _ := bot.putPending(telegramPendingAction{
		Kind: "menu_device", DeviceID: action.DeviceID, ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	})

	var rows [][]map[string]string
	if profToken != "" {
		if enabled {
			rows = append(rows, []map[string]string{
				telegramButton("⏸ 停用此卡", "es:"+profToken+":disable"),
				telegramButton("✏️ 重命名", "es:"+profToken+":rename"),
			})
		} else {
			rows = append(rows,
				[]map[string]string{
					telegramButton("✅ 启用切换", "es:"+profToken+":switch"),
					telegramButton("✏️ 重命名", "es:"+profToken+":rename"),
				},
				[]map[string]string{
					telegramButton("🗑 删除 Profile", "es:"+profToken+":delete"),
				},
			)
		}
	}
	if devToken != "" {
		rows = append(rows, []map[string]string{
			telegramButton("⬅️ 返回 eSIM 列表", "d:"+devToken+":esim"),
			telegramButton("🏠 主菜单", "menu:home"),
		})
	}
	bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"), telegramKeyboard(rows...))
}

func (bot *telegramBot) confirmESIMSwitch(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, iccid, targetAID, targetName string,
) {
	_, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 无法切换："+err.Error(), bot.homeKeyboard())
		return
	}
	// The profile may have been switched elsewhere since the list was cached.
	if messageID, _ := ctx.Value(telegramMenuMessageContextKey{}).(int64); messageID != 0 {
		_ = bot.sendMenuText(ctx, config, chatID, "⏳ 正在读取当前 Profile 状态…", nil)
	}
	inventory, invErr := bot.getESIMInventoryCached(ctx, physicalID, true)
	if invErr != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 无法读取 Profile："+invErr.Error(), bot.homeKeyboard())
		return
	}
	var target *device.EsimProfile
	for groupIndex := range inventory {
		for profileIndex := range inventory[groupIndex].Info.Profiles {
			profile := &inventory[groupIndex].Info.Profiles[profileIndex]
			if profile.ICCID == iccid && (targetAID == "" || strings.EqualFold(inventory[groupIndex].Info.AID, targetAID)) {
				target = profile
				targetAID = inventory[groupIndex].Info.AID
				break
			}
		}
		if target != nil {
			break
		}
	}
	if target == nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 目标 ICCID 不在该设备已安装 Profile 中。", bot.homeKeyboard())
		return
	}
	if target.State == 1 {
		bot.sendMenuText(ctx, config, chatID, "ℹ️ 目标 Profile 已经处于启用状态。", bot.homeKeyboard())
		return
	}
	if targetName == "" {
		targetName = firstNonEmpty(target.Nickname, target.Name, target.ServiceProvider, "未命名")
	}

	action := telegramPendingAction{
		Kind: "esim_switch", DeviceID: deviceID, ChatID: chatID, AdminID: adminID,
		CreatedAt: time.Now(), TargetAID: targetAID, TargetICCID: iccid, TargetName: targetName,
	}
	bot.askConfirmation(ctx, config, action,
		fmt.Sprintf("🔄 确认切换 eSIM Profile？\n\n设备：%s\n目标：%s\nICCID：%s",
			bot.deviceLabel(ctx, deviceID), targetName, iccid))
}

func (bot *telegramBot) executeESIMSwitch(ctx context.Context, action telegramPendingAction) (string, error) {
	_, _, physicalID, err := bot.device(action.DeviceID)
	if err != nil {
		return "", err
	}
	defer bot.invalidateESIMCache(physicalID)
	if _, err := bot.server.botExecuteESIMSwitch(ctx, action.DeviceID, action.TargetICCID, action.TargetAID); err != nil {
		return "", err
	}
	return fmt.Sprintf("Profile 已切换到「%s」（…%s）并校验完成。", firstNonEmpty(action.TargetName, "目标卡"), tailDigits(action.TargetICCID, 4)), nil
}

func (bot *telegramBot) confirmESIMDisable(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, action telegramPendingAction) {
	bot.askConfirmation(ctx, config, telegramPendingAction{
		Kind: "esim_disable", DeviceID: action.DeviceID, TargetICCID: action.TargetICCID,
		TargetAID: action.TargetAID, TargetName: action.TargetName,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}, fmt.Sprintf("⏸ 确认停用该 Profile？\n\n设备：%s\n名称：%s\nICCID：%s",
		bot.deviceLabel(ctx, action.DeviceID), firstNonEmpty(action.TargetName, "未命名"), action.TargetICCID))
}

func (bot *telegramBot) executeESIMDisable(ctx context.Context, action telegramPendingAction) (string, error) {
	_, _, physicalID, err := bot.device(action.DeviceID)
	if err != nil {
		return "", err
	}
	defer bot.invalidateESIMCache(physicalID)
	opCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := bot.server.devices.ESIMDisableProfile(opCtx, physicalID, action.TargetICCID, action.TargetAID); err != nil {
		return "", err
	}
	return fmt.Sprintf("已停用 Profile「%s」（…%s）。", firstNonEmpty(action.TargetName, "目标卡"), tailDigits(action.TargetICCID, 4)), nil
}

func (bot *telegramBot) confirmESIMDelete(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, action telegramPendingAction) {
	bot.askConfirmation(ctx, config, telegramPendingAction{
		Kind: "esim_delete", DeviceID: action.DeviceID, TargetICCID: action.TargetICCID,
		TargetAID: action.TargetAID, TargetName: action.TargetName,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}, fmt.Sprintf("⚠️ 高危操作：确认永久删除该 eSIM Profile？\n\n设备：%s\n名称：%s\nICCID：%s\n\n删除后无法从本机恢复！",
		bot.deviceLabel(ctx, action.DeviceID), firstNonEmpty(action.TargetName, "未命名"), action.TargetICCID))
}

func (bot *telegramBot) executeESIMDelete(ctx context.Context, action telegramPendingAction) (string, error) {
	_, _, physicalID, err := bot.device(action.DeviceID)
	if err != nil {
		return "", err
	}
	defer bot.invalidateESIMCache(physicalID)
	opCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	result, err := bot.server.devices.ESIMDeleteProfile(opCtx, physicalID, action.TargetICCID, action.TargetAID)
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("已删除 Profile「%s」（…%s）。", firstNonEmpty(action.TargetName, "目标卡"), tailDigits(action.TargetICCID, 4))
	if result != nil && result.SpaceDelta > 0 {
		msg += fmt.Sprintf("\n释放空间：%.1f KB", float64(result.SpaceDelta)/1024)
	}
	if result != nil && result.Warning != "" {
		msg += "\n提示：" + result.Warning
	}
	return msg, nil
}

func (bot *telegramBot) executeESIMRename(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, iccid, aidHex, nickname string,
) {
	_, _, physicalID, err := bot.device(deviceID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 重命名失败："+err.Error(), bot.homeKeyboard())
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = bot.server.devices.ESIMRenameProfile(opCtx, physicalID, iccid, nickname, aidHex)
	cancel()
	bot.invalidateESIMCache(physicalID)
	if err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 重命名失败："+err.Error(), bot.homeKeyboard())
		return
	}
	bot.server.recordAudit(ctx, fmt.Sprintf("telegram:%d", adminID), "telegram.esim.rename", "device", deviceID, "success", "telegram")
	bot.sendESIMProfiles(ctx, config, chatID, adminID, deviceID, true)
}

type telegramLPACode struct {
	SMDP                     string
	MatchingID               string
	ConfirmationCode         string
	ConfirmationCodeRequired bool
}

func isValidTelegramSMDP(smdp string) bool {
	smdp = strings.TrimSpace(smdp)
	if smdp == "" || !strings.Contains(smdp, ".") {
		return false
	}
	if strings.HasPrefix(smdp, ".") || strings.HasSuffix(smdp, ".") {
		return false
	}
	if strings.ContainsAny(smdp, "$/\\ \t\r\n@?") {
		return false
	}
	for i := 0; i < len(smdp); i++ {
		c := smdp[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == ':' {
			continue
		}
		return false
	}
	return true
}

func parseTelegramLPA(raw string) (telegramLPACode, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return telegramLPACode{}, false
	}
	upper := strings.ToUpper(raw)
	if strings.HasPrefix(upper, "LPA:") {
		parts := strings.Split(raw[4:], "$")
		if len(parts) < 2 || len(parts) > 5 {
			return telegramLPACode{}, false
		}
		// GSMA SGP.22 format: LPA:1$<smdp>$<matching_id>[$<oid>[$<confirm_code_required_flag>]]
		if strings.TrimSpace(parts[0]) != "1" {
			return telegramLPACode{}, false
		}
		parsed := telegramLPACode{
			SMDP: strings.TrimSpace(parts[1]),
		}
		if !isValidTelegramSMDP(parsed.SMDP) {
			return telegramLPACode{}, false
		}
		if len(parts) >= 3 {
			parsed.MatchingID = strings.TrimSpace(parts[2])
		}
		if len(parts) == 5 {
			flag := strings.TrimSpace(parts[4])
			switch flag {
			case "", "0":
				parsed.ConfirmationCodeRequired = false
			case "1":
				parsed.ConfirmationCodeRequired = true
			default:
				return telegramLPACode{}, false
			}
		}
		return parsed, true
	}
	// Reject LPA-like $-delimited strings missing the LPA: prefix (e.g. "1$smdp$ABC").
	if strings.Contains(raw, "$") {
		return telegramLPACode{}, false
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 || len(fields) > 3 || !isValidTelegramSMDP(fields[0]) {
		return telegramLPACode{}, false
	}
	parsed := telegramLPACode{SMDP: fields[0]}
	if len(fields) >= 2 {
		parsed.MatchingID = fields[1]
	}
	if len(fields) >= 3 {
		parsed.ConfirmationCode = fields[2]
	}
	return parsed, true
}

// beginESIMDownload asks for the activation code. aidHex selects the eUICC and is
// empty when the device has only one.
func (bot *telegramBot) beginESIMDownload(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, aidHex string) {
	if _, _, _, err := bot.device(deviceID); err != nil {
		bot.sendMenuText(ctx, config, chatID, "❌ 设备不可用："+err.Error(), bot.homeKeyboard())
		return
	}
	bot.setInput(telegramInputState{
		Kind: "esim_download", DeviceID: deviceID, TargetAID: aidHex, ChatID: chatID, AdminID: adminID,
	})
	bot.sendMenuText(ctx, config, chatID,
		"📥 请发送 eSIM 激活码：\n支持标准 LPA 字符串（如 LPA:1$smdp.example.com$MATCHING-ID），或直接发送「SM-DP+ 地址 空格 匹配码」。\n\n设备："+bot.deviceLabel(ctx, deviceID),
		telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
}

func (bot *telegramBot) confirmESIMDownload(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, aidHex, rawInput string,
) {
	parsed, ok := parseTelegramLPA(rawInput)
	if !ok {
		bot.sendMenuText(ctx, config, chatID, "❌ 激活码格式无法识别。\n请发送标准 LPA 字符串（LPA:1$SMDP$MATCHING_ID）或「SM-DP+ 地址 空格 匹配码」。", bot.homeKeyboard())
		return
	}
	if parsed.ConfirmationCodeRequired && parsed.ConfirmationCode == "" {
		bot.setInput(telegramInputState{
			Kind: "esim_confirm_code", DeviceID: deviceID, Argument: parsed.SMDP, Text: parsed.MatchingID, TargetAID: aidHex,
			ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
		})
		lines := []string{
			"🔐 " + tgBold("该 eSIM 激活码需要确认码"),
			"",
			"SM-DP+：" + tgCode(parsed.SMDP),
		}
		if parsed.MatchingID != "" {
			lines = append(lines, "匹配码："+tgCode(parsed.MatchingID))
		}
		lines = append(lines, "", "请直接发送确认码（Confirmation Code）：")
		bot.sendMenuHTML(ctx, config, chatID, strings.Join(lines, "\n"),
			telegramKeyboard([]map[string]string{telegramButton("❌ 取消输入", "input:cancel")}))
		return
	}
	bot.askESIMDownloadConfirmation(ctx, config, chatID, adminID, deviceID, aidHex, parsed.SMDP, parsed.MatchingID, parsed.ConfirmationCode)
}

func (bot *telegramBot) askESIMDownloadConfirmation(
	ctx context.Context,
	config telegramRuntimeConfig,
	chatID, adminID int64,
	deviceID, aidHex, smdp, matchingID, confirmCode string,
) {
	summary := fmt.Sprintf("📥 确认下载并写入 eSIM Profile？\n\n设备：%s\nSM-DP+：%s", bot.deviceLabel(ctx, deviceID), smdp)
	if matchingID != "" {
		summary += "\n匹配码：" + matchingID
	}
	if confirmCode != "" {
		summary += "\n确认码：已提供"
	}
	bot.askConfirmation(ctx, config, telegramPendingAction{
		Kind: "esim_download", DeviceID: deviceID, Argument: smdp, Text: matchingID, Extra: confirmCode, TargetAID: aidHex,
		ChatID: chatID, AdminID: adminID, CreatedAt: time.Now(),
	}, summary)
}

func (bot *telegramBot) executeESIMDownload(ctx context.Context, action telegramPendingAction) (string, error) {
	_, _, physicalID, err := bot.device(action.DeviceID)
	if err != nil {
		return "", err
	}
	defer bot.invalidateESIMCache(physicalID)
	opCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	params := device.EsimDownloadParams{
		SMDP:             action.Argument,
		MatchingID:       action.Text,
		ConfirmationCode: action.Extra,
		AIDHex:           action.TargetAID,
	}
	result, err := bot.server.devices.ESIMDownloadProfile(opCtx, physicalID, params, nil)
	if err != nil {
		return "", err
	}
	msg := "eSIM Profile 下载写入完成！"
	if result != nil && result.SpaceDelta > 0 {
		msg += fmt.Sprintf("\n占用空间：%.1f KB", float64(result.SpaceDelta)/1024)
	}
	if result != nil && result.Warning != "" {
		msg += "\n提示：" + result.Warning
	}
	return msg, nil
}
