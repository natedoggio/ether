import { t } from "../i18n";
import { ApiError, apiFetch, errorMessage } from "./api";
import { relativeTime } from "./format";
import { keptListRefusal } from "./keptLists";
import type { VersionsOfTitle } from "./keptVersions";

/** A kept film or episode as `GET /kept/{key}` gives it, as far as a better copy goes. */
export interface KeptCopyTitle {
  key: string;
  state: string;
  /** A further version; the first one has none. */
  version?: string;
  /** The word of the kept list for the state, and whether something is done for it now. */
  status?: string;
  working?: boolean;
  /** It waits for what another version downloads. A search need not wait for that. */
  follows?: boolean;
  /** The settings leave nobody to ask for it. */
  noSources?: boolean;
  /** Where the copy is with what the profile upgrades to; there with a copy only. */
  upgrade?: { state: string; why?: string; searching?: boolean };
  /** A release that a person picked and that is not there yet, or could not be had. */
  pick?: { status: string };
  /** By a strict pin. */
  pinned?: boolean;
  /** With details only: "pick" for a copy that a person picked. */
  boundBy?: string;
  release?: { name: string; nameHidden?: boolean };
  /** Why a copy from Usenet has to be asked for again. */
  check?: { reason: string };
}

export interface KeptCopyKeep {
  profile: string;
  /** Only lists or its show kept it, and they want it no more. */
  left?: boolean;
  titles: KeptCopyTitle[];
}

export interface KeptCopyEvent {
  event: string;
  at?: string;
  result?: string;
  version?: string;
  account?: string;
  /** The same in "replaced" and in what became of the copy that had its place. */
  replacement?: string;
}

export interface KeptCopyAnswer {
  keeps: KeptCopyKeep[];
  /** With details only, the newest first. */
  history?: KeptCopyEvent[];
  /** There if the household or the title has several. */
  versions?: VersionsOfTitle;
}

const path = (key: string) => `/kept/${encodeURIComponent(key)}`;

const of = (version?: string) => (version ? `?version=${encodeURIComponent(version)}` : "");

export const keptCopyApi = {
  read: (key: string, details: boolean, signal?: AbortSignal) =>
    apiFetch<KeptCopyAnswer>(path(key) + (details ? "?details=1" : ""), { signal }),
  search: (key: string, version?: string) =>
    apiFetch<{ batch: string }>(`${path(key)}/search${of(version)}`, { method: "POST" }),
  clearPick: (key: string, version?: string) =>
    apiFetch<{ cleared: boolean }>(`${path(key)}/pick${of(version)}`, { method: "DELETE" }),
};

/** Something to say of a kept copy, and what a person can do about it. */
export interface CopyWords {
  text: string;
  /** It is the profile that has to change. */
  profile?: boolean;
}

const notWanted = () => t("This title is not to be kept any more, so nothing is looked for.");
const chosen = () => t("This copy was picked by hand or is pinned, so Ether does not replace it.");
const waitingPick = () => ({ text: t("A release was picked for this title."), clearPick: true });

/** What keeps a title from getting a better copy whatever its profile wants, in the server's order. */
export function copyBlock(
  { left }: KeptCopyKeep,
  { pick, pinned, boundBy }: KeptCopyTitle,
): (CopyWords & { clearPick?: boolean }) | null {
  if (left) return { text: notWanted() };
  if (pick) return waitingPick();
  if (pinned || boundBy === "pick") return { text: chosen() };
  return null;
}

/** Said of a copy that came with an import and that nobody has asked Usenet for yet. */
export const copyUnchecked = ({ check }: KeptCopyTitle): string =>
  check?.reason === "not-checked"
    ? t("The copy is there. Ether still has to check that Usenet has all of it.")
    : "";

/** Where a copy is with its profile, and whether a search could change that. */
export function copyStanding(
  { state, why }: NonNullable<KeptCopyTitle["upgrade"]>,
  profile: string,
): CopyWords & { search: boolean } {
  const raw = [state, why].filter(Boolean).join(" · ");
  switch (state) {
    case "below":
      if (why === "quality") return { text: t("A better quality is wanted."), search: true };
      if (why === "score") return { text: t("A better score is wanted."), search: true };
      break;
    case "reached":
      if (why === "unlisted")
        return {
          text: t("Its quality is not in the list of the profile {profile}. Nothing replaces it.", {
            profile,
          }),
          profile: true,
          search: false,
        };
      if (!why)
        return {
          text: t(
            "As good as the profile {profile} wants it. Only a corrected version from the same group replaces it.",
            {
              profile,
            },
          ),
          search: true,
        };
      break;
    case "none":
      return { text: t("A higher resolution is always wanted."), search: true };
    case "off":
      return { text: upgradesOff(profile), profile: true, search: false };
    case "unknown":
      if (why === "unknown-copy") return { text: unknownCopy(), search: false };
      if (why === "unknown-target") return { text: unknownTarget(), profile: true, search: false };
      if (why === "unknown-profile")
        return {
          text: t("The profile {profile} is not there any more.", { profile }),
          profile: true,
          search: false,
        };
      return { text: raw, search: false };
  }
  return { text: raw, search: true };
}

const upgradesOff = (profile: string) =>
  t("The profile {profile} does not replace kept copies.", { profile });
const unknownCopy = () =>
  t("The name of this copy does not say its quality, so Ether cannot tell what is better.");
