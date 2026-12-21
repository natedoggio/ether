import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { act, cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  canRetry,
  canSearch,
  canUnkeep,
  keptHint,
  keptLine,
  keptOpenFailedCause,
  keptOpenFailedLine,
  keptSelectionStop,
  keptTitleParam,
  pollPlan,
  type KeptKeep,
  type KeptTitle,
} from "../lib/kept";
import { formatDateTime } from "../lib/format";
import { KeptTab } from "../pages/releases/Kept";
import { useNavigate, type NavigateFunction } from "react-router-dom";
import { renderRouted } from "./routes";

const { useAppOptional } = vi.hoisted(() => ({ useAppOptional: vi.fn((): unknown => null) }));
vi.mock("../app-context", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../app-context")>()),
  useAppOptional,
}));
vi.mock("@braedonsaunders/appkit-ui", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@braedonsaunders/appkit-ui")>()),
  confirmDialog: vi.fn(async () => true),
}));

const viewer = () =>
  useAppOptional.mockReturnValue({
    boot: { admins: { id: 2, name: "v", role: { name: "r", permissions: ["sources.view"] } } },
  });

const row = (over: Partial<KeptTitle> = {}): KeptTitle => ({
  key: "1000000000000101",
  state: "not-held/looking",
  working: false,
  found: false,
  unverified: false,
  ...over,
});

const card = (n: number, over: Partial<KeptTitle> = {}, keep: Partial<KeptKeep> = {}): KeptKeep => {
  const key = String(1e15 + n);
  return {
    keepId: n,
    key,
    mine: true,
    keptByOthers: false,
    title: `Film ${n}`,
    year: 2001,
    titles: [row({ key, ...over })],
    ...keep,
  };
};

/** A response the test releases by hand. */
function later() {
  let release!: (v: Response | object) => void;
  const promise = new Promise<Response | object>((r) => (release = r));
  return { promise, release };
}

/** Lets a test move the router like Back, Forward or a link would. */
let navigate: NavigateFunction;
function Nav() {
  navigate = useNavigate();
  return null;
}

describe("the selection stop line", () => {
  it.each([
    [
      "selection unavailable on this installation",
      "This server cannot choose files on that account.",
    ],
    ["selections spent", "Ether used up its tries at choosing files for this release."],
    ["creation not confirmed", "The account did not confirm it took the release."],
    ["something new", "File selection stopped."],
  ])("%s", (reason, line) => {
    expect(keptSelectionStop(reason)).toBe(line);
  });
});

describe("the kept-open note", () => {
  it.each([
    ["gone", "The kept copy was unavailable on the account."],
    ["file-missing", "Its file could not be opened on the account."],
    ["other-item", "The account's copy did not match the kept file."],
    ["ambiguous", "The account's copy could not be matched to the kept file."],
    ["wrong-file", "Ether would not play that file for this title."],
    ["identity", "Ether would not play that file for this title."],
    ["not-ready", "The account's copy was not ready to play."],
    ["not-selected", "The account's copy was not ready to play."],
    ["not-chosen", "Ether would not play that file for this title."],
    ["refused", "The account would not stream it."],
    ["link", "The account's link to it was not usable."],
    ["something-new", null],
  ])("%s", (reason, cause) => {
    expect(keptOpenFailedCause(reason)).toBe(cause);
  });

  it("has a card line for a hand pick only", () => {
    expect(keptOpenFailedLine(row({ state: "ready" }))).toBeNull();
    expect(keptOpenFailedLine(row({ state: "ready", openFailed: { reason: "gone" } }))).toBeNull();
    expect(
      keptOpenFailedLine(row({ state: "ready", openFailed: { reason: "gone", picked: true } })),
    ).toBe("The release you picked did not open when this title was last played.");
  });
});

