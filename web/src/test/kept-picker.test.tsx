import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { act, cleanup, fireEvent, screen, within } from "@testing-library/react";
import { useEffect, useState, type ReactElement } from "react";
import { createPortal } from "react-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { loadLocale, t } from "../i18n";
import {
  holdKeptWrites,
  keptShownName,
  keptWrite,
  keptWriteFor,
  keptWriteGen,
  type KeptKeep,
  type KeptTitle,
} from "../lib/kept";
import {
  keptChoosable,
  keptNeedsConfirm,
  keptPickEntry,
  keptPickLabel,
  keptPickLine,
  keptReasonLabel,
  type KeptCandidate,
  type KeptCandidates,
  type KeptChoiceView,
  type KeptPick,
} from "../lib/keptPick";
import { Drawer } from "../components/Drawer";
import { KeepControl } from "../pages/releases/KeepControl";
import { KeptCard } from "../pages/releases/KeptCard";
import { KeptPicker } from "../pages/releases/KeptPicker";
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

const KEY = "1000000000000101";

const row = (over: Partial<KeptTitle> = {}): KeptTitle => ({
  key: KEY,
  state: "not-held/no-release",
  working: false,
  found: false,
  unverified: false,
  ...over,
});

const kept = (over: Partial<KeptTitle> = {}, keep: Partial<KeptKeep> = {}): KeptKeep => ({
  keepId: 1,
  key: KEY,
  mine: true,
  keptByOthers: false,
  title: "Film",
  year: 2001,
  titles: [row(over)],
  ...keep,
});

const cand = (n: number, over: Partial<KeptCandidate> = {}): KeptCandidate => ({
  token: `tok-${n}`,
  rank: n,
  name: `Film.2001.1080p.WEB-DL.DDP5.1.H.264-GROUP${n}`,
  source: "Indexer A",
  size: 4_000_000_000,
  publishedAt: "2026-12-10T12:00:00Z",
  quality: {
    height: 1080,
    source: "webdl",
    videoCodec: "h264",
    audioCodec: "ddp",
    channels: "5.1",
  },
  held: "unknown",
  ...over,
});

const ruled = (n: number, reason: string): KeptCandidate => ({
  rank: n,
  name: `Film.2001.CAM.x264-CAMS${n}`,
  source: "Indexer B",
  size: 900_000_000,
  quality: { height: 720, source: "cam" },
  held: "none",
  reason,
});

const list = (over: Partial<KeptCandidates> = {}): KeptCandidates => ({
  state: "ready",
  searchedAt: "2026-12-20T11:00:00Z",
  pickableUntil: "2026-12-20T17:00:00Z",
  profile: "HD",
  pinned: false,
  partial: false,
  heldIncomplete: false,
  nonTorrents: 0,
  omitted: 0,
  eligible: [cand(1, { held: "held" }), cand(2)],
  ruledOut: [ruled(3, "cam_screener"), ruled(4, "a_code_from_later")],
  ...over,
});

function later() {
  let release!: (v: Response | object) => void;
  const promise = new Promise<Response | object>((r) => (release = r));
  return { promise, release };
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const fail = (status: number, code: string) =>
  json({ error: { code, message: "raw server text" } }, status);

/** A fake API answering by "METHOD /path"; logs every call with its body. */
function fakeApi(answers: Record<string, () => Response | object | Promise<Response | object>>) {
  const log: string[] = [];
  const bodies: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), "http://localhost");
      const path = url.pathname.replace(/^\/ether\/api/, "");
      const method = (init?.method ?? "GET").toUpperCase();
      log.push(`${method} ${path}`);
      if (init?.body) bodies.push(String(init.body));
      const answer = answers[`${method} ${path}`];
      if (answer) {
        const out = await answer();
        return out instanceof Response ? out : json(out);
      }
      return fail(404, "not_found");
    }),
  );
  return {
    log,
    bodies,
    answers,
    count: (call: string) => log.filter((l) => l === call).length,
  };
}

const C = `/kept/${KEY}/candidates`;
const P = `/kept/${KEY}/pick`;

