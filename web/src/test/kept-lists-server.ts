import { vi } from "vitest";
import type { AdminsSession } from "../lib/admins";
import type {
  AskingWatchlist,
  KeptList,
  KeptListPreview,
  KeptListSource,
  KeptListVersion,
} from "../lib/keptLists";
import { goOrder } from "../mock/keptLists";
import type { FakeOptions } from "../mock/server";
import type { ExtraRoute } from "./routes";

export const refuse = (status: number, code: string) =>
  new Response(JSON.stringify({ error: { code, message: `English: ${code}` } }), {
    status,
    headers: { "Content-Type": "application/json" },
  });

export const listed = (over: Partial<KeptList> = {}): KeptList => ({
  id: 4,
  source: "collection:42",
  name: "Westerns",
  on: true,
  first: 0,
  now: false,
  shows: { seasons: "all", future: true, specials: false },
  revision: 7,
  has: 350,
  titles: { kept: 214, waiting: 36 },
  ...over,
});

type Choice = Partial<KeptList> & { seen?: number };

/**
 * A server for kept lists that holds to its own rules: a write needs the revision of the
 * list, and what was seen must be about what the list has now. What it has can be changed
 * between two requests, as another person would.
 */
export function keptListsServer(...lists: KeptList[]) {
  const at = {
    lists,
    /** The watchlists that ask for what is added to them. */
    asking: [] as AskingWatchlist[],
    /** How many titles a source has, 6 of them stopped by hand. */
    titles: 350,
    missing: [] as string[],
    /** The further versions that the household has. */
    versions: undefined as KeptListPreview["versions"],
    /** Those that a list can name. */
    named: undefined as KeptListVersion[] | undefined,
    now: { keepable: true } as Partial<KeptListSource>,
    /** Answers every read of lists in place of the server. */
    read: undefined as (() => Response) | undefined,
    /** Answers the next write in place of the server, once. */
    write: undefined as (() => Response | undefined) | undefined,
  };
  const change = (list: KeptList, over: Partial<KeptList>) => {
    const next = { ...list, ...over };
    at.lists = at.lists.some(({ id }) => id === list.id)
      ? at.lists.map((l) => (l.id === list.id ? next : l))
      : [...at.lists, next];
    return next;
  };
  const preview = ({ first = 0, now, shows, versions }: Choice): KeptListPreview => {
    const counts = now ? 0 : Math.min(first || at.titles, at.titles);
    const some = (n: number) => (counts ? n : 0);
    const seasons = shows?.seasons === "all" ? 412 : 0;
    return {
      titles: at.titles,
      counts,
      stopped: first ? 0 : some(6),
      films: { counts: Math.max(counts - 5, 0), kept: some(3), held: some(2), waiting: some(12) },
      shows: {
        counts: some(5),
        kept: 0,
        unknown: some(2),
        uncounted: 0,
        seasons: some(shows?.specials ? seasons + 5 : seasons),
        episodes: some(4000),
        upcoming: 0,
        episodesUnknown: 0,
      },
      versions: versions ? undefined : at.versions,
      without: versions ? some(2) : undefined,
    };
  };
  const answer: ExtraRoute = (method, path, raw, query) => {
    if (!path.startsWith("/kept-lists")) return undefined;
    const body = (raw ?? {}) as Choice & { yes?: boolean; asks?: boolean };
    if (method === "GET" && path === "/kept-lists") {
      if (at.read) return at.read();
      const source = query.get("source");
      const { keepable } = at.now;
      return {
        ready: !at.missing.length,
        missing: at.missing,
        lists: at.lists.filter((list) => !source || list.source === source),
        asking: at.asking.filter((list) => !source || list.source === source),
        ...(at.named ? { versions: at.named } : {}),
        ...(source
          ? { source: { source, ...(keepable ? { titles: at.titles } : {}), ...at.now } }
          : {}),
      };
    }
    if (path === "/kept-lists/preview")
      return at.now.keepable ? preview(body) : refuse(409, "list_unread");
    const list = at.lists.find(({ id }) => id === Number(path.split("/")[2]));
    if (method === "GET") {
      const from = Number(query.get("after") ?? 0);
      const count = list?.titles[query.get("state") as "kept"] ?? 0;
      const to = Math.min(from + Number(query.get("limit") ?? 50), count);
      return {
        titles: Array.from({ length: to - from }, (_, i) => ({
          key: String(from + i + 1),
          kind: "movie",
          title: from + i ? `Film ${from + i + 1}` : `The Signal of ${count}`,
        })),
        ...(to < count ? { next: String(to) } : {}),
      };
    }
    const instead = at.write;
    at.write = undefined;
    const other = instead?.();
    if (other) return other;
    if (method === "PUT" && path === "/kept-lists/asks") {
      const { source = "", asks } = body;
      at.asking = at.asking.filter((list) => list.source !== source);
      if (!asks) return { asks };
      at.asking.push({ source, viewer: Number(source.split(":")[1]), waiting: 0 });
      const kept = at.lists.find((list) => list.source === source);
      if (kept) change(kept, { on: false, titles: {} });
      return { asks };
    }
    if (method === "PUT") {
      const {
        source = "",
        first = 0,
        now = false,
        shows,
        versions,
        revision = 0,
        seen = -1,
      } = body;
      const was = at.lists.find((list) => list.source === source);
      if (!at.now.keepable) return refuse(409, "list_unread");
      if (!was?.on && at.missing.length) return refuse(409, "lists_not_ready");
      if ((was?.revision ?? 0) !== revision) return refuse(409, "changed");
      if (at.titles > seen + 100) return refuse(409, "list_changed");
      at.asking = at.asking.filter((list) => list.source !== source);
      const choice = { first, now, shows, versions, versionsGone: undefined };
      const next = { source, on: true, ...choice, revision: revision + 1 };
      return { list: change(was ?? listed(), next) };
    }
    if (!list) return refuse(404, "not_found");
    const { titles, revision } = list;
    if (path.endsWith("/answer")) {
      if (body.revision !== revision) return refuse(409, "changed");
      const { asking = 0, stopped = 0, waiting = 0, ...rest } = titles;
      const then = body.yes
        ? { waiting: waiting + asking }
        : { waiting, stopped: stopped + asking };
      change(list, { titles: { ...rest, ...then }, revision: revision + 1 });
      return { answered: true };
    }
    if (path.endsWith("/let-go")) {
      if (body.seen === undefined) return refuse(400, "invalid_request");
      if ((titles.left ?? 0) > body.seen) return refuse(409, "list_changed");
      change(list, { titles: { ...titles, left: 0 } });
      return { letGo: titles.left ?? 0 };
    }
    if (path.includes("/stopped/")) {
      change(list, { titles: { ...titles, stopped: (titles.stopped ?? 0) - 1 } });
      return { allowed: true };
    }
    // What is held leaves one by one, after the answer.
    const { kept = 0, left = 0, stopped = 0 } = titles;
    change(list, { on: false, revision: revision + 1, titles: { leaving: kept, left, stopped } });
    return { off: true };
  };
  const route: ExtraRoute = (...request) => {
    const out = answer(...request);
    return out instanceof Response ? out : goOrder(out);
  };
  return { at, route, change };
}

