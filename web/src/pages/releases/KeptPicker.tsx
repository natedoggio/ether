import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { Search } from "lucide-react";
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from "react";
import { Link } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { LoadingRows } from "../../components/feedback";
import { t, tn } from "../../i18n";
import { ApiError } from "../../lib/api";
import { formatBytes, formatDateTime, relativeTime } from "../../lib/format";
import {
  keptActionError,
  keptKind,
  holdKeptWrites,
  keptShownName,
  keptWriteGen,
  timedSignal,
  type KeptTitle,
} from "../../lib/kept";
import {
  keptChoosable,
  keptHeldLabel,
  keptListUsable,
  keptNeedsConfirm,
  keptPickApi,
  keptPickEntry,
  keptPickLabel,
  keptPickLine,
  keptPickWrites,
  keptReasonLabel,
  keptSearch,
  keptSearchFor,
  keptSearchRefusal,
  type KeptCandidate,
  type KeptCandidates,
  type KeptCandidatesRead,
  type KeptChoiceView,
} from "../../lib/keptPick";
import {
  ageDays,
  hasReleaseQuality,
  qualityLabel,
  rangeLabel,
  releaseIndexerLabel,
} from "../../lib/releases";
import { ReleaseName } from "./ReleaseName";

/** Where a title's strict pin is changed. */
const PINNED_HREF = "/releases/kept?section=pinned";

/** A strict pin chooses the release: the picker gives way to this line. */
export function KeptPinLine() {
  return (
    <p className="min-w-0 break-words text-sm text-fg">
      {t("A strict pin chooses this title's release.")}{" "}
      <Link to={PINNED_HREF} className="text-fg underline underline-offset-2">
        {t("Change it under Pinned releases")}
      </Link>
    </p>
  );
}

/**
 * The release a manager picked for a title, while it is added or after it
 * failed. On Ready it is the replacement: the kept release stays until the
 * picked one is ready. What a manager can do about it is said to managers only.
 */
export function KeptPickSummary({ row, manage }: { row: KeptTitle; manage: boolean }) {
  const pick = row.pick;
  if (!pick) return null;
  const { line, cause } = keptPickLine(pick);
  const ready = keptKind(row.state) === "ready";
  // Under a strict pin no release can be picked: the pin line says so instead.
  const hint =
    !manage || row.pinned
      ? null
      : pick.status === "pending"
        ? t("You can change it once the add settles.")
        : pick.status === "failed"
          ? ready
            ? t("Choose another release, or keep the current one.")
            : t("Pick another release, or let Ether choose again.")
          : null;
  return (
    <div className="min-w-0 space-y-0.5">
      {ready ? <p className="text-xs font-medium text-fg-muted">{t("Replacement")}</p> : null}
      <p className="break-words text-fg">{line}</p>
      {cause ? <p className="break-words text-fg">{cause}</p> : null}
      {hint ? <p className="break-words text-fg">{hint}</p> : null}
      <p className="pt-1 text-xs text-fg-muted">
        {t("The release you picked")}
        {pick.size ? ` · ${formatBytes(pick.size)}` : ""}
      </p>
      <ReleaseName name={keptShownName(pick.name, pick.nameHidden)} />
    </div>
  );
}

/** A pick the card shows in place of the title's state line: a known pick on a title that is not Ready. */
export function keptPickInPlace(row: KeptTitle): boolean {
  return !!row.pick && keptKind(row.state) !== "ready" && keptPickLine(row.pick).known;
}

/**
 * One release of a candidate list, stacked for a phone: quality, the full
 * name, size, source, group and age, its rank or why it was ruled out, and
 * whether an account holds it. `actions` sits at the bottom, full width.
 */
