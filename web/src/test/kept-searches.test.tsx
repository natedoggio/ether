import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  keptSearchLine,
  keptSearchWhy,
  unsavedIndexer,
  type KeptSearch,
  type KeptSearchPreview,
} from "../lib/keptSearches";
import type { Indexer } from "../lib/types";
import { calls } from "./harness";
import { refuse } from "./kept-lists-server";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 6000 };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const list = (over: Partial<KeptSearch> = {}): KeptSearch => ({
  source: "",
  state: "running",
  total: 120,
  left: 80,
  searched: 38,
  began: 21,
  waiting: 0,
  passed: { target: 2 },
  ...over,
});
const COUNT: KeptSearchPreview = {
  films: 12,
  episodes: 1,
  seasons: 5,
  searches: 17,
  listed: 0,
  notKept: 0,
  notAuto: 4,
  unread: 0,
  passed: { no_source: 1, busy: 2 },
  sources: [{ id: "ix", name: "One", perDay: 5, days: 4 }],
};
const saved: Indexer = {
  id: "ix",
  name: "One",
  url: "https://one.invalid",
  apiKey: "secret",
  dailyLimit: 20,
  dailyGrabs: 0,
  priority: 1,
  enabled: true,
  movieCategories: null,
  tvCategories: null,
  protocol: "usenet",
};

/** The routes for searches, whose answers a test can change. */
function server(...lists: KeptSearch[]) {
  const at = {
    lists,
    count: COUNT,
    start: undefined as Response | undefined,
    route(method: string, path: string, body: unknown, query: URLSearchParams): unknown {
      if (path === "/kept/searches/preview") return at.count;
      if (path !== "/kept/searches") return undefined;
      if (method === "GET") return { searches: at.lists };
      if (method === "DELETE") {
        const source = query.get("source") ?? "";
        at.lists = at.lists.map((l) =>
          l.source === source ? { ...l, state: "finished", left: 0 } : l,
        );
        return { stopped: true };
      }
      if (at.start) return at.start;
      const { source } = body as { source: string };
      at.lists = [...at.lists.filter((l) => l.source !== source), list({ source, left: 120 })];
      return { added: 120, total: 120, left: 120 };
    },
  };
  return at;
}

const indexers = (s: ReturnType<typeof server>, on = true, ix = saved) =>
  renderAppWith("/sources/indexers", s.route, {}, ({ state }) => {
    state.config.indexers = [ix];
    state.config.keep = { ...state.config.keep, enabled: on };
  });
const button = (name: string | RegExp) => screen.findByRole("button", { name }, WAIT);
const searched = (fake: ReturnType<typeof indexers>["fake"]) =>
  fake.state.calls.filter(({ path }) => path.startsWith("/kept/searches"));

const starts = (fake: ReturnType<typeof indexers>["fake"]) =>
  searched(fake).filter(({ method, path }) => method === "POST" && path === "/kept/searches");

describe("one line for a list of searches", () => {
  it.each<[string, Partial<KeptSearch>]>([
    ["Looking for kept titles: 40 of 120", {}],
    ["Kept titles looked for: 38, found: 21", { state: "finished", left: 0 }],
  ])("says %s", (want, over) => {
    expect(keptSearchLine(list(over))).toBe(want);
  });

  const until = new Date(Date.now() + 3 * 3600_000 + 1000).toISOString();
  it.each<[string, Partial<KeptSearch>]>([
    ["", {}],
    ["The share of the day for this is used up · Retries in 3 hours", { state: "day_used", until }],
    ["The indexer does not answer · Retries in 3 hours", { state: "no_answer", until }],
    ["Waiting · Retries in 3 hours", { state: "resting", until }],
    ["The indexer is switched off", { state: "source_off", until }],
    ["Nothing here can take what it has", { state: "adds_off", until }],
    ["Waiting", { state: "room", until }],
    ["Waiting", { state: "older_server", until }],
    ["Waiting", { state: "off" }],
    ["", { state: "finished", passed: {} }],
    ["Passed over: 3", { state: "finished", passed: { has_copy: 1, no_source: 2 } }],
    ["Still waiting for an account: 4", { state: "finished", passed: { waits: 4 } }],
    [
      "The indexer did not answer for: 12 · Passed over: 1",
      { state: "finished", passed: { no_answer: 12, busy: 1 } },
    ],
  ])("says why it waits, or what it passed over: %s", (want, over) => {
    expect(keptSearchWhy(list(over)).join(" · ")).toBe(want);
  });
});

