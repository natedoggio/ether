import { readFileSync } from "node:fs";
import path from "node:path";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BetterCopy } from "../components/kept/BetterCopy";
import { TitleVersions } from "../components/kept/TitleVersions";
import type { KeptCopyAnswer, KeptCopyTitle } from "../lib/keptUpgrade";
import type { TitleVersion, VersionsOfTitle } from "../lib/keptVersions";
import { buildCatalog } from "../mock/data";
import { calls } from "./harness";
import { renderAppWith } from "./routes";

const FILM = "1000000000000200";
beforeEach(() => void vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(cleanup);
afterEach(() => void vi.useRealTimers());
afterEach(() => void vi.unstubAllGlobals());

const HOME: TitleVersion = { id: "household", name: "", profile: "4K", kept: true };
const PHONES: TitleVersion = { id: "v_1", name: "Phones", profile: "SD", kept: true };
const TV: TitleVersion = { id: "v_2", name: "TV", profile: "HD", kept: false };
const ready: KeptCopyTitle = {
  key: FILM,
  state: "ready",
  status: "ready",
  upgrade: { state: "below", why: "quality" },
  release: { name: "Film.2026.2160p.WEB-DL" },
};
const missing: KeptCopyTitle = {
  key: FILM,
  version: "v_1",
  state: "not-held/no-release",
  status: "waiting",
};
const answer = (
  is: Partial<VersionsOfTitle> = {},
  titles: KeptCopyTitle[] = [ready, missing],
  history: KeptCopyAnswer["history"] = [],
): KeptCopyAnswer => ({
  keeps: [{ profile: "4K", titles }],
  history,
  versions: { all: [HOME, PHONES, TV], chosen: false, byShow: false, goes: [], ...is },
});
const refuse = (status: number, code: string) =>
  Response.json({ error: { code, message: `server says ${code}` } }, { status });

/** The component alone, with a server that gives `read` and answers a write with `write`. */
function open(
  read: unknown,
  write: () => Response = () => Response.json({}),
  element = <TitleVersions titleKey={FILM} otherwise={<p>One version</p>} />,
) {
  const server = { read, sent: [] as string[] };
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      server.sent.push(
        [method, String(input).replace(/^.*\/api/, ""), init?.body].filter(Boolean).join(" "),
      );
      if (method !== "GET") return Promise.resolve(write());
      return Promise.resolve(
        server.read instanceof Response ? server.read.clone() : Response.json(server.read),
      );
    }),
  );
  render(<MemoryRouter>{element}</MemoryRouter>);
  return server;
}
const line = async (name: string) => within(await screen.findByRole("listitem", { name }));
const settle = () => act(() => vi.advanceTimersByTimeAsync(50));
const READ = `GET /kept/${FILM}?details=1`;

