import { useEffect, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { DismissRegular } from "@fluentui/react-icons";
import { cx } from "../../lib/utils";
import { useI18n } from "../../lib/i18n";

export interface ModalProps {
  open: boolean;
  onClose: () => void;
  title?: ReactNode;
  children: ReactNode;
  footer?: ReactNode;
  showClose?: boolean;
  closeOnOverlay?: boolean;
}

// Glassmorphism modal replicating VoHive's `.el-dialog.glass-modal`.
export function Modal({
  open,
  onClose,
  title,
  children,
  footer,
  showClose = true,
  closeOnOverlay = true,
}: ModalProps) {
  const { t } = useI18n();
  useEffect(() => {
    if (!open) return;
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape") onClose();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);

  if (!open) return null;

  return createPortal(
    <div
      className="fixed inset-0 z-[3000] flex items-center justify-center overflow-y-auto bg-black/50 p-3 font-sans text-gray-900 backdrop-blur-sm dark:text-gray-100 sm:p-4 animate-[fade-slide-in_0.2s_ease]"
      onMouseDown={(event) => {
        if (closeOnOverlay && event.target === event.currentTarget) onClose();
      }}
    >
      <div
        role="dialog"
        aria-modal="true"
        className="glass-modal relative flex max-h-[calc(100dvh-1.5rem)] w-full max-w-[min(680px,96vw)] flex-col rounded-2xl shadow-2xl sm:max-h-[calc(100dvh-2rem)] sm:max-w-[min(680px,94vw)] animate-[fade-slide-in_0.25s_cubic-bezier(0.4,0,0.2,1)]"
      >
        {(title || showClose) && (
          <div className="flex shrink-0 items-center justify-between gap-2 px-4 pt-4 pb-3 sm:px-6 sm:pt-5">
            <div className="min-w-0 truncate text-base font-bold text-gray-900 dark:text-white">{title}</div>
            {showClose && (
              <button
                type="button"
                onClick={onClose}
                aria-label={t("关闭")}
                className="shrink-0 rounded-md p-1.5 text-gray-400 transition-colors hover:bg-black/5 hover:text-gray-600 dark:hover:bg-white/10 dark:hover:text-gray-200"
              >
                <DismissRegular className="text-[18px]" />
              </button>
            )}
          </div>
        )}
        <div className={cx("min-h-0 flex-1 overflow-y-auto px-4 pb-4 sm:px-6 sm:pb-5", !title && "pt-4 sm:pt-5")}>{children}</div>
        {footer && <div className="flex shrink-0 flex-wrap items-center justify-end gap-2 px-4 pb-[max(1rem,env(safe-area-inset-bottom))] sm:gap-3 sm:px-6 sm:pb-5">{footer}</div>}
      </div>
    </div>,
    document.body,
  );
}
