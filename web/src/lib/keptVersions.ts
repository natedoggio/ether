import { t, tn } from "../i18n";
import { ApiError, apiFetch } from "./api";
import { copyRefusal } from "./keptUpgrade";
import type { EtherConfig, KeepVersion, ReleaseSources } from "./types";

/** The version every kept title has (config.KeepVersionHousehold). */
export const HOUSEHOLD = "household";

/** Titles by kind. Episodes are those that somebody keeps without their show. */
export interface TitleKinds {
  films: number;
  episodes: number;
  shows: number;
}

/** What is kept in a version (docs/admin-api.md, "Kept in several versions"). */
export interface KeptVersion extends TitleKinds {
  id: string;
  name: string;
  profile: string;
  for: NonNullable<KeepVersion["for"]>;
  /** For how many of these somebody chose the versions. */
  chosen: number;
  /** Present titles that it is for and that do not have it. */
  without?: number;
  /** The settings do not have it any more. */
  gone?: boolean;
}

/** A further version, as a list's preview and a request name it. */
export interface NamedVersion {
  name: string;
  for: NonNullable<KeepVersion["for"]>;
}

/** One version as a title has it, or could have it. */
export interface TitleVersion {
  id: string;
  /** Empty for the first one if nobody named it. */
  name: string;
  profile: string;
  kept: boolean;
  /** It cannot be given again once it is switched off. */
  final?: boolean;
  /** Of a show in several versions: its episodes that have a copy in this one, of how many. */
  held?: number;
  wanted?: number;
}

/** In which versions a title is kept (docs/admin-api.md, "The versions of one title"). */
export interface VersionsOfTitle {
  all: TitleVersion[];
  /** Somebody chose them for this title. */
  chosen: boolean;
  /** An episode that only its show keeps. */
  byShow: boolean;
  /** The ids of those that it would lose as the household has it. */
  goes: string[];
}

/** What a change does to the titles that are kept now, or has left to do. */
export interface VersionChange extends TitleKinds {
  left: number;
  /** The time for one press was over: the same one goes on. */
  more?: boolean;
  /** Titles that stay in the version because they are in no other. */
  only?: number;
  /** Titles that stay as they are, for somebody chose their versions. */
  chosen: number;
  /** Seasons that are looked for with their episodes, and shows that look for nothing by themselves. */
  seasons?: number;
  showEpisodes?: number;
  notAuto?: number;
  /** Sources with a daily limit. Without `days` nothing is asked there. */
  sources?: { id: string; name: string; perDay: number; days?: number }[];
}

export type VersionDo = "add" | "remove";

const send = (id: string, what: "preview" | "apply", change: VersionDo, signal?: AbortSignal) =>
  apiFetch<VersionChange>(`/kept/versions/${encodeURIComponent(id)}/${what}`, {
    method: "POST",
    body: JSON.stringify({ do: change }),
    signal,
  });

const ofTitle = (key: string, init: RequestInit) =>
  apiFetch<{ versions: VersionsOfTitle }>(`/kept/${encodeURIComponent(key)}/versions`, init);

export const keptVersionsApi = {
  all: (signal?: AbortSignal) =>
    apiFetch<{ versions: KeptVersion[] }>("/kept/versions", { signal }),
  preview: (id: string, change: VersionDo, signal?: AbortSignal) =>
    send(id, "preview", change, signal),
  /** Works for some seconds and says what is left. */
  apply: (id: string, change: VersionDo, signal?: AbortSignal) => send(id, "apply", change, signal),
  /**
   * Has a title be kept in just these versions, or in those of the household again. `was` are
   * those that were seen: the server refuses if others have changed them since.
   */
  choose: (key: string, versions: string[], was: string[]) =>
    ofTitle(key, { method: "PUT", body: JSON.stringify({ versions, was }) }),
  asHousehold: (key: string, was: string[]) =>
    ofTitle(key, { method: "DELETE", body: JSON.stringify({ was }) }),
};

/** The versions beside the one every title has. */
export const furtherVersions = (config: EtherConfig): KeepVersion[] =>
  (config.keep?.versions ?? []).filter((v) => v.id !== HOUSEHOLD);

/** Where the copies of a version come from: its own choice, or that of the first one. */
export const sourcesOf = (config: EtherConfig, v?: KeepVersion): ReleaseSources =>
  v?.sources ?? config.keep?.versions?.find(({ id }) => id === HOUSEHOLD)?.sources ?? {};

/**
 * The versions that have a profile already, but for that with this id. "" is the first one. With
 * sources only those that take copies from there too.
 */
export const withProfile = (
  config: EtherConfig,
  profile: string,
  id: string,
  sources?: ReleaseSources,
): string[] => [
  ...(profile === config.quality.default && alike(config, undefined, sources) ? [""] : []),
  ...furtherVersions(config)
    .filter((v) => v.id !== id && v.profile === profile && alike(config, v, sources))
    .map((v) => v.name ?? ""),
];

function alike(config: EtherConfig, v: KeepVersion | undefined, sources?: ReleaseSources) {
  const other = sourcesOf(config, v);
  const ids = (s: ReleaseSources) => [...(s.indexers ?? [])].sort().join("\n");
  return !sources || ((other.from || "") === (sources.from || "") && ids(other) === ids(sources));
}

