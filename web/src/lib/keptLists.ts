import { localized, t, tc, tn } from "../i18n";
import type { AdminsSession } from "./admins";
import { ApiError, apiFetch, errorMessage } from "./api";
import { relativeTime } from "./format";
import { HOUSEHOLD, type NamedVersion } from "./keptVersions";

/** What becomes of a list's titles (docs/admin-api.md, "Kept lists"). */
export type KeptListTitleState =
  "waiting" | "kept" | "asking" | "beyond" | "before" | "leaving" | "left" | "stopped";

export interface KeptListShows {
  seasons: "all" | "none";
  future: boolean;
  specials: boolean;
}

/** What is kept of a list: all of it, its first titles, or what is added from now on. */
export interface KeptListChoice {
  first: number;
  now: boolean;
  /** What is new goes by the day it comes out (movie collections of an import). */
  releases?: boolean;
  shows: KeptListShows;
  /** The ids of the versions that its new titles are kept in; none for the household's. */
  versions?: string[];
}

/** A version that a list can name. The first one has no name while nobody gave it one. */
export interface KeptListVersion {
  id: string;
  name: string;
}

export interface KeptList extends KeptListChoice {
  id: number;
  source: string;
  name?: string;
  on: boolean;
  revision: number;
  has: number;
  titles: Partial<Record<KeptListTitleState, number>>;
  readAt?: string;
  newAt?: string;
  gathering?: boolean;
  trouble?: string;
  /** Those of its versions that new titles do not get any more. The others still count. */
  versionsGone?: KeptListVersion[];
}

/** One source as it is now, whether or not it was ever switched on. */
export interface KeptListSource {
  source: string;
  name?: string;
  titles?: number;
  keepable: boolean;
  neverRead?: boolean;
  why?: string;
}

/** A watchlist that asks for what is added to it, instead of keeping it. */
export interface AskingWatchlist {
  source: string;
  viewer: number;
  name?: string;
  /** Titles that wait until this person has fewer open requests, 0 while they may ask. */
  waiting: number;
  readAt?: string;
  gathering?: boolean;
  trouble?: string;
}

export interface KeptListsAnswer {
  ready: boolean;
  missing: string[];
  lists: KeptList[];
  asking?: AskingWatchlist[];
  source?: KeptListSource;
  /** Left out while the household has one version. */
  versions?: KeptListVersion[];
}

export interface KeptListPreview {
  titles: number;
  counts: number;
  stopped: number;
  films: { counts: number; kept: number; held: number; waiting: number };
  shows: {
    counts: number;
    kept: number;
    unknown: number;
    uncounted: number;
    seasons: number;
    episodes: number;
    upcoming: number;
    episodesUnknown: number;
  };
  /** How many are kept and lack one of the versions that the choice names. */
  without?: number;
  /** The further versions that its titles are kept in, if the household says which. */
  versions?: NamedVersion[];
}

export interface KeptListTitle {
  key: string;
  kind: "movie" | "show";
  title?: string;
  year?: number;
}

export const KEEP_EVERYTHING: KeptListChoice = {
  first: 0,
  now: false,
  shows: { seasons: "all", future: true, specials: false },
};

export function sameChoice(a: KeptListChoice | null, b: KeptListChoice): boolean {
  return (
    !!a &&
    a.first === b.first &&
    a.now === b.now &&
    a.shows.seasons === b.shows.seasons &&
    a.shows.future === b.shows.future &&
    a.shows.specials === b.shows.specials &&
    [...(a.versions ?? [])].sort().join() === [...(b.versions ?? [])].sort().join()
  );
}

/** The choice that a list has, without versions that are gone. */
export const choiceOf = ({
  first,
  now,
  releases,
  shows,
  versions = [],
  versionsGone = [],
}: KeptList): KeptListChoice => {
  const left = versions.filter((id) => !versionsGone.some((gone) => gone.id === id));
  return {
    first,
    now,
    ...(releases ? { releases } : {}),
    shows,
    ...(left.length ? { versions: left } : {}),
  };
};

/** The names of the versions that a choice names, empty for those of the household. */
export const versionNames = ({ versions = [] }: KeptListChoice, all: KeptListVersion[] = []) =>
  all
    .filter(({ id }) => versions.includes(id))
    .map(versionName)
    .join(", ");

export const versionName = ({ id, name }: KeptListVersion): string =>
  name || (id === HOUSEHOLD ? t("At home") : id);

/** What a list says of its versions that are gone. */
export function versionsGoneLine(list: KeptList): string | null {
  const names = (list.versionsGone ?? []).map(versionName).join(", ");
  if (!list.on || !names) return null;
  const line = t("Chosen for this list, but not given to new titles any more: {names}.", { names });
  return choiceOf(list).versions
    ? line
    : `${line} ${t("They are kept as the household keeps new titles.")}`;
}

