package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"vocat/internal/device"
	"vocat/internal/store"
	"vocat/internal/vowifi"
)

// QQ 机器人远程控制：开启“允许远程控制”后，VoCat 常驻连接开放平台的 WebSocket
// 网关（出站连接，无需公网地址），接收已绑定用户的私聊消息并执行命令。
// 只接受 target_openid 本人的消息，其他人的消息直接忽略；设备范围沿用通知的 device_ids。
// 普通机器人没有按钮，所有交互都是文本命令，风险操作需要回复确认码。
const (
	qqBotControlConfirmTTL = telegramConfirmationTTL
	qqBotControlInputTTL   = telegramInputTTL
	// 单条用户消息最多被动回复 5 次。
	qqBotControlMaxReplies = 5
	qqBotControlQueueSize  = 16
	qqBotSMSReplyTTL       = 24 * time.Hour
	qqBotSMSReplyCapacity  = 200
)

var (
	qqBotControlPollInterval = 5 * time.Second
	qqBotControlMaxBackoff   = 5 * time.Minute
)

const qqBotControlHelp = `VoCat 远程控制命令：
/status [设备] 设备状态
/esim [设备] 查看 eSIM Profile
/switch [设备] <序号|ICCID> 切换 Profile
/sms [设备] <号码> <内容> 发送短信
#编号 <内容> 回复收到的短信（/r <内容> 回复最近一条）
/calls [设备] 查看通话
/answer [设备] 接听来电
/hangup [设备] 挂断通话
/at [设备] <指令> 执行 AT 指令
/ussd [设备] <代码> 发起 USSD；/ussd_reply <内容> 回复；/ussd_cancel 取消
/wfc [设备] [status|on|off|reconnect] VoWiFi
确认 <确认码> 执行待确认的操作；取消 放弃
只有一台设备时可以省略设备 ID。`

// qqBotControlConfig 是远程控制使用的已保存配置。
type qqBotControlConfig struct {
	raw       map[string]any
	AppID     string
	Secret    string
	OpenID    string
	DeviceIDs []string
}

// connectionKey 标识一条网关连接：凭据、接收方或代理变化时需要重连。
func (config qqBotControlConfig) connectionKey() string {
	return strings.Join([]string{config.AppID, config.Secret, config.OpenID, configString(config.raw, "proxy")}, "\x00")
}

// qqBotControlEnabled 报告配置是否开启了远程控制。
func qqBotControlEnabled(config map[string]any) bool {
	enabled, _ := config["control_enabled"].(bool)
	return enabled
}

// loadQQBotControlConfig 读取 QQ 机器人配置；通道未启用、未开启远程控制或尚未绑定接收方时 ok 为 false。
func (s *Server) loadQQBotControlConfig(ctx context.Context) (qqBotControlConfig, bool, error) {
	setting, err := s.store.NotificationSetting(ctx, "qqbot")
	if errors.Is(err, store.ErrNotFound) {
		return qqBotControlConfig{}, false, nil
	}
	if err != nil {
		return qqBotControlConfig{}, false, err
	}
	if !setting.Enabled {
		return qqBotControlConfig{}, false, nil
	}
	var raw map[string]any
	if err := json.Unmarshal(setting.Config, &raw); err != nil {
		return qqBotControlConfig{}, false, fmt.Errorf("decode QQ bot config: %w", err)
	}
	if !qqBotControlEnabled(raw) || validateQQBotNotificationConfig(raw) != nil {
		return qqBotControlConfig{}, false, nil
	}
	return qqBotControlConfig{
		raw:       raw,
		AppID:     strings.TrimSpace(configString(raw, "app_id")),
		Secret:    strings.TrimSpace(configString(raw, "app_secret")),
		OpenID:    strings.TrimSpace(configString(raw, "target_openid")),
		DeviceIDs: configStrings(raw, "device_ids"),
	}, true, nil
}

// qqBotBindActive 报告是否有进行中的绑定；绑定期间暂停远程控制，避免同一机器人建立两条网关连接。
func (s *Server) qqBotBindActive() bool {
	s.qqBotBindMu.Lock()
	defer s.qqBotBindMu.Unlock()
	return s.qqBotBind != nil && !s.qqBotBind.finished()
}

// StartQQBotControl 启动远程控制的后台协程。它随 ctx 结束，也会被 StopQQBotBinding 取消并等待。
func (s *Server) StartQQBotControl(ctx context.Context) {
	runCtx, cancel := context.WithCancel(s.qqBotWorkContext())
	stop := context.AfterFunc(ctx, cancel)
	controller := newQQBotController(s)
	s.startQQBotWork(func() {
		defer stop()
		defer cancel()
		controller.run(runCtx)
	})
}

// qqBotIncoming 是一条单聊消息事件。
type qqBotIncoming struct {
	ID      string
	OpenID  string
	Content string
	env     qqBotBindEnv
}

