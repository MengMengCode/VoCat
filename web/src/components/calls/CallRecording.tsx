import { useEffect, useRef, useState, type ReactNode } from "react";
import { ArrowDownloadRegular, PauseFilled, PlayFilled, Speaker2Regular, SpeakerMuteRegular } from "@fluentui/react-icons";
import { Button, Tag } from "../ui";
import { useI18n } from "../../lib/i18n";
import type { IncomingCall } from "../../types";

const formats = {
  wav: { label: "WAV", mime: "audio/wav" },
  amr: { label: "AMR", mime: "audio/amr" },
  awb: { label: "AMR-WB", mime: "audio/amr-wb" },
};

export function playbackTime(seconds: number) {
  const whole = Math.floor(Math.max(0, seconds));
  return [Math.floor(whole / 60), whole % 60].map((value) => String(value).padStart(2, "0")).join(":");
}

function Player({ url, durationMs }: { url: string; durationMs?: number }) {
  const { t } = useI18n();
  const ref = useRef<HTMLAudioElement>(null);
  const [error, setError] = useState(false);
  const [playing, setPlaying] = useState(false);
  const [muted, setMuted] = useState(false);
  const [speed, setSpeed] = useState(1);
  const [elapsed, setElapsed] = useState(0);
  const [duration, setDuration] = useState(0);
  const length = duration || (durationMs ?? 0) / 1000;
  const label = playing ? t("暂停录音") : t("播放录音");

  useEffect(() => {
    const player = ref.current;
    return () => { player?.pause(); };
  }, []);

  function togglePlayback() {
    const player = ref.current;
    if (!player) return;
    if (player.paused) {
      if (player.error) player.load();
      setError(false);
      void player.play().catch((err) => {
        if (err.name !== "AbortError") setError(true);
      });
    } else {
      player.pause();
    }
  }

  return (
    <>
      <audio
        ref={ref}
        aria-label={t("来电录音")}
        preload="none"
        src={url}
        onPlay={() => setPlaying(true)}
        onPause={() => setPlaying(false)}
        onEnded={() => setPlaying(false)}
        onDurationChange={({ currentTarget }) => {
          if (Number.isFinite(currentTarget.duration)) setDuration(currentTarget.duration);
        }}
        onTimeUpdate={({ currentTarget }) => setElapsed(currentTarget.currentTime)}
        onSeeked={({ currentTarget }) => setElapsed(currentTarget.currentTime)}
        onError={() => { setError(true); setPlaying(false); }}
      />
      <div className="flex items-center gap-3">
        <Button
          variant="primary"
          className="!h-10 !w-10 shrink-0 !rounded-full !px-0"
          icon={playing ? <PauseFilled className="text-xl" /> : <PlayFilled className="text-xl" />}
          aria-label={label}
          title={label}
          onClick={togglePlayback}
        />
        <div className="min-w-0 flex-1">
          <input
            type="range"
            aria-label={t("录音进度")}
            aria-valuetext={playbackTime(elapsed)}
            className="block h-5 w-full cursor-pointer accent-[var(--color-primary)] disabled:cursor-default"
            min={0} max={length || 1} step="0.01" value={elapsed}
            disabled={!duration}
            onChange={({ currentTarget }) => {
              const next = currentTarget.valueAsNumber;
              if (!ref.current || !Number.isFinite(next)) return;
              ref.current.currentTime = next;
              setElapsed(next);
            }}
          />
          <div className="flex justify-between font-mono text-[11px] text-gray-500 dark:text-gray-400">
            <span>{playbackTime(elapsed)}</span>
            <span>{length ? playbackTime(length) : "--:--"}</span>
          </div>
        </div>
        <div className="flex shrink-0 items-center">
          <button
            type="button"
            className="h-8 w-11 rounded-lg text-xs font-bold tabular-nums text-gray-600 hover:bg-black/5 dark:text-gray-300 dark:hover:bg-white/10"
            title={t("播放速度")}
            aria-label={t("播放速度") + " " + speed + "×"}
            onClick={() => {
              const next = speed >= 2 ? 1 : speed + (speed < 1.5 ? 0.25 : 0.5);
              if (ref.current) {
                ref.current.defaultPlaybackRate = next;
                ref.current.playbackRate = next;
              }
              setSpeed(next);
            }}
          >{speed}×</button>
          <Button
            variant="text"
            className="!w-8 !px-0 !text-gray-500 dark:!text-gray-300"
            icon={muted ? <SpeakerMuteRegular className="text-lg" /> : <Speaker2Regular className="text-lg" />}
            aria-label={muted ? t("取消静音") : t("静音")}
            title={muted ? t("取消静音") : t("静音")}
            onClick={() => {
              if (ref.current) ref.current.muted = !muted;
              setMuted(!muted);
            }}
          />
        </div>
      </div>
      {error && <p role="alert" className="mt-3 text-xs text-red-600 dark:text-red-400">{t("无法播放录音，可尝试下载原始文件。")}</p>}
    </>
  );
}

export function CallRecording({ call, deleteButton }: { call: IncomingCall; deleteButton: ReactNode }) {
  const { t } = useI18n();
  const format = call.audioFormat ?? "wav";
  const { label, mime } = formats[format];
  const url = `/api/calls/${call.id}/audio`;
  const [playable] = useState(() => !!document.createElement("audio").canPlayType(mime));

  return (
    <div className="ui-surface-muted rounded-xl border border-gray-100 p-4 dark:border-white/10">
      <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <h4 className="text-sm font-bold text-gray-900 dark:text-gray-100">{t("来电录音")}</h4>
          <Tag>{label}</Tag>
        </div>
        <div className="ml-auto flex flex-wrap items-center justify-end gap-x-3 gap-y-1">
          <a className="inline-flex h-8 items-center gap-1 text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
            href={url} download={`call-${call.id}.${format}`}>
            <ArrowDownloadRegular className="text-base" />
            {t("下载录音")}
          </a>
          {deleteButton}
        </div>
      </div>
      {playable
        ? <Player url={format === "wav" ? url : url + "?inline=1"} durationMs={call.durationMs} />
        : <p className="text-xs text-gray-500 dark:text-gray-400">{t("当前浏览器不支持此录音格式，可下载原始文件。")}</p>}
    </div>
  );
}