/** A choice for a source as preview and switching on both send it. */
export function choiceBody(source: string, { first, now, shows, versions }: KeptListChoice) {
  return {
    source,
    ...(first > 0 ? { first } : {}),
    ...(now ? { now: true } : {}),
    shows: { seasons: shows.seasons, future: shows.future, specials: shows.specials },
    ...(versions?.length ? { versions } : {}),
  };
}

const send = <T>(method: string, path: string, body?: unknown, signal?: AbortSignal) =>
  apiFetch<T>(path, {
    method,
    signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  });

export const keptListsApi = {
  source: (source: string, signal?: AbortSignal) =>
    apiFetch<KeptListsAnswer>(`/kept-lists?source=${encodeURIComponent(source)}`, { signal }),
  preview: (source: string, choice: KeptListChoice, signal?: AbortSignal) =>
    send<KeptListPreview>("POST", "/kept-lists/preview", choiceBody(source, choice), signal),
  /** `seen` is the preview's `titles`; `revision` goes with a list that is there already. */
  keep: (source: string, choice: KeptListChoice, seen: number, revision?: number) =>
    send<{ list: KeptList }>("PUT", "/kept-lists", {
      ...choiceBody(source, choice),
      seen,
      ...(revision === undefined ? {} : { revision }),
    }),
  all: (signal?: AbortSignal) => apiFetch<KeptListsAnswer>("/kept-lists", { signal }),
  stop: (id: number) => send<{ off: boolean }>("DELETE", `/kept-lists/${id}`),
  /** Has a watchlist ask for what is added to it, or ends that. */
  ask: (source: string, asks: boolean) =>
    send<{ asks: boolean }>("PUT", "/kept-lists/asks", { source, asks }),
  answer: (id: number, revision: number, yes: boolean) =>
    send<{ answered: boolean }>("POST", `/kept-lists/${id}/answer`, { revision, yes }),
  allow: (id: number, key: string) =>
    send<{ allowed: boolean }>("DELETE", `/kept-lists/${id}/stopped/${encodeURIComponent(key)}`),
  /** `seen` is how many titles had left as it was shown: with more the server lets none go. */
  letGo: (id: number, seen: number) =>
    send<{ letGo: number }>("POST", `/kept-lists/${id}/let-go`, { seen }),
  /** The first few titles in a state, and after those a page of more. */
  titles: (id: number, state: KeptListTitleState, after?: string, signal?: AbortSignal) =>
    apiFetch<{ titles: KeptListTitle[]; next?: string }>(
      `/kept-lists/${id}/titles?state=${state}` +
        (after ? `&limit=50&after=${encodeURIComponent(after)}` : "&limit=10"),
      { signal },
    ),
};

/**
 * Who may see and change a list, by the server's rule. Another viewer's watchlist also needs
 * what it takes to see it in the console, Viewers view and Library view, and to change it
 * Viewers manage.
 */
export function keptListAccess(admins: AdminsSession | null | undefined, source: string) {
  const role = admins?.role;
  const has = (area: "sources" | "viewers" | "library", what: "view" | "manage") =>
    !role ||
    !!role.fullAccess ||
    role.permissions.includes(`${area}.manage`) ||
    (what === "view" && role.permissions.includes(`${area}.view`));
  const others = source.startsWith("watchlist:") && source !== `watchlist:${admins?.id}`;
  const may = (what: "view" | "manage") =>
    has("sources", what) && (!others || (has("viewers", what) && has("library", "view")));
  return { view: may("view"), manage: may("manage") };
}

/** Collections that are no lists as they are made now: nothing is offered for them. */
const NO_LIST = new Set(["private", "other-sources", "per-viewer", "changing"]);

export function offersKeeping(answer: KeptListsAnswer): boolean {
  return answer.lists.some(({ on }) => on) || !NO_LIST.has(answer.source?.why ?? "");
}

/** What a list is called: its own name, or its number while that is not known. */
export function keptListName({ source, name }: { source: string; name?: string }): string {
  const [kind, id = ""] = source.split(":");
  if (kind === "watchlist")
    return name ? t("Watchlist of {name}", { name }) : t("Watchlist {id}", { id });
  return name || t("Collection {id}", { id });
}

/** Why a source cannot be kept as it is now. */
export function whyNotLine(why: string | undefined): string {
  switch (why) {
    case "not-built":
      return t("This collection has to be built first.");
    case "watchlists-off":
      return t("Watchlist monitoring is off.");
    case "gone":
      return t("This list is not there any more.");
    case "private":
    case "other-sources":
    case "per-viewer":
    case "changing":
      return t("This collection is not a list of the same titles for everyone any more.");
    default:
      return t("This list could not be read.");
  }
}