// parseQQBotIncoming 解析 C2C_MESSAGE_CREATE 事件。
func parseQQBotIncoming(raw json.RawMessage) (qqBotIncoming, bool) {
	var event struct {
		ID      string `json:"id"`
		Content string `json:"content"`
		Author  struct {
			UserOpenID string `json:"user_openid"`
		} `json:"author"`
	}
	if json.Unmarshal(raw, &event) != nil || strings.TrimSpace(event.ID) == "" ||
		!qqBotOpenIDPattern.MatchString(event.Author.UserOpenID) {
		return qqBotIncoming{}, false
	}
	return qqBotIncoming{ID: event.ID, OpenID: event.Author.UserOpenID, Content: event.Content}, true
}

// qqBotPendingAction 是等待用户回复确认码的操作。
type qqBotPendingAction struct {
	Code      string
	Kind      string // esim_switch、sms、at、vowifi
	DeviceID  string
	Phone     string
	Text      string
	ICCID     string
	AID       string
	CreatedAt time.Time
}

// qqBotInputState 记录分步输入：下一条普通消息作为该步骤的内容。
type qqBotInputState struct {
	Kind      string // sms_phone、sms_text、at、ussd、ussd_reply
	DeviceID  string
	Phone     string
	SessionID string
	CreatedAt time.Time
}

type qqBotProfileRef struct {
	ICCID   string
	AID     string
	Name    string
	Enabled bool
}

// qqBotController 处理远程控制的连接和命令。只有一个授权用户，因此待确认操作和分步输入各保存一份。
type qqBotController struct {
	server *Server
	now    func() time.Time
	queue  chan qqBotIncoming

	mu       sync.Mutex
	pending  *qqBotPendingAction
	input    *qqBotInputState
	profiles map[string][]qqBotProfileRef
}

func newQQBotController(s *Server) *qqBotController {
	return &qqBotController{
		server:   s,
		now:      time.Now,
		queue:    make(chan qqBotIncoming, qqBotControlQueueSize),
		profiles: map[string][]qqBotProfileRef{},
	}
}

func (c *qqBotController) warn(message string, args ...any) {
	if c.server.logger != nil {
		c.server.logger.Warn(message, args...)
	}
}

func (c *qqBotController) info(message string, args ...any) {
	if c.server.logger != nil {
		c.server.logger.Info(message, args...)
	}
}

// run 保持网关连接：配置满足条件时连接，断开后按指数退避重连；配置变化或绑定开始时断开。
// 命令在独立协程中按顺序执行，长时间操作不阻塞网关读取。
func (c *qqBotController) run(ctx context.Context) {
	var worker sync.WaitGroup
	worker.Go(func() {
		for message := range c.queue {
			c.handle(ctx, message)
		}
	})
	defer worker.Wait()
	defer close(c.queue)

	var resume qqBotGatewayResume
	resumeKey := ""
	failures := 0
	var delay time.Duration
	for {
		if !c.wait(ctx, delay, resumeKey) {
			return
		}
		delay = qqBotControlPollInterval
		config, ok, err := c.server.loadQQBotControlConfig(ctx)
		if err != nil {
			c.warn("load QQ bot control configuration", "error", err)
			continue
		}
		if !ok || c.server.qqBotBindActive() {
			resume, resumeKey, failures = qqBotGatewayResume{}, "", 0
			continue
		}
		if key := config.connectionKey(); key != resumeKey {
			resume, resumeKey, failures = qqBotGatewayResume{}, key, 0
		}
		env, err := qqBotBindEnvironment(ctx, config.raw)
		if err != nil {
			c.warn("QQ bot control connection failed", "error", redactQQBotError(err, config.raw))
			failures++
			delay = qqBotControlBackoff(qqBotControlPollInterval, failures)
			continue
		}
		connected, changed, err := c.session(ctx, env, config, &resume)
		if ctx.Err() != nil {
			return
		}
		if changed {
			delay = 0
			continue
		}
		if connected {
			failures = 0
		}
		failures++
		delay = qqBotControlBackoff(env.retryDelay, failures)
		if errors.Is(err, errProviderRejected) {
			delay = qqBotControlMaxBackoff
		}
		if err != nil {
			c.warn("QQ bot control gateway disconnected", "error", redactQQBotError(err, config.raw), "retry_in", delay)
		}
	}
}

// qqBotControlBackoff 返回第 failures 次失败后的等待时间：从 base 开始翻倍，不超过上限。
func qqBotControlBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	delay := base
	for range max(failures-1, 0) {
		delay *= 2
		if delay >= qqBotControlMaxBackoff {
			return qqBotControlMaxBackoff
		}
	}
	return min(delay, qqBotControlMaxBackoff)
}

