import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { keptKeepKey, keptWriteFor, type KeptKeep, type KeptTitle } from "../lib/kept";
import { PlayHistory } from "../pages/activity/History";
import { PlayDrawer } from "../pages/activity/PlayDrawer";
import type { Play, PlayDetail } from "../pages/activity/types";
import { KeepControl } from "../pages/releases/KeepControl";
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

const as = (permissions: string[]) =>
  useAppOptional.mockReturnValue({
    boot: { admins: { id: 2, name: "a", role: { name: "r", permissions } } },
  });

const FILM = "1000000000000101";
const EPISODE = "4000000090010002";

const row = (over: Partial<KeptTitle> = {}): KeptTitle => ({
  key: FILM,
  state: "not-held/looking",
  working: false,
  found: false,
  unverified: false,
  ...over,
});

const kept = (over: Partial<KeptTitle> = {}, keep: Partial<KeptKeep> = {}): KeptKeep => ({
  keepId: 1,
  key: FILM,
  mine: true,
  keptByOthers: false,
  title: "Film",
  year: 2001,
  titles: [row(over)],
  ...keep,
});

function later() {
  let release!: (v: Response | object) => void;
  const promise = new Promise<Response | object>((r) => (release = r));
  return { promise, release };
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const fail = (status: number, code: string) => json({ error: { code, message: code } }, status);

/** A fake API: answers by "METHOD /path"; a title nobody keeps answers 404. */
function fakeApi(answers: Record<string, () => Response | object | Promise<Response | object>>) {
  const log: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), "http://localhost");
      const path = url.pathname.replace(/^\/ether\/api/, "");
      const method = (init?.method ?? "GET").toUpperCase();
      log.push(`${method} ${path}${url.search}`);
      const answer = answers[`${method} ${path}`];
      if (answer) {
        const out = await answer();
        return out instanceof Response ? out : json(out);
      }
      if (path.startsWith("/kept/")) return fail(404, "not_found");
      return json({});
    }),
  );
  return { log, answers, kept: () => log.filter((l) => l.includes("/kept")) };
}

