import { Badge, Button, Skeleton } from "@braedonsaunders/appkit-ui";
import { BookmarkPlus, ListChecks, Undo2, X } from "lucide-react";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { t, tc } from "../../i18n";
import { ApiError } from "../../lib/api";
import {
  KEPT_KIND_LABEL,
  canUnkeep,
  confirmUnkeep,
  keptAccess,
  keptApi,
  keptHref,
  keptKeepKey,
  keptKind,
  keptKindVariant,
  keptLine,
  keptName,
  keptWrite,
  keptWriteFor,
  timedSignal,
  type KeptKeep,
} from "../../lib/kept";
import {
  keptCanClearPick,
  keptClearLabel,
  keptPickEntry,
  keptPickLabel,
  keptPickWrites,
} from "../../lib/keptPick";
import {
  KEPT_PIN_NOTE,
  KeptPickSummary,
  KeptPicker,
  KeptPinLine,
  keptNoteFor,
  keptPickInPlace,
  type KeptReread,
  type KeptWriteRunner,
} from "./KeptPicker";

/** What the title's Keep read last said. */
type KeepState =
  | { kind: "kept"; keep: KeptKeep }
  | { kind: "none" }
  | { kind: "failed"; line: string }
  // Keep is not there for this caller or this key: no Sources access, not on
  // this server, or a key the server refuses.
  | { kind: "hidden" };

type ReadResult = "ok" | "failed" | "skipped";

/**
 * Keep on one film or episode: its state in a word and a plain line, Keep or
 * Stop keeping for managers, and the way to its card on the Kept page.
 * Viewers see the state without buttons. Rendered only for keys the server
 * takes a keep for; nothing is drawn for anyone without Sources access.
 *
 * The block is mounted per title key: another title is another block, so
 * nothing of one title's reads or actions reaches the next.
 */
export function KeepControl({
  titleKey,
  name,
}: {
  titleKey: string;
  /** The title's name for the confirmation, until the keep names it. */
  name: string;
}) {
  const { view, manage } = keptAccess(useAppOptional()?.boot.admins);
  const key = keptKeepKey(titleKey);
  if (!view || !key) return null;
  return <KeepBlock key={key} titleKey={key} name={name} manage={manage} />;
}

