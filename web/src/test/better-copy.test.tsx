import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { BetterCopy } from "../components/kept/BetterCopy";
import type { KeptCopyAnswer, KeptCopyTitle } from "../lib/keptUpgrade";
import { calls } from "./harness";
import { renderAppWith } from "./routes";

const FILM = "1000000000000200";
beforeEach(() => void vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(cleanup);
afterEach(() => void vi.useRealTimers());
afterEach(() => void vi.unstubAllGlobals());

const answer = (
  title: Partial<KeptCopyTitle> = {},
  history: KeptCopyAnswer["history"] = [],
  keep: { left?: boolean } = {},
): KeptCopyAnswer => ({
  keeps: [
    {
      profile: "HD",
      ...keep,
      titles: [
        {
          key: FILM,
          state: "ready",
          upgrade: { state: "below", why: "quality" },
          release: { name: "Film.2026.720p.WEB-DL" },
          ...title,
        },
      ],
    },
  ],
  history,
});
const refuse = (status: number, code: string, message = `server says ${code}`) =>
  Response.json({ error: { code, message } }, { status });

/** The component alone, with a server that gives `read` and answers a write with `write`. */
function show(read: unknown, write: () => Response = () => Response.json({ batch: "b" })) {
  const server = { read, sent: [] as string[] };
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      server.sent.push(`${method} ${String(input).replace(/^.*\/api/, "")}`);
      if (method !== "GET") return Promise.resolve(write());
      return Promise.resolve(
        server.read instanceof Response ? server.read.clone() : Response.json(server.read),
      );
    }),
  );
  render(
    <MemoryRouter>
      <BetterCopy titleKey={FILM} />
    </MemoryRouter>,
  );
  return server;
}
const button = () => screen.queryByRole("button", { name: "Look for a better copy" });
const link = () => screen.queryByRole("link", { name: "Open quality profiles" });
const settle = () => act(() => vi.advanceTimersByTimeAsync(50));

describe("a kept copy", () => {
  it.each<[string, string | undefined, RegExp, boolean, boolean]>([
    ["below", "quality", /^A better quality is wanted/, true, false],
    ["below", "score", /^A better score is wanted/, true, false],
    ["below", "later-reason", /^below · later-reason$/, true, false],
    ["reached", undefined, /^As good as the profile HD wants it/, true, false],
    ["reached", "unlisted", /^Its quality is not in the list of the profile HD/, false, true],
    ["none", undefined, /^A higher resolution is always wanted/, true, false],
    ["off", undefined, /^The profile HD does not replace kept copies/, false, true],
    ["unknown", "unknown-copy", /^The name of this copy does not say/, false, false],
    ["unknown", "unknown-target", /^The quality at which the profile stops/, false, true],
    ["unknown", "unknown-profile", /^The profile HD is not there any more/, false, true],
    ["unknown", "later-reason", /^unknown · later-reason$/, false, false],
    ["later-state", undefined, /^later-state$/, true, false],
  ])("%s %s has its words", async (state, why, words, search, profile) => {
    show(answer({ upgrade: { state, why } }));
    expect(await screen.findByText(words)).toBeVisible();
    expect(!!button()).toBe(search);
    expect(!!link()).toBe(profile);
  });

  it.each<[string, unknown]>([
    ["is not kept", refuse(404, "not_found")],
    ["cannot be read", refuse(500, "keep_failed")],
    ["has no copy", answer({ state: "not-held/looking", upgrade: undefined })],
    ["has lost it", answer({ state: "not-held/lost" })],
    ["is not known to the server", answer({ upgrade: undefined })],
  ])("shows nothing for a title that %s", async (_name, read) => {
    const { sent } = show(read);
    await settle();
    expect(sent).toHaveLength(1);
    expect(document.body).toHaveTextContent(/^$/);
  });
});

it("says of a copy from an import that it is there and still to be checked", async () => {
  show(
    answer({
      state: "not-held/unconfirmed",
      status: "waiting",
      upgrade: undefined,
      check: { reason: "not-checked" },
    }),
  );
  expect(await screen.findByText(/^The copy is there\. Ether still has to check/)).toBeVisible();
  expect(screen.getByText("Film.2026.720p.WEB-DL")).toBeVisible();
  expect(screen.queryByRole("button")).toBeNull();
});