export function KeptCandidateRow({ c, actions }: { c: KeptCandidate; actions?: ReactNode }) {
  const q = c.quality;
  const ruledOut = c.reason !== undefined;
  const age = ageDays(c.publishedAt);
  const quality = [hasReleaseQuality(q) ? qualityLabel(q) : null, rangeLabel(q), q?.edition]
    .filter(Boolean)
    .join(" · ");
  const meta = [
    c.size ? formatBytes(c.size) : null,
    c.source
      ? releaseIndexerLabel(
          keptShownName(c.source),
          c.origin ? { id: "", label: keptShownName(c.origin) } : undefined,
        )
      : null,
    q?.group,
    age !== null ? tn(age, "{count} day old", "{count} days old") : null,
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <article className="min-w-0 space-y-1.5 rounded-md border border-border/70 bg-surface p-3">
      <div className="flex flex-wrap items-center gap-1.5">
        {ruledOut ? (
          <Badge variant="destructive">{t("Rejected")}</Badge>
        ) : (
          <Badge variant="secondary">{t("Rank {rank}", { rank: c.rank })}</Badge>
        )}
        {c.current ? <Badge variant="success">{t("Current")}</Badge> : null}
        <Badge variant="outline">{keptHeldLabel(c.held)}</Badge>
      </div>
      {ruledOut ? <p className="break-words text-sm text-fg">{keptReasonLabel(c.reason)}</p> : null}
      {quality ? <p className="break-words text-xs font-medium text-fg">{quality}</p> : null}
      <ReleaseName name={keptShownName(c.name, c.nameHidden)} />
      {meta ? <p className="break-words text-xs text-fg-muted">{meta}</p> : null}
      {actions}
    </article>
  );
}

/**
 * How a write the picker asked its parent for ended. The parent sends it,
 * stays busy and reads the title again in every case, whether or not the
 * picker is still open; the picker only says what happened.
 */
export interface KeptWriteOutcome {
  /** done: answered; waited: another view's write was in flight, so this one was not sent; failed. */
  outcome: "done" | "waited" | "failed";
  error?: unknown;
  /** The read of the title after it succeeded: the row the parent now shows is the newest. */
  fresh: boolean;
}

/** A parent's one action runner, as the picker calls it. */
export type KeptWriteRunner = (write: () => Promise<unknown>) => Promise<KeptWriteOutcome>;

/** The pinned refusal, shown as the pin line with its link rather than as text. */
export const KEPT_PIN_NOTE = "pinned";

/** A failed action's note: the pin line's marker for a pinned refusal, else one catalogue line. */
/**
 * A read of the title asked for by the picker: read, or not read with the
 * line to show for it (none = the picker's own "could not refresh" line).
 */
export type KeptReread = { ok: true } | { ok: false; line?: string };

export function keptNoteFor(e: unknown, adding = false): string {
  return e instanceof ApiError && e.code === "pinned" ? KEPT_PIN_NOTE : keptActionError(e, adding);
}

/**
 * The release picker of one kept title (managers only). Opening it reads the
 * stored list once; Keep's search runs only when Search is pressed. A pick
 * runs through the parent's `onWrite`, the same runner as the parent's own
 * actions, so the title stays busy until the read after it has settled even
 * when the picker is closed first.
 */
