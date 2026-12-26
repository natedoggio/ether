import { t, tn } from "../i18n";
import { ApiError, apiFetch, errorMessage } from "./api";
import { keepOffLine } from "./keptLists";
import type { NamedVersion } from "./keptVersions";

/** What is asked for of a show (docs/admin-api.md, "Requests"). */
export interface RequestShows {
  seasons: "all" | "none" | number[];
  future?: boolean;
  specials?: boolean;
}

export interface KeptRequestPerson {
  id?: number;
  name?: string;
  via: string;
  state: "open" | "approved" | "declined";
  askedAt: string;
  answeredAt?: string;
  word?: string;
  shows?: RequestShows;
  /** They are switched off, or their restrictions leave the title out now. */
  cannotSee?: boolean;
}

export interface KeptRequest {
  id: number;
  key: string;
  kind: "movie" | "show";
  title?: string;
  year?: number;
  revision: number;
  openedAt?: string;
  answeredAt?: string;
  new?: boolean;
  profile?: string;
  kept?: string;
  /** The further versions that a yes keeps it in. */
  versions?: NamedVersion[];
  people: KeptRequestPerson[];
}

export interface KeptRequestsAnswer {
  open: number;
  /** Keep is switched off. */
  off?: boolean;
  requests: KeptRequest[];
  /** The library profiles to choose from, for whoever may answer. */
  profiles?: string[];
  next?: string;
}

export interface RequestAnswer {
  yes: boolean;
  word?: string;
  profile?: string;
  shows?: RequestShows;
}

/** How long a word with a no can be. */
export const MAX_WORD = 280;

const send = <T>(path: string, body?: unknown) =>
  apiFetch<T>(path, {
    method: "POST",
    body: body === undefined ? undefined : JSON.stringify(body),
  });

type RequestState = "open" | "answered";

const list = (state: RequestState, limit: number, signal?: AbortSignal, after?: string) =>
  apiFetch<KeptRequestsAnswer>(
    `/kept-requests?state=${state}&limit=${limit}` +
      (after ? `&after=${encodeURIComponent(after)}` : ""),
    { signal },
  );

export const REQUESTS_PAGE = 50;

export const keptRequestsApi = {
  list,
  /** The first pages as one, read anew each time: what is open can change between two. */
  pages: async (state: RequestState, pages: number, signal?: AbortSignal) => {
    let all = await list(state, REQUESTS_PAGE, signal);
    for (let page = 1; page < pages && all.next; page++) {
      const more = await list(state, REQUESTS_PAGE, signal, all.next);
      all = { ...more, requests: [...all.requests, ...more.requests] };
    }
    return all;
  },
  answer: ({ id, revision }: KeptRequest, answer: RequestAnswer) =>
    send<{ answered: boolean }>(`/kept-requests/${id}/answer`, { revision, ...answer }),
  allow: (id: number) => send<{ allowed: boolean }>(`/kept-requests/${id}/allow`),
  seen: (ids: number[]) => send<{ seen: boolean }>("/kept-requests/seen", { ids }),
};

export function requestName({ title, year, key }: KeptRequest): string {
  if (!title) return t("Title {id}", { id: key });
  return year ? `${title} (${year})` : title;
}

/** Who asks, by name as far as this administrator may see them. */
export function askersLine(people: KeptRequestPerson[]): string {
  const names = people.flatMap(({ name, cannotSee }) =>
    name ? [cannotSee ? t("{name} (cannot see it now)", { name }) : name] : [],
  );
  const others = people.length - names.length;
  if (!names.length) return tn(others, "{count} person", "{count} people");
  const named = names.join(", ");
  return others
    ? tn(others, "{names} and {count} more", "{names} and {count} more", { names: named })
    : named;
}

/** How a title stands that was approved. */
export function keptWord(kept: string | undefined): string {
  switch (kept) {
    case undefined:
      return t("Not kept any more");
    case "ready":
      return t("Ready");
    case "downloading":
      return t("Downloading");
    case "looking":
      return t("Looking for a copy");
    case "waiting":
      return t("Waiting");
    default:
      return t("Needs you");
  }
}

/** Any failure of a request in words. */
export function requestWords(error: unknown): string {
  switch (error instanceof ApiError ? error.code : "") {
    case "changed":
      return t("This request was changed meanwhile.");
    case "not_found":
      return t("This request is not there any more.");
    case "unknown_title":
      return t("Ether does not know this title just now. Try again later.");
    case "older_server":
      return t("Update all Ether servers first.");
    case "forbidden":
      return t("Your permissions do not allow this.");
    case "keep_off":
      return keepOffLine();
    case "keep_failed":
      return t("Ether could not finish this. Try again.");
    case "keep_upgrading":
      return t("Keep is finishing an upgrade. Try again shortly.");
    default:
      return errorMessage(error);
  }
}
