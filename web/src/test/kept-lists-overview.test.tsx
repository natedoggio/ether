import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeptList } from "../lib/keptLists";
import type { FakeOptions } from "../mock/server";
import { calls } from "./harness";
import { admins, hold, keptListsServer, listed as row, polls, refuse } from "./kept-lists-server";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 6000 };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const listed = (id: number, over: Partial<KeptList> = {}) =>
  row({ id, source: `collection:${id}`, name: `List ${id}`, ...over });
const server = (lists: KeptList[]) => keptListsServer(...lists);
const open = (s: ReturnType<typeof server>, opts: FakeOptions = {}) =>
  renderAppWith("/releases/pinned", s.route, { problemsEmpty: true, ...opts });
const overviewButton = () => screen.queryByRole("button", { name: /Kept lists|lists? asks?$/ });
const button = (name: string | RegExp) => screen.findByRole("button", { name }, WAIT);
/** Opens the overview, then one list in it. */
async function openList(overview: string, name: RegExp) {
  fireEvent.click(await button(overview));
  fireEvent.click(await button(name));
  return screen.findByRole("dialog", { name: /^(Kept|Keep) titles$/ }, WAIT);
}

describe("the overview of kept lists", () => {
  it("has the lists that ask first, then the others, then what is off", async () => {
    open(
      server([
        listed(1, {
          source: "collection:1",
          on: false,
          titles: { leaving: 214, left: 6, stopped: 3 },
        }),
        listed(2, { source: "watchlist:2", name: "Alex" }),
        listed(3, { titles: { kept: 1, asking: 30 } }),
        listed(4, {
          name: undefined,
          trouble: "never-read",
          versions: ["household", "v_9"],
          versionsGone: [{ id: "v_9", name: "Attic" }],
        }),
        listed(5, { on: false, titles: {} }),
      ]),
    );
    fireEvent.click(await button("1 list asks"));
    const panel = await screen.findByRole("dialog", { name: "Kept lists" }, WAIT);
    const rows = within(panel).getAllByRole("listitem");
    expect(rows.map((row) => row.textContent)).toEqual([
      "List 3Asks about 30 titles",
      "Watchlist of Alex214 kept · 36 waiting",
      "Collection 4214 kept · 36 waitingOne of its lists or accounts was never read completely.Chosen for this list, but not given to new titles any more: Attic.",
      "List 1214 leaving · 6 left the list · 3 stopped by hand",
    ]);
    expect(
      within(within(panel).getByRole("region", { name: "Off" })).getAllByRole("listitem"),
    ).toHaveLength(1);
  });

  it("counts the lists that are on while none asks", async () => {
    open(server([listed(1), listed(2), listed(3, { on: false, titles: { left: 1 } })]));
    expect(await button("Kept lists (2)")).toBeInTheDocument();
  });

  it.each([
    ["there is no list", listed(5, { on: false, titles: {} }), undefined],
    ["it may not be read", listed(1), () => refuse(403, "forbidden")],
    ["Keep is not on this server", listed(1), () => refuse(503, "keep_unavailable")],
  ])("shows nothing while %s, and does not ask on without Keep", async (_, list, read) => {
    const s = server([list]);
    s.at.read = read;
    const poll = polls();
    const { fake } = open(s);
    const { held } = hold((_, path) => path === "/kept-lists");
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    await act(async () => held[0]!.deliver());
    expect(overviewButton()).toBeNull();
    const before = calls(fake, "GET", "/kept-lists").length;
    // The next read fails: that is no reason to offer it.
    s.at.read ??= () => refuse(502, "bad_gateway");
    act(() => poll(30_000));
    if (read) expect(calls(fake, "GET", "/kept-lists")).toHaveLength(before);
    else {
      await waitFor(() => expect(held).toHaveLength(2), WAIT);
      await act(async () => held[1]!.deliver());
    }
    expect(overviewButton()).toBeNull();
  });

  it("shows nothing and asks nothing without the permission for Sources", async () => {
    const { fake } = open(server([listed(1)]), admins("viewers.manage", "library.view"));
    await screen.findByRole("main", {}, WAIT);
    await act(() => new Promise((done) => setTimeout(done, 50)));
    expect(overviewButton()).toBeNull();
    expect(calls(fake, "GET", "/kept-lists")).toHaveLength(0);
  });

  it("says why it has nothing any more while it is open", async () => {
    const s = server([listed(1)]);
    const poll = polls();
    open(s);
    fireEvent.click(await button("Kept lists (1)"));
    const panel = await screen.findByRole("dialog", { name: "Kept lists" }, WAIT);
    await within(panel).findByRole("button", { name: /^List 1/ }, WAIT);
    s.at.read = () => refuse(403, "forbidden");
    act(() => poll(30_000));
    await within(panel).findByText("Your permissions do not allow this.", {}, WAIT);
    expect(within(panel).queryByRole("button", { name: /^List 1/ })).toBeNull();
  });

  it("closes the list in it when it is closed", async () => {
    open(server([listed(1)]));
    await openList("Kept lists (1)", /^List 1/);
    const panels = screen.getAllByRole("dialog", { hidden: true });
    const outer = panels.find((panel) => within(panel).queryByText("Kept lists"))!;
    fireEvent.click(within(outer).getByRole("button", { name: /Close/, hidden: true }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    fireEvent.click(await button("Kept lists (1)"));
    await screen.findByRole("dialog", { name: "Kept lists" }, WAIT);
    expect(screen.queryByRole("dialog", { name: "Kept titles" })).toBeNull();
  });

  it("says so when it could not be read, and tries again", async () => {
    const s = server([listed(1)]);
    s.at.read = () => refuse(500, "keep_failed");
    open(s);
    fireEvent.click(await button("Kept lists"));
    const again = await button("Try again");
    s.at.read = undefined;
    fireEvent.click(again);
    expect(await button(/^List 1/)).toBeInTheDocument();
  });

  it("reads the lists again when one is closed", async () => {
    const s = server([listed(1), listed(2)]);
    open(s);
    const panel = await openList("Kept lists (2)", /^List 1/);
    s.at.lists = [listed(1, { titles: { kept: 9 } }), listed(2)];
    fireEvent.click(within(panel).getByRole("button", { name: /Close/ }));
    expect(await screen.findByText("9 kept", {}, WAIT)).toBeInTheDocument();
  });
});

describe("the titles behind the numbers", () => {
  it("opens a few and loads more", async () => {
    const { fake } = open(server([listed(1, { titles: { kept: 12 } })]));
    const panel = await openList("Kept lists (1)", /^List 1/);
    expect(calls(fake, "GET", "/kept-lists/1/titles")).toHaveLength(0);
    fireEvent.click(await within(panel).findByRole("button", { name: /^Kept/ }, WAIT));
    await within(panel).findByText("The Signal of 12", {}, WAIT);
    fireEvent.click(within(panel).getByRole("button", { name: "Load more" }));
    await within(panel).findByText("Film 11", {}, WAIT);
    expect(within(panel).getByText("The Signal of 12")).toBeInTheDocument();
    expect(within(panel).queryByRole("button", { name: "Load more" })).toBeNull();
    expect(calls(fake, "GET", "/kept-lists/1/titles").map(({ path }) => path)).toEqual([
      "/kept-lists/1/titles?state=kept&limit=10",
      "/kept-lists/1/titles?state=kept&limit=50&after=10",
    ]);
  });

  it("does not offer titles of a state that the server names none for", async () => {
    open(server([listed(1, { titles: { beyond: 4, leaving: 2 } })]));
    const panel = await openList("Kept lists (1)", /^List 1/);
    expect(await within(panel).findByText("Leaving", {}, WAIT)).toBeInTheDocument();
    expect(within(panel).queryByRole("button", { name: /Leaving|Not counted now/ })).toBeNull();
  });

  it("says that they have changed, and keeps what was loaded until it is read again", async () => {
    const s = server([listed(1, { titles: { kept: 12 } })]);
    const poll = polls();
    const { fake } = open(s);
    const panel = await openList("Kept lists (1)", /^List 1/);
    fireEvent.click(await within(panel).findByRole("button", { name: /^Kept/ }, WAIT));
    fireEvent.click(await within(panel).findByRole("button", { name: "Load more" }, WAIT));
    await within(panel).findByText("Film 12", {}, WAIT);
    s.at.lists = [listed(1, { titles: { kept: 14 } })];
    act(() => poll(15_000));
    await within(panel).findByText("These titles have changed since they were read.", {}, WAIT);
    expect(within(panel).getByRole("button", { name: "Kept 14 titles" })).toBeInTheDocument();
    expect(within(panel).getByText("Film 12")).toBeInTheDocument();
    expect(calls(fake, "GET", "/kept-lists/1/titles")).toHaveLength(2);
    fireEvent.click(within(panel).getByRole("button", { name: "Reload" }));
    await within(panel).findByText("The Signal of 14", {}, WAIT);
    expect(within(panel).queryByText(/have changed/)).toBeNull();
  });

  it.each(["allowed", "not stopped any more"])("allows a stopped title again (%s)", async (how) => {
    const s = server([listed(1, { titles: { stopped: 12 } })]);
    const { fake } = open(s);
    const panel = await openList("Kept lists (1)", /^List 1/);
    fireEvent.click(await within(panel).findByRole("button", { name: /^Stopped by hand/ }, WAIT));
    fireEvent.click(await within(panel).findByRole("button", { name: "Load more" }, WAIT));
    if (how !== "allowed")
      s.at.write = () => {
        s.at.lists = [listed(1, { titles: { stopped: 11 } })];
        return refuse(404, "not_found");
      };
    const allow = (title: string) =>
      within(panel).findByRole("button", { name: `Allow ${title} again` }, WAIT);
    fireEvent.click(await allow("Film 11"));
    await within(panel).findByRole("button", { name: "Stopped by hand 11 titles" }, WAIT);
    // The one row is gone, the others with what was loaded stay, and one goes on from there.
    expect(within(panel).queryByText("Film 11")).toBeNull();
    expect(within(panel).getByText("The Signal of 12")).toBeInTheDocument();
    await waitFor(async () => expect(await allow("Film 12")).toHaveFocus(), WAIT);
    fireEvent.click(await allow("Film 12"));
    await within(panel).findByRole("button", { name: "Stopped by hand 10 titles" }, WAIT);
    await waitFor(async () => expect(await allow("Film 10")).toHaveFocus(), WAIT);
    expect(calls(fake, "DELETE", "/kept-lists").map(({ path }) => path)).toEqual([
      "/kept-lists/1/stopped/11",
      "/kept-lists/1/stopped/12",
    ]);
    expect(calls(fake, "GET", "/kept-lists/1/titles")).toHaveLength(2);
    expect(within(panel).queryByRole("alert")).toBeNull();
    expect(within(panel).queryByText(/have changed/)).toBeNull();
  });
});

describe("letting go", () => {
  const letGos = (fake: ReturnType<typeof open>["fake"]) =>
    calls(fake, "POST", "/kept-lists/1/let-go").map(({ body }) => body);
  const confirm = async (question: string) => {
    await screen.findByText(question, {}, WAIT);
    // An earlier question may still be fading out.
    fireEvent.click(screen.getAllByRole("button", { name: "Let go" }).at(-1)!);
  };
  const openLeft = async (overview: string) => {
    const panel = await openList(overview, /^List 1/);
    fireEvent.click(await within(panel).findByRole("button", { name: /^Left the list/ }, WAIT));
    return panel;
  };

  it("says what it does, also of a list that is gone", async () => {
    const s = server([listed(1, { on: false, titles: { left: 6 } })]);
    s.at.now = { keepable: false, why: "gone" };
    const { fake } = open(s);
    const panel = await openLeft("Kept lists");
    expect(within(panel).getByText("This list is not there any more.")).toBeInTheDocument();
    fireEvent.click(within(panel).getByRole("button", { name: "Let go of 6 titles" }));
    await screen.findByText(
      "This list no longer keeps these 6 titles. Nothing is deleted from your accounts.",
      {},
      WAIT,
    );
    expect(letGos(fake)).toHaveLength(0);
    await confirm("Let go of 6 titles?");
    expect(await screen.findByText("6 titles let go", {}, WAIT)).toBeInTheDocument();
    expect(letGos(fake)).toEqual([{ seen: 6 }]);
    await waitFor(
      () => expect(within(panel).queryByRole("button", { name: /^Left the list/ })).toBeNull(),
      WAIT,
    );
  });

  it("asks again with the new number when more have left since the question", async () => {
    const s = server([listed(1, { on: false, titles: { leaving: 213, left: 1 } })]);
    const poll = polls();
    const { fake } = open(s);
    const panel = await openLeft("Kept lists");
    fireEvent.click(within(panel).getByRole("button", { name: "Let go of 1 title" }));
    await screen.findByText(
      "This list no longer keeps this title. Nothing is deleted from your accounts.",
      {},
      WAIT,
    );
    // The page learns of them while the question is open, which stays the one it was.
    s.at.lists = [listed(1, { on: false, titles: { left: 214 } })];
    act(() => poll(15_000));
    await within(panel).findByText("Let go of 214 titles", {}, WAIT);
    await confirm("Let go of 1 title?");
    await screen.findByText(/^More titles have left the list since\./, {}, WAIT);
    expect(s.at.lists[0]!.titles.left).toBe(214);
    await confirm("Let go of 214 titles?");
    await waitFor(() => expect(letGos(fake)).toEqual([{ seen: 1 }, { seen: 214 }]), WAIT);
    expect(await screen.findByText("214 titles let go", {}, WAIT)).toBeInTheDocument();
  });

  it("shows the titles there are when more leave the list, and what is left half way", async () => {
    const s = server([listed(1, { titles: { left: 12 } })]);
    const poll = polls();
    open(s);
    const panel = await openLeft("Kept lists (1)");
    // More are being read when others leave the list: that does not hold up the new ones.
    const { release } = hold((_, path) => path.includes("after="));
    fireEvent.click(await within(panel).findByRole("button", { name: "Load more" }, WAIT));
    release();
    s.at.lists = [listed(1, { titles: { left: 13 } })];
    act(() => poll(15_000));
    await within(panel).findByText("The Signal of 13", {}, WAIT);
    fireEvent.click(within(panel).getByRole("button", { name: "Load more" }));
    await within(panel).findByText("Film 13", {}, WAIT);
    fireEvent.click(within(panel).getByRole("button", { name: "Let go of 13 titles" }));
    s.at.write = () => {
      s.at.lists = [listed(1, { titles: { left: 2 } })];
      return refuse(500, "keep_failed");
    };
    await confirm("Let go of 13 titles?");
    await within(panel).findByRole("button", { name: "Let go of 2 titles" }, WAIT);
    await within(panel).findByText("The Signal of 2", {}, WAIT);
    expect(within(panel).getByText("Ether could not finish this. Try again.")).toBeInTheDocument();
  });

  it("follows the titles that leave a list which was switched off", async () => {
    const s = server([listed(1, { titles: { kept: 214 } })]);
    const poll = polls();
    const { fake } = open(s);
    const panel = await openList("Kept lists (1)", /^List 1/);
    fireEvent.click(await within(panel).findByRole("button", { name: "Stop keeping" }, WAIT));
    await screen.findByText(/Copies stay\.$/, {}, WAIT);
    fireEvent.click(screen.getAllByRole("button", { name: "Stop keeping" }).at(-1)!);
    expect(await within(panel).findByText("Leaving", {}, WAIT)).toBeInTheDocument();
    await within(panel).findByRole("button", { name: "Keep 344 titles" }, WAIT);
    const previews = calls(fake, "POST", "/kept-lists/preview").length;
    s.at.lists = [{ ...s.at.lists[0]!, titles: { leaving: 200, left: 14 } }];
    act(() => poll(15_000));
    await within(panel).findByRole("button", { name: "Left the list 14 titles" }, WAIT);
    expect(within(panel).getByRole("button", { name: "Keep 344 titles" })).toBeEnabled();
    expect(calls(fake, "POST", "/kept-lists/preview")).toHaveLength(previews);
    fireEvent.click(within(panel).getByRole("button", { name: /Close/ }));
    expect(await screen.findByText("200 leaving · 14 left the list", {}, WAIT)).toBeInTheDocument();
  });

  it("changes nothing for whoever may only look", async () => {
    open(server([listed(1, { titles: { left: 6, stopped: 1 } })]), admins("sources.view"));
    const panel = await openList("Kept lists (1)", /^List 1/);
    fireEvent.click(await within(panel).findByRole("button", { name: /^Stopped by hand/ }, WAIT));
    fireEvent.click(within(panel).getByRole("button", { name: /^Left the list/ }));
    await waitFor(() => expect(within(panel).getAllByText(/^The Signal/)).toHaveLength(2), WAIT);
    expect(within(panel).queryByRole("button", { name: /^(Allow|Let go)/ })).toBeNull();
  });
});
