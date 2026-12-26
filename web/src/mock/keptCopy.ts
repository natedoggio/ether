import type { KeptCopyAnswer, KeptCopyTitle } from "../lib/keptUpgrade";
import { HOUSEHOLD, type VersionsOfTitle } from "../lib/keptVersions";
import type { KeepVersion } from "../lib/types";

type Upgrade = NonNullable<KeptCopyTitle["upgrade"]>;

/** `?keptCopy=`: how the copy of every kept film and episode is. Without it nothing is kept. */
const STANDINGS = {
  below: { state: "below", why: "quality" },
  score: { state: "below", why: "score" },
  reached: { state: "reached" },
  unlisted: { state: "reached", why: "unlisted" },
  none: { state: "none" },
  off: { state: "off" },
  target: { state: "unknown", why: "unknown-target" },
  copy: { state: "unknown", why: "unknown-copy" },
  // Searches that the server refuses, or that find something.
  picked: { state: "below", why: "quality" },
  frozen: { state: "below", why: "quality" },
  better: { state: "below", why: "quality" },
  // From an import, and not asked for yet.
  unchecked: { state: "reached" },
} satisfies Record<string, Upgrade>;
export type KeptCopyScene = keyof typeof STANDINGS;
export const KEPT_COPY_SCENES = Object.keys(STANDINGS) as KeptCopyScene[];

type Answer = { status: number; body: unknown };
const refuse = (status: number, code: string): Answer => ({
  status,
  body: { error: { code, message: code } },
});

/**
 * The read and the Search of one kept title, as docs/admin-api.md has them, and its versions.
 * The first further one still misses its copy.
 */
export function createKeptCopyMock(
  scene?: KeptCopyScene,
  versions: () => KeepVersion[] = () => [],
) {
  const chosen = new Map<string, string[]>();
  const versionsOf = (key: string): VersionsOfTitle | undefined => {
    const further = versions().filter((v) => v.id !== HOUSEHOLD);
    if (!further.length) return undefined;
    const kind = key.startsWith("1") ? "movie" : "show";
    const household = further.filter((v) => !v.for || v.for === kind).map((v) => v.id);
    const has = chosen.get(key) ?? [HOUSEHOLD, ...household];
    const show = key.startsWith("2");
    return {
      all: [{ id: HOUSEHOLD, name: "", profile: "4K" } as KeepVersion, ...further].map((v, i) => ({
        id: v.id,
        name: v.name ?? "",
        profile: v.profile ?? "",
        kept: has.includes(v.id),
        ...(show && has.includes(v.id) && has.length > 1 ? { held: i ? 7 : 24, wanted: 24 } : {}),
      })),
      chosen: chosen.has(key),
      byShow: false,
      goes: has.filter((id) => id !== HOUSEHOLD && !household.includes(id)),
    };
  };
  let picked = scene === "picked";
  let release = "Example.2026.1080p.WEB-DL.DDP5.1.H.264-GROUP";
  let upgrade: Upgrade | undefined = scene && { ...STANDINGS[scene] };
  let history: NonNullable<KeptCopyAnswer["history"]> = [];
  /** Reads until a search is over. */
  let left = 0;
  return (method: string, seg: string[], details: boolean, raw?: unknown): Answer | undefined => {
    if (seg[0] !== "kept" || !seg[1]) return undefined;
    // Keys of films and episodes begin with 1 and 4, those of shows with 2.
    const is = versionsOf(seg[1]);
    if (!upgrade || !(is ? /^[124]/ : /^[14]/).test(seg[1])) return refuse(404, "not_found");
    if (is && seg[2] === "versions") {
      const want = (raw as { versions?: string[] } | undefined)?.versions ?? [];
      if (method === "DELETE") chosen.delete(seg[1]);
      else if (!want.length) return refuse(400, "no_version");
      else chosen.set(seg[1], want);
      return { status: 200, body: { versions: versionsOf(seg[1]) } };
    }
    if (method === "POST" && seg[2] === "search") {
      if (picked) return refuse(409, "picked");
      if (scene === "frozen") return refuse(409, "account_frozen");
      if (left) return refuse(409, "busy");
      left = 3;
      return { status: 200, body: { batch: "search" } };
    }
    if (method === "DELETE" && seg[2] === "pick") {
      if (!picked) return refuse(409, "no_pick");
      picked = false;
      return { status: 200, body: { cleared: true } };
    }
    if (method !== "GET" || seg[2]) return refuse(404, "not_found");
    if (left && !--left) {
      const at = new Date().toISOString();
      if (scene === "better") {
        release = "Example.2026.2160p.UHD.BluRay.REMUX.HDR.HEVC-GROUP";
        upgrade = { state: "reached" };
        history = [{ event: "replaced", at, result: "quality" }, ...history];
      } else history = [{ event: "searched", at, result: "none-better" }, ...history];
    }
    const title: KeptCopyTitle = {
      key: seg[1],
      state: "ready",
      status: "ready",
      upgrade: left ? { ...upgrade, searching: true } : upgrade,
      release: { name: release },
      ...(picked ? { pick: { status: "failed" } } : {}),
      ...(scene === "unchecked"
        ? {
            state: "not-held/unconfirmed",
            status: "waiting",
            upgrade: undefined,
            check: { reason: "not-checked" },
          }
        : {}),
    };
    const titles = !is
      ? [title]
      : is.all
          .filter((v) => v.kept)
          .map((v, i): KeptCopyTitle => {
            if (v.id === HOUSEHOLD) return title;
            const at = { key: title.key, version: v.id };
            return i === 1
              ? { ...at, state: "not-held/no-release", status: "waiting", working: left > 0 }
              : { ...title, ...at, release: { name: "Example.2026.720p.WEB-DL.H.264-GROUP" } };
          });
    const body: KeptCopyAnswer = {
      keeps: [{ profile: is ? "4K" : "1080p", titles: seg[1].startsWith("2") ? [] : titles }],
      ...(is ? { versions: is } : {}),
      ...(details ? { history } : {}),
    };
    return { status: 200, body };
  };
}