async function flush(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

/** Lets time pass a second at a time. */
async function pass(ms: number) {
  for (let done = 0; done < ms; done += 1000) await flush(1000);
}

/**
 * The picker as a manager opens it from a card: the card's follow-up read
 * shows `next` (the same title unless given), and a pick closes the drawer.
 */
function Picker({
  over = {},
  next,
  onChanged,
}: {
  over?: Partial<KeptTitle>;
  next?: Partial<KeptTitle> | (() => Partial<KeptTitle>);
  onChanged?: () => Promise<unknown>;
}) {
  const first = kept(over);
  const after = typeof next === "function" ? () => kept(next()) : next ? kept(next) : first;
  return <Card first={first} next={after} onRead={onChanged} />;
}

/** Renders, then presses the card's picker entry. */
async function openPicker(ui: ReactElement) {
  const out = renderRouted(ui);
  await flush();
  fireEvent.click(
    within(card()).getByRole("button", {
      name: /^(Pick a release|Pick another release|Choose another release)$/,
    }),
  );
  await flush();
  await flush();
  await flush();
  return out;
}

/** Whether a picker is open, as its entry button says. */
const pickerOpen = () =>
  screen
    .queryAllByRole("button", { expanded: true })
    .some((b) => b.getAttribute("aria-haspopup") === "dialog");

const dialog = () => screen.getByRole("dialog");
const chooseButtons = () =>
  within(dialog()).queryAllByRole("button", { name: "Choose this release" });

beforeEach(() => {
  useAppOptional.mockReturnValue(null);
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
  vi.setSystemTime(new Date("2026-12-20T12:00:00Z"));
  vi.mocked(confirmDialog).mockClear();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("the reason, outcome and entry tables", () => {
  const codes = [
    "resolution_below",
    "resolution_above",
    "quality_excluded",
    "size",
    "cam_screener",
    "hardcoded_subs",
    "blocked_format",
    "release_preference",
    "blocked_term_group",
    "audio_language",
    "audio_unverified",
    "language",
    "fallback_only",
    "below_minimum_score",
    "title_mismatch",
    "episode_mismatch",
    "year_mismatch",
    "air_date",
    "runtime",
    "posted_early",
    "identity_uncertain",
    "not_media",
    "passworded",
    "sample",
    "marked_bad",
    "title_blocked",
    "no_info_hash",
    "not_eligible",
  ];

  it("gives each of the 28 reason codes its own catalogue line and anything else one generic line", () => {
    const lines = codes.map(keptReasonLabel);
    expect(new Set(lines).size).toBe(28);
    // Lines the release console already has are reused word for word.
    expect(keptReasonLabel("air_date")).toBe("The air date doesn’t match");
    expect(keptReasonLabel("not_media")).toBe("Not a media file");
    expect(keptReasonLabel("title_blocked")).toBe("Blocked for this title by the owner");
    for (const unknown of ["something_new", "constructor", "toString", "", undefined])
      expect(keptReasonLabel(unknown)).toBe("Not eligible for this keep");
  });

  it.each<[string, KeptPick, string, string | null]>([
    ["queued", { status: "queued", name: "n" }, "Adding the release you picked.", null],
    [
      "pending",
      { status: "pending", outcome: "downloading", name: "n" },
      "The release you picked is downloading on an account.",
      null,
    ],
    [
      "adds off",
      { status: "waiting", outcome: "adds-off", name: "n" },
      "Adds are off on this server. Your pick is saved and is added within a few hours of adds being turned back on.",
      null,
    ],
    [
      "waited too long",
      { status: "waiting", outcome: "waited-too-long", name: "n" },
      "The release you picked has waited on the account too long. Ether keeps trying.",
      null,
    ],
    [
      "account wait",
      { status: "waiting", outcome: "waiting", name: "n" },
      "The release you picked is waiting to be added.",
      null,
    ],
    [
      "stopped file selection",
      { status: "waiting", outcome: "selection-stopped", name: "n" },
      "Ether could not select files for the release you picked.",
      null,
    ],
    ...(
      [
        ["refused", "The account refused it."],
        ["failed", "The account could not add it."],
        ["not-arrived", "It never arrived on the account."],
        ["no-account", "No account could take it."],
        ["gone", "Your sources no longer offer it."],
        ["sends-spent", "Ether used up its tries at adding it."],
      ] as const
    ).map(([outcome, cause]): [string, KeptPick, string, string | null] => [
      `failed: ${outcome}`,
      { status: "failed", outcome, name: "n" },
      "The release you picked could not be added.",
      cause,
    ]),
    [
      "failed, unknown cause",
      { status: "failed", outcome: "constructor", name: "n" },
      "The release you picked could not be added.",
      null,
    ],
  ])("says a %s pick in one line", (_, pick, line, cause) => {
    expect(keptPickLine(pick)).toEqual({ line, cause, known: true });
  });

  it.each<[string, KeptPick]>([
    ["a wait it does not know", { status: "waiting", outcome: "unreleased", name: "n" }],
    ["a status it does not know", { status: "later", name: "n" }],
    ["a wait with no outcome", { status: "waiting", name: "n" }],
  ])("says %s neutrally and leaves the state line", (_, pick) => {
    expect(keptPickLine(pick)).toEqual({
      line: "Ether is still working on the release you picked.",
      cause: null,
      known: false,
    });
  });

  it.each<[string, Partial<KeptTitle>, ReturnType<typeof keptPickEntry>]>([
    ["not held", {}, "pick"],
    ["needs you", { state: "needs-you/nothing-added" }, "pick"],
    ["adds off (a pick is saved and waits)", { state: "not-held/adds-off" }, "pick"],
    ["ready", { state: "ready" }, "another"],
    ["working", { working: true }, null],
    ["a pick being added", { pick: { status: "queued", name: "n" } }, null],
    ["a pick pending on the account", { pick: { status: "pending", name: "n" } }, null],
    ["a failed pick", { pick: { status: "failed", name: "n" } }, "pick"],
    [
      "ready with a failed replacement",
      { state: "ready", pick: { status: "failed", name: "n" } },
      "another",
    ],
    ["strict pin", { pinned: true }, "pinned"],
    ["strict pin while working", { pinned: true, working: true }, "pinned"],
  ])("offers the picker on %s as it should", (_, over, want) => {
    expect(keptPickEntry(row(over))).toBe(want);
  });

  it.each<[string, Partial<KeptTitle>, string]>([
    ["no pick", { state: "not-held/no-release" }, "Pick a release"],
    [
      "a waiting pick",
      { state: "not-held/adds-off", pick: { status: "waiting", outcome: "adds-off", name: "n" } },
      "Pick another release",
    ],
    [
      "a failed pick",
      { state: "needs-you/no-release", pick: { status: "failed", outcome: "gone", name: "n" } },
      "Pick another release",
    ],
    ["Ready", { state: "ready" }, "Choose another release"],
    [
      "Ready with a failed replacement",
      { state: "ready", pick: { status: "failed", outcome: "gone", name: "n" } },
      "Choose another release",
    ],
  ])("names the picker for %s", (_, over, want) => {
    expect(keptPickLabel(row(over))).toBe(want);
  });
});

describe("the picker drawer", () => {
  it("opens on the stored list with one read, eligible rows first, ruled-out rows behind a control", async () => {
    const api = fakeApi({
      [`GET ${C}`]: () => list({ eligible: [cand(1, { current: true, held: "held" }), cand(2)] }),
    });
    await openPicker(<Picker over={{ state: "ready" }} />);
    await flush();
    expect(api.log).toEqual([`GET ${C}`]);
    const d = dialog();
    expect(d).toHaveTextContent("Profile: HD");
    expect(d).toHaveTextContent("Searched");
    expect(d).toHaveTextContent("You can choose from this list until");
    const rows = within(
      within(d).getByRole("list", { name: "Releases Keep can use" }),
    ).getAllByRole("article");
    expect(rows).toHaveLength(2);
    // The name wraps in full; quality, size, source and age read as on the Availability tab.
    expect(rows[0]).toHaveTextContent("Film.2001.1080p.WEB-DL.DDP5.1.H.264-GROUP1");
    expect(rows[0]).toHaveTextContent("1080p WEB-DL · H264 · DDP 5.1");
    expect(rows[0]).toHaveTextContent("Indexer A");
    expect(rows[0]).toHaveTextContent("10 days old");
    expect(rows[0]).toHaveTextContent("Rank 1");
    expect(rows[0]).toHaveTextContent("Current");
    expect(rows[0]).toHaveTextContent("On your account");
    expect(rows[1]).toHaveTextContent("Unknown if on your accounts");
    expect(chooseButtons()).toHaveLength(2);
    expect(within(d).queryByText("A cam or screener copy")).toBeNull();
    fireEvent.click(within(d).getByRole("button", { name: "Show ruled-out releases (2)" }));
    const out = within(within(d).getByRole("list", { name: "Ruled-out releases" })).getAllByRole(
      "article",
    );
    expect(out[0]).toHaveTextContent("Rejected");
    expect(out[0]).toHaveTextContent("A cam or screener copy");
    expect(out[1]).toHaveTextContent("Not eligible for this keep");
    expect(within(out[0]!).queryByRole("button")).toBeNull();
    expect(d).not.toHaveTextContent("raw server text");
    // Opening, sorting and expanding cost nothing more.
    expect(api.log).toEqual([`GET ${C}`]);
  });

  it.each<[string, Partial<KeptCandidates>, string[], number]>([
    [
      "never searched",
      { state: "none", eligible: [], ruledOut: [], searchedAt: undefined, profile: undefined },
      [
        "Not searched yet. Search to see the releases Keep can use for this title.",
        "Search releases",
      ],
      0,
    ],
    [
      "expired",
      { state: "expired", eligible: [cand(1, { token: undefined })] },
      ["This list is more than six hours old. Search again to choose a release.", "Search again"],
      0,
    ],
    [
      "stale",
      { state: "stale", eligible: [cand(1, { token: undefined })] },
      [
        "The profile, its settings or the kept release changed since this list. Search again to choose a release.",
      ],
      0,
    ],
    ["empty", { eligible: [], ruledOut: [] }, ["The search found no releases."], 0],
    [
      "all ruled out",
      { eligible: [] },
      ["No release fits this title's profile. The ruled-out releases show why."],
      0,
    ],
    [
      "partial, with held unknown and counts",
      { partial: true, heldIncomplete: true, nonTorrents: 3, omitted: 1 },
      [
        "Some sources did not answer, so releases may be missing.",
        "Some accounts cannot show everything they hold, so Ether cannot always tell whether a release is on them.",
        "3 releases of other kinds were left out. Only torrents can be kept for now.",
        "1 more release is not listed.",
      ],
      2,
    ],
  ])("shows the %s state", async (_, over, texts, choosable) => {
    fakeApi({ [`GET ${C}`]: () => list(over) });
    await openPicker(<Picker />);
    await flush();
    for (const text of texts) expect(dialog()).toHaveTextContent(text);
    expect(chooseButtons()).toHaveLength(choosable);
  });

  it("folds ruled-out releases away unless nothing else is listed", async () => {
    fakeApi({ [`GET ${C}`]: () => list({ eligible: [] }) });
    await openPicker(<Picker />);
    await flush();
    expect(within(dialog()).getByRole("list", { name: "Ruled-out releases" })).toBeInTheDocument();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Hide ruled-out releases (2)" }));
    expect(within(dialog()).queryByRole("list", { name: "Ruled-out releases" })).toBeNull();
  });

  it("explains held unknown once, at the top", async () => {
    fakeApi({ [`GET ${C}`]: () => list({ heldIncomplete: true }) });
    await openPicker(<Picker />);
    await flush();
    expect(
      within(dialog()).getAllByText(/Some accounts cannot show everything they hold/),
    ).toHaveLength(1);
  });

  it("gives way to the pin under a strict pin and offers no search", async () => {
    fakeApi({ [`GET ${C}`]: () => list({ pinned: true }) });
    await openPicker(<Picker />);
    await flush();
    expect(dialog()).toHaveTextContent("A strict pin chooses this title's release.");
    expect(
      within(dialog()).getByRole("link", { name: "Change it under Pinned releases" }),
    ).toHaveAttribute("href", "/releases/kept?section=pinned");
    expect(within(dialog()).queryByRole("button", { name: /Search/ })).toBeNull();
    expect(chooseButtons()).toHaveLength(0);
  });

  it("says when the list could not be read and reads it again on Try again", async () => {
    const api = fakeApi({ [`GET ${C}`]: () => fail(500, "keep_failed") });
    await openPicker(<Picker />);
    await flush();
    expect(dialog()).toHaveTextContent("Could not read the list of releases.");
    expect(dialog()).not.toHaveTextContent("raw server text");
    api.answers[`GET ${C}`] = () => list();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Try again" }));
    await flush();
    expect(api.count(`GET ${C}`)).toBe(2);
    expect(chooseButtons()).toHaveLength(2);
  });

  it("keeps Searching… up for a long press, marks the old rows, and searches once", async () => {
    const answer = later();
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${C}`]: () => answer.promise });
    await openPicker(<Picker />);
    await flush();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await pass(44_000);
    const busy = within(dialog()).getByRole("button", { name: "Searching…" });
    expect(busy).toBeDisabled();
    expect(dialog()).toHaveTextContent(
      "Searching. This can take up to a minute. The releases below are from the previous search.",
    );
    expect(chooseButtons()).toHaveLength(0);
    fireEvent.click(busy);
    answer.release(list({ eligible: [cand(7)], searchedAt: "2026-12-20T12:00:40Z" }));
    await flush();
    expect(api.count(`POST ${C}`)).toBe(1);
    expect(within(dialog()).getByRole("button", { name: "Search again" })).toBeEnabled();
    expect(chooseButtons()).toHaveLength(1);
    expect(dialog()).toHaveTextContent("GROUP7");
    expect(dialog()).not.toHaveTextContent("Searching.");
  });

  it("gives a search a minute before it says it took too long", async () => {
    fakeApi({ [`GET ${C}`]: () => list(), [`POST ${C}`]: () => new Promise<object>(() => {}) });
    await openPicker(<Picker />);
    await flush();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await pass(59_000);
    expect(within(dialog()).getByRole("button", { name: "Searching…" })).toBeDisabled();
    await pass(2_000);
    expect(dialog()).toHaveTextContent("The search took too long to answer. Try again.");
    expect(within(dialog()).getByRole("button", { name: "Search again" })).toBeEnabled();
  });

  it("keeps the old list when the search fails and says so", async () => {
    fakeApi({ [`GET ${C}`]: () => list(), [`POST ${C}`]: () => fail(503, "search_failed") });
    await openPicker(<Picker />);
    await flush();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    expect(dialog()).toHaveTextContent(
      "The search could not finish. The list below is from the previous search.",
    );
    expect(chooseButtons()).toHaveLength(2);
    expect(dialog()).not.toHaveTextContent("raw server text");
  });

  it("joins a search still running when the drawer opens again", async () => {
    const answer = later();
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${C}`]: () => answer.promise });
    await openPicker(<Picker />);
    await flush();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    cleanup();
    await openPicker(<Picker />);
    await flush();
    expect(within(dialog()).getByRole("button", { name: "Searching…" })).toBeDisabled();
    answer.release(list({ eligible: [cand(9)] }));
    await flush();
    expect(api.count(`POST ${C}`)).toBe(1);
    expect(dialog()).toHaveTextContent("GROUP9");
  });

  it("picks with one press, stays busy until the title is read again, then closes", async () => {
    const reread = later();
    // The read on opening answers; the one after the pick is held.
    const onChanged = vi.fn(() =>
      onChanged.mock.calls.length === 1 ? Promise.resolve(true) : reread.promise,
    );
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${P}`]: () => ({ batch: "b" }) });
    await openPicker(<Picker onChanged={onChanged} />);
    await flush();
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    expect(confirmDialog).not.toHaveBeenCalled();
    expect(api.count(`POST ${P}`)).toBe(1);
    expect(api.bodies).toEqual([JSON.stringify({ token: "tok-2" })]);
    expect(onChanged).toHaveBeenCalledTimes(2);
    expect(within(dialog()).getByRole("button", { name: "Choosing…" })).toBeDisabled();
    expect(pickerOpen()).toBe(true);
    reread.release(true as unknown as object);
    await flush();
    expect(pickerOpen()).toBe(false);
    expect(api.count(`GET ${C}`)).toBe(1);
  });

  it("asks in the drawer before replacing a Ready title's release and sends nothing when declined", async () => {
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${P}`]: () => ({ batch: "b" }) });
    await openPicker(<Picker over={{ state: "ready" }} />);
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    const ask = within(dialog()).getByRole("group", { name: "Choose this release?" });
    expect(ask).toHaveTextContent(
      "Your current release stays kept until the new one is ready. Nothing is deleted from your account.",
    );
    fireEvent.click(within(ask).getByRole("button", { name: "Cancel" }));
    await flush();
    expect(api.count(`POST ${P}`)).toBe(0);
    expect(chooseButtons()).toHaveLength(2);
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    fireEvent.click(
      within(within(dialog()).getByRole("group", { name: "Choose this release?" })).getByRole(
        "button",
        { name: "Choose this release" },
      ),
    );
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
    expect(confirmDialog).not.toHaveBeenCalled();
  });

  it("reads the list again with a plain line when the choice was out of date", async () => {
    const onChanged = vi.fn(async () => true);
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "choice_stale"),
    });
    await openPicker(<Picker onChanged={onChanged} />);
    await flush();
    api.answers[`GET ${C}`] = () => list({ eligible: [cand(5)] });
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`GET ${C}`)).toBe(2);
    expect(dialog()).toHaveTextContent(
      "That list was out of date and has been read again. Choose again.",
    );
    expect(dialog()).toHaveTextContent("GROUP5");
    expect(dialog()).not.toHaveTextContent("raw server text");
    expect(pickerOpen()).toBe(true);
  });

  it("lets a pick be made while adds are off and says it waits", async () => {
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${P}`]: () => ({ batch: "b" }) });
    await openPicker(<Picker over={{ state: "not-held/adds-off" }} />);
    await flush();
    expect(dialog()).toHaveTextContent(
      "Adds are off on this server. A release you choose is saved and is added within a few hours of adds being turned back on.",
    );
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
  });

  it("does not send a pick while another write for the title is out, and says so", async () => {
    const other = later();
    const onChanged = vi.fn(async () => true);
    const api = fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker onChanged={onChanged} />);
    await flush();
    void keptWrite(KEY, () => other.promise);
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`POST ${P}`)).toBe(0);
    other.release({});
    await flush();
    expect(api.count(`POST ${P}`)).toBe(0);
    // On opening, after the other write, and after the list is read again.
    expect(onChanged).toHaveBeenCalledTimes(3);
    expect(dialog()).toHaveTextContent(
      "This title just changed. Choose again if you still want this release.",
    );
  });
});

/** A card whose follow-up read shows `next`. */
function Card({
  first,
  next = first,
  manage = true,
  onRead,
}: {
  first: KeptKeep;
  /** What each follow-up read shows; a function is asked at each read. */
  next?: KeptKeep | (() => KeptKeep);
  manage?: boolean;
  /** Resolves to false for a read that fails. */
  onRead?: () => Promise<unknown>;
}) {
  const [keep, setKeep] = useState(first);
  return (
    <KeptCard
      keep={keep}
      manage={manage}
      open={false}
      loaded={false}
      onToggle={() => {}}
      canOpen={() => true}
      onChanged={async () => {
        if ((await onRead?.()) === false) return false;
        setKeep(typeof next === "function" ? next() : next);
        return true;
      }}
      onRetryDetails={async () => {}}
      onRemoved={async () => {}}
    />
  );
}

const card = () => screen.getByRole("article", { name: "Film (2001)" });
const buttons = () =>
  within(card())
    .queryAllByRole("button")
    .map((b) => b.textContent?.trim());

describe("the card and the pick", () => {
  it("shows a viewer no picker and asks for no candidates", async () => {
    const api = fakeApi({});
    renderRouted(<Card first={kept()} manage={false} />);
    await flush();
    expect(buttons()).toEqual([]);
    expect(api.log).toEqual([]);
  });

  it("tells a viewer what happened to a pick but not what a manager can do", async () => {
    fakeApi({});
    renderRouted(
      <Card
        manage={false}
        first={kept({ pick: { status: "pending", outcome: "downloading", name: "n" } })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent("The release you picked is downloading on an account.");
    expect(card()).not.toHaveTextContent("You can change it");
    cleanup();
    renderRouted(
      <Card
        manage={false}
        first={kept({ state: "ready", pick: { status: "failed", outcome: "gone", name: "n" } })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent("Your sources no longer offer it.");
    expect(card()).not.toHaveTextContent("Choose another release");
    expect(card()).not.toHaveTextContent("keep the current one");
  });

  it("keeps the state line beside a pick in a wait it does not know", async () => {
    renderRouted(
      <Card
        first={kept({
          state: "not-held/not-released",
          pick: { status: "waiting", outcome: "unreleased", name: "Film.New" },
        })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent("Not released yet.");
    expect(card()).toHaveTextContent("Ether is still working on the release you picked.");
    expect(card()).toHaveTextContent("Film.New");
  });

  it("re-reads the card after a write that timed out", async () => {
    const onRead = vi.fn(async () => {});
    fakeApi({ [`POST /kept/${KEY}/search`]: () => new Promise<object>(() => {}) });
    renderRouted(<Card first={kept()} onRead={onRead} />);
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Search" }));
    await pass(21_000);
    expect(onRead).toHaveBeenCalledTimes(1);
    expect(card()).toHaveTextContent("Keep could not finish that. Try again.");
  });

  it("replaces the picker with the pin line under a strict pin, without a request", async () => {
    const api = fakeApi({});
    renderRouted(<Card first={kept({ pinned: true })} />);
    await flush();
    expect(card()).toHaveTextContent("A strict pin chooses this title's release.");
    expect(
      within(card()).getByRole("link", { name: "Change it under Pinned releases" }),
    ).toHaveAttribute("href", "/releases/kept?section=pinned");
    expect(buttons()).not.toContain("Pick a release");
    expect(api.log).toEqual([]);
  });

  it("opens the picker from the card with one read", async () => {
    const api = fakeApi({ [`GET ${C}`]: () => list() });
    renderRouted(<Card first={kept()} />);
    await flush();
    expect(api.log).toEqual([]);
    fireEvent.click(within(card()).getByRole("button", { name: "Pick a release" }));
    await flush();
    expect(api.log).toEqual([`GET ${C}`]);
    expect(chooseButtons()).toHaveLength(2);
  });

  it("keeps a Ready card Ready and shows a replacement in progress without actions", async () => {
    renderRouted(
      <Card
        first={kept({
          state: "ready",
          places: [{ service: "Real-Debrid" }],
          release: { name: "Film.2001.Old", size: 1 },
          pick: { status: "pending", outcome: "downloading", name: "Film.2001.New", size: 4e9 },
        })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent("Ready");
    expect(card()).toHaveTextContent("On Real-Debrid.");
    expect(card()).toHaveTextContent("Replacement");
    expect(card()).toHaveTextContent("The release you picked is downloading on an account.");
    expect(card()).toHaveTextContent("You can change it once the add settles.");
    expect(card()).toHaveTextContent("Film.2001.New");
    expect(buttons()).toEqual(["Details", "Stop keeping"]);
  });

  it("shows a failed replacement under Ready with both ways out", async () => {
    renderRouted(
      <Card
        first={kept({
          state: "ready",
          pick: { status: "failed", outcome: "gone", name: "Film.2001.New" },
        })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent("Ready");
    expect(card()).toHaveTextContent("The release you picked could not be added.");
    expect(card()).toHaveTextContent("Your sources no longer offer it.");
    expect(buttons()).toEqual([
      "Details",
      "Choose another release",
      "Keep the current release",
      "Stop keeping",
    ]);
  });

  it("puts a failed pick in place of the state line and Search", async () => {
    renderRouted(
      <Card
        first={kept({
          state: "needs-you/nothing-added",
          pick: { status: "failed", outcome: "refused", name: "Film.2001.New" },
        })}
      />,
    );
    await flush();
    expect(card()).not.toHaveTextContent("No release could be added.");
    expect(card()).not.toHaveTextContent("Search to try other releases");
    expect(card()).toHaveTextContent("The release you picked could not be added.");
    expect(card()).toHaveTextContent("The account refused it.");
    expect(card()).toHaveTextContent("Pick another release, or let Ether choose again.");
    expect(buttons()).toEqual([
      "Details",
      "Pick another release",
      "Let Ether choose again",
      "Stop keeping",
    ]);
  });

  it("shows the adds-off waiting pick with its line", async () => {
    renderRouted(
      <Card
        first={kept({
          state: "not-held/adds-off",
          pick: { status: "waiting", outcome: "adds-off", name: "Film.2001.New" },
        })}
      />,
    );
    await flush();
    expect(card()).toHaveTextContent(
      "Adds are off on this server. Your pick is saved and is added within a few hours of adds being turned back on.",
    );
    expect(buttons()).toEqual([
      "Details",
      "Pick another release",
      "Let Ether choose again",
      "Stop keeping",
    ]);
  });

  it("clears the pick, staying busy until the read after it settles", async () => {
    const reread = later();
    const api = fakeApi({ [`DELETE ${P}`]: () => ({ cleared: true }) });
    renderRouted(
      <Card
        first={kept({ pick: { status: "failed", outcome: "gone", name: "n" } })}
        next={kept()}
        onRead={() => reread.promise}
      />,
    );
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Let Ether choose again" }));
    await flush();
    expect(api.count(`DELETE ${P}`)).toBe(1);
    expect(within(card()).getByRole("button", { name: "Stop keeping" })).toBeDisabled();
    reread.release({});
    await flush();
    expect(buttons()).toEqual(["Details", "Pick a release", "Search", "Retry", "Stop keeping"]);
  });

  it("reads the title again and says nothing when there was no pick left to clear", async () => {
    const onRead = vi.fn(async () => {});
    fakeApi({ [`DELETE ${P}`]: () => fail(409, "no_pick") });
    renderRouted(
      <Card
        first={kept({ pick: { status: "waiting", outcome: "waiting", name: "n" } })}
        next={kept()}
        onRead={onRead}
      />,
    );
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Let Ether choose again" }));
    await flush();
    expect(onRead).toHaveBeenCalledTimes(1);
    expect(card()).not.toHaveTextContent("Keep could not finish that");
    expect(card()).not.toHaveTextContent("raw server text");
  });

  it("swaps Search for Let Ether choose again when Search finds a pick", async () => {
    const onRead = vi.fn(async () => {});
    fakeApi({ [`POST /kept/${KEY}/search`]: () => fail(409, "picked") });
    renderRouted(
      <Card
        first={kept()}
        next={kept({
          state: "not-held/waiting",
          pick: { status: "waiting", outcome: "waiting", name: "n" },
        })}
        onRead={onRead}
      />,
    );
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Search" }));
    await flush();
    expect(onRead).toHaveBeenCalledTimes(1);
    expect(card()).toHaveTextContent(
      "A release you picked is on this title. Use Let Ether choose again first.",
    );
    expect(buttons()).toEqual([
      "Details",
      "Pick another release",
      "Let Ether choose again",
      "Stop keeping",
    ]);
  });

  it("joins the shared write guard: waits for another view's write and never sends a second", async () => {
    const other = later();
    const onRead = vi.fn(async () => {});
    const api = fakeApi({ [`POST /kept/${KEY}/search`]: () => ({ batch: "b" }) });
    renderRouted(<Card first={kept()} onRead={onRead} />);
    await flush();
    void keptWrite(KEY, () => other.promise);
    fireEvent.click(within(card()).getByRole("button", { name: "Search" }));
    await flush();
    expect(api.count(`POST /kept/${KEY}/search`)).toBe(0);
    expect(within(card()).getByRole("button", { name: "Stop keeping" })).toBeDisabled();
    other.release({});
    await flush();
    expect(api.count(`POST /kept/${KEY}/search`)).toBe(0);
    expect(onRead).toHaveBeenCalledTimes(1);
    expect(within(card()).getByRole("button", { name: "Search" })).toBeEnabled();
  });

  it("registers its own Search as the title's write while it is out", async () => {
    const answer = later();
    fakeApi({ [`POST /kept/${KEY}/search`]: () => answer.promise });
    renderRouted(<Card first={kept()} />);
    await flush();
    expect(keptWriteFor(KEY)).toBeUndefined();
    fireEvent.click(within(card()).getByRole("button", { name: "Search" }));
    await flush();
    expect(keptWriteFor(KEY)).toBeDefined();
    answer.release({ batch: "b" });
    await flush();
    expect(keptWriteFor(KEY)).toBeUndefined();
  });

  it("never shows a raw server message for a refused action", async () => {
    fakeApi({ [`POST /kept/${KEY}/search`]: () => fail(500, "keep_failed") });
    renderRouted(<Card first={kept()} />);
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Search" }));
    await flush();
    expect(card()).toHaveTextContent("Keep could not finish that. Try again.");
    expect(card()).not.toHaveTextContent("raw server text");
  });
});

const as = (permissions: string[]) =>
  useAppOptional.mockReturnValue({
    boot: { admins: { id: 2, name: "a", role: { name: "r", permissions } } },
  });
const block = () => screen.getByRole("region", { name: "Keep" });

describe("the Keep block and the pick", () => {
  it("offers a manager the picker and shows a waiting pick in place of the state line", async () => {
    as(["sources.view", "sources.manage"]);
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => ({
        keeps: [
          kept({
            state: "not-held/adds-off",
            pick: { status: "waiting", outcome: "adds-off", name: "Film.2001.New" },
          }),
        ],
      }),
      [`GET ${C}`]: () => list(),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    expect(block()).toHaveTextContent(
      "Adds are off on this server. Your pick is saved and is added within a few hours of adds being turned back on.",
    );
    expect(
      within(block())
        .getAllByRole("button")
        .map((b) => b.textContent?.trim()),
    ).toEqual(["Pick another release", "Let Ether choose again", "Stop keeping"]);
    expect(api.log).toEqual([`GET /kept/${KEY}`]);
    fireEvent.click(within(block()).getByRole("button", { name: "Pick another release" }));
    await flush();
    await flush();
    // The list, then the title again because the list offers choices.
    expect(api.log).toEqual([`GET /kept/${KEY}`, `GET ${C}`, `GET /kept/${KEY}`]);
  });

  it("shows a viewer the pick line with no picker and asks for no candidates", async () => {
    as(["sources.view"]);
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => ({
        keeps: [kept({ pick: { status: "failed", outcome: "gone", name: "Film.2001.New" } })],
      }),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    expect(block()).toHaveTextContent("The release you picked could not be added.");
    expect(block()).toHaveTextContent("Your sources no longer offer it.");
    // What to do about it is for managers.
    expect(block()).not.toHaveTextContent("Pick another release");
    expect(block()).not.toHaveTextContent("let Ether choose again");
    expect(within(block()).queryByRole("button")).toBeNull();
    expect(api.log).toEqual([`GET /kept/${KEY}`]);
  });

  it("clears a pick through the shared write and reads the title again", async () => {
    as(["sources.view", "sources.manage"]);
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => ({
        keeps: [kept({ pick: { status: "failed", outcome: "gone", name: "n" } })],
      }),
      [`DELETE ${P}`]: () => ({ cleared: true }),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    api.answers[`GET /kept/${KEY}`] = () => ({ keeps: [kept()] });
    fireEvent.click(within(block()).getByRole("button", { name: "Let Ether choose again" }));
    await flush();
    expect(api.log).toEqual([`GET /kept/${KEY}`, `DELETE ${P}`, `GET /kept/${KEY}`]);
    expect(block()).toHaveTextContent("Nothing found yet.");
  });
});

describe("the picker's writes belong to the title", () => {
  it("keeps the card busy after a pick until the read after it settles, even with the drawer closed", async () => {
    const post = later();
    const reread = later();
    let reads = 0;
    const api = fakeApi({ [`GET ${C}`]: () => list(), [`POST ${P}`]: () => post.promise });
    await openPicker(
      <Picker
        onChanged={() => {
          reads++;
          // The read on opening answers; the one after the pick is held.
          return reads === 1 ? Promise.resolve(true) : reread.promise;
        }}
      />,
    );
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    // Closed before the pick answers.
    fireEvent.keyDown(document, { key: "Escape" });
    await flush();
    post.release({ batch: "b" });
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
    expect(reads).toBe(2);
    expect(within(card()).getByRole("button", { name: "Search" })).toBeDisabled();
    expect(within(card()).getByRole("button", { name: "Retry" })).toBeDisabled();
    reread.release(true as unknown as object);
    await flush();
    expect(within(card()).getByRole("button", { name: "Search" })).toBeEnabled();
  });

  it("reads the title after a pick that timed out with the drawer closed", async () => {
    const onChanged = vi.fn(async () => true);
    fakeApi({ [`GET ${C}`]: () => list(), [`POST ${P}`]: () => new Promise<object>(() => {}) });
    await openPicker(<Picker onChanged={onChanged} />);
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    fireEvent.keyDown(document, { key: "Escape" });
    await pass(21_000);
    // On opening, then after the timeout, with the drawer closed.
    expect(onChanged).toHaveBeenCalledTimes(2);
    expect(card()).toHaveTextContent("Keep could not finish that. Try again.");
  });

  it("asks before replacing a release that another manager made Ready before a new search", async () => {
    let state = "not-held/no-release";
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${C}`]: () => list({ eligible: [cand(7), cand(8)] }),
      [`POST ${P}`]: () => ({ batch: "b" }),
    });
    await openPicker(<Picker next={() => ({ state })} />);
    // Another manager's pick lands; this drawer searches again.
    state = "ready";
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    await flush();
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`POST ${P}`)).toBe(0);
    expect(within(dialog()).getByRole("group", { name: "Choose this release?" })).toBeVisible();
  });

  it("asks before replacing a release after an out-of-date choice shows the title Ready", async () => {
    let state = "not-held/no-release";
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "choice_stale"),
    });
    await openPicker(<Picker next={() => ({ state })} />);
    state = "ready";
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    await flush();
    expect(dialog()).toHaveTextContent(
      "That list was out of date and has been read again. Choose again.",
    );
    api.answers[`POST ${P}`] = () => ({ batch: "b" });
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
    expect(within(dialog()).getByRole("group", { name: "Choose this release?" })).toBeVisible();
  });

  it("offers nothing to choose when the list cannot be read again after an out-of-date choice", async () => {
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "choice_stale"),
    });
    await openPicker(<Picker />);
    api.answers[`GET ${C}`] = () => fail(500, "keep_failed");
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(api.count(`GET ${C}`)).toBe(2);
    expect(dialog()).not.toHaveTextContent("has been read again");
    expect(dialog()).toHaveTextContent(
      "That list is out of date. Search again and choose a release.",
    );
    expect(dialog()).toHaveTextContent("Could not read the list of releases.");
    expect(chooseButtons()).toHaveLength(0);
    // The failure is announced.
    expect(
      within(dialog()).getByText("Could not read the list of releases.").closest("[aria-live]"),
    ).not.toBeNull();
  });

  it("offers nothing to choose when the title cannot be read again after an out-of-date choice", async () => {
    let failRead = false;
    fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "choice_stale"),
    });
    await openPicker(<Picker onChanged={async () => (failRead ? false : true)} />);
    failRead = true;
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(dialog()).not.toHaveTextContent("has been read again");
    expect(dialog()).toHaveTextContent("Could not refresh this title. Try again.");
    expect(chooseButtons()).toHaveLength(0);
  });

  it("says a list whose choices were used needs a new search", async () => {
    const tokenless = list({
      eligible: [cand(1, { token: undefined }), cand(2, { token: undefined })],
    });
    fakeApi({ [`GET ${C}`]: () => tokenless });
    await openPicker(<Picker />);
    expect(dialog()).toHaveTextContent(
      "This list can no longer be chosen from. Search again to choose a release.",
    );
    expect(dialog()).not.toHaveTextContent("You can choose from this list until");
    expect(chooseButtons()).toHaveLength(0);
    expect(within(dialog()).getByRole("button", { name: "Search again" })).toBeEnabled();
  });

  it("does not offer a search's list that started before another view's pick", async () => {
    as(["sources.view", "sources.manage"]);
    const search = later();
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => ({ keeps: [kept()] }),
      [`GET ${C}`]: () => list(),
      [`POST ${C}`]: () => search.promise,
      [`POST ${P}`]: () => ({ batch: "b" }),
    });
    // Both pickers of the title are open; the card's searches, then the
    // Keep block's picks.
    await openPicker(<Picker />);
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    fireEvent.click(within(block()).getByRole("button", { name: "Pick a release" }));
    await flush();
    await flush();
    fireEvent.click(
      within(screen.getAllByRole("dialog")[0]!).getByRole("button", { name: "Search again" }),
    );
    await flush();
    const [cardDrawer, blockDrawer] = screen.getAllByRole("dialog");
    fireEvent.click(
      within(blockDrawer!).getAllByRole("button", { name: "Choose this release" })[0]!,
    );
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
    search.release(list({ eligible: [cand(7), cand(8)] }));
    await flush();
    expect(cardDrawer).toHaveTextContent("GROUP7");
    expect(
      within(cardDrawer!).queryAllByRole("button", { name: "Choose this release" }),
    ).toHaveLength(0);
    expect(cardDrawer).toHaveTextContent(
      "This list can no longer be chosen from. Search again to choose a release.",
    );
  });

  it("sends one pick for a double press and offers nothing while the list is read again", async () => {
    const reload = later();
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "choice_stale"),
    });
    await openPicker(<Picker />);
    api.answers[`GET ${C}`] = () => reload.promise;
    const press = chooseButtons()[0]!;
    act(() => {
      press.click();
      press.click();
    });
    await flush();
    expect(api.count(`POST ${P}`)).toBe(1);
    expect(chooseButtons()).toHaveLength(0);
    expect(dialog()).not.toHaveTextContent("This title just changed");
    reload.release(list());
    await flush();
    expect(chooseButtons()).toHaveLength(2);
  });

  it("starts over when the drawer is given another title", async () => {
    const OTHER = "1000000000000102";
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`GET /kept/${OTHER}/candidates`]: () => list({ eligible: [cand(6)] }),
    });
    function Switch() {
      const [key, setKey] = useState(KEY);
      return (
        <>
          <button onClick={() => setKey(OTHER)}>other</button>
          <KeptPicker
            open
            titleKey={key}
            name="Film (2001)"
            row={row({ key })}
            fresh
            busy={false}
            onClose={() => {}}
            onWrite={async () => ({ outcome: "done", fresh: true })}
            onReread={async () => ({ ok: true })}
            fallbackFocus={() => null}
          />
        </>
      );
    }
    renderRouted(<Switch />);
    await flush();
    expect(dialog()).toHaveTextContent("GROUP2");
    fireEvent.click(screen.getByRole("button", { name: "other", hidden: true }));
    await flush();
    expect(api.count(`GET /kept/${OTHER}/candidates`)).toBe(1);
    expect(dialog()).toHaveTextContent("GROUP6");
    expect(dialog()).not.toHaveTextContent("GROUP2");
  });
});

