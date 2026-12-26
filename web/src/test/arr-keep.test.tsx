import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ArrKeep, type ArrKeepAnswer } from "../pages/settings/ArrKeep";
import { calls, renderApp } from "./harness";

afterEach(cleanup);
beforeEach(() => void vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => void vi.useRealTimers());
afterEach(() => void vi.unstubAllGlobals());

/** The page asks again after a while. */
const later = () => act(() => vi.advanceTimersByTimeAsync(3000));

async function connection() {
  const { fake } = renderApp("/services");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  const row = within(await screen.findByRole("region", { name: "Home server" }));
  const read = await row.findByRole("button", { name: "Read titles" });
  return { fake, row, read };
}

it("keeps what a connection has only after its summary was confirmed", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  expect(await row.findByText("Reading titles: 180 of 420")).toBeVisible();
  await later(); // still reading
  await later();
  const keep = await row.findByRole("button", { name: "Keep" });
  expect(calls(fake, "POST", "/arr-integrations/").some((c) => c.path.endsWith("/confirm"))).toBe(
    false,
  );

  // What there is, what is left out, and what the person has to know of it.
  expect(row.getByText("Files to look for on your accounts").nextSibling).toHaveTextContent("371");
  expect(row.getByText(/Ether can't read the whole list of Offcloud/)).toBeVisible();
  // Each title is in one number.
  const count = (label: string) => Number(row.getByText(label).nextSibling?.textContent);
  expect(
    ["Movies", "Unmonitored, kept only if found", "Unmonitored, nothing to look for"]
      .concat("Kept already, left as they are", "Not recognized")
      .reduce((sum, label) => sum + count(label), 0),
  ).toBe(420);
  expect(
    row.getByText(/^Leave Radarr on until all titles are in, then switch it off/),
  ).toBeVisible();
  const profiles = within(row.getByRole("group", { name: "Quality profiles" }));
  expect(profiles.getByText(/^Playing goes by the profile of the library/)).toBeVisible();
  fireEvent.click(row.getByRole("button", { name: "Not recognized, or not all of it: 1" }));
  expect(row.getByText("Glass Harbour (2019)")).toBeVisible();

  fireEvent.click(row.getByRole("switch", { name: "Also get what is only on a disk" }));
  const usenet = row.getByRole("switch", { name: /^Search for copies from Usenet/ });
  fireEvent.click(usenet);
  await waitFor(() => expect(usenet).toBeChecked()); // with its numbers
  fireEvent.click(row.getByRole("button", { name: /Ultra-HD/ }));
  fireEvent.click(await screen.findByRole("option", { name: "4K" }));
  fireEvent.click(keep);
  expect(await row.findByText("420 titles still to do")).toBeVisible();
  expect(calls(fake, "POST", "/arr-integrations/").at(-1)?.body).toEqual({
    disk: true,
    usenet: true,
    profiles: { "1": "1080p", "2": "4K" },
    collections: true,
  });
  // What it waits for, beside how many do.
  expect(row.getByText(/^3 titles are tried again later/)).toHaveTextContent(
    "Waiting for Real-Debrid, which can't be read now.",
  );
  expect(row.queryByText(/^No debrid account takes new torrents/)).toBeNull();
  await later();
  await later();
  expect(await row.findByRole("button", { name: "Read titles" })).toBeVisible();
});

it("can be stopped while it runs", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  fireEvent.click(await row.findByRole("button", { name: "Keep" }));
  fireEvent.click(await row.findByRole("button", { name: "Stop" }));
  await waitFor(() => expect(calls(fake, "DELETE", "/arr-integrations/")).toHaveLength(1));
  expect(await row.findByRole("button", { name: "Read titles" })).toBeVisible();
});

it("says before and after the confirmation that no account takes what is missing", async () => {
  const { fake, row, read } = await connection();
  for (const p of fake.state.config.debrid?.providers ?? []) p.enabled = false;
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  const keep = await row.findByRole("button", { name: "Keep" });
  expect(row.getByText(/^No debrid account takes new torrents/)).toBeVisible();
  fireEvent.click(keep);
  await row.findByText("420 titles still to do");
  expect(row.getByText(/^No debrid account takes new torrents/)).toBeVisible();
});

