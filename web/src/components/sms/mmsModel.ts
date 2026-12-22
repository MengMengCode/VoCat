import type { MMSContent, MMSPart } from "../../types";

export type MmsPartKind = "text" | "image" | "audio" | "video" | "file";

// The server marks which formats it serves for display; audio and video also
// depend on the browser's codecs (3GPP and AMR often lack support).
export function mmsPartKind(part: MMSPart, canPlay: (type: string) => boolean): MmsPartKind {
  if (part.contentType === "text/plain") return "text";
  if (!part.inline) return "file";
  if (part.contentType.startsWith("image/")) return "image";
  if (!canPlay(part.contentType)) return "file";
  return part.contentType.startsWith("audio/") ? "audio" : "video";
}

// Returns the i18n key explaining why content is missing, or "" once it is here.
export function mmsNotice(mms: MMSContent): string {
  if (mms.status === "ready") return "";
  switch (mms.reason) {
    case "data_off":
      return "需要开启该设备的蜂窝数据或 VoWiFi 才能下载";
    case "vowifi_not_ready":
      return "等待 VoWiFi 连接后自动下载";
    case "sim_changed":
      return "收到彩信的 SIM 卡当前不在使用，切回后自动下载";
    case "gone":
      return "彩信已过期，运营商可能已删除内容";
    case "invalid":
      return "彩信下载地址无效";
    case "download_failed":
      return mms.status === "failed" ? "下载失败" : "下载失败，稍后自动重试";
    default:
      return "正在下载";
  }
}

export function formatMmsSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}