describe("a search for a better copy", () => {
  it.each<[string, RegExp, boolean]>([
    ["upgrades_off", /^The profile HD does not replace kept copies/, true],
    ["unknown_target", /^The quality at which the profile stops/, true],
    ["unknown_copy", /^The name of this copy does not say/, false],
    ["picked", /^This copy was picked by hand or is pinned/, false],
    ["account_frozen", /^The account with this copy reported too much missing/, false],
    ["older_server", /^Another Ether server runs an older version/, false],
    ["busy", /^Ether is still working on this title/, false],
    ["changed", /^This title changed meanwhile/, false],
    ["not_eligible", /^This title is not to be kept any more/, false],
    ["not_found", /^This title is not kept any more/, false],
    ["keep_off", /^Keep is switched off on this server/, false],
    ["keep_upgrading", /^Keep is finishing an upgrade/, false],
    ["keep_unavailable", /^Titles cannot be kept on this server/, false],
    ["keep_failed", /^Ether could not finish this/, false],
    ["forbidden", /^Your permissions do not allow this/, false],
    ["a_later_code", /^server says a_later_code$/, false],
  ])("says why it is refused: %s", async (code, words, profile) => {
    const server = show(answer(), () => refuse(409, code));
    fireEvent.click(await screen.findByRole("button", { name: "Look for a better copy" }));
    expect(await screen.findByText(words)).toBeVisible();
    expect(!!link()).toBe(profile);
    expect(screen.queryByRole("button", { name: "Let Ether choose again" })).toBeNull();
    // The title is read again and the refusal stays; there is no second press by itself.
    await settle();
    expect(screen.getByText(words)).toBeVisible();
    expect(button()).toHaveAttribute("aria-disabled", "false");
    expect(server.sent).toEqual([
      `GET /kept/${FILM}?details=1`,
      `POST /kept/${FILM}/search`,
      `GET /kept/${FILM}?details=1`,
    ]);
  });

  it.each<[string, KeptCopyAnswer, RegExp, boolean]>([
    ["was picked by hand", answer({ boundBy: "pick" }), /^This copy was picked by hand/, false],
    ["is pinned", answer({ pinned: true }), /^This copy was picked by hand or is pinned/, false],
    ["is to be another", answer({ pick: { status: "failed" } }), /^A release was picked/, true],
    ["left its list", answer({}, [], { left: true }), /^This title is not to be kept any/, false],
  ])("is not offered for a copy that %s", async (_name, read, words, clear) => {
    show(read);
    expect(await screen.findByText(words)).toBeVisible();
    expect(screen.queryByText("A better quality is wanted.")).toBeNull();
    expect(button()).toBeNull();
    expect(!!screen.queryByRole("button", { name: "Let Ether choose again" })).toBe(clear);
  });

  it("is offered once the pick is dropped", async () => {
    const server = show(answer({ pick: { status: "failed" } }), () => {
      server.read = answer();
      return Response.json({ cleared: true });
    });
    fireEvent.click(await screen.findByRole("button", { name: "Let Ether choose again" }));
    expect(await screen.findByRole("button", { name: "Look for a better copy" })).toBeVisible();
    expect(server.sent[1]).toBe(`DELETE /kept/${FILM}/pick`);
    // Dropping a pick is no search that ended.
    await settle();
    expect(screen.getByRole("status")).toBeEmptyDOMElement();
  });

  const at = new Date().toISOString();
  it.each<[string, KeptCopyAnswer["history"], RegExp]>([
    ["nothing better", [{ event: "searched", result: "none-better", at }], /^Nothing better found/],
    ["a better one", [{ event: "replaced", result: "quality", at }], /^Replaced by a better copy/],
    ["adds off", [{ event: "searched", result: "adds-off", at }], /Ether may not add anything now/],
    [
      "refusals",
      [{ event: "add-ended" }, { event: "searched", result: "exhausted", at }],
      /could not be added/,
    ],
    ["no word of it", [], /^The search ended without a better copy/],
  ])("follows it until it ends with %s", async (_name, history, words) => {
    const server = show(answer(), () => {
      server.read = answer({ upgrade: { state: "below", why: "quality", searching: true } });
      return Response.json({ batch: "b" });
    });
    fireEvent.click(await screen.findByRole("button", { name: "Look for a better copy" }));
    expect(
      await screen.findByRole("button", { name: "Looking for a better copy…" }),
    ).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByText("The title keeps its copy until a better one is there.")).toBeVisible();
    server.read = answer({}, history);
    await act(() => vi.advanceTimersByTimeAsync(5100));
    expect(await screen.findByText(words)).toBeVisible();
    expect(button()).toHaveAttribute("aria-disabled", "false");
    // Over: nothing is asked any more.
    const asked = server.sent.length;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(server.sent).toHaveLength(asked);
  });

  it("tells the end of a search that another view began, and not the refusal from before", async () => {
    const server = show(answer(), () => {
      server.read = looking();
      return refuse(409, "busy");
    });
    fireEvent.click(await screen.findByRole("button", { name: "Look for a better copy" }));
    await screen.findByRole("button", { name: "Looking for a better copy…" });
    server.read = answer({}, [{ event: "replaced", result: "quality", at }]);
    await wait(5100);
    expect(screen.getByRole("status")).toHaveTextContent(/^Replaced by a better copy/);
  });

  it.each<[string, NonNullable<KeptCopyAnswer["history"]>, RegExp]>([
    ["nothing yet", [], /^Replaced by a better copy [^.]*\.$/],
    ["its removal", [{ event: "old-removed" }], /\. Removed the old copy\.$/],
    [
      "why it stayed",
      [{ event: "old-stays", result: "shared-item" }],
      /\. The old copy stayed: its service can share it with other people\.$/,
    ],
    ["another reason", [{ event: "old-stays", result: "new" }], /\. The old copy stayed\.$/],
    [
      "that Keep was switched off for",
      [{ event: "old-stays", result: "keep-off" }],
      /\. The old copy stayed: Keep was switched off\.$/,
    ],
    [
      "that is no more wanted",
      [{ event: "old-stays", result: "not-wanted" }],
      /\. Nothing was removed, because this title is not kept any more\.$/,
    ],
    [
      "on two items with one end",
      [
        { event: "old-removed", account: "one" },
        { event: "old-removed", account: "two" },
      ],
      /\. Removed the old copy\.$/,
    ],
    [
      "that stayed for a new one that nobody holds",
      [{ event: "old-stays", result: "new-copy-cached" }],
      /\. The old copy stayed: the new one is only cached at its service\.$/,
    ],
    [
      "on two items with an end each",
      [
        { event: "old-stays", result: "unclear", account: "two" },
        { event: "old-removed", account: "one" },
      ],
      /\. one: Removed the old copy\. two: The service did not say whether it removed the old copy\.$/,
    ],
  ])("tells of the old copy %s", async (_name, of, words) => {
    // The copy before it has its end last, and the one before that long ago.
    const other = { event: "old-stays", result: "new-copy-gone", replacement: "1-2-3" };
    const replaced = { event: "replaced", result: "quality", at, replacement: "2-3-4" };
    show(
      answer({}, [
        other,
        ...of.map((is) => ({ ...is, replacement: "2-3-4" })),
        replaced,
        { event: "old-removed", at: "2026-01-01T00:00:00Z", replacement: "0-1-2" },
      ]),
    );
    expect(await screen.findByRole("status")).toHaveTextContent(words);
  });

  it("does not tell an older end as that of this search", async () => {
    const old = [{ event: "searched", result: "none-better", at: "2026-01-01T00:00:00Z" }];
    const server = show(answer({}, old), () => {
      server.read = { ...looking(), history: old };
      return Response.json({ batch: "b" });
    });
    expect(await screen.findByRole("status")).toHaveTextContent(/^Nothing better found/);
    fireEvent.click(screen.getByRole("button", { name: "Look for a better copy" }));
    await screen.findByRole("button", { name: "Looking for a better copy…" });
    server.read = answer({}, old);
    await wait(5100);
    expect(screen.getByRole("status")).toHaveTextContent(
      /^The search ended without a better copy\.$/,
    );
  });

  it("says in words that it looks, keeps the focus and takes no second press", async () => {
    const server = show(answer(), () => {
      server.read = looking();
      return Response.json({ batch: "b" });
    });
    const pressed = await screen.findByRole("button", { name: "Look for a better copy" });
    pressed.focus();
    fireEvent.click(pressed);
    fireEvent.click(pressed);
    await screen.findByRole("button", { name: "Looking for a better copy…" });
    expect(screen.getByRole("status")).toHaveTextContent(
      /^Looking for a better copy…The title keeps/,
    );
    expect(pressed).toHaveFocus();
    fireEvent.click(pressed);
    await settle();
    expect(server.sent.filter((request) => request.startsWith("POST"))).toHaveLength(1);
  });

  const looking = () => answer({ upgrade: { state: "below", why: "quality", searching: true } });
  const wait = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

  it("asks less often after a minute, and when it gets no answer", async () => {
    const server = show(looking());
    await settle();
    await wait(60_000);
    const first = server.sent.length;
    expect(first).toBeGreaterThan(10);
    await wait(300_000);
    expect(server.sent.length - first).toBeLessThanOrEqual(6);
    cleanup();

    const failing = show(looking());
    await settle();
    failing.read = refuse(500, "keep_failed");
    await wait(5100);
    const failed = failing.sent.length;
    await wait(50_000);
    expect(failing.sent).toHaveLength(failed);
    // What was known stays, and it is asked again.
    expect(screen.getByRole("button", { name: "Looking for a better copy…" })).toBeVisible();
    failing.read = answer();
    await wait(15_000);
    expect(button()).toHaveAttribute("aria-disabled", "false");
  });

  it("goes away with a title that was let go meanwhile", async () => {
    const server = show(looking());
    await screen.findByText("Kept copy");
    server.read = refuse(404, "not_found");
    await wait(5100);
    expect(document.body).toHaveTextContent(/^$/);
    const asked = server.sent.length;
    await wait(200_000);
    expect(server.sent).toHaveLength(asked);
  });

  it("keeps the answer when the title is gone as it is pressed", async () => {
    const server = show(answer(), () => {
      server.read = refuse(404, "not_found");
      return refuse(404, "not_found");
    });
    fireEvent.click(await screen.findByRole("button", { name: "Look for a better copy" }));
    await settle();
    expect(screen.getByText("This title is not kept any more.")).toBeVisible();
    // Nothing more can be done with it, and nothing is wanted for it.
    expect(screen.queryByRole("button")).toBeNull();
    expect(screen.queryByText(/is wanted/)).toBeNull();
  });

  it("goes on asking when the read after the press fails", async () => {
    const old = [{ event: "replaced", result: "quality", at: "2026-01-01T00:00:00Z" }];
    const server = show(answer({}, old), () => {
      server.read = refuse(500, "keep_failed");
      return Response.json({ batch: "b" });
    });
    fireEvent.click(await screen.findByRole("button", { name: "Look for a better copy" }));
    await settle();
    expect(screen.getByRole("status")).toHaveTextContent(/^Looking for a better copy/);
    server.read = { ...looking(), history: old };
    await wait(5100);
    expect(screen.getByRole("status")).toHaveTextContent(/^Looking for a better copy/);
    server.read = answer({}, [{ event: "searched", result: "none-better", at }, ...old]);
    await wait(5100);
    expect(screen.getByRole("status")).toHaveTextContent(/^Nothing better found/);
  });

  it("asks no more once nobody is signed in", async () => {
    const server = show(looking());
    await settle();
    server.read = refuse(401, "unauthorized");
    await wait(5100);
    const asked = server.sent.length;
    await wait(200_000);
    expect(server.sent).toHaveLength(asked);
  });

  it("says nothing of an end that could be that of the title's first search", async () => {
    show(answer({}, [{ event: "searched", result: "exhausted", at }]));
    expect(await screen.findByRole("status")).toBeEmptyDOMElement();
  });
});

