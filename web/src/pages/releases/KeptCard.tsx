import { Badge, Button } from "@braedonsaunders/appkit-ui";
import { ChevronDown, ChevronUp, ListChecks, RotateCcw, Search, Undo2, X } from "lucide-react";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { CopyButton } from "../../components/CopyButton";
import { LoadingRows } from "../../components/feedback";
import { t } from "../../i18n";
import { formatBytes, formatDateTime, relativeTime } from "../../lib/format";
import {
  KEPT_KIND_LABEL,
  canRetry,
  canSearch,
  canUnkeep,
  confirmUnkeep,
  keptAccountName,
  keptApi,
  keptHint,
  keptHowChosen,
  keptKind,
  keptKindVariant,
  keptLine,
  keptName,
  keptOpenFailedCause,
  keptOpenFailedLine,
  keptOrigin,
  keptSelectionStop,
  keptShownName,
  keptWrite,
  keptWriteFor,
  type KeptKeep,
  type KeptTitle,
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
  type KeptWriteOutcome,
} from "./KeptPicker";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import { ReleaseName } from "./ReleaseName";

/** A stored time in full, with how long ago or ahead it is. */
function When({ at }: { at: string }) {
  return (
    <>
      {formatDateTime(at)} · {relativeTime(at)}
    </>
  );
}

/**
 * One kept film or episode: its state in one plain line, what a manager can
 * do, and (opened, managers only) what Keep stored about it.
 */
