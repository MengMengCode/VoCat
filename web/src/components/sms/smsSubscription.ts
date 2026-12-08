// Subscription / local-number identification, color accents, and filtering for
// devices hosting multiple SIMs or eUICC (eSIM) profiles.

export interface SubscriptionThreadLike {
  key: string;
  deviceId: string;
  lastDeviceName?: string;
  iccid: string;
  imsi: string;
  localPhone: string;
  peerLower: string;
  lastMessageLower: string;
  lastTs: number;
  unread: boolean;
}

export interface SubscriptionAccent {
  dot: string;
  badge: string;
  pillActive: string;
}

export const SUBSCRIPTION_ACCENTS: readonly SubscriptionAccent[] = [
  {
    dot: "bg-sky-500",
    badge: "border-sky-200/80 bg-sky-50/90 text-sky-700 dark:border-sky-400/25 dark:bg-sky-500/10 dark:text-sky-300",
    pillActive: "border-sky-300 bg-sky-50 text-sky-800 dark:border-sky-400/40 dark:bg-sky-500/15 dark:text-sky-200",
  },
  {
    dot: "bg-emerald-500",
    badge: "border-emerald-200/80 bg-emerald-50/90 text-emerald-700 dark:border-emerald-400/25 dark:bg-emerald-500/10 dark:text-emerald-300",
    pillActive: "border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-400/40 dark:bg-emerald-500/15 dark:text-emerald-200",
  },
  {
    dot: "bg-violet-500",
    badge: "border-violet-200/80 bg-violet-50/90 text-violet-700 dark:border-violet-400/25 dark:bg-violet-500/10 dark:text-violet-300",
    pillActive: "border-violet-300 bg-violet-50 text-violet-800 dark:border-violet-400/40 dark:bg-violet-500/15 dark:text-violet-200",
  },
  {
    dot: "bg-amber-500",
    badge: "border-amber-200/80 bg-amber-50/90 text-amber-800 dark:border-amber-400/25 dark:bg-amber-500/10 dark:text-amber-300",
    pillActive: "border-amber-300 bg-amber-50 text-amber-900 dark:border-amber-400/40 dark:bg-amber-500/15 dark:text-amber-200",
  },
  {
    dot: "bg-rose-500",
    badge: "border-rose-200/80 bg-rose-50/90 text-rose-700 dark:border-rose-400/25 dark:bg-rose-500/10 dark:text-rose-300",
    pillActive: "border-rose-300 bg-rose-50 text-rose-800 dark:border-rose-400/40 dark:bg-rose-500/15 dark:text-rose-200",
  },
  {
    dot: "bg-teal-500",
    badge: "border-teal-200/80 bg-teal-50/90 text-teal-700 dark:border-teal-400/25 dark:bg-teal-500/10 dark:text-teal-300",
    pillActive: "border-teal-300 bg-teal-50 text-teal-800 dark:border-teal-400/40 dark:bg-teal-500/15 dark:text-teal-200",
  },
  {
    dot: "bg-indigo-500",
    badge: "border-indigo-200/80 bg-indigo-50/90 text-indigo-700 dark:border-indigo-400/25 dark:bg-indigo-500/10 dark:text-indigo-300",
    pillActive: "border-indigo-300 bg-indigo-50 text-indigo-800 dark:border-indigo-400/40 dark:bg-indigo-500/15 dark:text-indigo-200",
  },
  {
    dot: "bg-orange-500",
    badge: "border-orange-200/80 bg-orange-50/90 text-orange-800 dark:border-orange-400/25 dark:bg-orange-500/10 dark:text-orange-300",
    pillActive: "border-orange-300 bg-orange-50 text-orange-900 dark:border-orange-400/40 dark:bg-orange-500/15 dark:text-orange-200",
  },
];

export interface ResolvedSubscription {
  id: string;
  label: string;
  accentIndex: number;
  known: boolean;
}

export interface SubscriptionFilterOption {
  id: string;
  label: string;
  threadCount: number;
  unreadCount: number;
  lastTs: number;
  accentIndex: number;
  known: boolean;
}

function normalizeIccid(raw?: string | null): string {
  return String(raw || "").trim().replace(/[Ff]+$/, "");
}

function normalizePhone(raw?: string | null): string {
  return String(raw || "").trim();
}

function digitsOnly(raw?: string | null): string {
  return String(raw || "").replace(/\D+/g, "");
}

// FNV-1a 32-bit hash for deterministic color assignment across reloads.
export function subscriptionAccentIndex(seed: string): number {
  const s = String(seed || "");
  if (!s) return 0;
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i += 1) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return (h >>> 0) % SUBSCRIPTION_ACCENTS.length;
}

// Map ICCID -> known localPhone across threads so older messages on the same
// eSIM profile without a stored local_phone merge into the same number filter.
export function buildIccidPhoneLookup(threads: readonly SubscriptionThreadLike[]): Map<string, string> {
  const map = new Map<string, string>();
  for (const t of threads) {
    const iccid = normalizeIccid(t.iccid);
    const phone = normalizePhone(t.localPhone);
    if (iccid && phone && !map.has(iccid)) {
      map.set(iccid, phone);
    }
  }
  return map;
}

