import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { buildCatalog } from "../mock/data";
import { refusedCopyLine, type KeptTitleRow } from "../lib/keptTitle";
import { releaseTitleHref } from "../pages/libraries/browser/releaseTitleHref";
import type { FakeOptions } from "../mock/server";
import { calls } from "./harness";
import { admins } from "./kept-lists-server";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 4000 };
const movie = buildCatalog().filter((title) => title.type === "movie")[3]!;
const refused = (state: string, more: Partial<KeptTitleRow> = {}): KeptTitleRow => ({
  state,
  loss: { cause: "refused" },
  ...more,
});
const LOOKING = "The kept copy is blocked. Ether is looking for another.";
const list = () => screen.findByRole("region", { name: "What Ether would play" }, WAIT);

/** The title's releases, with what the server says of the kept title each time it is asked. */
function open(answer: () => unknown, opts: FakeOptions = {}) {
  return renderAppWith(
    releaseTitleHref(movie.key),
    (method, path) => (method === "GET" && path === `/kept/${movie.key}` ? answer() : undefined),
    { problemsEmpty: true, ...opts },
  ).fake;
}
/** Every request made so far has its answer, and the page has drawn it. */
const answered = () =>
  act(async () => {
    const all = vi.mocked(fetch).mock.results.map(({ value }) => value as Promise<Response>);
    await Promise.allSettled(all.map(async (one) => (await one).clone().text()));
  });
const kept = (row: KeptTitleRow, enabled = true) => ({ enabled, keeps: [{ titles: [row] }] });

const passes = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