describe("the versions of a title", () => {
  it("say where each of them is", async () => {
    open(answer());
    const home = await line("At home");
    home.getByText("4K · Ready");
    home.getByText("Film.2026.2160p.WEB-DL");
    home.getByText("A better quality is wanted.");
    expect(home.getByRole("switch")).toBeChecked();
    const phones = await line("Phones");
    phones.getByText("SD · Waiting");
    phones.getByRole("button", { name: "Search" });
    const tv = await line("TV");
    tv.getByText("HD · Not kept in it");
    expect(tv.getByRole("switch")).not.toBeChecked();
    expect(tv.queryByRole("button")).toBeNull();
    screen.getByText("As the household has it");
    expect(screen.queryByRole("button", { name: "As the household has it" })).toBeNull();
  });

  it("say of which one nobody is left to ask", async () => {
    open(answer({}, [ready, { ...missing, noSources: true }]));
    const nobody = "With this profile nobody is left to ask for this version.";
    (await line("Phones")).getByText(nobody);
    expect((await line("At home")).queryByText(nobody)).toBeNull();
  });

  it("are switched one by one, by the ids of the settings", async () => {
    const server = open(answer());
    fireEvent.click((await line("TV")).getByRole("switch"));
    await settle();
    fireEvent.click((await line("Phones")).getByRole("switch"));
    await settle();
    expect(server.sent).toEqual([
      READ,
      `PUT /kept/${FILM}/versions {"versions":["household","v_1","v_2"],"was":["household","v_1"]}`,
      READ,
      `PUT /kept/${FILM}/versions {"versions":["household"],"was":["household","v_1"]}`,
      READ,
    ]);
  });

  it.each<[string, RegExp]>([
    ["changed", /^This title changed meanwhile/],
    ["version_gone", /^The household does not give this version to titles any more/],
    ["not_found", /^It is not kept in this version any more/],
    ["no_version", /^A title is kept in one version at least/],
    ["older_server", /^Another Ether server runs an older version/],
    ["keep_off", /^Keep is switched off on this server/],
    ["a_later_code", /^server says a_later_code$/],
  ])("say why one stays as it is: %s", async (code, words) => {
    open(answer(), () => refuse(409, code));
    const phones = await line("Phones");
    fireEvent.click(phones.getByRole("switch"));
    expect(await phones.findByRole("alert")).toHaveTextContent(words);
    expect(phones.getByRole("switch")).toBeChecked();
  });

  it("say why one is not switched on that is gone since", async () => {
    const server = open(answer(), () => {
      server.read = answer({ all: [HOME, PHONES] });
      return refuse(409, "version_gone");
    });
    fireEvent.click((await line("TV")).getByRole("switch"));
    expect(await screen.findByRole("alert")).toHaveTextContent(/^The household does not give this/);
    expect(screen.queryByRole("listitem", { name: "TV" })).toBeNull();
  });

  it("are looked for each by itself, with what came of it", async () => {
    const server = open(answer());
    fireEvent.click((await line("Phones")).getByRole("button", { name: "Search" }));
    await settle();
    server.read = answer({}, [{ ...ready, upgrade: { state: "below", searching: true } }, missing]);
    fireEvent.click(
      (await line("At home")).getByRole("button", { name: "Look for a better copy" }),
    );
    await settle();
    expect(server.sent).toEqual([
      READ,
      `POST /kept/${FILM}/search?version=v_1`,
      READ,
      `POST /kept/${FILM}/search?version=household`,
      READ,
    ]);
    (await line("At home")).getByRole("button", { name: "Looking for a better copy…" });
    // What the other version's search came to is not told of this one.
    const at = new Date().toISOString();
    server.read = answer({}, undefined, [
      { event: "replaced", at, version: "v_1" },
      { event: "searched", at, result: "none-better" },
    ]);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    (await line("At home")).getByText(/^Nothing better found/);
    expect((await line("Phones")).queryByText(/^Replaced by/)).toBeNull();
  });

  it("are searched for with one press, and each says what came of it", async () => {
    const server = open(answer());
    const all = await screen.findByRole("button", { name: "Search for all versions" });
    fireEvent.click(all);
    server.read = answer({}, [
      { ...ready, upgrade: { state: "below", searching: true } },
      { ...missing, working: true },
    ]);
    await settle();
    expect(server.sent).toEqual([READ, `POST /kept/${FILM}/search`, READ]);
    expect(all).toHaveAttribute("aria-disabled", "true");
    fireEvent.click(all);
    await settle();
    expect(server.sent).toHaveLength(3);
    const at = new Date().toISOString();
    server.read = answer({}, undefined, [{ event: "searched", at, result: "none-better" }]);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    (await line("At home")).getByText(/^Nothing better found/);
    expect(all).toHaveAttribute("aria-disabled", "false");
  });

  it("can be searched for together while one is looked for already", async () => {
    open(answer({}, [ready, { ...missing, working: true }]));
    const all = await screen.findByRole("button", { name: "Search for all versions" });
    expect(all).toHaveAttribute("aria-disabled", "false");
  });

  it("say why nothing is searched for", async () => {
    open(answer(), () => refuse(409, "a_later_code"));
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/^server says a_later_code$/);
  });

  it("tell of a common search only where it was begun", async () => {
    const off: KeptCopyTitle = { ...ready, version: "v_2", upgrade: { state: "off" } };
    const all = [HOME, PHONES, { ...TV, kept: true }];
    const server = open(answer({ all }, [ready, missing, off]));
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    server.read = answer({ all }, [
      { ...ready, upgrade: { state: "below", searching: true } },
      { ...missing, working: true },
      off,
    ]);
    await settle();
    const over = /^The search ended without a better copy/;
    expect(screen.queryByText(over)).toBeNull();
    // The one that missed its copy has its first, and the other has found nothing.
    server.read = answer({ all }, [ready, { ...ready, version: "v_1" }, off]);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    (await line("At home")).getByText(over);
    expect((await line("Phones")).queryByText(over)).toBeNull();
    expect((await line("TV")).queryByText(over)).toBeNull();
  });

  // The server's own words for it (internal/admin, TestKeptFollowsForThePage).
  it("can be searched for while one waits for another's download", async () => {
    const told = JSON.parse(
      readFileSync(
        path.resolve(__dirname, "../../../internal/admin/testdata/kept-follows.json"),
        "utf8",
      ),
    ) as Record<"better" | "missing", KeptCopyTitle[]>;
    const server = open(answer({}, told.better));
    const all = await screen.findByRole("button", { name: "Search for all versions" });
    expect(all).toHaveAttribute("aria-disabled", "false");
    const home = (await line("At home")).getByRole("button", { name: /Looking for a better copy/ });
    expect(home).toHaveAttribute("aria-disabled", "true");
    fireEvent.click((await line("Phones")).getByRole("button", { name: "Look for a better copy" }));
    await settle();
    expect(server.sent[1]).toBe(`POST /kept/${FILM}/search?version=v_1`);
    // One that misses its copy as well, but not one that has its own add.
    cleanup();
    open(answer({}, told.missing));
    (await line("Phones")).getByRole("button", { name: "Search" });
    expect((await line("At home")).queryByRole("button")).toBeNull();
  });

  it("claim no search for one that was looked for already", async () => {
    const searching = { state: "below", why: "quality", searching: true };
    const server = open(
      answer({}, [
        { ...ready, upgrade: searching },
        { ...ready, version: "v_1" },
      ]),
    );
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    server.read = answer({}, [
      { ...ready, upgrade: searching },
      { ...ready, version: "v_1", upgrade: searching },
    ]);
    await settle();
    server.read = answer({}, [ready, { ...ready, version: "v_1" }]);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    await settle();
    (await line("Phones")).getByText("The search ended without a better copy.");
    expect(
      (await line("At home")).queryByText("The search ended without a better copy."),
    ).toBeNull();
  });

  it("do not take a first copy for a search in vain", async () => {
    const server = open(answer());
    fireEvent.click((await line("Phones")).getByRole("button", { name: "Search" }));
    server.read = answer({}, [ready, { ...missing, working: true }]);
    await settle();
    server.read = answer({}, [ready, { ...ready, version: "v_1" }]);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    const phones = await line("Phones");
    phones.getByText("SD · Ready");
    expect(phones.queryByText(/^The search ended/)).toBeNull();
  });

  it("name the profile that replaces nothing, and tell it once", async () => {
    const all = [
      { ...HOME, kept: false },
      { ...PHONES, id: "all" },
      { ...TV, kept: true },
    ];
    const titles: KeptCopyTitle[] = [
      { ...ready, version: "all" },
      { ...ready, version: "v_2", upgrade: { state: "off" } },
    ];
    open(answer({ all }, titles), () => refuse(409, "upgrades_off"));
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/HD/);
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  });

  it("name the first one here whose profile replaces nothing", async () => {
    const off = { ...ready, upgrade: { state: "off" } };
    // The server has them the other way round. The first one cannot be bettered any more.
    const titles = [ready, { ...off, version: "v_2" }, { ...off, version: "v_1" }];
    const all = [HOME, PHONES, { ...TV, kept: true }];
    open(answer({ all }, titles), () => refuse(409, "upgrades_off"));
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/SD/);
  });

  it("are searched for together also if only their show keeps them", async () => {
    const server = open(answer({ byShow: true }));
    fireEvent.click(await screen.findByRole("button", { name: "Search for all versions" }));
    await settle();
    expect(server.sent[1]).toBe(`POST /kept/${FILM}/search`);
  });

  it.each<[string, Partial<VersionsOfTitle>, KeptCopyTitle[]]>([
    ["with one alone", { all: [HOME, { ...PHONES, kept: false }, TV] }, [ready]],
    [
      "with nothing to look for",
      {},
      [
        { ...ready, upgrade: { state: "off" } },
        { ...missing, pick: { status: "failed" } },
      ],
    ],
  ])("have no common search %s", async (_, is, titles) => {
    open(answer(is, titles));
    await line("At home");
    expect(screen.queryByRole("button", { name: "Search for all versions" })).toBeNull();
  });

  it("take back a pick for one of them", async () => {
    const server = open(answer({}, [ready, { ...missing, pick: { status: "failed" } }]));
    const phones = await line("Phones");
    phones.getByText("A release was picked for this title.");
    expect(phones.queryByRole("button", { name: "Search" })).toBeNull();
    fireEvent.click(phones.getByRole("button", { name: "Let Ether choose again" }));
    await settle();
    expect(server.sent).toContain(`DELETE /kept/${FILM}/pick?version=v_1`);
  });

  it("go back to the household, and ask first if one goes", async () => {
    const server = open(answer({ chosen: true }));
    screen.queryByText("Chosen for this title");
    fireEvent.click(await screen.findByRole("button", { name: "As the household has it" }));
    await settle();
    const back = `DELETE /kept/${FILM}/versions {"was":["household","v_1"]}`;
    expect(server.sent[1]).toBe(back);
    cleanup();
    const asks = open(answer({ chosen: true, goes: ["v_1"] }));
    fireEvent.click(await screen.findByRole("button", { name: "As the household has it" }));
    screen.getByText(
      "It is not kept in this version any more then: Phones. The copies stay on your accounts.",
    );
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(asks.sent).toEqual([READ]);
    fireEvent.click(screen.getByRole("button", { name: "As the household has it" }));
    fireEvent.click(screen.getByRole("button", { name: "Yes" }));
    await settle();
    expect(asks.sent[1]).toBe(back);
    cleanup();
    open(answer({ chosen: true, goes: ["household", "v_1"] }));
    fireEvent.click(await screen.findByRole("button", { name: "As the household has it" }));
    screen.getByText(/^It is not kept in these versions any more then: At home, Phones\./);
  });

  it("say first when one cannot be switched on again", async () => {
    const server = open(answer({ all: [HOME, { ...PHONES, final: true }, TV] }));
    const phones = await line("Phones");
    fireEvent.click(phones.getByRole("switch"));
    phones.getByText(/^New titles do not get this version, so it cannot be switched on again/);
    expect(phones.getByRole("switch")).toBeChecked();
    fireEvent.click(phones.getByRole("button", { name: "Cancel" }));
    expect(phones.queryByRole("status")).toBeNull();
    fireEvent.click(phones.getByRole("switch"));
    fireEvent.click(phones.getByRole("button", { name: "Yes" }));
    await settle();
    expect(server.sent[1]).toBe(
      `PUT /kept/${FILM}/versions {"versions":["household"],"was":["household","v_1"]}`,
    );
  });

  it("keep the focus while a press is under way, and take no other one", async () => {
    let done: (r: Response) => void = () => undefined;
    const server = open(answer({ chosen: true }), () => refuse(500, "unused"));
    const send = fetch;
    const tv = (await line("TV")).getByRole("switch");
    vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) => {
      void send(input, init);
      return new Promise<Response>((answered) => (done = answered));
    });
    tv.focus();
    fireEvent.click(tv);
    expect(tv).toHaveFocus();
    expect(tv).toHaveAttribute("aria-disabled", "true");
    fireEvent.click((await line("Phones")).getByRole("switch"));
    fireEvent.click(screen.getByRole("button", { name: "As the household has it" }));
    expect(server.sent).toHaveLength(2);
    vi.stubGlobal("fetch", send);
    done(Response.json({}));
    await settle();
    expect(tv).toHaveFocus();
    expect(tv).toHaveAttribute("aria-disabled", "false");
  });

  it("are shown for a title in one that the settings have lost", async () => {
    open(
      answer({ all: [HOME, { ...PHONES, final: true }] }),
      undefined,
      <BetterCopy titleKey={FILM} />,
    );
    (await line("Phones")).getByText("SD · Waiting");
    expect(screen.getAllByRole("listitem", { name: "Phones" })).toHaveLength(1);
  });

  it("of an episode of a show are the show's", async () => {
    open(answer({ byShow: true }));
    await line("At home");
    screen.getByText("Goes with its show");
    expect(screen.queryByRole("switch")).toBeNull();
  });

  it("of a show say how many episodes each has", async () => {
    const all = [{ ...HOME, held: 24, wanted: 24 }, { ...PHONES, held: 1, wanted: 1 }, TV];
    const server = open(
      answer({ all }, []),
      undefined,
      <TitleVersions titleKey="2000000000000200" show />,
    );
    (await line("At home")).getByText("4K · 24 of 24 episodes");
    (await line("Phones")).getByText("SD · 1 of 1 episode");
    expect(server.sent).toEqual(["GET /kept/2000000000000200"]);
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("leave the place to the copy of a title in the first one alone", async () => {
    const { versions: _, ...one } = answer();
    open(one);
    await screen.findByText("One version");
    cleanup();
    open(refuse(404, "not_found"));
    await settle();
    expect(document.body).toHaveTextContent(/^$/);
  });
});