describe("the picker and the pin, the confirmation and its opening", () => {
  it("drops the pick-another remedy under a strict pin and keeps the clear", async () => {
    renderRouted(
      <Card
        first={kept({ pinned: true, pick: { status: "failed", outcome: "gone", name: "n" } })}
      />,
    );
    await flush();
    expect(card()).not.toHaveTextContent("Pick another release, or let Ether choose again.");
    expect(
      within(card()).getByRole("link", { name: "Change it under Pinned releases" }),
    ).toBeVisible();
    expect(buttons()).toContain("Let Ether choose again");
    expect(buttons()).not.toContain("Pick another release");
  });

  it("shows a pinned refusal of the clear as the pin line", async () => {
    fakeApi({ [`DELETE ${P}`]: () => fail(409, "pinned") });
    renderRouted(<Card first={kept({ pick: { status: "failed", outcome: "gone", name: "n" } })} />);
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Let Ether choose again" }));
    await flush();
    expect(
      within(card()).getByRole("link", { name: "Change it under Pinned releases" }),
    ).toBeVisible();
  });

  it("closes only the confirmation on Escape and returns to the release", async () => {
    const api = fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker over={{ state: "ready" }} />);
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    const ask = within(dialog()).getByRole("group", { name: "Choose this release?" });
    expect(within(ask).getByRole("button", { name: "Choose this release" })).toHaveFocus();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    await flush();
    expect(within(dialog()).queryByRole("group", { name: "Choose this release?" })).toBeNull();
    expect(pickerOpen()).toBe(true);
    expect(chooseButtons()[1]).toHaveFocus();
    expect(api.count(`POST ${P}`)).toBe(0);
  });

  it("does not reopen the block's picker or read its list after a failed read and Try again", async () => {
    as(["sources.view", "sources.manage"]);
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => ({ keeps: [kept()] }),
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => fail(409, "busy"),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    fireEvent.click(within(block()).getByRole("button", { name: "Pick a release" }));
    await flush();
    await flush();
    api.answers[`GET /kept/${KEY}`] = () => fail(500, "keep_failed");
    fireEvent.click(within(dialog()).getAllByRole("button", { name: "Choose this release" })[0]!);
    await flush();
    expect(block()).toHaveTextContent("Could not read whether this title is kept.");
    const lists = api.count(`GET ${C}`);
    api.answers[`GET /kept/${KEY}`] = () => ({ keeps: [kept()] });
    fireEvent.click(within(block()).getByRole("button", { name: "Try again" }));
    await flush();
    expect(api.count(`GET ${C}`)).toBe(lists);
    expect(within(block()).getByRole("button", { name: "Pick a release" })).toHaveAttribute(
      "aria-expanded",
      "false",
    );
  });

  it("sends nothing when the card goes while Stop keeping waits for its answer", async () => {
    let answer!: (yes: boolean) => void;
    vi.mocked(confirmDialog).mockImplementationOnce(
      () => new Promise<boolean>((r) => (answer = r)),
    );
    const api = fakeApi({});
    const view = renderRouted(<Card first={kept()} />);
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Stop keeping" }));
    await flush();
    view.unmount();
    answer(true);
    await flush();
    expect(api.log).toEqual([]);
  });
});

