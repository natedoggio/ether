import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { addLines, removeLines, type VersionChange } from "../lib/keptVersions";
import type { EtherConfig, KeepVersion } from "../lib/types";
import { calls } from "./harness";
import { renderAppWith, type ExtraRoute } from "./routes";

const WAIT = { timeout: 6000 };
const HOME: KeepVersion = { id: "household", name: "Living room", sources: { from: "debrid" } };
const PHONES: KeepVersion = { id: "v_1", name: "Phones", profile: "1080p", for: "movie" };

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

/** The profiles page of a household with these versions. */
function open(
  versions: KeepVersion[],
  extra: ExtraRoute = () => undefined,
  edit: (config: EtherConfig) => void = () => {},
): ReturnType<typeof renderAppWith>["fake"] {
  return renderAppWith("/releases/profiles", extra, { problemsEmpty: true }, ({ state }) => {
    state.config.keep = { enabled: true, versions };
    edit(state.config);
  }).fake;
}
type Fake = ReturnType<typeof open>;
const button = (name: string, within_ = screen as Pick<typeof screen, "findByRole">) =>
  within_.findByRole("button", { name }, WAIT);
const row = async (name = "Phones") => within(await screen.findByRole("listitem", { name }, WAIT));
const saved = (fake: Fake) =>
  calls(fake, "PUT", "/config/keep").map(
    ({ body }) => (body as { versions: KeepVersion[] }).versions,
  );
const WHERE = "Where its copies come from";
const from = async (drawer: ReturnType<typeof within>, name: string) => {
  fireEvent.click(drawer.getByLabelText(WHERE));
  fireEvent.click(await screen.findByRole("option", { name }, WAIT));
};
const applied = (fake: Fake) => calls(fake, "POST", "/kept/versions/v_1/apply");

const CHANGE: VersionChange = {
  films: 2,
  episodes: 1,
  shows: 3,
  seasons: 1,
  showEpisodes: 8,
  notAuto: 2,
  chosen: 1,
  left: 6,
  sources: [
    { id: "a", name: "A", perDay: 1, days: 3 },
    { id: "b", name: "B", perDay: 0 },
  ],
};