describe("where it stands", () => {
  const episode = {
    key: "4000000001000001",
    season: 1,
    episode: 1,
    title: "Part 1",
    airDate: "2024-01-01",
    aired: true,
  };
  const pages = (_method: string, path: string) => {
    if (path === `/catalog/title/${FILM}`)
      return { key: FILM, title: "Glass Orchard", type: "movie", year: 2026 };
    if (path === "/catalog/title/2000000000000100")
      return { key: "2000000000000100", title: "Harbor Lights", type: "show", year: 2024 };
    if (path === "/catalog/title/2000000000000100/schedule")
      return { seasons: [{ season: 1, title: "Season 1", episodes: 1, aired: 1 }], last: episode };
    if (path === "/catalog/title/2000000000000100/season/1")
      return { season: 1, episodes: [episode] };
    return undefined;
  };

  it("is in the view of a film", async () => {
    const { fake } = renderAppWith(`/catalog?title=${FILM}`, pages, { keptCopy: "below" });
    const drawer = within(await screen.findByRole("dialog", { name: "Glass Orchard" }));
    fireEvent.click(await drawer.findByRole("button", { name: "Look for a better copy" }));
    await drawer.findByRole("button", { name: "Looking for a better copy…" });
    expect(calls(fake, "POST", `/kept/${FILM}/search`)).toHaveLength(1);
  });

  it("is in the view of an episode, and not of its show", async () => {
    const { fake } = renderAppWith("/catalog?title=2000000000000100", pages, { keptCopy: "below" });
    const drawer = within(await screen.findByRole("dialog", { name: "Harbor Lights" }));
    fireEvent.click(await drawer.findByRole("tab", { name: "Episodes" }));
    fireEvent.click(await drawer.findByRole("button", { name: /Part 1/ }));
    const details = within(await screen.findByRole("dialog", { name: "Part 1" }));
    expect(await details.findByRole("button", { name: "Look for a better copy" })).toBeVisible();
    expect(calls(fake, "GET", "/kept/").map((c) => c.path)).toEqual([
      `/kept/${episode.key}?details=1`,
    ]);
  });

  it.each<[string, string[], string[]]>([
    ["sees Sources", ["library.view", "sources.view"], [`/kept/${FILM}`]],
    ["does not", ["library.view"], []],
  ])("offers no button to an administrator who %s", async (_name, permissions, asked) => {
    const { fake } = renderAppWith(
      `/libraries?title=${FILM}`,
      (method, path) => {
        if (path === "/bootstrap") return undefined;
        return pages(method, path);
      },
      {
        keptCopy: "below",
        bootstrap: {
          authenticated: true,
          authRequired: true,
          admins: { id: 5, name: "Sam", role: { id: 1, name: "r", permissions, members: 1 } },
        },
      },
    );
    await screen.findByRole("dialog", { name: "Glass Orchard" });
    if (asked.length) await screen.findByText("A better quality is wanted.");
    await settle();
    expect(button()).toBeNull();
    expect(calls(fake, "GET", "/kept/").map((c) => c.path)).toEqual(asked);
  });

  it("tells an administrator who may only look that a search is under way", async () => {
    renderAppWith(
      `/libraries?title=${FILM}`,
      (method, path) =>
        path === `/kept/${FILM}`
          ? answer({ upgrade: { state: "below", why: "quality", searching: true } })
          : pages(method, path),
      {
        bootstrap: {
          authenticated: true,
          authRequired: true,
          admins: {
            id: 5,
            name: "Sam",
            role: { id: 1, name: "r", permissions: ["libraries.view", "sources.view"], members: 1 },
          },
        },
      },
    );
    expect(await screen.findByText("Looking for a better copy…")).toBeVisible();
    expect(screen.queryByRole("button", { name: /better copy/ })).toBeNull();
  });
});