const unknownTarget = () =>
  t("The quality at which the profile stops is not one it can use. Choose another one there.");

/** Why nothing better is looked for. A refusal without words of its own is shown as it came. */
export function copyRefusal(
  error: unknown,
  profile: string,
  picked: boolean,
): CopyWords & { clearPick?: boolean } {
  switch (error instanceof ApiError ? error.code : "") {
    case "upgrades_off":
      return { text: upgradesOff(profile), profile: true };
    case "unknown_target":
      return { text: unknownTarget(), profile: true };
    case "unknown_copy":
      return { text: unknownCopy() };
    case "picked":
      return picked ? waitingPick() : { text: chosen() };
    case "account_frozen":
      return {
        text: t(
          "The account with this copy reported too much missing at once. Check the account first.",
        ),
      };
    case "older_server":
      return { text: t("Another Ether server runs an older version. Update it first.") };
    case "busy":
      return { text: t("Ether is still working on this title. Try again later.") };
    case "changed":
      return { text: t("This title changed meanwhile. Try again.") };
    case "not_eligible":
      return { text: notWanted() };
    case "not_found":
      return { text: t("This title is not kept any more.") };
    case "no_pick":
      return { text: t("No release is picked for this title any more.") };
    case "forbidden":
    case "keep_failed":
    case "keep_unavailable":
    case "keep_off":
    case "keep_upgrading":
      return { text: keptListRefusal(error) ?? errorMessage(error) };
    default:
      return { text: errorMessage(error) };
  }
}

const newest = (history: KeptCopyAnswer["history"]) =>
  history?.find(({ event }) => event === "replaced" || event === "searched");

/** The newest end in a history, to tell a later one from it. */
export function outcomeMark(history: KeptCopyAnswer["history"]): string {
  const last = newest(history);
  return last ? `${last.event} ${last.at}` : "";
}

/**
 * What became of the copy that was replaced then, once for each of its items; "" while nobody
 * knows. Where the items have different ends, each is told with its account.
 */
function oldCopy(history: KeptCopyAnswer["history"], replacement?: string): string {
  if (!replacement) return "";
  const ends = (history ?? [])
    .filter((is) => is.replacement === replacement && is.event !== "replaced")
    .reverse()
    .map((is) => ({ account: is.account, words: oldCopyEnd(is) }));
  const several = new Set(ends.map(({ words }) => words)).size > 1;
  return ends
    .map(({ account, words }) => (several && account ? `${account}: ${words}` : words))
    .filter((words, i, all) => all.indexOf(words) === i)
    .join(" ");
}

function oldCopyEnd({ event, result }: KeptCopyEvent): string {
  if (event === "old-removed") return t("Removed the old copy.");
  switch (result) {
    case "shared-item":
      return t("The old copy stayed: its service can share it with other people.");
    case "not-by-keep":
      return t("The old copy stayed: Ether cannot tell for certain that it added it.");
    case "other-files":
      return t("The old copy stayed: it has more videos than those that were replaced.");
    case "from-before":
    case "had-by-others":
    case "still-used":
    case "kept":
    case "wanted":
      return t("The old copy stayed: other titles may need it.");
    case "chosen":
    case "pinned":
      return t("The old copy stayed: somebody chose it.");
    case "somebody-watches":
      return t("The old copy stayed: somebody was watching.");
    case "new-copy-gone":
    case "new-copy-unread":
    case "account-frozen":
      return t("The old copy stayed: Ether could not make sure that the new one is there.");
    case "new-copy-cached":
      return t("The old copy stayed: the new one is only cached at its service.");
    case "busy":
      return t("The old copy stayed: its account was busy.");
    case "keep-off":
      return t("The old copy stayed: Keep was switched off.");
    case "account-off":
      return t("The old copy stayed: its account is switched off.");
    case "not-wanted":
      return t("Nothing was removed, because this title is not kept any more.");
    case "import-pending":
      return t("The old copy stayed: an import was under way.");
    case "open":
    case "lease":
    case "being-added":
    case "download-pending":
    case "not-settled":
    case "being-removed":
      return t("The old copy stayed: it was in use.");
    case "too-new":
      return t("The old copy stayed: it was added only a short time before.");
    case "unclear":
      return t("The service did not say whether it removed the old copy.");
    default:
      return t("The old copy stayed.");
  }
}

/**
 * What came of the last search, by the title's history. `since` is the mark from when a search
 * was seen here: then its end is told whatever it was, and no older one in its place. Without it
 * an end that could as well be that of the title's first search is left out.
 */
export function copyOutcome(
  history: KeptCopyAnswer["history"],
  since: string | null,
): string | null {
  if (since !== null && outcomeMark(history) === since)
    return t("The search ended without a better copy.");
  const last = newest(history);
  const time = relativeTime(last?.at);
  if (last?.event === "replaced")
    return [t("Replaced by a better copy {time}.", { time }), oldCopy(history, last.replacement)]
      .filter(Boolean)
      .join(" ");
  if (last?.result === "none-better") return t("Nothing better found {time}.", { time });
  if (since === null) return null;
  switch (last?.result) {
    case "adds-off":
      return t("Something better was found, but Ether may not add anything now.");
    case "awaiting-add":
    case "account-unreadable":
    case "selection-stopped":
    case "exhausted":
      return t("Something better was found, but it could not be added.");
  }
  return t("The search ended without a better copy.");
}
