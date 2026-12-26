import type { KeptSearch, KeptSearchPreview, UnsavedIndexer } from "../lib/keptSearches";
import { goOrder } from "./keptLists";

type Asked = { source?: string; indexer?: Partial<UnsavedIndexer>; titles?: string[] };

/** The searches for many kept titles of docs/admin-api.md: nothing is on a list at first. */
export function createKeptSearchesMock() {
  const lists = new Map<string, KeptSearch>();
  const MISSING = { films: 12, episodes: 3, seasons: 5 };
  const TOTAL = MISSING.films + MISSING.episodes + MISSING.seasons;

  return (method: string, path: string, raw: unknown, query: URLSearchParams) => {
    if (path !== "/kept/searches" && path !== "/kept/searches/preview") return undefined;
    const body = (raw ?? {}) as Asked;
    if (method === "GET") {
      // One more title is done at each read.
      for (const [source, list] of lists) {
        if (list.state !== "running") continue;
        const left = list.left - 1;
        lists.set(source, {
          ...list,
          left,
          searched: list.searched + 1,
          began: list.began + (left % 2),
          ...(left ? {} : { state: "finished", ended: new Date().toISOString() }),
        });
      }
      return { status: 200, body: goOrder({ searches: [...lists.values()] }) };
    }
    if (path.endsWith("/preview")) {
      const perDay = Math.floor((body.indexer?.dailyLimit || 100) / 4);
      const preview: KeptSearchPreview = {
        ...MISSING,
        searches: TOTAL - 1,
        listed: 0,
        notAuto: 4,
        notKept: 0,
        unread: 0,
        passed: { no_source: 1 },
        sources: body.indexer?.unlimitedDailyLimit
          ? []
          : [
              {
                id: body.source ?? body.indexer?.id ?? "",
                name: body.indexer?.name ?? body.source ?? "",
                perDay,
                ...(perDay ? { days: Math.ceil((TOTAL - 1) / perDay) } : {}),
              },
            ],
      };
      return { status: 200, body: goOrder(preview) };
    }
    const source = (method === "DELETE" ? query.get("source") : body.source) ?? "";
    const was = lists.get(source);
    if (method === "DELETE") {
      if (!was)
        return { status: 404, body: { error: { code: "not_found", message: "not_found" } } };
      const ended = was.ended ?? new Date().toISOString();
      lists.set(source, { ...was, left: 0, state: "finished", ended });
      return { status: 200, body: { stopped: true } };
    }
    const going = was && was.state !== "finished";
    const total = body.titles?.length ?? TOTAL;
    if (!going)
      lists.set(source, {
        source,
        state: "running",
        total,
        left: total,
        searched: 0,
        began: 0,
        waiting: 0,
        passed: {},
        at: new Date().toISOString(),
      });
    return { status: 200, body: { added: going ? 0 : total, left: total, total } };
  };
}
