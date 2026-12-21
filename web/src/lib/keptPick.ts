import { localized, t } from "../i18n";
import { ApiError, apiFetch } from "./api";
import {
  keptActionError,
  keptKind,
  keptWrite,
  holdKeptWrites,
  keptWriteGen,
  timedSignal,
  type KeptTitle,
} from "./kept";
import { NOT_MEDIA_FILE_REASON, releaseReasonLabel, type ReleaseInfo } from "./releases";

/**
 * The hand pick of a kept title's release: the candidate list Keep's own
 * search stores (GET/POST /kept/{key}/candidates), the pick of one of its
 * releases (POST /kept/{key}/pick), going back to automatic matching
 * (DELETE /kept/{key}/pick), and the pick's summary on the kept row. Every
 * field and code of that contract is read here, so a change to it is a
 * change to this file.
 */

/** Whether an account holds a release, from one listing read per account. */
export type KeptHeld = "held" | "pending" | "none" | "unknown";

/** One release of a candidate list; only safe display fields. */
export interface KeptCandidate {
  /** Present on an eligible release of a list that can be chosen from. */
  token?: string;
  rank: number;
  name: string;
  /** Keep hid the name (it reads "Release name hidden"), and its edition and group. */
  nameHidden?: boolean;
  source?: string;
  origin?: string;
  size?: number;
  publishedAt?: string;
  quality?: Pick<
    ReleaseInfo,
    | "height"
    | "source"
    | "videoCodec"
    | "hdr10"
    | "dolbyVision"
    | "audioCodec"
    | "atmos"
    | "channels"
    | "edition"
    | "group"
    | "languages"
  >;
  held: KeptHeld | string;
  /** The release the title is bound to. */
  current?: boolean;
  /** Why Keep would not take it; ruled-out releases only. */
  reason?: string;
}

/** A title's stored candidate list. */
export interface KeptCandidates {
  /** none (never searched), ready, expired or stale. */
  state: string;
  searchedAt?: string;
  pickableUntil?: string;
  profile?: string;
  pinned: boolean;
  partial: boolean;
  coverage?: string;
  heldIncomplete: boolean;
  nonTorrents: number;
  omitted: number;
  eligible: KeptCandidate[] | null;
  ruledOut: KeptCandidate[] | null;
}

/** The latest pick on a title's current binding, as the kept row carries it. */
export interface KeptPick {
  /** queued (queued or running), pending (on an account, not finished), waiting, failed. */
  status: string;
  /** Failed: the cause. Otherwise: the job's outcome. */
  outcome?: string;
  name: string;
  /** Keep hid the name (it reads "Release name hidden"). */
  nameHidden?: boolean;
  size?: number;
}

/** A search runs Keep's own search under a 45 s server limit; the client waits a little longer. */
export const SEARCH_TIMEOUT_MS = 60_000;

const path = (key: string, part: string) => `/kept/${encodeURIComponent(key)}/${part}`;

export const keptPickApi = {
  candidates: (key: string, signal?: AbortSignal) =>
    apiFetch<KeptCandidates>(path(key, "candidates"), { signal }),
  search: (key: string, signal?: AbortSignal) =>
    apiFetch<KeptCandidates>(path(key, "candidates"), { method: "POST", signal }),
  pick: (key: string, token: string, signal?: AbortSignal) =>
    apiFetch<{ batch?: string }>(path(key, "pick"), {
      method: "POST",
      body: JSON.stringify({ token }),
      signal,
    }),
  clear: (key: string, signal?: AbortSignal) =>
    apiFetch<{ cleared?: boolean }>(path(key, "pick"), { method: "DELETE", signal }),
};

/**
 * The two pick writes, each through the title's one-write guard. Clearing a
 * pick that is already gone is not a failure: the read after it shows what is
 * true.
 */
export const keptPickWrites = {
  pick: (key: string, token: string) =>
    keptWrite(key, (signal) => keptPickApi.pick(key, token, signal)),
  clear: (key: string) =>
    keptWrite(key, (signal) =>
      keptPickApi.clear(key, signal).catch((e: unknown) => {
        if (e instanceof ApiError && e.code === "no_pick") return { cleared: true };
        throw e;
      }),
    ),
};

/** A candidate list and the title's write count when its read or search started. */
export interface KeptCandidatesRead {
  list: KeptCandidates;
  gen: number;
}

/** How a search press ended when it did not return a list. */
export class KeptSearchTimeout extends Error {
  constructor() {
    super("search timed out");
    this.name = "KeptSearchTimeout";
  }
}