export function KeptPicker({
  open,
  titleKey,
  name,
  row,
  fresh,
  busy,
  onClose,
  onWrite,
  onReread,
  fallbackFocus,
}: {
  open: boolean;
  titleKey: string;
  name: string;
  row: KeptTitle;
  /** The row is the newest read of the title (its last read did not fail). */
  fresh: boolean;
  /** The parent is running an action for the title. */
  busy: boolean;
  onClose: () => void;
  onWrite: KeptWriteRunner;
  /** Reads the title again; says whether it was read, or the line for why not. */
  onReread: () => Promise<KeptReread>;
  /** Where focus goes when the drawer closes and focus would otherwise be lost. */
  fallbackFocus: () => HTMLElement | null;
}) {
  // The body answers Escape first when its confirmation shows.
  const escape = useRef<(() => boolean) | null>(null);
  const marker = useRef<HTMLSpanElement | null>(null);
  const close = useRef(onClose);
  close.current = onClose;
  // A closed drawer's body may stay on screen while it slides out (and in
  // tests for good); it reads this to know it is closed.
  const isOpen = useRef(open);
  isOpen.current = open;
  // Escape closes one layer: the confirmation if it shows, else this drawer
  // when it is the top one, and nothing under it (from episode details the
  // picker is stacked over another stacked drawer, which would close too).
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      const layer = marker.current?.closest("[data-drawer-layer]");
      const layers = document.querySelectorAll("[data-drawer-layer]");
      if (!layer || layers[layers.length - 1] !== layer) return;
      if (document.querySelector("[data-ui-overlay], #appkit-confirm-title")) return;
      // Only an Escape meant for this drawer: from inside it, or with focus
      // on nothing at all. One from another layer above it (the command
      // search, say) passes untouched.
      const from = e.target instanceof Node ? e.target : null;
      const loose = from === document.body || from === document.documentElement;
      if (!loose && !(from && layer.contains(from))) return;
      e.stopPropagation();
      if (!escape.current?.()) close.current();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [open]);
  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={keptPickLabel(row)}
      documentTitle={name}
      onExitComplete={() => {
        // The drawer hands focus back to what had it when it opened, which can
        // be its own body (focused as it mounts): focus left on the body, on a
        // removed element or inside the closing drawer goes back to the opener.
        const at = document.activeElement;
        const panel = marker.current?.closest('[role="dialog"]');
        if (!at || at === document.body || !at.isConnected || panel?.contains(at))
          fallbackFocus()?.focus();
      }}
    >
      <span ref={marker} hidden />
      {open ? (
        <PickerBody
          key={titleKey}
          escape={escape}
          isOpen={isOpen}
          titleKey={titleKey}
          name={name}
          row={row}
          fresh={fresh}
          busy={busy}
          onClose={onClose}
          onWrite={onWrite}
          onReread={onReread}
        />
      ) : null}
    </Drawer>
  );
}

/** A list that can be chosen from carries tokens; a pick or its clear revokes them. */
const offersChoice = (list: KeptCandidates) =>
  list.state === "ready" && (list.eligible ?? []).some((c) => c.token !== undefined);

type SearchNote = { kind: "failed" } | { kind: "line"; line: string };

