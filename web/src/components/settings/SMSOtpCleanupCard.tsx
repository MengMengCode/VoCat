import { ShieldCheckmarkRegular } from "@fluentui/react-icons";
import { useI18n } from "../../lib/i18n";
import { Select } from "../ui/Select";
import { Switch } from "../ui/Switch";
import { CardDecor, CardIcon, CardTitle } from "./Cards";

const OTP_TTL_PRESETS = [
  { value: "15", labelKey: "15 分钟" },
  { value: "30", labelKey: "30 分钟" },
  { value: "60", labelKey: "1 小时" },
  { value: "360", labelKey: "6 小时" },
  { value: "1440", labelKey: "24 小时" },
  { value: "4320", labelKey: "3 天" },
] as const;

export function SMSOtpCleanupCard({
  enabled,
  ttlMinutes,
  loading,
  saving,
  onToggle,
  onTtlChange,
}: {
  enabled: boolean;
  ttlMinutes: number;
  loading: boolean;
  saving: boolean;
  onToggle: (enabled: boolean) => void;
  onTtlChange: (ttlMinutes: number) => void;
}) {
  const { t } = useI18n();
  const currentValue = String(ttlMinutes || 60);
  const hasPreset = OTP_TTL_PRESETS.some((p) => p.value === currentValue);
  const options = hasPreset
    ? OTP_TTL_PRESETS.map((p) => ({ value: p.value, label: t(p.labelKey) }))
    : [
        ...OTP_TTL_PRESETS.map((p) => ({ value: p.value, label: t(p.labelKey) })),
        { value: currentValue, label: `${currentValue} min` },
      ];

  return (
    <div className="ui-card group relative overflow-hidden p-8">
      <CardDecor />
      <div className="relative z-10 mb-6 flex items-center justify-between gap-4">
        <div className="flex items-center gap-3">
          <CardIcon>
            <ShieldCheckmarkRegular className="text-[24px]" />
          </CardIcon>
          <CardTitle
            title={t("自动清理一次性验证码")}
            subtitle={t("按保留时长自动删除过期的纯数字及一次性验证码短信")}
          />
        </div>
        <Switch checked={enabled} disabled={loading || saving} loading={saving} onChange={onToggle} />
      </div>
      <div className="relative z-10 space-y-4">
        <div className="flex items-center justify-between gap-4">
          <span className="text-xs font-semibold text-gray-600 dark:text-gray-300">{t("验证码保留时长")}</span>
          <div className="w-40">
            <Select
              value={currentValue}
              disabled={loading || saving}
              options={options}
              onChange={(val) => {
                const parsed = Number(val);
                if (Number.isInteger(parsed) && parsed > 0) onTtlChange(parsed);
              }}
            />
          </div>
        </div>
        <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">
          {t("仅清理入站满保留时长的 4–8 位纯数字及含明确验证码标识的短信；以消息入库与接收时间的较晚者计时，账单、卡尾号、漫游提示及发出的短信不会删除。")}
        </p>
      </div>
    </div>
  );
}