// wait 等待 delay；期间配置变化（连接条件或凭据改变）时提前返回。ctx 结束时返回 false。
func (c *qqBotController) wait(ctx context.Context, delay time.Duration, key string) bool {
	deadline := c.now().Add(delay)
	for {
		remaining := deadline.Sub(c.now())
		if remaining <= 0 {
			return ctx.Err() == nil
		}
		timer := time.NewTimer(min(remaining, qqBotControlPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if key == "" {
			continue
		}
		config, ok, err := c.server.loadQQBotControlConfig(ctx)
		if err == nil && (!ok || config.connectionKey() != key) {
			return ctx.Err() == nil
		}
	}
}

// session 建立一次网关会话。connected 表示会话曾经就绪；changed 表示因配置变化或绑定开始而主动断开。
func (c *qqBotController) session(
	ctx context.Context,
	env qqBotBindEnv,
	config qqBotControlConfig,
	resume *qqBotGatewayResume,
) (connected, changed bool, err error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stopped atomic.Bool
	// 监视协程必须在 session 返回前退出，避免它比会话活得更久。
	var watcher sync.WaitGroup
	defer watcher.Wait()
	defer cancel()
	interval := qqBotControlPollInterval
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
			}
			current, ok, err := c.server.loadQQBotControlConfig(sessionCtx)
			if err != nil {
				continue
			}
			if !ok || current.connectionKey() != config.connectionKey() || c.server.qqBotBindActive() {
				stopped.Store(true)
				cancel()
				return
			}
		}
	}()
	err = runQQBotGateway(sessionCtx, env, config.AppID, config.Secret, resume, qqBotGatewayHandlers{
		ready: func() {
			if !connected {
				c.info("QQ bot remote control connected")
			}
			connected = true
		},
		dispatch: func(kind string, data json.RawMessage) bool {
			if kind != "C2C_MESSAGE_CREATE" {
				return false
			}
			message, ok := parseQQBotIncoming(data)
			if !ok {
				return false
			}
			message.env = env
			select {
			case c.queue <- message:
			default:
				c.warn("QQ bot control queue is full; message dropped")
			}
			return false
		},
	})
	return connected, stopped.Load(), err
}

// qqBotReplier 按顺序被动回复一条用户消息，msg_seq 依次递增。
type qqBotReplier struct {
	controller *qqBotController
	ctx        context.Context
	config     qqBotControlConfig
	message    qqBotIncoming
	sequence   int
}

func (reply *qqBotReplier) send(text string) {
	for _, chunk := range splitQQBotContent(text, qqBotControlMaxReplies) {
		if reply.sequence >= qqBotControlMaxReplies {
			return
		}
		reply.sequence++
		err := replyQQBotMessage(reply.ctx, reply.message.env, reply.config.AppID, reply.config.Secret,
			reply.message.OpenID, reply.message.ID, reply.sequence, chunk)
		if err != nil {
			reply.controller.warn("QQ bot control reply failed", "error", redactQQBotError(err, reply.config.raw))
			return
		}
	}
}

// handle 校验发送者后执行一条消息中的命令。
func (c *qqBotController) handle(ctx context.Context, message qqBotIncoming) {
	if ctx.Err() != nil {
		return
	}
	config, ok, err := c.server.loadQQBotControlConfig(ctx)
	if err != nil {
		c.warn("load QQ bot control configuration", "error", err)
		return
	}
	// 只接受已绑定接收方本人的消息，其他人的消息不回复。
	if !ok || message.OpenID != config.OpenID {
		return
	}
	reply := &qqBotReplier{controller: c, ctx: ctx, config: config, message: message}
	c.execute(ctx, config, strings.TrimSpace(message.Content), reply.send)
}

// qqBotActor 是审计日志中的操作者：只保留 openid 末尾几位。
func qqBotActor(openID string) string {
	runes := []rune(strings.TrimSpace(openID))
	if len(runes) > 6 {
		runes = runes[len(runes)-6:]
	}
	return "qqbot:" + string(runes)
}

func (c *qqBotController) audit(ctx context.Context, config qqBotControlConfig, action, entityType, entityID string, err error) {
	outcome := "success"
	if err != nil {
		outcome = "failure"
	}
	c.server.recordAudit(ctx, qqBotActor(config.OpenID), "qqbot."+action, entityType, entityID, outcome, "qqbot")
}

// cutQQBotToken 取出第一个以空白分隔的词，其余部分保留原有空白（去掉首尾）。
func cutQQBotToken(text string) (string, string) {
	text = strings.TrimSpace(text)
	index := strings.IndexFunc(text, unicode.IsSpace)
	if index < 0 {
		return text, ""
	}
	return text[:index], strings.TrimSpace(text[index:])
}

