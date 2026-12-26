import type { KeptList, KeptListPreview, KeptListVersion, KeptListsAnswer } from "../lib/keptLists";
import type { KeepVersion } from "../lib/types";

/** `?keptLists=`: how the demo's lists start. Without it the server keeps no lists. */
export const KEPT_LIST_SCENES = [
  "off",
  "on",
  "asks",
  "trouble",
  "missing",
  "keepoff",
  "unbuilt",
  "unread",
  "large",
  "requests",
] as const;
export type KeptListScene = (typeof KEPT_LIST_SCENES)[number];

export const KEPT_LIST_COLLECTION = "42";

type Answer = { status: number; body: unknown };
const ok = (body: unknown): Answer => ({ status: 200, body: goOrder(body) });

/** An answer with its keys in the order in which the server sends them. */
export function goOrder(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(goOrder);
  if (!value || typeof value !== "object") return value;
  return Object.fromEntries(
    Object.entries(value)
      .toSorted(([a], [b]) => (a < b ? -1 : 1))
      .map(([key, value]) => [key, goOrder(value)]),
  );
}
const refuse = (status: number, code: string): Answer => ({
  status,
  body: { error: { code, message: code } },
});

/** The kept lists of docs/admin-api.md, with one row for each source that is switched on. */
export function createKeptListsMock(scene?: KeptListScene, household = (): KeepVersion[] => []) {
  /** Those that a list can name, none while there is the first one alone. */
  const versions = (): KeptListVersion[] => {
    const first = household().find((v) => v.id === "household")?.name ?? "";
    const further = household().filter((v) => v.id !== "household" && v.for !== "none");
    return further.length
      ? [{ id: "household", name: first }, ...further.map(({ id, name = "" }) => ({ id, name }))]
      : [];
  };
  const names = new Map<string, string>();
  const shown = (list: KeptList): KeptList => {
    versions().forEach(({ id, name }) => names.set(id, name));
    const gone = (list.versions ?? []).filter(
      (id) => id !== "household" && !versions().some((v) => v.id === id),
    );
    const versionsGone = gone.map((id) => ({ id, name: names.get(id) ?? "" }));
    return gone.length ? { ...list, versionsGone } : list;
  };
  const rows = new Map<string, KeptList>();
  // `requests`: one watchlist asks for what is added to it.
  const asking = new Set(scene === "requests" ? ["watchlist:2"] : []);
  let nextID = 4;
  let built = scene !== "unbuilt";
  // `large`: long names and numbers.
  const TITLES = scene === "large" ? 125_000 : 350;
  const FILMS = scene === "large" ? 98_000 : 280;
  const name =
    scene === "large" ? "Every western, eastern and noir that anyone recommended" : "Westerns";
  const missing =
    scene === "missing"
      ? ["feed", "monitor", "accounts", "servers"]
      : scene === "keepoff"
        ? ["keep"]
        : [];
  const nameOf = (source: string) =>
    source === `collection:${KEPT_LIST_COLLECTION}` ? name : "Alex";
  const begin = (source: string, choice: Partial<KeptList>): KeptList => ({
    id: nextID++,
    source,
    name: nameOf(source),
    on: true,
    first: 0,
    now: false,
    shows: { seasons: "all", future: true, specials: false },
    revision: 1,
    has: TITLES,
    titles: { kept: 214, waiting: 36 },
    readAt: new Date(Date.now() - 20 * 60_000).toISOString(),
    newAt: new Date(Date.now() - 20 * 60_000).toISOString(),
    ...choice,
  });
  const start = (source: string) => {
    if (
      !scene ||
      !["on", "asks", "trouble", "large", "keepoff"].includes(scene) ||
      rows.has(source)
    )
      return;
    rows.set(
      source,
      begin(source, {
        revision: 7,
        titles: {
          ...(scene === "large"
            ? { kept: 98_214, waiting: 21_036, asking: 3_141 }
            : { kept: 214, waiting: 36 }),
          left: 6,
          stopped: 3,
          ...(scene === "asks" ? { asking: 30 } : {}),
        },
        ...(scene === "trouble"
          ? { trouble: "old", newAt: new Date(Date.now() - 16 * 86_400_000).toISOString() }
          : {}),
      }),
    );
  };

  return (method: string, path: string, body: unknown, query: URLSearchParams) => {
    if (method === "POST" && path === `/collections/${KEPT_LIST_COLLECTION}/rebuild`) built = true;
    if (!scene || !path.startsWith("/kept-lists")) return undefined;
    const kept = method !== "PUT" && !/\/(answer|stopped\/\d+)$/.test(path);
    if (scene === "keepoff" && !kept) return refuse(409, "keep_off");
    const byID = [...rows.values()].find(({ id }) => id === Number(path.split("/")[2]));
    if (method === "GET" && path === "/kept-lists") {
      const source = query.get("source");
      if (!source) {
        start(`collection:${KEPT_LIST_COLLECTION}`);
        if (rows.size && !rows.has("collection:7")) {
          if (!rows.has("watchlist:2")) rows.set("watchlist:2", begin("watchlist:2", {}));
          rows.set(
            "collection:7",
            begin("collection:7", { name: undefined, on: false, titles: { left: 6, stopped: 3 } }),
          );
        }
      }
      if (source) start(source);
      // What a list that is off had leaves it bit by bit.
      for (const [key, list] of rows) {
        const { leaving = 0, left = 0, ...titles } = list.titles;
        const now = Math.min(leaving, 50);
        if (now)
          rows.set(key, {
            ...list,
            titles: { ...titles, leaving: leaving - now, left: left + now },
          });
      }
      const row = source ? rows.get(source) : undefined;
      const answer: KeptListsAnswer = {
        ready: missing.length === 0,
        missing,
        lists: (source ? (row ? [row] : []) : [...rows.values()]).map(shown),
        ...(versions().length ? { versions: versions() } : {}),
        asking: [...asking]
          .filter((asks) => !source || asks === source)
          .map((asks) => ({
            source: asks,
            viewer: Number(asks.split(":")[1]),
            name: nameOf(asks),
            waiting: 3,
            readAt: new Date(Date.now() - 20 * 60_000).toISOString(),
          })),
      };
      if (source)
        answer.source =
          source === "collection:7"
            ? { source, keepable: false, why: "gone" }
            : !built
              ? { source, name: nameOf(source), keepable: false, why: "not-built" }
              : {
                  source,
                  name: nameOf(source),
                  keepable: true,
                  titles: TITLES,
                  ...(scene === "unread" ? { neverRead: true } : {}),
                };
      return ok(answer);
    }
    const choice = body as Partial<KeptList> & { seen?: number };
    if (method === "POST" && path === "/kept-lists/preview") {
      if (scene === "unread" && (choice.now || choice.first)) return refuse(409, "never_read");
      const counts = choice.now ? 0 : Math.min(choice.first || TITLES, TITLES);
      const films = Math.round((counts * FILMS) / TITLES);
      const shows = counts - films;
      const seasons = choice.shows?.seasons === "none" ? 0 : shows * 6;
      const preview: KeptListPreview = {
        titles: TITLES,
        counts,
        stopped: 0,
        ...(choice.versions?.some((id) => id !== "household") && counts
          ? { without: Math.min(counts, 35) }
          : {}),
        films: {
          counts: films,
          kept: Math.min(films, 32),
          held: 30,
          waiting: Math.min(Math.max(films - 32, 0), 12),
        },
        shows: {
          counts: shows,
          kept: Math.min(shows, 8),
          unknown: 0,
          uncounted: 0,
          seasons,
          episodes: seasons * 10,
          upcoming: shows * 2,
          episodesUnknown: 0,
        },
      };
      return ok(preview);
    }
    if (method === "PUT" && path === "/kept-lists/asks") {
      const { source, asks } = body as { source: string; asks: boolean };
      const was = rows.get(source);
      if (asks) {
        asking.add(source);
        if (was?.on) rows.set(source, { ...was, on: false, titles: {} });
      } else asking.delete(source);
      return ok({ asks });
    }
    if (method === "PUT" && path === "/kept-lists") {
      const source = choice.source!;
      asking.delete(source);
      const was = rows.get(source);
      if (!was?.on && missing.length) return refuse(409, "lists_not_ready");
      if ((was?.revision ?? 0) !== (choice.revision ?? 0)) return refuse(409, "changed");
      const { first = 0, now = false, shows, versions } = choice;
      const list = begin(source, {
        ...was,
        on: true,
        first,
        now,
        shows,
        versions,
        revision: (was?.revision ?? 0) + 1,
        titles: was?.titles ?? { waiting: now ? 0 : first || TITLES },
      });
      rows.set(source, list);
      return ok({ list });
    }
    if (!byID) return refuse(404, "not_found");
    const less = (state: "left" | "stopped", by: number) =>
      rows.set(byID.source, {
        ...byID,
        titles: { ...byID.titles, [state]: (byID.titles[state] ?? 0) - by },
      });
    if (method === "DELETE" && path.startsWith(`/kept-lists/${byID.id}/stopped/`)) {
      less("stopped", 1);
      return ok({ allowed: true });
    }
    if (method === "POST" && path.endsWith("/let-go")) {
      const letGo = byID.titles.left ?? 0;
      if (letGo > (body as { seen: number }).seen) return refuse(409, "list_changed");
      less("left", letGo);
      return ok({ letGo });
    }
    if (method === "DELETE" && path === `/kept-lists/${byID.id}`) {
      const { kept = 0, left = 0, stopped = 0 } = byID.titles;
      const titles = { leaving: kept, left, stopped };
      rows.set(byID.source, { ...byID, on: false, revision: byID.revision + 1, titles });
      return ok({ off: true });
    }
    if (method === "POST" && path.endsWith("/answer")) {
      const { revision, yes } = body as { revision: number; yes: boolean };
      if (revision !== byID.revision) return refuse(409, "changed");
      const { asking = 0, waiting = 0, stopped = 0, ...titles } = byID.titles;
      rows.set(byID.source, {
        ...byID,
        revision: revision + 1,
        titles: {
          ...titles,
          waiting: waiting + (yes ? asking : 0),
          stopped: stopped + (yes ? 0 : asking),
        },
      });
      return ok({ answered: true });
    }
    if (method === "GET" && path.endsWith("/titles")) {
      const count = byID.titles[query.get("state") as keyof KeptList["titles"]] ?? 0;
      const from = Number(query.get("after") ?? 0);
      const to = Math.min(from + Number(query.get("limit") ?? 50), count);
      return ok({
        titles: Array.from({ length: to - from }, (_, i) => ({
          key: String(1000000000000001 + from + i),
          kind: "movie",
          title: `The Long Ride ${from + i + 1}`,
          year: 1950 + from + i,
        })),
        ...(to < count ? { next: String(to) } : {}),
      });
    }
    return undefined;
  };
}