describe("one way of saying a refusal", () => {
  it.each<[string, Response, string]>([
    ["Keep switched off", fail(503, "keep_unavailable"), "Keep is not available on this server."],
    ["a signed-out session", fail(401, "unauthorized"), "Your session has expired. Sign in again."],
    [
      "an administrator without Sources manage",
      fail(403, "admins_forbidden"),
      "You need to manage Sources to change this title's keep.",
    ],
    ["a show key", fail(400, "kind_not_supported"), "Keep works on films and episodes."],
    ["a malformed request", fail(400, "invalid_request"), "Keep could not finish that. Try again."],
  ])("says %s the same way on a pick, a clear and a search", async (_, answer, line) => {
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${P}`]: () => answer.clone(),
      [`POST ${C}`]: () => answer.clone(),
      [`DELETE ${P}`]: () => answer.clone(),
    });
    await openPicker(<Picker over={{ pick: { status: "failed", outcome: "gone", name: "n" } }} />);
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    expect(dialog()).toHaveTextContent(line);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    expect(dialog()).toHaveTextContent(line);
    cleanup();
    renderRouted(<Card first={kept({ pick: { status: "failed", outcome: "gone", name: "n" } })} />);
    await flush();
    fireEvent.click(within(card()).getByRole("button", { name: "Let Ether choose again" }));
    await flush();
    expect(card()).toHaveTextContent(line);
    expect(api.log.length).toBeGreaterThan(0);
    expect(document.body).not.toHaveTextContent("raw server text");
  });

  it("says the session expired when the list read is refused for it", async () => {
    fakeApi({ [`GET ${C}`]: () => fail(401, "unauthorized") });
    await openPicker(<Picker />);
    expect(dialog()).toHaveTextContent("Your session has expired. Sign in again.");
  });

  it("shows Keep's hidden-name stand-in in the reader's language", async () => {
    await loadLocale("de");
    try {
      expect(keptShownName("Release name hidden")).toBe(t("Release name hidden"));
      expect(keptShownName("Release name hidden")).not.toBe("Release name hidden");
      expect(keptShownName("Film.2001.1080p")).toBe("Film.2001.1080p");
      // The flag decides; the text match covers a server without it.
      expect(keptShownName("Release name hidden", true)).toBe(t("Release name hidden"));
      expect(keptShownName("anything", true)).toBe(t("Release name hidden"));
      expect(keptShownName("Film.2001.1080p", false)).toBe("Film.2001.1080p");
    } finally {
      await loadLocale("en");
    }
  });

  it("shows a hidden name by its flag on the release, the pick and the list", async () => {
    // A flagged name reads as hidden whatever text came with it.
    fakeApi({
      [`GET ${C}`]: () =>
        list({ eligible: [cand(1, { name: "Secret.Row.Name", nameHidden: true }), cand(2)] }),
    });
    await openPicker(
      <Picker
        over={{
          state: "ready",
          release: { name: "Secret.Bound.Name", size: 1, nameHidden: true },
          pick: { status: "failed", outcome: "gone", name: "Secret.Pick.Name", nameHidden: true },
        }}
      />,
    );
    expect(card()).toHaveTextContent("Release name hidden");
    expect(dialog()).toHaveTextContent("Release name hidden");
    // The bound release, the pick and the list row.
    expect(screen.getAllByText("Release name hidden").length).toBeGreaterThanOrEqual(3);
    expect(document.body).not.toHaveTextContent("Secret.");
  });
});

describe("the title row is as fresh as the list", () => {
  const view = (o: Partial<KeptChoiceView> = {}): KeptChoiceView => ({
    row: row(),
    list: list(),
    listGen: 1,
    gen: 1,
    listFailed: false,
    rowChecked: true,
    outstanding: 0,
    ...o,
  });
  const rows: [string, Partial<KeptTitle>, boolean][] = [
    ["not held", {}, true],
    ["ready", { state: "ready" }, true],
    ["worked on", { working: true }, false],
    ["picked, waiting", { pick: { status: "pending", name: "x" } }, false],
    ["pinned", { pinned: true }, false],
  ];
  const lists: [string, KeptCandidates | null, boolean][] = [
    ["ready with tokens", list(), true],
    [
      "ready, tokens revoked",
      list({ eligible: [cand(1, { token: undefined }), cand(2, { token: undefined })] }),
      false,
    ],
    ["expired", list({ state: "expired" }), false],
    ["stale", list({ state: "stale" }), false],
    ["not read", null, false],
  ];
  const counts: [string, Partial<KeptChoiceView>, boolean][] = [
    ["row, list and writes agree", {}, true],
    ["a write since the list", { gen: 2 }, false],
    ["the list read failed", { listFailed: true }, false],
    ["the row not read after the list", { rowChecked: false }, false],
    ["a search or title read still out", { outstanding: 1 }, false],
    ["two still out", { outstanding: 2 }, false],
  ];
  for (const [r, over, rowOk] of rows)
    for (const [l, ls, listOk] of lists)
      for (const [c, co, countOk] of counts)
        it(`${r} x ${l} x ${c}`, () => {
          expect(keptChoosable(view({ row: row(over), list: ls, ...co }))).toBe(
            rowOk && listOk && countOk,
          );
        });

  const confirms: [string, Partial<KeptTitle>, KeptCandidates | null, boolean][] = [
    ["not held, plain list", {}, list(), false],
    ["not held, no list", {}, null, false],
    ["ready, plain list", { state: "ready" }, list(), true],
    ["ready, no list", { state: "ready" }, null, true],
    [
      "not held, list marks a current release",
      {},
      list({ eligible: [cand(1, { current: true })] }),
      true,
    ],
    [
      "not held, a ruled-out current release",
      {},
      list({ eligible: [cand(1)], ruledOut: [{ ...ruled(3, "cam_screener"), current: true }] }),
      true,
    ],
  ];
  for (const [name, over, ls, want] of confirms)
    it(`asks first: ${name}`, () => {
      expect(keptNeedsConfirm(row(over), ls)).toBe(want);
    });

  it("reads the title again after a list with choices and offers nothing while it is worked on", async () => {
    let over: Partial<KeptTitle> = {};
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${C}`]: () => list({ eligible: [cand(7), cand(8)] }),
      [`POST ${P}`]: () => ({ batch: "b" }),
    });
    const onChanged = vi.fn(async () => true);
    await openPicker(<Picker next={() => over} onChanged={onChanged} />);
    expect(onChanged).toHaveBeenCalledTimes(1);
    expect(chooseButtons()).toHaveLength(2);
    // Another view's pick puts the title to work; this drawer searches again.
    over = { working: true };
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    await flush();
    expect(onChanged).toHaveBeenCalledTimes(2);
    expect(dialog()).toHaveTextContent("GROUP7");
    expect(chooseButtons()).toHaveLength(0);
    expect(dialog()).toHaveTextContent(
      "This title is still being worked on. Try again when it stops.",
    );
    expect(api.count(`POST ${P}`)).toBe(0);
  });

  it("offers nothing until the title is read after the list", async () => {
    let answer!: (ok: boolean) => void;
    const reread = new Promise<boolean>((r) => (answer = r));
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker onChanged={() => reread} />);
    expect(dialog()).toHaveTextContent("GROUP1");
    expect(chooseButtons()).toHaveLength(0);
    // Checking, with nothing promised yet.
    expect(within(dialog()).getByRole("status")).toHaveTextContent("Checking this title…");
    expect(dialog()).not.toHaveTextContent("You can choose from this list until");
    answer(true);
    await flush();
    expect(chooseButtons()).toHaveLength(2);
    expect(dialog()).not.toHaveTextContent("Checking this title");
    expect(dialog()).toHaveTextContent("You can choose from this list until");
  });

  it("offers nothing when the title cannot be read after the list", async () => {
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker onChanged={async () => false} />);
    expect(dialog()).toHaveTextContent("GROUP1");
    expect(chooseButtons()).toHaveLength(0);
  });
});

