import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeptRequest, KeptRequestPerson } from "../lib/keptRequests";
import type { FakeOptions } from "../mock/server";
import { calls } from "./harness";
import { admins, polls, refuse } from "./kept-lists-server";
import { renderAppWith, type ExtraRoute } from "./routes";

const WAIT = { timeout: 6000 };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const HOUR_AGO = new Date(Date.now() - 3_600_000).toISOString();
const asks = (name: string | undefined, over: Partial<KeptRequestPerson> = {}) => ({
  ...(name ? { name } : {}),
  via: "watchlist",
  state: "open" as const,
  askedAt: HOUR_AGO,
  ...over,
});
const film = (id: number, over: Partial<KeptRequest> = {}): KeptRequest => ({
  id,
  key: `100000000000000${id}`,
  kind: "movie",
  title: `Film ${id}`,
  year: 2020 + id,
  revision: id,
  openedAt: HOUR_AGO,
  profile: "HD",
  people: [asks("Alex")],
  ...over,
});
const answered = (id: number, over: Partial<KeptRequest> = {}) =>
  film(id, {
    openedAt: undefined,
    answeredAt: HOUR_AGO,
    people: [asks("Alex", { state: "approved" })],
    ...over,
  });

/** A server for requests: what it has can be changed between two requests of the page. */
function server(open: KeptRequest[], done: KeptRequest[] = []) {
  const at = {
    open,
    done,
    /** Keep is switched off. */
    off: false,
    /** Answers the next write in place of the server, once. */
    write: undefined as Response | undefined,
    read: undefined as (() => Response) | undefined,
  };
  const route: ExtraRoute = (method, path, _, query) => {
    if (path === "/kept-lists") return { ready: true, missing: [], lists: [], asking: [] };
    if (!path.startsWith("/kept-requests")) return undefined;
    if (method === "GET") {
      if (at.read) return at.read();
      const all = query.get("state") === "open" ? at.open : at.done;
      const from = Number(query.get("after") ?? 0);
      const to = Math.min(from + Number(query.get("limit")), all.length);
      return {
        open: at.open.length,
        ...(at.off ? { off: true } : {}),
        requests: all.slice(from, to),
        profiles: ["HD", "4K"],
        ...(to < all.length ? { next: String(to) } : {}),
      };
    }
    if (path.endsWith("/seen")) return { seen: true };
    const instead = at.write;
    at.write = undefined;
    if (instead) return instead;
    const id = Number(path.split("/")[2]);
    if (path.endsWith("/allow")) at.done = at.done.filter((q) => q.id !== id);
    else at.open = at.open.filter((q) => q.id !== id);
    return { answered: true };
  };
  return { at, route };
}

const open = (s: ReturnType<typeof server>, opts: FakeOptions = {}) =>
  renderAppWith("/releases/pinned", s.route, { problemsEmpty: true, ...opts });
const requestsButton = () => screen.queryByRole("button", { name: /^(\d+ requests?|Requests)$/ });
async function openPanel(name: string) {
  fireEvent.click(await screen.findByRole("button", { name }, WAIT));
  return screen.findByRole("dialog", { name: "Requests" }, WAIT);
}
const row = (panel: HTMLElement, name: string) =>
  within(panel).findByRole("listitem", { name }, WAIT);
const press = (at: HTMLElement, name: string | RegExp) =>
  fireEvent.click(within(at).getByRole("button", { name }));
type Fake = ReturnType<typeof open>["fake"];
const bodies = (fake: Fake, path: string) => calls(fake, "POST", path).map(({ body }) => body);

