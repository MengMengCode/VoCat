import { useId } from "react";
import { validCellularAudioInput } from "../../lib/deviceTypes";
import { useI18n } from "../../lib/i18n";
import { Input } from "../ui";

export function CellularAudioField({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const { t } = useI18n();
  const inputID = useId();
  const helpID = useId();
  const errorID = useId();
  const invalid = !validCellularAudioInput(value);

  return (
    <div className="space-y-1">
      <label htmlFor={inputID} className="text-xs font-bold uppercase tracking-wider text-gray-500">
        {t("蜂窝通话下行音频输入（可选）")}
      </label>
      <Input
        id={inputID}
        value={value}
        aria-invalid={invalid}
        aria-describedby={invalid ? `${errorID} ${helpID}` : helpID}
        onChange={(event) => onChange(event.target.value)}
        autoComplete="off"
        spellCheck={false}
        placeholder="hw:2,0 / plughw:Modem,0"
      />
      {invalid && (
        <p id={errorID} role="alert" className="text-xs text-red-600 dark:text-red-400">
          {t("请输入有效的 ALSA 硬件地址，如 hw:2,0 或 plughw:Modem,0，也可留空。")}
        </p>
      )}
      <p id={helpID} className="text-xs leading-5 text-gray-500 dark:text-gray-400">
        {t("移远或 DJI 模组可留空尝试硬件内录，取决于固件支持。其他模组录音需填写本机对应的 ALSA 通话下行输入（需 Linux 和 arecord）。请勿选择麦克风。")}
      </p>
    </div>
  );
}
