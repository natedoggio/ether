import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeptList } from "../lib/keptLists";
import type { FakeOptions } from "../mock/server";
import { calls } from "./harness";
import { admins, hold, keptListsServer, listed, polls, refuse } from "./kept-lists-server";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 6000 };
const SOURCE = "collection:42";
const WESTERNS = {
  id: "42",
  name: "Westerns",
  mediaType: "movie",
  sources: [{ kind: "mdblist", url: "https://mdblist.com/lists/demo/westerns" }],
  rules: [],
  exclude: [],
  sort: "source",
  sortDesc: false,
  limit: 50,
  refresh: "daily",
};
const NAMED = [
  { id: "household", name: "" },
  { id: "v_1", name: "Phones" },
];
const EVERYTHING = { seasons: "all", future: true, specials: false };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

type Server = ReturnType<typeof keptListsServer>;
const open = (s: Server, opts: FakeOptions = {}, path = "/collections?collection=42") =>
  renderAppWith(path, s.route, { problemsEmpty: true, keptLists: "off", ...opts });
type Fake = ReturnType<typeof open>["fake"];

const button = (name: string | RegExp) => screen.findByRole("button", { name }, WAIT);
const inPanel = (panel: HTMLElement, name: string | RegExp) =>
  within(panel).getByRole("button", { name });
const later = (panel: HTMLElement, name: string | RegExp) =>
  within(panel).findByRole("button", { name }, WAIT);
const press = (panel: HTMLElement, name: string | RegExp) => fireEvent.click(inPanel(panel, name));
const pick = (panel: HTMLElement, name: string | RegExp) =>
  fireEvent.click(within(panel).getByRole("radio", { name }));
const type = (panel: HTMLElement, value: string) =>
  fireEvent.change(within(panel).getByLabelText("How many titles"), { target: { value } });
const enabled = (panel: HTMLElement, name: string | RegExp) =>
  waitFor(() => expect(inPanel(panel, name)).toBeEnabled(), WAIT);

async function openDrawer(name: "Keep titles" | "Kept titles") {
  fireEvent.click(await button(name));
  return screen.findByRole("dialog", {}, WAIT);
}
/** Opens the drawer of a list that is off, and waits for its first preview. */
async function choose(name: string | RegExp = "Keep 344 titles") {
  const panel = await openDrawer("Keep titles");
  await later(panel, name);
  return panel;
}
/** Opens the drawer of a list that is on. */
async function show(s: Server, opts: FakeOptions = {}) {
  const { fake } = open(s, opts);
  const panel = await openDrawer("Kept titles");
  await within(panel).findByText(/^(Everything|The first|Only what|Only movies)/, {}, WAIT);
  return { fake, panel };
}
const bodies = (fake: Fake, method: string, path: string) =>
  calls(fake, method, path).map(({ body }) => body as Record<string, unknown>);
const puts = (fake: Fake) => bodies(fake, "PUT", "/kept-lists");
const previews = (fake: Fake) => bodies(fake, "POST", "/kept-lists/preview");
const reads = (fake: Fake) => calls(fake, "GET", "/kept-lists?");
const isPut = (method: string) => method === "PUT";
const CHANGED = "This list was changed meanwhile.";
const STOPS = "What has no copy is let go, and nothing more is looked for. Copies stay.";