// execute 解析并执行一条命令；send 用于回复。
func (c *qqBotController) execute(ctx context.Context, config qqBotControlConfig, text string, send func(string)) {
	if text == "" {
		return
	}
	word, rest := cutQQBotToken(text)
	lower := strings.ToLower(word)
	switch lower {
	case "确认", "/confirm":
		c.confirm(ctx, config, rest, send)
		return
	case "取消", "/cancel":
		c.cancel(send)
		return
	}
	if strings.HasPrefix(word, "#") {
		c.clearInput()
		c.replyToSMS(ctx, config, strings.TrimPrefix(word, "#"), rest, true, send)
		return
	}
	if !strings.HasPrefix(word, "/") {
		if c.continueInput(ctx, config, text, send) {
			return
		}
		switch lower {
		case "帮助", "菜单", "help", "menu":
			send(qqBotControlHelp)
		default:
			send("发送 /help 查看可用命令。")
		}
		return
	}
	// 新命令开始时放弃尚未完成的分步输入（进行中的 USSD 会话除外，可用 /ussd_reply 继续）。
	command := strings.TrimPrefix(lower, "/")
	if command != "ussd_reply" && command != "ussd_cancel" {
		c.clearInput()
	}
	switch command {
	case "help", "menu", "start":
		send(qqBotControlHelp)
	case "status", "devices":
		c.status(ctx, config, rest, send)
	case "esim":
		c.listESIM(ctx, config, rest, send)
	case "switch":
		c.proposeESIMSwitch(ctx, config, rest, send)
	case "sms":
		c.startSMS(ctx, config, rest, send)
	case "r", "reply":
		tag, content := cutQQBotToken(rest)
		if _, err := strconv.Atoi(strings.TrimPrefix(tag, "#")); err == nil {
			c.replyToSMS(ctx, config, strings.TrimPrefix(tag, "#"), content, true, send)
		} else {
			c.replyToSMS(ctx, config, "", rest, false, send)
		}
	case "calls":
		c.callAction(ctx, config, rest, "status", send)
	case "answer":
		c.callAction(ctx, config, rest, "answer", send)
	case "hangup":
		c.callAction(ctx, config, rest, "hangup", send)
	case "at":
		c.startAT(ctx, config, rest, send)
	case "ussd":
		c.startUSSD(ctx, config, rest, send)
	case "ussd_reply":
		c.replyUSSD(ctx, config, rest, send)
	case "ussd_cancel":
		c.cancelUSSD(ctx, config, send)
	case "wfc", "vowifi":
		c.vowifi(ctx, config, rest, send)
	case "call", "dial":
		send(telegramVoiceReceiveOnly)
	default:
		send("未知命令。发送 /help 查看可用命令。")
	}
}

// scopedDevices 返回机器人设备范围内的设备 ID，以及所有已配置设备的 ID。
func (c *qqBotController) scopedDevices(ctx context.Context, config qqBotControlConfig) ([]string, []string, error) {
	devices, err := c.server.store.ListDevices(ctx)
	if err != nil {
		return nil, nil, err
	}
	var scoped, all []string
	for _, stored := range devices {
		all = append(all, stored.ID)
		if notificationMatchesDevice(config.DeviceIDs, stored.ID) {
			scoped = append(scoped, stored.ID)
		}
	}
	return scoped, all, nil
}

// resolveDevice 从参数开头取出设备 ID；范围内只有一台设备时可以省略。
// 无法确定设备时返回给用户的提示。
func (c *qqBotController) resolveDevice(ctx context.Context, config qqBotControlConfig, args string) (string, string, string) {
	scoped, all, err := c.scopedDevices(ctx, config)
	if err != nil {
		return "", "", "读取设备失败：" + err.Error()
	}
	first, rest := cutQQBotToken(args)
	if first != "" && slices.Contains(all, first) {
		if !slices.Contains(scoped, first) {
			return "", "", "设备 " + first + " 不在 QQ 机器人的设备范围内。"
		}
		return first, rest, ""
	}
	switch len(scoped) {
	case 0:
		return "", "", "没有可操作的设备。"
	case 1:
		return scoped[0], strings.TrimSpace(args), ""
	default:
		return "", "", "请在命令后指定设备 ID：" + strings.Join(scoped, "、")
	}
}

func (c *qqBotController) status(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	only := ""
	if strings.TrimSpace(args) != "" {
		deviceID, _, problem := c.resolveDevice(ctx, config, args)
		if problem != "" {
			send(problem)
			return
		}
		only = deviceID
	}
	text, found, err := c.server.botDeviceStatusText(ctx, config.DeviceIDs, only)
	switch {
	case err != nil:
		send("读取设备状态失败：" + err.Error())
	case !found:
		send("没有可显示的设备。")
	default:
		send(text)
	}
}

