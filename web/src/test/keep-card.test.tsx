import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FakeOptions } from "../mock/server";
import { calls } from "./harness";
import { admins } from "./kept-lists-server";
import { renderAppWith, type ExtraRoute } from "./routes";

const WAIT = { timeout: 6000 };
const PAGE = "/releases/profiles";
const ready = { ready: { built: true }, adds: { available: true } };

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const open = (extra: ExtraRoute = () => undefined, opts: FakeOptions = {}) =>
  renderAppWith(PAGE, extra, { problemsEmpty: true, ...opts }).fake;
const theSwitch = () => screen.findByRole("switch", { name: "Keep titles" }, WAIT);
const saved = (fake: ReturnType<typeof open>) =>
  calls(fake, "PUT", "/config/keep").map(({ body }) => body);
const status = (value: unknown) => (_: string, path: string) =>
  path === "/status/keep" ? { value } : undefined;

describe("the switch for Keep", () => {
  it("switches Keep on and off, and asks nothing more", async () => {
    const fake = open();
    const input = await theSwitch();
    expect(input).not.toBeChecked();
    // Nothing is read for Keep while it is off.
    expect(calls(fake, "GET", "/status/keep")).toHaveLength(0);
    fireEvent.click(input);
    await waitFor(() => expect(input).toBeChecked(), WAIT);
    expect(saved(fake)).toEqual([{ enabled: true }]);
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(calls(fake, "GET", "/status/keep")).toHaveLength(1), WAIT);
    expect(screen.queryByRole("status", { name: "Still missing" })).toBeNull();
    await waitFor(() => expect(input).toBeEnabled(), WAIT);
    fireEvent.click(input);
    await waitFor(() => expect(input).not.toBeChecked(), WAIT);
    expect(saved(fake)).toEqual([{ enabled: true }, { enabled: false }]);
  });

  it("saves how many releases are tried for a title, and nothing else", async () => {
    const fake = open();
    const input = await screen.findByRole("spinbutton", { name: "Tries for each title" }, WAIT);
    expect(input).toHaveValue(10);
    const save = () => screen.findByRole("button", { name: "Save changes" }, WAIT);
    fireEvent.change(input, { target: { value: "51" } });
    expect(await save()).toBeDisabled();
    fireEvent.change(input, { target: { value: "25" } });
    await waitFor(async () => expect(await save()).toBeEnabled(), WAIT);
    fireEvent.click(await save());
    await waitFor(() => expect(saved(fake)).toEqual([{ tries: 25 }]), WAIT);
    await waitFor(() => expect(input).toHaveValue(25), WAIT);
  });

  it("is not there for an administrator, who may not change it", async () => {
    open(undefined, admins("sources.manage", "server.manage"));
    await screen.findByRole("heading", { name: "Releases" }, WAIT);
    await screen.findByText("Which source goes first", {}, WAIT);
    expect(screen.queryByRole("switch", { name: "Keep titles" })).toBeNull();
  });

  it("stays as it is when it could not be saved, and says why", async () => {
    let refuse = true;
    const fake = open((method, path) =>
      refuse && method === "PUT" && path === "/config/keep"
        ? new Response(
            JSON.stringify({ error: { code: "save_failed", message: "Disk is full" } }),
            {
              status: 500,
            },
          )
        : undefined,
    );
    const input = await theSwitch();
    fireEvent.click(input);
    expect(await screen.findByRole("alert", {}, WAIT)).toHaveTextContent("Disk is full");
    expect(input).not.toBeChecked();
    refuse = false;
    await waitFor(() => expect(input).toBeEnabled(), WAIT);
    fireEvent.click(input);
    await waitFor(() => expect(input).toBeChecked(), WAIT);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(saved(fake)).toHaveLength(2);
  });

  it("leaves alone what another page saved meanwhile, and shows its switch", async () => {
    let refuse = false;
    const fake = open((method, path) =>
      refuse && method === "PUT" && path === "/config/keep"
        ? new Response("{}", { status: 503 })
        : undefined,
    );
    const input = await theSwitch();
    const other = { enabled: false, versions: [{ id: "household" }] };
    fake.state.config.keep = other;
    fireEvent.click(input);
    await waitFor(() => expect(input).toBeChecked(), WAIT);
    expect(fake.state.config.keep).toEqual({ ...other, enabled: true });
    // Switched off elsewhere while this page fails to save: it shows what is so.
    await waitFor(() => expect(input).toBeEnabled(), WAIT);
    fake.state.config.keep = other;
    refuse = true;
    fireEvent.click(input);
    await screen.findByRole("alert", {}, WAIT);
    await waitFor(() => expect(input).not.toBeChecked(), WAIT);
  });

  it.each([
    ["no store", null, () => {}, "Keep is not available on this server."],
    [
      "a database step",
      { ready: { built: false }, adds: { available: true } },
      () => {},
      "Ether is still preparing its database for Keep.",
    ],
    [
      "no account",
      { ...ready, adds: { available: false } },
      (fake: ReturnType<typeof open>) => (fake.state.config.usenet.providers = []),
      "A debrid account that takes kept titles, or a Usenet provider",
    ],
    [
      "no indexer",
      ready,
      (fake: ReturnType<typeof open>) => {
        fake.state.config.indexers = [];
      },
      "An indexer",
    ],
  ])("says at once what is missing: %s", async (_, value, setup, text) => {
    const extra = status(value);
    const fake = open((method, path) =>
      path === "/indexer-order" ? { order: [], plugins: [] } : extra(method, path),
    );
    setup(fake);
    fireEvent.click(await theSwitch());
    const missing = await screen.findByRole("status", { name: "Still missing" }, WAIT);
    expect(within(missing).getAllByRole("listitem")).toHaveLength(1);
    expect(missing).toHaveTextContent(text);
  });
});