export function KeptCard({
  keep,
  manage,
  open,
  loaded,
  onToggle,
  canOpen,
  onChanged,
  onRetryDetails,
  onRemoved,
}: {
  keep: KeptKeep;
  manage: boolean;
  open: boolean;
  /** The details read has answered, or failed. */
  loaded: boolean | "failed";
  onToggle: () => void;
  /** Whether the caller may open a console address (the title link). */
  canOpen: (href: string) => boolean;
  /** Read the title again after an action; settles when the read has. */
  onChanged: (key: string) => Promise<boolean>;
  /** Read the details again after a failed read. */
  onRetryDetails: (key: string) => Promise<void>;
  /** The caller's keep is gone; the page drops or rereads the card. */
  onRemoved: (key: string, stillKept: boolean) => Promise<unknown>;
}) {
  const row: KeptTitle | undefined = keep.titles[0];
  const name = keptName(keep);
  const detailsId = useId();
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState<string | null>(null);
  const [picking, setPicking] = useState(false);
  // The drawer is mounted from its first opening on, so closed cards carry none.
  const [pickerUsed, setPickerUsed] = useState(false);
  // The keep whose reread failed: until the page hands the card a newer
  // keep, what it shows may be out of date.
  const [failedFor, setFailedFor] = useState<KeptKeep | null>(null);
  const shown = useRef(keep);
  shown.current = keep;
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const heading = useRef<HTMLElement | null>(null);
  // The button that opened the picker; focus goes back to it (while it can
  // take focus), or to the title.
  const opener = useRef<HTMLButtonElement | null>(null);
  // The picker opens only on a press: a card without its row closes it.
  if (!row && picking) setPicking(false);
  if (!row) return null;
  const kind = keptKind(row.state);
  // A pick on a title that is not Ready says more than the state line and
  // its hint; on Ready the pick is the replacement, shown under the state.
  const pickInPlace = keptPickInPlace(row);
  // The hints point at Search, which a pick replaces.
  const hint = manage && !row.pick ? keptHint(row.state) : null;
  const href = releaseTitleHref(keep.key);
  const entry = manage ? keptPickEntry(row) : null;
  const clear = manage && keptCanClearPick(row);

  /** Reads the title again through the page; true when that read succeeded. */
  const reread = async (say = true): Promise<boolean> => {
    const was = shown.current;
    const ok = await onChanged(keep.key);
    if (!alive.current) return ok;
    setFailedFor(ok ? null : was);
    if (!ok && say) setNote(t("Could not refresh this title. Try again."));
    return ok;
  };
  /**
   * The card's one action runner, for its own buttons and the picker's
   * writes: busy until the write and the read after it settle, whether it
   * worked, was refused or timed out. A write for the title still in flight
   * from another view is waited for and read, never sent twice.
   */
  const run = async (
    write: () => Promise<unknown>,
    after?: (out: unknown) => Promise<boolean>,
  ): Promise<KeptWriteOutcome> => {
    setBusy(true);
    setNote(null);
    try {
      const pending = keptWriteFor(keep.key);
      if (pending) {
        await pending;
        return { outcome: "waited", fresh: await reread() };
      }
      let out: unknown;
      try {
        out = await write();
      } catch (e) {
        if (alive.current) setNote(keptNoteFor(e));
        // A refused or timed-out write may still have changed the title.
        return { outcome: "failed", error: e, fresh: await reread(false) };
      }
      try {
        return { outcome: "done", fresh: after ? await after(out) : await reread() };
      } catch {
        return { outcome: "done", fresh: false };
      }
    } finally {
      if (alive.current) setBusy(false);
    }
  };
  const act = (action: "retry" | "search") =>
    run(() => keptWrite(keep.key, (signal) => keptApi.act(keep.key, action, signal)));
  const clearPick = () => run(() => keptPickWrites.clear(keep.key));
  const unkeep = async () => {
    if (!(await confirmUnkeep(name)) || !alive.current) return;
    await run(
      () => keptWrite(keep.key, (signal) => keptApi.unkeep(keep.key, signal)),
      async (out) => {
        const { stillKept } = out as { stillKept: boolean };
        // The note says what changed; the card already shows it, whatever the
        // reread answers.
        if (stillKept) setNote(t("Someone else still keeps this title."));
        await onRemoved(keep.key, stillKept);
        return true;
      },
    );
  };
  const noteShown = note === KEPT_PIN_NOTE ? entry === "pinned" ? null : <KeptPinLine /> : note;
  const openFailed = keptOpenFailedLine(row);

  return (
    <article className="rounded-lg border border-border bg-surface p-3.5 text-sm" aria-label={name}>
      <header className="flex min-w-0 flex-wrap items-start justify-between gap-2">
        <div className="min-w-0 flex-1">
          {canOpen(href) ? (
            <Link
              ref={(el) => {
                heading.current = el;
              }}
              to={href}
              className="break-words font-medium text-fg hover:underline"
            >
              {name}
            </Link>
          ) : (
            <p
              ref={(el) => {
                heading.current = el;
              }}
              tabIndex={-1}
              className="break-words font-medium text-fg outline-none"
            >
              {name}
            </p>
          )}
          {!keep.mine ? (
            <p className="text-xs text-fg-muted">{t("Kept by someone else")}</p>
          ) : keep.keptByOthers ? (
            <p className="text-xs text-fg-muted">{t("Someone else keeps it too")}</p>
          ) : null}
        </div>
        <div className="flex shrink-0 flex-col items-end gap-1">
          <Badge variant={keptKindVariant(kind)}>{KEPT_KIND_LABEL[kind]}</Badge>
          {manage ? (
            <Button
              variant="ghost"
              size="sm"
              aria-expanded={open}
              aria-controls={detailsId}
              onClick={onToggle}
            >
              {open ? <ChevronUp size={14} aria-hidden /> : <ChevronDown size={14} aria-hidden />}
              {t("Details")}
            </Button>
          ) : null}
        </div>
      </header>
      <div className="mt-1.5 space-y-1">
        {pickInPlace ? (
          <KeptPickSummary row={row} manage={manage} />
        ) : (
          <p className="break-words text-fg">{keptLine(row)}</p>
        )}
        {openFailed ? <p className="break-words text-fg">{openFailed}</p> : null}
        {hint ? <p className="text-fg">{hint}</p> : null}
        {row.nextAt ? (
          <p className="text-xs text-fg-muted">
            {t("Next try {when}", {
              when: `${formatDateTime(row.nextAt)} · ${relativeTime(row.nextAt)}`,
            })}
          </p>
        ) : null}
        {row.working ? (
          <p className="text-xs text-fg-muted" role="status">
            {t("Working on it now")}
          </p>
        ) : null}
        {row.release ? (
          <div className="min-w-0 text-sm">
            <p className="text-xs text-fg-muted">
              {t("Release")}
              {row.release.size > 0 ? ` · ${formatBytes(row.release.size)}` : ""}
            </p>
            <ReleaseName name={keptShownName(row.release.name, row.release.nameHidden)} />
          </div>
        ) : null}
        {row.pick && !pickInPlace ? (
          <div className="mt-2 border-t border-border/60 pt-2">
            <KeptPickSummary row={row} manage={manage} />
          </div>
        ) : null}
        {noteShown ? (
          <div className="text-fg" role="status">
            {typeof noteShown === "string" ? <p>{noteShown}</p> : noteShown}
          </div>
        ) : null}
      </div>
      {manage && (canSearch(row) || canRetry(row) || canUnkeep(keep) || entry || clear) ? (
        <div className="mt-3 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3">
          {entry === "pinned" ? (
            <div className="w-full">
              <KeptPinLine />
            </div>
          ) : entry ? (
            <Button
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
              <ListChecks size={14} aria-hidden /> {keptPickLabel(row)}
            </Button>
          ) : null}
          {clear ? (
            <Button variant="outline" disabled={busy} onClick={() => void clearPick()}>
              <Undo2 size={14} aria-hidden /> {keptClearLabel(row)}
            </Button>
          ) : null}
          {canSearch(row) ? (
            <Button variant="outline" disabled={busy} onClick={() => void act("search")}>
              <Search size={14} aria-hidden /> {t("Search")}
            </Button>
          ) : null}
          {canRetry(row) ? (
            <Button variant="outline" disabled={busy} onClick={() => void act("retry")}>
              <RotateCcw size={14} aria-hidden /> {t("Retry")}
            </Button>
          ) : null}
          {canUnkeep(keep) ? (
            <Button variant="ghost" disabled={busy} onClick={() => void unkeep()}>
              <X size={14} aria-hidden /> {t("Stop keeping")}
            </Button>
          ) : null}
        </div>
      ) : null}
      {manage && pickerUsed ? (
        <KeptPicker
          open={picking}
          titleKey={keep.key}
          name={name}
          row={row}
          fresh={failedFor !== keep}
          busy={busy}
          onClose={() => setPicking(false)}
          onWrite={(write) => run(write)}
          onReread={async () => ((await reread(false)) ? { ok: true } : { ok: false })}
          fallbackFocus={() =>
            opener.current?.isConnected && !opener.current.disabled
              ? opener.current
              : heading.current
          }
        />
      ) : null}
      {manage && open ? (
        <KeptDetails
          id={detailsId}
          keep={keep}
          row={row}
          loaded={loaded}
          onRetry={() => void onRetryDetails(keep.key)}
        />
      ) : null}
    </article>
  );
}