func (c *qqBotController) listESIM(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, _, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	inventory, err := c.server.botESIMInventory(ctx, deviceID)
	if err != nil {
		send("读取 eSIM 失败：" + err.Error())
		return
	}
	var refs []qqBotProfileRef
	lines := []string{deviceID + " 已安装的 Profile："}
	for index, group := range inventory {
		lines = append(lines, fmt.Sprintf("\neUICC #%d · …%s", index+1, tailDigits(group.Info.EID, 4)))
		for _, profile := range group.Info.Profiles {
			ref := qqBotProfileRef{
				ICCID: profile.ICCID, AID: group.Info.AID, Name: botESIMProfileName(profile), Enabled: profile.State == 1,
			}
			refs = append(refs, ref)
			state := "未启用"
			if ref.Enabled {
				state = "当前启用"
			}
			lines = append(lines, fmt.Sprintf("%d. %s · %s\n   %s", len(refs), ref.Name, state, ref.ICCID))
		}
	}
	if len(refs) == 0 {
		send("该设备没有可用的 eUICC/Profile。")
		return
	}
	c.mu.Lock()
	c.profiles[deviceID] = refs
	c.mu.Unlock()
	lines = append(lines, "\n发送 /switch "+deviceID+" <序号> 切换 Profile。")
	send(strings.Join(lines, "\n"))
}

func (c *qqBotController) proposeESIMSwitch(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, rest, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	target, _ := cutQQBotToken(rest)
	if target == "" {
		send("用法：/switch [设备] <序号|ICCID>。可先发送 /esim 查看 Profile 序号。")
		return
	}
	var ref qqBotProfileRef
	if index, err := strconv.Atoi(target); err == nil && len(target) <= 3 {
		c.mu.Lock()
		refs := c.profiles[deviceID]
		c.mu.Unlock()
		if index < 1 || index > len(refs) {
			send("序号无效。请先发送 /esim " + deviceID + " 查看 Profile 列表。")
			return
		}
		ref = refs[index-1]
	} else {
		profile, aid, err := c.server.botFindESIMProfile(ctx, deviceID, target)
		if err != nil {
			send("无法切换：" + err.Error())
			return
		}
		ref = qqBotProfileRef{ICCID: profile.ICCID, AID: aid, Name: botESIMProfileName(profile), Enabled: profile.State == 1}
	}
	if ref.Enabled {
		send("该 Profile 已是当前启用的 Profile。")
		return
	}
	c.propose(qqBotPendingAction{Kind: "esim_switch", DeviceID: deviceID, ICCID: ref.ICCID, AID: ref.AID},
		fmt.Sprintf("即将把 %s 切换到 %s（%s）。切换期间模块会重启，网络和通话会中断。", deviceID, ref.Name, ref.ICCID), send)
}

func (c *qqBotController) startSMS(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, rest, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	phone, content := cutQQBotToken(rest)
	switch {
	case phone == "":
		c.setInput(qqBotInputState{Kind: "sms_phone", DeviceID: deviceID})
		send("请发送收件号码（发送「取消」放弃）。")
	case content == "":
		c.setInput(qqBotInputState{Kind: "sms_text", DeviceID: deviceID, Phone: phone})
		send("请发送短信内容（发送「取消」放弃）。")
	default:
		c.proposeSMS(deviceID, phone, content, send)
	}
}

func (c *qqBotController) proposeSMS(deviceID, phone, content string, send func(string)) {
	phone, content = strings.TrimSpace(phone), strings.TrimSpace(content)
	if err := c.server.botValidateSMS(deviceID, phone, content); err != nil {
		send("无法发送短信：" + err.Error())
		return
	}
	c.propose(qqBotPendingAction{Kind: "sms", DeviceID: deviceID, Phone: phone, Text: content},
		fmt.Sprintf("即将用 %s 向 %s 发送短信：\n%s", deviceID, phone, content), send)
}

// replyToSMS 回复通知中带编号的短信；byTag 为 false 时回复最近一条。
func (c *qqBotController) replyToSMS(ctx context.Context, config qqBotControlConfig, tag, content string, byTag bool, send func(string)) {
	var target qqBotSMSReplyTarget
	var ok bool
	if byTag {
		number, err := strconv.Atoi(strings.TrimSpace(tag))
		if err != nil {
			send("用法：#编号 <内容>，编号见短信通知末尾。")
			return
		}
		target, ok = qqBotSMSReplies.lookup(number)
	} else {
		target, ok = qqBotSMSReplies.latest()
	}
	if !ok {
		send("找不到要回复的短信：编号无效或已超过 24 小时。")
		return
	}
	if !notificationMatchesDevice(config.DeviceIDs, target.DeviceID) {
		send("该短信所在设备不在 QQ 机器人的设备范围内。")
		return
	}
	if strings.TrimSpace(content) == "" {
		c.setInput(qqBotInputState{Kind: "sms_text", DeviceID: target.DeviceID, Phone: target.Phone})
		send("请发送回复 " + target.Phone + " 的短信内容（发送「取消」放弃）。")
		return
	}
	c.proposeSMS(target.DeviceID, target.Phone, content, send)
}