describe("the confirmation belongs to the list on screen", () => {
  it("keeps Search off while it shows; after Cancel a new search can be chosen from", async () => {
    const api = fakeApi({
      [`GET ${C}`]: () => list(),
      [`POST ${C}`]: () => list({ eligible: [cand(7), cand(8)] }),
    });
    await openPicker(<Picker over={{ state: "ready" }} />);
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    const search = within(dialog()).getByRole("button", { name: "Search again" });
    expect(search).toBeDisabled();
    fireEvent.click(search);
    await flush();
    expect(api.count(`POST ${C}`)).toBe(0);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await flush();
    expect(chooseButtons()[0]).toHaveFocus();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    await flush();
    expect(dialog()).toHaveTextContent("GROUP7");
    expect(chooseButtons()).toHaveLength(2);
    // Escape with no confirmation showing closes the picker.
    fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
    await flush();
    expect(pickerOpen()).toBe(false);
  });

  it("ends when another view writes the title, returns focus to the list, and Escape then closes", async () => {
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker over={{ state: "ready" }} />);
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    expect(within(dialog()).getByRole("group", { name: "Choose this release?" })).toBeVisible();
    await act(async () => {
      await keptWrite(KEY, async () => ({}));
    });
    await flush();
    expect(within(dialog()).queryByRole("group", { name: "Choose this release?" })).toBeNull();
    expect(chooseButtons()).toHaveLength(0);
    expect(dialog()).toHaveTextContent(
      "This list can no longer be chosen from. Search again to choose a release.",
    );
    expect(within(dialog()).getByRole("list", { name: "Releases Keep can use" })).toHaveFocus();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    await flush();
    expect(pickerOpen()).toBe(false);
  });
});