describe("the wording table", () => {
  const confirmed = "2026-12-01T10:00:00Z";
  const cases: [string, Partial<KeptTitle>, string][] = [
    [
      "ready",
      { places: [{ service: "Real-Debrid" }, { service: "TorBox" }], confirmedAt: confirmed },
      `On Real-Debrid, TorBox. Last confirmed ${formatDateTime(confirmed)}.`,
    ],
    ["ready", { places: [{ service: "Real-Debrid" }] }, "On Real-Debrid."],
    ["not-held/looking", { working: true }, "Looking for a release."],
    [
      "not-held/looking",
      { unverified: true },
      "A copy is on file but not checked yet. Nothing is searching for it.",
    ],
    ["not-held/looking", {}, "Nothing is searching for it right now."],
    [
      "not-held/looking-another",
      { working: true },
      "The kept release was lost or failed. Looking for another.",
    ],
    ["not-held/downloading", {}, "Downloading on an account."],
    ["not-held/waiting", { found: true }, "Found a release, waiting to add it."],
    ["not-held/waiting", {}, "Waiting on the account."],
    ["not-held/not-released", {}, "Not released yet."],
    ["not-held/no-release", {}, "Nothing found yet."],
    ["not-held/adds-off", {}, "Adds are off on this server."],
    ["needs-you/nothing-added", {}, "No release could be added."],
    [
      "needs-you/gone-from-account",
      {},
      "The release left your account and nothing is putting it back.",
    ],
    [
      "needs-you/account-full-or-paused",
      {},
      "An account has been full or paused for too long. Ether keeps trying.",
    ],
    ["needs-you/pin-unavailable", {}, "The pinned release cannot be had."],
    [
      "needs-you/removed-repeatedly",
      {},
      "The release was removed from the account again and again.",
    ],
    ["needs-you/select-files", {}, "Ether could not select files for this release."],
    ["needs-you/something-new", {}, "Ether needs you to look at this title."],
    ["not-held/something-new", {}, "Not on your accounts yet."],
  ];
  it.each(cases)("%s %j", (state, over, line) => {
    expect(keptLine(row({ state, ...over }))).toBe(line);
  });

  it("gives every needs-you state one thing a manager can do", () => {
    expect(
      [
        "nothing-added",
        "gone-from-account",
        "account-full-or-paused",
        "pin-unavailable",
        "removed-repeatedly",
        "select-files",
      ].map((n) => keptHint(`needs-you/${n}`)),
    ).toEqual([
      "Search to try other releases, or pick one yourself.",
      "Search to find it again, or pick a release yourself.",
      "Make room on the account or resume it.",
      "Change or remove the pin under Pinned releases.",
      "Check who removes it, then Search.",
      "Search to try other releases, or pick one yourself.",
    ]);
    expect(keptHint("not-held/no-release")).toBeNull();
    expect(keptHint("ready")).toBeNull();
  });
});

describe("action availability", () => {
  const next = "2030-01-01T00:00:00Z";
  const cases: [string, Partial<KeptTitle>, boolean, boolean][] = [
    // state, flags, Search, Retry
    ["not-held/looking", { working: true }, false, false],
    ["not-held/waiting", { working: true, nextAt: next }, false, false],
    ["not-held/waiting", { nextAt: next }, true, true],
    ["not-held/waiting", {}, true, false],
    ["not-held/no-release", {}, true, true],
    ["not-held/adds-off", {}, false, false],
    ["not-held/not-released", { nextAt: next }, true, true],
    ["needs-you/account-full-or-paused", { nextAt: next }, true, true],
    ["needs-you/nothing-added", {}, true, false],
    ["needs-you/select-files", {}, true, false],
    ["ready", {}, false, false],
    ["ready", { nextAt: next }, false, true],
    ["not-held/looking", { unverified: true }, true, false],
  ];
  it.each(cases)("%s %j", (state, over, search, retry) => {
    expect([canSearch(row({ state, ...over })), canRetry(row({ state, ...over }))]).toEqual([
      search,
      retry,
    ]);
  });
  it("lets only the caller remove their own keep", () => {
    expect(canUnkeep(card(1))).toBe(true);
    expect(canUnkeep(card(1, {}, { mine: false, keptByOthers: true }))).toBe(false);
  });
});

describe("the polling plan", () => {
  const now = Date.parse("2026-12-20T12:00:00Z");
  const base = { now, hidden: false, windowOpen: true, armed: new Set<string>() };
  it("reads working cards, at most eight", () => {
    const rows = Array.from({ length: 10 }, (_, i) => row({ key: String(i), working: true }));
    expect(pollPlan(rows, base).working).toHaveLength(8);
  });
  it("arms a timed wait once per next run, the earliest first", () => {
    const at = "2026-12-20T12:03:00Z";
    const rows = [
      row({ key: "a", nextAt: at }),
      row({ key: "b", nextAt: "2026-12-20T13:00:00Z" }),
      row({ key: "c", nextAt: at }),
    ];
    expect(pollPlan(rows, base).due).toEqual({
      at: Date.parse(at),
      keys: ["a", "c"],
      marks: [`a@${at}`, `c@${at}`],
    });
    const armed = new Set([`a@${at}`, `c@${at}`]);
    expect(pollPlan(rows, { ...base, armed }).due?.keys).toEqual(["b"]);
    // An overdue wait that comes back unchanged is not read again.
    expect(pollPlan([rows[0]!], { ...base, now: now + 3_600_000, armed }).due).toBeUndefined();
  });
  it("leaves passive waits, Ready, and hidden pages alone", () => {
    const rows = [
      row({ state: "ready" }),
      row({ state: "not-held/waiting" }),
      row({ state: "not-held/no-release" }),
    ];
    expect(pollPlan(rows, base)).toEqual({ working: [] });
    const busy = [row({ working: true }), row({ key: "x", nextAt: "2026-12-20T12:01:00Z" })];
    expect(pollPlan(busy, { ...base, hidden: true })).toEqual({ working: [] });
    expect(pollPlan(busy, { ...base, windowOpen: false }).working).toEqual([]);
  });
});