describe("A kept copy that is blocked", () => {
  afterEach(() => void vi.useRealTimers());

  it("is said above the releases once it is blocked, and no more when it is let in", async () => {
    let row = refused("not-held/looking-another");
    delete row.loss;
    row.state = "ready";
    const fake = open(() => kept(row));
    const region = await list();
    await screen.findByText("Plays first", {}, WAIT);
    expect(within(region).queryByText(/The kept copy is blocked/)).toBeNull();
    const before = calls(fake, "GET", `/kept/${movie.key}`).length;
    expect(before).toBe(1);

    row = refused("not-held/looking-another");
    const actions = screen.getAllByRole("button", { name: /^Actions for / })[0]!;
    const release = actions.getAttribute("aria-label")!;
    fireEvent.click(actions);
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Block/ }));
    const ask = await screen.findByRole("dialog", { name: "Block this release?" });
    fireEvent.change(within(ask).getByLabelText("Reason"), { target: { value: "bad encode" } });
    fireEvent.click(within(ask).getByRole("button", { name: "Block" }));
    const line = await screen.findByText(LOOKING, {}, WAIT);
    expect(line.closest(".catalog-notice")!.querySelector("button")).toBeNull();

    row = { state: "ready" };
    fireEvent.click(screen.getByRole("button", { name: release }));
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Unblock/ }));
    await waitFor(() => expect(screen.queryByText(LOOKING)).toBeNull(), WAIT);
  });

  it("is said although the server compares a moment after the block", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let blocked = 0; // how often it was asked since
    const ready = { state: "ready" };
    const fake = open(() =>
      kept(blocked && blocked++ > 1 ? refused("not-held/looking-another") : ready),
    );
    await screen.findByText("Plays first", {}, WAIT);
    await answered();
    blocked = 1;
    const before = calls(fake, "GET", `/kept/${movie.key}`).length;
    fireEvent.click(screen.getAllByRole("button", { name: /^Actions for / })[0]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Block/ }));
    const ask = await screen.findByRole("dialog", { name: "Block this release?" });
    fireEvent.change(within(ask).getByLabelText("Reason"), { target: { value: "bad encode" } });
    fireEvent.click(within(ask).getByRole("button", { name: "Block" }));
    await waitFor(
      () => expect(calls(fake, "GET", `/kept/${movie.key}`)).toHaveLength(before + 1),
      WAIT,
    );
    await answered();
    expect(screen.queryByText(LOOKING)).toBeNull();
    await passes(2_000);
    await screen.findByText(LOOKING, {}, WAIT);
  });

  it("is asked for every 30 seconds, and only while there is one", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let row: KeptTitleRow = { state: "ready" };
    const fake = open(() => kept(row));
    const asked = () => calls(fake, "GET", `/kept/${movie.key}`).length;
    await screen.findByText("Plays first", {}, WAIT);
    await answered();
    await passes(300_000);
    expect(asked()).toBe(1);
    row = refused("not-held/looking-another");
    fireEvent.focus(window);
    await screen.findByText(LOOKING, {}, WAIT);
    row = { state: "ready" };
    await passes(31_000);
    await waitFor(() => expect(screen.queryByText(LOOKING)).toBeNull(), WAIT);
    expect(asked()).toBe(3);
  });

  it("is seen after a new search", async () => {
    let row: KeptTitleRow = { state: "ready" };
    open(() => kept(row));
    await screen.findByText("Plays first", {}, WAIT);
    await answered();
    row = refused("not-held/looking-another"); // blocked somewhere else
    fireEvent.click(screen.getByRole("button", { name: "Search again" }));
    await screen.findByText(LOOKING, {}, WAIT);
  });

  it("is seen when the window gets the focus", async () => {
    let row: KeptTitleRow = { state: "ready" };
    open(() => kept(row));
    await screen.findByText("Plays first", {}, WAIT);
    await answered();
    row = refused("not-held/looking-another");
    fireEvent.focus(window);
    await screen.findByText(LOOKING, {}, WAIT);
  });

  it("goes when a pin lifts the block", async () => {
    let row = refused("not-held/looking-another");
    open(() => kept(row));
    await screen.findByText(LOOKING, {}, WAIT);
    row = { state: "ready" };
    fireEvent.click(screen.getAllByRole("button", { name: /^Actions for / })[0]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: /^Pin to this title/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Pin release" }, WAIT));
    await waitFor(() => expect(screen.queryByText(LOOKING)).toBeNull(), WAIT);
  });

  it("goes when a pin by its hash lifts the block", async () => {
    let row = refused("not-held/looking-another");
    open(() => kept(row));
    await screen.findByText(LOOKING, {}, WAIT);
    row = { state: "ready" };
    fireEvent.click(screen.getByRole("button", { name: "Pin by info hash" }));
    const drawer = await screen.findByRole("dialog", { name: "Pin by info hash" });
    fireEvent.change(within(drawer).getByLabelText("Info hash"), {
      target: { value: "deadbeef0123456789abcdef0123456789abcdef" },
    });
    fireEvent.change(within(drawer).getByLabelText("Release name"), {
      target: { value: "Held.Movie.2024.2160p.WEB-DL" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Pin release" }));
    await waitFor(() => expect(screen.queryByText(LOOKING)).toBeNull(), WAIT);
  });

  it.each([
    ["Keep is off", () => kept(refused("not-held/refused"), false)],
    [
      "its copy is gone, and nobody blocked it",
      () => kept({ state: "not-held/waiting", loss: { cause: "gone" } }),
    ],
    [
      "the title is not kept",
      () =>
        new Response(JSON.stringify({ error: { code: "not_kept", message: "no" } }), {
          status: 404,
        }),
    ],
  ])("is not said while %s", async (_, answer) => {
    const fake = open(answer);
    await list();
    await waitFor(() => expect(calls(fake, "GET", `/kept/${movie.key}`)).toHaveLength(1));
    await answered();
    expect(screen.queryByText(/The kept copy is blocked/)).toBeNull();
  });

  it("asks nothing for somebody who may not see kept titles", async () => {
    const fake = open(() => kept(refused("not-held/refused")), admins("library.view"));
    await screen.findByRole("main", {}, WAIT);
    await answered();
    expect(calls(fake, "GET", "/kept/")).toHaveLength(0);
  });

  it("says what it waits for", () => {
    const now = new Date("2030-01-01T00:00:00Z");
    const at = "2030-01-01T05:00:00Z";
    for (const [row, want] of [
      [refused("not-held/looking"), "Ether is looking for another."],
      [refused("not-held/downloading"), "Another one is downloading."],
      [
        refused("not-held/adds-off", { loss: { cause: "refused", waits: "adds-off", nextAt: at } }),
        "No account can take another one now.",
      ],
      [refused("not-held/no-release", { nextAt: at }), "No other release was found yet."],
      [refused("needs-you/nothing-added"), "No other release could be added."],
      [
        refused("not-held/refused", { loss: { cause: "refused", waits: "auto-off", nextAt: at } }),
        "Nothing is looking for another one now.",
      ],
      [refused("not-held/refused"), "Ether will look for another."],
      [
        refused("not-held/waiting", { loss: { cause: "refused", waits: "its-turn", nextAt: at } }),
        "Ether looks for another in 5 hours.",
      ],
      [
        refused("not-held/waiting", { nextAt: "2029-12-31T00:00:00Z" }),
        "Ether will look for another.",
      ],
    ] as const)
      expect(refusedCopyLine(row, now)).toBe(`The kept copy is blocked. ${want}`);
  });
});
