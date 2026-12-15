import { useI18n } from "../../lib/i18n";
import { cx } from "../../lib/utils";

export interface DeviceFilterOption {
  id: string;
  label: string;
  healthy?: boolean;
}

export function DeviceFilterList({ deviceFilters, selectedDevice, onSelect }: {
  deviceFilters: DeviceFilterOption[];
  selectedDevice: string;
  onSelect: (id: string) => void;
}) {
  const { t } = useI18n();
  return (
    <div className="flex min-h-0 flex-col border-r border-gray-100 dark:border-white/10">
      <div className="border-b border-gray-100 p-4 dark:border-white/10">
        <div className="text-xs font-bold uppercase tracking-wider text-gray-500">{t("设备")}</div>
      </div>
      <div className="space-y-1 overflow-auto p-3">
        {deviceFilters.map((d) => (
          <button
            key={d.id}
            aria-label={d.label}
            aria-pressed={selectedDevice === d.id}
            type="button"
            onClick={() => onSelect(d.id)}
            className={cx(
              "flex w-full items-center justify-between gap-3 rounded-xl border px-3 py-2 text-left transition-all",
              selectedDevice === d.id
                ? "border-indigo-200 bg-indigo-50/70 dark:border-indigo-500/30 dark:bg-indigo-500/10"
                : "border-transparent hover:bg-gray-50/60 dark:hover:bg-white/5",
            )}
          >
            <div className="min-w-0">
              <div className="truncate text-sm font-bold text-gray-800 dark:text-gray-100">{d.label}</div>
              <div className="truncate text-xs text-gray-400">{d.id === "all" ? t("汇总全部设备检测记录") : d.id}</div>
            </div>
            {d.id !== "all" && d.healthy != null ? (
              <span className={cx("h-2 w-2 rounded-full", d.healthy ? "bg-green-500" : "bg-red-500")} />
            ) : null}
          </button>
        ))}
      </div>
    </div>
  );
}