/** An answer of the server in place of the mock's. */
const answers = (over: Partial<ArrKeepAnswer>): ArrKeepAnswer => ({
  state: "ready",
  titles: 1,
  read: 1,
  films: 1,
  shows: 0,
  unmonitored: 0,
  idle: 0,
  kept: 0,
  unrecognized: 0,
  episodes: 0,
  files: 1,
  disk: 0,
  unwanted: 0,
  unknown: 0,
  ...over,
});

function show(answer: ArrKeepAnswer, disabled = false) {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => Promise.resolve(Response.json(answer))),
  );
  render(<ArrKeep connection="films" app="Radarr" disabled={disabled} />);
}

it("says that it waits for an older server", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => Promise.resolve(Response.json(answers({ state: "running", olderServer: true })))),
  );
  render(<ArrKeep connection="films" app="Radarr" />);
  expect(await screen.findByText("Update all Ether servers first.")).toBeVisible();
  expect(screen.getByRole("button", { name: "Stop" })).toBeEnabled();
});

it("says what of the server could not be read", async () => {
  show(
    answers({
      historyCut: true,
      profiles: [{ id: 4, name: "", titles: 1 }],
      unknown: 1,
      leftOut: [{ name: "Harbour Lights", why: "unknown", episodes: ["S01E09"], of: 3 }],
    }),
  );
  expect(await screen.findByText(/^Radarr didn't answer for all of its history/)).toBeVisible();
  expect(screen.getByText(/^Profile 4/)).toBeVisible(); // its name is not known now
  expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: /^Not recognized, or not all of it/ }));
  expect(screen.getByText(/S01E09 \+2$/)).toBeVisible();
});

it("says that it reads the history once all titles are read", async () => {
  show(answers({ state: "reading" }));
  expect(await screen.findByText("Reading where the files came from")).toBeVisible();
});

it("can be ended while its connection is off, and does not begin then", async () => {
  show(answers({ state: "running" }), true);
  expect(await screen.findByRole("button", { name: "Stop" })).toBeEnabled();
  cleanup();
  show(answers({ state: "none" }), true);
  await act(() => vi.advanceTimersByTimeAsync(50));
  expect(screen.queryByRole("button")).toBeNull();
});

const phones = { id: "v_1", name: "Phones", profile: "1080p" };

it("reads for the version that was chosen", async () => {
  const { fake } = renderApp("/services");
  fake.state.config.keep = { enabled: true, versions: [phones] };
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  const row = within(await screen.findByRole("region", { name: "Home server" }));
  const read = await row.findByRole("button", { name: "Read titles" });
  const version = row.getByRole("button", { name: /^Keep them in the version/ });
  expect(version).toHaveTextContent("As new titles");
  expect(row.getByText(/^New titles get the versions that the household keeps/)).toBeVisible();
  expect(row.queryByText(/count as chosen by hand/)).toBeNull();
  expect(row.queryByText(/^Its quality profile is/)).toBeNull();
  fireEvent.click(version);
  fireEvent.click(await screen.findByRole("option", { name: "Phones" }));
  expect(
    await row.findByText(/^Its quality profile is 1080p\. Titles that are kept/),
  ).toHaveTextContent(/kept in this version alone\. All of them count as chosen by hand/);
  fireEvent.click(read);
  expect(
    await row.findByText("For the version Phones, with the quality profile 1080p"),
  ).toBeVisible();
  expect(calls(fake, "POST", "/arr-integrations/").at(-1)?.body).toEqual({ version: "v_1" });
  await later();
  await later();
  expect(await row.findByRole("button", { name: "Keep" })).toBeEnabled();
  // All titles get the profile of the version.
  expect(row.queryByRole("group", { name: "Quality profiles" })).toBeNull();
});

it("says nothing of versions while there is one", async () => {
  const { fake, row, read } = await connection();
  expect(row.queryByText(/version/i)).toBeNull();
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  expect(calls(fake, "POST", "/arr-integrations/").at(-1)?.body ?? null).toBeNull();
  expect(row.queryByText(/version/i)).toBeNull();
});