describe("missing titles at an indexer", () => {
  it("asks nothing and shows nothing while Keep is off", async () => {
    const { fake } = indexers(server(), false);
    fireEvent.click(await button("Edit One"));
    await button("More options");
    expect(screen.queryByRole("button", { name: "Search missing titles here" })).toBeNull();
    expect(searched(fake)).toHaveLength(0);
  });

  it("counts first, starts when told so, and can be stopped", async () => {
    const { fake } = indexers(server());
    fireEvent.click(await button("Edit One"));
    fireEvent.click(await button("Search missing titles here"));
    await screen.findByText("Without a copy: 12 movies · 5 seasons · 1 episode", {}, WAIT);
    for (const line of [
      "About 4 days",
      "Nothing for them can come from here: 1",
      "Left out for now: 2",
      "Episodes left out, because their shows add nothing by themselves: 4",
    ])
      expect(screen.getByText(line)).toBeInTheDocument();
    expect(starts(fake)).toHaveLength(0);
    fireEvent.click(await button("Start"));
    const stop = await button("Stop");
    expect(screen.queryByRole("button", { name: "Search missing titles here" })).toBeNull();
    expect(starts(fake).map(({ body }) => body)).toEqual([{ source: "ix" }]);
    fireEvent.click(stop);
    await screen.findByText(/^Kept titles looked for/, {}, WAIT);
    await button("Search missing titles here");
    expect(fake.state.calls.filter(({ method }) => method === "DELETE")).toEqual([
      expect.objectContaining({ path: "/kept/searches?source=ix" }),
    ]);
  });

  it("starts nothing where there is nothing to look for", async () => {
    const s = server();
    s.count = { ...COUNT, films: 0, episodes: 0, seasons: 0, searches: 0, notAuto: 0, passed: {} };
    indexers(s);
    fireEvent.click(await button("Edit One"));
    fireEvent.click(await button("Search missing titles here"));
    await screen.findByText("No kept title is without a copy.", {}, WAIT);
    expect(await button("Start")).toBeDisabled();
  });

  it("starts nothing where the daily limit leaves nothing", async () => {
    const s = server();
    s.count = { ...COUNT, sources: [{ id: "ix", name: "One", perDay: 0 }] };
    indexers(s);
    fireEvent.click(await button("Edit One"));
    fireEvent.click(await button("Search missing titles here"));
    await screen.findByText("The daily limit leaves nothing for this.", {}, WAIT);
    expect(await button("Start")).toBeDisabled();
    cleanup();
    const fake = await add(s, true);
    expect(starts(fake)).toHaveLength(0);
  });

  it("says why it waits, at the card and in the drawer", async () => {
    indexers(server(list({ source: "ix", state: "no_answer" })));
    await screen.findByText(
      "Looking for kept titles: 40 of 120 · The indexer does not answer",
      {},
      WAIT,
    );
    fireEvent.click(await button("Edit One"));
    await button("Stop");
    expect(screen.getByText("The indexer does not answer")).toBeInTheDocument();
  });

  it("is offered at a plugin's source, but not at one for its own library", async () => {
    const s = server();
    const plugin = (id: string, ownLibrary?: boolean) => ({
      id: `plugin:${id}`,
      plugin: id,
      name: id,
      enabled: true,
      pluginEnabled: true,
      placed: false,
      priority: 1,
      rolesOff: [],
      ownLibrary,
    });
    const route: typeof s.route = (method, path, body, query) =>
      path === "/indexer-order"
        ? {
            order: ["ix", "plugin:Shared", "plugin:Books"],
            plugins: [plugin("Shared"), plugin("Books", true)],
          }
        : s.route(method, path, body, query);
    indexers({ ...s, route });
    fireEvent.click(await button("Edit Books"));
    await button("Save indexer");
    expect(screen.queryByRole("button", { name: "Search missing titles here" })).toBeNull();
    fireEvent.click(await button("Cancel"));
    fireEvent.click(await button("Edit Shared"));
    await button("Search missing titles here");
  });

  it.each([
    [true, 0],
    [false, 1],
  ])("is offered at an indexer of Prowlarr only while that is on (off: %s)", async (off, n) => {
    const s = server();
    renderAppWith("/sources/indexers", s.route, {}, ({ state }) => {
      state.config.indexers = [{ ...saved, id: "prowlarr-1" }];
      state.config.keep = { ...state.config.keep, enabled: true };
      state.config.prowlarr = { ...state.config.prowlarr, disabled: off };
    });
    fireEvent.click(await button("Edit One"));
    await button("Save indexer");
    expect(screen.queryAllByRole("button", { name: "Search missing titles here" })).toHaveLength(n);
  });

  it("says that nothing can come from there", async () => {
    const s = server();
    s.start = refuse(409, "nothing_to_search");
    indexers(s);
    fireEvent.click(await button("Edit One"));
    fireEvent.click(await button("Search missing titles here"));
    await screen.findByText(/^Without a copy/, {}, WAIT);
    fireEvent.click(await button("Start"));
    await screen.findByText("No kept title without a copy can come from here.", {}, WAIT);
  });

  it("says so when the indexer is gone", async () => {
    const s = server();
    s.start = refuse(404, "source_gone");
    indexers(s);
    fireEvent.click(await button("Edit One"));
    fireEvent.click(await button("Search missing titles here"));
    await screen.findByText(/^Without a copy/, {}, WAIT);
    fireEvent.click(await button("Start"));
    await screen.findByText("This indexer is not there any more.", {}, WAIT);
  });

  it("asks again how far the search is once an indexer was saved", async () => {
    const { fake } = indexers(server());
    fireEvent.click(await button("Edit One"));
    await button("Search missing titles here");
    const reads = () => searched(fake).filter(({ method }) => method === "GET").length;
    const before = reads();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Uno" } });
    fireEvent.click(await button("Save indexer"));
    await waitFor(() => expect(reads()).toBeGreaterThan(before), WAIT);
  });

  it("is not offered at an indexer that is switched off, whose list still stops", async () => {
    indexers(server(list({ source: "ix", state: "source_off" })), true, {
      ...saved,
      enabled: false,
    });
    fireEvent.click(await button("Edit One"));
    await button("Stop");
    expect(screen.queryByRole("button", { name: "Search missing titles here" })).toBeNull();
  });

  async function add(s: ReturnType<typeof server>, tick: boolean) {
    const { fake } = indexers(s);
    await button("Edit One");
    fireEvent.click(await button("Add indexer"));
    fireEvent.click(await screen.findByText("Newznab or Torznab URL…", {}, WAIT));
    const box = await screen.findByRole("switch", { name: "Search missing titles here" }, WAIT);
    expect(box).not.toBeChecked();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Two" } });
    fireEvent.change(screen.getByLabelText("URL"), { target: { value: "https://two.invalid" } });
    fireEvent.change(screen.getByLabelText("API key"), { target: { value: "hush" } });
    if (tick) {
      fireEvent.click(box);
      await screen.findByText(/^Without a copy/, {}, WAIT);
    }
    fireEvent.click(await button("Save indexer"));
    await waitFor(() => expect(calls(fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    return fake;
  }

  it("is not offered at a new indexer that is switched off", async () => {
    const { fake } = indexers(server());
    await button("Edit One");
    fireEvent.click(await button("Add indexer"));
    fireEvent.click(await screen.findByText("Newznab or Torznab URL…", {}, WAIT));
    const here = { name: "Search missing titles here" };
    fireEvent.click(await screen.findByRole("switch", here, WAIT));
    fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
    await waitFor(() => expect(screen.queryByRole("switch", here)).toBeNull(), WAIT);
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Two" } });
    fireEvent.change(screen.getByLabelText("URL"), { target: { value: "https://two.invalid" } });
    fireEvent.change(screen.getByLabelText("API key"), { target: { value: "hush" } });
    fireEvent.click(await button("Save indexer"));
    await waitFor(() => expect(calls(fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(starts(fake)).toHaveLength(0);
  });

  it("starts nothing at a new indexer by itself", async () => {
    const fake = await add(server(), false);
    expect(searched(fake).filter(({ method }) => method !== "GET")).toHaveLength(0);
  });

  it("starts at a new indexer after it was saved, if the box is ticked", async () => {
    const fake = await add(server(), true);
    await waitFor(() => expect(starts(fake)).toHaveLength(1), WAIT);
    const { id } = fake.state.config.indexers!.at(-1)!;
    expect(starts(fake)[0]!.body).toEqual({ source: id });
    const order = fake.state.calls.map(({ method, path }) => `${method} ${path}`);
    expect(order.indexOf("PUT /config/indexers")).toBeLessThan(
      order.indexOf("POST /kept/searches"),
    );
    // How it is reached and its key stay out of the preview, and the box out of its settings.
    const previews = calls(fake, "POST", "/kept/searches/preview").map(({ body }) => body);
    expect(previews.length).toBeGreaterThan(0);
    expect(JSON.stringify(previews)).not.toMatch(/hush|two\.invalid/);
    expect(JSON.stringify(calls(fake, "PUT", "/config/indexers")[0]!.body)).not.toMatch(/search/i);
    await screen.findByText("Looking for kept titles: 0 of 120", {}, WAIT);
  });

  it("keeps the indexer when the search could not start", async () => {
    const s = server();
    s.start = refuse(409, "nothing_to_search");
    const fake = await add(s, true);
    await waitFor(() => expect(starts(fake)).toHaveLength(1), WAIT);
    expect(fake.state.config.indexers).toHaveLength(2);
  });
});

it("tells of an unsaved indexer only what the count needs", () => {
  expect(Object.keys(unsavedIndexer(saved)).sort()).toEqual([
    "dailyLimit",
    "enabled",
    "id",
    "kind",
    "name",
    "onlyWhereChosen",
    "protocol",
    "unlimitedDailyLimit",
  ]);
});