// One search per title in this tab. A view that closes does not stop it (the
// server finishes and stores the list anyway); a view opened meanwhile joins
// it instead of starting a second one.
const searches = new Map<string, Promise<KeptCandidatesRead>>();

/** The search running for this title, if any. */
export function keptSearchFor(key: string): Promise<KeptCandidatesRead> | undefined {
  return searches.get(key);
}

/**
 * Runs one candidate search for the title, or joins the one running. It has
 * its own SEARCH_TIMEOUT_MS (the other Kept requests keep 20 s) and then
 * fails with KeptSearchTimeout.
 */
export function keptSearch(key: string): Promise<KeptCandidatesRead> {
  const running = searches.get(key);
  if (running) return running;
  // The count stays held while the search runs, so a write meanwhile is seen
  // even when no picker is open.
  const release = holdKeptWrites(key);
  const gen = keptWriteGen(key);
  const timed = timedSignal(new AbortController().signal, SEARCH_TIMEOUT_MS);
  const search = timed
    .run(keptPickApi.search(key, timed.ctl.signal))
    .then((list) => ({ list, gen }))
    .catch((e: unknown) => {
      throw timed.timedOut() ? new KeptSearchTimeout() : e;
    })
    .finally(() => {
      timed.done();
      release();
      if (searches.get(key) === search) searches.delete(key);
    });
  searches.set(key, search);
  return search;
}

/** What a manager can do from a title's card about its release. */
export type KeptPickEntry = "pick" | "another" | "pinned" | null;

/**
 * The picker's entry for a title: a line pointing at the pin under a strict
 * pin; nothing while the title is worked on or a picked release is being
 * added (the server answers busy until it settles); "another" on Ready;
 * "pick" otherwise, adds off included (a pick made then is saved and waits).
 * keptPickLabel names it.
 */
export function keptPickEntry(row: KeptTitle): KeptPickEntry {
  if (row.pinned) return "pinned";
  if (row.working || row.pick?.status === "queued" || row.pick?.status === "pending") return null;
  return keptKind(row.state) === "ready" ? "another" : "pick";
}

/**
 * The picker's name for a title, on its entry and as the drawer's title:
 * "Choose another release" on Ready, "Pick another release" while an earlier
 * pick waits or failed, "Pick a release" otherwise.
 */
export function keptPickLabel(row: KeptTitle): string {
  if (keptKind(row.state) === "ready") return t("Choose another release");
  return row.pick ? t("Pick another release") : t("Pick a release");
}

/** What the picker knows about a title when it decides whether a release can be chosen. */
export interface KeptChoiceView {
  /** The title row the picker works from. */
  row: KeptTitle;
  list: KeptCandidates | null;
  /** The title's write count when the list's read or search started, and now. */
  listGen: number;
  gen: number;
  /** The last read of the list failed. */
  listFailed: boolean;
  /** The row was read again, without a failure, after the list arrived. */
  rowChecked: boolean;
  /** Searches and title reads of the drawer still out; nothing is offered meanwhile. */
  outstanding: number;
}

/**
 * The list is the newest word on the title's releases: ready, read or
 * searched at the title's current write count, its last read not failed, and
 * its releases still carrying their tokens (a pick or its clear revokes them
 * and keeps the rows).
 */
export function keptListUsable(v: KeptChoiceView): boolean {
  return (
    v.list?.state === "ready" &&
    v.listGen === v.gen &&
    !v.listFailed &&
    (v.list.eligible ?? []).some((c) => c.token !== undefined)
  );
}

/**
 * The one rule for offering a release: the list is usable, the title row was
 * read at or after it, no search or title read of the drawer is still out,
 * and that row is open to a pick (not worked on, no pick being added, no
 * strict pin).
 */
export function keptChoosable(v: KeptChoiceView): boolean {
  const entry = keptPickEntry(v.row);
  return (
    keptListUsable(v) &&
    v.rowChecked &&
    v.outstanding === 0 &&
    (entry === "pick" || entry === "another")
  );
}

/**
 * The one rule for asking first: the title is Ready, or the list itself marks
 * a release as the current one; either way a release is bound and would be
 * replaced.
 */
export function keptNeedsConfirm(row: KeptTitle, list: KeptCandidates | null): boolean {
  if (keptKind(row.state) === "ready") return true;
  return [...(list?.eligible ?? []), ...(list?.ruledOut ?? [])].some((c) => c.current);
}

/** "Let Ether choose again" is offered while a picked release waits or failed. */
export function keptCanClearPick(row: KeptTitle): boolean {
  if (row.working || !row.pick) return false;
  return row.pick.status === "waiting" || row.pick.status === "failed";
}

