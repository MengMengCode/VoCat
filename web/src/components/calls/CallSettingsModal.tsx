import { useEffect, useState } from "react";
import { api } from "../../api";
import { useI18n } from "../../lib/i18n";
import { Button, Input, Modal, Spinner, Switch, message } from "../ui";

interface CallSettings {
  audioRetentionDays: number;
  historyRetentionDays: number;
  deleteAfterTranscription: boolean;
  transcriptionEnabled: boolean;
  cloudflareAccountId: string;
  hasCloudflareToken: boolean;
}

function validDays(value: number) {
  return Number.isInteger(value) && value >= 0 && value <= 3650;
}

// Never offer to save cleanup settings based on a partial or failed read.
function validSettings(data: CallSettings) {
  return data && validDays(data.audioRetentionDays) && validDays(data.historyRetentionDays)
    && typeof data.deleteAfterTranscription === "boolean" && typeof data.transcriptionEnabled === "boolean"
    && typeof data.cloudflareAccountId === "string" && typeof data.hasCloudflareToken === "boolean";
}

export function CallSettingsModal({ onClose, onSaved }: { onClose: () => void; onSaved: () => void }) {
  const { t } = useI18n();
  const [attempt, setAttempt] = useState(0);
  const [saved, setSaved] = useState<CallSettings | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [saveFailed, setSaveFailed] = useState(false);
  const [saving, setSaving] = useState(false);
  const [audioDays, setAudioDays] = useState("");
  const [historyDays, setHistoryDays] = useState("");
  const [enabled, setEnabled] = useState(false);
  const [removeAudio, setRemoveAudio] = useState(false);
  const [clearCredentials, setClearCredentials] = useState(false);
  const [account, setAccount] = useState("");
  const [token, setToken] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    setLoadFailed(false);
    api<CallSettings>("/calls/settings", { cache: "no-store", signal: controller.signal }).then((data) => {
      if (controller.signal.aborted) return;
      if (!validSettings(data)) {
        setLoadFailed(true);
        return;
      }
      setSaved(data);
      setAudioDays(String(data.audioRetentionDays));
      setHistoryDays(String(data.historyRetentionDays));
      setEnabled(data.transcriptionEnabled);
      setRemoveAudio(data.deleteAfterTranscription);
      setAccount(data.cloudflareAccountId);
    }).catch(() => {
      if (!controller.signal.aborted) setLoadFailed(true);
    });
    return () => controller.abort();
  }, [attempt]);

  const accountId = account.trim();
  const reuseToken = saved?.hasCloudflareToken && accountId === saved.cloudflareAccountId;
  const daysValid = [audioDays, historyDays].every((value) => /^\d+$/.test(value) && validDays(Number(value)));
  const accountValid = /^[0-9a-f]{32}$/i.test(accountId);
  const tokenValid = token.trim() ? /^[A-Za-z0-9_.-]{1,512}$/.test(token.trim()) : reuseToken;
  const canSave = saved && daysValid && (!enabled || (accountValid && tokenValid));

  async function save() {
    if (!saved || !canSave || saving) return;
    setSaving(true);
    setSaveFailed(false);
    try {
      await api<CallSettings>("/calls/settings", {
        method: "PUT",
        body: {
          audioRetentionDays: Number(audioDays),
          historyRetentionDays: Number(historyDays),
          deleteAfterTranscription: removeAudio,
          transcriptionEnabled: enabled,
          cloudflareAccountId: enabled ? accountId : clearCredentials ? "" : saved.cloudflareAccountId,
          ...(enabled && token.trim() ? { cloudflareToken: token.trim() } : {}),
        },
      });
      message.success(t("语音设置已保存"));
      onSaved();
    } catch {
      // A server error could contain credentials. Only show a local message.
      setSaveFailed(true);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Modal open title={t("语音设置")} onClose={() => { if (!saving) onClose(); }} showClose={!saving} closeOnOverlay={false}
      footer={(
        <>
          <Button disabled={saving} onClick={onClose}>{t("取消")}</Button>
          <Button variant="primary" loading={saving} disabled={!canSave} onClick={() => void save()}>{t("保存")}</Button>
        </>
      )}>
      {loadFailed ? (
        <div role="alert" className="flex items-center justify-between gap-3 py-4 text-sm">
          {t("语音设置加载失败")}
          <Button onClick={() => setAttempt((n) => n + 1)}>{t("重试")}</Button>
        </div>
      ) : !saved ? (
        <div role="status" className="flex items-center justify-center gap-2 py-8 text-sm"><Spinner />{t("加载中...")}</div>
      ) : (
        <fieldset disabled={saving} className="min-w-0 space-y-5 text-sm">
          <div className="space-y-3">
            <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("保留期限适用于所有设备的已有和新增记录，系统每分钟检查一次。")}</p>
            <div className="grid gap-3 sm:grid-cols-2">
              {([
                ["录音保留天数", audioDays, setAudioDays],
                ["来电记录保留天数", historyDays, setHistoryDays],
              ] as const).map(([label, value, setValue]) => (
                <label key={label} className="block space-y-2">
                  <span className="font-semibold">{t(label)}</span>
                  <Input type="number" min={0} max={3650} step={1} required aria-label={t(label)}
                    value={value} onChange={(event) => setValue(event.target.value)} />
                </label>
              ))}
            </div>
            <div className="space-y-1 text-xs leading-5 text-gray-500 dark:text-gray-400">
              <p className={daysValid ? "" : "text-red-600 dark:text-red-400"}>{t("填写 1 至 3650 的整数，0 表示永久保留。")}</p>
              <p>{t("录音到期后保留转写文本。来电记录到期后，录音和转写文本也会一并删除，无法恢复。")}</p>
              {daysValid && Number(historyDays) > 0 && (!Number(audioDays) || Number(historyDays) < Number(audioDays)) && (
                <p className="font-medium text-amber-700 dark:text-amber-300">{t("按当前设置，录音会随来电记录提前清除。")}</p>
              )}
            </div>
          </div>
          <div className="space-y-3 border-t border-gray-200 pt-4 dark:border-white/10">
            <div className="flex items-center justify-between gap-3">
              <span className="font-semibold">{t("在线转写")}</span>
              <Switch checked={enabled} ariaLabel={t("在线转写")} onChange={(next) => {
                setEnabled(next);
                setClearCredentials(false);
                setAccount(saved.cloudflareAccountId);
                setToken("");
              }} />
            </div>
            <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">
              {t("开启后，仅将新来电的录音发送至 Cloudflare Workers AI，使用 Whisper large-v3-turbo 转写。不会附带来电号码。")}
            </p>
            {enabled && (
              <div className="ui-surface-muted space-y-3 rounded-xl border border-gray-100 p-4 dark:border-white/10">
                <label className="block space-y-1.5">
                  <span className="font-medium">{t("Cloudflare 账户 ID")}</span>
                  <Input aria-label={t("Cloudflare 账户 ID")} autoComplete="off" spellCheck={false} autoCapitalize="none"
                    value={account} onChange={(event) => { setAccount(event.target.value); setToken(""); }} />
                </label>
                <p className="text-xs text-gray-500 dark:text-gray-400">{t("账户 ID 为 32 位十六进制字符。更换账户后，请重新填写令牌。")}</p>
                <label className="block space-y-1.5">
                  <span className="font-medium">{t("Cloudflare API 令牌")}</span>
                  <Input type="password" aria-label={t("Cloudflare API 令牌")} autoComplete="new-password" spellCheck={false}
                    value={token} onChange={(event) => setToken(event.target.value)} />
                </label>
                {!token.trim() && reuseToken && <p className="text-xs text-gray-500 dark:text-gray-400">{t("已保存令牌，留空可继续使用。")}</p>}
                {!!token.trim() && !tokenValid && <p role="alert" className="text-xs text-red-600 dark:text-red-400">{t("请检查 API 令牌格式。")}</p>}
              </div>
            )}
            {!enabled && (saved.cloudflareAccountId || saved.hasCloudflareToken) && (
              <div className="flex items-center justify-between gap-3">
                <span>{t("同时清除已保存的账户和令牌")}</span>
                <Switch checked={clearCredentials} onChange={setClearCredentials} ariaLabel={t("同时清除已保存的账户和令牌")} />
              </div>
            )}
          </div>
          <div className="flex items-start justify-between gap-3">
            <div className="space-y-1">
              <p className="font-semibold">{t("转写成功后自动删除录音")}</p>
              <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">{t("仅在转写文本保存成功时删除原始录音。转写失败的录音仍按保留期限保存。")}</p>
            </div>
            <Switch ariaLabel={t("转写成功后自动删除录音")} checked={removeAudio} onChange={setRemoveAudio} />
          </div>
          {saveFailed && <p role="alert" className="text-sm text-red-600 dark:text-red-400">{t("语音设置保存失败，请检查设置后重试。")}</p>}
        </fieldset>
      )}
    </Modal>
  );
}
