import type { PointerEvent } from "react";
import { ChatMultipleRegular, DeleteRegular, SearchRegular } from "@fluentui/react-icons";
import { Button, EmptyState, Input, ListSkeleton, Select, type SelectOption } from "../ui";
import { cx } from "../../lib/utils";
import {
  SUBSCRIPTION_ACCENTS,
  resolveThreadSubscription,
  shouldShowSubscriptionBar,
  type SubscriptionFilterOption,
} from "./smsSubscription";
import { timeLabel, type SmsThread } from "./smsText";
import { tl, useI18n } from "../../lib/i18n";

export interface ContactListProps {
  isMobile: boolean;
  isDesktop: boolean;
  selectedDevice: string;
  deviceOptions: SelectOption[];
  onSelectDevice: (id: string) => void;
  selectedSubscription: string;
  subscriptionOptions: SubscriptionFilterOption[];
  totalThreadCount: number;
  iccidPhoneLookup: ReadonlyMap<string, string>;
  onSelectSubscription: (id: string) => void;
  searchQuery: string;
  onSearchChange: (value: string) => void;
  loading: boolean;
  contacts: SmsThread[];
  activeKey: string;
  isUnread: (t: SmsThread) => boolean;
  deletingKey: string | null;
  canHover: boolean;
  onSelect: (key: string) => void;
  onDelete: (t: SmsThread) => void;
  onRowPointerDown: (t: SmsThread, e: PointerEvent) => void;
  onRowPointerMove: (e: PointerEvent) => void;
  onRowPointerEnd: (e: PointerEvent) => void;
}

