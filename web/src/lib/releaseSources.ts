import { t, tn } from "../i18n";
import type { Indexer, PluginIndexerRow, ReleaseSources } from "./types";

/** An indexer, add-on or plugin that releases can come from. */
export interface SourceRow {
  id: string;
  name: string;
  kind: "usenet" | "torrent" | "addon";
  enabled: boolean;
  /** It serves only where it is named. */
  onlyChosen: boolean;
  /** An add-on that declares that it lists NZBs. */
  nzbs: boolean;
}

export function sourceRows(
  indexers: Indexer[] | null | undefined,
  plugins: PluginIndexerRow[] | null | undefined,
): SourceRow[] {
  return [
    ...(indexers ?? []).map((ix): SourceRow => ({
      id: ix.id,
      name: ix.name || ix.id,
      kind:
        ix.kind === "stremio"
          ? "addon"
          : ix.protocol === "torrent" || ix.kind === "zilean"
            ? "torrent"
            : "usenet",
      enabled: ix.enabled,
      onlyChosen: ix.onlyWhereChosen ?? false,
      nzbs: false,
    })),
    ...(plugins ?? []).map((p): SourceRow => ({
      id: p.id,
      name: p.name,
      kind: "addon",
      enabled: p.enabled,
      onlyChosen: false,
      nzbs: p.class === "usenet",
    })),
  ];
}

const chosen = (s: ReleaseSources | null | undefined) => s?.indexers ?? [];

/**
 * Whether a search under all these limits asks the row, as the server decides it
 * (core.SourcePolicy). Release rules count on the server too, and are not looked at here.
 */
export function maySearch(row: SourceRow, ...limits: (ReleaseSources | null | undefined)[]) {
  const named = limits.some((l) => chosen(l).length > 0);
  if (limits.some((l) => chosen(l).length > 0 && !chosen(l).includes(row.id))) return false;
  if (row.onlyChosen && !named) return false;
  const debrid = !limits.some((l) => l?.from === "usenet");
  const usenet = !limits.some((l) => l?.from === "debrid");
  if (row.kind === "addon") return debrid || (usenet && (row.nzbs || named));
  return row.kind === "usenet" ? usenet : debrid;
}

/** Only certain indexers were asked for, and none is chosen yet: nothing to save. */
export const sourcesIncomplete = (s: ReleaseSources | null | undefined) =>
  !!s?.indexers && s.indexers.length === 0;

/**
 * Whether what is kept with a profile that has these sources has nobody to ask with Keep's own
 * ones, though the profile alone leaves somebody. Where the choice of those is on the page it
 * says itself that it leaves nobody (nobodyLeft): then only what the profile adds to that counts.
 * A further version says it too when its profile alone leaves nobody, as nothing else here does.
 */
export function keepLeavesNobody(
  rows: SourceRow[],
  profile: ReleaseSources | null | undefined,
  own: ReleaseSources | null | undefined,
  { chosenHere = true, further = false } = {},
): boolean {
  const asks = (...limits: (ReleaseSources | null | undefined)[]) =>
    rows.some((row) => row.enabled && maySearch(row, ...limits));
  if (sourcesIncomplete(own) || (chosenHere && nobodyLeft(rows, own))) return false;
  return (further ? rows.some((row) => row.enabled) : asks(profile)) && !asks(profile, own);
}

/** A version's own choice in one line. */
export function sourcesLine(own: ReleaseSources): string {
  const parts = [
    own.from === "debrid" ? t("Only debrid") : own.from === "usenet" ? t("Only Usenet") : "",
    own.indexers?.length ? tn(own.indexers.length, "{count} indexer", "{count} indexers") : "",
  ].filter(Boolean);
  return t("Copies from: {sources}", { sources: parts.join(" · ") || t("As the profile") });
}

/** Why nobody is left to ask, or null while somebody is. */
export function nobodyLeft(
  rows: SourceRow[],
  own: ReleaseSources | null | undefined,
): string | null {
  if (sourcesIncomplete(own) || rows.some((row) => row.enabled && maySearch(row, own))) return null;
  const ids = chosen(own);
  if (ids.length)
    return rows.some((row) => ids.includes(row.id))
      ? t("None of the chosen indexers can be asked here, so nothing is found.")
      : t("The chosen indexers are not there any more, so nothing is found.");
  if (own?.from === "usenet")
    return t("No Usenet indexer is set up. Add-ons are asked only if you choose them here.");
  if (own?.from === "debrid") return t("No torrent indexer or add-on is set up.");
  return rows.some((row) => row.enabled)
    ? t("Every indexer is used only where it is chosen. Choose them here.")
    : null; // without any indexer there is nothing to choose
}
