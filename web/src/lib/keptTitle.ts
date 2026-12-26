import { t } from "../i18n";
import { apiFetch } from "./api";
import { relativeTime } from "./format";

/** One version of a kept title, as far as the console reads it (docs/admin-api.md, "Keep a show"). */
export interface KeptTitleRow {
  state: string;
  nextAt?: string;
  loss?: { cause: string; waits?: string; nextAt?: string };
}

export interface KeptTitle {
  enabled: boolean;
  keeps: { titles: KeptTitleRow[] }[];
}

export const keptTitle = (key: string, signal?: AbortSignal) =>
  apiFetch<KeptTitle>(`/kept/${encodeURIComponent(key)}`, { signal });

/** The version of a kept title whose copy a person blocked, while nothing has replaced it. */
export function refusedCopy(title: KeptTitle | undefined): KeptTitleRow | undefined {
  if (!title?.enabled) return undefined;
  return title.keeps.flatMap(({ titles }) => titles).find(({ loss }) => loss?.cause === "refused");
}

/** What comes of it, in one line. */
export function refusedCopyLine(row: KeptTitleRow, now: Date = new Date()): string {
  switch (row.state) {
    case "not-held/looking":
    case "not-held/looking-another":
      return t("The kept copy is blocked. Ether is looking for another.");
    case "not-held/downloading":
      return t("The kept copy is blocked. Another one is downloading.");
    case "not-held/adds-off":
      return t("The kept copy is blocked. No account can take another one now.");
    case "not-held/no-release":
      return t("The kept copy is blocked. No other release was found yet.");
    case "needs-you/nothing-added":
      return t("The kept copy is blocked. No other release could be added.");
    case "not-held/refused":
      if (row.loss?.waits)
        return t("The kept copy is blocked. Nothing is looking for another one now.");
  }
  const next = row.loss?.nextAt ?? row.nextAt;
  if (next && new Date(next) > now)
    return t("The kept copy is blocked. Ether looks for another {when}.", {
      when: relativeTime(next, now),
    });
  return t("The kept copy is blocked. Ether will look for another.");
}