describe("Escape closes one layer", () => {
  it("closes only the picker when it is stacked over another drawer", async () => {
    const outer = vi.fn();
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(
      <Drawer open stacked onClose={outer} title="Episode">
        <Picker />
      </Drawer>,
    );
    expect(pickerOpen()).toBe(true);
    fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
    await flush();
    expect(pickerOpen()).toBe(false);
    expect(outer).not.toHaveBeenCalled();
  });
});

describe("the write count is kept only while held", () => {
  it("counts a title's writes while it is held and forgets them after", async () => {
    const key = "1000000000009999";
    await keptWrite(key, async () => ({}));
    expect(keptWriteGen(key)).toBe(0);
    const seen = vi.fn();
    const release = holdKeptWrites(key, seen);
    const second = holdKeptWrites(key);
    await keptWrite(key, async () => ({}));
    expect(keptWriteGen(key)).toBe(1);
    expect(seen).toHaveBeenCalledTimes(1);
    release();
    expect(keptWriteGen(key)).toBe(1);
    second();
    expect(keptWriteGen(key)).toBe(0);
  });
});

describe("the row read after the list", () => {
  it("says when the title could not be read after the list, and Try again reads both", async () => {
    let titleOk = false;
    const api = fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(<Picker onChanged={async () => titleOk} />);
    expect(dialog()).toHaveTextContent("Could not refresh this title. Try again.");
    expect(chooseButtons()).toHaveLength(0);
    titleOk = true;
    fireEvent.click(within(dialog()).getByRole("button", { name: "Try again" }));
    await flush();
    await flush();
    expect(api.count(`GET ${C}`)).toBe(2);
    expect(dialog()).not.toHaveTextContent("Could not refresh this title.");
    expect(chooseButtons()).toHaveLength(2);
  });

  it("does not bring back a confirmation that lapsed when the same releases are offered again", async () => {
    fakeApi({ [`GET ${C}`]: () => list(), [`POST ${C}`]: () => list() });
    await openPicker(<Picker over={{ state: "ready" }} />);
    fireEvent.click(chooseButtons()[1]!);
    await flush();
    await act(async () => {
      await keptWrite(KEY, async () => ({}));
    });
    await flush();
    expect(within(dialog()).queryByRole("group", { name: "Choose this release?" })).toBeNull();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    await flush();
    expect(chooseButtons()).toHaveLength(2);
    expect(within(dialog()).queryByRole("group", { name: "Choose this release?" })).toBeNull();
  });
});

