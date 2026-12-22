import { useState } from "react";
import { ArrowDownloadRegular } from "@fluentui/react-icons";
import { apiMessage } from "../../api";
import { Button, message } from "../ui";
import { useI18n } from "../../lib/i18n";
import type { MMSContent, MMSPart } from "../../types";
import { requestMms } from "./smsApi";
import { formatMmsSize, mmsNotice, mmsPartKind } from "./mmsModel";

function partUrl(part: MMSPart, download = false) {
  return `/api/sms/mms/parts/${part.id}${download ? "?download=1" : ""}`;
}

function PartView({ part }: { part: MMSPart }) {
  const { t } = useI18n();
  const [broken, setBroken] = useState(false);
  const kind = broken ? "file" : mmsPartKind(part, (type) =>
    document.createElement(type.startsWith("audio/") ? "audio" : "video").canPlayType(type) !== "");
  switch (kind) {
    case "text":
      return <div>{part.text}</div>;
    case "image":
      return (
        <a href={partUrl(part)} target="_blank" rel="noreferrer" className="block w-fit">
          <img
            src={partUrl(part)}
            alt={part.name || t("彩信图片")}
            onError={() => setBroken(true)}
            className="max-h-80 max-w-full rounded-xl object-contain"
          />
        </a>
      );
    case "audio":
      return <audio controls preload="metadata" src={partUrl(part)} onError={() => setBroken(true)} className="max-w-full" />;
    case "video":
      return <video controls preload="metadata" src={partUrl(part)} onError={() => setBroken(true)} className="max-h-80 max-w-full rounded-xl" />;
    default:
      return (
        <a href={partUrl(part, true)} download className="inline-flex max-w-full items-center gap-1.5 text-[#0284c7] hover:underline dark:text-sky-400">
          <ArrowDownloadRegular className="shrink-0" />
          <span className="min-w-0 break-all">{part.name || part.contentType}</span>
          <span className="shrink-0 text-xs text-gray-400">{formatMmsSize(part.size)}</span>
        </a>
      );
  }
}

export function MmsContent({ smsId, mms }: { smsId: number; mms: MMSContent }) {
  const { t } = useI18n();
  const [requesting, setRequesting] = useState(false);

  async function download() {
    setRequesting(true);
    try {
      await requestMms(smsId);
      message.info(t("已开始下载彩信，请稍候"));
    } catch (e) {
      message.error(t("下载彩信失败：") + apiMessage(e));
    } finally {
      setRequesting(false);
    }
  }

  const notice = mmsNotice(mms);
  return (
    <div className="space-y-2">
      {mms.subject ? <div className="font-bold">{mms.subject}</div> : null}
      {mms.parts.map((part) => <PartView key={part.id} part={part} />)}
      {mms.status === "ready" && mms.parts.length === 0 && !mms.subject ? (
        <div className="text-gray-400">{t("彩信内容为空")}</div>
      ) : null}
      {notice ? (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-gray-500 dark:text-gray-400" role="status">
          <span>
            {t("彩信")}
            {mms.size > 0 ? ` · ${formatMmsSize(mms.size)}` : ""} · {t(notice)}
          </span>
          <Button variant="text" size="small" loading={requesting} onClick={() => void download()} icon={<ArrowDownloadRegular />}>
            {t("下载彩信")}
          </Button>
          {mms.error ? <div className="w-full break-all text-gray-400">{mms.error}</div> : null}
        </div>
      ) : null}
    </div>
  );
}