describe("a collection whose titles can be kept", () => {
  it("names the other versions that its titles are kept in", async () => {
    const s = keptListsServer();
    s.at.versions = [
      { name: "Phones", for: "movie" },
      { name: "TV", for: "" },
    ];
    open(s);
    expect(await choose()).toHaveTextContent("Kept in other versions too: Phones (movies), TV");
  });

  it("says nothing of versions in a household with one", async () => {
    open(keptListsServer());
    const panel = await choose();
    press(panel, "Choose");
    expect(within(panel).getAllByRole("group")).toHaveLength(2);
    expect(panel).not.toHaveTextContent(/version/i);
  });

  it("keeps its new titles only in the versions that are chosen", async () => {
    const s = keptListsServer();
    s.at.named = NAMED;
    s.at.versions = [{ name: "Phones", for: "" }];
    const { fake } = open(s);
    const panel = await choose();
    press(panel, "Choose");
    const versions = within(panel).getByRole("group", { name: "Versions of titles not kept yet" });
    expect(versions).toHaveAccessibleDescription("What is kept already stays in its versions.");
    expect(within(versions).queryByRole("checkbox")).toBeNull();
    expect(panel).not.toHaveTextContent("but not in all of these versions");
    pick(panel, "Only in these versions");
    const box = (name: string) => within(versions).getByRole("checkbox", { name });
    expect(box("At home")).toBeChecked();
    fireEvent.click(box("At home"));
    expect(within(versions).getByRole("alert")).toHaveTextContent("Choose at least one version.");
    expect(inPanel(panel, "Keep titles")).toBeDisabled();
    fireEvent.click(box("Phones"));
    await later(panel, "Keep 344 titles");
    expect(panel).toHaveTextContent("Kept only in these versions: Phones");
    expect(panel).not.toHaveTextContent("Kept in other versions too");
    expect(panel).toHaveTextContent("but not in all of these versions: 2. They stay as they are.");
    press(panel, "Keep 344 titles");
    await later(panel, "Stop keeping");
    expect(puts(fake)).toEqual([
      { source: SOURCE, shows: EVERYTHING, versions: ["v_1"], seen: 350 },
    ]);
    expect(panel).toHaveTextContent("All seasons · Kept only in these versions: Phones");
  });

  it("goes back to the versions of the household", async () => {
    const s = keptListsServer(listed({ versions: ["household", "v_1"] }));
    s.at.named = NAMED;
    const { fake, panel } = await show(s);
    expect(panel).toHaveTextContent("All seasons · Kept only in these versions: At home, Phones");
    press(panel, "Change");
    expect(
      within(panel).getByRole("group", { name: "Versions of titles not kept yet" }),
    ).toHaveAccessibleDescription(
      "This is for titles that Keep takes from now on. What is kept already stays in its versions, and nothing is searched for because of this choice.",
    );
    pick(panel, "As the household keeps new titles");
    await enabled(panel, "Save");
    press(panel, "Save");
    await later(panel, "Stop keeping");
    expect(puts(fake)).toEqual([{ source: SOURCE, shows: EVERYTHING, seen: 350, revision: 7 }]);
    expect(panel).not.toHaveTextContent("Phones");
  });

  it("says that a version is gone until somebody chooses again", async () => {
    const versionsGone = [{ id: "v_9", name: "Attic" }];
    const s = keptListsServer(listed({ versions: ["v_9"], versionsGone }));
    s.at.named = NAMED;
    const { fake, panel } = await show(s);
    const GONE =
      "Chosen for this list, but not given to new titles any more: Attic. They are kept as the household keeps new titles.";
    expect(panel).toHaveTextContent(GONE);
    press(panel, "Change");
    expect(panel).toHaveTextContent(GONE);
    expect(
      within(panel).getByRole("radio", { name: "As the household keeps new titles" }),
    ).toBeChecked();
    await enabled(panel, "Save");
    press(panel, "Save");
    await later(panel, "Stop keeping");
    expect(puts(fake)).toEqual([{ source: SOURCE, shows: EVERYTHING, seen: 350, revision: 7 }]);
    expect(panel).not.toHaveTextContent(GONE);
  });

  it("names the version that is gone and goes on with the others", async () => {
    const versionsGone = [{ id: "v_9", name: "Attic" }];
    const s = keptListsServer(listed({ versions: ["v_1", "v_9"], versionsGone }));
    s.at.named = NAMED;
    const { panel } = await show(s);
    expect(panel).toHaveTextContent("not given to new titles any more: Attic.");
    expect(panel).not.toHaveTextContent("They are kept as the household keeps new titles.");
    expect(panel).toHaveTextContent("Kept only in these versions: Phones");
    press(panel, "Change");
    expect(within(panel).getByRole("checkbox", { name: "Phones" })).toBeChecked();
    expect(within(panel).getByRole("checkbox", { name: "At home" })).not.toBeChecked();
  });

  it("goes back to the household when no further version is left", async () => {
    const s = keptListsServer(listed({ versions: ["household"] }));
    s.at.named = NAMED.slice(0, 1);
    const { fake, panel } = await show(s);
    press(panel, "Change");
    expect(within(panel).getByRole("radio", { name: "Only in these versions" })).toBeChecked();
    pick(panel, "As the household keeps new titles");
    await enabled(panel, "Save");
    expect(within(panel).getByRole("radio", { name: "Only in these versions" })).toBeEnabled();
    press(panel, "Save");
    await later(panel, "Stop keeping");
    expect(puts(fake)).toEqual([{ source: SOURCE, shows: EVERYTHING, seen: 350, revision: 7 }]);
  });

  it("does not take a lost choice for made while the version is still gone", async () => {
    const versionsGone = [{ id: "v_9", name: "Attic" }];
    const s = keptListsServer(listed({ versions: ["v_9"], versionsGone }));
    s.at.named = NAMED;
    const { fake, panel } = await show(s);
    press(panel, "Change");
    await enabled(panel, "Save");
    s.at.write = () => refuse(500, "internal");
    press(panel, "Save");
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    await enabled(panel, "Save");
    expect(inPanel(panel, "Cancel")).toBeEnabled();
    expect(within(panel).getByRole("alert")).toBeInTheDocument();
  });

  it.each([
    ["older_server", "Update all Ether servers first."],
    ["version_gone", "The household does not give this version to titles any more."],
  ])("keeps the choice when it is refused with %s", async (code, words) => {
    const s = keptListsServer(listed());
    s.at.named = NAMED;
    const { panel } = await show(s);
    press(panel, "Change");
    pick(panel, "Only in these versions");
    await enabled(panel, "Save");
    s.at.write = () => refuse(409, code);
    press(panel, "Save");
    await within(panel).findByText(words, {}, WAIT);
    expect(within(panel).getByRole("checkbox", { name: "At home" })).toBeChecked();
  });

  it("previews everything and switches on exactly that", async () => {
    const { fake } = open(keptListsServer());
    const panel = await choose();
    expect(panel).toHaveTextContent("350 titles");
    expect(panel).toHaveTextContent("345 movies · 5 shows");
    expect(panel).toHaveTextContent("3 already kept");
    expect(panel).toHaveTextContent("6 stopped by hand stay so");
    expect(panel).toHaveTextContent("412 seasons to look for");
    expect(panel).toHaveTextContent("Titles added to the list later are kept too.");
    expect(panel).not.toHaveTextContent("only in cinemas");
    press(panel, "Details");
    expect(panel).toHaveTextContent("12 movies not out yet or only in cinemas");
    expect(panel).toHaveTextContent("2 shows whose episodes are not known yet");
    expect(previews(fake)).toEqual([{ source: SOURCE, shows: EVERYTHING }]);
    press(panel, "Keep 344 titles");
    await later(panel, "Stop keeping");
    // The whole list was seen, not only what counts; without a row there is no revision.
    expect(puts(fake)).toEqual([{ source: SOURCE, shows: EVERYTHING, seen: 350 }]);
    expect(screen.getByText("214 kept · 36 waiting")).toBeInTheDocument();
  });

  it("sends the choice as it is now with its own preview", async () => {
    const s = keptListsServer();
    const { fake } = open(s);
    const panel = await choose();
    press(panel, "Choose");
    s.at.titles = 360;
    pick(panel, "Only the first titles");
    // At once, before anything is asked: the old preview is of another choice.
    expect(within(panel).queryByText("350 titles")).toBeNull();
    expect(inPanel(panel, "Keep titles")).toBeDisabled();
    await later(panel, "Keep 25 titles");
    type(panel, "30");
    expect(inPanel(panel, "Keep titles")).toBeDisabled();
    await later(panel, "Keep 30 titles");
    fireEvent.click(within(panel).getByRole("switch", { name: "Specials" }));
    expect(inPanel(panel, "Keep titles")).toBeDisabled();
    await later(panel, "Keep 30 titles");
    expect(panel).toHaveTextContent("417 seasons to look for");
    press(panel, "Keep 30 titles");
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    expect(puts(fake)).toEqual([
      { source: SOURCE, first: 30, shows: { ...EVERYTHING, specials: true }, seen: 360 },
    ]);
  });

  it.each(["before", "after"])(
    "drops the preview of a choice that was left when it comes %s the new one",
    async (order) => {
      const { fake } = open(keptListsServer());
      const panel = await choose();
      press(panel, "Choose");
      const { held, release } = hold((_, path) => path === "/kept-lists/preview");
      pick(panel, "Only the first titles");
      await waitFor(() => expect(held).toHaveLength(1), WAIT);
      pick(panel, /now on/);
      await waitFor(() => expect(held).toHaveLength(2), WAIT);
      const [left, chosen] = held;
      for (const answer of order === "before" ? [left!, chosen!] : [chosen!, left!])
        await act(async () => answer.deliver());
      release();
      fireEvent.click(await later(panel, "Keep future additions"));
      await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
      expect(puts(fake)).toEqual([{ source: SOURCE, now: true, shows: EVERYTHING, seen: 350 }]);
    },
  );

  it("waits while a number is typed, and asks nothing about one that cannot be sent", async () => {
    const { fake } = open(keptListsServer());
    const panel = await choose();
    press(panel, "Choose");
    pick(panel, "Only the first titles");
    await later(panel, "Keep 25 titles");
    for (const value of ["", "0", "5001", "2.5", "-3"]) {
      type(panel, value);
      expect(within(panel).getByText("Enter a number from 1 to 5000.")).toBeInTheDocument();
      await act(() => new Promise((done) => setTimeout(done, 350)));
      expect(inPanel(panel, "Keep titles")).toBeDisabled();
    }
    for (const value of ["5", "50"]) type(panel, value);
    await later(panel, "Keep 50 titles");
    expect(previews(fake).map(({ first }) => first)).toEqual([undefined, 25, 50]);
  });

  it("switches on an empty list", async () => {
    const s = keptListsServer();
    s.at.titles = 0;
    const { fake } = open(s);
    const panel = await choose("Keep this list");
    expect(panel).toHaveTextContent("No titles yet");
    press(panel, "Keep this list");
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    expect(puts(fake)[0]).toMatchObject({ seen: 0 });
  });

  it("offers only everything while some of the list was never read, and says so", async () => {
    const s = keptListsServer();
    const rest = "Not all of this list has been read yet. The rest is kept too.";
    s.at.now.neverRead = true;
    const { fake } = open(s);
    const panel = await choose();
    expect(panel).toHaveTextContent(rest);
    press(panel, "Choose");
    for (const name of ["Only the first titles", "Only what is added from now on"]) {
      const option = within(panel).getByRole("radio", { name });
      expect(option).toBeDisabled();
      expect(option).toHaveAccessibleDescription(
        "One of its lists or accounts was never read completely.",
      );
    }
    press(panel, "Keep 344 titles");
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    cleanup();
    open(keptListsServer());
    expect(await choose()).not.toHaveTextContent(rest);
  });

  it("opens the choice by itself only where it is another one than everything", async () => {
    open(keptListsServer(listed({ on: false })));
    let panel = await choose();
    expect(inPanel(panel, "Choose")).toHaveAttribute("aria-expanded", "false");
    cleanup();
    open(keptListsServer(listed({ on: false, first: 25 })));
    panel = await choose("Keep 25 titles");
    expect(inPanel(panel, "Choose")).toHaveAttribute("aria-expanded", "true");
  });

  it("shows what is missing in place of the button, with links for the owner", async () => {
    const s = keptListsServer();
    s.at.missing = ["feed", "monitor", "accounts", "servers"];
    const { fake } = open(s);
    const panel = await openDrawer("Keep titles");
    const missing = await within(panel).findByRole("region", { name: "Still missing" }, WAIT);
    const links = within(missing).getAllByRole("link");
    expect(links.map((a) => a.getAttribute("href"))).toEqual([
      "/sources/indexers",
      "/services/tmdb",
      "/sources/debrid",
      "/cluster",
    ]);
    await within(panel).findByText("350 titles", {}, WAIT);
    expect(within(panel).queryByRole("button", { name: /^Keep/ })).toBeNull();
    // Ten titles came meanwhile: what is sent then is what is shown then.
    s.at.missing = [];
    s.at.titles = 360;
    press(panel, "Check again");
    fireEvent.click(await later(panel, "Keep 354 titles"));
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    expect(puts(fake)[0]).toMatchObject({ seen: 360 });
  });

  it("says that Keep is off, before a list is switched on and after", async () => {
    const off = "Keep is switched off on this server.";
    const s = keptListsServer();
    s.at.missing = ["keep"];
    open(s);
    const panel = await openDrawer("Keep titles");
    const missing = await within(panel).findByRole("region", { name: "Still missing" }, WAIT);
    expect(missing).toHaveTextContent(off);
    const switched = "/releases/profiles#setting=s=keep-enabled";
    expect(within(missing).getByRole("link", { name: off })).toHaveAttribute("href", switched);
    expect(within(panel).queryByRole("button", { name: /^Keep/ })).toBeNull();
    cleanup();
    const on = keptListsServer(listed());
    on.at.missing = ["keep", "feed"];
    const shown = (await show(on)).panel;
    expect(shown).toHaveTextContent(off);
    expect(within(shown).getByRole("link", { name: "Switch Keep on" })).toHaveAttribute(
      "href",
      switched,
    );
    cleanup();
    expect((await show(keptListsServer(listed()))).panel).not.toHaveTextContent(off);
  });

  it("names what is missing without links that an administrator could not open", async () => {
    const s = keptListsServer();
    s.at.missing = ["keep", "feed", "monitor", "servers"];
    open(s, admins("library.view", "sources.manage", "apps.manage"));
    await openDrawer("Keep titles");
    const missing = await screen.findByRole("region", { name: "Still missing" }, WAIT);
    expect(within(missing).getAllByRole("listitem")).toHaveLength(4);
    expect(within(missing).queryAllByRole("link")).toHaveLength(0);
  });

  it("rebuilds a collection that is not built, then previews it", async () => {
    // The mock that the console is looked at with, whose state a rebuild changes.
    const { fake } = renderAppWith("/collections?collection=42", () => undefined, {
      problemsEmpty: true,
      keptLists: "unbuilt",
    });
    const panel = await openDrawer("Keep titles");
    fireEvent.click(await later(panel, "Rebuild now"));
    await later(panel, "Keep 350 titles");
    expect(calls(fake, "POST", "/collections/42/rebuild")).toHaveLength(1);
  });

  it("does not offer a rebuild to whoever may not make one", async () => {
    const s = keptListsServer();
    s.at.now = { keepable: false, why: "not-built" };
    open(s, admins("library.view", "sources.manage"));
    const panel = await openDrawer("Keep titles");
    await within(panel).findByText("This collection has to be built first.", {}, WAIT);
    expect(within(panel).queryByRole("button", { name: "Rebuild now" })).toBeNull();
  });

  it.each(["private", "other-sources", "per-viewer", "changing"])(
    "shows nothing for a collection that is no list (%s)",
    async (why) => {
      const s = keptListsServer();
      s.at.now = { keepable: false, why };
      open(s);
      const { held } = hold((_, path) => path.startsWith("/kept-lists?"));
      await waitFor(() => expect(held).toHaveLength(1), WAIT);
      await button("Edit collection");
      await act(async () => held[0]!.deliver());
      expect(screen.queryByRole("button", { name: "Keep titles" })).toBeNull();
      expect(screen.queryByText("Kept titles")).toBeNull();
    },
  );

  it("shows nothing where Keep is not there", async () => {
    const s = keptListsServer();
    s.at.read = () => refuse(503, "keep_unavailable");
    open(s);
    const { held } = hold((_, path) => path.startsWith("/kept-lists?"));
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    await act(async () => held[0]!.deliver());
    expect(screen.queryByText("Kept titles")).toBeNull();
  });

  it("asks nothing where nothing can come of it", async () => {
    for (const [opts, path] of [
      [{}, "/collections?collection=c1"], // no collection of a person's
      [admins("library.manage"), "/collections?collection=42"],
    ] as const) {
      const { fake } = open(keptListsServer(), opts, path);
      await button("Edit collection");
      expect(reads(fake)).toHaveLength(0);
      expect(screen.queryByRole("button", { name: "Keep titles" })).toBeNull();
      expect(screen.queryByText("Kept titles")).toBeNull();
      cleanup();
    }
  });

  it.each(["goes back", "turns the tablet"])(
    "closes its drawer when a person %s and the collection is not shown any more",
    async (how) => {
      // What the page asks of the screen, and who listens to it.
      let narrow = how === "goes back";
      const listeners = new Set<() => void>();
      vi.spyOn(window, "matchMedia").mockImplementation(
        (query) =>
          ({
            get matches() {
              return narrow && query === "(max-width: 1023px)";
            },
            media: query,
            addEventListener: (_: string, fn: () => void) => listeners.add(fn),
            removeEventListener: (_: string, fn: () => void) => listeners.delete(fn),
          }) as unknown as MediaQueryList,
      );
      const s = keptListsServer();
      const only = (path: string) =>
        renderAppWith(
          path,
          (method, path, body, query) =>
            method === "POST" && path === "/collections/list"
              ? { collections: [WESTERNS] }
              : s.route(method, path, body, query),
          { problemsEmpty: true },
        );
      // On a wide screen the first collection is shown without being in the address.
      const { fake } = only(narrow ? "/collections?collection=42" : "/collections");
      const panel = await choose();
      if (narrow)
        fireEvent.click(screen.getAllByRole("button", { name: "Back", hidden: true }).at(-1)!);
      else {
        narrow = true;
        act(() => listeners.forEach((fn) => fn()));
      }
      await waitFor(() => expect(panel).not.toBeInTheDocument(), WAIT);
      expect(reads(fake).every(({ path }) => path === "/kept-lists?source=collection%3A42")).toBe(
        true,
      );
    },
  );

  it("only offers a list that is on to whoever may not change it", async () => {
    const { fake } = open(
      keptListsServer(listed({ on: false })),
      admins("library.view", "sources.view"),
    );
    expect(await screen.findByText("Kept titles", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^(Keep|Kept) titles$/ })).toBeNull();
    expect(previews(fake)).toHaveLength(0);
  });
});

