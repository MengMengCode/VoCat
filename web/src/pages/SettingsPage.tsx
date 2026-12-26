import { useCallback, useEffect, useRef, useState } from "react";
import { AlertRegular, CheckmarkRegular } from "@fluentui/react-icons";
import { ApiError, api, apiMessage, getApiTokens, getSecuritySettings, revokeApiToken, updateSecuritySettings } from "../api";
import type { ApiTokenListItem, DeveloperSettings, DeviceListItem, DevicesResponse, HTTPSSettings, NotificationSettings, SecuritySettings, SMSSettings, SystemInfo } from "../types";
import { Button, PageHeader, confirmDialog, message } from "../components/ui";
import { CardDecor, CardIcon, CardTitle, SecurityCard, SystemInfoCard } from "../components/settings/Cards";
import type { PasswordForm, UpdateInfo } from "../components/settings/Cards";
import { NetworkAccessCard } from "../components/settings/NetworkAccessCard";
import { ApiTokensCard } from "../components/settings/ApiTokensCard";
import { SSOCard } from "../components/settings/SSOCard";
import type { NetworkAccessForm } from "../components/settings/NetworkAccessCard";
import { NotificationDeviceScope, SegmentedTabs } from "../components/settings/controls";
import { tf, useI18n } from "../lib/i18n";
import { useAuth } from "../store/auth";
import {
  buildBarkPayload,
  buildEmailPayload,
  buildLarkPayload,
  buildMeowPayload,
  buildQQBotPayload,
  qqBotBindActive,
  type QQBotBindMode,
  type QQBotBindState,
  buildNotificationsPayload,
  buildWecomPayload,
  buildWebhookPayload,
  defaultNotifyForms,
  formsFromNotifications,
  type NotifyForms,
  type ClearableNotificationChannel,
} from "../components/settings/model";
import { PushplusTab, TelegramTab } from "../components/settings/BotTabs";
import { BarkTab, EmailTab, LarkTab, WebhookTab, WecomTab, MeowTab, QQBotTab } from "../components/settings/PushTabs";
import { PluginsCard } from "../components/settings/PluginsCard";
import { HTTPSCard } from "../components/settings/HTTPSCard";
import { DeviceQuotaCard } from "../components/settings/DeviceQuotaCard";
import { SMSRateLimitCard } from "../components/settings/SMSRateLimitCard";
import { SMSAutoClearCard } from "../components/settings/SMSAutoClearCard";
import { SMSOtpCleanupCard } from "../components/settings/SMSOtpCleanupCard";

import { VoWiFiMTUCard } from "../components/settings/VoWiFiMTUCard";

const EMPTY_PASSWORD: PasswordForm = { oldPassword: "", newPassword: "", confirmPassword: "" };

const NOTIFY_TABS = [
  { key: "telegram", label: "Telegram Bot" },
  { key: "bark", label: "Bark" },
  { key: "email", label: "Email" },
  { key: "pushplus", label: "Pushplus" },
  { key: "webhook", label: "Webhook" },
  { key: "wecom", label: "企业微信消息推送" },
  { key: "lark", label: "飞书 / Lark 群机器人" },
  { key: "meow", label: "MeoW" },
  { key: "qqbot", label: "QQ 机器人" },
];

const EMPTY_SYSTEM_INFO: SystemInfo = { version: "", buildTime: "", config: "" };

const EMPTY_SECURITY: NetworkAccessForm = { mode: "internal", allowedCidrs: [], trustProxyHeaders: false };

function parseSMSOtpSettings({ autoDeleteOtpEnabled: enabled, autoDeleteOtpTtlMinutes: ttlMinutes }: SMSSettings) {
  if (typeof enabled !== "boolean" || typeof ttlMinutes !== "number" ||
      !Number.isInteger(ttlMinutes) || ttlMinutes < 5 || ttlMinutes > 43200) {
    return null;
  }
  return { enabled, ttlMinutes };
}

