package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/vowifi"
)

// Help text stays concise and focused on the core Telegram bot workflow.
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
		"常用命令：/menu · /sms · /esim · /status · /cancel",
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

// Slash-command compatibility handlers for /at and /ussd (kept off the menu UI).

func (bot *telegramBot) handleATCommand(ctx context.Context, config telegramRuntimeConfig, chatID, adminID int64, deviceID, command string) {
	result, err := bot.executeATCommand(ctx, deviceID, command)
	outcome := "success"
	if err != nil {
		outcome = "failure"
		bot.sendText(ctx, config, chatID, "❌ AT 指令执行失败："+err.Error(), bot.homeKeyboard())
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
		bot.sendText(ctx, config, chatID, "❌ USSD 指令执行失败："+err.Error(), bot.homeKeyboard())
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
		bot.sendText(ctx, config, chatID, "❌ USSD 回复失败："+err.Error(), bot.homeKeyboard())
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
		bot.sendText(ctx, config, chatID, "❌ 取消 USSD 会话失败："+err.Error(), bot.homeKeyboard())
	} else {
		bot.clearUSSDInput(chatID, adminID, sessionID)
		bot.sendText(ctx, config, chatID, "✅ USSD 会话已取消。", bot.homeKeyboard())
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