/**
 * Holds the answers to some requests back. The server has seen each when it is in `held`;
 * `deliver` hands its answer over, or another one in its place.
 */
export function hold(matches: (method: string, path: string) => boolean) {
  const held: { body: unknown; deliver: (instead?: Response) => void }[] = [];
  const through = globalThis.fetch;
  let holds = true;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const { pathname, search } = new URL(String(input), "http://localhost");
    const path = pathname.replace(/^\/ether\/api/, "") + search;
    const answer = await through(input, init);
    if (!holds || !matches((init?.method ?? "GET").toUpperCase(), path)) return answer;
    return new Promise<Response>((resolve) =>
      held.push({
        body: typeof init?.body === "string" ? JSON.parse(init.body) : undefined,
        deliver: (instead) => resolve(instead ?? answer),
      }),
    );
  });
  return { held, release: () => (holds = false) };
}

/** Lets the open page ask again at once, as it does by itself after a while. */
export function polls() {
  const all: { run: () => void; ms?: number; id: unknown }[] = [];
  const set = window.setInterval.bind(window);
  const clear = window.clearInterval.bind(window);
  vi.spyOn(window, "setInterval").mockImplementation(((run: () => void, ms?: number) => {
    const id = set(run, ms);
    all.push({ run, ms, id });
    return id;
  }) as typeof window.setInterval);
  vi.spyOn(window, "clearInterval").mockImplementation(((id: unknown) => {
    const i = all.findIndex((one) => one.id === id);
    if (i >= 0) all.splice(i, 1);
    clear(id as number);
  }) as typeof window.clearInterval);
  return (ms: number) => all.filter((one) => one.ms === ms).forEach(({ run }) => run());
}

export const admins = (...permissions: string[]): FakeOptions => ({
  bootstrap: {
    admins: {
      id: 2,
      name: "Sam",
      role: { id: 1, name: "Helper", permissions, members: 1 },
    } as AdminsSession,
  },
});
