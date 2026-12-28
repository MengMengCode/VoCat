package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"vocat/internal/device"
	"vocat/internal/store"
	"vocat/internal/vowifi"
	vowifiruntime "vocat/internal/vowifi/runtime"
)

// 聊天机器人（Telegram、QQ）共用的设备操作。这里的函数只执行操作并返回文本，
// 不关心消息怎么发送、按钮怎么画，由各机器人自己处理交互、确认和审计。

func (s *Server) botDevice(deviceID string) (store.Device, device.Device, string, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return store.Device{}, device.Device{}, "", errors.New("设备 ID 不能为空")
	}
	stored, err := s.store.Device(context.Background(), deviceID)
	if err != nil {
		return store.Device{}, device.Device{}, "", err
	}
	entry, physicalID, present := s.physicalForConfig(stored)
	if !present {
		return stored, entry, "", errors.New("设备不在线")
	}
	return stored, entry, physicalID, nil
}

func (s *Server) botCallTransport(stored store.Device, entry device.Device) (string, VoWiFiCallController, error) {
	if stored.VoWiFiEnabled {
		if s.vowifi == nil {
			return "", nil, errors.New("设备卡片处于 VoWiFi 模式，但 VoWiFi 运行时不可用")
		}
		state, err := s.vowifi.State(stored.ID)
		if err != nil {
			return "", nil, fmt.Errorf("读取 VoWiFi 通话状态失败: %w", err)
		}
		if !state.IMSReady {
			detail := firstNonEmpty(state.LastError, state.LastReason, "IMS 尚未注册")
			return "", nil, fmt.Errorf("设备卡片处于 VoWiFi 模式，但 IMS 未就绪（%s）：%s", firstNonEmpty(string(state.Phase), "idle"), detail)
		}
		controller, ok := s.vowifi.(VoWiFiCallController)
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

func (s *Server) botCellularCalls(ctx context.Context, physicalID string) ([]map[string]any, error) {
	queryContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if !s.supportsCLCC(queryContext, physicalID) {
		return nil, errors.New("该模块固件不支持 AT+CLCC 查询")
	}
	if err := queryContext.Err(); err != nil {
		return nil, err
	}
	response, err := s.devices.ExecuteAT(queryContext, physicalID, "AT+CLCC")
	if err != nil {
		return nil, err
	}
	return parseCLCC(response), nil
}

func (s *Server) botVoWiFiCallAction(ctx context.Context, deviceID, action string, controller VoWiFiCallController) (string, error) {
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

func (s *Server) botCellularCallAction(ctx context.Context, physicalID, action string) (string, error) {
	switch action {
	case "status":
		calls, err := s.botCellularCalls(ctx, physicalID)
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
		err := s.applyManualCellularCallAction(operationContext, physicalID, 0, answer)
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

func (s *Server) botExecuteAT(ctx context.Context, deviceID, command string) (string, error) {
	command = strings.TrimSpace(command)
	if err := validateATCommand(command, false); err != nil {
		return "", err
	}
	_, _, physicalID, err := s.botDevice(deviceID)
	if err != nil {
		return "", err
	}
	operationContext, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	response, err := s.devices.ExecuteAT(operationContext, physicalID, command)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("设备：%s\n> %s\n\n%s", deviceID, command, formatTelegramAT(response)), nil
}

func (s *Server) botStartUSSD(ctx context.Context, deviceID, code string) (device.USSDResult, error) {
	stored, _, physicalID, err := s.botDevice(deviceID)
	if err != nil {
		return device.USSDResult{}, err
	}
	operationContext, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return s.startUSSD(operationContext, stored, physicalID, code)
}

// botCallAction 按设备当前的通话通道（VoWiFi IMS 或蜂窝）查询、接听或挂断来电。
// 返回结果文本和所用通道；通道未知时为空。
func (s *Server) botCallAction(ctx context.Context, deviceID, action string) (string, string, error) {
	stored, entry, physicalID, err := s.botDevice(deviceID)
	if err != nil {
		return "", "", err
	}
	transport, controller, err := s.botCallTransport(stored, entry)
	if err != nil {
		return "", "", err
	}
	if transport == "vowifi" {
		result, err := s.botVoWiFiCallAction(ctx, deviceID, action, controller)
		return result, transport, err
	}
	result, err := s.botCellularCallAction(ctx, physicalID, action)
	return result, transport, err
}

// botExecuteSMS 经由 /api/sms/send 的处理逻辑发送短信，沿用其限额、号码黑名单和 IMS 通道选择。
func (s *Server) botExecuteSMS(ctx context.Context, deviceID, phone, text string) (string, error) {
	payload, _ := json.Marshal(map[string]string{
		"device_id": deviceID,
		"phone":     phone,
		"message":   text,
	})
	request := httptest.NewRequest(http.MethodPost, "/api/sms/send", bytes.NewReader(payload)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	s.handleSMSSend(recorder, request)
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
	partsAccepted := botJSONInt(response.Data["parts_accepted"])
	partsTotal := botJSONInt(response.Data["parts_total"])
	switch outcome {
	case "partial":
		return fmt.Sprintf("⚠️ 短信仅有 %d/%d 段被接受（通道：%s）。请勿整条重发，以免收件人收到重复分段。",
			partsAccepted, partsTotal, transport), nil
	case "delivered":
		return fmt.Sprintf("短信已确认送达 %s（通道：%s）。", phone, transport), nil
	case "accepted_unconfirmed":
		return fmt.Sprintf("短信已提交到 %s（通道：%s，等待运营商送达确认）。", phone, transport), nil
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
		return fmt.Sprintf("短信已发送到 %s（通道：%s%s）", phone, transport, delivered), nil
	}
}

// botJSONInt 读取解码后的 JSON 数字；类型不符时为 0。
func botJSONInt(value any) int {
	number, _ := value.(float64)
	return int(number)
}

// botActiveICCID 返回设备当前启用的 SIM；未知时为空。
func (s *Server) botActiveICCID(deviceID string) (string, error) {
	_, entry, _, err := s.botDevice(deviceID)
	if err != nil {
		return "", err
	}
	return smsIdentityFromSnapshot(entry.Snapshot).ICCID, nil
}

// botSMSReplyTarget 是回复短信时使用的设备和收件号码，以及收到短信的 SIM（未知时为空）。
type botSMSReplyTarget struct {
	DeviceID string
	Phone    string
	ICCID    string
}

// botSMSReplyTargetOf 返回短信通知的回复对象；发件人不能接收回复时（没有号码、
// 字母发件人或禁发的号码）返回 false。
func botSMSReplyTargetOf(message smsNotification) (botSMSReplyTarget, bool) {
	phone := strings.TrimSpace(message.Number)
	if device.ValidateSMSRecipient(phone) != nil {
		return botSMSReplyTarget{}, false
	}
	if blocked, _ := device.BlockedSMSDestination(phone); blocked {
		return botSMSReplyTarget{}, false
	}
	return botSMSReplyTarget{DeviceID: message.DeviceID, Phone: phone, ICCID: strings.TrimSpace(message.ICCID)}, true
}

// botReplySIM 核对回复会从收到短信的 SIM 发出。已经换成另一张 SIM 时返回 problem，不能发送；
// 任一方的 ICCID 未知时无法核对，返回 warning。
func (s *Server) botReplySIM(target botSMSReplyTarget) (active, warning, problem string) {
	active, err := s.botActiveICCID(target.DeviceID)
	switch {
	case err != nil:
		return "", "", "无法发送短信：" + err.Error()
	case target.ICCID == "" || active == "":
		return active, "注意：无法确认这条短信由哪张 SIM 收到，回复会从当前启用的 SIM 发出。", ""
	case !strings.EqualFold(target.ICCID, active):
		return active, "", fmt.Sprintf(
			"没有发送：收到这条短信的 SIM（ICCID …%s）当前未启用，回复会从另一张 SIM（…%s）发出。\n"+
				"请先切换回原来的 SIM 再回复；要从当前 SIM 发送，请用 /sms %s %s <内容>。",
			tailDigits(target.ICCID, 4), tailDigits(active, 4), target.DeviceID, target.Phone)
	}
	return active, "", ""
}

// botExecuteSMSFromSIM 只在 iccid 仍是当前启用的 SIM 时发送短信。核对和发送期间持有 Profile 切换使用的锁，
// 切换不会在两者之间完成。
func (s *Server) botExecuteSMSFromSIM(ctx context.Context, deviceID, iccid, phone, text string) (string, error) {
	if err := lockProfileTransition(ctx, &s.smsSyncMu); err != nil {
		return "", err
	}
	defer s.smsSyncMu.Unlock()
	active, err := s.botActiveICCID(deviceID)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(active, iccid) {
		return "", errors.New("请求确认后设备的 SIM 已变化，短信没有发送，请重新回复")
	}
	return s.botExecuteSMS(ctx, deviceID, phone, text)
}

// botValidateSMS 在请求确认前检查设备、收件人和内容，避免确认后才发现无法发送。
func (s *Server) botValidateSMS(deviceID, phone, text string) error {
	if _, _, _, err := s.botDevice(deviceID); err != nil {
		return err
	}
	if blocked, reason := device.BlockedSMSDestination(strings.TrimSpace(phone)); blocked {
		return errors.New(reason)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("短信内容不能为空")
	}
	// 与 handleSMSSend 使用同一套收件人和编码校验。
	_, err := device.PrepareSMSSubmitTPDUs(phone, text)
	return err
}

// botESIMInventory 读取设备上所有 eUICC 及其 Profile。
func (s *Server) botESIMInventory(ctx context.Context, deviceID string) ([]device.EsimInventoryEntry, error) {
	_, _, physicalID, err := s.botDevice(deviceID)
	if err != nil {
		return nil, err
	}
	readContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return s.devices.ESIMInventory(readContext, physicalID)
}

// botFindESIMProfile 在设备已安装的 Profile 中查找 ICCID，返回 Profile 及其所在 eUICC 的 AID。
func (s *Server) botFindESIMProfile(ctx context.Context, deviceID, iccid string) (device.EsimProfile, string, error) {
	inventory, err := s.botESIMInventory(ctx, deviceID)
	if err != nil {
		return device.EsimProfile{}, "", fmt.Errorf("无法读取 Profile：%w", err)
	}
	for _, group := range inventory {
		for _, profile := range group.Info.Profiles {
			if profile.ICCID == iccid {
				return profile, group.Info.AID, nil
			}
		}
	}
	return device.EsimProfile{}, "", errors.New("目标 ICCID 不在该设备已安装 Profile 中")
}

// botESIMProfileName 返回 Profile 的显示名称。
func botESIMProfileName(profile device.EsimProfile) string {
	return firstNonEmpty(profile.Nickname, profile.Name, profile.ServiceProvider, "未命名")
}

// botExecuteESIMSwitch 走与网页相同的协调切换流程：处理 VoWiFi 维护、射频安全、
// 短信同步锁和目标卡策略恢复，不直接调用底层 EnableProfile。
func (s *Server) botExecuteESIMSwitch(ctx context.Context, deviceID, iccid, aid string) (string, error) {
	operationContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := s.SwitchESIMProfile(operationContext, deviceID, iccid, aid); err != nil {
		return "", err
	}
	return "Profile 切换成功，模块恢复后已校验当前 ICCID：" + iccid, nil
}

// botDeviceStatusText 汇总设备的在线状态、SIM、号码、网络、信号和 VoWiFi 状态。
// deviceIDs 为空时不限制设备范围；onlyID 非空时只显示该设备。没有匹配设备时 ok 为 false。
func (s *Server) botDeviceStatusText(ctx context.Context, deviceIDs []string, onlyID string) (string, bool, error) {
	configs, err := s.store.ListDevices(ctx)
	if err != nil {
		return "", false, err
	}
	var blocks []string
	for _, stored := range configs {
		if onlyID != "" && stored.ID != onlyID {
			continue
		}
		if !notificationMatchesDevice(deviceIDs, stored.ID) {
			continue
		}
		entry, _, present := s.physicalForConfig(stored)
		lines := []string{fmt.Sprintf("📡 %s (%s)", firstNonEmpty(stored.Name, stored.ID), stored.ID)}
		var wfcState *vowifi.State
		if s.vowifi != nil {
			if state, stateErr := s.vowifi.State(stored.ID); stateErr == nil {
				wfcState = &state
			}
		}
		if !present {
			lines = append(lines, "设备：离线")
		} else {
			lines = append(lines, "设备：在线 · "+strings.ToUpper(firstNonEmpty(stored.DeviceBackend, "AT")))
			if snapshot := entry.Snapshot; snapshot != nil {
				customNumber := ""
				associationNumber := ""
				if snapshot.ICCID != "" {
					if policy, policyErr := s.store.CardPolicy(ctx, snapshot.ICCID); policyErr == nil {
						customNumber = policy.CustomPhoneNumber
					}
					if association, associationErr := s.store.PhoneAssociation(ctx, snapshot.ICCID); associationErr == nil {
						associationNumber = association.Number
					}
				}
				lines = append(lines,
					"SIM："+map[bool]string{true: "Ready", false: firstNonEmpty(snapshot.SIMStatus, "未就绪")}[snapshot.SIMReady],
					"IMEI："+firstNonEmpty(snapshot.IMEI, stored.ModemIMEI, "--"),
					"ICCID："+firstNonEmpty(snapshot.ICCID, "--"),
					"IMSI："+firstNonEmpty(snapshot.IMSI, "--"),
					"号码："+resolveTelegramPhoneNumber(customNumber, associationNumber, wfcState, snapshot),
					"原运营商："+telegramSnapshotHomeCarrier(snapshot),
					"当前网络："+telegramCurrentNetwork(snapshot),
					"蜂窝模式："+map[bool]string{true: "飞行模式", false: "开启"}[snapshot.FlightMode],
				)
				if module := telegramModuleLine(snapshot); module != "" {
					lines = append(lines, module)
				}
				if signal := telegramSignalLine(snapshot); signal != "" {
					lines = append(lines, signal)
				}
			}
		}
		if wfcState != nil {
			lines = append(lines,
				fmt.Sprintf("VoWiFi：%s · Tunnel=%t IMS=%t SMS=%t", firstNonEmpty(string(wfcState.Phase), "idle"), wfcState.TunnelReady, wfcState.IMSReady, wfcState.SMSReady),
			)
			if wfcState.LastError != "" {
				lines = append(lines, "最后错误："+wfcState.LastError)
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(blocks) == 0 {
		return "", false, nil
	}
	return strings.Join(blocks, "\n\n"), true, nil
}

// botVoWiFiStatusText 返回设备的 VoWiFi 策略和运行状态。
func (s *Server) botVoWiFiStatusText(deviceID string) (string, error) {
	stored, _, _, err := s.botDevice(deviceID)
	if err != nil {
		return "", err
	}
	if s.vowifi == nil {
		return "", errors.New("VoWiFi runtime 不可用")
	}
	state, err := s.vowifi.State(deviceID)
	if err != nil {
		return "", fmt.Errorf("读取 VoWiFi 状态失败：%w", err)
	}
	return fmt.Sprintf("📶 %s · VoWiFi\n策略：%s\n阶段：%s\nTunnel：%t · IMS：%t · SMS：%t", deviceID,
		map[bool]string{true: "已启用", false: "已关闭"}[stored.VoWiFiEnabled], firstNonEmpty(string(state.Phase), "idle"),
		state.TunnelReady, state.IMSReady, state.SMSReady), nil
}

// errBotVoWiFiOperation 表示操作名不是 on、off 或 reconnect。
var errBotVoWiFiOperation = errors.New("操作必须是 status、on、off 或 reconnect")

// botVoWiFiOperation 开启、关闭或重连 VoWiFi，与网页 API 一样先进入飞行模式再切换，
// 并同步保存设备配置和当前卡的策略。
func (s *Server) botVoWiFiOperation(ctx context.Context, deviceID, operation string) (vowifi.State, error) {
	stored, entry, physicalID, err := s.botDevice(deviceID)
	if err != nil {
		return vowifi.State{}, err
	}
	if s.vowifi == nil {
		return vowifi.State{}, errors.New("VoWiFi runtime 不可用")
	}
	var state vowifi.State
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case "on", "off":
		enabled := strings.EqualFold(strings.TrimSpace(operation), "on")
		if enabled && stored.NetworkEnabled {
			return vowifi.State{}, errors.New("请先关闭漫游数据")
		}
		if enabled && entry.Snapshot != nil {
			if reason := device.RegionBlockReason(entry.Snapshot.IMSI); reason != "" {
				return vowifi.State{}, errors.New("操作被拒绝：" + reason)
			}
		}
		previous := stored.VoWiFiEnabled
		dataRuntime := s.cellularDataRuntime()
		desiredData := stored.NetworkEnabled && !stored.VoWiFiEnabled
		maintenancePhase := "disabled"
		s.clearPublicIP(stored.ID)
		if desiredData {
			maintenancePhase = "recovering"
		}
		dataRuntime.invalidateWithMaintenancePhase(stored.ID, desiredData, maintenancePhase, "", "vowifi")
		// 与网页 API 相同的失败即关闭流程：启用或停用 VoWiFi 前都先关闭射频，
		// 停用 VoWiFi 不会隐式允许蜂窝注册。
		if _, err = s.devices.SetFlight(ctx, physicalID, true); err != nil {
			return vowifi.State{}, fmt.Errorf("无法进入飞行模式：%w", err)
		}
		iccid := ""
		if entry.Snapshot != nil {
			iccid = strings.TrimSpace(entry.Snapshot.ICCID)
		}
		if iccid != "" {
			policy, policyErr := s.store.CardPolicy(ctx, iccid)
			if errors.Is(policyErr, store.ErrNotFound) {
				policy = store.CardPolicy{ICCID: iccid, IPVersion: "IPV4V6"}
				policyErr = nil
			}
			if policyErr != nil {
				return vowifi.State{}, policyErr
			}
			policy.VoWiFiEnabled = enabled
			policy.AirplaneEnabled = true
			policy.NetworkEnabled = false
			policy.Source = "manual"
			if err = s.store.UpsertCardPolicy(ctx, policy); err != nil {
				return vowifi.State{}, err
			}
		}
		stored.VoWiFiEnabled = enabled
		stored.NetworkEnabled = false
		if err = s.store.UpsertDevice(ctx, stored); err == nil {
			dataRuntime.invalidate(stored.ID, false, "disabled", "")
			state, err = s.vowifi.RequestEnabled(deviceID, enabled)
		}
		if err != nil {
			stored.VoWiFiEnabled = previous
			_ = s.store.UpsertDevice(ctx, stored)
			if iccid != "" {
				if policy, policyErr := s.store.CardPolicy(ctx, iccid); policyErr == nil {
					policy.VoWiFiEnabled = previous
					policy.AirplaneEnabled = true
					policy.NetworkEnabled = false
					_ = s.store.UpsertCardPolicy(ctx, policy)
				}
			}
			if errors.Is(err, vowifiruntime.ErrOperationInProgress) && state.Enabled == enabled {
				err = nil
			}
		}
	case "reconnect":
		if !stored.VoWiFiEnabled {
			return vowifi.State{}, errors.New("请先启用 VoWiFi")
		}
		state, err = s.vowifi.RequestReconnect(deviceID)
	default:
		return vowifi.State{}, errBotVoWiFiOperation
	}
	return state, err
}
