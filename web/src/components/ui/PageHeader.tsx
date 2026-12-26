import type { ReactNode } from "react";

// PageHeader with gradient title + optional subtitle + right-aligned actions.
export function PageHeader({ title, subtitle, actions }: { title?: ReactNode; subtitle?: ReactNode; actions?: ReactNode }) {
  return (
    <div className="mb-4 flex flex-col gap-3 sm:mb-7 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
      <div className="min-w-0">
        <h2 className="bg-gradient-to-r from-gray-900 to-gray-600 bg-clip-text text-2xl font-bold leading-tight text-transparent dark:from-white dark:to-gray-400 sm:text-3xl">
          {title}
        </h2>
        {subtitle ? <p className="mt-1 text-xs leading-relaxed text-gray-500 dark:text-gray-400 sm:text-sm">{subtitle}</p> : null}
      </div>
      {actions ? <div className="no-scrollbar flex w-full min-w-0 flex-nowrap items-center gap-1.5 overflow-x-auto sm:w-auto sm:shrink-0 sm:justify-end sm:gap-2 sm:overflow-visible">{actions}</div> : null}
    </div>
  );
}