/** What the server answered for its test titles (internal/admin), cut to what says something here. */
const SERVER = {
  film: {
    attempts: [],
    batches: {},
    enabled: true,
    history: [
      {
        at: "2026-12-25T10:43:26.536Z",
        event: "version-on",
        key: "1000000000000005",
        userId: 44,
        version: "v_2",
        versionName: "TV",
      },
      {
        at: "2026-12-25T10:43:26.478Z",
        event: "kept",
        key: "1000000000000005",
        reason: "owner",
        userId: 44,
      },
    ],
    keeps: [
      {
        createdAt: "2026-12-25T10:43:26.477Z",
        keepId: 1,
        keptByOthers: false,
        keptByShow: false,
        key: "1000000000000005",
        kind: "movie",
        mine: true,
        profile: "",
        title: "Name 1000000000000005",
        titles: [
          {
            boundAt: "2026-12-25T10:43:26.48Z",
            confirmedAt: "2027-01-15T00:00:00Z",
            found: false,
            key: "1000000000000005",
            kind: "movie",
            matchesPin: false,
            pinned: false,
            release: { name: "Film.2021.1080p", size: 9 },
            retry: false,
            state: "not-held/looking",
            status: "problem",
            unverified: true,
            upgrade: { state: "reached" },
            working: false,
          },
          {
            batch: "NGOFDMG5DCTQ5MHMK7MUFQAEGL",
            found: false,
            job: {
              adds: 0,
              outcome: "",
              status: "queued",
              tried: 0,
              updatedAt: "2026-12-25T10:43:26.536Z",
            },
            key: "1000000000000005",
            kind: "movie",
            pinned: false,
            profile: "4K",
            retry: false,
            state: "not-held/looking",
            status: "looking",
            unverified: false,
            version: "v_2",
            versionName: "TV",
            working: true,
          },
        ],
        versions: { of: 2, ready: 0, status: "problem" },
        year: 2021,
      },
    ],
    versions: {
      all: [
        { id: "household", kept: true, name: "", profile: "" },
        { id: "v_2", kept: true, name: "TV", profile: "4K" },
      ],
      byShow: false,
      chosen: true,
      goes: [],
    },
  },
  show: {
    batches: {},
    keeps: [
      {
        createdAt: "2026-12-25T10:43:26.51Z",
        keepId: 4,
        keptByOthers: false,
        keptByShow: false,
        key: "2000000000000009",
        kind: "show",
        mine: true,
        profile: "HD",
        revision: 2,
        title: "Name 2000000000000009",
        titles: [],
        year: 2021,
      },
    ],
    versions: {
      all: [
        { held: 1, id: "household", kept: true, name: "", profile: "HD", wanted: 2 },
        { held: 0, id: "v_2", kept: true, name: "TV", profile: "4K", wanted: 2 },
      ],
      byShow: false,
      chosen: false,
      goes: [],
    },
  },
  byShow: {
    attempts: [],
    batches: {},
    enabled: true,
    history: [
      { at: "2026-12-25T10:43:26.522Z", event: "kept", key: "4000000090010001", reason: "monitor" },
    ],
    keeps: [
      {
        createdAt: "2026-12-25T10:43:26.52Z",
        keepId: 6,
        keptByOthers: false,
        keptByShow: true,
        key: "4000000090010001",
        kind: "episode",
        mine: false,
        profile: "HD",
        title: "Name 4000000090010001",
        titles: [
          {
            boundAt: "2026-12-25T10:43:26.531Z",
            confirmedAt: "2026-12-25T10:43:26.529Z",
            found: false,
            key: "4000000090010001",
            kind: "episode",
            matchesPin: false,
            pinned: false,
            release: { name: "", size: 0 },
            retry: false,
            state: "not-held/looking",
            status: "problem",
            unverified: true,
            upgrade: { state: "reached" },
            working: false,
          },
          {
            found: false,
            key: "4000000090010001",
            kind: "episode",
            pinned: false,
            profile: "4K",
            retry: false,
            state: "not-held/looking",
            status: "waiting",
            unverified: false,
            version: "v_2",
            versionName: "TV",
            working: false,
          },
        ],
        versions: { of: 2, ready: 0, status: "problem" },
        year: 2021,
      },
    ],
    versions: {
      all: [
        { id: "household", kept: true, name: "", profile: "HD" },
        { id: "v_2", kept: true, name: "TV", profile: "4K" },
      ],
      byShow: true,
      chosen: false,
      goes: [],
    },
  },
};