/** What keeps a list that is on from being followed, in one line with its time. */
export function troubleLine({
  trouble,
  readAt,
  newAt,
}: Pick<KeptList, "trouble" | "readAt" | "newAt">): string | null {
  switch (trouble) {
    case undefined:
    case "":
      return null;
    case "unread":
      return readAt
        ? t("This list could not be read. Last read {time}.", { time: relativeTime(readAt) })
        : t("This list could not be read.");
    case "old":
      return newAt
        ? t("One of its lists or accounts was last read {time}.", { time: relativeTime(newAt) })
        : t("One of its lists or accounts was not read for a while.");
    case "never-read":
      return t("One of its lists or accounts was never read completely.");
    case "no-profile":
      return t("There is no quality profile to keep its titles with.");
    case "rests":
      return t("This person is switched off. Nothing is asked for meanwhile.");
    default:
      return t("This list needs attention.");
  }
}

/** What a list that is still being read says. */
export function gatheringLine(list: KeptList): string | null {
  if (!list.on || !list.gathering) return null;
  return list.now ? t("Waiting for the starting list") : t("Reading the list");
}

/** One line for a list: whether it is on and how far it is. */
export function keptListLine(list: KeptList | undefined): string {
  if (!list?.on) return t("Off");
  const { asking = 0, kept = 0, waiting = 0 } = list.titles;
  if (asking) return tn(asking, "Asks about {count} title", "Asks about {count} titles");
  const counts = [
    kept ? tn(kept, "{count} kept", "{count} kept") : "",
    waiting ? tn(waiting, "{count} waiting", "{count} waiting") : "",
  ].filter(Boolean);
  if (counts.length) return counts.join(" · ");
  return gatheringLine(list) ?? (list.has ? t("On") : t("No titles yet"));
}

/** What a list that is off still has, empty for nothing. */
export function offListLine({ titles: { leaving = 0, left = 0, stopped = 0 } }: KeptList): string {
  return [
    leaving ? tn(leaving, "{count} leaving", "{count} leaving") : "",
    left ? tn(left, "{count} left the list", "{count} left the list") : "",
    stopped ? tn(stopped, "{count} stopped by hand", "{count} stopped by hand") : "",
  ]
    .filter(Boolean)
    .join(" · ");
}

export function choiceLine({ first, now, releases }: KeptListChoice): string {
  if (now && releases) return t("Only movies that come out from now on");
  if (now) return t("Only what is added from now on");
  return first ? tn(first, "The first {count} title", "The first {count} titles") : t("Everything");
}

/** States whose titles the server can name. */
export const NAMED_STATES = new Set<KeptListTitleState>([
  "kept",
  "waiting",
  "before",
  "left",
  "stopped",
]);

/** What a list that is off still has: what leaves it does so one by one. */
export const OFF_STATES = new Set<KeptListTitleState>(["leaving", "left", "stopped"]);

/** The numbers of a list's titles, the ones that say something. */
export const TITLE_STATES = localized<{ state: KeptListTitleState; label: string }[]>(() => [
  { state: "kept", label: tc("kept titles", "Kept") },
  { state: "waiting", label: t("Waiting") },
  { state: "beyond", label: t("Not counted now") },
  { state: "before", label: t("There before") },
  { state: "leaving", label: t("Leaving") },
  { state: "left", label: t("Left the list") },
  { state: "stopped", label: t("Stopped by hand") },
]);

/** Why nothing more is kept, whatever is on a list. */
export const keepOffLine = () => t("Keep is switched off on this server.");

/** A refusal in words, or null for one that has none of its own. */
export function keptListRefusal(error: unknown): string | null {
  switch (error instanceof ApiError ? error.code : "") {
    case "changed":
      return t("This list was changed meanwhile.");
    case "list_changed":
      return t("The list has grown. Look at the new numbers.");
    case "lists_not_ready":
      return t("Something is missing before lists can be kept.");
    case "list_not_built":
      return whyNotLine("not-built");
    case "list_unread":
      return whyNotLine("unread");
    case "never_read":
      return t("One of its lists or accounts was never read completely.");
    case "not_found":
      return t("This list or title is not there any more.");
    case "forbidden":
      return t("Your permissions do not allow this.");
    case "invalid_request":
      return t("Ether did not accept this choice.");
    case "keep_failed":
      return t("Ether could not finish this. Try again.");
    case "keep_unavailable":
      return t("Titles cannot be kept on this server.");
    case "keep_off":
      return keepOffLine();
    case "version_gone":
      return t("The household does not give this version to titles any more.");
    case "older_server":
      return t("Update all Ether servers first.");
    case "keep_upgrading":
      return t("Keep is finishing an upgrade. Try again shortly.");
    default:
      return null;
  }
}

/** Any failure of a list in words. */
export const keptListWords = (error: unknown): string =>
  keptListRefusal(error) ?? errorMessage(error);

/** Keep is not there for this caller or on this server: nothing is shown of it. */
export function keepIsHidden(error: unknown): boolean {
  return (
    error instanceof ApiError &&
    ([400, 403, 404].includes(error.status) || error.code === "keep_unavailable")
  );
}