/** What Keep stored about a title; only what the API returned is shown. */
function KeptDetails({
  id,
  keep,
  row,
  loaded,
  onRetry,
}: {
  id: string;
  keep: KeptKeep;
  row: KeptTitle;
  loaded: boolean | "failed";
  onRetry: () => void;
}) {
  if (loaded === "failed")
    return (
      <div id={id} className="mt-2 flex flex-wrap items-center gap-2 text-sm text-fg" role="status">
        {t("Could not read the details.")}
        <Button variant="outline" onClick={onRetry}>
          {t("Try again")}
        </Button>
      </div>
    );
  if (!loaded)
    return (
      <div id={id} className="mt-2">
        <LoadingRows rows={2} />
      </div>
    );
  const item = (term: string, value: ReactNode) => (
    <div className="min-w-0">
      <dt className="text-xs text-fg-muted">{term}</dt>
      <dd className="min-w-0 break-words text-fg">{value}</dd>
    </div>
  );
  const how = keptHowChosen(row.boundBy);
  const job = row.job;
  return (
    <div id={id} className="mt-2 rounded-md border border-border/60 p-3">
      <dl className="space-y-2 text-sm">
        {row.copies?.length
          ? item(
              t("Where it is"),
              <ul className="space-y-1.5">
                {row.copies.map((c) => (
                  <li key={c.account}>
                    <p>{keptAccountName(c)}</p>
                    {keptOrigin(c.origin) ? (
                      <p className="text-xs text-fg-muted">{keptOrigin(c.origin)}</p>
                    ) : null}
                    {c.seenAt ? (
                      <p className="text-xs text-fg-muted">
                        {t("Last seen there: {when}", {
                          when: `${formatDateTime(c.seenAt)} · ${relativeTime(c.seenAt)}`,
                        })}
                      </p>
                    ) : null}
                  </li>
                ))}
              </ul>,
            )
          : null}
        {row.infoHash
          ? item(
              t("Info hash"),
              <div className="flex flex-wrap items-center gap-2">
                <code className="min-w-0 break-all font-mono text-xs text-fg">{row.infoHash}</code>
                <CopyButton value={row.infoHash} label={t("Copy info hash")} />
              </div>,
            )
          : null}
        {how || row.matchesPin
          ? item(
              t("How it was chosen"),
              <>
                {how ? <p>{how}</p> : null}
                {row.matchesPin ? <p>{t("Matches your pin")}</p> : null}
              </>,
            )
          : null}
        {row.boundAt ? item(t("Chosen"), <When at={row.boundAt} />) : null}
        {row.openFailed
          ? item(
              t("Kept copy"),
              [
                row.openFailed.at
                  ? t("Did not open on {date}.", { date: formatDateTime(row.openFailed.at) })
                  : t("Did not open."),
                keptOpenFailedCause(row.openFailed.reason),
              ]
                .filter(Boolean)
                .join(" "),
            )
          : null}
        {job?.selectionStop
          ? item(t("Why file selection stopped"), keptSelectionStop(job.selectionStop))
          : null}
        {job?.tried ? item(t("Releases tried"), job.tried) : null}
        {job?.adds ? item(t("Adds sent"), job.adds) : null}
        {job?.waitingSince ? item(t("Waiting since"), <When at={job.waitingSince} />) : null}
        {row.interactiveSearchAt
          ? item(t("Last interactive search"), <When at={row.interactiveSearchAt} />)
          : null}
        {keep.createdAt ? item(t("Kept since"), <When at={keep.createdAt} />) : null}
      </dl>
    </div>
  );
}