it("says of a version's copy from an import that it is there and still to be checked", async () => {
  const check = { reason: "not-checked" };
  open(answer({}, [ready, { ...missing, state: "not-held/unconfirmed", check }]));
  expect(await screen.findByText(/^The copy is there\. Ether still has to check/)).toBeVisible();
  expect(screen.queryByRole("button", { name: "Search" })).toBeNull();
});

describe("the server's own answers", () => {
  it("of a film: the second version is on its way", async () => {
    open(SERVER.film);
    const home = await line("At home");
    home.getByText("Needs you");
    expect(home.getByRole("button", { name: "Search" })).toHaveAttribute("aria-disabled", "false");
    const tv = await line("TV");
    tv.getByText("4K · Looking for a copy");
    expect(tv.getByRole("button")).toHaveAttribute("aria-disabled", "true");
    screen.getByText("Chosen for this title");
  });
  it("of a show and its episode", async () => {
    open(SERVER.show, undefined, <TitleVersions titleKey="2000000000000009" show />);
    (await line("At home")).getByText("HD · 1 of 2 episodes");
    (await line("TV")).getByText("4K · 0 of 2 episodes");
    cleanup();
    open(SERVER.byShow);
    (await line("TV")).getByText("4K · Waiting");
    screen.getByText("Goes with its show");
  });
});

describe("the page of a title", () => {
  const WAIT = { timeout: 6000 };
  it("asks for a show's versions only in a household with several", async () => {
    const show = buildCatalog().find((title) => title.type === "show")!;
    const page = (several: boolean) => {
      vi.useRealTimers();
      return renderAppWith(
        `/libraries?title=${show.key}`,
        () => undefined,
        { problemsEmpty: true, keptCopy: "below" },
        ({ state }) => {
          if (several)
            state.config.keep = { enabled: true, versions: [{ id: "v_1", name: "Phones" }] };
        },
      ).fake;
    };
    const asked = (fake: ReturnType<typeof page>) => calls(fake, "GET", "/kept/2").length;
    const one = page(false);
    // Where it is in the libraries is asked by the same page, beside the versions.
    const beside = `/catalog/title/${show.key}/library`;
    await waitFor(() => expect(calls(one, "GET", beside)).toHaveLength(1), WAIT);
    expect(asked(one)).toBe(0);
    cleanup();
    const several = page(true);
    await waitFor(() => expect(asked(several)).toBe(1), WAIT);
    await screen.findByRole("region", { name: "Kept versions" }, WAIT);
  });
});