function PickerBody({
  escape,
  isOpen,
  titleKey,
  name,
  row,
  fresh,
  busy,
  onClose,
  onWrite,
  onReread,
}: {
  escape: { current: (() => boolean) | null };
  isOpen: { current: boolean };
  titleKey: string;
  name: string;
  row: KeptTitle;
  fresh: boolean;
  busy: boolean;
  onClose: () => void;
  onWrite: KeptWriteRunner;
  onReread: () => Promise<KeptReread>;
}) {
  // The list with the title's write count when its read or search started,
  // and its number in this drawer.
  const [read, setRead] = useState<(KeptCandidatesRead & { id: number }) | null>(null);
  // The list whose arrival the title row was read again after, successfully.
  const [rowFor, setRowFor] = useState<number | null>(null);
  // The list after which reading the title again failed, and the line for it.
  const [rowFailed, setRowFailed] = useState<{ id: number; line?: string } | null>(null);
  // Title reads after a list still out, from this drawer.
  const [checks, setChecks] = useState(0);
  const [readFailed, setReadFailed] = useState<string | null>(null);
  const [reading, setReading] = useState(true);
  // Searches this drawer waits on (its own, or the one it joined when it
  // opened). Each one takes itself off when it answers; nothing clears another's.
  const [searches, setSearches] = useState(() => (keptSearchFor(titleKey) ? 1 : 0));
  const searching = searches > 0;
  const [searchNote, setSearchNote] = useState<SearchNote | null>(null);
  const [choosing, setChoosing] = useState<string | null>(null);
  // Set at the press, before React renders: a second press is not a second pick.
  const choosingNow = useRef(false);
  const [confirming, setConfirming] = useState<string | null>(null);
  const [note, setNote] = useState<string | null>(null);
  const [pinned, setPinned] = useState(false);
  // Ruled-out releases stay folded unless nothing else is listed.
  const [ruledOutOpen, setRuledOutOpen] = useState<boolean | null>(null);
  // This open drawer; aborted when it closes. Every async step checks it
  // before touching state, so a late answer does nothing.
  const view = useRef<AbortController | null>(null);
  const seq = useRef(0);
  const lastId = useRef(0);
  const live = (v: AbortController) => view.current === v && isOpen.current;
  const reread = useRef(onReread);
  reread.current = onReread;
  const listRef = useRef<HTMLUListElement | null>(null);
  // Any write for the title that settles, from this view or another, moves
  // this on; a list read or searched before it is not chosen from. Holding
  // it keeps the count while the drawer is open.
  const subscribe = useCallback((fn: () => void) => holdKeptWrites(titleKey, fn), [titleKey]);
  const gen = useSyncExternalStore(subscribe, () => keptWriteGen(titleKey));

  // A new list: numbered, any confirmation for the old one ends.
  const accept = (next: KeptCandidatesRead): number => {
    const id = ++lastId.current;
    setRead({ ...next, id });
    setReadFailed(null);
    setConfirming(null);
    return id;
  };

  // A list that offers choices is chosen from only against a title row read
  // at or after it: the row is read again through the card or block.
  const checkRow = async (id: number, list: KeptCandidates, v: AbortController) => {
    if (!offersChoice(list)) return false;
    setChecks((n) => n + 1);
    let r: KeptReread;
    try {
      r = await reread.current();
    } finally {
      setChecks((n) => n - 1);
    }
    if (live(v) && lastId.current === id) {
      if (r.ok) setRowFor(id);
      setRowFailed(r.ok ? null : { id, line: r.line });
    }
    return r.ok;
  };

  // The stored list: one GET, newest read wins, 20 s. Its number, or null.
  const load = async (v: AbortController): Promise<{ id: number; list: KeptCandidates } | null> => {
    const n = ++seq.current;
    const newest = () => live(v) && seq.current === n;
    const g = keptWriteGen(titleKey);
    const signal = timedSignal(v.signal);
    setReading(true);
    try {
      const list = await signal.run(keptPickApi.candidates(titleKey, signal.ctl.signal));
      if (!newest()) return null;
      return { id: accept({ list, gen: g }), list };
    } catch (e) {
      if (!newest()) return null;
      // A refusal with its own line says it; anything else is a failed read.
      const said = !signal.timedOut() && e instanceof ApiError ? keptSearchRefusal(e) : null;
      setReadFailed(
        said && said !== keptActionError(null) ? said : t("Could not read the list of releases."),
      );
      setConfirming(null);
      return null;
    } finally {
      signal.done();
      if (newest()) setReading(false);
    }
  };

  // The list and then, when it offers choices, the title row.
  const loadAll = async (v: AbortController): Promise<boolean> => {
    const got = await load(v);
    if (!got || !live(v)) return false;
    return checkRow(got.id, got.list, v);
  };

  // A search press, or the one already running for the title when the
  // drawer opened; busy until it answers and the title row was read after it.
  const follow = async (
    search: Promise<KeptCandidatesRead>,
    v: AbortController,
    counted = false,
  ) => {
    if (!counted) setSearches((n) => n + 1);
    let out: KeptCandidatesRead;
    try {
      out = await search;
    } catch (e) {
      setSearches((n) => n - 1);
      if (!live(v)) return;
      if (e instanceof ApiError && e.code === "search_failed") setSearchNote({ kind: "failed" });
      else if (e instanceof ApiError && e.code === "pinned") {
        setPinned(true);
        // The card or block learns of the pin too.
        await reread.current();
      } else setSearchNote({ kind: "line", line: keptSearchRefusal(e) });
      return;
    }
    // This search is over; the title read after it is its own step.
    setSearches((n) => n - 1);
    if (!live(v)) return;
    // A list from a search is newer than any read still out.
    seq.current++;
    setReading(false);
    const id = accept(out);
    await checkRow(id, out.list, v);
  };

  useEffect(() => {
    const ctl = new AbortController();
    view.current = ctl;
    const running = keptSearchFor(titleKey);
    void loadAll(ctl);
    if (running) void follow(running, ctl, true);
    return () => {
      ctl.abort();
      if (view.current === ctl) view.current = null;
    };
    // Once per open drawer of one title.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const search = async () => {
    const v = view.current;
    if (!v || searching) return;
    setNote(null);
    setSearchNote(null);
    setConfirming(null);
    await follow(keptSearch(titleKey), v);
  };

  // The list and the title read again, as after opening.
  const refresh = async (v: AbortController) => {
    const got = await load(v);
    if (!live(v)) return;
    // A list without choices needs no row; a title whose read failed is read again anyway.
    if (!got || !offersChoice(got.list)) {
      if (!fresh) await reread.current();
      return;
    }
    await checkRow(got.id, got.list, v);
  };

  const choose = async (c: KeptCandidate, confirmed: boolean) => {
    const v = view.current;
    const token = c.token;
    if (!v || !token || choosingNow.current) return;
    // A bound release would be replaced: ask first, in the drawer.
    if (keptNeedsConfirm(row, read?.list ?? null) && !confirmed) {
      setConfirming(token);
      return;
    }
    choosingNow.current = true;
    setConfirming(null);
    setChoosing(token);
    setNote(null);
    try {
      const r = await onWrite(() => keptPickWrites.pick(titleKey, token));
      if (!live(v)) return;
      if (r.outcome === "done") {
        onClose();
        return;
      }
      const e = r.error;
      if (e instanceof ApiError && e.code === "pinned") {
        setPinned(true);
        return;
      }
      // The runner read the title; the list is read now, and the title
      // again after it, before anything is offered.
      const again = await loadAll(v);
      if (!live(v)) return;
      if (r.outcome === "waited")
        setNote(
          again
            ? t("This title just changed. Choose again if you still want this release.")
            : t("This title just changed."),
        );
      else if (e instanceof ApiError && e.code === "choice_stale")
        setNote(
          again
            ? t("That list was out of date and has been read again. Choose again.")
            : t("That list is out of date. Search again and choose a release."),
        );
      else setNote(keptActionError(e));
    } finally {
      choosingNow.current = false;
      if (live(v)) setChoosing(null);
    }
  };

  const list = read?.list ?? null;
  const eligible = list?.eligible ?? [];
  const view_: KeptChoiceView = {
    row,
    list,
    listGen: read?.gen ?? -1,
    gen,
    listFailed: readFailed !== null,
    rowChecked: read !== null && rowFor === read.id && fresh,
    outstanding: searches + checks,
  };
  const usable = keptListUsable(view_);
  // The title could not be read after this list, or its last read failed.
  const failedLine = read !== null && rowFailed?.id === read.id ? rowFailed : null;
  const stale = !fresh || failedLine !== null;
  // The title is being read after a list: nothing is offered or promised yet.
  const checking = checks > 0;
  const choosable = keptChoosable(view_) && !busy;
  // The confirmation is derived: it shows only while its release can still
  // be chosen from the list on screen.
  const asking =
    confirming !== null &&
    choosable &&
    choosing === null &&
    eligible.some((c) => c.token === confirming)
      ? confirming
      : null;
  // A confirmation that lapsed does not come back when the list can be
  // chosen from again.
  if (asking === null && confirming !== null && choosing === null) setConfirming(null);
  const cancelAsk = () => setConfirming(null);
  escape.current = () => {
    if (asking === null) return false;
    cancelAsk();
    return true;
  };
  // When the confirmation ends without a pick, focus goes back to its
  // release's Choose button, or to the list when that release is gone.
  const asked = useRef<string | null>(null);
  useEffect(() => {
    const was = asked.current;
    asked.current = asking;
    if (was === null || asking !== null || choosingNow.current) return;
    const at = document.activeElement;
    if (at && at !== document.body && at.isConnected) return;
    const back = listRef.current?.querySelector<HTMLElement>(`[data-choose="${CSS.escape(was)}"]`);
    (back ?? listRef.current)?.focus();
  });

  if (pinned || row.pinned || read?.list.pinned)
    return (
      <div className="space-y-3 text-sm">
        <KeptPinLine />
      </div>
    );

  const ruledOut = list?.ruledOut ?? [];
  const showRuledOut = ruledOutOpen ?? eligible.length === 0;
  const searched = !!list && list.state !== "none";
  const lines: string[] = [];
  if (list && !searching) {
    if (list.state === "none")
      lines.push(t("Not searched yet. Search to see the releases Keep can use for this title."));
    else if (list.state === "expired")
      lines.push(t("This list is more than six hours old. Search again to choose a release."));
    else if (list.state !== "ready")
      lines.push(
        t(
          "The profile, its settings or the kept release changed since this list. Search again to choose a release.",
        ),
      );
    else if (eligible.length && !usable && !readFailed)
      lines.push(t("This list can no longer be chosen from. Search again to choose a release."));
    if (searched && !eligible.length && !ruledOut.length)
      lines.push(t("The search found no releases."));
    else if (searched && !eligible.length)
      lines.push(t("No release fits this title's profile. The ruled-out releases show why."));
  }
  if (usable && !checking && keptPickEntry(row) === null)
    lines.push(t("This title is still being worked on. Try again when it stops."));
  if (list?.partial) lines.push(t("Some sources did not answer, so releases may be missing."));
  if (list?.heldIncomplete && (eligible.length || ruledOut.length))
    lines.push(
      t(
        "Some accounts cannot show everything they hold, so Ether cannot always tell whether a release is on them.",
      ),
    );
  if (list?.nonTorrents)
    lines.push(
      tn(
        list.nonTorrents,
        "{count} release of another kind was left out. Only torrents can be kept for now.",
        "{count} releases of other kinds were left out. Only torrents can be kept for now.",
      ),
    );
  if (list?.omitted)
    lines.push(
      tn(
        list.omitted,
        "{count} more release is not listed.",
        "{count} more releases are not listed.",
      ),
    );

  const rowActions = (c: KeptCandidate): ReactNode => {
    if (choosing !== null && choosing === c.token)
      return (
        <Button className="mt-1 w-full" disabled aria-busy>
          {t("Choosing…")}
        </Button>
      );
    if (!choosable || !c.token || choosing !== null) return null;
    if (asking === c.token)
      return (
        <div
          role="group"
          aria-label={t("Choose this release?")}
          className="mt-1 space-y-2 rounded-md border border-border bg-elevated/50 p-2.5"
        >
          <p className="font-medium text-fg">{t("Choose this release?")}</p>
          <p className="break-words text-fg">
            {t(
              "Your current release stays kept until the new one is ready. Nothing is deleted from your account.",
            )}
          </p>
          <Button className="w-full" autoFocus onClick={() => void choose(c, true)}>
            {t("Choose this release")}
          </Button>
          <Button variant="outline" className="w-full" onClick={cancelAsk}>
            {t("Cancel")}
          </Button>
        </div>
      );
    if (asking !== null) return null;
    return (
      <Button className="mt-1 w-full" data-choose={c.token} onClick={() => void choose(c, false)}>
        {t("Choose this release")}
      </Button>
    );
  };

  return (
    <div className="min-w-0 space-y-3 text-sm">
      <p className="break-words font-medium text-fg">{name}</p>
      {row.state === "not-held/adds-off" ? (
        <p className="break-words rounded-md border border-border bg-elevated/50 p-2.5 text-fg">
          {t(
            "Adds are off on this server. A release you choose is saved and is added within a few hours of adds being turned back on.",
          )}
        </p>
      ) : null}
      {list && searched ? (
        <div className="min-w-0 space-y-0.5 break-words text-xs text-fg-muted">
          {list.profile ? <p>{t("Profile: {profile}", { profile: list.profile })}</p> : null}
          {list.searchedAt ? (
            <p>
              {t("Searched {when}", {
                when: `${formatDateTime(list.searchedAt)} · ${relativeTime(list.searchedAt)}`,
              })}
            </p>
          ) : null}
          {usable && !checking && list.pickableUntil ? (
            <p>
              {t("You can choose from this list until {time}.", {
                time: formatDateTime(list.pickableUntil),
              })}
            </p>
          ) : null}
        </div>
      ) : null}
      <Button
        variant={searched ? "outline" : "default"}
        className="w-full"
        // Not while a confirmation shows: it belongs to the list on screen.
        disabled={searching || choosing !== null || asking !== null || (reading && !list)}
        aria-busy={searching}
        onClick={() => void search()}
      >
        <Search size={14} aria-hidden />{" "}
        {searching ? t("Searching…") : searched ? t("Search again") : t("Search releases")}
      </Button>
      <div aria-live="polite" className="space-y-2">
        {searching ? (
          <p role="status" className="break-words text-fg">
            {searched
              ? t(
                  "Searching. This can take up to a minute. The releases below are from the previous search.",
                )
              : t("Searching. This can take up to a minute.")}
          </p>
        ) : null}
        {checking && !searching ? (
          <p role="status" className="break-words text-fg">
            {t("Checking this title…")}
          </p>
        ) : null}
        {searchNote ? (
          <p className="break-words text-fg">
            {searchNote.kind === "line"
              ? searchNote.line
              : searched
                ? t("The search could not finish. The list below is from the previous search.")
                : t("The search could not finish. Try again shortly.")}
          </p>
        ) : null}
        {note ? <p className="break-words text-fg">{note}</p> : null}
        {readFailed ? <p className="break-words text-fg">{readFailed}</p> : null}
        {stale ? (
          <p className="break-words text-fg">
            {failedLine?.line ?? t("Could not refresh this title. Try again.")}
          </p>
        ) : null}
        {lines.map((l) => (
          <p key={l} className="break-words text-fg">
            {l}
          </p>
        ))}
      </div>
      {readFailed || stale ? (
        <Button
          variant="outline"
          disabled={reading}
          onClick={() => {
            const v = view.current;
            if (v) void refresh(v);
          }}
        >
          {t("Try again")}
        </Button>
      ) : null}
      {!list && reading ? <LoadingRows rows={3} /> : null}
      {eligible.length ? (
        <ul
          ref={listRef}
          tabIndex={-1}
          className="space-y-2 outline-none"
          aria-label={t("Releases Keep can use")}
        >
          {eligible.map((c, i) => (
            <li key={`${i}-${c.rank}`}>
              <KeptCandidateRow c={c} actions={rowActions(c)} />
            </li>
          ))}
        </ul>
      ) : null}
      {ruledOut.length ? (
        <div className="space-y-2">
          <Button
            variant="ghost"
            className="w-full justify-start"
            aria-expanded={showRuledOut}
            onClick={() => setRuledOutOpen(!showRuledOut)}
          >
            {showRuledOut
              ? t("Hide ruled-out releases ({count})", { count: ruledOut.length })
              : t("Show ruled-out releases ({count})", { count: ruledOut.length })}
          </Button>
          {showRuledOut ? (
            <ul className="space-y-2" aria-label={t("Ruled-out releases")}>
              {ruledOut.map((c, i) => (
                <li key={`${i}-${c.rank}`}>
                  <KeptCandidateRow c={c} />
                </li>
              ))}
            </ul>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}