describe("what is sent is what was shown", () => {
  it("previews again when the list changes under a choice, and says so", async () => {
    const s = keptListsServer(listed());
    const poll = polls();
    const { fake, panel } = await show(s);
    // A read is under way when "Change" is pressed, and brings another person's change.
    const { held, release } = hold((_, path) => path.startsWith("/kept-lists?"));
    act(() => poll(15_000));
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    press(panel, "Change");
    pick(panel, "Only the first titles");
    release();
    // Nothing is previewed beside a list that is just being read.
    expect(previews(fake)).toHaveLength(0);
    expect(inPanel(panel, "Save")).toBeDisabled();
    s.change(s.at.lists[0]!, { revision: 8, now: true });
    await act(async () =>
      held[0]!.deliver(
        new Response(
          JSON.stringify({
            ready: true,
            missing: [],
            lists: s.at.lists,
            source: { source: SOURCE, keepable: true, titles: 350 },
          }),
        ),
      ),
    );
    await within(panel).findByText(CHANGED, {}, WAIT);
    expect(panel).toHaveTextContent("Now: Only what is added from now on · All seasons");
    await enabled(panel, "Save");
    press(panel, "Save");
    await waitFor(() => expect(puts(fake)).toHaveLength(1), WAIT);
    expect(puts(fake)[0]).toMatchObject({ first: 25, revision: 8 });
  });

  it("says that the new movies of an imported collection go by their release", async () => {
    const s = keptListsServer(listed({ now: true, releases: true }));
    const { panel } = await show(s);
    expect(panel).toHaveTextContent("Only movies that come out from now on");
    press(panel, "Change");
    expect(panel).toHaveTextContent("Now: Only movies that come out from now on");
    expect(
      within(panel).getByRole("radio", { name: "Only movies that come out from now on" }),
    ).toBeChecked();
  });

  it("keeps the choice when the list was changed meanwhile, with a new preview", async () => {
    const s = keptListsServer(listed({ on: false }));
    const { fake } = open(s);
    const panel = await choose();
    press(panel, "Choose");
    pick(panel, "Only the first titles");
    await later(panel, "Keep 25 titles");
    s.change(s.at.lists[0]!, { on: true, revision: 9 });
    press(panel, "Keep 25 titles");
    await within(panel).findByText(CHANGED, {}, WAIT);
    expect(within(panel).getByRole("radio", { name: "Only the first titles" })).toBeChecked();
    await enabled(panel, "Save");
    expect(previews(fake).map(({ first }) => first)).toEqual([undefined, 25, 25]);
    press(panel, "Save");
    await within(panel).findByText("The first 25 titles", {}, WAIT);
    const sent = { source: SOURCE, first: 25, shows: EVERYTHING, seen: 350 };
    expect(puts(fake)).toEqual([
      { ...sent, revision: 7 },
      { ...sent, revision: 9 },
    ]);
  });

  it("previews a list that has grown again, and waits for another press", async () => {
    const s = keptListsServer();
    const { fake } = open(s);
    const panel = await choose();
    s.at.titles = 906;
    press(panel, "Keep 344 titles");
    await later(panel, "Keep 900 titles");
    expect(panel).toHaveTextContent("The list has grown. Look at the new numbers.");
    expect(puts(fake)).toHaveLength(1);
    press(panel, "Keep 900 titles");
    await later(panel, "Stop keeping");
    expect(puts(fake).map(({ seen }) => seen)).toEqual([350, 906]);
  });

  it("answers for the titles on the screen, not for ones that came after them", async () => {
    const s = keptListsServer(listed({ titles: { kept: 10, asking: 30 } }));
    const poll = polls();
    const { fake, panel } = await show(s);
    expect(screen.getByText("Asks about 30 titles")).toBeInTheDocument();
    expect(panel).toHaveTextContent("30 new titles. Keep them?");
    await within(panel).findByText("The Signal of 30", {}, WAIT);
    expect(within(panel).queryByRole("button", { name: "Change" })).toBeNull();
    // More come while they are looked at.
    s.change(s.at.lists[0]!, { revision: 8, titles: { asking: 31 } });
    const { held, release } = hold((_, path) => path.includes("/titles?"));
    act(() => poll(15_000));
    await within(panel).findByText("31 new titles. Keep them?", {}, WAIT);
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    expect(inPanel(panel, "Yes")).toBeDisabled();
    expect(inPanel(panel, "No")).toBeDisabled();
    await act(async () => held[0]!.deliver(refuse(500, "keep_failed")));
    await within(panel).findByText("Ether could not finish this. Try again.", {}, WAIT);
    expect(inPanel(panel, "Yes")).toBeDisabled();
    release();
    press(panel, "Try again");
    await within(panel).findByText("The Signal of 31", {}, WAIT);
    press(panel, "Yes");
    await later(panel, "Change");
    expect(bodies(fake, "POST", "/kept-lists/4/answer")).toEqual([{ revision: 8, yes: true }]);
  });

  it("refuses an answer that others were quicker than, and shows the new question", async () => {
    const s = keptListsServer(listed({ titles: { asking: 30 } }));
    const { fake, panel } = await show(s);
    await enabled(panel, "No");
    s.change(s.at.lists[0]!, { revision: 8, titles: { asking: 31 } });
    press(panel, "No");
    await within(panel).findByText("31 new titles. Keep them?", {}, WAIT);
    expect(panel).toHaveTextContent(CHANGED);
    await enabled(panel, "No");
    press(panel, "No");
    await later(panel, "Change");
    expect(bodies(fake, "POST", "/kept-lists/4/answer").map(({ revision }) => revision)).toEqual([
      7, 8,
    ]);
  });
});