/**
 * The profile that a new version begins with: that for people outside, else the first one, that
 * no version has yet.
 */
export function proposedProfile(config: EtherConfig): string {
  const { default: home, defaultAway: away, profiles } = config.quality;
  const names = (profiles ?? []).map((p) => p.name);
  const free = (name: string) => !withProfile(config, name, "").length;
  if (away && free(away)) return away;
  return names.find(free) ?? names.find((name) => name !== home) ?? names[0] ?? "";
}

/** The other versions that titles are kept in, each with the titles it is for if they differ. */
export const alsoIn = (versions: NamedVersion[], mixed: boolean): string =>
  versions
    .map(({ name, for: titles }) =>
      mixed && titles === "movie"
        ? t("{name} (movies)", { name })
        : mixed && titles === "show"
          ? t("{name} (shows)", { name })
          : name,
    )
    .join(", ");

/** How many movies, shows and episodes, in that order; empty for nothing. */
export const kindsLine = ({ films, shows, episodes }: TitleKinds): string =>
  [
    films ? tn(films, "{count} movie", "{count} movies") : "",
    shows ? tn(shows, "{count} show", "{count} shows") : "",
    episodes ? tn(episodes, "{count} episode", "{count} episodes") : "",
  ]
    .filter(Boolean)
    .join(" · ");

/** Which new titles get a version. */
export function forLine(titles: KeepVersion["for"]): string {
  switch (titles) {
    case "movie":
      return t("New movies");
    case "show":
      return t("New shows");
    case "none":
      return t("No new titles");
    default:
      return t("New movies and shows");
  }
}

/** What it means for the titles that are kept now to get a version, in sentences. */
export function addLines({
  films,
  episodes,
  shows,
  seasons = 0,
  showEpisodes = 0,
  notAuto = 0,
  chosen,
  sources = [],
}: VersionChange): string[] {
  const days = Math.max(0, ...sources.map((s) => s.days ?? 0));
  return [
    t("These get this version too: {titles}.", { titles: kindsLine({ films, episodes, shows }) }),
    showEpisodes && shows === 1
      ? tn(
          showEpisodes,
          "Each of them gets one more copy on your accounts. The show has {count} episode.",
          "Each of them gets one more copy on your accounts. The show has {count} episodes.",
        )
      : showEpisodes
        ? tn(
            showEpisodes,
            "Each of them gets one more copy on your accounts. The shows have {count} episode.",
            "Each of them gets one more copy on your accounts. The shows have {count} episodes.",
          )
        : t("Each of them gets one more copy on your accounts."),
    films + episodes && days
      ? tn(
          days,
          "Movies and single episodes are looked for one after the other, which takes about {count} day.",
          "Movies and single episodes are looked for one after the other, which takes about {count} days.",
        )
      : films + episodes
        ? t("Movies and single episodes are looked for one after the other.")
        : "",
    seasons
      ? tn(
          seasons,
          "{count} season is looked for at Keep's usual pace.",
          "{count} seasons are looked for at Keep's usual pace.",
        )
      : "",
    notAuto
      ? tn(
          notAuto,
          "{count} show looks for nothing by itself. Use its Search.",
          "{count} shows look for nothing by themselves. Use their Search.",
        )
      : "",
    chosen
      ? tn(
          chosen,
          "{count} title stays as it is, because its versions were chosen by hand.",
          "{count} titles stay as they are, because their versions were chosen by hand.",
        )
      : "",
  ].filter(Boolean);
}

/** Titles that a version is not taken from with the others. */
export const keepIt = (chosen: number): string =>
  tn(
    chosen,
    "{count} title keeps it, because its versions were chosen by hand.",
    "{count} titles keep it, because their versions were chosen by hand.",
  );

/** Titles that would be in no version without it. */
export const onlyInIt = (only: number): string =>
  tn(
    only,
    "{count} title is kept in this version alone. Give it another one or let it go first.",
    "{count} titles are kept in this version alone. Give them another one or let them go first.",
  );

/** What it means for the titles that are kept now to lose a version, in sentences. */
export const removeLines = ({ chosen, only, ...kinds }: VersionChange): string[] =>
  [
    t("Kept in it: {titles}.", { titles: kindsLine(kinds) }),
    chosen ? keepIt(chosen) : "",
    only ? onlyInIt(only) : "",
    t(
      "If present titles lose it too, nothing more is looked for in it. The copies stay on your accounts.",
    ),
  ].filter(Boolean);

/** Why the versions of a title stay as they are, or nothing is looked for in one of them. */
export function titleVersionRefusal(error: unknown, profile: string): string {
  switch (error instanceof ApiError ? error.code : "") {
    case "no_version":
      return t("A title is kept in one version at least. Let it go to keep it in none.");
    case "kept_by_show":
      return t("Only its show keeps this episode. Choose the versions of the show.");
    case "version_gone":
      return t("The household does not give this version to titles any more.");
    case "not_found":
      return t("It is not kept in this version any more.");
    default:
      return copyRefusal(error, profile, false).text;
  }
}
