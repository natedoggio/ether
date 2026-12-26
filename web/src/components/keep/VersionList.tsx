import type { ReactNode } from "react";

/** Versions that something is kept in, one under the other. */
export function VersionList({ label, children }: { label: string; children: ReactNode }) {
  return (
    <ul aria-label={label} className="divide-y divide-border">
      {children}
    </ul>
  );
}

/** One of them: its name, what there is to say of it, and what can be done with it. */
export function VersionLine({
  name,
  lines,
  actions,
  children,
}: {
  name: string;
  lines: string[];
  actions?: ReactNode;
  /** What is asked or going on, under it. */
  children?: ReactNode;
}) {
  return (
    <li aria-label={name} className="space-y-3 px-4 py-3 sm:px-5">
      <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2">
        <div className="min-w-0 flex-1 basis-56">
          <p className="break-words text-sm font-medium text-fg">{name}</p>
          {lines.map((line) => (
            <p key={line} className="mt-0.5 break-words text-sm text-fg-muted">
              {line}
            </p>
          ))}
        </div>
        {actions ? <div className="flex flex-wrap gap-2">{actions}</div> : null}
      </div>
      {children}
    </li>
  );
}