describe("a write", () => {
  it("is made once, however often it is pressed", async () => {
    const { fake } = open(keptListsServer());
    const panel = await choose();
    const save = inPanel(panel, "Keep 344 titles");
    act(() => {
      save.click();
      save.click();
    });
    await later(panel, "Stop keeping");
    expect(puts(fake)).toHaveLength(1);
    expect(panel).not.toHaveTextContent(CHANGED);
  });

  it("that outlives its drawer only has the next one read again", async () => {
    const s = keptListsServer(listed());
    const { fake, panel } = await show(s);
    press(panel, "Change");
    pick(panel, "Only the first titles");
    await enabled(panel, "Save");
    const { held, release } = hold(isPut);
    press(panel, "Save");
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    press(panel, /Close/);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    const next = await openDrawer("Kept titles");
    await within(next).findByText("The first 25 titles", {}, WAIT);
    // Nothing else is written meanwhile.
    expect(inPanel(next, "Change")).toBeDisabled();
    const before = reads(fake).length;
    release();
    await act(async () => held[0]!.deliver(refuse(502, "bad_gateway")));
    await enabled(next, "Change");
    expect(reads(fake)).toHaveLength(before + 1);
    expect(within(next).queryByRole("alert")).toBeNull();
    press(next, "Change");
    expect(within(next).getByLabelText("How many titles")).toHaveValue("25");
  });

  it("whose answer was lost is done when the list has the same choice", async () => {
    const s = keptListsServer();
    const { fake } = open(s);
    const panel = await choose();
    const { held } = hold(isPut);
    press(panel, "Keep 344 titles");
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    await act(async () => held[0]!.deliver(refuse(502, "bad_gateway")));
    await later(panel, "Stop keeping");
    expect(puts(fake)).toHaveLength(1);
    expect(within(panel).queryByRole("alert")).toBeNull();
  });

  it("whose answer was lost is not done when the list has another choice", async () => {
    const s = keptListsServer(listed());
    const { fake, panel } = await show(s);
    press(panel, "Change");
    pick(panel, "Only the first titles");
    await enabled(panel, "Save");
    s.at.write = () => {
      s.change(s.at.lists[0]!, { revision: 8, now: true });
      return refuse(502, "bad_gateway");
    };
    press(panel, "Save");
    await within(panel).findByText(CHANGED, {}, WAIT);
    expect(panel).toHaveTextContent("Now: Only what is added from now on");
    expect(within(panel).getByRole("radio", { name: "Only the first titles" })).toBeChecked();
    await enabled(panel, "Save");
    expect(puts(fake)).toHaveLength(1);
  });

  it.each([
    ["was done", true],
    ["was not done", false],
  ])("is compared by the next reading too when it %s", async (_, done) => {
    const s = keptListsServer();
    const { fake } = open(s);
    const panel = await choose();
    const { held, release } = hold(isPut);
    if (!done) s.at.write = () => refuse(502, "bad_gateway");
    press(panel, "Keep 344 titles");
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    release();
    s.at.read = () => refuse(502, "bad_gateway");
    await act(async () => held[0]!.deliver(refuse(502, "bad_gateway")));
    await later(panel, "Try again");
    expect(inPanel(panel, /^Keep/)).toBeDisabled();
    s.at.read = undefined;
    press(panel, "Try again");
    if (done) {
      await later(panel, "Stop keeping");
      expect(within(panel).queryByRole("button", { name: "Save" })).toBeNull();
    } else await enabled(panel, "Keep 344 titles");
    expect(puts(fake)).toHaveLength(1);
  });

  it("shows what is missing when that is why it was refused", async () => {
    const s = keptListsServer();
    open(s);
    const panel = await choose();
    s.at.missing = ["feed"];
    press(panel, "Keep 344 titles");
    await within(panel).findByRole("region", { name: "Still missing" }, WAIT);
    expect(within(panel).queryByRole("button", { name: /^Keep/ })).toBeNull();
  });

  it.each([
    ["list_not_built", 409, "This collection has to be built first."],
    ["list_unread", 409, "This list could not be read."],
    ["never_read", 409, "One of its lists or accounts was never read completely."],
    ["forbidden", 403, "Your permissions do not allow this."],
    ["not_found", 404, "This list or title is not there any more."],
    ["keep_failed", 500, "Ether could not finish this. Try again."],
    ["keep_off", 409, "Keep is switched off on this server."],
    ["keep_upgrading", 503, "Keep is finishing an upgrade. Try again shortly."],
  ])("says why it was refused (%s)", async (code, status, words) => {
    const s = keptListsServer();
    open(s);
    const panel = await choose();
    s.at.write = () => refuse(status, code);
    press(panel, "Keep 344 titles");
    expect(await within(panel).findByText(words, {}, WAIT)).toBeInTheDocument();
    expect(panel).not.toHaveTextContent("English");
  });

  it.each([
    ["no list any more", "This collection is not a list of the same titles for everyone any more."],
    ["not to be seen any more", "Your permissions do not allow this."],
  ])("leaves the drawer open when the list is %s", async (how, words) => {
    const s = keptListsServer();
    open(s);
    const panel = await choose();
    if (how.startsWith("no list")) s.at.now = { keepable: false, why: "other-sources" };
    else s.at.read = () => refuse(403, "forbidden");
    press(panel, "Keep 344 titles");
    expect((await within(panel).findAllByText(words, {}, WAIT)).length).toBeGreaterThan(0);
    expect(panel).toBeInTheDocument();
    expect(within(panel).queryByRole("button", { name: /^Keep/ })).toBeNull();
  });
});