function KeepBlock({
  titleKey,
  name,
  manage,
}: {
  titleKey: string;
  name: string;
  manage: boolean;
}) {
  const [state, setState] = useState<KeepState | null>(null);
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState<string | null>(null);
  const [picking, setPicking] = useState(false);
  // The drawer is mounted from its first opening on.
  const [pickerUsed, setPickerUsed] = useState(false);
  // This mount; aborted and cleared when it goes. Every async step checks it
  // before touching state, so a late answer for a closed block does nothing.
  const view = useRef<AbortController | null>(null);
  const seq = useRef(0);
  const current = useRef<{ ctl: AbortController; done: Promise<ReadResult> } | null>(null);
  const latest = useRef<KeepState | null>(null);
  const live = (v: AbortController) => view.current === v;
  const heading = useRef<HTMLHeadingElement | null>(null);
  // The button that opened the picker; focus goes back to it (while it can
  // take focus), or to the heading.
  const opener = useRef<HTMLButtonElement | null>(null);
  const show = useCallback((s: KeepState) => {
    latest.current = s;
    setState(s);
    // The picker opens only on a press: leaving the kept state closes it, so
    // coming back (Try again, Keep) does not open it or read its list.
    if (s.kind !== "kept" || !s.keep.titles[0]) setPicking(false);
  }, []);

  // The line for the last quiet read that failed (none = the picker's own).
  const quietLine = useRef<string | undefined>(undefined);

  // A new read replaces the one in flight; only the newest read counts. A
  // quiet read (the picker's) shows only real answers about the title: kept,
  // not kept, not visible (400/403). Anything else, Keep being unavailable or
  // upgrading included, goes back to its caller as a failure with its line
  // and leaves the block as it was.
  const read = useCallback(
    (v: AbortController, quiet = false): Promise<ReadResult> => {
      const n = ++seq.current;
      const newest = () => view.current === v && seq.current === n;
      current.current?.ctl.abort();
      const signal = timedSignal(v.signal);
      const done = (async (): Promise<ReadResult> => {
        try {
          const page = await signal.run(keptApi.title(titleKey, false, signal.ctl.signal));
          if (!newest()) return "skipped";
          const keep = page.keeps[0];
          show(keep ? { kind: "kept", keep } : { kind: "none" });
          return "ok";
        } catch (e) {
          if (!newest()) return "skipped";
          if (!signal.timedOut() && e instanceof ApiError) {
            // Not kept is the ordinary answer, not a failure.
            if (e.status === 404) {
              show({ kind: "none" });
              return "ok";
            }
            if (e.status === 400 || e.status === 403) {
              show({ kind: "hidden" });
              return "ok";
            }
            if (e.code === "keep_unavailable" && !quiet) {
              show({ kind: "hidden" });
              return "ok";
            }
          }
          if (quiet) {
            const code = !signal.timedOut() && e instanceof ApiError ? e.code : null;
            quietLine.current =
              code === "keep_unavailable"
                ? t("Keep is not available on this server.")
                : code === "keep_upgrading"
                  ? t("Keep is finishing an upgrade. Try again shortly.")
                  : undefined;
            return "failed";
          }
          show({
            kind: "failed",
            line:
              e instanceof ApiError && e.code === "keep_upgrading"
                ? t("Keep is finishing an upgrade. Try again shortly.")
                : t("Could not read whether this title is kept."),
          });
          return "failed";
        } finally {
          signal.done();
        }
      })();
      current.current = { ctl: signal.ctl, done };
      return done;
    },
    [titleKey, show],
  );

  useEffect(() => {
    const ctl = new AbortController();
    view.current = ctl;
    // A keep or stop started in another view of this title finishes first;
    // the block shows its loading shape until then.
    const pending = keptWriteFor(titleKey);
    void (async () => {
      if (pending) await pending;
      if (view.current === ctl) void read(ctl);
    })();
    return () => {
      ctl.abort();
      if (view.current === ctl) view.current = null;
    };
  }, [titleKey, read]);

  /** Reads the title again in this mount; settles when its newest read has. */
  const reread = async (v: AbortController, quiet = false): Promise<ReadResult> => {
    if (!live(v)) return "skipped";
    void read(v, quiet);
    let last: ReadResult = "skipped";
    for (;;) {
      const p = current.current;
      if (!p || !live(v)) return last;
      last = await p.done;
      if (current.current === p) return last;
    }
  };

  /**
   * One action of this mount: busy until its write and the reread after it
   * settle. A write still in flight for the title from another view is
   * waited for and read, never sent twice.
   */
  const run = async (
    fn: (v: AbortController) => Promise<void>,
    adding = false,
  ): Promise<{ sent: boolean; failed?: { error: unknown } }> => {
    const v = view.current;
    if (!v) return { sent: false };
    setBusy(true);
    setNote(null);
    try {
      const pending = keptWriteFor(titleKey);
      if (pending) {
        await pending;
        await reread(v);
        return { sent: false };
      }
      await fn(v);
      return { sent: true };
    } catch (e) {
      if (live(v)) {
        setNote(keptNoteFor(e, adding));
        await reread(v);
      }
      return { sent: true, failed: { error: e } };
    } finally {
      if (live(v)) setBusy(false);
    }
  };
  const keep = () =>
    run(async (v) => {
      await keptWrite(titleKey, (signal) => keptApi.keep(titleKey, signal));
      if ((await reread(v)) === "failed" && live(v))
        show({ kind: "failed", line: t("Kept. Could not read its state.") });
    }, true);
  const unkeep = async (k: KeptKeep) => {
    const v = view.current;
    if (!v) return;
    // A confirmation answered after the block closed does nothing.
    if (!(await confirmUnkeep(keptTitle(k, name))) || !live(v)) return;
    await run(async (v) => {
      let out: { stillKept: boolean };
      try {
        out = await keptWrite(titleKey, (signal) => keptApi.unkeep(titleKey, signal));
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 404) throw e;
        // Nothing of the caller's was there: show what is true.
        await reread(v);
        const now = latest.current;
        if (live(v) && now?.kind === "kept" && !now.keep.mine)
          setNote(t("You no longer keep this title."));
        return;
      }
      if (!live(v)) return;
      // The caller's own keep is gone whatever the next read says.
      if (out.stillKept) {
        setNote(t("Someone else still keeps this title."));
        show({ kind: "kept", keep: { ...k, mine: false } });
      } else show({ kind: "none" });
      await reread(v);
    });
  };

  // A pick or its clear through the block's runner: busy until the reread
  // after it settles, whether or not the picker is still open.
  const write: KeptWriteRunner = async (send) => {
    let fresh = false;
    const r = await run(async (v) => {
      await send();
      fresh = (await reread(v)) === "ok";
    });
    if (!r.sent || r.failed) fresh = latest.current?.kind === "kept";
    return {
      outcome: !r.sent ? "waited" : r.failed ? "failed" : "done",
      error: r.failed?.error,
      fresh,
    };
  };
  const clearPick = () => write(() => keptPickWrites.clear(titleKey));
  // The picker's read of the title: its failure is the picker's to show.
  const rereadNow = async (): Promise<KeptReread> => {
    const v = view.current;
    if (!v) return { ok: false };
    quietLine.current = undefined;
    const r = await reread(v, true);
    return r === "ok" ? { ok: true } : { ok: false, line: quietLine.current };
  };

  const frame = (first: ReactNode, rest: ReactNode) => (
    <section
      aria-label={tc("keep a title", "Keep")}
      className="w-full rounded-lg border border-border bg-elevated/50 p-3.5 text-sm"
    >
      <div className="flex min-h-9 min-w-0 flex-wrap items-center gap-2">
        <h3 ref={heading} tabIndex={-1} className="m-0 text-sm font-semibold text-fg outline-none">
          {tc("keep a title", "Keep")}
        </h3>
        {first}
      </div>
      {rest}
    </section>
  );
  // While the title is read, the block holds its usual height: the heading
  // line, the state line and one row below it (the buttons for a manager,
  // the Kept page link for a viewer).
  if (!state)
    return frame(
      <Skeleton className="h-5 w-24 rounded" />,
      <div role="status" aria-label={t("Loading")}>
        <Skeleton className="mt-1 h-5 w-full max-w-64 rounded" />
        <Skeleton className={manage ? "mt-2 h-10 w-28 rounded-md" : "mt-2 h-9 w-36 rounded"} />
      </div>,
    );
  if (state.kind === "hidden") return null;

  // The action row: further per-title actions join this list.
  const actions: ReactNode[] = [];
  let first: ReactNode = null;
  let line: string | null;
  let summary: ReactNode = null;
  let picker: ReactNode = null;

  if (state.kind === "failed") {
    line = state.line;
    actions.push(
      <Button
        key="again"
        variant="outline"
        disabled={busy}
        onClick={() =>
          void run(async (v) => {
            await reread(v);
          })
        }
      >
        {t("Try again")}
      </Button>,
    );
  } else if (state.kind === "none") {
    line = t("Not kept");
    if (manage)
      actions.push(
        <Button key="keep" variant="outline" disabled={busy} onClick={() => void keep()}>
          <BookmarkPlus size={14} aria-hidden /> {tc("keep a title", "Keep")}
        </Button>,
      );
  } else {
    const k = state.keep;
    const row = k.titles[0];
    const kind = keptKind(row?.state ?? "");
    first = (
      <>
        <Badge variant={keptKindVariant(kind)}>{KEPT_KIND_LABEL[kind]}</Badge>
        {!k.mine ? (
          <p className="text-xs text-fg-muted">{t("Kept by someone else")}</p>
        ) : k.keptByOthers ? (
          <p className="text-xs text-fg-muted">{t("Someone else keeps it too")}</p>
        ) : null}
      </>
    );
    // A pick on a title that is not Ready replaces the state line; on Ready
    // it is the replacement, under the line.
    line = row && !keptPickInPlace(row) ? keptLine(row) : null;
    if (row?.pick) summary = <KeptPickSummary row={row} manage={manage} />;
    const entry = manage && row ? keptPickEntry(row) : null;
    if (entry === "pinned")
      actions.push(
        <div key="pinned" className="w-full">
          <KeptPinLine />
        </div>,
      );
    else if (entry)
      actions.push(
        <Button
          key="pick"
          variant="outline"
          disabled={busy}
          aria-haspopup="dialog"
          aria-expanded={picking}
          onClick={(e) => {
            opener.current = e.currentTarget;
            setPickerUsed(true);
            setPicking(true);
          }}
        >
          <ListChecks size={14} aria-hidden /> {row ? keptPickLabel(row) : null}
        </Button>,
      );
    if (manage && row && keptCanClearPick(row))
      actions.push(
        <Button key="clear" variant="outline" disabled={busy} onClick={() => void clearPick()}>
          <Undo2 size={14} aria-hidden /> {keptClearLabel(row)}
        </Button>,
      );
    if (manage && row && pickerUsed)
      picker = (
        <KeptPicker
          open={picking}
          titleKey={titleKey}
          name={keptTitle(k, name)}
          row={row}
          fresh
          busy={busy}
          onClose={() => setPicking(false)}
          onWrite={write}
          onReread={rereadNow}
          fallbackFocus={() =>
            opener.current?.isConnected && !opener.current.disabled
              ? opener.current
              : heading.current
          }
        />
      );
    if (manage && canUnkeep(k))
      actions.push(
        <Button key="unkeep" variant="ghost" disabled={busy} onClick={() => void unkeep(k)}>
          <X size={14} aria-hidden /> {t("Stop keeping")}
        </Button>,
      );
    // Sources view, which every reader of this block has, opens the Kept page.
    actions.push(
      <Link
        key="link"
        to={keptHref(titleKey)}
        className="inline-flex min-h-9 items-center text-sm text-fg underline underline-offset-2"
      >
        {t("View on the Kept page")}
      </Link>,
    );
  }
  // A refusal that the reread then shows as the state is said once; a pinned
  // refusal is the pin line, unless the block already shows it.
  const pinShown = state.kind === "kept" && !!manage && !!state.keep.titles[0]?.pinned;
  const noteLine =
    note === KEPT_PIN_NOTE
      ? pinShown
        ? null
        : "pin"
      : note && !(state.kind === "failed" && state.line === note)
        ? note
        : null;

  return frame(
    first,
    <>
      <div aria-live="polite">
        {line ? (
          <p className={`mt-1 break-words ${state.kind === "none" ? "text-fg-muted" : "text-fg"}`}>
            {line}
          </p>
        ) : null}
        {summary ? <div className="mt-1">{summary}</div> : null}
        {noteLine === "pin" ? (
          <div className="mt-1">
            <KeptPinLine />
          </div>
        ) : noteLine ? (
          <p className="mt-1 break-words text-fg">{noteLine}</p>
        ) : null}
      </div>
      {actions.length ? (
        <div className="mt-2 flex flex-wrap items-center gap-2">{actions}</div>
      ) : null}
      {picker}
    </>,
  );
}

/** The keep's own name, or the one the page knows. */
function keptTitle(k: KeptKeep, fallback: string): string {
  return k.title ? keptName(k) : fallback;
}
