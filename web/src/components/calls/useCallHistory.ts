import { useCallback, useEffect, useRef, useState } from "react";
import { api, apiMessage } from "../../api";
import { useI18n } from "../../lib/i18n";
import { usePolling } from "../../lib/usePolling";
import type { IncomingCall } from "../../types";

const PAGE_SIZE = 50;
const REFRESH_INTERVAL_MS = 5000;

export type CallFilter = "all" | "recorded" | "rejected";
export type CallDeletion = "audio" | "record";

export function useCallHistory(device: string, filter: CallFilter, query: string) {
  const { t } = useI18n();
  const [history, setHistory] = useState<{
    calls: IncomingCall[];
    hasMore: boolean;
  }>({ calls: [], hasMore: false });
  const historyRef = useRef(history);
  const { calls, hasMore } = history;
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<{ beforeID: number; message: string } | null>(null);
  const activeRequest = useRef<{ controller: AbortController; background: boolean } | null>(null);

  const loadCalls = useCallback(async ({ beforeID = 0, background = false, force = false } = {}) => {
    const active = activeRequest.current;
    if (active) {
      if (!force && (background || !active.background)) return;
      active.controller.abort();
    }
    const controller = new AbortController();
    activeRequest.current = { controller, background };
    const previous = historyRef.current;
    async function fetchPage(cursor: number) {
      const params = new URLSearchParams({ limit: String(PAGE_SIZE) });
      if (device !== "all") params.set("device_id", device);
      if (filter !== "all") params.set("filter", filter);
      if (query) params.set("q", query);
      if (cursor) params.set("before_id", String(cursor));
      const { items } = await api<{ items: IncomingCall[] }>(`/calls?${params}`, { signal: controller.signal, cache: "no-store" });
      return items;
    }
    if (!background) {
      setLoading(true);
      setLoadError(null);
    }
    try {
      // A refresh replaces the entire loaded range in one render. Older entries can
      // expire, lose their audio, or acquire a transcript between polls.
      const oldest = previous.calls.at(-1)?.id;
      let page = await fetchPage(beforeID);
      const items = beforeID ? [...previous.calls, ...page] : [...page];
      while (!beforeID && oldest && page.length === PAGE_SIZE && page[page.length - 1].id > oldest) {
        if (controller.signal.aborted) return;
        const cursor = page[page.length - 1].id;
        page = await fetchPage(cursor);
        if (page.length && page[0].id >= cursor) throw new Error(t("来电记录加载失败"));
        items.push(...page);
      }
      if (controller.signal.aborted) return;
      let more = page.length === PAGE_SIZE;
      if (!beforeID && oldest) {
        // Don't expand a partially loaded history by an extra page for each new call.
        const beyond = items.findIndex((item) => item.id < oldest);
        if (previous.hasMore && beyond > 0) {
          items.length = beyond;
          more = true;
        } else if (filter === "all" && !previous.hasMore && items.at(-1)?.id === oldest) {
          more = false;
        }
      }
      const next = { calls: items, hasMore: more };
      historyRef.current = next;
      setHistory(next);
      if (!beforeID) setLoadError((error) => error?.beforeID && error.beforeID === items.at(-1)?.id ? error : null);
    } catch (error) {
      if (!background && !controller.signal.aborted) {
        setLoadError({ beforeID, message: apiMessage(error) || t("请求未完成，检查服务状态后重试") });
      }
    } finally {
      if (activeRequest.current?.controller === controller) {
        activeRequest.current = null;
        if (!background) setLoading(false);
      }
    }
  }, [device, filter, query, t]);

  const viewRef = useRef({ filter, loadCalls });
  useEffect(() => {
    viewRef.current = { filter, loadCalls };
    historyRef.current = { calls: [], hasMore: false };
    setHistory(historyRef.current);
    void loadCalls();
    return () => {
      activeRequest.current?.controller.abort();
      activeRequest.current = null;
    };
  }, [filter, loadCalls]);
  usePolling(() => void loadCalls({ background: true }), REFRESH_INTERVAL_MS, false);

  const deleteCall = useCallback(async (id: number, target: CallDeletion) => {
    const result = await api<{ deleted: boolean }>(`/calls/${id}${target === "audio" ? "/audio" : ""}`, { method: "DELETE" });
    if (!result?.deleted) throw new Error("Deletion not confirmed");
    const current = historyRef.current;
    // The user can switch filters while DELETE is in flight.
    const view = viewRef.current;
    if (!current.calls.some((item) => item.id === id)) {
      if (activeRequest.current) void view.loadCalls({ force: true });
      return;
    }

    // Discard any page fetched before DELETE committed. A late refresh must
    // not restore a deleted player or put an old caller back in the list.
    activeRequest.current?.controller.abort();
    activeRequest.current = null;
    setLoading(false);
    setLoadError(null);
    const removeRow = target === "record" || view.filter === "recorded";
    const calls = removeRow
      ? current.calls.filter((item) => item.id !== id)
      : current.calls.map((item): IncomingCall => item.id !== id ? item : {
        ...item, hasAudio: false, audioFormat: undefined, durationMs: undefined,
        transcriptionStatus: item.transcript ? "completed" : undefined,
      });
    historyRef.current = { ...current, calls };
    setHistory(historyRef.current);
    if (!calls.length && current.hasMore) void view.loadCalls({ force: true });
  }, []);

  return { calls, hasMore, loading, loadError, loadCalls, deleteCall };
}