describe("the versions that titles are kept in", () => {
  it("are one button for a household with one", async () => {
    const fake = open([]);
    await button("Add another version");
    expect(screen.queryByRole("list", { name: "Versions that titles are kept in" })).toBeNull();
    expect(calls(fake, "GET", "/kept/versions")).toHaveLength(0);
  });

  it("get one more, and the titles that are kept now are asked about", async () => {
    const names: string[] = [];
    let boot: Promise<Response> | undefined; // the last one that was asked for
    const fake = open([HOME], undefined, ({ quality }) => {
      names.push(...(quality.profiles ?? []).map((p) => p.name));
      quality.default = names[0] ?? "";
      quality.defaultAway = names.at(-1);
    });
    const send = fetch;
    vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) => {
      const answered = send(input, init);
      if (String(input).endsWith("/bootstrap")) boot = answered;
      return answered;
    });
    fireEvent.click(await button("Add another version"));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    expect(drawer.getByLabelText("Quality profile")).toHaveTextContent(names.at(-1) ?? "");
    drawer.getByText("People outside your home get this profile.");
    const save = await button("Save", drawer);
    expect(save).toBeDisabled();
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: " Phones " } });
    fireEvent.click(save);
    await screen.findByText("Also for the titles kept now?", {}, WAIT);
    // The first version stays as it is saved.
    expect(saved(fake)).toEqual([
      [HOME, { id: "", name: "Phones", profile: names.at(-1), for: "" }],
    ]);
    const phones = await row();
    await phones.findByText(/^These get this version too: 140 movies · 6 shows · 2 episodes\./);
    // The console starts to ask titles for their versions, and what is asked here stays.
    await waitFor(() => expect(calls(fake, "GET", "/bootstrap")).toHaveLength(2));
    await act(async () => void (await boot));
    fireEvent.click(phones.getByRole("button", { name: "Not now" }));
    await phones.findByText("Present titles without it: 148", {}, WAIT);
    expect(
      calls(fake, "POST", "/kept/versions/").map(({ path }) => path.split("/").at(-1)),
    ).not.toContain("apply");
    // It can be asked for again.
    fireEvent.click(await button("Give it to present titles", phones));
    await button("Yes", phones);
  });

  it("are given to present titles until none is left", async () => {
    const fake = open([PHONES]);
    expect(
      await screen.findByText(/ This also goes for every version without a choice of its own\.$/),
    ).toBeVisible();
    const phones = await row();
    fireEvent.click(await button("Give it to present titles", phones));
    fireEvent.click(await button("Yes", phones));
    await phones.findByText("Kept in it: 140 movies.", {}, WAIT);
    expect(applied(fake).map(({ body }) => body)).toEqual(Array(3).fill({ do: "add" }));
    expect(phones.queryByRole("button", { name: "Give it to present titles" })).toBeNull();
  });

  it("are not given on after Stop, nor for ever when nothing comes of it", async () => {
    open([PHONES]);
    const send = fetch;
    let answer: ((left: number, more?: boolean) => void) | undefined;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!String(input).endsWith("/kept/versions/v_1/apply")) return send(input, init);
      await send(String(input).replace(/apply$/, "preview"), init);
      sent++;
      return new Promise<Response>((done, fail) => {
        answer = (left, more = true) =>
          done(new Response(JSON.stringify({ ...CHANGE, left, more })));
        init?.signal?.addEventListener("abort", () => fail(new DOMException("", "AbortError")));
      });
    });
    let sent = 0;
    const phones = await row();
    const start = async () => {
      answer = undefined;
      fireEvent.click(await button("Give it to present titles", phones));
      fireEvent.click(await button("Yes", phones));
      await waitFor(() => expect(answer).toBeDefined(), WAIT);
    };
    await start();
    answer?.(70);
    await phones.findByText("Titles left: 70", {}, WAIT);
    await waitFor(() => expect(sent).toBe(2), WAIT);
    fireEvent.click(await button("Stop", phones));
    await phones.findByText("Present titles without it: 140", {}, WAIT);
    expect(phones.queryByRole("alert")).toBeNull();
    answer?.(6);
    expect(sent).toBe(2);
    await start();
    answer?.(70);
    await waitFor(() => expect(sent).toBe(4), WAIT);
    answer?.(70, false);
    await button("Give it to present titles", phones);
    expect(sent).toBe(4);
  });

  it("go from new titles first, and out of the settings when nothing is kept in them", async () => {
    let left = 5;
    let chosen = 1;
    const fake = open([HOME, PHONES], (method, path) => {
      if (!path.startsWith("/kept/versions")) return undefined;
      const kept = { films: left, episodes: 0, shows: 0, chosen };
      if (method === "GET") return { versions: [{ ...PHONES, ...kept, without: 0 }] };
      if (path.endsWith("/apply")) left = chosen;
      return { ...kept, films: left, left: left - chosen };
    });
    const phones = await row();
    fireEvent.click(await button("Remove Phones", phones));
    await phones.findByText(
      "1 title keeps it, because its versions were chosen by hand.",
      {},
      WAIT,
    );
    await phones.findByText(/The copies stay on your accounts\.$/);
    fireEvent.click(await button("From present titles too", phones));
    await screen.findByText("1 title keeps it, because its versions were chosen by hand.");
    // Somebody chose it for one: that has its name and its profile from here.
    await phones.findByText("Kept in it: 1 movie.", {}, WAIT);
    await phones.findByText("1080p · No new titles");
    const none = { ...PHONES, for: "none" as const };
    expect(saved(fake)).toEqual([[HOME, none]]);
    chosen = 0;
    fireEvent.click(await button("Remove Phones", phones));
    fireEvent.click(await button("From present titles too", phones));
    await waitFor(
      () => expect(screen.queryByRole("listitem", { name: "Phones" })).toBeNull(),
      WAIT,
    );
    expect(saved(fake)).toEqual([[HOME, none], [HOME]]);
  });

  it("stay when titles are in no other one, and say so", async () => {
    let press = 0;
    const kept = { films: 5, episodes: 0, shows: 0, chosen: 1, only: 3 };
    const fake = open([PHONES], (method, path) => {
      if (!path.startsWith("/kept/versions")) return undefined;
      if (method === "GET") return { versions: [{ ...PHONES, ...kept, without: 0 }] };
      if (!path.endsWith("/apply")) return { ...kept, left: 1 };
      return ++press < 3
        ? { ...kept, left: press === 1 ? 1 : 200, more: true } // more came to light
        : { ...kept, films: 4, left: 0, more: false };
    });
    const phones = await row();
    fireEvent.click(await button("Remove Phones", phones));
    const why =
      "3 titles are kept in this version alone. Give them another one or let them go first.";
    await phones.findByText(why, {}, WAIT);
    fireEvent.click(await button("From present titles too", phones));
    expect(await phones.findByRole("status", {}, WAIT)).toBeVisible();
    await phones.findByText(
      `${why} 1 title keeps it, because its versions were chosen by hand.`,
      {},
      WAIT,
    );
    expect(press).toBe(3);
    expect(saved(fake)).toEqual([[{ ...PHONES, for: "none" }]]);
  });

  it("can be for present titles alone", async () => {
    const fake = open([PHONES], (method, path) =>
      path === "/kept/versions" && method === "GET"
        ? { versions: [{ ...PHONES, films: 2, episodes: 0, shows: 0, chosen: 0, without: 0 }] }
        : path === "/kept/versions/v_1/preview"
          ? { films: 2, episodes: 0, shows: 0, chosen: 0, left: 2 }
          : undefined,
    );
    const phones = await row();
    fireEvent.click(await button("Remove Phones", phones));
    fireEvent.click(await button("From new titles only", phones));
    await phones.findByText("1080p · No new titles", {}, WAIT);
    expect(saved(fake)).toEqual([[{ ...PHONES, for: "none" }]]);
    expect(applied(fake)).toHaveLength(0);
  });

  it("take copies from where the first one does, or from a choice of their own", async () => {
    const fake = open([HOME, PHONES]);
    const phones = await row();
    expect(phones.queryByText(/^Copies from/)).toBeNull();
    const edit = async () => {
      fireEvent.click(await button("Edit Phones", phones));
      return within(await screen.findByRole("dialog", {}, WAIT));
    };
    let drawer = await edit();
    expect(drawer.getByLabelText(WHERE)).toHaveTextContent("As Living room");
    expect(drawer.queryByRole("radiogroup")).toBeNull();
    // What that is now, and that it goes on with that.
    drawer.getByText("Copies from: Only debrid");
    drawer.getByText("Later changes there go for this version too.");
    await from(drawer, "A choice of its own");
    expect(drawer.queryByText("Later changes there go for this version too.")).toBeNull();
    fireEvent.click(await button("Save", drawer));
    // As its profile is a choice too, whatever the first one has.
    await phones.findByText("Copies from: As the profile", {}, WAIT);
    drawer = await edit();
    const kinds = drawer.getByRole("radiogroup", { name: "This version takes copies from" });
    fireEvent.click(within(kinds).getByRole("radio", { name: "Only Usenet" }));
    const only = drawer.getByRole("radiogroup", { name: /: Indexers$/ });
    await waitFor(
      () => expect(within(only).getByRole("radio", { name: "Only these" })).toBeEnabled(),
      WAIT,
    );
    fireEvent.click(within(only).getByRole("radio", { name: "Only these" }));
    expect(await button("Save", drawer)).toBeDisabled();
    fireEvent.click(drawer.getByRole("checkbox", { name: /^Indexer One/ }));
    fireEvent.click(await button("Save", drawer));
    await phones.findByText("Copies from: Only Usenet · 1 indexer", {}, WAIT);
    drawer = await edit();
    await from(drawer, "As Living room");
    fireEvent.click(await button("Save", drawer));
    await waitFor(() => expect(phones.queryByText(/^Copies from/)).toBeNull(), WAIT);
    const id = fake.state.config.indexers?.find((ix) => ix.name === "Indexer One")?.id;
    expect(saved(fake).map((all) => all[1]?.sources)).toEqual([
      {},
      { from: "usenet", indexers: [id] },
      undefined,
    ]);
    expect(saved(fake).every((all) => all[0]?.sources?.from === "debrid")).toBe(true);
  });

  it("say at once that nobody is left to ask with their profile", async () => {
    open([HOME, PHONES], undefined, ({ quality }) => {
      quality.profiles = (quality.profiles ?? []).map((p) =>
        p.name === "1080p" ? { ...p, sources: { from: "usenet" as const } } : p,
      );
    });
    const phones = await row();
    fireEvent.click(await button("Edit Phones", phones));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    const nobody = "With this profile nobody is left to ask for this version.";
    await drawer.findByText(nobody, {}, WAIT); // as at home: only debrid
    await from(drawer, "A choice of its own");
    expect(drawer.queryByText(nobody)).toBeNull();
    fireEvent.click(drawer.getByRole("radio", { name: "Only debrid" }));
    await drawer.findByText(nobody, {}, WAIT);
  });

  it("say it too if the first one, by which they go, has lost its indexers", async () => {
    open([{ ...HOME, sources: { indexers: ["gone"] } }, PHONES]);
    const phones = await row();
    fireEvent.click(await button("Edit Phones", phones));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    const nobody = "With this profile nobody is left to ask for this version.";
    await drawer.findByText(nobody, {}, WAIT);
    await from(drawer, "A choice of its own");
    expect(drawer.queryByText(nobody)).toBeNull();
  });

  it("say it too if their profile itself names an indexer that is gone", async () => {
    open([HOME, PHONES], undefined, ({ quality }) => {
      quality.profiles = (quality.profiles ?? []).map((p) =>
        p.name === "1080p" ? { ...p, sources: { indexers: ["gone"] } } : p,
      );
    });
    const phones = await row();
    fireEvent.click(await button("Edit Phones", phones));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    const nobody = "With this profile nobody is left to ask for this version.";
    await drawer.findByText(nobody, {}, WAIT);
    await from(drawer, "A choice of its own");
    await drawer.findByText(nobody, {}, WAIT);
  });

  it("are saved on top of what others have saved since", async () => {
    const fake = open([PHONES]);
    const phones = await row();
    fireEvent.click(await button("Edit Phones", phones));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    // Somebody else adds one, and has Phones for shows.
    const tv: KeepVersion = { id: "v_2", name: "TV", profile: "720p", for: "" };
    fake.state.config.keep = { enabled: true, versions: [HOME, PHONES, tv] };
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: "Small" } });
    fireEvent.click(await button("Save", drawer));
    await row("TV");
    expect(saved(fake)).toEqual([[HOME, { ...PHONES, name: "Small" }, tv]]);
    expect(applied(fake)).toHaveLength(0);
  });

  it("are shown when the settings have lost them, and can be taken from the titles", async () => {
    let left = 3;
    const gone = { ...PHONES, name: "1080p", for: "none", gone: true, episodes: 0, shows: 0 };
    const fake = open([], (method, path) => {
      if (method === "GET" && path === "/kept/profiles") return { profiles: [], versions: ["v_1"] };
      if (method === "GET" && path === "/kept/versions")
        return { versions: left ? [{ ...gone, films: left, chosen: 0 }] : [] };
      if (!path.startsWith("/kept/versions/v_1/")) return undefined;
      if (path.endsWith("/apply")) left = 0;
      return { films: left, episodes: 0, shows: 0, chosen: 0, left };
    });
    const lost = await row("1080p");
    lost.getByText("The settings do not have this version any more.");
    lost.getByText("Kept in it: 3 movies.");
    expect(lost.queryByRole("button", { name: "Edit 1080p" })).toBeNull();
    fireEvent.click(await button("Remove 1080p", lost));
    fireEvent.click(await button("From present titles too", lost));
    await waitFor(() => expect(screen.queryByRole("listitem", { name: "1080p" })).toBeNull(), WAIT);
    expect(applied(fake)).toHaveLength(1);
    expect(saved(fake)).toEqual([]);
  });

  it("cannot be given while Keep is off, and nothing is asked then", async () => {
    const fake = open([PHONES], undefined, (config) => {
      config.keep = { ...config.keep, enabled: false };
    });
    const phones = await row();
    await phones.findByText("Present titles without it: 140", {}, WAIT);
    expect(phones.queryByRole("button", { name: "Give it to present titles" })).toBeNull();
    await button("Remove Phones", phones);
    fireEvent.click(await button("Add another version"));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: "TV" } });
    fireEvent.click(await button("Save", drawer));
    const tv = await row("TV");
    await tv.findByText(/^Present titles without it: /, {}, WAIT);
    expect(tv.queryByText("Also for the titles kept now?")).toBeNull();
    expect(calls(fake, "POST", "/kept/versions/")).toHaveLength(0);
  });

  it("say when two have one profile, and what another profile means", async () => {
    const names = ["4K", "1080p", "720p"];
    open([HOME, PHONES], undefined, ({ quality }) => {
      quality.profiles = names.map((name) => ({ ...quality.profiles![0]!, name }));
      quality.default = "4K";
      quality.defaultAway = "1080p"; // which Phones has
    });
    fireEvent.click(await button("Add another version"));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    const profile = drawer.getByLabelText("Quality profile");
    const pick = async (name: string) => {
      fireEvent.click(profile);
      fireEvent.click(await screen.findByRole("option", { name }, WAIT));
    };
    expect(profile).toHaveTextContent("720p");
    expect(drawer.queryByText(/same profile/)).toBeNull();
    await pick("1080p");
    drawer.getByText("Phones has the same profile, so both will mostly find the same copy.");
    await pick("4K");
    drawer.getByText("Living room has the same profile, so both will mostly find the same copy.");
    await from(drawer, "A choice of its own"); // and not only debrid
    expect(drawer.queryByText(/same profile/)).toBeNull();
    fireEvent.click(await button("Cancel", drawer));
    fireEvent.click(await button("Edit Phones", await row()));
    const edit = within(await screen.findByRole("dialog", {}, WAIT));
    expect(edit.queryByText(/same profile/)).toBeNull();
    fireEvent.click(edit.getByLabelText("Quality profile"));
    fireEvent.click(await screen.findByRole("option", { name: "720p" }, WAIT));
    edit.getByText("Titles that have this version follow its profile. Copies that are there stay.");
  });

  it("say why one cannot be given", async () => {
    open([PHONES], (method, path) =>
      method === "POST" && path === "/kept/versions/v_1/apply"
        ? new Response(
            JSON.stringify({ error: { code: "older_server", message: "Update the other one" } }),
            { status: 409 },
          )
        : undefined,
    );
    const phones = await row();
    fireEvent.click(await button("Give it to present titles", phones));
    fireEvent.click(await button("Yes", phones));
    expect(await phones.findByRole("alert", {}, WAIT)).toHaveTextContent("Update the other one");
    await button("Give it to present titles", phones);
  });
});