describe("the Keep block when the picker's title read fails", () => {
  it("keeps the drawer open and the block's row, says so, and Try again reads both", async () => {
    as(["sources.view", "sources.manage"]);
    let titleOk = true;
    const api = fakeApi({
      [`GET /kept/${KEY}`]: () => (titleOk ? { keeps: [kept()] } : fail(500, "boom")),
      [`GET ${C}`]: () => list(),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    titleOk = false;
    fireEvent.click(within(block()).getByRole("button", { name: "Pick a release" }));
    await flush();
    await flush();
    await flush();
    expect(api.count(`GET /kept/${KEY}`)).toBe(2);
    expect(pickerOpen()).toBe(true);
    expect(dialog()).toHaveTextContent("Could not refresh this title. Try again.");
    expect(chooseButtons()).toHaveLength(0);
    // The block keeps its row; its own failed state is not shown.
    expect(block()).not.toHaveTextContent("Could not read whether this title is kept.");
    titleOk = true;
    fireEvent.click(within(dialog()).getByRole("button", { name: "Try again" }));
    await flush();
    await flush();
    await flush();
    expect(api.count(`GET ${C}`)).toBe(2);
    expect(dialog()).not.toHaveTextContent("Could not refresh this title.");
    expect(chooseButtons()).toHaveLength(2);
  });

  it("keeps a search's list when the title read after it fails", async () => {
    as(["sources.view", "sources.manage"]);
    let titleOk = true;
    fakeApi({
      [`GET /kept/${KEY}`]: () => (titleOk ? { keeps: [kept()] } : fail(500, "boom")),
      [`GET ${C}`]: () => list(),
      [`POST ${C}`]: () => list({ eligible: [cand(7), cand(8)] }),
    });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    fireEvent.click(within(block()).getByRole("button", { name: "Pick a release" }));
    await flush();
    await flush();
    await flush();
    titleOk = false;
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    await flush();
    await flush();
    expect(pickerOpen()).toBe(true);
    expect(dialog()).toHaveTextContent("GROUP7");
    expect(dialog()).toHaveTextContent("Could not refresh this title. Try again.");
    expect(chooseButtons()).toHaveLength(0);
  });

  it("still shows the block's failed state for its own read", async () => {
    as(["sources.view", "sources.manage"]);
    fakeApi({ [`GET /kept/${KEY}`]: () => fail(500, "boom") });
    renderRouted(<KeepControl titleKey={KEY} name="Film" />);
    await flush();
    expect(block()).toHaveTextContent("Could not read whether this title is kept.");
  });
});

describe("nothing is offered while a search or title read of the drawer is out", () => {
  it("does not offer an answered search's list while a newer search runs", async () => {
    let answer!: (ok: boolean) => void;
    let reads = 0;
    const second = later();
    let posts = 0;
    fakeApi({
      [`GET ${C}`]: () => list({ state: "none", eligible: [], ruledOut: [] }),
      [`POST ${C}`]: () =>
        ++posts === 1 ? list({ eligible: [cand(7), cand(8)] }) : second.promise,
    });
    await openPicker(
      <Picker
        onChanged={() => {
          reads++;
          // The title read after search A is held.
          return reads === 1 ? new Promise<boolean>((r) => (answer = r)) : Promise.resolve(true);
        }}
      />,
    );
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search releases" }));
    await flush();
    await flush();
    expect(dialog()).toHaveTextContent("GROUP7");
    expect(chooseButtons()).toHaveLength(0);
    // Search B starts while A's title read is out; then A's read answers.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Search again" }));
    await flush();
    answer(true);
    await flush();
    await flush();
    expect(chooseButtons()).toHaveLength(0);
    expect(within(dialog()).getByRole("button", { name: "Searching…" })).toBeDisabled();
    second.release(list({ eligible: [cand(9)] }));
    await flush();
    await flush();
    expect(dialog()).toHaveTextContent("GROUP9");
    expect(chooseButtons()).toHaveLength(1);
  });
});

/** Opens the other layer from a test. */
let openOther: () => void = () => {};

/** Another layer above the picker, as the command search is: its own input and Escape. */
function OtherLayer() {
  const [open, setOpen] = useState(false);
  openOther = () => setOpen(true);
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open]);
  return open
    ? createPortal(
        <div role="dialog" aria-modal="true" aria-label="Search Ether">
          <input aria-label="Search Ether" />
        </div>,
        document.body,
      )
    : null;
}