export function ContactList(props: ContactListProps) {
  const { t } = useI18n();
  const {
    isMobile,
    isDesktop,
    selectedDevice,
    deviceOptions,
    onSelectDevice,
    selectedSubscription,
    subscriptionOptions,
    totalThreadCount,
    iccidPhoneLookup,
    onSelectSubscription,
    searchQuery,
    onSearchChange,
    loading,
    contacts,
    activeKey,
    isUnread,
    deletingKey,
    canHover,
    onSelect,
    onDelete,
    onRowPointerDown,
    onRowPointerMove,
    onRowPointerEnd,
  } = props;

  const showSubscriptionBar = shouldShowSubscriptionBar(subscriptionOptions, selectedSubscription);

  return (
    <div className={cx("flex min-h-0 min-w-0 flex-col", isDesktop && "border-r border-gray-100 dark:border-white/10")}>
      <div className="border-b border-gray-100 p-4 dark:border-white/10">
        <div className="space-y-3">
          {isMobile && (
            <Select value={selectedDevice} onChange={onSelectDevice} options={deviceOptions} placeholder={t("选择设备")} />
          )}
          <Input
            value={searchQuery}
            onChange={(e) => onSearchChange(e.target.value)}
            placeholder={t("搜索联系人/内容/本机号码")}
            prefix={<SearchRegular />}
          />
          {showSubscriptionBar ? (
            <div
              role="tablist"
              aria-label={t("按本机号码筛选")}
              className="flex max-h-24 flex-wrap items-center gap-1.5 overflow-y-auto pt-0.5"
            >
              <button
                type="button"
                role="tab"
                aria-selected={selectedSubscription === "all"}
                onClick={() => onSelectSubscription("all")}
                className={cx(
                  "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[11px] font-semibold transition-all",
                  selectedSubscription === "all"
                    ? "border-indigo-300 bg-indigo-50 text-indigo-700 dark:border-indigo-400/40 dark:bg-indigo-500/15 dark:text-indigo-200"
                    : "border-gray-200/80 bg-gray-50/70 text-gray-600 hover:bg-gray-100/80 dark:border-white/10 dark:bg-white/5 dark:text-gray-300 dark:hover:bg-white/10",
                )}
              >
                <span>{t("全部号码")}</span>
                <span className="font-mono text-[10px] opacity-70">{totalThreadCount}</span>
              </button>
              {subscriptionOptions.map((opt) => {
                const active = selectedSubscription === opt.id;
                const accent = SUBSCRIPTION_ACCENTS[opt.accentIndex] ?? SUBSCRIPTION_ACCENTS[0];
                return (
                  <button
                    key={opt.id}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    onClick={() => onSelectSubscription(active ? "all" : opt.id)}
                    title={`${opt.label} (${opt.threadCount})`}
                    className={cx(
                      "inline-flex max-w-full items-center gap-1.5 rounded-full border px-2.5 py-1 text-[11px] font-medium transition-all",
                      active
                        ? accent.pillActive
                        : "border-gray-200/80 bg-gray-50/70 text-gray-600 hover:bg-gray-100/80 dark:border-white/10 dark:bg-white/5 dark:text-gray-300 dark:hover:bg-white/10",
                    )}
                  >
                    <span className={cx("h-1.5 w-1.5 shrink-0 rounded-full", opt.known ? accent.dot : "bg-gray-400")} />
                    <span className="truncate font-mono">{opt.label}</span>
                    <span className="font-mono text-[10px] opacity-70">{opt.threadCount}</span>
                    {opt.unreadCount > 0 ? (
                      <span className="h-1.5 w-1.5 shrink-0 rounded-full bg-indigo-500" />
                    ) : null}
                  </button>
                );
              })}
            </div>
          ) : null}
        </div>
      </div>
      {loading && totalThreadCount === 0 ? (
        <ListSkeleton rows={10} />
      ) : contacts.length === 0 ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <EmptyState
            title={t("暂无会话")}
            subtitle={
              totalThreadCount > 0
                ? t("没有匹配当前筛选条件的会话")
                : t("等待设备收到测试短信，或点击“发送测试短信”")
            }
            icon={<ChatMultipleRegular />}
          />
        </div>
      ) : (
        <div className="min-h-0 flex-1 overflow-auto">
          {contacts.map((thread) => {
            const sub = resolveThreadSubscription(thread, iccidPhoneLookup);
            const accent = SUBSCRIPTION_ACCENTS[sub.accentIndex] ?? SUBSCRIPTION_ACCENTS[0];
            const badgeTitle =
              sub.known && thread.lastDeviceName && selectedDevice === "all"
                ? `${thread.lastDeviceName} · ${sub.label}`
                : sub.label || thread.lastDeviceName || "";
            return (
              <div
                key={thread.key}
                className={cx(
                  "sms-thread-item-shell border-b border-gray-100 dark:border-white/10",
                  activeKey === thread.key && "sms-thread-item-shell-active",
                )}
              >
                <div
                  className={cx(
                    "sms-thread-row group flex items-start gap-2 px-4 py-3 transition-all",
                    activeKey === thread.key ? "sms-thread-row-active" : "hover:bg-gray-50/60 dark:hover:bg-white/5",
                  )}
                  onPointerDown={(e) => onRowPointerDown(thread, e)}
                  onPointerMove={onRowPointerMove}
                  onPointerUp={onRowPointerEnd}
                  onPointerCancel={onRowPointerEnd}
                >
                  <button type="button" className="min-w-0 flex-1 text-left" onClick={() => onSelect(thread.key)}>
                    <div className="flex items-start justify-between gap-3">
                      <div className="min-w-0">
                        <div className="flex items-center gap-2">
                          <div className="truncate font-extrabold text-gray-900 dark:text-white">{thread.peer}</div>
                          {isUnread(thread) ? <span className="h-2 w-2 rounded-full bg-indigo-500" /> : null}
                        </div>
                        <div className="mt-1 truncate text-xs text-gray-500 dark:text-gray-400">{thread.lastMessage}</div>
                      </div>
                      <div className="sms-thread-meta flex shrink-0 flex-col items-end text-right">
                        <div className="font-mono text-[11px] text-gray-400">{timeLabel(thread.lastTs)}</div>
                        {sub.known ? (
                          <div
                            title={badgeTitle}
                            className={cx(
                              "mt-1 inline-flex max-w-[152px] items-center gap-1 rounded-full border px-1.5 py-0.5 font-mono text-[10px] font-medium leading-tight",
                              accent.badge,
                            )}
                          >
                            <span className={cx("h-1.5 w-1.5 shrink-0 rounded-full", accent.dot)} />
                            <span className="truncate">{sub.label}</span>
                          </div>
                        ) : thread.lastDeviceName ? (
                          <div title={badgeTitle} className="mt-1 truncate text-[10px] text-gray-400">
                            {thread.lastDeviceName}
                          </div>
                        ) : null}
                      </div>
                    </div>
                  </button>
                  {!isMobile && (
                    <Button
                      variant="text"
                      size="small"
                      loading={deletingKey === thread.key}
                      aria-label={tl("删除与 ") + thread.peer + tl(" 的对话")}
                      title={tl("删除对话")}
                      onClick={(e) => {
                        e.stopPropagation();
                        onDelete(thread);
                      }}
                      className={cx(
                        "sms-danger-ghost-btn sms-delete-trigger sms-thread-delete-btn",
                        !canHover && "sms-delete-visible",
                      )}
                      icon={<DeleteRegular />}
                    />
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