describe("what a change of a version means", () => {
  it("is said in sentences, and only what there is", () => {
    expect(addLines(CHANGE)).toEqual([
      "These get this version too: 2 movies · 3 shows · 1 episode.",
      "Each of them gets one more copy on your accounts. The shows have 8 episodes.",
      "Movies and single episodes are looked for one after the other, which takes about 3 days.",
      "1 season is looked for at Keep's usual pace.",
      "2 shows look for nothing by themselves. Use their Search.",
      "1 title stays as it is, because its versions were chosen by hand.",
    ]);
    expect(addLines({ ...CHANGE, shows: 1 })[1]).toBe(
      "Each of them gets one more copy on your accounts. The show has 8 episodes.",
    );
    const films = { films: 1, episodes: 0, shows: 0, chosen: 0, left: 1 };
    expect(addLines(films)).toEqual([
      "These get this version too: 1 movie.",
      "Each of them gets one more copy on your accounts.",
      "Movies and single episodes are looked for one after the other.",
    ]);
    expect(addLines({ ...films, films: 0, shows: 1 })).toEqual([
      "These get this version too: 1 show.",
      "Each of them gets one more copy on your accounts.",
    ]);
    expect(removeLines(films)).toEqual([
      "Kept in it: 1 movie.",
      "If present titles lose it too, nothing more is looked for in it. The copies stay on your accounts.",
    ]);
  });
});