export default function SettingsPage() {
  const { refresh } = useAuth();
  const { t, lang } = useI18n();
  const [systemInfo, setSystemInfo] = useState<SystemInfo>(EMPTY_SYSTEM_INFO);
  const [password, setPassword] = useState<PasswordForm>(EMPTY_PASSWORD);
  const [forms, setForms] = useState<NotifyForms>(defaultNotifyForms);
  const [devices, setDevices] = useState<DeviceListItem[] | null>(null);
  const [devicesFailed, setDevicesFailed] = useState(false);
  const devicesRequested = useRef(false);
  const [clearedChannels, setClearedChannels] = useState<ClearableNotificationChannel[]>([]);
  const clearChannel = async (channel: ClearableNotificationChannel) => {
    if (channel === "bark") {
      const confirmed = await confirmDialog(
        t("清除密钥后，测试通知将使用明文。点击“保存通知配置”后，常规通知也会改为明文。"),
        t("清除加密密钥"),
        { type: "warning", confirmVariant: "danger", confirmText: t("清除加密密钥"), cancelText: t("取消") },
      );
      if (!confirmed) return;
      setForms(prev => ({ ...prev, bark: { ...prev.bark, encryptionKey: "" } }));
      setClearedChannels(prev => prev.includes("bark") ? prev : [...prev, "bark"]);
      return;
    }
    const name = t(NOTIFY_TABS.find(tab => tab.key === channel)!.label);
    // QQ 机器人清空后回到绑定流程。
    const confirmed = channel === "qqbot"
      ? await confirmDialog(
        t("将清除当前机器人的 AppID、AppSecret 和接收方，并回到绑定流程，可以重新扫码或手动绑定。点击“保存通知配置”后生效。"),
        t("清空配置重新绑定") + " · " + name,
        { type: "warning", confirmVariant: "danger", confirmText: t("清空并重新绑定"), cancelText: t("取消") },
      )
      : await confirmDialog(
        t("清空后将移除该渠道的账号、地址和凭据，其他选项恢复默认值。启用状态和适用设备保持不变，点击“保存通知配置”后生效。"),
        t("清空配置") + " · " + name,
        { type: "warning", confirmVariant: "danger", confirmText: t("清空配置"), cancelText: t("取消") },
      );
    if (!confirmed) return;
    setForms(prev => ({ ...prev, [channel]: { ...defaultNotifyForms()[channel], enabled: prev[channel].enabled, deviceIds: prev[channel].deviceIds } }));
    setClearedChannels(prev => prev.includes(channel) ? prev : [...prev, channel]);
    // 清空表示用户不再要刚才的绑定结果：停止同步，避免稍后到达的响应恢复被清空的字段。
    if (channel === "qqbot") {
      setQQSyncPending(false);
      setQQBind(null);
    }
  };
  const [testingMeow, setTestingMeow] = useState(false);
  const [testingQQBot, setTestingQQBot] = useState(false);
  const [qqBind, setQQBind] = useState<QQBotBindState | null>(null);
  const [qqBindReady, setQQBindReady] = useState(false);
  const qqBindActionPending = useRef(false);
  const qqBindGeneration = useRef(0);
  const [startingQQBind, setStartingQQBind] = useState(false);
  // 绑定完成后要从服务器取回新的凭据和接收方；取回之前不允许保存，避免旧表单覆盖新绑定。
  const [qqSyncPending, setQQSyncPending] = useState(false);
  // 取消请求发出后、确认服务器实际状态前同样不允许保存：绑定可能已在取消前完成。
  const [qqCancelPending, setQQCancelPending] = useState(false);
  const pageUnmounted = useRef(false);
  useEffect(() => {
    // 开发模式的 StrictMode 会先清理再重新运行副作用：每次运行时复位，保证标志只在真正卸载后为真。
    pageUnmounted.current = false;
    return () => { pageUnmounted.current = true; };
  }, []);
  const [activeTab, setActiveTab] = useState("telegram");
  const [loadingNotif, setLoadingNotif] = useState(true);
  const [savingNotif, setSavingNotif] = useState(false);
  const [testingWebhook, setTestingWebhook] = useState(false);
  const [testingBark, setTestingBark] = useState(false);
  const [testingEmail, setTestingEmail] = useState(false);
  const [testingWecom, setTestingWecom] = useState(false);
  const [testingLark, setTestingLark] = useState(false);
  const [changingPassword, setChangingPassword] = useState(false);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [applyingUpdate, setApplyingUpdate] = useState(false);
  const [updateInfo, setUpdateInfo] = useState<UpdateInfo | null>(null);
  const [security, setSecurity] = useState<NetworkAccessForm>(EMPTY_SECURITY);
  const [clientIp, setClientIp] = useState("");
  const [clientAllowed, setClientAllowed] = useState(true);
  const [loadingSecurity, setLoadingSecurity] = useState(false);
  const [savingSecurity, setSavingSecurity] = useState(false);
  const [httpsSettings, setHTTPSSettings] = useState<HTTPSSettings | null>(null);
  const [loadingHTTPS, setLoadingHTTPS] = useState(false);
  const [savingHTTPS, setSavingHTTPS] = useState(false);
  const [developerSettings, setDeveloperSettings] = useState<DeveloperSettings | null>(null);
  const [deviceLimit, setDeviceLimit] = useState(5);
  const [smsHourlyLimit, setSMSHourlyLimit] = useState(10);
  const [loadingDeveloper, setLoadingDeveloper] = useState(false);
  const [savingDeveloper, setSavingDeveloper] = useState(false);
  const [savingSMSLimit, setSavingSMSLimit] = useState(false);
  const [apiTokens, setApiTokens] = useState<ApiTokenListItem[]>([]);
  const [tokensError, setTokensError] = useState(false);
  const [loadingTokens, setLoadingTokens] = useState(false);
  const [revokingToken, setRevokingToken] = useState<string | null>(null);
  const [smsAutoClear, setSMSAutoClear] = useState(true);
  const [smsOtpSettings, setSMSOtpSettings] = useState<ReturnType<typeof parseSMSOtpSettings>>(null);
  const [loadingSMSSettings, setLoadingSMSSettings] = useState(true);
  const smsSettingsReadPending = useRef(false);
  const [savingSMSSettings, setSavingSMSSettings] = useState(false);
  const [savingSMSOtp, setSavingSMSOtp] = useState(false);

  const updateChannel = useCallback(<K extends keyof NotifyForms>(key: K, patch: Partial<NotifyForms[K]>) => {
    setForms((prev) => ({ ...prev, [key]: { ...prev[key], ...patch } }));
  }, []);

  useEffect(() => {
    if (devicesRequested.current) return;
    devicesRequested.current = true;
    void api<DevicesResponse>("/devices").then(data => setDevices(data.devices ?? []))
      .catch(() => setDevicesFailed(true));
  }, []);

  const fetchSystemInfo = useCallback(async () => {
    try {
      const data = await api<SystemInfo>("/system/info");
      setSystemInfo(data);
    } catch (e) {
      console.error(t("系统信息读取失败"), e);
    }
  }, []);

  // Restore configuration and any in-progress binding before permitting new work.
  useEffect(() => {
    let stopped = false;
    let timer: number | undefined;
    let reported = false;
    const load = async () => {
      try {
        const [data, state] = await Promise.all([
          api<NotificationSettings>("/settings/notifications"),
          api<QQBotBindState | null>("/settings/notifications/qqbot/bind"),
        ]);
        if (stopped) return;
        setForms(formsFromNotifications(data || {}));
        setQQBind(state);
        // The configuration request may have preceded the binding commit.
        if (state?.status === "bound") setQQSyncPending(true);
        setQQBindReady(true);
        setLoadingNotif(false);
      } catch {
        if (stopped) return;
        if (!reported) message.error(t("通知配置加载失败"));
        reported = true;
        timer = window.setTimeout(load, 2000);
      }
    };
    void load();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, []);

  const fetchApiTokens = useCallback(async () => {
    setLoadingTokens(true);
    setTokensError(false);
    try {
      const data = await getApiTokens();
      setApiTokens(data.tokens ?? []);
    } catch {
      // Distinguish "could not load" from "none exist"; the card renders
      // an error box with a retry instead of the empty-list hint.
      setTokensError(true);
    } finally {
      setLoadingTokens(false);
    }
  }, []);

  const onRevokeApiToken = useCallback(async (name: string) => {
    setRevokingToken(name);
    try {
      await revokeApiToken(name);
      message.success(tf("令牌 {name} 已吊销", { name }));
      await fetchApiTokens();
    } catch (e) {
      message.error(apiMessage(e));
    } finally {
      setRevokingToken(null);
    }
  }, [fetchApiTokens]);

  const applySecurity = useCallback((data: SecuritySettings) => {
    setSecurity({
      mode: data.mode === "public" ? "public" : "internal",
      allowedCidrs: data.allowedCidrs ?? [],
      trustProxyHeaders: !!data.trustProxyHeaders,
    });
    setClientIp(data.clientIp ?? "");
    setClientAllowed(!!data.clientAllowed);
  }, []);

  const fetchSMSSettings = useCallback(async () => {
    if (smsSettingsReadPending.current) return;
    smsSettingsReadPending.current = true;
    setLoadingSMSSettings(true);
    setSMSOtpSettings(null);
    try {
      const data = await api<SMSSettings>("/settings/sms");
      setSMSAutoClear(data.autoClearModemStorage !== false);
      setSMSOtpSettings(parseSMSOtpSettings(data));
    } catch {
      message.error(t("短信存储设置加载失败"));
    } finally {
      smsSettingsReadPending.current = false;
      setLoadingSMSSettings(false);
    }
  }, [t]);

  const fetchSecurity = useCallback(async () => {
    setLoadingSecurity(true);
    try {
      applySecurity(await getSecuritySettings());
    } catch {
      message.error(t("访问策略加载失败"));
    } finally {
      setLoadingSecurity(false);
    }
  }, [applySecurity]);

  const fetchHTTPS = useCallback(async () => {
    setLoadingHTTPS(true);
    try {
      setHTTPSSettings(await api<HTTPSSettings>("/settings/https"));
    } catch (error) {
      message.error(apiMessage(error) || (lang === "zh" ? "HTTPS 配置加载失败" : "Failed to load HTTPS settings"));
    } finally {
      setLoadingHTTPS(false);
    }
  }, [lang]);

  const fetchDeveloperSettings = useCallback(async () => {
    setLoadingDeveloper(true);
    try {
      const data = await api<DeveloperSettings>("/settings/developer");
      setDeveloperSettings(data);
      setDeviceLimit(data.deviceLimit);
      setSMSHourlyLimit(data.smsHourlyLimit);
    } catch (error) {
      message.error(apiMessage(error) || (lang === "zh" ? "设备配额配置加载失败" : "Failed to load device quota settings"));
    } finally {
      setLoadingDeveloper(false);
    }
  }, [lang]);

  useEffect(() => {
    void fetchSystemInfo();
    void fetchSecurity();
    void fetchSMSSettings();
    void fetchApiTokens();
  }, [fetchSystemInfo, fetchSecurity, fetchSMSSettings, fetchApiTokens]);

  useEffect(() => {
    if (systemInfo.developer) {
      void fetchHTTPS();
      void fetchDeveloperSettings();
    } else {
      setHTTPSSettings(null);
      setDeveloperSettings(null);
      setDeviceLimit(5);
      setSMSHourlyLimit(10);
    }
  }, [systemInfo.developer, fetchHTTPS, fetchDeveloperSettings]);

  const onToggleHTTPS = useCallback(async (enabled: boolean) => {
    setSavingHTTPS(true);
    try {
      const data = await api<HTTPSSettings>("/settings/https", { method: "PUT", body: { enabled } });
      setHTTPSSettings(data);
      message.success(lang === "zh" ? (enabled ? "HTTPS 已开启，正在切换连接" : "HTTPS 已关闭，正在恢复 HTTP") : (enabled ? "HTTPS enabled; reconnecting" : "HTTPS disabled; returning to HTTP"));
      const target = enabled ? data.httpsUrl : data.httpUrl;
      window.setTimeout(() => window.location.replace(target + window.location.pathname + window.location.search + window.location.hash), 700);
    } catch (error) {
      message.error(apiMessage(error) || (lang === "zh" ? "HTTPS 配置保存失败" : "Failed to save HTTPS settings"));
      setSavingHTTPS(false);
    }
  }, [lang]);

  const onSaveDeviceLimit = useCallback(async () => {
    const maximum = developerSettings?.maxDeviceLimit ?? 10;
    if (!Number.isInteger(deviceLimit) || deviceLimit < 1 || deviceLimit > maximum) {
      message.error(lang === "zh" ? `设备配额必须是 1 到 ${maximum} 的整数` : `Device quota must be an integer between 1 and ${maximum}`);
      return;
    }
    setSavingDeveloper(true);
    try {
      const data = await api<DeveloperSettings>("/settings/developer", { method: "PUT", body: { deviceLimit } });
      setDeveloperSettings(data);
      setDeviceLimit(data.deviceLimit);
      message.success(lang === "zh" ? "设备配额已保存" : "Device quota saved");
    } catch (error) {
      message.error(apiMessage(error) || (lang === "zh" ? "设备配额保存失败" : "Failed to save device quota"));
    } finally {
      setSavingDeveloper(false);
    }
  }, [developerSettings, deviceLimit, lang]);

  const onSaveSMSHourlyLimit = useCallback(async () => {
    const maximum = developerSettings?.maxSmsHourlyLimit ?? 20;
    if (!Number.isInteger(smsHourlyLimit) || smsHourlyLimit < 1 || smsHourlyLimit > maximum) {
      message.error(lang === "zh" ? `短信发送限制必须是 1 到 ${maximum} 的整数` : `SMS limit must be an integer between 1 and ${maximum}`);
      return;
    }
    setSavingSMSLimit(true);
    try {
      const data = await api<DeveloperSettings>("/settings/developer", { method: "PUT", body: { smsHourlyLimit } });
      setDeveloperSettings(data);
      setSMSHourlyLimit(data.smsHourlyLimit);
      message.success(lang === "zh" ? "短信发送速率限制已保存" : "SMS rate limit saved");
    } catch (error) {
      message.error(apiMessage(error) || (lang === "zh" ? "短信发送速率限制保存失败" : "Failed to save SMS rate limit"));
    } finally {
      setSavingSMSLimit(false);
    }
  }, [developerSettings, smsHourlyLimit, lang]);

  const onToggleSMSAutoClear = useCallback(async (enabled: boolean) => {
    setSavingSMSSettings(true);
    try {
      const data = await api<SMSSettings>("/settings/sms", { method: "PUT", body: { autoClearModemStorage: enabled } });
      setSMSAutoClear(data.autoClearModemStorage !== false);
      message.success(enabled ? t("已开启模组短信自动清理") : t("已关闭模组短信自动清理"));
    } catch (error) {
      message.error(apiMessage(error) || t("短信存储设置保存失败"));
    } finally {
      setSavingSMSSettings(false);
    }
  }, [t]);

  const onUpdateSMSOtpCleanup = useCallback(async (patch: { enabled?: boolean; ttlMinutes?: number }) => {
    if (!smsOtpSettings || loadingSMSSettings || savingSMSOtp) return;
    setSavingSMSOtp(true);
    try {
      const body: Record<string, unknown> = {};
      if (patch.enabled !== undefined) body.autoDeleteOtpEnabled = patch.enabled;
      if (patch.ttlMinutes !== undefined) body.autoDeleteOtpTtlMinutes = patch.ttlMinutes;
      const data = await api<SMSSettings>("/settings/sms", { method: "PUT", body });
      const saved = parseSMSOtpSettings(data);
      setSMSOtpSettings(saved);
      if (!saved) {
        message.error(t("短信存储设置加载失败"));
        return;
      }
      if (patch.enabled !== undefined) {
        message.success(patch.enabled ? t("已开启验证码短信自动清理") : t("已关闭验证码短信自动清理"));
      } else {
        message.success(t("验证码保留时长已保存"));
      }
    } catch (error) {
      setSMSOtpSettings(null);
      message.error(apiMessage(error) || t("短信存储设置保存失败"));
    } finally {
      setSavingSMSOtp(false);
    }
  }, [smsOtpSettings, loadingSMSSettings, savingSMSOtp, t]);

  const onSaveSecurity = useCallback(async () => {
    setSavingSecurity(true);
    try {
      const data = await updateSecuritySettings({
        mode: security.mode,
        allowedCidrs: security.allowedCidrs.map((cidr) => cidr.trim()).filter(Boolean),
        trustProxyHeaders: security.trustProxyHeaders,
      });
      applySecurity(data);
      if (data.clientAllowed) {
        message.success(t("访问策略已保存"));
      } else {
        message.warning(t("访问策略已保存，但当前连接的来源 IP 已被拒绝"));
      }
    } catch (error) {
      message.error(apiMessage(error) || t("访问策略保存失败"));
    } finally {
      setSavingSecurity(false);
    }
  }, [security, applySecurity]);

  const onChangePassword = useCallback(async () => {
    if (password.newPassword !== password.confirmPassword) {
      message.error(t("两次输入的新密码不一致"));
      return;
    }
    setChangingPassword(true);
    try {
      await api("/settings/password", {
        method: "POST",
        body: {
          oldPassword: password.oldPassword,
          newPassword: password.newPassword,
          confirmPassword: password.confirmPassword,
        },
      });
      message.success(t("密码已更新，请重新登录"));
      setPassword(EMPTY_PASSWORD);
      // vocat 后端改密成功后会注销现有会话，需要重新登录
      window.setTimeout(() => void refresh(), 1200);
    } catch (error) {
      message.error(apiMessage(error) || t("密码更新失败"));
    } finally {
      setChangingPassword(false);
    }
  }, [password, refresh]);

  const onSaveNotifications = useCallback(async () => {
    if (savingNotif || !qqBindReady || loadingNotif || qqBindActionPending.current) return;
    // 绑定可能在下一次轮询前就已完成：从开始绑定到同步完结果之前都不允许保存，避免旧表单覆盖新绑定。
    if (startingQQBind || qqBotBindActive(qqBind)) {
      message.warning(t("QQ 机器人正在绑定，请完成或取消绑定后再保存"));
      return;
    }
    if (qqSyncPending || qqCancelPending) {
      message.warning(t("正在同步 QQ 机器人的绑定结果，请稍后再保存"));
      return;
    }
    setSavingNotif(true);
    try {
      // vocat 后端 PUT 成功即返回完整配置文档（参考实现返回 {applied, warning}）
      const data = await api<NotificationSettings>("/settings/notifications", {
        method: "PUT",
        body: buildNotificationsPayload(forms, clearedChannels),
      });
      setForms(formsFromNotifications(data));
      setClearedChannels([]);
      message.success(t("通知配置已保存"));
    } catch (error) {
      message.error(apiMessage(error) || t("通知配置保存失败"));
    } finally {
      setSavingNotif(false);
    }
  }, [forms, clearedChannels, savingNotif, loadingNotif, qqBindReady, qqSyncPending, qqCancelPending, startingQQBind, qqBind]);

  const onTestMeow = async () => {
    setTestingMeow(true);
    try {
      await api("/settings/notifications/meow/test", { method: "POST", body: buildMeowPayload(forms.meow) });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("MeoW 测试失败"));
    } finally {
      setTestingMeow(false);
    }
  };

  const onTestQQBot = async () => {
    setTestingQQBot(true);
    try {
      await api("/settings/notifications/qqbot/test", { method: "POST", body: buildQQBotPayload(forms.qqbot) });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("QQ 机器人测试失败"));
    } finally {
      setTestingQQBot(false);
    }
  };

  const onBindQQBot = async (mode: QQBotBindMode) => {
    if (!qqBindReady || loadingNotif || savingNotif || qqSyncPending || qqCancelPending ||
      qqBotBindActive(qqBind) || qqBindActionPending.current) return;
    qqBindActionPending.current = true;
    qqBindGeneration.current++;
    setStartingQQBind(true);
    try {
      // 扫码不需要已有凭据；表单中的代理等设置仍随请求提交。
      const state = await api<QQBotBindState>("/settings/notifications/qqbot/bind", {
        method: "POST",
        body: { ...buildQQBotPayload(forms.qqbot), mode },
      });
      setQQBind(state);
    } catch (error) {
      // 服务器明确拒绝（返回了带错误码的响应）时没有开始绑定，直接提示。
      // 只有没收到服务器响应（网络中断，或代理超时等不带错误码的 5xx）时，绑定才可能已在服务器上开始：
      // 查询一次，若仍在进行则接管并继续轮询，不再提示错误。
      const unanswered = !(error instanceof ApiError) || (error.status >= 500 && !error.code);
      if (unanswered) {
        try {
          const state = await api<QQBotBindState | null>("/settings/notifications/qqbot/bind");
          if (qqBotBindActive(state) || state?.status === "bound") {
            setQQBind(state);
            if (state?.status === "bound") setQQSyncPending(true);
            return;
          }
        } catch {
          // 查询也失败时按开始失败处理，绑定会在有效期结束后自动停止。
        }
      }
      message.error(apiMessage(error) || t("无法开始绑定"));
    } finally {
      qqBindActionPending.current = false;
      setStartingQQBind(false);
    }
  };

  const onCancelQQBind = async () => {
    if (!qqBind?.id || qqBindActionPending.current) return;
    const id = qqBind.id;
    qqBindActionPending.current = true;
    qqBindGeneration.current++;
    // 先更新界面（例如从扫码切换到手动绑定时立即生效），再通知服务器停止，并确认服务器的实际状态。
    setQQBind(null);
    setQQCancelPending(true);
    try {
      let status: QQBotBindState["status"] | undefined;
      try {
        status = (await api<{ status: QQBotBindState["status"] }>(
          `/settings/notifications/qqbot/bind?id=${encodeURIComponent(id)}`, { method: "DELETE" },
        ))?.status;
      } catch (error) {
        message.error(apiMessage(error) || t("取消绑定失败"));
      }
      // 绑定已在取消前完成：同步已保存的接收方。
      if (status === "bound") {
        setQQSyncPending(true);
        return;
      }
      if (status) return;
      // 取消请求失败：服务器可能仍在绑定，持续查询直到拿到实际状态，再继续轮询或同步结果。
      while (!pageUnmounted.current) {
        try {
          const state = await api<QQBotBindState | null>("/settings/notifications/qqbot/bind");
          setQQBind(state ?? null);
          if (state?.status === "bound") setQQSyncPending(true);
          return;
        } catch {
          await new Promise(resolve => window.setTimeout(resolve, 2000));
        }
      }
    } finally {
      qqBindActionPending.current = false;
      setQQCancelPending(false);
    }
  };

  // 绑定进行中时轮询状态。上一次请求结束后才发下一次，避免过期的响应覆盖新状态。
  const qqBindPolling = qqBotBindActive(qqBind) && !qqCancelPending && !startingQQBind;
  useEffect(() => {
    if (!qqBindPolling) return;
    let stopped = false;
    let timer: number | undefined;
    const generation = qqBindGeneration.current;
    const poll = async () => {
      try {
        const state = await api<QQBotBindState | null>("/settings/notifications/qqbot/bind");
        if (stopped || generation !== qqBindGeneration.current) return;
        setQQBind(state);
        if (state) {
          if (state.status === "bound") {
            setQQSyncPending(true);
            message.success(t("已绑定 QQ 机器人"));
            return;
          }
        }
      } catch {
        // 下一次轮询重试。
      }
      if (!stopped) timer = window.setTimeout(poll, 2000);
    };
    timer = window.setTimeout(poll, 2000);
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, [qqBindPolling, qqBind?.id]);

  // 绑定成功后只刷新 QQ 机器人的凭据和接收方，不覆盖其他未保存的修改；失败时持续重试。
  useEffect(() => {
    if (!qqSyncPending) return;
    let stopped = false;
    let timer: number | undefined;
    const sync = async () => {
      try {
        const data = await api<NotificationSettings>("/settings/notifications");
        if (stopped) return;
        const saved = formsFromNotifications(data || {}).qqbot;
        setForms(prev => ({
          ...prev,
          qqbot: {
            ...prev.qqbot,
            // 完成绑定后服务器已启用该通道。
            enabled: saved.enabled,
            appId: saved.appId,
            appSecret: saved.appSecret,
            targetOpenid: saved.targetOpenid,
          },
        }));
        // 绑定已写入新凭据：撤销尚未保存的“清空配置”，否则保存时会清掉刚绑定的 AppSecret。
        setClearedChannels(prev => prev.filter(channel => channel !== "qqbot"));
        setQQSyncPending(false);
      } catch {
        if (!stopped) timer = window.setTimeout(sync, 2000);
      }
    };
    void sync();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
    };
  }, [qqSyncPending]);

  const onTestWebhook = useCallback(async () => {
    setTestingWebhook(true);
    try {
      // vocat 后端测试成功返回 {channel, success, tested_at}，失败直接抛 ApiError
      await api("/settings/notifications/webhook/test", {
        method: "POST",
        body: buildWebhookPayload(forms.webhook, true),
      });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("Webhook 测试失败"));
    } finally {
      setTestingWebhook(false);
    }
  }, [forms.webhook]);

  const onTestBark = useCallback(async () => {
    setTestingBark(true);
    try {
      await api("/settings/notifications/bark/test", {
        method: "POST",
        body: buildBarkPayload(forms.bark, true, clearedChannels.includes("bark")),
      });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("Bark 测试失败"));
    } finally {
      setTestingBark(false);
    }
  }, [forms.bark, clearedChannels]);

  const onTestEmail = useCallback(async () => {
    setTestingEmail(true);
    try {
      await api("/settings/notifications/email/test", {
        method: "POST",
        body: buildEmailPayload(forms.email, true),
      });
      message.success(t("测试邮件已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("Email 测试失败"));
    } finally {
      setTestingEmail(false);
    }
  }, [forms.email]);

  const onTestWecom = useCallback(async () => {
    setTestingWecom(true);
    try {
      await api("/settings/notifications/wecom/test", {
        method: "POST",
        body: buildWecomPayload(forms.wecom, true),
      });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("企业微信消息推送测试失败"));
    } finally {
      setTestingWecom(false);
    }
  }, [forms.wecom]);

  const onTestLark = useCallback(async () => {
    setTestingLark(true);
    try {
      await api("/settings/notifications/lark/test", {
        method: "POST",
        body: buildLarkPayload(forms.lark, true),
      });
      message.success(t("测试通知已发送"));
    } catch (error) {
      message.error(apiMessage(error) || t("飞书 / Lark 群机器人通知测试失败"));
    } finally {
      setTestingLark(false);
    }
  }, [forms.lark]);

  const onCheckUpdate = useCallback(async () => {
    setCheckingUpdate(true);
    try {
      // vocat 后端返回 {available, version, message}（参考实现是 has_update 等）
      const data = await api<{ available?: boolean; version?: string; message?: string; is_docker?: boolean }>("/system/update/check");
      const info: UpdateInfo = {
        hasUpdate: !!data?.available,
        latestVersion: data?.version,
        releaseNote: data?.message,
        isDocker: !!data?.is_docker,
      };
      setUpdateInfo(info);
      if (!info.hasUpdate) message.info(data?.message || t("当前已是最新版本"));
    } catch (error) {
      message.error(apiMessage(error) || t("检查更新失败"));
    } finally {
      setCheckingUpdate(false);
    }
  }, []);

  const onApplyUpdate = useCallback(async () => {
    if (!updateInfo) return;
    if (updateInfo.isDocker) {
      await confirmDialog(
        lang === "zh"
          ? "检测到当前系统运行在 Docker 环境下。不建议在容器内直接执行文件热替换，请拉取最新镜像（如 docker pull vocat:latest）并重启容器来完成升级！"
          : "The system is running inside Docker. In-place binary replacement is not recommended; pull the latest image (e.g. docker pull vocat:latest) and restart the container to upgrade!",
        t("环境警告"),
        { confirmText: t("知道了"), type: "warning" },
      );
      return;
    }
    const confirmed = await confirmDialog(
      <div>
        <div>
            {lang === "zh"
              ? `最新版本：${updateInfo.latestVersion}，确定要现在更新并重启服务吗？`
              : `Latest version: ${updateInfo.latestVersion}. Update and restart the service now?`}
          </div>
        {updateInfo.releaseNote ? (
          <pre className="mt-2 max-h-48 overflow-y-auto whitespace-pre-wrap rounded-md bg-black/5 p-2 text-xs dark:bg-white/10">
            {updateInfo.releaseNote}
          </pre>
        ) : null}
      </div>,
      t("应用更新"),
      { confirmText: t("立即更新"), cancelText: t("取消"), type: "warning" },
    );
    if (!confirmed) return;
    setApplyingUpdate(true);
    try {
      const data = await api<{ message?: string; reauthenticationRequired?: boolean }>("/system/update/apply", { method: "POST", body: {} });
      message.success(data?.message || t("正在更新..."));
      window.setTimeout(() => {
        if (data?.reauthenticationRequired) window.location.replace("/login");
        else window.location.reload();
      }, 1500);
    } catch (e) {
      message.error(e instanceof Error ? e.message : t("应用更新失败"));
    } finally {
      setApplyingUpdate(false);
    }
  }, [updateInfo]);

  return (
    <div className="mx-auto max-w-5xl">
      <PageHeader title={t("系统设置")} subtitle={t("管理网关参数与运行信息")} />
      <div className="grid grid-cols-1 gap-4 sm:gap-8 lg:grid-cols-2">
        <SecurityCard
          value={password}
          onChange={(patch) => setPassword((prev) => ({ ...prev, ...patch }))}
          loading={changingPassword}
          onSubmit={onChangePassword}
        />
        <SystemInfoCard
          info={systemInfo}
          updateInfo={updateInfo}
          checkingUpdate={checkingUpdate}
          applyingUpdate={applyingUpdate}
          onCheckUpdate={onCheckUpdate}
          onApplyUpdate={onApplyUpdate}
        />

        <NetworkAccessCard
          value={security}
          clientIp={clientIp}
          clientAllowed={clientAllowed}
          loading={loadingSecurity}
          saving={savingSecurity}
          onChange={(patch) => setSecurity((prev) => ({ ...prev, ...patch }))}
          onSave={onSaveSecurity}
        />
        <ApiTokensCard
          tokens={apiTokens}
          loading={loadingTokens}
          error={tokensError}
          revoking={revokingToken}
          onRevoke={(name) => void onRevokeApiToken(name)}
          onRefresh={() => void fetchApiTokens()}
        />
        <VoWiFiMTUCard />
        <SMSAutoClearCard
          enabled={smsAutoClear}
          loading={loadingSMSSettings}
          saving={savingSMSSettings}
          onToggle={onToggleSMSAutoClear}
        />
        <SMSOtpCleanupCard
          settings={smsOtpSettings}
          loading={loadingSMSSettings}
          saving={savingSMSOtp}
          onRetry={fetchSMSSettings}
          onToggle={(enabled) => void onUpdateSMSOtpCleanup({ enabled })}
          onTtlChange={(ttlMinutes) => void onUpdateSMSOtpCleanup({ ttlMinutes })}
        />

        {systemInfo.developer ? (
          <>
            <HTTPSCard
              value={httpsSettings}
              loading={loadingHTTPS}
              saving={savingHTTPS}
              onToggle={onToggleHTTPS}
            />
            <DeviceQuotaCard
              value={developerSettings}
              limit={deviceLimit}
              loading={loadingDeveloper}
              saving={savingDeveloper}
              onLimitChange={setDeviceLimit}
              onSave={onSaveDeviceLimit}
            />
            <SMSRateLimitCard
              value={developerSettings}
              limit={smsHourlyLimit}
              loading={loadingDeveloper}
              saving={savingSMSLimit}
              onLimitChange={setSMSHourlyLimit}
              onSave={onSaveSMSHourlyLimit}
            />
            <PluginsCard />
          </>
        ) : null}

        <div className="notify-card ui-card group relative overflow-hidden p-4 sm:p-8 lg:col-span-2">
          <CardDecor />
          <div className="relative z-10 mb-5 flex flex-col gap-3 sm:mb-6 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
            <div className="flex min-w-0 items-center gap-3">
              <CardIcon>
                <AlertRegular className="text-[24px]" />
              </CardIcon>
              <CardTitle title={t("通知")} subtitle={t("Telegram / Bark / Email / Pushplus / Webhook / 企业微信 / 飞书 / Lark 群机器人 / MeoW / QQ 机器人")} />
            </div>
            <Button variant="primary" loading={savingNotif} disabled={loadingNotif || !qqBindReady || startingQQBind || qqCancelPending || qqSyncPending || qqBotBindActive(qqBind)} onClick={onSaveNotifications} className="!border-0 w-full justify-center sm:w-auto" icon={<CheckmarkRegular />}>
              {t("保存通知配置")}
            </Button>
          </div>
          {loadingNotif ? (
            <div className="p-6 text-sm text-gray-500 dark:text-gray-400">{t("正在加载通知配置…")}</div>
          ) : (
            <fieldset disabled={savingNotif} className="relative z-10 min-w-0 w-full overflow-hidden">
              <SegmentedTabs tabs={NOTIFY_TABS.map((tab) => ({ ...tab, label: t(tab.label) }))} value={activeTab} onChange={setActiveTab} />
              {activeTab === "meow" ? <MeowTab value={forms.meow} onChange={(p) => updateChannel("meow", p)} testing={testingMeow} onTest={onTestMeow} /> : null}
              {activeTab === "qqbot" ? <QQBotTab onClear={() => void clearChannel("qqbot")} value={forms.qqbot} onChange={(p) => updateChannel("qqbot", p)} testing={testingQQBot} onTest={onTestQQBot} bind={qqBind} binding={startingQQBind || qqCancelPending || !qqBindReady} syncing={qqSyncPending} onBind={(mode) => void onBindQQBot(mode)} onCancelBind={() => void onCancelQQBind()} /> : null}
              {activeTab === "telegram" ? (
                <TelegramTab onClear={() => void clearChannel("telegram")} value={forms.telegram} onChange={(p) => updateChannel("telegram", p)} />
              ) : null}
              {activeTab === "bark" ? (
                <BarkTab value={forms.bark} onChange={(p) => updateChannel("bark", p)} testing={testingBark} onTest={onTestBark}
                  onClearKey={() => void clearChannel("bark")} clearingKey={clearedChannels.includes("bark")}
                  devices={devices} devicesFailed={devicesFailed} />
              ) : null}
              {activeTab === "email" ? (
                <EmailTab onClear={() => void clearChannel("email")} value={forms.email} onChange={(p) => updateChannel("email", p)} testing={testingEmail} onTest={onTestEmail} />
              ) : null}
              {activeTab === "pushplus" ? (
                <PushplusTab value={forms.pushplus} onChange={(p) => updateChannel("pushplus", p)} />
              ) : null}
              {activeTab === "webhook" ? (
                <WebhookTab
                  value={forms.webhook}
                  onChange={(p) => updateChannel("webhook", p)}
                  testing={testingWebhook}
                  onTest={onTestWebhook}
                />
              ) : null}
              {activeTab === "wecom" ? (
                <WecomTab value={forms.wecom} onChange={(p) => updateChannel("wecom", p)} testing={testingWecom} onTest={onTestWecom} />
              ) : null}
              {activeTab === "lark" ? (
                <LarkTab value={forms.lark} onChange={(p) => updateChannel("lark", p)} testing={testingLark} onTest={onTestLark} />
              ) : null}
              <NotificationDeviceScope value={forms[activeTab as keyof NotifyForms].deviceIds} devices={devices} failed={devicesFailed}
                onChange={deviceIds => updateChannel(activeTab as keyof NotifyForms, { deviceIds })} />
            </fieldset>
          )}
        </div>
        <SSOCard />
      </div>
    </div>
  );
}