async function flush(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

const section = () => screen.getByRole("region", { name: "Keep" });

describe("which titles can be kept", () => {
  // One row per rule of the server's keptKey (internal/admin/kept.go:74-83):
  // core.ParseRatingKey (internal/core/ratingkey.go:547) parses with
  // strconv.ParseInt base 10, then RatingKey.Valid (ratingkey.go:523) and
  // RatingKey.Kind (ratingkey.go:447). The answer is the key sent, or null.
  it.each([
    ["film", FILM, FILM],
    ["allocated film (kind 1)", "1900000000000005", "1900000000000005"],
    ["episode", EPISODE, EPISODE],
    ["first allocated episode (Kind, :451)", "9007199000000001", "9007199000000001"],
    ["last allocated episode (Kind, :451)", "9007199249999999", "9007199249999999"],
    ["just below the allocated episodes", "9007199000000000", null],
    ["just above the allocated episodes", "9007199250000000", null],
    ["film with no payload (Valid, :526)", "1000000000000000", null],
    ["episode with no payload (Valid, :526)", "4000000000000000", null],
    ["show (keptKey kind check)", "2000000000000009", null],
    ["season (keptKey kind check)", "3000000000090001", null],
    ["collection", "5000000000000010", null],
    ["local or plugin item", "9000000000000042", null],
    ["pre-roll attempt (Kind, :448)", "998000000000005", null],
    ["leading zeros (ParseInt)", "0001000000000000101", FILM],
    ["plus sign (ParseInt)", "+1000000000000101", FILM],
    ["minus sign (keptKey k <= 0)", "-1000000000000101", null],
    ["zero (keptKey k <= 0)", "0", null],
    ["above int64 (ParseInt range)", "9223372036854775808", null],
    ["not a number (ParseInt)", "abc", null],
    ["inner space (ParseInt)", "1000 000000000101", null],
    ["empty (ParseInt)", "", null],
  ])("%s", (_, key, want) => {
    expect(keptKeepKey(key)).toBe(want);
  });
});

describe("the Keep control", () => {
  beforeEach(() => {
    useAppOptional.mockReturnValue(null);
    vi.mocked(confirmDialog).mockClear();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    vi.setSystemTime(new Date("2026-12-20T12:00:00Z"));
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("holds its first line while reading, then offers Keep on a title nobody keeps", async () => {
    const slow = later();
    const api = fakeApi({ [`GET /kept/${FILM}`]: () => slow.promise });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(within(section()).getByRole("status", { name: "Loading" })).toBeInTheDocument();
    slow.release(fail(404, "not_found"));
    await flush();
    expect(section()).toHaveTextContent("Not kept");
    expect(screen.getByRole("button", { name: "Keep" })).toBeEnabled();
    expect(api.kept()).toEqual([`GET /kept/${FILM}`]);
  });

  it("reads once and never again while it stays open", async () => {
    const api = fakeApi({ [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ working: true })] }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Looking for a release.");
    await flush(15 * 60_000);
    expect(api.kept()).toHaveLength(1);
  });

  it.each([
    ["show", "2000000000000009"],
    ["season", "3000000000090001"],
    ["plugin item", "9000000000000042"],
  ])("draws nothing and asks nothing on a %s", async (_, key) => {
    const api = fakeApi({});
    renderRouted(<KeepControl titleKey={key} name="Show" />);
    await flush();
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
    expect(api.kept()).toHaveLength(0);
  });

  it("draws nothing and asks nothing without Sources access", async () => {
    as(["library.view"]);
    const api = fakeApi({});
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
    expect(api.kept()).toHaveLength(0);
  });

  it.each([
    ["no access", 403, "forbidden"],
    ["Keep off on this server", 503, "keep_unavailable"],
  ])("collapses when the read says %s", async (_, status, code) => {
    fakeApi({ [`GET /kept/${FILM}`]: () => fail(status, code) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
  });

  it("says a read failed and reads again on Try again", async () => {
    const api = fakeApi({ [`GET /kept/${FILM}`]: () => fail(503, "keep_upgrading") });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Keep is finishing an upgrade. Try again shortly.");
    api.answers[`GET /kept/${FILM}`] = () => ({ keeps: [kept({ state: "ready" })] });
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await flush();
    expect(section()).toHaveTextContent("Ready");
    expect(api.kept()).toHaveLength(2);
  });

  it("keeps Try again busy until its read returns and sends one read per press", async () => {
    const api = fakeApi({ [`GET /kept/${FILM}`]: () => fail(500, "internal") });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    const slow = later();
    api.answers[`GET /kept/${FILM}`] = () => slow.promise;
    const again = screen.getByRole("button", { name: "Try again" });
    fireEvent.click(again);
    await flush();
    expect(again).toBeDisabled();
    fireEvent.click(again);
    await flush(1000);
    expect(api.kept()).toHaveLength(2);
    slow.release(fail(404, "not_found"));
    await flush();
    expect(section()).toHaveTextContent("Not kept");
  });

  it("says an upgrade refusal once when the read after it is refused too", async () => {
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => fail(503, "keep_upgrading") });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    api.answers[`GET /kept/${FILM}`] = () => fail(503, "keep_upgrading");
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(
      within(section()).getAllByText("Keep is finishing an upgrade. Try again shortly."),
    ).toHaveLength(1);
  });

  it("shows the caller's own keep with its state, Stop keeping and the Kept page link", async () => {
    fakeApi({
      [`GET /kept/${FILM}`]: () => ({
        keeps: [
          kept(
            {
              state: "ready",
              places: [{ service: "Real-Debrid" }],
              confirmedAt: "2026-12-19T10:00:00Z",
            },
            { keptByOthers: true },
          ),
        ],
      }),
    });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Ready");
    expect(section()).toHaveTextContent(/On Real-Debrid\. Last confirmed/);
    expect(section()).toHaveTextContent("Someone else keeps it too");
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "View on the Kept page" })).toHaveAttribute(
      "href",
      `/releases/kept?title=${FILM}`,
    );
  });

  it("shows a keep that is someone else's without Stop keeping or Keep, with the picker", async () => {
    as(["sources.view", "sources.manage"]);
    fakeApi({
      [`GET /kept/${FILM}`]: () => ({
        keeps: [kept({ state: "needs-you/nothing-added" }, { mine: false })],
      }),
    });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Needs you");
    expect(section()).toHaveTextContent("Kept by someone else");
    expect(section()).toHaveTextContent("No release could be added.");
    // A manager may pick a release on any kept title, as on the Kept page.
    expect(
      within(section())
        .queryAllByRole("button")
        .map((b) => b.textContent?.trim()),
    ).toEqual(["Pick a release"]);
    expect(screen.getByRole("link", { name: "View on the Kept page" })).toBeInTheDocument();
  });

  it("shows a view-only user the state as text with the link and no button", async () => {
    as(["sources.view"]);
    fakeApi({ [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "not-held/adds-off" })] }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Not held yet");
    expect(section()).toHaveTextContent("Adds are off on this server.");
    expect(within(section()).queryByRole("button")).toBeNull();
    expect(screen.getByRole("link", { name: "View on the Kept page" })).toBeInTheDocument();
  });

  it("shows a view-only user a title nobody keeps as text only", async () => {
    as(["sources.view"]);
    fakeApi({});
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    expect(section()).toHaveTextContent("Not kept");
    expect(within(section()).queryByRole("button")).toBeNull();
  });

  it("keeps in one press, stays busy until the reread, then shows the state it read", async () => {
    const slow = later();
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => ({ keepId: 1, key: FILM }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    api.answers[`GET /kept/${FILM}`] = () => slow.promise;
    const keep = screen.getByRole("button", { name: "Keep" });
    fireEvent.click(keep);
    await flush();
    expect(keep).toBeDisabled();
    fireEvent.click(keep);
    await flush(2000);
    expect(api.log.filter((l) => l.startsWith("PUT"))).toHaveLength(1);
    slow.release({ keeps: [kept({ state: "not-held/adds-off" })] });
    await flush();
    expect(section()).toHaveTextContent("Not held yet");
    // Adds off is the state after keeping, not a failure.
    expect(section()).toHaveTextContent("Adds are off on this server.");
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeEnabled();
  });

  it("says the keep went through when the reread fails, and reads again on Try again", async () => {
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => ({ keepId: 1, key: FILM }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    api.answers[`GET /kept/${FILM}`] = () => fail(500, "internal");
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(section()).toHaveTextContent("Kept. Could not read its state.");
    expect(screen.queryByRole("button", { name: "Keep" })).toBeNull();
    api.answers[`GET /kept/${FILM}`] = () => ({ keeps: [kept({ state: "ready" })] });
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await flush();
    expect(section()).toHaveTextContent("Ready");
  });

  it("gives up on a reread that never answers", async () => {
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => ({ keepId: 1, key: FILM }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    api.answers[`GET /kept/${FILM}`] = () => new Promise<object>(() => {});
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush(21_000);
    expect(section()).toHaveTextContent("Kept. Could not read its state.");
    expect(screen.getByRole("button", { name: "Try again" })).toBeEnabled();
  });

  it.each([
    [404, "not_found", "Ether does not know this title yet."],
    [503, "keep_upgrading", "Keep is finishing an upgrade. Try again shortly."],
  ])("says plainly why a keep was refused (%i %s)", async (status, code, line) => {
    fakeApi({ [`PUT /kept/${FILM}`]: () => fail(status, code) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(section()).toHaveTextContent(line);
    expect(screen.getByRole("button", { name: "Keep" })).toBeEnabled();
  });

  it("asks before Stop keeping, saying nothing is deleted, and does nothing when declined", async () => {
    vi.mocked(confirmDialog).mockResolvedValueOnce(false);
    const api = fakeApi({ [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" })] }) });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(confirmDialog).toHaveBeenCalledWith({
      title: "Stop keeping Film (2001)?",
      message: "Nothing is deleted from your accounts.",
      confirmLabel: "Stop keeping",
    });
    expect(api.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(0);
  });

  it("shows a title nobody keeps any more after Stop keeping", async () => {
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" })] }),
      [`DELETE /kept/${FILM}`]: () => ({ removed: true, stillKept: false }),
    });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    delete api.answers[`GET /kept/${FILM}`];
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(section()).toHaveTextContent("Not kept");
    expect(screen.getByRole("button", { name: "Keep" })).toBeEnabled();
    expect(api.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(1);
  });

  it("says someone else still keeps it and drops Stop keeping, even if the reread fails", async () => {
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" }, { keptByOthers: true })] }),
      [`DELETE /kept/${FILM}`]: () => ({ removed: true, stillKept: true }),
    });
    renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    const slow = later();
    api.answers[`GET /kept/${FILM}`] = () => slow.promise;
    const stop = screen.getByRole("button", { name: "Stop keeping" });
    fireEvent.click(stop);
    await flush();
    // Busy until the reread settles.
    expect(section()).toHaveTextContent("Someone else still keeps this title.");
    expect(section()).toHaveTextContent("Kept by someone else");
    expect(screen.queryByRole("button", { name: "Stop keeping" })).toBeNull();
    slow.release(fail(500, "internal"));
    await flush();
    expect(section()).toHaveTextContent("Could not read whether this title is kept.");
    api.answers[`GET /kept/${FILM}`] = () => ({
      keeps: [kept({ state: "ready" }, { mine: false })],
    });
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await flush();
    expect(section()).toHaveTextContent("Kept by someone else");
    expect(screen.queryByRole("button", { name: "Stop keeping" })).toBeNull();
    expect(api.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(1);
  });

  it("never shows one title's answer for the next one", async () => {
    const slow = later();
    fakeApi({
      [`GET /kept/${FILM}`]: () => slow.promise,
      [`GET /kept/${EPISODE}`]: () => fail(404, "not_found"),
    });
    const view = renderRouted(<KeepControl titleKey={FILM} name="Film" />);
    await flush();
    view.rerender(
      <MemoryRouter>
        <KeepControl titleKey={EPISODE} name="Episode" />
      </MemoryRouter>,
    );
    await flush();
    slow.release({ keeps: [kept({ state: "ready" })] });
    await flush();
    expect(section()).toHaveTextContent("Not kept");
    expect(section()).not.toHaveTextContent("Ready");
  });
});

describe("the Keep control across titles, views and refusals", () => {
  beforeEach(() => {
    useAppOptional.mockReturnValue(null);
    vi.mocked(confirmDialog).mockClear();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    vi.setSystemTime(new Date("2026-12-20T12:00:00Z"));
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });
  const at = (k: string) => (
    <MemoryRouter>
      <KeepControl titleKey={k} name="Title" />
    </MemoryRouter>
  );

  it("does nothing to the next title when a keep for the last one finishes", async () => {
    const put = later();
    const api = fakeApi({
      [`PUT /kept/${FILM}`]: () => put.promise,
      [`GET /kept/${EPISODE}`]: () => ({
        keeps: [kept({ key: EPISODE, state: "ready" }, { key: EPISODE })],
      }),
    });
    const view = render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    view.rerender(at(EPISODE));
    await flush();
    expect(section()).toHaveTextContent("Ready");
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeEnabled();
    const before = api.log.length;
    put.release({ keepId: 1, key: FILM });
    await flush(1000);
    expect(api.log.slice(before)).toEqual([]);
    expect(section()).toHaveTextContent("Ready");
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeEnabled();
  });

  it.each([
    ["the title changes", "change"],
    ["the block closes", "close"],
  ])("does not delete when %s while the confirmation is open", async (_, how) => {
    const answer = later();
    vi.mocked(confirmDialog).mockImplementationOnce(
      () => answer.promise as unknown as Promise<boolean>,
    );
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" })] }),
      [`DELETE /kept/${FILM}`]: () => ({ removed: true, stillKept: false }),
    });
    const view = render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    if (how === "change") view.rerender(at(EPISODE));
    else view.unmount();
    await flush();
    answer.release(true as unknown as object);
    await flush(1000);
    expect(api.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(0);
  });

  it("waits for a keep still in flight when the title is opened again, and keeps once", async () => {
    const put = later();
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => put.promise });
    const first = render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    first.unmount();
    render(at(FILM));
    await flush();
    expect(screen.queryByRole("button", { name: "Keep" })).toBeNull();
    expect(api.log.filter((l) => l === `GET /kept/${FILM}`)).toHaveLength(1);
    api.answers[`GET /kept/${FILM}`] = () => ({ keeps: [kept({ state: "not-held/looking" })] });
    put.release({ keepId: 1, key: FILM });
    await flush();
    expect(section()).toHaveTextContent("Not held yet");
    expect(api.log.filter((l) => l.startsWith("PUT"))).toHaveLength(1);
  });

  it("gives up on a keep that never answers, frees the title and shows what is true", async () => {
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => new Promise<object>(() => {}) });
    render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(keptWriteFor(FILM)).toBeDefined();
    // Another view of the same title waits for the write instead of offering Keep.
    render(at(FILM));
    await flush();
    expect(screen.getAllByRole("status", { name: "Loading" })).toHaveLength(1);
    api.answers[`GET /kept/${FILM}`] = () => ({ keeps: [kept({ state: "not-held/looking" })] });
    await flush(20_000);
    expect(keptWriteFor(FILM)).toBeUndefined();
    const [open, fresh] = screen.getAllByRole("region", { name: "Keep" });
    expect(open).toHaveTextContent("Not held yet");
    expect(open).toHaveTextContent("Keep could not finish that. Try again.");
    expect(within(open!).getByRole("button", { name: "Stop keeping" })).toBeEnabled();
    expect(fresh).toHaveTextContent("Not held yet");
    expect(within(fresh!).getByRole("button", { name: "Stop keeping" })).toBeEnabled();
    expect(api.log.filter((l) => l.startsWith("PUT"))).toHaveLength(1);
  });

  it("gives up on a stop that never answers and shows what is true", async () => {
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" })] }),
      [`DELETE /kept/${FILM}`]: () => new Promise<object>(() => {}),
    });
    render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeDisabled();
    await flush(20_000);
    expect(keptWriteFor(FILM)).toBeUndefined();
    expect(section()).toHaveTextContent("Ready");
    expect(section()).toHaveTextContent("Keep could not finish that. Try again.");
    expect(screen.getByRole("button", { name: "Stop keeping" })).toBeEnabled();
    expect(api.log.filter((l) => l.startsWith("DELETE"))).toHaveLength(1);
  });

  it.each([
    ["a manager", ["sources.view", "sources.manage"]],
    ["a viewer", ["sources.view"]],
  ])("reserves the row below the state line while reading for %s", async (_, permissions) => {
    as(permissions);
    fakeApi({ [`GET /kept/${FILM}`]: () => new Promise<object>(() => {}) });
    render(at(FILM));
    await flush();
    // The state line and the row under it (buttons or the Kept page link).
    expect(screen.getByRole("status", { name: "Loading" }).children).toHaveLength(2);
  });

  it("reads the key as the server would and asks with it written plainly", async () => {
    const api = fakeApi({});
    render(at(`+0${FILM}`));
    await flush();
    expect(api.kept()).toEqual([`GET /kept/${FILM}`]);
  });

  it("collapses when the server calls the key invalid", async () => {
    fakeApi({ [`GET /kept/${FILM}`]: () => fail(400, "invalid_request") });
    render(at(FILM));
    await flush();
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
  });

  it("says only that the caller no longer keeps it when Stop keeping finds nothing of theirs", async () => {
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" }, { keptByOthers: true })] }),
      [`DELETE /kept/${FILM}`]: () => fail(404, "not_found"),
    });
    render(at(FILM));
    await flush();
    api.answers[`GET /kept/${FILM}`] = () => ({
      keeps: [kept({ state: "ready" }, { mine: false })],
    });
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(section()).toHaveTextContent("Kept by someone else");
    expect(section()).toHaveTextContent("You no longer keep this title.");
    expect(section()).not.toHaveTextContent("This title is no longer kept.");
  });

  it("adds nothing when Stop keeping finds the title not kept at all", async () => {
    const api = fakeApi({
      [`GET /kept/${FILM}`]: () => ({ keeps: [kept({ state: "ready" })] }),
      [`DELETE /kept/${FILM}`]: () => fail(404, "not_found"),
    });
    render(at(FILM));
    await flush();
    delete api.answers[`GET /kept/${FILM}`];
    fireEvent.click(screen.getByRole("button", { name: "Stop keeping" }));
    await flush();
    expect(section()).toHaveTextContent("Not kept");
    expect(section()).not.toHaveTextContent("no longer");
  });

  it("says a failed keep in its own words, not the server's", async () => {
    fakeApi({
      [`PUT /kept/${FILM}`]: () =>
        json(
          { error: { code: "keep_failed", message: "Could not complete the Keep request." } },
          500,
        ),
    });
    render(at(FILM));
    await flush();
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(section()).toHaveTextContent("Keep could not finish that. Try again.");
    expect(section()).not.toHaveTextContent("Could not complete the Keep request.");
  });

  it("is not a toggle and says a new state politely", async () => {
    const api = fakeApi({ [`PUT /kept/${FILM}`]: () => ({ keepId: 1, key: FILM }) });
    render(at(FILM));
    await flush();
    expect(screen.getByRole("button", { name: "Keep" })).not.toHaveAttribute("aria-pressed");
    api.answers[`GET /kept/${FILM}`] = () => ({ keeps: [kept({ state: "not-held/adds-off" })] });
    fireEvent.click(screen.getByRole("button", { name: "Keep" }));
    await flush();
    expect(screen.getByText("Adds are off on this server.").closest("[aria-live]")).toHaveAttribute(
      "aria-live",
      "polite",
    );
  });
});

