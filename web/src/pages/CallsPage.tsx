import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { CallInboundRegular, CallMissedRegular, MicRegular, SearchRegular, SettingsRegular } from "@fluentui/react-icons";
import { api } from "../api";
import { Button, EmptyState, ErrorState, Input, ListSkeleton, PageHeader, RefreshButton, Select, Tag } from "../components/ui";
import { CallDetails, callStatus } from "../components/calls/CallDetails";
import { CallSettingsModal } from "../components/calls/CallSettingsModal";
import { playbackTime } from "../components/calls/CallRecording";
import { useCallHistory, type CallFilter } from "../components/calls/useCallHistory";
import { DeviceFilterList, type DeviceFilterOption } from "../components/devices/DeviceFilterList";
import { useI18n } from "../lib/i18n";
import { usePolling } from "../lib/usePolling";
import { cx } from "../lib/utils";
import type { DevicesResponse } from "../types";

const filters = [
  ["all", "全部来电"],
  ["recorded", "有录音"],
  ["rejected", "已拒接"],
] as const;

export default function CallsPage() {
  const { lang, t } = useI18n();
  const page = useRef<HTMLDivElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  const desktop = width >= 980;
  const mobile = width > 0 && width < 680;
  const [devices, setDevices] = useState<DeviceFilterOption[]>([]);
  const [device, setDevice] = useState("all");
  const [search, setSearch] = useState("");
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState<CallFilter>("all");
  const [selected, setSelected] = useState<number | null>(null);
  const [detailOpen, setDetailOpen] = useState(false);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const { calls, hasMore, loading, loadError, loadCalls, deleteCall } = useCallHistory(device, filter, query);
  const selectedCall = calls.find((item) => item.id === selected);
  const call = selectedCall ?? (mobile ? undefined : calls[0]);
  const showDetail = !mobile || (detailOpen && !!call);
  const locale = lang === "zh" ? "zh-CN" : "en-US";
  const dateFormat = useMemo(() => new Intl.DateTimeFormat(locale, {
    month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false,
  }), [locale]);

  useEffect(() => {
    const target = page.current!;
    const observer = new ResizeObserver(() => setWidth(target.clientWidth));
    setWidth(target.clientWidth);
    observer.observe(target);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    const timer = window.setTimeout(() => setQuery(search.trim()), 250);
    return () => window.clearTimeout(timer);
  }, [search]);

  useEffect(() => {
    setSelected(null);
    setDetailOpen(false);
    if (list.current) list.current.scrollTop = 0;
  }, [device, filter, query]);

  // A mobile detail whose call expired should close instead of showing a different caller.
  useEffect(() => {
    if (selectedCall) return;
    setSelected(call?.id ?? null);
    if (mobile) setDetailOpen(false);
  }, [call, mobile, selectedCall]);

  const loadDevices = useCallback(async () => {
    try {
      const result = await api<DevicesResponse>("/devices");
      setDevices((result.devices ?? []).map((d) => ({
        id: d.id, label: d.name || d.id, healthy: d.running && (d.controlOnline ?? d.healthy),
      })));
    } catch {
      // History remains usable by ID when device metadata is unavailable.
    }
  }, []);
  usePolling(() => void loadDevices(), 30000);

  const deviceFilters = useMemo(() => {
    const options = new Map(devices.map((item) => [item.id, item]));
    // Keep records from removed or offline modems accessible.
    for (const id of [device, ...calls.map((item) => item.deviceId)]) {
      if (id && id !== "all" && !options.has(id)) options.set(id, { id, label: id });
    }
    return [{ id: "all", label: t("全部设备") }, ...options.values()];
  }, [calls, device, devices, t]);
  const names = new Map(deviceFilters.map(({ id, label }) => [id, label]));
  const filtered = !!query || filter !== "all" || device !== "all";

  return (
    <div ref={page} className="sms-page flex h-[calc(100dvh-116px)] min-h-[460px] flex-col sm:h-[calc(100dvh-140px)]">
      <PageHeader
        title={t("语音检测")}
        subtitle={t("查看各设备的来电记录，收听和下载语音留言")}
        actions={(
          <div className="flex w-full flex-nowrap items-center gap-2 sm:w-auto">
            <Button icon={<SettingsRegular />} className="flex-1 sm:flex-none" onClick={() => setSettingsOpen(true)}>{t("语音设置")}</Button>
            <RefreshButton loading={loading} className="flex-1 sm:flex-none" onClick={() => { void loadCalls(); void loadDevices(); }} />
          </div>
        )}
      />
      {settingsOpen && <CallSettingsModal onClose={() => setSettingsOpen(false)} onSaved={() => {
        setSettingsOpen(false);
        void loadCalls({ force: true });
      }} />}
      {loadError && (
        <div role="alert" className="mb-4">
          <ErrorState title={t("来电记录加载失败")} message={loadError.message} retryText={t("重试")} onRetry={() => void loadCalls({ beforeID: loadError.beforeID })} />
        </div>
      )}
      <div className="ui-card min-h-0 flex-1 overflow-hidden">
        <div className={cx("sms-main-layout", !desktop && !mobile && "!grid-cols-[300px_minmax(0,1fr)]")}>
          {desktop && <DeviceFilterList deviceFilters={deviceFilters} selectedDevice={device} onSelect={setDevice} />}
          <section aria-label={t("来电记录")} aria-busy={loading}
            className={cx("min-h-0 min-w-0 flex-col", mobile && showDetail ? "hidden" : "flex", !mobile && "border-r border-gray-100 dark:border-white/10")}>
            <h3 className="sr-only">{t("来电记录")}</h3>
            <div className="shrink-0 space-y-3 border-b border-gray-100 p-4 dark:border-white/10">
              {!desktop && (
                <Select value={device} onChange={setDevice} placeholder={t("选择设备")}
                  options={deviceFilters.map(({ id, label }) => ({ value: id, label }))} />
              )}
              <Input type="search" prefix={<SearchRegular />} value={search}
                aria-label={t("搜索号码、ICCID 或设备 ID")} placeholder={t("搜索号码、ICCID 或设备 ID")}
                onChange={(event) => setSearch(event.target.value)} />
              <div className="flex flex-wrap gap-1.5">
                {filters.map(([key, label]) => (
                  <button key={key} type="button" aria-pressed={filter === key} onClick={() => setFilter(key)}
                    className={cx(
                      "rounded-full border px-2.5 py-1 text-[11px] font-semibold transition-colors",
                      filter === key
                        ? "border-indigo-300 bg-indigo-50 text-indigo-700 dark:border-indigo-400/40 dark:bg-indigo-500/15 dark:text-indigo-200"
                        : "border-gray-200/80 bg-gray-50/70 text-gray-600 hover:bg-gray-100/80 dark:border-white/10 dark:bg-white/5 dark:text-gray-300 dark:hover:bg-white/10",
                    )}>
                    {t(label)}
                  </button>
                ))}
              </div>
            </div>
            <div ref={list} className="sms-detail-scroll min-h-0 flex-1 overflow-auto">
              {!calls.length && loading && <ListSkeleton />}
              {!calls.length && !loading && !loadError && (
                <div className="p-4">
                  <EmptyState title={filtered ? t("没有符合条件的来电") : t("暂无来电记录")}
                    icon={<CallInboundRegular className="text-2xl" />}
                    actions={filtered && (
                      <Button size="small" onClick={() => { setDevice("all"); setSearch(""); setQuery(""); setFilter("all"); }}>
                        {t("清除筛选")}
                      </Button>
                    )} />
                </div>
              )}
              <ul>
                {calls.map((item) => {
                  const active = item.id === call?.id && showDetail;
                  const status = callStatus(item);
                  const Icon = item.hasAudio || item.status === "recording"
                    ? MicRegular : item.status === "rejected" || item.status === "canceled" ? CallMissedRegular : CallInboundRegular;
                  return (
                    <li key={item.id} className={cx("sms-thread-item-shell border-b border-gray-100 dark:border-white/10",
                      active && "sms-thread-item-shell-active")}>
                      <button type="button" data-call-id={item.id} aria-pressed={active} onClick={() => { setSelected(item.id); setDetailOpen(true); }}
                        className={cx("flex w-full items-center gap-2.5 px-4 py-3.5 text-left transition-colors",
                          !active && "hover:bg-gray-50/60 dark:hover:bg-white/5")}>
                        <Icon aria-hidden="true" className={cx("shrink-0 text-xl", item.hasAudio || active ? "text-[var(--color-primary)]" : "text-gray-400")} />
                        <span className="min-w-0 flex-1">
                          <span className="flex items-center justify-between gap-2">
                            <span dir="auto" className="truncate text-sm font-extrabold text-gray-900 dark:text-white">
                              {item.caller || t("未知号码")}
                            </span>
                            <time dateTime={item.receivedAt} className="shrink-0 font-mono text-[11px] text-gray-500 dark:text-gray-400">
                              {dateFormat.format(new Date(item.receivedAt))}
                            </time>
                          </span>
                          <span className="mt-1.5 flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
                            <span className="truncate">{names.get(item.deviceId) || item.deviceId}</span>
                            {item.durationMs ? <span className="shrink-0 font-mono text-[11px]">· {playbackTime(item.durationMs / 1000)}</span> : null}
                            <Tag type={status.tone} className="ml-auto !px-1.5 !py-0 !text-[11px]">{t(status.label)}</Tag>
                          </span>
                        </span>
                      </button>
                    </li>
                  );
                })}
              </ul>
              {hasMore && !loadError && (
                <div className="flex justify-center p-4">
                  <Button loading={loading} onClick={() => void loadCalls({ beforeID: calls.at(-1)?.id })}>{t("加载更多")}</Button>
                </div>
              )}
            </div>
          </section>
          {showDetail && call && (
            <CallDetails key={call.id} call={call} deviceLabel={names.get(call.deviceId) || call.deviceId}
              onDelete={deleteCall}
              onBack={mobile ? () => {
                setDetailOpen(false);
                requestAnimationFrame(() => list.current?.querySelector<HTMLButtonElement>(`[data-call-id="${call.id}"]`)?.focus());
              } : undefined} />
          )}
          {showDetail && !call && !loading && (
            <div className="flex flex-col items-center justify-center gap-3 p-5 text-sm text-gray-400">
              <CallInboundRegular className="text-4xl" />
              {t("选择一条来电查看详情")}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