describe("the requests of people", () => {
  it("shows nothing until somebody has asked, and nothing where Keep is not", async () => {
    const s = server([]);
    const poll = polls();
    const { fake } = open(s);
    await waitFor(() => expect(calls(fake, "GET", "/kept-requests")).toHaveLength(2), WAIT);
    await act(async () => {});
    expect(requestsButton()).toBeNull();
    s.at.open = [film(1)];
    await act(async () => poll(30_000));
    await screen.findByRole("button", { name: "1 request" }, WAIT);
    s.at.read = () => refuse(503, "keep_unavailable");
    await act(async () => poll(30_000));
    await waitFor(() => expect(requestsButton()).toBeNull(), WAIT);
  });

  it("does not look again and again where Keep is off and nobody has asked", async () => {
    const s = server([]);
    s.at.off = true;
    const poll = polls();
    const { fake } = open(s);
    await waitFor(() => expect(calls(fake, "GET", "/kept-requests")).toHaveLength(2), WAIT);
    await act(async () => {});
    await act(async () => poll(30_000));
    expect(calls(fake, "GET", "/kept-requests")).toHaveLength(2);
  });

  it("looks on where Keep is off and somebody waits", async () => {
    const s = server([film(1)]);
    s.at.off = true;
    const poll = polls();
    open(s);
    await screen.findByRole("button", { name: "1 request" }, WAIT);
    s.at.open = [film(1), film(2)];
    await act(async () => poll(30_000));
    await screen.findByRole("button", { name: "2 requests" }, WAIT);
  });

  it("says beside the name who cannot see the title now", async () => {
    open(server([film(1, { people: [asks("Alex", { cannotSee: true }), asks("Sam")] })]));
    const item = await row(await openPanel("1 request"), "Film 1 (2021)");
    expect(item).toHaveTextContent("Alex (cannot see it now), Sam · 1 hour ago");
    expect(within(item).getByRole("button", { name: /^Yes/ })).toBeEnabled();
  });

  it("asks nothing without the permission for Sources", async () => {
    const { fake } = open(server([film(1)]), admins("viewers.manage", "library.view"));
    // The page itself is there, with what it reads at the same time.
    await screen.findByRole("heading", { name: "Releases" }, WAIT);
    await waitFor(() => expect(fake.state.calls.length).toBeGreaterThan(0), WAIT);
    expect(calls(fake, "GET", "/kept-requests")).toHaveLength(0);
  });

  it("says what is asked for and by whom, and marks it as seen once", async () => {
    const poll = polls();
    const { fake } = open(
      server([
        film(1, { new: true, people: [asks("Alex"), asks("Sam"), asks(undefined)] }),
        film(2, { title: undefined, people: [asks(undefined), asks(undefined)] }),
        film(3, { kept: "ready", versions: [{ name: "Phones", for: "" }] }),
        film(4, {
          versions: [
            { name: "Phones", for: "" },
            { name: "4K", for: "movie" },
          ],
        }),
      ]),
    );
    const panel = await openPanel("4 requests");
    expect(await row(panel, "Film 1 (2021)")).toHaveTextContent(
      "Alex, Sam and 1 more · 1 hour ago",
    );
    expect(await row(panel, "Title 1000000000000002")).toHaveTextContent("2 people");
    expect(await row(panel, "Film 3 (2023)")).toHaveTextContent(
      "Kept already. With a yes it is kept for them too.",
    );
    expect(await row(panel, "Film 3 (2023)")).not.toHaveTextContent("other versions");
    expect(await row(panel, "Film 4 (2024)")).toHaveTextContent(
      "Kept in other versions too: Phones, 4K",
    );
    await act(async () => poll(30_000));
    expect(bodies(fake, "/kept-requests/seen")).toEqual([{ ids: [1] }]);
  });

  it("keeps a title after a yes, as it was asked for", async () => {
    const { fake } = open(server([film(1), film(2)]));
    const panel = await openPanel("2 requests");
    press(await row(panel, "Film 1 (2021)"), "Yes, keep Film 1 (2021)");
    await waitFor(
      () => expect(within(panel).queryByRole("listitem", { name: "Film 1 (2021)" })).toBeNull(),
      WAIT,
    );
    expect(bodies(fake, "/kept-requests/1/answer")).toEqual([{ revision: 1, yes: true }]);
  });

  it("can keep it with another profile, and another part of a show", async () => {
    const { fake } = open(server([film(1, { kind: "show" })]));
    const item = await row(await openPanel("1 request"), "Film 1 (2021)");
    press(item, "Choose");
    expect(within(item).getByLabelText("Quality profile")).toHaveTextContent("HD");
    expect(within(item).getByLabelText("How much of it")).toHaveTextContent("What was asked for");
    const [profile, amount] = item.querySelectorAll("select");
    fireEvent.change(profile!, { target: { value: "4K" } });
    fireEvent.change(amount!, { target: { value: "first" } });
    press(item, /^Yes/);
    await waitFor(
      () =>
        expect(bodies(fake, "/kept-requests/1/answer")).toEqual([
          { revision: 1, yes: true, profile: "4K", shows: { seasons: [1], future: false } },
        ]),
      WAIT,
    );
  });

  it("does not offer another profile for what is kept already", async () => {
    open(server([film(1, { kept: "looking" })]));
    const item = await row(await openPanel("1 request"), "Film 1 (2021)");
    expect(within(item).queryByRole("button", { name: "Choose" })).toBeNull();
  });

  it("sends a word with a no", async () => {
    const { fake } = open(server([film(1)]));
    const panel = await openPanel("1 request");
    const item = await row(panel, "Film 1 (2021)");
    press(item, /^No to/);
    const word = within(item).getByLabelText("Why not (optional)");
    expect(word).toHaveAttribute("maxlength", "280");
    fireEvent.change(word, { target: { value: " too long " } });
    press(item, "Say no");
    await within(panel).findByText("Nobody is waiting", {}, WAIT);
    expect(bodies(fake, "/kept-requests/1/answer")).toEqual([
      { revision: 1, yes: false, word: "too long" },
    ]);
  });

  it("says why an answer was refused and reads again", async () => {
    const s = server([film(1)]);
    s.at.write = refuse(409, "changed");
    const { fake } = open(s);
    const item = await row(await openPanel("1 request"), "Film 1 (2021)");
    s.at.open = [film(1, { revision: 9 })];
    press(item, /^Yes/);
    expect(await within(item).findByRole("alert", {}, WAIT)).toHaveTextContent(
      "This request was changed meanwhile.",
    );
    press(item, /^Yes/);
    await waitFor(
      () => expect(bodies(fake, "/kept-requests/1/answer").at(-1)).toMatchObject({ revision: 9 }),
      WAIT,
    );
  });

  it("shows what was answered, and allows again what was refused", async () => {
    const no = asks("Sam", { state: "declined", word: "too long" });
    const { fake } = open(
      server([], [answered(1, { kept: "looking" }), answered(2), answered(3, { people: [no] })]),
    );
    const panel = await openPanel("Requests");
    expect(await row(panel, "Film 1 (2021)")).toHaveTextContent("Yes · Alex · Looking for a copy");
    expect(await row(panel, "Film 2 (2022)")).toHaveTextContent("Yes · Alex · Not kept any more");
    const refused = await row(panel, "Film 3 (2023)");
    expect(refused).toHaveTextContent("No · Sam · too long");
    press(refused, "Allow Film 3 (2023) again");
    await waitFor(() => expect(refused).not.toBeInTheDocument(), WAIT);
    expect(bodies(fake, "/kept-requests/3/allow")).toHaveLength(1);
  });

  it("reaches every open one, and marks those of each page as seen", async () => {
    const all = Array.from({ length: 51 }, (_, i) =>
      film(1, { id: i + 1, title: `T${i}`, new: true }),
    );
    const poll = polls();
    const s = server(all);
    const { fake } = open(s);
    const panel = await openPanel("51 requests");
    await row(panel, "T0 (2021)");
    expect(within(panel).getAllByRole("listitem")).toHaveLength(50);
    press(panel, "Show more");
    await row(panel, "T50 (2021)");
    expect(within(panel).queryByRole("button", { name: "Show more" })).toBeNull();
    await waitFor(
      () =>
        expect(
          bodies(fake, "/kept-requests/seen").flatMap((b) => (b as { ids: number[] }).ids),
        ).toEqual(all.map(({ id }) => id)),
      WAIT,
    );
    // Reading again keeps both pages.
    s.at.open = [...all, film(1, { id: 99, title: "New" })];
    await act(async () => poll(30_000));
    await row(panel, "New (2021)");
    expect(within(panel).getAllByRole("listitem")).toHaveLength(52);
  });

  it("reads the answered ones page by page", async () => {
    const all = Array.from({ length: 60 }, (_, i) => answered(1, { id: i + 1, title: `T${i}` }));
    open(server([], all));
    const panel = await openPanel("Requests");
    await row(panel, "T0 (2021)");
    expect(within(panel).getAllByRole("listitem")).toHaveLength(50);
    press(panel, "Show more");
    await row(panel, "T59 (2021)");
    expect(within(panel).getAllByRole("listitem")).toHaveLength(60);
    expect(within(panel).queryByRole("button", { name: "Show more" })).toBeNull();
  });

  it("has no buttons for whoever may only look", async () => {
    open(
      server([film(1)], [answered(2, { people: [asks("Sam", { state: "declined" })] })]),
      admins("sources.view"),
    );
    const panel = await openPanel("1 request");
    await row(panel, "Film 1 (2021)");
    await row(panel, "Film 2 (2022)");
    for (const name of [/^Yes/, /^No/, /^Allow/, "Choose"])
      expect(within(panel).queryByRole("button", { name })).toBeNull();
  });
});
