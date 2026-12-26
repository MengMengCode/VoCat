import { ShieldCheckmarkRegular } from "@fluentui/react-icons";
import { useI18n } from "../../lib/i18n";
import { Button } from "../ui/Button";
import { Select, type SelectOption } from "../ui/Select";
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
  settings,
  loading,
  saving,
  onRetry,
  onToggle,
  onTtlChange,
}: {
  settings: { enabled: boolean; ttlMinutes: number } | null;
  loading: boolean;
  saving: boolean;
  onRetry: () => void;
  onToggle: (enabled: boolean) => void;
  onTtlChange: (ttlMinutes: number) => void;
}) {
  const { t } = useI18n();
  const currentValue = settings?.ttlMinutes.toString();
  const disabled = loading || saving || settings === null;
  const options: SelectOption[] = OTP_TTL_PRESETS.map(({ value, labelKey }) => ({ value, label: t(labelKey) }));
  if (currentValue !== undefined && !options.some(option => option.value === currentValue)) {
    options.push({ value: currentValue, label: `${currentValue} min` });
  }

  return (
    <div className="ui-card group relative overflow-hidden p-4 sm:p-8">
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
        <Switch ariaLabel={t("自动清理一次性验证码")} checked={settings?.enabled ?? false} disabled={disabled} loading={saving} onChange={onToggle} />
      </div>
      <div className="relative z-10 space-y-4">
        <div className="flex items-center justify-between gap-4">
          <span className="text-xs font-semibold text-gray-600 dark:text-gray-300">{t("验证码保留时长")}</span>
          <div className="w-40">
            <Select
              value={currentValue}
              placeholder={loading ? t("正在加载…") : t("未知")}
              disabled={disabled}
              options={options}
              onChange={(val) => {
                const parsed = Number(val);
                if (Number.isInteger(parsed) && parsed > 0) onTtlChange(parsed);
              }}
            />
          </div>
        </div>
        {!loading && settings === null && (
          <div role="alert" className="flex items-center justify-between gap-4 text-xs text-gray-600 dark:text-gray-300">
            <span>{t("短信存储设置加载失败")}</span>
            <Button size="small" onClick={onRetry}>{t("重试")}</Button>
          </div>
        )}
        <p className="text-xs leading-5 text-gray-500 dark:text-gray-400">
          {t("开启时会立即清理已到期的历史记录。清理范围为纯 4–8 位数字的入站文本短信，以及数字与认证用语直接关联的入站验证码短信。保留时长从接收和入库时间中较晚者算起。")}
        </p>
      </div>
    </div>
  );
}