describe("Escape from another layer above the picker", () => {
  it("passes untouched to that layer over the picker", async () => {
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(
      <>
        <Picker />
        <OtherLayer />
      </>,
    );
    act(() => openOther());
    await flush();
    const input = screen.getByRole("textbox", { name: "Search Ether" });
    input.focus();
    const esc = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    const reached = vi.fn();
    document.addEventListener("keydown", reached);
    try {
      act(() => {
        input.dispatchEvent(esc);
      });
    } finally {
      document.removeEventListener("keydown", reached);
    }
    await flush();
    expect(reached).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("textbox", { name: "Search Ether" })).toBeNull();
  });

  it("passes untouched to that layer over the confirmation, which the picker does not answer", async () => {
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(
      <>
        <Picker over={{ state: "ready" }} />
        <OtherLayer />
      </>,
    );
    fireEvent.click(chooseButtons()[0]!);
    await flush();
    act(() => openOther());
    await flush();
    const input = screen.getByRole("textbox", { name: "Search Ether" });
    input.focus();
    const reached = vi.fn();
    document.addEventListener("keydown", reached);
    try {
      fireEvent.keyDown(input, { key: "Escape" });
    } finally {
      document.removeEventListener("keydown", reached);
    }
    await flush();
    expect(reached).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole("textbox", { name: "Search Ether" })).toBeNull();
  });

  it("is still the picker's when focus is on nothing at all", async () => {
    const outer = vi.fn();
    fakeApi({ [`GET ${C}`]: () => list() });
    await openPicker(
      <Drawer open stacked onClose={outer} title="Episode">
        <Picker />
      </Drawer>,
    );
    (document.activeElement as HTMLElement | null)?.blur();
    fireEvent.keyDown(document.body, { key: "Escape" });
    await flush();
    expect(pickerOpen()).toBe(false);
    expect(outer).not.toHaveBeenCalled();
  });
});

describe("the outcomes of the picker's title read against the block's own read", () => {
  // [name, answer, what the block's own read shows, what the picker's read does]
  const outcomes: [string, () => Response | object, string, "kept" | "closed" | string][] = [
    ["kept", () => ({ keeps: [kept()] }), "", "kept"],
    ["not kept (404)", () => fail(404, "not_found"), "Not kept", "closed"],
    ["not visible (403)", () => fail(403, "admins_forbidden"), "hidden", "closed"],
    ["not visible (400)", () => fail(400, "kind_not_supported"), "hidden", "closed"],
    [
      "Keep unavailable (503)",
      () => fail(503, "keep_unavailable"),
      "hidden",
      "Keep is not available on this server.",
    ],
    [
      "Keep upgrading (503)",
      () => fail(503, "keep_upgrading"),
      "Keep is finishing an upgrade. Try again shortly.",
      "Keep is finishing an upgrade. Try again shortly.",
    ],
    [
      "a server error (500)",
      () => fail(500, "boom"),
      "Could not read whether this title is kept.",
      "Could not refresh this title. Try again.",
    ],
  ];
  for (const [name, answer, own, picker] of outcomes) {
    it(`own read: ${name}`, async () => {
      as(["sources.view", "sources.manage"]);
      fakeApi({ [`GET /kept/${KEY}`]: answer });
      renderRouted(<KeepControl titleKey={KEY} name="Film" />);
      await flush();
      const region = screen.queryByRole("region", { name: "Keep" });
      if (own === "hidden") expect(region).toBeNull();
      else if (own === "") expect(region).toHaveTextContent("Pick a release");
      else expect(region).toHaveTextContent(own);
    });
    it(`picker's read: ${name}`, async () => {
      as(["sources.view", "sources.manage"]);
      let first = true;
      fakeApi({
        [`GET /kept/${KEY}`]: () => {
          if (first) {
            first = false;
            return { keeps: [kept()] };
          }
          return answer();
        },
        [`GET ${C}`]: () => list(),
      });
      renderRouted(<KeepControl titleKey={KEY} name="Film" />);
      await flush();
      fireEvent.click(within(block()).getByRole("button", { name: "Pick a release" }));
      await flush();
      await flush();
      await flush();
      if (picker === "kept") {
        expect(pickerOpen()).toBe(true);
        expect(chooseButtons()).toHaveLength(2);
      } else if (picker === "closed") {
        expect(pickerOpen()).toBe(false);
      } else {
        // A failure: the drawer stays, says why, offers nothing; the block keeps its row.
        expect(pickerOpen()).toBe(true);
        expect(dialog()).toHaveTextContent(picker);
        expect(chooseButtons()).toHaveLength(0);
        expect(block()).toHaveTextContent("Pick a release");
      }
    });
  }
});