export function resolveThreadSubscription(
  thread: Pick<SubscriptionThreadLike, "iccid" | "imsi" | "localPhone">,
  iccidPhoneLookup?: ReadonlyMap<string, string>,
): ResolvedSubscription {
  const iccid = normalizeIccid(thread.iccid);
  const directPhone = normalizePhone(thread.localPhone);
  const phone = directPhone || (iccid && iccidPhoneLookup?.get(iccid)) || "";
  if (phone) {
    const key = `phone:${phone}`;
    return {
      id: key,
      label: phone,
      accentIndex: subscriptionAccentIndex(key),
      known: true,
    };
  }
  if (iccid) {
    const tail = iccid.slice(-4);
    const key = `iccid:${iccid}`;
    return {
      id: key,
      label: `SIM ···${tail}`,
      accentIndex: subscriptionAccentIndex(key),
      known: true,
    };
  }
  const imsi = String(thread.imsi || "").trim();
  if (imsi) {
    const tail = imsi.slice(-4);
    const key = `imsi:${imsi}`;
    return {
      id: key,
      label: `IMSI ···${tail}`,
      accentIndex: subscriptionAccentIndex(key),
      known: true,
    };
  }
  return {
    id: "unknown",
    label: "",
    accentIndex: 0,
    known: false,
  };
}

export function collectSubscriptionOptions(
  threads: readonly SubscriptionThreadLike[],
  unknownLabel: string,
  iccidPhoneLookup?: ReadonlyMap<string, string>,
): SubscriptionFilterOption[] {
  const lookup = iccidPhoneLookup ?? buildIccidPhoneLookup(threads);
  const buckets = new Map<string, SubscriptionFilterOption>();

  for (const t of threads) {
    const sub = resolveThreadSubscription(t, lookup);
    const label = sub.known ? sub.label : unknownLabel;
    const existing = buckets.get(sub.id);
    if (!existing) {
      buckets.set(sub.id, {
        id: sub.id,
        label,
        threadCount: 1,
        unreadCount: t.unread ? 1 : 0,
        lastTs: t.lastTs || 0,
        accentIndex: sub.accentIndex,
        known: sub.known,
      });
    } else {
      existing.threadCount += 1;
      if (t.unread) existing.unreadCount += 1;
      if ((t.lastTs || 0) > existing.lastTs) existing.lastTs = t.lastTs || 0;
    }
  }

  return [...buckets.values()].sort((a, b) => {
    if (a.known !== b.known) return a.known ? -1 : 1;
    return b.lastTs - a.lastTs || a.label.localeCompare(b.label);
  });
}

export function shouldShowSubscriptionBar(
  options: readonly SubscriptionFilterOption[],
  selectedSubscription: string,
): boolean {
  if (options.length >= 2) return true;
  return Boolean(selectedSubscription && selectedSubscription !== "all");
}

export function filterThreadsBySubscriptionAndQuery<T extends SubscriptionThreadLike>(
  list: readonly T[],
  selectedSubscription: string,
  query: string,
  iccidPhoneLookup?: ReadonlyMap<string, string>,
): T[] {
  const lookup = iccidPhoneLookup ?? buildIccidPhoneLookup(list);
  const activeSub = String(selectedSubscription || "all").trim() || "all";
  const q = String(query || "").trim().toLowerCase();
  const qDigits = digitsOnly(q);

  return list.filter((t) => {
    const sub = resolveThreadSubscription(t, lookup);
    if (activeSub !== "all" && sub.id !== activeSub) {
      return false;
    }
    if (!q) return true;
    if (t.peerLower.includes(q) || t.lastMessageLower.includes(q)) {
      return true;
    }
    const phoneLower = sub.label.toLowerCase();
    if (phoneLower && phoneLower.includes(q)) {
      return true;
    }
    if (qDigits.length >= 3) {
      const phoneDigits = digitsOnly(sub.label);
      if (phoneDigits && phoneDigits.includes(qDigits)) {
        return true;
      }
      const iccid = normalizeIccid(t.iccid);
      if (iccid && iccid.includes(qDigits)) {
        return true;
      }
    }
    return false;
  });
}

export interface ThreadHeaderMetaInput {
  activeThread: Pick<SubscriptionThreadLike, "deviceId" | "lastDeviceName" | "iccid" | "imsi" | "localPhone"> | null;
  selectedDevice: string;
  devices: ReadonlyArray<{ id: string; name?: string }>;
  iccidPhoneLookup?: ReadonlyMap<string, string>;
}

export interface ThreadHeaderMeta {
  subscription: ResolvedSubscription | null;
  deviceLabel: string;
}

export function resolveThreadHeaderMeta(input: ThreadHeaderMetaInput): ThreadHeaderMeta {
  const { activeThread, selectedDevice, devices, iccidPhoneLookup } = input;
  if (!activeThread) {
    if (selectedDevice && selectedDevice !== "all") {
      const matched = devices.find((d) => d.id === selectedDevice);
      return { subscription: null, deviceLabel: matched?.name || selectedDevice };
    }
    return { subscription: null, deviceLabel: "" };
  }

  const sub = resolveThreadSubscription(activeThread, iccidPhoneLookup);
  const targetId = selectedDevice && selectedDevice !== "all" ? selectedDevice : activeThread.deviceId;
  const matchedDevice = targetId ? devices.find((d) => d.id === targetId) : undefined;
  const deviceLabel =
    (matchedDevice?.name && matchedDevice.name.trim()) ||
    (activeThread.lastDeviceName && activeThread.lastDeviceName.trim()) ||
    targetId ||
    "";

  return {
    subscription: sub.known ? sub : null,
    deviceLabel,
  };
}