describe("the direct link parameter", () => {
  it("accepts one catalogue key and nothing else", () => {
    expect(keptTitleParam(null)).toBeUndefined();
    expect(keptTitleParam("1000000000000101")).toBe("1000000000000101");
    for (const bad of ["", "0", "abc", "12a", "-5", "1".repeat(20)])
      expect(keptTitleParam(bad)).toBeNull();
  });
});

/** A stubbed Kept API: cards by key, call log, and per-key overrides. */
function fakeKept(
  cards: KeptKeep[],
  opts: { attention?: boolean; pending?: boolean; next?: string } = {},
) {
  const log: string[] = [];
  const answers = new Map<string, (url: URL) => Response | object | Promise<Response | object>>();
  const json = (body: unknown, status = 200) =>
    new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), "http://localhost");
      const path = url.pathname.replace(/^\/ether\/api/, "");
      const method = (init?.method ?? "GET").toUpperCase();
      log.push(`${method} ${path}${url.search}`);
      const custom = answers.get(`${method} ${path}`);
      if (custom) {
        const out = await custom(url);
        return out instanceof Response ? out : json(out);
      }
      if (method === "GET" && path === "/kept") {
        const after = url.searchParams.get("after");
        const page = after ? cards.slice(25) : cards.slice(0, 25);
        return json({
          keeps: page,
          batches: {},
          ...(after ? {} : { next: opts.next }),
          ...(opts.pending ? { attentionPending: true } : { attention: !!opts.attention }),
        });
      }
      const key = path.split("/")[2];
      const found = cards.find((c) => c.key === key);
      if (method === "GET" && found) return json({ keeps: [found], batches: {} });
      return json(
        { error: { code: "not_found", message: "That title is not kept, or not by you." } },
        404,
      );
    }),
  );
  return { log, answers, json };
}

/** Lets time pass a second at a time, so each render's timers are set. */
async function pass(ms: number) {
  for (let done = 0; done < ms; done += 1000) await flush(1000);
}