func (c *qqBotController) callAction(ctx context.Context, config qqBotControlConfig, args, action string, send func(string)) {
	deviceID, _, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	result, _, err := c.server.botCallAction(ctx, deviceID, action)
	if action != "status" {
		c.audit(ctx, config, "call."+action, "device", deviceID, err)
	}
	if err != nil {
		send("通话操作失败：" + err.Error())
		return
	}
	send(result)
}

func (c *qqBotController) startAT(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, command, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	if command == "" {
		c.setInput(qqBotInputState{Kind: "at", DeviceID: deviceID})
		send("请发送要执行的 AT 指令（发送「取消」放弃）。")
		return
	}
	c.proposeAT(deviceID, command, send)
}

func (c *qqBotController) proposeAT(deviceID, command string, send func(string)) {
	command = strings.TrimSpace(command)
	if err := validateATCommand(command, false); err != nil {
		send("AT 指令无效：" + err.Error())
		return
	}
	c.propose(qqBotPendingAction{Kind: "at", DeviceID: deviceID, Text: command},
		fmt.Sprintf("即将在 %s 上执行 AT 指令：\n%s", deviceID, command), send)
}

func (c *qqBotController) startUSSD(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, code, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	if code == "" {
		c.setInput(qqBotInputState{Kind: "ussd", DeviceID: deviceID})
		send("请发送 USSD 代码，例如 *100#（发送「取消」放弃）。")
		return
	}
	c.runUSSD(ctx, config, deviceID, code, send)
}

func (c *qqBotController) runUSSD(ctx context.Context, config qqBotControlConfig, deviceID, code string, send func(string)) {
	result, err := c.server.botStartUSSD(ctx, deviceID, strings.TrimSpace(code))
	c.audit(ctx, config, "ussd.start", "device", deviceID, err)
	if err != nil {
		send("USSD 指令执行失败：" + err.Error())
		return
	}
	c.sendUSSDResult(deviceID, result, send)
}

func (c *qqBotController) sendUSSDResult(deviceID string, result device.USSDResult, send func(string)) {
	continueable := result.Continueable && strings.TrimSpace(result.SessionID) != ""
	result.Continueable = false
	text := formatTelegramUSSD(deviceID, result)
	if !continueable {
		c.clearInput()
		send(text)
		return
	}
	c.setInput(qqBotInputState{Kind: "ussd_reply", DeviceID: deviceID, SessionID: strings.TrimSpace(result.SessionID)})
	send(text + "\n\n网络正在等待输入：直接发送回复内容，或发送 /ussd_cancel 取消会话。")
}

// ussdSession 返回当前等待回复的 USSD 会话。
func (c *qqBotController) ussdSession() (qqBotInputState, bool) {
	state, ok := c.currentInput()
	if !ok || state.Kind != "ussd_reply" {
		return qqBotInputState{}, false
	}
	return state, true
}

func (c *qqBotController) replyUSSD(ctx context.Context, config qqBotControlConfig, input string, send func(string)) {
	state, ok := c.ussdSession()
	if !ok {
		send("当前没有等待回复的 USSD 会话。")
		return
	}
	if strings.TrimSpace(input) == "" {
		send("用法：/ussd_reply <内容>")
		return
	}
	operationContext, cancel := context.WithTimeout(ctx, 90*time.Second)
	result, err := c.server.continueUSSD(operationContext, state.SessionID, strings.TrimSpace(input))
	cancel()
	c.audit(ctx, config, "ussd.reply", "ussd_session", "interactive", err)
	if err != nil {
		if errors.Is(err, device.ErrUSSDSessionNotFound) || errors.Is(err, vowifi.ErrUSSISessionNotFound) {
			c.clearInput()
		}
		send("USSD 回复失败：" + err.Error())
		return
	}
	c.sendUSSDResult(state.DeviceID, result, send)
}

func (c *qqBotController) cancelUSSD(ctx context.Context, config qqBotControlConfig, send func(string)) {
	state, ok := c.ussdSession()
	if !ok {
		send("当前没有等待回复的 USSD 会话。")
		return
	}
	operationContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := c.server.cancelUSSD(operationContext, state.SessionID)
	cancel()
	c.audit(ctx, config, "ussd.cancel", "ussd_session", "interactive", err)
	if err != nil && !errors.Is(err, device.ErrUSSDSessionNotFound) && !errors.Is(err, vowifi.ErrUSSISessionNotFound) {
		send("取消 USSD 会话失败：" + err.Error())
		return
	}
	c.clearInput()
	send("USSD 会话已取消。")
}

