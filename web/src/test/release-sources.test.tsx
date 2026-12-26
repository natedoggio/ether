import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { EtherConfig } from "../lib/types";
import type { FakeOptions } from "../mock/server";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 6000 };
const PROFILES = "/releases/profiles";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const open = (path: string, config: Partial<EtherConfig> = {}, opts: FakeOptions = {}) =>
  renderApp(path, opts, ({ state }) => Object.assign(state.config, config)).fake;
const pick = async (group: string, name: string) =>
  fireEvent.click(
    within(await screen.findByRole("radiogroup", { name: group }, WAIT)).getByRole("radio", {
      name,
    }),
  );
const tick = (name: RegExp) => fireEvent.click(screen.getByRole("checkbox", { name }));
const KEEP = "Keep takes copies from";
const SAVE = { name: "Save changes" };

describe("where a profile's releases may come from", () => {
  async function drawer(config: Partial<EtherConfig> = {}) {
    const fake = open(PROFILES, config);
    fireEvent.click((await screen.findAllByRole("button", { name: /^Edit / }, WAIT))[0]!);
    fireEvent.click(await screen.findByRole("tab", { name: "Limits" }, WAIT));
    await screen.findByRole("radiogroup", { name: "May come from" }, WAIT);
    const only = "May come from: Indexers";
    await waitFor(
      () =>
        expect(
          within(screen.getByRole("radiogroup", { name: only })).getByRole("radio", {
            name: "Only these",
          }),
        ).toBeEnabled(),
      WAIT,
    );
    const save = () => fireEvent.click(screen.getByRole("button", { name: "Save profile" }));
    const sent = () =>
      calls(fake, "PUT", "/config/quality").map(
        ({ body }) => (body as EtherConfig["quality"]).profiles![0]!.sources,
      );
    return { fake, only, save, sent };
  }

  it("saves the kinds and the indexers that were chosen, and nothing for everything", async () => {
    const { only, save, sent } = await drawer();
    await pick("May come from", "Only debrid");
    await pick(only, "Only these");
    // Only these, and none yet: that would be everything on the server.
    expect(screen.getByText("Choose at least one indexer.")).toBeVisible();
    save();
    expect(sent()).toEqual([]);
    tick(/^Torrent Tracker/);
    expect(screen.queryByText("Choose at least one indexer.")).toBeNull();
    save();
    await waitFor(() => expect(sent()).toEqual([{ from: "debrid", indexers: ["i3"] }]), WAIT);
  });

  it("says at once that nobody is left to ask, and why", async () => {
    const { only } = await drawer({ indexers: [] });
    await pick("May come from", "Only Usenet");
    expect(
      screen.getByText(
        "No Usenet indexer is set up. Add-ons are asked only if you choose them here.",
      ),
    ).toBeVisible();
    await pick(only, "Only these");
    expect(screen.queryByText(/^No Usenet indexer/)).toBeNull();
  });
});

describe("where Keep takes copies from", () => {
  it("saves its own field alone, and the way back to the profile", async () => {
    const fake = open(PROFILES, { keep: { enabled: true } });
    await pick(KEEP, "Only debrid");
    fireEvent.click(await screen.findByRole("button", SAVE, WAIT));
    const sent = () => calls(fake, "PUT", "/config/keep").map(({ body }) => body);
    const debrid = { versions: [{ id: "household", sources: { from: "debrid" } }] };
    await waitFor(() => expect(sent()).toEqual([debrid]), WAIT);
    await waitFor(() => expect(fake.state.config.keep).toEqual({ enabled: true, ...debrid }));
    await waitFor(() => expect(screen.queryByRole("button", SAVE)).toBeNull(), WAIT);
    await pick(KEEP, "As the profile");
    fireEvent.click(await screen.findByRole("button", SAVE, WAIT));
    await waitFor(() => expect(sent()).toEqual([debrid, { versions: [] }]), WAIT);
  });

  it("leaves the other versions as they are, and the first one its name", async () => {
    const first = { id: "household", name: "Living room" };
    const phones = { id: "v_1", name: "Phones", profile: "1080p" };
    const fake = open(PROFILES, {
      keep: { enabled: true, versions: [{ ...first, sources: { from: "debrid" } }, phones] },
    });
    await pick(KEEP, "As the profile");
    // One that somebody else adds before this is saved stays too.
    const tv = { id: "v_2", name: "TV", profile: "1080p" };
    fake.state.config.keep = { enabled: true, versions: [first, phones, tv] };
    fireEvent.click(await screen.findByRole("button", SAVE, WAIT));
    await waitFor(() => expect(calls(fake, "PUT", "/config/keep")).toHaveLength(1), WAIT);
    expect(fake.state.config.keep?.versions).toEqual([first, phones, tv]);
  });

  it("keeps an indexer that is gone until somebody takes it out", async () => {
    open(PROFILES, {
      keep: { enabled: true, versions: [{ id: "household", sources: { indexers: ["old"] } }] },
    });
    expect(
      await screen.findByText(
        "The chosen indexers are not there any more, so nothing is found.",
        {},
        WAIT,
      ),
    ).toBeVisible();
    const gone = screen.getByRole("checkbox", { name: /not there any more \(old\)/ });
    expect(gone).toBeChecked();
    fireEvent.click(gone);
    expect(screen.getByText("Choose at least one indexer.")).toBeVisible();
    expect(await screen.findByRole("button", SAVE, WAIT)).toBeDisabled();
    tick(/^Indexer One/);
    await waitFor(() => expect(screen.getByRole("button", SAVE)).toBeEnabled(), WAIT);
  });

  it("names the profiles that leave Keep nobody to ask", async () => {
    const { state } = open(PROFILES);
    await screen.findByRole("radiogroup", { name: KEEP }, WAIT);
    const name = state.config.quality.profiles![0]!.name;
    cleanup();
    open(PROFILES, {
      quality: {
        ...state.config.quality,
        profiles: state.config.quality.profiles!.map((p, i) =>
          i ? p : { ...p, sources: { from: "usenet" as const } },
        ),
      },
    });
    await pick(KEEP, "Only debrid");
    expect(
      await screen.findByText(
        `Nobody is left to ask for titles with these profiles: ${name}`,
        {},
        WAIT,
      ),
    ).toBeVisible();
  });
});

describe("an indexer that is used only where it is chosen", () => {
  it("is switched so in its options and says so in the list", async () => {
    const fake = open("/sources/indexers");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Torrent Tracker" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    fireEvent.click(await screen.findByRole("switch", { name: "Only where it is chosen" }, WAIT));
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    expect(
      fake.state.config.indexers?.filter((ix) => ix.onlyWhereChosen).map((ix) => ix.id),
    ).toEqual(["i3"]);
    expect(await screen.findByText("Only where it is chosen", {}, WAIT)).toBeVisible();
  });
});