/** The clear's label: on Ready it only drops the replacement. */
export function keptClearLabel(row: KeptTitle): string {
  return keptKind(row.state) === "ready"
    ? t("Keep the current release")
    : t("Let Ether choose again");
}

/** A table's own entry for a code from the server, never an inherited property. */
function own(table: Record<string, string>, code: string | undefined): string | undefined {
  return code && Object.hasOwn(table, code) ? table[code] : undefined;
}

const PICK_CAUSE = localized((): Record<string, string> => ({
  refused: t("The account refused it."),
  failed: t("The account could not add it."),
  "not-arrived": t("It never arrived on the account."),
  "no-account": t("No account could take it."),
  gone: t("Your sources no longer offer it."),
  "sends-spent": t("Ether used up its tries at adding it."),
}));

/**
 * The pick summary in one line, plus the cause of a failure when it is known.
 * `known` is false for a status or wait the table does not know: the line is
 * then neutral and the title's own state line stays beside it.
 */
export function keptPickLine(pick: KeptPick): {
  line: string;
  cause: string | null;
  known: boolean;
} {
  const line = (text: string, cause: string | null = null) => ({ line: text, cause, known: true });
  switch (pick.status) {
    case "queued":
      return line(t("Adding the release you picked."));
    case "pending":
      return line(t("The release you picked is downloading on an account."));
    case "failed":
      return line(
        t("The release you picked could not be added."),
        own(PICK_CAUSE, pick.outcome) ?? null,
      );
    case "waiting":
      switch (pick.outcome) {
        case "adds-off":
          return line(
            t(
              "Adds are off on this server. Your pick is saved and is added within a few hours of adds being turned back on.",
            ),
          );
        case "waited-too-long":
          return line(
            t("The release you picked has waited on the account too long. Ether keeps trying."),
          );
        case "waiting":
          return line(t("The release you picked is waiting to be added."));
        case "selection-stopped":
          return line(t("Ether could not select files for the release you picked."));
      }
  }
  return {
    line: t("Ether is still working on the release you picked."),
    cause: null,
    known: false,
  };
}

const REASON = localized((): Record<string, string> => ({
  resolution_below: t("Below the profile's lowest resolution"),
  resolution_above: t("Above the profile's highest resolution"),
  quality_excluded: t("A quality this profile leaves out"),
  size: t("The size does not fit the runtime"),
  cam_screener: t("A cam or screener copy"),
  hardcoded_subs: t("Has hardcoded subtitles"),
  blocked_format: t("Has a format this profile blocks"),
  release_preference: t("Left out by a release preference"),
  blocked_term_group: t("Has a blocked word or group"),
  audio_language: t("No audio in the profile's language"),
  audio_unverified: t("The audio language could not be checked"),
  language: t("Not in the profile's language"),
  fallback_only: t("Below the profile's preferred quality"),
  below_minimum_score: t("Below this profile's minimum score"),
  title_mismatch: t("The title does not match"),
  episode_mismatch: t("The season or episode does not match"),
  year_mismatch: t("The year does not match"),
  air_date: releaseReasonLabel("air date mismatch"),
  runtime: t("The runtime does not match"),
  posted_early: t("Posted before the title came out. This copy is likely fake."),
  identity_uncertain: t("Ether could not tell which title this is"),
  not_media: releaseReasonLabel(NOT_MEDIA_FILE_REASON),
  passworded: t("Protected by a password"),
  sample: t("Only a sample"),
  marked_bad: t("Marked as a bad release"),
  title_blocked: releaseReasonLabel("Blocked for this title by the owner"),
  no_info_hash: t("Has no info hash, so it cannot be kept"),
  not_eligible: t("Not eligible for this keep"),
}));

/** A ruled-out release's reason code as a catalogue line; unknown codes read as not eligible. */
export function keptReasonLabel(code: string | undefined): string {
  return own(REASON, code) ?? REASON.not_eligible!;
}

const HELD = localized((): Record<string, string> => ({
  held: t("On your account"),
  pending: t("Pending on your account"),
  none: t("Not on your accounts"),
  unknown: t("Unknown if on your accounts"),
}));

export function keptHeldLabel(held: string): string {
  return own(HELD, held) ?? HELD.unknown!;
}

/** A refused search press or candidates read in one plain line; search_failed is the caller's own case. */
export function keptSearchRefusal(e: unknown): string {
  if (e instanceof KeptSearchTimeout) return t("The search took too long to answer. Try again.");
  if (e instanceof ApiError) {
    switch (e.code) {
      case "not_released":
        return t("This title is not out yet.");
      case "changed":
        return t("This title changed while searching. Search again.");
    }
  }
  // Everything else is said as for any Kept action.
  return keptActionError(e);
}
