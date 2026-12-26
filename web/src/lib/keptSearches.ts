import { t } from "../i18n";
import { ApiError, apiFetch } from "./api";
import { keptListWords } from "./keptLists";
import { relativeTime } from "./format";
import type { Indexer } from "./types";

/** How far a list of searches is (docs/admin-api.md, "Searching for many kept titles"). */
export type KeptSearchState =
  | "running"
  | "resting"
  | "day_used"
  | "no_answer"
  | "room"
  | "adds_off"
  | "source_off"
  | "older_server"
  | "off"
  | "finished";

/** Kept titles that are looked for one after the other, at every indexer or at one. */
export interface KeptSearch {
  /** The ID of the one indexer, or empty. */
  source: string;
  state: KeptSearchState;
  total: number;
  left: number;
  searched: number;
  began: number;
  waiting: number;
  passed: Record<string, number>;
  at?: string;
  ended?: string;
  until?: string;
}

export interface KeptSearchPreview {
  films: number;
  episodes: number;
  seasons: number;
  /** How many of them are looked for now. */
  searches: number;
  /** Already on the list. */
  listed: number;
  /** Episodes that are left out, for their show does not add releases by itself. */
  notAuto: number;
  /** Named titles that are not kept. */
  notKept: number;
  /** Titles that could not be read. */
  unread: number;
  passed: Record<string, number>;
  /** Sources with a daily limit. Without `days` nothing is asked there. */
  sources: { id: string; name: string; perDay: number; days?: number }[];
}

/** What an indexer that is not saved yet is previewed by: nothing of how it is reached. */
export type UnsavedIndexer = Pick<
  Indexer,
  | "id"
  | "name"
  | "kind"
  | "protocol"
  | "enabled"
  | "dailyLimit"
  | "unlimitedDailyLimit"
  | "onlyWhereChosen"
>;

export function unsavedIndexer(ix: Indexer): UnsavedIndexer {
  const { id, name, kind, protocol, enabled, dailyLimit, unlimitedDailyLimit, onlyWhereChosen } =
    ix;
  return { id, name, kind, protocol, enabled, dailyLimit, unlimitedDailyLimit, onlyWhereChosen };
}

export type SearchedAt = { source: string } | { indexer: UnsavedIndexer };

const post = <T>(path: string, body: unknown, signal?: AbortSignal) =>
  apiFetch<T>(path, { method: "POST", body: JSON.stringify(body), signal });

export const keptSearchesApi = {
  all: (signal?: AbortSignal) => apiFetch<{ searches: KeptSearch[] }>("/kept/searches", { signal }),
  preview: (at: SearchedAt, signal?: AbortSignal) =>
    post<KeptSearchPreview>("/kept/searches/preview", at, signal),
  /** Has what misses its copy looked for at one indexer. */
  start: (source: string) =>
    post<{ added: number; total: number; left: number }>("/kept/searches", { source }),
  /** Takes what is left off a list, by default the one that is for every indexer. */
  stop: (source = "") =>
    apiFetch<{ stopped: boolean }>(
      `/kept/searches${source ? `?source=${encodeURIComponent(source)}` : ""}`,
      { method: "DELETE" },
    ),
};

/** How far a list is, in one line. */
export function keptSearchLine({ state, total, left, searched, began }: KeptSearch): string {
  return state === "finished"
    ? t("Kept titles looked for: {count}, found: {found}", { count: searched, found: began })
    : t("Looking for kept titles: {done} of {total}", { done: total - left, total });
}

/** Why a list waits and until when, or what it passed over in the end; empty if there is nothing. */
export function keptSearchWhy({ state, until, passed }: KeptSearch): string[] {
  if (state === "running") return [];
  if (state === "finished") {
    const { no_answer: silent = 0, waits = 0, ...others } = passed;
    const count = Object.values(others).reduce((sum, n) => sum + n, 0);
    return [
      silent ? t("The indexer did not answer for: {count}", { count: silent }) : "",
      waits ? t("Still waiting for an account: {count}", { count: waits }) : "",
      count ? t("Passed over: {count}", { count }) : "",
    ].filter(Boolean);
  }
  const why = {
    day_used: () => t("The share of the day for this is used up"),
    no_answer: () => t("The indexer does not answer"),
    source_off: () => t("The indexer is switched off"),
    adds_off: () => t("Nothing here can take what it has"),
  }[state as string];
  // Of the others it says only when that is looked at again.
  const when = until && ["day_used", "no_answer", "resting"].includes(state);
  return [
    why ? why() : t("Waiting"),
    when ? t("Retries {time}", { time: relativeTime(until) }) : "",
  ].filter(Boolean);
}

/** Whether something could be looked for: something is missing, and the day leaves room. */
export const canSearch = ({ searches, sources }: KeptSearchPreview): boolean =>
  searches > 0 && sources.every(({ days }) => !!days);

/** A failure in words. */
export function keptSearchWords(error: unknown): string {
  switch (error instanceof ApiError ? error.code : "") {
    case "nothing_to_search":
      return t("No kept title without a copy can come from here.");
    case "source_gone":
      return t("This indexer is not there any more.");
    case "source_off":
      return t("The indexer is switched off");
    case "source_day":
      return t("The daily limit leaves nothing for this.");
  }
  return keptListWords(error);
}