describe("a list that is on", () => {
  it("changes one thing and leaves a policy it does not offer as it is", async () => {
    const shows = { seasons: "all", future: false, specials: true } as const;
    const { fake, panel } = await show(keptListsServer(listed({ shows })));
    expect(panel).toHaveTextContent("All seasons · Specials");
    press(panel, "Change");
    expect(within(panel).getByRole("radio", { name: "Everything" })).toHaveFocus();
    pick(panel, "New episodes only");
    pick(panel, "All seasons");
    pick(panel, "Only the first titles");
    await enabled(panel, "Save");
    press(panel, "Save");
    await within(panel).findByText("The first 25 titles", {}, WAIT);
    expect(puts(fake)).toEqual([{ source: SOURCE, first: 25, shows, seen: 350, revision: 7 }]);
  });

  it("forgets on Cancel what was chosen, with its error", async () => {
    const { fake, panel } = await show(keptListsServer(listed()));
    press(panel, "Change");
    pick(panel, "Only the first titles");
    type(panel, "0");
    press(panel, "Cancel");
    press(panel, "Stop keeping");
    fireEvent.click((await screen.findAllByRole("button", { name: "Stop keeping" })).at(-1)!);
    await enabled(panel, "Keep 344 titles");
    expect(panel).not.toHaveTextContent("Enter a number");
    expect(puts(fake)).toHaveLength(0);
  });

  it("asks again before it stops a list that was changed meanwhile", async () => {
    const s = keptListsServer(listed());
    const { fake, panel } = await show(s);
    const confirm = async () => {
      await screen.findByText(new RegExp(STOPS), {}, WAIT);
      fireEvent.click(screen.getAllByRole("button", { name: "Stop keeping" }).at(-1)!);
    };
    press(panel, "Stop keeping");
    s.change(s.at.lists[0]!, { revision: 8 });
    await confirm();
    await screen.findByText(`${CHANGED} ${STOPS}`, {}, WAIT);
    expect(calls(fake, "DELETE", "/kept-lists")).toHaveLength(0);
    await confirm();
    await enabled(panel, "Keep 344 titles");
    expect(calls(fake, "DELETE", "/kept-lists/4")).toHaveLength(1);
  });

  it("loads more of the titles once, and says when it cannot", async () => {
    const s = keptListsServer(listed({ titles: { asking: 30 } }));
    const { fake, panel } = await show(s);
    const more = await later(panel, "Load more");
    const { held, release } = hold((_, path) => path.includes("after="));
    act(() => {
      more.click();
      more.click();
    });
    await waitFor(() => expect(held).toHaveLength(1), WAIT);
    await act(async () => held[0]!.deliver(refuse(500, "keep_failed")));
    expect(within(panel).getByRole("alert")).toHaveTextContent("could not finish this");
    release();
    press(panel, "Load more");
    await within(panel).findByText("Film 11", {}, WAIT);
    expect(within(panel).getByText("The Signal of 30")).toBeInTheDocument();
    expect(calls(fake, "GET", "/kept-lists/4/titles").map(({ path }) => path)).toEqual([
      "/kept-lists/4/titles?state=asking&limit=10",
      "/kept-lists/4/titles?state=asking&limit=50&after=10",
      "/kept-lists/4/titles?state=asking&limit=50&after=10",
    ]);
  });

  it.each([
    [{ gathering: true }, "Reading the list"],
    [{ gathering: true, now: true }, "Waiting for the starting list"],
    [{ trouble: "unread", readAt: "2020-01-01T00:00:00Z" }, /could not be read\. Last read/],
    [{ trouble: "old", newAt: "2020-01-01T00:00:00Z" }, /lists or accounts was last read/],
    [{ trouble: "never-read" }, /never read completely/],
    [{ trouble: "no-profile" }, /no quality profile/],
  ] as [Partial<KeptList>, string | RegExp][])("says %j", async (over, line) => {
    const { panel } = await show(keptListsServer(listed(over)));
    expect(within(panel).getByText(line)).toBeInTheDocument();
  });

  it.each([
    ["unread", "This list could not be read."],
    ["other-sources", "This collection is not a list of the same titles for everyone any more."],
  ])("can be stopped while it cannot be changed (%s)", async (why, words) => {
    const s = keptListsServer(listed());
    s.at.now = { keepable: false, why };
    const { panel } = await show(s);
    expect(within(panel).getByText(words)).toBeInTheDocument();
    expect(inPanel(panel, "Stop keeping")).toBeEnabled();
    expect(within(panel).queryByRole("button", { name: "Change" })).toBeNull();
  });

  it("only shows it to whoever may not change it", async () => {
    const { panel } = await show(
      keptListsServer(listed({ titles: { asking: 2 } })),
      admins("library.view", "sources.view"),
    );
    expect(panel).toHaveTextContent("2 new titles. Keep them?");
    for (const name of ["Yes", "No", "Change", "Stop keeping"])
      expect(within(panel).queryByRole("button", { name })).toBeNull();
  });
});