/** What the server answers (arrImportAnswer in internal/app/arr_import_test.go). */
const ANSWER = `{"state":"ready","titles":4,"read":4,"noAdds":true,"version":"v_1","versions":[{"id":"household"},{"id":"v_1","name":"Phones","profile":"Small"}],"parts":1,"partEpisodes":8,"partAdded":1,"partsOf":[{"name":"Long Ferry","year":2018,"why":"part","of":7},{"name":"Paper Lighthouse","year":2015,"why":"if-missing","of":1}],"ifFound":1,"added":2,"switchedOff":1,"films":0,"shows":2,"unmonitored":1,"idle":0,"kept":0,"unrecognized":0,"episodes":1,"files":0,"disk":0,"unwanted":1,"unknown":0}`;

it("names the shows of which there is only a part, and keeps them whole if asked", async () => {
  show(JSON.parse(ANSWER) as ArrKeepAnswer);
  expect(
    await screen.findByText("For the version Phones, with the quality profile Small"),
  ).toBeVisible();
  expect(
    screen.getByText(/^Shows that are kept already get 2 more episodes\. They are searched for/),
  ).toBeVisible();
  expect(
    screen.getByText("1 episode that Radarr monitors is switched off in Ether. It stays off."),
  ).toBeVisible();
  expect(screen.getByText(/^1 show is kept already, and Radarr has only a part/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Shows that may have only a part: 2" }));
  expect(screen.getByText("Long Ferry (2018)")).toHaveTextContent("7 episodes to search for");
  expect(screen.getByText("Paper Lighthouse (2015)")).toHaveTextContent(
    "Up to 1 episode to search for. Only if copies are missing",
  );
  expect(screen.getByText(/^1 unmonitored show that you keep already gets/)).toBeVisible();
  expect(screen.getByText(/^Up to 8 episodes to search for\./)).toBeVisible();
  const whole = screen.getByRole("switch", { name: /^Keep these shows whole in this version/ });
  expect(whole).not.toBeChecked();
  const sent = () =>
    JSON.parse(String(vi.mocked(fetch).mock.calls.at(-1)?.[1]?.body)) as { whole?: boolean };
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  expect(sent()).toEqual({ profiles: {}, disk: false, usenet: false, whole: false });
  await waitFor(() => expect(whole).toBeEnabled());
  fireEvent.click(whole);
  expect(screen.getByText(/^Shows that are kept already get 3 more episodes/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  expect(sent()).toEqual({ profiles: {}, disk: false, usenet: false, whole: true });
});

it("sends no version for titles that come as new ones do", async () => {
  const { fake } = renderApp("/services");
  fake.state.config.keep = { enabled: true, versions: [phones] };
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  const there = within(await screen.findByRole("region", { name: "Home server" }));
  const read = await there.findByRole("button", { name: "Read titles" });
  expect(there.queryByText(/most episodes first/)).toBeNull(); // that is for shows
  fireEvent.click(read);
  await there.findByText("Reading titles: 180 of 420");
  expect(calls(fake, "POST", "/arr-integrations/").at(-1)?.body ?? null).toBeNull();
});

it("says where to begin with several servers of shows", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(() =>
      Promise.resolve(
        Response.json(answers({ state: "none", versions: [{ id: "household" }, phones] })),
      ),
    ),
  );
  render(<ArrKeep connection="shows" app="Sonarr" />);
  expect(
    await screen.findByText("With several servers, read the one with the most episodes first."),
  ).toBeVisible();
});

it("asks for the numbers again with what is only on a disk", async () => {
  const there = answers({ version: "v_1", versions: [{ id: "household" }, phones], disk: 3 });
  let down = false;
  const fetched = vi.fn((url: string) =>
    Promise.resolve(
      down && url.includes("disk=")
        ? Response.json({ error: "down" }, { status: 503 })
        : Response.json(url.includes("disk=true") ? { ...there, added: 3, ifFound: 2 } : there),
    ),
  );
  vi.stubGlobal("fetch", fetched);
  render(<ArrKeep connection="shows" app="Sonarr" />);
  const disk = await screen.findByRole("switch", { name: "Also get what is only on a disk" });
  expect(screen.getByText(/^Nothing was looked for on your accounts yet/)).toBeVisible();
  expect(screen.queryByText(/more episodes/)).toBeNull();
  fireEvent.click(disk);
  expect(await screen.findByText(/get 3 more episodes\. They are searched for/)).toBeVisible();
  expect(
    screen.getByText(/^2 unmonitored shows that you keep already get this version only if/),
  ).toBeVisible();
  await waitFor(() => expect(disk).toBeChecked());
  // Without other numbers the switch stays with those that are there.
  down = true;
  fireEvent.click(disk);
  expect(await screen.findByRole("alert")).toBeVisible();
  await waitFor(() => expect(disk).toBeEnabled());
  expect(disk).toBeChecked();
  expect(screen.getByText(/get 3 more episodes/)).toBeVisible();
});

it("asks also for shows that are a part only if copies are missing", async () => {
  show(
    answers({
      version: "v_1",
      versions: [{ id: "household" }, phones],
      ifFound: 1,
      partEpisodes: 3,
      partsOf: [{ name: "Paper Lighthouse", of: 3, why: "if-missing" }],
    }),
  );
  fireEvent.click(await screen.findByRole("switch", { name: /^Keep these shows whole/ }));
  expect(screen.queryByText(/has only a part/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  expect(JSON.parse(String(vi.mocked(fetch).mock.calls.at(-1)?.[1]?.body))).toEqual({
    profiles: {},
    disk: false,
    usenet: false,
    whole: true,
  });
});

it("can only be cancelled once its version is gone", async () => {
  show(answers({ version: "v_1" })); // and there is only one left
  expect(
    await screen.findByText("The household does not have this version any more."),
  ).toBeVisible();
  expect(screen.getByRole("button", { name: "Keep" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
});

it.each([
  ["import_version", "The household does not have this version any more."],
  ["older_server", "Update all Ether servers first."],
])("says why a version is refused: %s", async (code, words) => {
  const there = answers({ state: "none", versions: [{ id: "household", name: "Cinema" }, phones] });
  vi.stubGlobal(
    "fetch",
    vi.fn((_: string, init?: RequestInit) =>
      Promise.resolve(
        init?.method === "POST"
          ? Response.json({ code, error: "In English" }, { status: 409 })
          : Response.json(there),
      ),
    ),
  );
  render(<ArrKeep connection="films" app="Radarr" />);
  expect(await screen.findByRole("button", { name: /^Keep them in/ })).toHaveTextContent(
    "As new titles",
  );
  fireEvent.click(screen.getByRole("button", { name: "Read titles" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(words);
});

it("leaves out what came from Usenet unless it is to be searched for", async () => {
  const usenetOf = [
    { name: "Harbour Lights", year: 2019 },
    { name: "Signal", of: 3 },
  ];
  const without = answers({
    films: 4,
    usenet: 1,
    usenetShows: 1,
    usenetEpisodes: 3,
    usenetOf,
    untold: 1,
  });
  show(without);
  expect(await screen.findByText(/^1 title has a copy from Usenet/)).toHaveTextContent(
    "Without the NZB it is left out, and a later import finds it again.",
  );
  expect(screen.getByText(/^1 show comes without the episodes/)).toHaveTextContent(
    "copies from Usenet: 3. They are switched off there",
  );
  expect(screen.getByText(/^Radarr doesn't say which download 1 file is from/)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Titles with copies from Usenet: 2" }));
  expect(screen.getByText("Harbour Lights (2019)")).toBeVisible();
  expect(screen.getByText("3 episodes")).toBeVisible();
  const asked: [string, unknown][] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string, init?: RequestInit) => {
      asked.push([url, init?.body]);
      return Promise.resolve(Response.json({ ...without, films: 5, shows: 1 }));
    }),
  );
  const again = screen.getByRole("switch", { name: /^Search for copies from Usenet/ });
  expect(again).not.toBeChecked();
  fireEvent.click(again);
  await waitFor(() => expect(again).toBeChecked());
  expect(asked[0]?.[0]).toContain("/keep?disk=false&usenet=true");
  expect(screen.getByText("Movies").nextSibling).toHaveTextContent("5");
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  await waitFor(() => expect(asked).toHaveLength(2));
  expect(JSON.parse(asked[1]?.[1] as string)).toEqual({ profiles: {}, disk: false, usenet: true });
});

const inPage = (answer: ArrKeepAnswer) => {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => Promise.resolve(Response.json(answer))),
  );
  render(
    <MemoryRouter>
      <ArrKeep connection="films" app="Radarr" />
    </MemoryRouter>,
  );
};

const followed = {
  films: 4,
  collections: 2,
  collectionsOf: ["Harbour Collection", "Signal Collection"],
  missingFilms: 1,
  missing: [{ key: "1000702", name: "Harbour Lights", year: 2019 }],
};

it("keeps the new movies of the collections that the server follows", async () => {
  inPage(answers(followed));
  expect(await screen.findByText(/^2 movie collections are monitored there/)).toHaveTextContent(
    "What Radarr has unmonitored stays out.",
  );
  fireEvent.click(screen.getByRole("button", { name: "Monitored collections: 2" }));
  expect(screen.getByText("Signal Collection")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /^Released, not in Radarr/ }));
  expect(screen.getByRole("link", { name: "Harbour Lights (2019)" })).toHaveAttribute(
    "href",
    "/libraries?title=1000702",
  );
  const follow = screen.getByRole("switch", { name: /^Keep their new movies/ });
  expect(follow).toBeChecked();
  const sent = () =>
    vi
      .mocked(fetch)
      .mock.calls.flatMap(([, init]) =>
        init?.method === "POST" ? [JSON.parse(init.body as string) as object] : [],
      );
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  await waitFor(() =>
    expect(sent()).toEqual([{ profiles: {}, disk: false, usenet: false, collections: true }]),
  );
  await waitFor(() => expect(follow).toBeEnabled());
  fireEvent.click(follow);
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  await waitFor(() =>
    expect(sent()[1]).toEqual({ profiles: {}, disk: false, usenet: false, collections: false }),
  );
});

it("does not switch collections on by itself for a further version", async () => {
  inPage(answers({ ...followed, version: "v_1", versions: [{ id: "household" }, phones] }));
  expect(await screen.findByRole("switch", { name: /^Keep their new movies/ })).not.toBeChecked();
  expect(screen.getByText(/not in this one, so this is off/)).toBeVisible();
});

it("says what the collections lack, or that they were not read", async () => {
  inPage(answers({ ...followed, collectionNeeds: ["feed"] }));
  expect(
    await screen.findByText("Without these the collections are not brought over:"),
  ).toBeVisible();
  expect(screen.getByRole("link", { name: "An indexer with a release feed" })).toBeVisible();
  expect(screen.queryByRole("switch", { name: /^Keep their new movies/ })).toBeNull();
  cleanup();
  inPage(answers({ films: 1, collectionsUnread: true }));
  expect(await screen.findByText(/^Radarr didn't say which collections/)).toBeVisible();
  cleanup();
  inPage(answers({ films: 1, collectionsUnread: true, serverTooOld: "3.2.2.5080" }));
  expect(await screen.findByText(/^Radarr 3\.2\.2\.5080 is too old to say/)).toBeVisible();
  expect(screen.queryByText(/read the titles again/)).toBeNull();
  cleanup();
  inPage(answers({ state: "running", titles: 0, collections: 1 }));
  expect(await screen.findByRole("status")).toHaveTextContent(/^1 collection still to switch on$/);
});

it("says how many titles stay out as a person stopped them here", async () => {
  inPage(answers({ stopped: 2 }));
  expect((await screen.findByText("Stopped here, left out")).nextSibling).toHaveTextContent("2");
});

it("names what could not be done, and has it tried again", async () => {
  inPage(answers({ state: "none", titles: 0, collectionsGivenUp: ["Harbour Collection"] }));
  expect(await screen.findByText("Harbour Collection")).toBeVisible();
  expect(screen.getByRole("button", { name: "Read titles" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Dismiss" })).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await waitFor(() =>
    expect(
      vi
        .mocked(fetch)
        .mock.calls.some(
          ([url, init]) => String(url).endsWith("/keep/retry") && init?.method === "POST",
        ),
    ).toBe(true),
  );
  fireEvent.click(await screen.findByRole("button", { name: "Dismiss" }));
  await waitFor(() =>
    expect(
      vi
        .mocked(fetch)
        .mock.calls.filter(([, init]) => init?.method === "DELETE")
        .map(([url]) => String(url).replace(/^.*\/keep/, "")),
    ).toEqual(["/given-up"]),
  );
});

it("says before the titles are read again that the collections are not tried any more", async () => {
  const words = /^If the titles are read again, the collections above are no longer tried/;
  inPage(answers({ state: "none", titles: 0, collectionsGivenUp: ["Harbour Collection"] }));
  expect(await screen.findByText(words)).toHaveTextContent("Those that Radarr still monitors");
  cleanup();
  inPage(answers({ state: "none", titles: 0 }));
  expect(await screen.findByRole("button", { name: "Read titles" })).toBeVisible();
  expect(screen.queryByText(words)).toBeNull();
});

it("confirms the import that it showed, and shows another one anew", async () => {
  let there = answers({ ...followed, import: 7 });
  const sent: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((_: string, init?: RequestInit) => {
      if (init?.method !== "POST") return Promise.resolve(Response.json(there));
      sent.push(JSON.parse(init.body as string));
      there = answers({ ...followed, import: 9, films: 31 });
      return Promise.resolve(
        Response.json({ code: "import_changed", error: "changed" }, { status: 409 }),
      );
    }),
  );
  render(
    <MemoryRouter>
      <ArrKeep connection="films" app="Radarr" />
    </MemoryRouter>,
  );
  fireEvent.click(await screen.findByRole("switch", { name: /^Keep their new movies/ }));
  fireEvent.click(screen.getByRole("button", { name: "Keep" }));
  expect(await screen.findByText(/^The server was read again in the meantime/)).toBeVisible();
  expect(await screen.findByText("31")).toBeVisible();
  expect(sent).toEqual([
    { import: 7, profiles: {}, disk: false, usenet: false, collections: false },
  ]);
  // What was chosen for the other one is not chosen for this one.
  expect(screen.getByRole("switch", { name: /^Keep their new movies/ })).toBeChecked();
});

it("says which episodes from Usenet keep a version from a show", async () => {
  inPage(
    answers({
      version: "v_1",
      parts: 1,
      partEpisodes: 3,
      partsOf: [{ name: "Signal", why: "part", of: 3, usenet: 3, episodes: ["S01E02", "S01E05"] }],
      usenetParts: 1,
      usenetOf: [{ name: "Signal", of: 3 }],
    }),
  );
  fireEvent.click(await screen.findByText("Shows with only a part: 1"));
  expect(screen.getByText("Not brought over, from Usenet: S01E02, S01E05 +1")).toBeVisible();
  expect(screen.queryByText(/comes without the episodes/)).toBeNull();
  expect(screen.getByRole("switch", { name: /^Search for copies from Usenet/ })).not.toBeChecked();
});

it("takes the NZBs of files from Usenet from an AltMount", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  expect(await row.findByText(/^26 files came from Usenet/)).toBeVisible();
  const get = row.getByRole("button", { name: "Get NZBs from AltMount" });
  expect(get).toBeDisabled();
  expect(row.queryByLabelText("Password")).toBeNull();
  fireEvent.change(row.getByLabelText("AltMount address"), { target: { value: "mount:8080" } });
  fireEvent.click(get);

  // It asks for a login: that is no mistake of the person's.
  fireEvent.change(await row.findByLabelText("Username"), { target: { value: "me" } });
  expect(row.queryByRole("alert")).toBeNull();
  expect(get).toBeDisabled();
  fireEvent.change(row.getByLabelText("Password"), { target: { value: "secret" } });
  fireEvent.click(get);
  expect(await row.findByText("Asking AltMount: 9 of 26 files")).toBeVisible();
  expect(
    calls(fake, "POST", "/arr-integrations/").flatMap((c) =>
      c.path.endsWith("/altmount") ? [c.body] : [],
    ),
  ).toEqual([{ address: "mount:8080" }, { address: "mount:8080", user: "me", password: "secret" }]);
  expect(row.queryByLabelText("AltMount address")).toBeNull();
  await later();
  expect(await row.findByText("NZBs found in AltMount for 22 of 26 files")).toBeVisible();
  expect(row.getByText(/^4 files came from Usenet/)).toBeVisible();
  expect(row.getByRole("button", { name: "Try again" })).toBeEnabled();
  expect(row.getByRole("button", { name: "Keep" })).toBeEnabled();
});

it.each([
  ["login", "AltMount asks for a login."],
  ["away", "AltMount doesn't answer."],
  ["other", "There is no AltMount at that address."],
  ["broken", "AltMount answers with errors."],
  ["full", "The release library is full. Give it more room and try again."],
  ["ended", "The import has gone on, or the titles were read again."],
  ["failed", "Something went wrong. Try again."],
] as const)("says why it asked an AltMount for some files only: %s", async (state, words) => {
  show(answers({ unstored: 5, altMount: { state, done: 3, total: 7, found: 2 } }));
  expect(await screen.findByText(words)).toBeVisible();
  expect(screen.getByText("NZBs found in AltMount for 2 of 7 files")).toBeVisible();
  expect(screen.getByRole("button", { name: "Try again" })).toBeVisible();
});

it("says that a login is not accepted, and what else is wrong", async () => {
  let code = "altmount_login";
  vi.stubGlobal(
    "fetch",
    vi.fn((_: string, init?: RequestInit) =>
      Promise.resolve(
        init?.method === "POST"
          ? Response.json({ error: { code, message: "no" } }, { status: 409 })
          : Response.json(answers({ unstored: 1 })),
      ),
    ),
  );
  render(<ArrKeep connection="films" app="Radarr" />);
  expect(await screen.findByText(/^1 file came from Usenet/)).toBeVisible();
  fireEvent.change(screen.getByLabelText("AltMount address"), { target: { value: "mount" } });
  const get = screen.getByRole("button", { name: "Get NZBs from AltMount" });
  fireEvent.click(get);
  await screen.findByLabelText("Username");
  const login = () => {
    fireEvent.change(screen.getByLabelText("Username"), { target: { value: "me" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "x" } });
    fireEvent.click(get);
  };
  login();
  expect(await screen.findByText("AltMount doesn't accept this login.")).toBeVisible();
  for (const [is, words] of [
    ["altmount_address", "Enter an HTTP or HTTPS address."],
    ["altmount_away", "AltMount doesn't answer."],
    ["altmount_other", "There is no AltMount at that address."],
    ["altmount_broken", "AltMount answers with errors."],
    ["import_moved", "The import has gone on, or the titles were read again."],
  ] as const) {
    code = is;
    login();
    expect(await screen.findByText(words)).toBeVisible();
  }
});

it("gives a login to the address alone that it was typed for", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  const address = await row.findByLabelText("AltMount address");
  fireEvent.change(address, { target: { value: "one:8080" } });
  fireEvent.click(row.getByRole("button", { name: "Get NZBs from AltMount" }));
  fireEvent.change(await row.findByLabelText("Username"), { target: { value: "me" } });
  fireEvent.change(row.getByLabelText("Password"), { target: { value: "secret" } });
  // Another address before it is sent.
  fireEvent.change(address, { target: { value: "two:8080" } });
  expect(row.queryByLabelText("Password")).toBeNull();
  fireEvent.click(row.getByRole("button", { name: "Get NZBs from AltMount" }));
  expect(await row.findByLabelText("Username")).toHaveValue("");
  expect(row.getByLabelText("Password")).toHaveValue("");
  fireEvent.change(row.getByLabelText("Username"), { target: { value: "me" } });
  fireEvent.change(row.getByLabelText("Password"), { target: { value: "other" } });
  fireEvent.click(row.getByRole("button", { name: "Get NZBs from AltMount" }));
  await row.findByText("Asking AltMount: 9 of 26 files");
  await later();
  // And another one after an answer.
  await row.findByText("NZBs found in AltMount for 22 of 26 files");
  fireEvent.change(row.getByLabelText("AltMount address"), { target: { value: "three:8080" } });
  fireEvent.click(row.getByRole("button", { name: "Try again" }));
  expect(await row.findByLabelText("Password")).toHaveValue("");
  expect(
    calls(fake, "POST", "/arr-integrations/").flatMap((c) =>
      c.path.endsWith("/altmount") ? [c.body] : [],
    ),
  ).toEqual([
    { address: "one:8080" },
    { address: "two:8080" },
    { address: "two:8080", user: "me", password: "other" },
    { address: "three:8080" },
  ]);
});

it("does not ask again while an answer takes longer than that", async () => {
  let asked = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(() => {
      asked++;
      return asked === 1
        ? Promise.resolve(Response.json(answers({ state: "reading" })))
        : new Promise<Response>(() => {});
    }),
  );
  render(<ArrKeep connection="films" app="Radarr" />);
  await screen.findByRole("button", { name: "Cancel" });
  for (let n = 0; n < 4; n++) await later();
  expect(asked).toBe(2);
});