function makePlay(n: number, over: Partial<Play> = {}): Play {
  return {
    id: `play-${n}`,
    userId: 7,
    username: "Sam",
    title: `Film ${n}`,
    ratingKey: 1e15 + n,
    device: "Apple TV",
    platform: "tvOS",
    decision: "directplay",
    deliveryKind: "direct-play",
    started: 1_760_000_000 + n,
    ended: 1_760_003_600 + n,
    bytes: 1,
    watchedMs: 3_600_000,
    startMs: 1400,
    completed: true,
    failovers: 0,
    error: "",
    ...over,
  };
}

describe("Keep in the play history", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("asks nothing about Keep for a long history", async () => {
    const api = fakeApi({});
    const rows = Array.from({ length: 50 }, (_, i) => makePlay(i + 1));
    render(
      <MemoryRouter>
        <PlayHistory
          toolbar={null}
          history={rows}
          query=""
          totals={{ plays: 50, uniqueViewers: 1, watchedMs: 1, completed: 50 }}
          error={null}
          onRetry={() => {}}
        />
      </MemoryRouter>,
    );
    // The newest twenty are on the first page.
    expect(await screen.findByText("Film 50")).toBeInTheDocument();
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50));
    });
    expect(api.kept()).toHaveLength(0);
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
  });

  const detail = (over: Partial<Play> = {}): PlayDetail => ({
    ...makePlay(3, over),
    measured: true,
    durationMs: 6_000_000,
    startMs: 1800,
    bufferEvents: 0,
    bufferMs: 0,
    failed: false,
    reasonDetail: "",
    origin: "",
    release: "",
    remote: false,
    switches: 0,
  });

  it("reads one title's keep when its entry is opened", async () => {
    const key = String(1e15 + 3);
    const api = fakeApi({
      "GET /stats/plays/play-3": () => detail(),
      [`POST /catalog/title/${key}`]: () => ({ key, type: "movie", title: "Film 3" }),
      [`GET /kept/${key}`]: () => ({ keeps: [kept({ key, state: "ready" }, { key })] }),
    });
    render(
      <MemoryRouter>
        <PlayDrawer id="play-3" showKeep onClose={() => {}} />
      </MemoryRouter>,
    );
    const region = await screen.findByRole("region", { name: "Keep" }, { timeout: 4000 });
    expect(await within(region).findByText("Ready", {}, { timeout: 4000 })).toBeInTheDocument();
    expect(api.kept()).toEqual([`GET /kept/${key}`]);
  });

  it("holds the Keep block's place before the title's details arrive", async () => {
    // A key no earlier test loaded: title details are cached per key.
    const key = String(1e15 + 4);
    const api = fakeApi({
      "GET /stats/plays/play-3": () => detail({ ratingKey: 1e15 + 4 }),
      [`POST /catalog/title/${key}`]: () => new Promise<object>(() => {}),
      [`GET /kept/${key}`]: () => ({ keeps: [kept({ key, state: "ready" }, { key })] }),
    });
    render(
      <MemoryRouter>
        <PlayDrawer id="play-3" showKeep onClose={() => {}} />
      </MemoryRouter>,
    );
    const region = await screen.findByRole("region", { name: "Keep" }, { timeout: 4000 });
    expect(await within(region).findByText("Ready", {}, { timeout: 4000 })).toBeInTheDocument();
    expect(api.kept()).toEqual([`GET /kept/${key}`]);
  });

  it("offers no Keep on a plugin item's entry", async () => {
    const api = fakeApi({
      "GET /stats/plays/play-3": () =>
        detail({ ratingKey: 9_000_000_000_000_042, pluginItem: true }),
    });
    render(
      <MemoryRouter>
        <PlayDrawer id="play-3" showKeep onClose={() => {}} />
      </MemoryRouter>,
    );
    await screen.findByRole("dialog", {}, { timeout: 4000 });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50));
    });
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
    expect(api.kept()).toHaveLength(0);
  });

  it("offers no Keep on a live TV entry or outside the history", async () => {
    const key = String(1e15 + 3);
    const api = fakeApi({
      "GET /stats/plays/play-3": () => detail({ channelId: "c1", channelName: "News" }),
      [`POST /catalog/title/${key}`]: () => ({ key, type: "movie", title: "Film 3" }),
    });
    const view = render(
      <MemoryRouter>
        <PlayDrawer id="play-3" showKeep onClose={() => {}} />
      </MemoryRouter>,
    );
    await screen.findByRole("dialog", {}, { timeout: 4000 });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50));
    });
    view.unmount();
    api.answers["GET /stats/plays/play-3"] = () => detail();
    render(
      <MemoryRouter>
        <PlayDrawer id="play-3" onClose={() => {}} />
      </MemoryRouter>,
    );
    await screen.findByRole("dialog", {}, { timeout: 4000 });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50));
    });
    expect(screen.queryByRole("region", { name: "Keep" })).toBeNull();
    expect(api.kept()).toHaveLength(0);
  });
});