func (c *qqBotController) vowifi(ctx context.Context, config qqBotControlConfig, args string, send func(string)) {
	deviceID, rest, problem := c.resolveDevice(ctx, config, args)
	if problem != "" {
		send(problem)
		return
	}
	operation, _ := cutQQBotToken(rest)
	switch strings.ToLower(operation) {
	case "", "status":
		text, err := c.server.botVoWiFiStatusText(deviceID)
		if err != nil {
			send("读取 VoWiFi 状态失败：" + err.Error())
			return
		}
		send(text + "\n\n发送 /wfc " + deviceID + " on|off|reconnect 操作 VoWiFi。")
	case "reconnect":
		state, err := c.server.botVoWiFiOperation(ctx, deviceID, "reconnect")
		c.audit(ctx, config, "vowifi.reconnect", "device", deviceID, err)
		if err != nil {
			send("VoWiFi 操作失败：" + err.Error())
			return
		}
		send("VoWiFi 重连已受理。\n" + formatTelegramVoWiFiState(state))
	case "on", "off":
		operation = strings.ToLower(operation)
		label := map[string]string{"on": "开启", "off": "关闭"}[operation]
		c.propose(qqBotPendingAction{Kind: "vowifi", DeviceID: deviceID, Text: operation},
			fmt.Sprintf("即将%s %s 的 VoWiFi。切换时模块会先进入飞行模式。", label, deviceID), send)
	default:
		send("操作必须是 status、on、off 或 reconnect。")
	}
}

// newQQBotConfirmCode 生成 4 位数字确认码。
func newQQBotConfirmCode() string {
	number, err := rand.Int(rand.Reader, big.NewInt(9000))
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano()%9000+1000, 10)
	}
	return strconv.FormatInt(number.Int64()+1000, 10)
}

// propose 保存待确认的操作（替换之前的），并请用户回复确认码。
func (c *qqBotController) propose(action qqBotPendingAction, summary string, send func(string)) {
	action.Code = newQQBotConfirmCode()
	action.CreatedAt = c.now()
	c.mu.Lock()
	c.pending = &action
	c.input = nil
	c.mu.Unlock()
	send(fmt.Sprintf("%s\n\n回复「确认 %s」执行，回复「取消」放弃。%d 分钟内有效。",
		summary, action.Code, int(qqBotControlConfirmTTL/time.Minute)))
}

func (c *qqBotController) cancel(send func(string)) {
	c.mu.Lock()
	hadAction := c.pending != nil || c.input != nil
	c.pending, c.input = nil, nil
	c.mu.Unlock()
	if hadAction {
		send("已取消。")
	} else {
		send("没有进行中的操作。")
	}
}

// confirm 校验确认码并执行待确认的操作。确认码错误时保留操作。
func (c *qqBotController) confirm(ctx context.Context, config qqBotControlConfig, code string, send func(string)) {
	code, _ = cutQQBotToken(code)
	c.mu.Lock()
	action := c.pending
	if action != nil && c.now().Sub(action.CreatedAt) > qqBotControlConfirmTTL {
		c.pending, action = nil, nil
	}
	if action != nil && action.Code != code {
		c.mu.Unlock()
		send("确认码不正确。")
		return
	}
	c.pending = nil
	c.mu.Unlock()
	if action == nil {
		send("没有待确认的操作，或操作已过期。")
		return
	}
	if !notificationMatchesDevice(config.DeviceIDs, action.DeviceID) {
		send("设备 " + action.DeviceID + " 已不在 QQ 机器人的设备范围内。")
		return
	}
	switch action.Kind {
	case "esim_switch":
		send("正在切换 Profile，模块恢复可能需要一两分钟…")
		result, err := c.server.botExecuteESIMSwitch(ctx, action.DeviceID, action.ICCID, action.AID)
		c.finish(ctx, config, "esim.switch", action.DeviceID, result, err, send)
	case "sms":
		result, err := c.server.botExecuteSMS(ctx, action.DeviceID, action.Phone, action.Text)
		c.finish(ctx, config, "sms.send", action.DeviceID, result, err, send)
	case "at":
		result, err := c.server.botExecuteAT(ctx, action.DeviceID, action.Text)
		c.finish(ctx, config, "at.execute", action.DeviceID, result, err, send)
	case "vowifi":
		state, err := c.server.botVoWiFiOperation(ctx, action.DeviceID, action.Text)
		result := ""
		if err == nil {
			result = "VoWiFi 操作已受理。\n" + formatTelegramVoWiFiState(state)
		}
		c.finish(ctx, config, "vowifi."+action.Text, action.DeviceID, result, err, send)
	}
}

func (c *qqBotController) finish(ctx context.Context, config qqBotControlConfig, auditAction, deviceID, result string, err error, send func(string)) {
	c.audit(ctx, config, auditAction, "device", deviceID, err)
	if err != nil {
		send("操作失败：" + err.Error())
		return
	}
	send("✅ " + result)
}

