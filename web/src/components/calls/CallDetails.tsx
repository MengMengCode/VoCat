import { useState } from "react";
import { ArrowLeftRegular, CallInboundRegular, CopyRegular, DeleteRegular, MicRegular } from "@fluentui/react-icons";
import { ApiError } from "../../api";
import { Button, Tag, confirmDialog, message } from "../ui";
import type { TagType } from "../ui/Tag";
import { copyText } from "../devices/shared";
import { useI18n } from "../../lib/i18n";
import { incomingCallActionLabels } from "../../lib/incomingCalls";
import type { IncomingCall } from "../../types";
import { CallRecording } from "./CallRecording";
import type { CallDeletion } from "./useCallHistory";

const statusLabels: Record<IncomingCall["status"], { label: string; tone: TagType }> = {
  received: { label: "收到来电", tone: "info" },
  rejected: { label: "已拒接", tone: "info" },
  recording: { label: "录音中", tone: "primary" },
  recorded: { label: "已录音", tone: "success" },
  canceled: { label: "对方已取消", tone: "info" },
  unsupported: { label: "不支持此操作", tone: "warning" },
  failed: { label: "处理失败", tone: "danger" },
};

export function callStatus(call: IncomingCall): { label: string; tone: TagType } {
  if (call.status === "recorded" && !call.hasAudio) return { label: "录音已清除", tone: "info" };
  return statusLabels[call.status];
}

function Transcript({ call }: { call: IncomingCall }) {
  const { t } = useI18n();
  const status = call.transcriptionStatus;
  if (!status && !call.transcript) return null;
  const text = call.transcript?.trim();
  const hint = status === "pending" ? "等待转写"
    : status === "processing" ? "正在转写…"
    : status === "failed" ? (call.hasAudio ? "转写失败，录音仍按保留期限保存。" : "转写失败。")
    : "未识别到语音。";
  return (
    <div>
      <div className="mb-2 flex items-center justify-between gap-3">
        <h4 className="text-sm font-bold text-gray-900 dark:text-gray-100">{t("转写文本")}</h4>
        {text && (
          <Button size="small" variant="text" icon={<CopyRegular />} onClick={() => void copyText(text, t("已复制"))}>
            {t("复制文本")}
          </Button>
        )}
      </div>
      {text
        ? <p dir="auto" className="whitespace-pre-wrap text-sm leading-6 text-gray-800 [overflow-wrap:anywhere] dark:text-gray-200">{text}</p>
        : <p role="status" className="text-sm text-gray-500 dark:text-gray-400">{t(hint)}</p>}
    </div>
  );
}