describe("a viewer's watchlist", () => {
  const at = (s: Server, viewer: number, opts: FakeOptions = {}) =>
    renderAppWith(
      `/viewers/${viewer}/lists`,
      (method, path, body, query) =>
        path === "/discovery/settings"
          ? { enabled: true }
          : path === `/discovery/users/${viewer}/`
            ? []
            : s.route(method, path, body, query),
      { problemsEmpty: true, ...opts },
    );

  const choice = () =>
    screen.findByRole("group", { name: "What is added to this watchlist" }, WAIT);
  const chosen = (row: HTMLElement) =>
    within(row)
      .getAllByRole("radio")
      .filter((radio) => (radio as HTMLInputElement).checked)
      .map((radio) => radio.closest("label")?.textContent);

  it("has one choice, which is nothing until it is made", async () => {
    const { fake } = at(keptListsServer(), 2);
    const row = await choice();
    expect(chosen(row)).toEqual(["Do nothing"]);
    expect(within(row).getAllByRole("radio")).toHaveLength(3);
    expect(await screen.findByText("Nothing on the watchlist", {}, WAIT)).toBeInTheDocument();
    expect(reads(fake)[0]?.path).toBe("/kept-lists?source=watchlist%3A2");
  });

  it("asks for what is added, and stops after a question", async () => {
    const { fake } = at(keptListsServer(), 2);
    const row = await choice();
    pick(row, "Ask me before it is kept");
    await screen.findByText("What was on it before is not asked for.", {}, WAIT);
    expect(chosen(row)).toEqual(["Ask me before it is kept"]);
    expect(screen.getByRole("link", { name: "Open requests" })).toHaveAttribute(
      "href",
      "/releases/pinned",
    );
    pick(row, "Do nothing");
    await screen.findByText("Open requests stay until you answer them.", {}, WAIT);
    fireEvent.click(screen.getAllByRole("button", { name: "Stop asking" }).at(-1)!);
    await waitFor(() => expect(chosen(row)).toEqual(["Do nothing"]), WAIT);
    expect(bodies(fake, "PUT", "/kept-lists/asks")).toEqual([
      { source: "watchlist:2", asks: true },
      { source: "watchlist:2", asks: false },
    ]);
  });

  it("is kept by itself only after its preview, and then does not ask", async () => {
    const s = keptListsServer();
    s.at.asking = [{ source: "watchlist:2", viewer: 2, waiting: 3 }];
    const { fake } = at(s, 2);
    const row = await choice();
    expect(await screen.findByText("3 more wait, because ten are open.")).toBeInTheDocument();
    pick(row, "Keep it");
    const panel = await screen.findByRole("dialog", {}, WAIT);
    expect(puts(fake)).toEqual([]);
    expect(chosen(row)).toEqual(["Ask me before it is kept"]);
    await later(panel, "Keep 344 titles");
    press(panel, "Keep 344 titles");
    await later(panel, "Stop keeping");
    expect(chosen(row)).toEqual(["Keep it"]);
  });

  it("asks instead of keeping after a question", async () => {
    at(keptListsServer(listed({ source: "watchlist:2" })), 2);
    const row = await choice();
    expect(chosen(row)).toEqual(["Keep it"]);
    pick(row, "Ask me before it is kept");
    await screen.findByText(STOPS, {}, WAIT);
    fireEvent.click(screen.getAllByRole("button", { name: "Stop keeping" }).at(-1)!);
    await waitFor(() => expect(chosen(row)).toEqual(["Ask me before it is kept"]), WAIT);
  });

  it("cannot be made to ask while Keep is off, and says why", async () => {
    const s = keptListsServer();
    s.at.missing = ["keep"];
    at(s, 2);
    const ask = within(await choice()).getByRole("radio", { name: "Ask me before it is kept" });
    expect(ask).toBeDisabled();
    expect(ask).toHaveAccessibleDescription("Keep is switched off on this server.");
  });

  it("can still end the asking while Keep is off", async () => {
    const s = keptListsServer();
    s.at.missing = ["keep"];
    s.at.asking = [{ source: "watchlist:2", viewer: 2, waiting: 0, trouble: "rests" }];
    at(s, 2);
    const row = await choice();
    expect(
      await screen.findByText("This person is switched off. Nothing is asked for meanwhile."),
    ).toBeInTheDocument();
    pick(row, "Do nothing");
    await screen.findByText("Open requests stay until you answer them.", {}, WAIT);
    fireEvent.click(screen.getAllByRole("button", { name: "Stop asking" }).at(-1)!);
    await waitFor(() => expect(chosen(row)).toEqual(["Do nothing"]), WAIT);
  });

  it("says why the choice was refused", async () => {
    const s = keptListsServer();
    s.at.write = () => refuse(409, "older_server");
    at(s, 2);
    const row = await choice();
    pick(row, "Ask me before it is kept");
    expect(
      (await screen.findAllByText("Update all Ether servers first.", {}, WAIT)).length,
    ).toBeGreaterThan(0);
    expect(chosen(row)).toEqual(["Do nothing"]);
  });

  it("links to the viewers' watchlists while they are switched off", async () => {
    const s = keptListsServer();
    s.at.now = { keepable: false, why: "watchlists-off" };
    at(s, 2);
    pick(await choice(), "Keep it");
    const panel = await screen.findByRole("dialog", {}, WAIT);
    const link = await within(panel).findByRole("link", { name: "Turn it on in Viewers" }, WAIT);
    expect(link).toHaveAttribute("href", "/viewers/watchlists");
    expect(within(panel).queryByRole("button", { name: /^Keep/ })).toBeNull();
  });

  it("of another viewer is shown without buttons to whoever may only see viewers", async () => {
    at(
      keptListsServer(listed({ source: "watchlist:3" })),
      3,
      admins("sources.manage", "viewers.view", "library.view"),
    );
    for (const radio of within(await choice()).getAllByRole("radio")) expect(radio).toBeDisabled();
    const panel = await openDrawer("Kept titles");
    await within(panel).findByText("Everything", {}, WAIT);
    expect(within(panel).queryByRole("button", { name: "Stop keeping" })).toBeNull();
  });
});