func (c *qqBotController) setInput(state qqBotInputState) {
	state.CreatedAt = c.now()
	c.mu.Lock()
	c.input = &state
	c.mu.Unlock()
}

func (c *qqBotController) clearInput() {
	c.mu.Lock()
	c.input = nil
	c.mu.Unlock()
}

func (c *qqBotController) currentInput() (qqBotInputState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.input == nil {
		return qqBotInputState{}, false
	}
	if c.now().Sub(c.input.CreatedAt) > qqBotControlInputTTL {
		c.input = nil
		return qqBotInputState{}, false
	}
	return *c.input, true
}

// continueInput 把普通消息作为分步输入的内容；没有进行中的输入时返回 false。
func (c *qqBotController) continueInput(ctx context.Context, config qqBotControlConfig, text string, send func(string)) bool {
	state, ok := c.currentInput()
	if !ok {
		return false
	}
	if !notificationMatchesDevice(config.DeviceIDs, state.DeviceID) {
		c.clearInput()
		return false
	}
	switch state.Kind {
	case "sms_phone":
		c.setInput(qqBotInputState{Kind: "sms_text", DeviceID: state.DeviceID, Phone: strings.TrimSpace(text)})
		send("请发送短信内容（发送「取消」放弃）。")
	case "sms_text":
		c.clearInput()
		c.proposeSMS(state.DeviceID, state.Phone, text, send)
	case "at":
		c.clearInput()
		c.proposeAT(state.DeviceID, text, send)
	case "ussd":
		c.clearInput()
		c.runUSSD(ctx, config, state.DeviceID, text, send)
	case "ussd_reply":
		c.replyUSSD(ctx, config, text, send)
	default:
		return false
	}
	return true
}

// ---- 回复收到的短信 ----

// qqBotSMSReplyTarget 是短信通知中编号对应的设备和发件人。
type qqBotSMSReplyTarget struct {
	Tag      int
	DeviceID string
	Phone    string
	Created  time.Time
}

// qqBotSMSReplyRegistry 在内存中保存最近的短信通知编号，重启后失效。
type qqBotSMSReplyRegistry struct {
	mu      sync.Mutex
	next    int
	entries []qqBotSMSReplyTarget
	now     func() time.Time
}

var qqBotSMSReplies = &qqBotSMSReplyRegistry{now: time.Now}

// prune 删除过期的编号；调用方持有锁。
func (registry *qqBotSMSReplyRegistry) prune() {
	cutoff := registry.now().Add(-qqBotSMSReplyTTL)
	registry.entries = slices.DeleteFunc(registry.entries, func(entry qqBotSMSReplyTarget) bool {
		return entry.Created.Before(cutoff)
	})
}

// add 为一条短信分配编号（1–999 循环使用）。
func (registry *qqBotSMSReplyRegistry) add(deviceID, phone string) int {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.prune()
	registry.next = registry.next%999 + 1
	tag := registry.next
	registry.entries = slices.DeleteFunc(registry.entries, func(entry qqBotSMSReplyTarget) bool { return entry.Tag == tag })
	registry.entries = append(registry.entries, qqBotSMSReplyTarget{Tag: tag, DeviceID: deviceID, Phone: phone, Created: registry.now()})
	if len(registry.entries) > qqBotSMSReplyCapacity {
		registry.entries = registry.entries[len(registry.entries)-qqBotSMSReplyCapacity:]
	}
	return tag
}

func (registry *qqBotSMSReplyRegistry) lookup(tag int) (qqBotSMSReplyTarget, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.prune()
	for _, entry := range registry.entries {
		if entry.Tag == tag {
			return entry, true
		}
	}
	return qqBotSMSReplyTarget{}, false
}

func (registry *qqBotSMSReplyRegistry) latest() (qqBotSMSReplyTarget, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.prune()
	if len(registry.entries) == 0 {
		return qqBotSMSReplyTarget{}, false
	}
	return registry.entries[len(registry.entries)-1], true
}

// qqBotSMSNotificationText 返回 QQ 短信通知的正文。开启远程控制时，可回复的短信会附上回复编号。
func qqBotSMSNotificationText(config map[string]any, message smsNotification) string {
	text := message.DetailText()
	if !qqBotControlEnabled(config) || !notificationMatchesDevice(configStrings(config, "device_ids"), message.DeviceID) {
		return text
	}
	phone := strings.TrimSpace(message.Number)
	if phone == "" || phone == "--" {
		return text
	}
	if blocked, _ := device.BlockedSMSDestination(phone); blocked {
		return text
	}
	tag := qqBotSMSReplies.add(message.DeviceID, phone)
	return text + fmt.Sprintf("\n\n回复「#%d 内容」即可回信。", tag)
}