export function CallDetails({ call, deviceLabel, onBack, onDelete }: {
  call: IncomingCall;
  deviceLabel: string;
  onBack?: () => void;
  onDelete: (id: number, target: CallDeletion) => Promise<void>;
}) {
  const { lang, t } = useI18n();
  const [deleting, setDeleting] = useState<CallDeletion | null>(null);
  const busy = call.status === "recording" || (call.status === "received" && call.action !== "ignore");
  const status = callStatus(call);
  const received = new Date(call.receivedAt).toLocaleString(lang === "zh" ? "zh-CN" : "en-US", { dateStyle: "medium", timeStyle: "medium" });

  async function requestDeletion(target: CallDeletion) {
    if (busy || deleting) return;
    const audioOnly = target === "audio";
    const confirmed = await confirmDialog(
      <div className="space-y-2">
        <div className="text-xs [overflow-wrap:anywhere]">
          <bdi>{deviceLabel}</bdi> · <bdi>{call.caller || t("未知号码")}</bdi>
          <div className="tabular-nums">{received}</div>
        </div>
        <p>{audioOnly
          ? t("仅删除这段录音，通话记录和已保存的转写文本会保留。录音删除后无法恢复。")
          : t("这条通话记录及其录音和转写文本将一并删除，无法恢复。")}</p>
        {(call.transcriptionStatus === "pending" || call.transcriptionStatus === "processing") && (
          <p>{t("转写任务将取消，已发送的音频无法撤回。")}</p>
        )}
      </div>,
      t(audioOnly ? "删除这段录音？" : "删除这条通话记录？"),
      { type: "danger", confirmText: t("删除"), cancelText: t("取消") },
    );
    if (!confirmed) return;
    setDeleting(target);
    try {
      await onDelete(call.id, target);
      message.success(t(audioOnly ? "录音已删除" : "通话记录已删除"));
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        message.warning(t("这通来电仍在处理中，请稍后再删除。"));
      } else if (error instanceof ApiError && error.status === 404) {
        message.info(t("这条记录或录音已被清除。"));
      } else {
        message.error(t(audioOnly ? "删除录音失败" : "删除通话记录失败"));
      }
    } finally {
      setDeleting(null);
    }
  }

  const deleteButton = (target: CallDeletion) => !busy && (
    <Button size="small" variant="text" className="!h-8 !px-1 !text-red-600 dark:!text-red-400"
      icon={<DeleteRegular className="text-base" />} loading={deleting === target} disabled={!!deleting}
      onClick={() => void requestDeletion(target)}>
      {t(target === "audio" ? "删除录音" : "删除通话记录")}
    </Button>
  );
  const fields = [
    [t("接收设备"), deviceLabel],
    ...(deviceLabel !== call.deviceId ? [[t("设备 ID"), call.deviceId]] : []),
    [t("来电网络"), call.environment === "vowifi" ? "VoWiFi" : t("基站直连")],
    [t("来电策略"), t(incomingCallActionLabels[call.action])],
    ["ICCID", call.iccid || "—"],
  ];
  const reason = {
    recording: "通话结束后即可播放录音。",
    canceled: "对方在接听前挂断了电话。",
    unsupported: "当前设备或网络不支持这项来电策略。",
    rejected: "已按卡片策略拒接本次来电。",
    failed: call.action === "record" ? "未能保存本次来电的录音。" : "未能完成本次来电处理。",
    received: call.action === "ignore" ? "已按卡片策略仅记录本次来电。" : "正在处理本次来电。",
    recorded: "原始录音已清除，无法播放或下载。",
  }[call.status];

  return (
    <section aria-label={t("来电详情")} className="sms-detail-scroll min-w-0 overflow-auto">
      {onBack && (
        <div className="border-b border-gray-100 px-2 py-2 dark:border-white/10">
          <Button variant="text" icon={<ArrowLeftRegular />} onClick={onBack}>{t("返回")}</Button>
        </div>
      )}
      <div className="flex items-start justify-between gap-3 border-b border-gray-100 p-3.5 dark:border-white/10 sm:p-5">
        <div className="min-w-0">
          <div className="flex items-center gap-1">
            <h3 className="break-all text-lg font-extrabold leading-6 text-gray-900 dark:text-white" dir="auto">
              {call.caller || t("未知号码")}
            </h3>
            {call.caller && (
              <Button variant="text" size="small" className="!px-1 !text-gray-400"
                icon={<CopyRegular className="text-base" />} title={t("复制号码")} aria-label={t("复制号码")}
                onClick={() => void copyText(call.caller, t("已复制"))} />
            )}
          </div>
          <time dateTime={call.receivedAt} className="mt-1 block text-xs tabular-nums text-gray-500 dark:text-gray-400">
            {received}
          </time>
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1">
          <Tag type={status.tone}>{t(status.label)}</Tag>
          {deleteButton("record")}
        </div>
      </div>
      <div className="space-y-5 p-3.5 sm:space-y-6 sm:p-5">
        {call.hasAudio
          ? <CallRecording key={call.id} call={call} deleteButton={deleteButton("audio")} />
          : (
            <div className="ui-surface-muted flex items-center gap-3 rounded-xl border border-gray-100 p-4 text-sm text-gray-500 dark:border-white/10 dark:text-gray-400">
              {call.status === "recording"
                ? <MicRegular className="shrink-0 animate-pulse text-xl text-[var(--color-primary)]" />
                : <CallInboundRegular className="shrink-0 text-xl" />}
              <span>{t(reason)}</span>
            </div>
          )}
        <Transcript call={call} />
        <div>
          <h4 className="mb-2 text-sm font-bold text-gray-900 dark:text-gray-100">{t("来电详情")}</h4>
          <dl className="divide-y divide-gray-100 text-sm dark:divide-white/10">
            {fields.map(([label, value]) => (
              <div key={label} className="flex items-start justify-between gap-4 py-3">
                <dt className="shrink-0 text-gray-500 dark:text-gray-400">{label}</dt>
                <dd className="min-w-0 text-right text-gray-800 [overflow-wrap:anywhere] dark:text-gray-200">{value}</dd>
              </div>
            ))}
          </dl>
        </div>
      </div>
    </section>
  );
}
