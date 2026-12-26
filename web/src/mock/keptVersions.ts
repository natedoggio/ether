import type { KeptListPreview } from "../lib/keptLists";
import type { KeptRequestsAnswer } from "../lib/keptRequests";
import type {
  KeptVersion,
  NamedVersion,
  TitleKinds,
  VersionChange,
  VersionDo,
} from "../lib/keptVersions";
import type { EtherConfig, KeepVersion } from "../lib/types";
import { goOrder } from "./keptLists";

const PRESENT: TitleKinds = { films: 140, episodes: 2, shows: 6 };
const SEASONS = 23;
const SHOW_EPISODES = 212;
const CHOSEN = 3;
/** How many titles one press comes to. */
const PART = 64;

const sum = ({ films, episodes, shows }: TitleKinds) => films + episodes + shows;

/** The versions of docs/admin-api.md, "Kept in several versions". */
export function createKeptVersionsMock(config: () => EtherConfig) {
  const kept = new Map<string, TitleKinds>();
  const has = (id: string) => kept.get(id) ?? { films: 0, episodes: 0, shows: 0 };
  const further = () => (config().keep?.versions ?? []).filter((v) => v.id !== "household");
  const wanted = (v: KeepVersion): TitleKinds => ({
    films: !v.for || v.for === "movie" ? PRESENT.films : 0,
    episodes: !v.for || v.for === "show" ? PRESENT.episodes : 0,
    shows: !v.for || v.for === "show" ? PRESENT.shows : 0,
  });
  const lacks = (v: KeepVersion): TitleKinds => {
    const [all, some] = [wanted(v), has(v.id)];
    return {
      films: Math.max(0, all.films - some.films),
      episodes: Math.max(0, all.episodes - some.episodes),
      shows: Math.max(0, all.shows - some.shows),
    };
  };

  return (method: string, path: string, raw: unknown) => {
    if (path !== "/kept/versions" && !path.startsWith("/kept/versions/")) return undefined;
    if (method === "GET") {
      const versions: KeptVersion[] = further().map((v) => ({
        id: v.id,
        name: v.name ?? "",
        profile: v.profile ?? "",
        for: v.for ?? "",
        ...has(v.id),
        chosen: 0,
        without: sum(lacks(v)),
      }));
      return { status: 200, body: goOrder({ versions }) };
    }
    const [id = "", what] = path.slice("/kept/versions/".length).split("/");
    const change = (raw as { do?: VersionDo } | undefined)?.do;
    const v = further().find((v) => v.id === id);
    if (!v)
      return {
        status: 404,
        body: { error: { code: "not_found", message: "There is no such version." } },
      };
    const now = { ...has(id) };
    if (what === "apply") {
      let part = PART;
      const lack = lacks(v);
      for (const kind of ["films", "episodes", "shows"] as const) {
        const n = Math.min(part, change === "add" ? lack[kind] : now[kind]);
        now[kind] += change === "add" ? n : -n;
        part -= n;
      }
      kept.set(id, now);
    }
    if (change === "remove")
      return {
        status: 200,
        body: goOrder({ ...now, chosen: 0, left: sum(now), more: what === "apply" && !!sum(now) }),
      };
    const lack = lacks(v);
    const body: VersionChange = {
      ...lack,
      seasons: lack.shows ? SEASONS : 0,
      showEpisodes: lack.shows ? SHOW_EPISODES : 0,
      notAuto: lack.shows ? 1 : 0,
      chosen: CHOSEN,
      left: sum(lack),
      more: what === "apply" && !!sum(lack),
      sources: [{ id: "one", name: "One", perDay: 20, days: Math.ceil(lack.films / 20) }],
    };
    return { status: 200, body: goOrder(body) };
  };
}

/** Gives new versions their ids, as the server does when they are saved. */
export function withVersionIDs(keep: NonNullable<EtherConfig["keep"]>) {
  const { versions } = keep;
  return versions
    ? {
        ...keep,
        versions: versions.map((v, i) => (v.id ? v : { ...v, id: `v_mock${Date.now()}${i}` })),
      }
    : keep;
}

/** Names the further versions at a list's preview and at open requests, if there are any. */
export function withVersionNames(
  body: unknown,
  config: EtherConfig,
  kind: "preview" | "requests",
): unknown {
  const names = (movies: boolean, shows: boolean) =>
    (config.keep?.versions ?? [])
      .filter((v) => v.id !== "household")
      .filter((v) => !v.for || (v.for === "movie" && movies) || (v.for === "show" && shows))
      .map((v): NamedVersion => ({ name: v.name ?? "", for: v.for ?? "" }));
  const add = <T extends object>(to: T, versions: NamedVersion[]) =>
    versions.length ? { ...to, versions } : to;
  if (kind === "preview") {
    const preview = body as KeptListPreview;
    return add(preview, names(preview.films.counts > 0, preview.shows.counts > 0));
  }
  const page = body as KeptRequestsAnswer;
  return {
    ...page,
    requests: page.requests.map((q) =>
      q.people.some(({ state }) => state === "open")
        ? add(q, names(q.kind === "movie", q.kind === "show"))
        : q,
    ),
  };
}