async function flush(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

describe("the Kept page", () => {
  beforeEach(() => {
    useAppOptional.mockReturnValue(null);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    vi.setSystemTime(new Date("2026-12-20T12:00:00Z"));
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });
  const gets = (log: string[], key: string) => log.filter((l) => l.startsWith(`GET /kept/${key}`));

  it("polls a working card every 5 s until it stops working, then never again", async () => {
    const working = card(1, { working: true });
    const k = fakeKept([working, card(2, { state: "ready" })]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    expect(screen.getByText("Looking for a release.")).toBeInTheDocument();
    await flush(5000);
    expect(gets(k.log, working.key)).toHaveLength(1);
    await flush(5000);
    expect(gets(k.log, working.key)).toHaveLength(2);
    k.answers.set(`GET /kept/${working.key}`, () => ({
      keeps: [card(1, { state: "not-held/no-release" })],
      batches: {},
    }));
    await flush(5000);
    expect(screen.getByText("Nothing found yet.")).toBeInTheDocument();
    await flush(60_000);
    expect(gets(k.log, working.key)).toHaveLength(3);
    // The Ready card was never read again.
    expect(gets(k.log, card(2).key)).toHaveLength(0);
  });

  it("stops polling after ten minutes and offers Refresh", async () => {
    const k = fakeKept([card(1, { working: true })]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    for (let i = 0; i < 130; i++) await flush(5000);
    const reads = gets(k.log, card(1).key).length;
    expect(reads).toBeLessThanOrEqual(121);
    expect(
      screen.getByText("Stopped checking for changes. Refresh to see the latest."),
    ).toBeInTheDocument();
    await flush(60_000);
    expect(gets(k.log, card(1).key)).toHaveLength(reads);
  });

  it("reads a timed wait once at its next run and leaves passive waits alone", async () => {
    const timed = card(1, { state: "not-held/waiting", nextAt: "2026-12-20T12:03:00Z" });
    const passive = card(2, { state: "not-held/waiting" });
    const k = fakeKept([timed, passive]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(3 * 60_000);
    expect(gets(k.log, timed.key)).toHaveLength(0);
    await flush(2000);
    expect(gets(k.log, timed.key)).toHaveLength(1);
    // The same next run comes back: not read again.
    await flush(3_600_000);
    expect(gets(k.log, timed.key)).toHaveLength(1);
    expect(gets(k.log, passive.key)).toHaveLength(0);
  });

  it("refreshes nothing while the page is hidden", async () => {
    const k = fakeKept([card(1, { working: true })]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await flush(60_000);
    expect(gets(k.log, card(1).key)).toHaveLength(0);
    visibility.mockReturnValue("visible");
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await flush(5000);
    expect(gets(k.log, card(1).key)).toHaveLength(1);
  });

  it("drops a card unkept elsewhere and backs off while Keep upgrades", async () => {
    const a = card(1, { working: true });
    const b = card(2, { working: true });
    const k = fakeKept([a, b]);
    k.answers.set(`GET /kept/${a.key}`, () =>
      k.json({ error: { code: "not_found", message: "x" } }, 404),
    );
    k.answers.set(`GET /kept/${b.key}`, () =>
      k.json({ error: { code: "keep_upgrading", message: "x" } }, 503),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    expect(screen.getByText("Film 1 (2001) is no longer kept.")).toBeInTheDocument();
    expect(screen.queryByRole("article", { name: "Film 1 (2001)" })).toBeNull();
    await flush(30_000);
    expect(gets(k.log, a.key)).toHaveLength(1);
    expect(gets(k.log, b.key)).toHaveLength(1);
    // A minute later the reading resumes.
    await flush(31_000);
    await flush(5000);
    expect(gets(k.log, b.key)).toHaveLength(2);
  });

  it("starts a fresh polling window when the page comes back after ten minutes", async () => {
    const k = fakeKept([card(1, { working: true })]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await flush(11 * 60_000);
    visibility.mockReturnValue("visible");
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await flush(5000);
    await flush(5000);
    expect(gets(k.log, card(1).key)).toHaveLength(2);
    expect(
      screen.queryByText("Stopped checking for changes. Refresh to see the latest."),
    ).toBeNull();
  });

  it("pauses for a minute after any failed read", async () => {
    const k = fakeKept([card(1, { working: true })]);
    k.answers.set(`GET /kept/${card(1).key}`, () =>
      k.json({ error: { code: "internal", message: "x" } }, 500),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    await flush(50_000);
    expect(gets(k.log, card(1).key)).toHaveLength(1);
  });

  it("reads details again when a card reopens after a plain read", async () => {
    const plain = card(1, { state: "not-held/waiting", nextAt: "2026-12-20T12:01:00Z" });
    const detailed = card(
      1,
      { state: "not-held/waiting", nextAt: "2026-12-20T12:01:00Z", copies: [], boundBy: "add" },
      { createdAt: "2026-12-01T00:00:00Z" },
    );
    const k = fakeKept([plain]);
    k.answers.set(`GET /kept/${plain.key}`, () => ({
      keeps: [k.log.at(-1)!.endsWith("details=1") ? detailed : plain],
      batches: {},
    }));
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const details = screen.getByRole("button", { name: "Details" });
    fireEvent.click(details);
    await flush();
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
    fireEvent.click(details);
    // The timed wait is read while the card is closed: plain bytes.
    await flush(63_000);
    expect(gets(k.log, plain.key).at(-1)).toBe(`GET /kept/${plain.key}`);
    fireEvent.click(details);
    await flush();
    expect(gets(k.log, plain.key).at(-1)).toBe(`GET /kept/${plain.key}?details=1`);
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
  });

  it("says when details could not be read and reads them again on Try again", async () => {
    const plain = card(1, { state: "ready" });
    const detailed = card(1, { state: "ready", copies: [], boundBy: "add" });
    const k = fakeKept([plain]);
    let fail = true;
    k.answers.set(`GET /kept/${plain.key}`, () =>
      fail
        ? k.json({ error: { code: "internal", message: "x" } }, 500)
        : { keeps: [detailed], batches: {} },
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Details" }));
    await flush();
    expect(screen.getByText("Could not read the details.")).toBeInTheDocument();
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await flush();
    expect(gets(k.log, plain.key).at(-1)).toBe(`GET /kept/${plain.key}?details=1`);
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
  });

  // Every read belongs to the view it was started for.
  it("drops a page of more titles that returns after the view changed", async () => {
    const all = Array.from({ length: 26 }, (_, i) => card(i + 1, { state: "ready" }));
    const k = fakeKept(all, { next: "25:1000000000000025", attention: true });
    const slow = later();
    k.answers.set("GET /kept", (url) => {
      if (url.searchParams.get("after")) return slow.promise;
      if (url.searchParams.get("attention"))
        return { keeps: [card(30, { state: "needs-you/nothing-added" })], attention: true };
      return { keeps: all.slice(0, 25), next: "25:1000000000000025", attention: true };
    });
    renderRouted(
      <>
        <KeptTab />
        <Nav />
      </>,
      "/releases/kept",
    );
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Show more kept titles" }));
    await act(async () => navigate("/releases/kept?attention=1"));
    await flush();
    slow.release({ keeps: [all[25]!], next: "26:1000000000000026" });
    await flush();
    expect(screen.getAllByRole("article")).toHaveLength(1);
    expect(screen.getByText("Film 30 (2001)")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Show more kept titles" })).toBeNull();
  });

  it("stops reading cards it no longer shows after a bad link and Back", async () => {
    const k = fakeKept([card(1, { working: true })]);
    renderRouted(
      <>
        <KeptTab />
        <Nav />
      </>,
      "/releases/kept",
    );
    await flush();
    await act(async () => navigate("/releases/kept?title=abc"));
    await flush();
    expect(screen.getByText("This link does not name one title")).toBeInTheDocument();
    await flush(30_000);
    expect(gets(k.log, card(1).key)).toHaveLength(0);
    await act(async () => navigate(-1));
    await flush();
    expect(screen.getByText("Looking for a release.")).toBeInTheDocument();
    await flush(5000);
    expect(gets(k.log, card(1).key)).toHaveLength(1);
  });

  it("keeps details from the newest read when an older plain read returns late", async () => {
    const plain = card(1, { state: "not-held/waiting", nextAt: "2026-12-20T12:00:01Z" });
    const detailed = card(
      1,
      { state: "ready", copies: [], boundBy: "add" },
      { createdAt: "2026-12-01T00:00:00Z" },
    );
    const k = fakeKept([plain]);
    const slow = later();
    k.answers.set(`GET /kept/${plain.key}`, (url) =>
      url.searchParams.get("details") ? { keeps: [detailed] } : slow.promise,
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(3500);
    expect(gets(k.log, plain.key)).toEqual([`GET /kept/${plain.key}`]);
    fireEvent.click(screen.getByRole("button", { name: "Details" }));
    await flush();
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
    slow.release({ keeps: [{ ...plain, titles: [{ ...plain.titles[0]!, state: "ready" }] }] });
    await flush();
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
  });

  // One request per card, one round at a time, one backoff for all.
  it("never has more than eight reads out and never two for one card", async () => {
    const cards = Array.from({ length: 10 }, (_, i) => card(i + 1, { working: true }));
    const k = fakeKept(cards);
    const slow = later();
    // One card answers at once and changes the page; the rest hang.
    for (const c of cards.slice(1)) k.answers.set(`GET /kept/${c.key}`, () => slow.promise);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    await pass(30_000);
    const reads = k.log.filter((l) => l.startsWith("GET /kept/"));
    expect(reads).toHaveLength(8);
    expect(new Set(reads).size).toBe(8);
    slow.release({ keeps: [] });
  });

  it.each([
    ["a failed working read holds a timed wait", 503, "keep_upgrading"],
    ["any failed read holds a timed wait", 500, "internal"],
  ])("%s for the whole minute", async (_name, status, code) => {
    const working = card(1, { working: true });
    const timed = card(2, { state: "not-held/waiting", nextAt: "2026-12-20T12:00:08Z" });
    const k = fakeKept([working, timed]);
    k.answers.set(`GET /kept/${working.key}`, () =>
      k.json({ error: { code, message: "x" } }, status),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    expect(gets(k.log, working.key)).toHaveLength(1);
    await pass(50_000);
    expect(gets(k.log, timed.key)).toHaveLength(0);
    await pass(15_000);
    expect(gets(k.log, timed.key)).toHaveLength(1);
  });

  it("reads a timed wait again when its read failed, and tied waits eight at a time", async () => {
    const tied = Array.from({ length: 10 }, (_, i) =>
      card(i + 1, { state: "not-held/waiting", nextAt: "2026-12-20T12:00:01Z" }),
    );
    const k = fakeKept(tied);
    let failOnce = true;
    k.answers.set(`GET /kept/${tied[0]!.key}`, () => {
      if (!failOnce) return { keeps: [tied[0]!] };
      failOnce = false;
      return k.json({ error: { code: "internal", message: "x" } }, 500);
    });
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(3500);
    expect(k.log.filter((l) => l.startsWith("GET /kept/"))).toHaveLength(8);
    await pass(63_000);
    expect(gets(k.log, tied[0]!.key)).toHaveLength(2);
    await pass(10_000);
    expect(k.log.filter((l) => l.startsWith("GET /kept/"))).toHaveLength(11);
  });

  it("lets Refresh end a pause", async () => {
    const working = card(1, { working: true });
    const k = fakeKept([working]);
    let fail = true;
    k.answers.set(`GET /kept/${working.key}`, () =>
      fail ? k.json({ error: { code: "internal", message: "x" } }, 500) : { keeps: [working] },
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
    await flush();
    await flush(5000);
    expect(gets(k.log, working.key)).toHaveLength(2);
  });

  // An action stays busy until its follow-up read has settled.
  it("keeps Search busy until the read after it returns", async () => {
    const c = card(1, { state: "not-held/no-release" });
    const k = fakeKept([c]);
    k.answers.set(`POST /kept/${c.key}/search`, () => ({ batch: "b" }));
    const slow = later();
    k.answers.set(`GET /kept/${c.key}`, () => slow.promise);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const search = screen.getByRole("button", { name: "Search" });
    fireEvent.click(search);
    await flush();
    expect(search).toBeDisabled();
    fireEvent.click(search);
    await flush(2000);
    expect(k.log.filter((l) => l.startsWith("POST"))).toHaveLength(1);
    slow.release({ keeps: [c] });
    await flush();
    expect(screen.getByRole("button", { name: "Search" })).not.toBeDisabled();
  });

  it("drops Stop keeping after someone else still keeps it, even if the read fails", async () => {
    const shared = card(1, { state: "ready" }, { keptByOthers: true });
    const k = fakeKept([shared]);
    k.answers.set(`DELETE /kept/${shared.key}`, () => ({ removed: true, stillKept: true }));
    k.answers.set(`GET /kept/${shared.key}`, () =>
      k.json({ error: { code: "internal", message: "x" } }, 500),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    const article = screen.getByRole("article");
    expect(article).toHaveTextContent("Someone else still keeps this title.");
    expect(article).toHaveTextContent("Kept by someone else");
    expect(screen.queryByRole("button", { name: "Stop keeping" })).toBeNull();
    expect(k.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(1);
  });

  it("keeps an action busy until the newest read of its card has settled", async () => {
    const c = card(1, { state: "not-held/no-release" });
    const k = fakeKept([c]);
    k.answers.set(`POST /kept/${c.key}/search`, () => ({ batch: "b" }));
    const plain = later();
    const detailed = later();
    k.answers.set(`GET /kept/${c.key}`, (url) =>
      url.searchParams.get("details") ? detailed.promise : plain.promise,
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Details" }));
    await flush();
    plain.release({ keeps: [c] });
    await flush();
    expect(screen.getByRole("button", { name: "Search" })).toBeDisabled();
    detailed.release({ keeps: [card(1, { state: "not-held/no-release", copies: [] })] });
    await flush();
    expect(screen.getByRole("button", { name: "Search" })).not.toBeDisabled();
  });

  it("does not read a title again for an action answered after the view changed", async () => {
    const c = card(1, { state: "not-held/no-release" });
    const k = fakeKept([c], { attention: true });
    const post = later();
    k.answers.set(`POST /kept/${c.key}/search`, () => post.promise);
    renderRouted(
      <>
        <KeptTab />
        <Nav />
      </>,
      "/releases/kept",
    );
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    await flush();
    await act(async () => navigate("/releases/kept?attention=1"));
    await flush();
    post.release({ batch: "b" });
    await flush();
    await pass(10_000);
    expect(gets(k.log, c.key)).toHaveLength(0);
  });

  it("pauses automatic reads after a failed Show more", async () => {
    const working = card(1, { working: true });
    const k = fakeKept([working], { next: "1:1000000000000001" });
    k.answers.set("GET /kept", (url) =>
      url.searchParams.get("after")
        ? k.json({ error: { code: "keep_upgrading", message: "x" } }, 503)
        : { keeps: [working], next: "1:1000000000000001", attention: false },
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Show more kept titles" }));
    await flush();
    expect(
      screen.getByText("Keep is finishing an upgrade. Try again shortly."),
    ).toBeInTheDocument();
    await pass(50_000);
    expect(gets(k.log, working.key)).toHaveLength(0);
    await pass(15_000);
    expect(gets(k.log, working.key).length).toBeGreaterThan(0);
  });

  it("gives up on a read that never answers and goes on", async () => {
    const working = card(1, { working: true });
    const k = fakeKept([working]);
    k.answers.set(`GET /kept/${working.key}`, () => later().promise);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    expect(gets(k.log, working.key)).toHaveLength(1);
    // Timed out at 25 s, then the minute's pause.
    await pass(70_000);
    expect(gets(k.log, working.key)).toHaveLength(1);
    await pass(15_000);
    expect(gets(k.log, working.key)).toHaveLength(2);
  });

  it("gives the buttons back with a plain line when the read after an action never answers", async () => {
    const c = card(1, { state: "not-held/no-release" });
    const k = fakeKept([c]);
    k.answers.set(`POST /kept/${c.key}/search`, () => ({ batch: "b" }));
    k.answers.set(`GET /kept/${c.key}`, () => later().promise);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    await flush();
    expect(screen.getByRole("button", { name: "Search" })).toBeDisabled();
    await pass(21_000);
    expect(screen.getByRole("button", { name: "Search" })).not.toBeDisabled();
    expect(screen.getByText("Could not refresh this title. Try again.")).toBeInTheDocument();
  });

  it("offers more titles when every loaded card is gone", async () => {
    const c = card(1, { working: true });
    const k = fakeKept([c], { next: "1:1000000000000001" });
    k.answers.set(`GET /kept/${c.key}`, () =>
      k.json({ error: { code: "not_found", message: "x" } }, 404),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    await flush(5000);
    expect(gets(k.log, c.key)).toHaveLength(1);
    expect(screen.queryByRole("article")).toBeNull();
    expect(screen.queryByText("Nothing is kept yet.")).toBeNull();
    expect(screen.getByRole("button", { name: "Show more kept titles" })).toBeInTheDocument();
  });

  it("shows a title name without a link to someone who cannot open the library", async () => {
    viewer();
    fakeKept([card(1, { state: "ready" })]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    expect(screen.getByText("Film 1 (2001)")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Film 1 (2001)" })).toBeNull();
  });

  it("pages by the cursor it was given", async () => {
    const cards = Array.from({ length: 30 }, (_, i) => card(i + 1, { state: "ready" }));
    const k = fakeKept(cards, { next: "25:1000000000000025" });
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    expect(screen.getAllByRole("article")).toHaveLength(25);
    expect(k.log[0]).toBe("GET /kept?limit=25");
    fireEvent.click(screen.getByRole("button", { name: "Show more kept titles" }));
    await flush();
    expect(k.log.at(-1)).toBe("GET /kept?limit=25&after=25%3A1000000000000025");
    expect(screen.getAllByRole("article")).toHaveLength(30);
    expect(screen.queryByRole("button", { name: "Show more kept titles" })).toBeNull();
  });

  it("opens the linked title with details for a manager", async () => {
    const target = card(
      7,
      { state: "ready", copies: [], boundBy: "add" },
      { createdAt: "2026-12-01T00:00:00Z" },
    );
    const k = fakeKept([target]);
    renderRouted(<KeptTab />, `/releases/kept?title=${target.key}`);
    await flush();
    expect(k.log).toEqual([`GET /kept/${target.key}?details=1`]);
    expect(screen.getByRole("button", { name: "Details" })).toHaveAttribute(
      "aria-expanded",
      "true",
    );
    expect(screen.getByText("Added by Ether")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Show all kept titles" })).toHaveAttribute(
      "href",
      "/releases/kept",
    );
  });

  it("says on the card and in Details that a picked release did not open", async () => {
    const at = "2026-12-20T21:00:00Z";
    const picked = card(7, {
      state: "ready",
      copies: [],
      boundBy: "pick",
      openFailed: { reason: "gone", at, picked: true },
    });
    const automatic = card(8, {
      state: "ready",
      copies: [],
      boundBy: "add",
      openFailed: { reason: "link", at },
    });
    fakeKept([picked, automatic]);
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const line = "The release you picked did not open when this title was last played.";
    expect(screen.getAllByText(line)).toHaveLength(1);
    const [first, second] = screen.getAllByRole("article");
    expect(first).toHaveTextContent(line);
    expect(second).not.toHaveTextContent(line);
    for (const button of screen.getAllByRole("button", { name: "Details" }))
      fireEvent.click(button);
    await flush();
    expect(screen.getAllByText("Kept copy")).toHaveLength(2);
    expect(
      screen.getByText(
        `Did not open on ${formatDateTime(at)}. The kept copy was unavailable on the account.`,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        `Did not open on ${formatDateTime(at)}. The account's link to it was not usable.`,
      ),
    ).toBeInTheDocument();
  });

  it("keeps a Ready hand pick that did not open on the titles that need you, with its line", async () => {
    const picked = card(7, {
      state: "ready",
      openFailed: { reason: "gone", at: "2026-12-20T21:00:00Z", picked: true },
    });
    const k = fakeKept([picked], { attention: true });
    renderRouted(<KeptTab />, "/releases/kept?attention=1");
    await flush();
    expect(k.log[0]).toBe("GET /kept?limit=25&attention=1");
    const [only] = screen.getAllByRole("article");
    expect(only).toHaveTextContent("Film 7");
    expect(only).toHaveTextContent(
      "The release you picked did not open when this title was last played.",
    );
  });

  it("says plainly when the linked title is not kept or not a film or episode", async () => {
    const k = fakeKept([]);
    renderRouted(<KeptTab />, "/releases/kept?title=2000000000000003");
    await flush();
    expect(screen.getByText("This title is not kept.")).toBeInTheDocument();
    cleanup();
    k.answers.set("GET /kept/3000000000000001", () =>
      k.json({ error: { code: "kind_not_supported", message: "x" } }, 400),
    );
    renderRouted(<KeptTab />, "/releases/kept?title=3000000000000001");
    await flush();
    expect(screen.getByText("Only films and episodes can be kept for now.")).toBeInTheDocument();
    cleanup();
    renderRouted(<KeptTab />, "/releases/kept?title=abc");
    await flush();
    expect(screen.getByText("This link does not name one title")).toBeInTheDocument();
  });

  it("shows a viewer the same line with no controls and asks for no details", async () => {
    viewer();
    const target = card(3, { state: "needs-you/nothing-added" });
    const k = fakeKept([target]);
    renderRouted(<KeptTab />, `/releases/kept?title=${target.key}`);
    await flush();
    expect(k.log).toEqual([`GET /kept/${target.key}`]);
    expect(screen.getByText("No release could be added.")).toBeInTheDocument();
    expect(screen.queryByText("Search to try other releases.")).toBeNull();
    expect(screen.queryAllByRole("button").map((b) => b.textContent?.trim())).toEqual(["Refresh"]);
  });

  it("offers Search and Retry where the API allows them and shows a refusal plainly", async () => {
    const k = fakeKept([
      card(1, { state: "not-held/no-release" }),
      card(2, { working: true }),
      card(3, { state: "not-held/waiting" }, { mine: false, keptByOthers: true }),
    ]);
    k.answers.set(`POST /kept/${card(1).key}/retry`, () =>
      k.json({ error: { code: "busy", message: "x" } }, 409),
    );
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    const [one, two, three] = screen.getAllByRole("article");
    const names = (el: HTMLElement) =>
      Array.from(el.querySelectorAll("button")).map((b) => b.textContent?.trim());
    expect(names(one!)).toEqual(["Details", "Pick a release", "Search", "Retry", "Stop keeping"]);
    expect(names(two!)).toEqual(["Details", "Stop keeping"]);
    expect(names(three!)).toEqual(["Details", "Pick a release", "Search"]);
    expect(three).toHaveTextContent("Kept by someone else");
    fireEvent.click(screen.getAllByRole("button", { name: "Retry" })[0]!);
    await flush();
    expect(
      screen.getByText("This title is still being worked on. Try again when it stops."),
    ).toBeInTheDocument();
  });

  it("asks before Stop keeping, deletes nothing, and says when someone else still keeps it", async () => {
    const shared = card(1, { state: "ready" }, { keptByOthers: true });
    const k = fakeKept([shared]);
    k.answers.set(`DELETE /kept/${shared.key}`, () => ({ removed: true, stillKept: true }));
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    k.answers.set(`GET /kept/${shared.key}`, () => ({
      keeps: [{ ...shared, mine: false }],
      batches: {},
    }));
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(confirmDialog).toHaveBeenCalledWith(
      expect.objectContaining({ message: "Nothing is deleted from your accounts." }),
    );
    expect(screen.getByText("Someone else still keeps this title.")).toBeInTheDocument();
    expect(screen.getByText("Kept by someone else")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Stop keeping" })).toBeNull();
  });

  it("links to the titles that need you only from the signal", async () => {
    fakeKept([card(1)], { attention: true });
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    expect(screen.getByRole("link", { name: "Show titles that need you" })).toHaveAttribute(
      "href",
      "/releases/kept?attention=1",
    );
    cleanup();
    fakeKept([card(1)], { pending: true });
    renderRouted(<KeptTab />, "/releases/kept");
    await flush();
    expect(screen.queryByRole("link", { name: "Show titles that need you" })).toBeNull();
    cleanup();
    const k = fakeKept([card(1)]);
    renderRouted(<KeptTab />, "/releases/kept?attention=1");
    await flush();
    expect(k.log).toEqual(["GET /kept?limit=25&attention=1"]);
    expect(screen.getByRole("link", { name: "Show all kept titles" })).toBeInTheDocument();
  });
});
