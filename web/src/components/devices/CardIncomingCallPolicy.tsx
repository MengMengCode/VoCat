import { useEffect, useId, useRef, useState } from "react";
import { api, apiMessage } from "../../api";
import { useI18n } from "../../lib/i18n";
import { incomingCallActionLabels } from "../../lib/incomingCalls";
import type { IncomingCallAction, IncomingCallPolicy } from "../../types";
import { Button, message } from "../ui";

export function CardIncomingCallPolicy({ iccid }: { iccid: string }) {
  const { t } = useI18n();
  const labelID = useId();
  const helpID = useId();
  const [savedAction, setSavedAction] = useState<IncomingCallAction | null>(null);
  const [draft, setDraft] = useState<IncomingCallAction>("ignore");
  const [failed, setFailed] = useState(false);
  const [saving, setSaving] = useState(false);
  const [reload, setReload] = useState(0);
  const requests = useRef<AbortController | null>(null);
  const path = `/cards/${encodeURIComponent(iccid)}/incoming-call-policy`;

  useEffect(() => {
    const controller = new AbortController();
    requests.current = controller;
    setSavedAction(null);
    setFailed(false);
    void api<IncomingCallPolicy>(path, { signal: controller.signal, cache: "no-store" })
      .then((policy) => {
        if (controller.signal.aborted) return;
        setSavedAction(policy.incomingCallAction);
        setDraft(policy.incomingCallAction);
      })
      .catch(() => {
        if (!controller.signal.aborted) setFailed(true);
      });
    return () => controller.abort();
  }, [path, reload]);

  async function save() {
    const signal = requests.current?.signal;
    if (!signal || signal.aborted || saving || savedAction === null || draft === savedAction) return;
    setSaving(true);
    try {
      const policy = await api<IncomingCallPolicy>(path, {
        method: "PUT",
        body: { incomingCallAction: draft },
        signal,
      });
      if (signal.aborted) return;
      setSavedAction(policy.incomingCallAction);
      setDraft(policy.incomingCallAction);
      message.success(t("来电策略已保存"));
    } catch (error) {
      if (!signal.aborted) message.error(apiMessage(error) || t("来电策略保存失败"));
    } finally {
      if (!signal.aborted) setSaving(false);
    }
  }

  return (
    <div className="ui-panel-muted p-3">
      <label htmlFor={labelID} className="block text-sm font-semibold text-gray-800 dark:text-gray-100">
        {t("来电策略")}
      </label>
      <p id={helpID} className="mb-3 mt-1 text-xs leading-5 text-gray-500 dark:text-gray-400">
        {t("按 SIM 保存。VoWiFi 来电可直接录音。蜂窝来电需模组支持硬件内录，或在设备配置中设置通话下行音频输入。")}
      </p>
      {failed ? (
        <div role="alert" className="flex items-center gap-2 text-xs text-orange-600 dark:text-orange-400">
          {t("策略加载失败")}
          <Button variant="text" size="small" onClick={() => setReload((value) => value + 1)}>{t("重试")}</Button>
        </div>
      ) : (
        <div className="flex items-center gap-2">
          <select
            id={labelID}
            aria-describedby={helpID}
            disabled={savedAction === null || saving}
            value={savedAction === null ? "" : draft}
            onChange={(event) => setDraft(event.target.value as IncomingCallAction)}
            className="h-8 min-w-0 flex-1 rounded-lg border border-[#dcdfe6] bg-white px-2 text-sm text-gray-900 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[#0ea5e9]/50 disabled:opacity-60 dark:border-white/15 dark:bg-[#1c1c22] dark:text-gray-100 sm:flex-none"
          >
            {savedAction === null && <option value="">{t("加载中...")}</option>}
            {Object.entries(incomingCallActionLabels).map(([action, label]) => (
              <option key={action} value={action}>{t(label)}</option>
            ))}
          </select>
          <Button variant="primary" className="shrink-0" loading={saving} disabled={savedAction === null || draft === savedAction} onClick={() => void save()}>
            {t("保存")}
          </Button>
        </div>
      )}
    </div>
  );
}
