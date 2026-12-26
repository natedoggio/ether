import {
  Alert,
  AlertDescription,
  Button,
  Spinner,
  confirmDialog,
} from "@braedonsaunders/appkit-ui";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { t, tn } from "../../i18n";
import { ADMIN_ROUTES, adminsCanOpen } from "../../lib/admins";
import { ApiError, api } from "../../lib/api";
import { useInterval } from "../../lib/hooks";
import {
  KEEP_EVERYTHING,
  OFF_STATES,
  TITLE_STATES,
  choiceLine,
  choiceOf,
  gatheringLine,
  keepIsHidden,
  keepOffLine,
  keptListName,
  keptListWords,
  keptListsApi,
  offersKeeping,
  sameChoice,
  troubleLine,
  versionNames,
  versionsGoneLine,
  whyNotLine,
  type KeptList,
  type KeptListChoice,
  type KeptListVersion,
  type KeptListsAnswer,
} from "../../lib/keptLists";
import { Drawer } from "../Drawer";
import { KEEP_HREF, KeepSwitchLink } from "../keep/KeepCard";
import {
  KeepListChoice,
  choiceOfDraft,
  draftOf,
  showsLabel,
  type ChoiceDraft,
} from "./KeepListChoice";
import { KeepListPreview, useListPreview, type PreviewedChoice } from "./KeepListPreview";
import { KeepListStates } from "./KeepListStates";
import { KeepListTitles, useListTitles } from "./KeepListTitles";
import { ListError } from "./ListError";
import type { KeptListView } from "./useKeptList";

const POLL_MS = 15_000;

/** A write that failed, until the list as it is after it says what became of it. */
interface Failed {
  error: unknown;
  /** Whether the list has what was asked for. */
  done?: (now: KeptListsAnswer) => boolean;
  /** It was the choice: that stays to be sent again. */
  chosen: boolean;
  revision?: number;
  /** What was known before: only what is read later can tell. */
  known?: KeptListsAnswer;
}

/** Whether a write's answer was lost, so that nobody knows if it was done. */
const isLost = (error: unknown) =>
  !(error instanceof ApiError) || error.status === 0 || error.status >= 500;

/**
 * Everything about keeping one list: what it would begin and the choice while it is off,
 * how far it is and what it asks once it is on. Mounted while it is open.
 *
 * What is sent is what was shown: a choice with the preview it had, an answer with the
 * titles it is about, each with the revision that was there beside it.
 */
export function KeepListDrawer({
  view,
  onClose,
  onRebuilt,
}: {
  view: KeptListView;
  onClose: () => void;
  onRebuilt?: () => void;
}) {
  const { data, list, manage, source, loading, error, refresh } = view;
  const [begun, setBegun] = useState(false);
  const [changing, setChanging] = useState(false);
  // Until something is chosen here, the choice is the one the list has.
  const [touched, setTouched] = useState<{ draft: ChoiceDraft; revision?: number } | null>(null);
  const [note, setNote] = useState<string | null>(null);
  const [failed, setFailed] = useState<Failed | null>(null);
  const alive = useRef(true);

  // What was read when the page opened may be old by now: the drawer begins with a new read.
  useEffect(() => {
    alive.current = true;
    let mounted = true;
    void refresh().then(() => mounted && setBegun(true));
    return () => {
      mounted = false;
      alive.current = false;
    };
  }, [refresh]);

  const hidden = keepIsHidden(error);
  const there = begun && !!data && !hidden;
  const keepable = !!data?.source?.keepable;
  const asking = list?.on ? (list.titles.asking ?? 0) : 0;
  // A new choice would take what is asked about with it: the answer comes first.
  const choosing = there && manage && (!list?.on || (changing && keepable && !asking));
  const leaving = !!list && !list.on && !!list.titles.leaving;
  const saved = list ? choiceOf(list) : KEEP_EVERYTHING;
  const draft = touched?.draft ?? draftOf(saved);
  const choice = choiceOfDraft(draft);
  const preview = useListPreview(
    source,
    // While titles leave a list that is off it is read again and again: that voids nothing.
    choosing && keepable && choice && (!loading || leaving) && !error
      ? { choice, revision: list?.revision, beside: view.beside }
      : null,
    !!draft.typing,
  );
  const asked = useListTitles(
    there && asking ? list?.id : undefined,
    "asking",
    `${list?.revision} ${asking}`,
  );
  useInterval(view.poll, (choosing && !leaving) || view.writing ? null : POLL_MS);

  const settle = (failed: Failed, now: KeptListsAnswer) => {
    setFailed(null);
    const lost = isLost(failed.error);
    if (lost && failed.done?.(now)) {
      if (failed.chosen) finish();
      return;
    }
    // Someone else's change does not take away what was being chosen.
    if (failed.chosen) setChanging(true);
    setNote(
      lost && failed.chosen && now.lists[0]?.revision !== failed.revision
        ? t("This list was changed meanwhile.")
        : keptListWords(failed.error),
    );
  };
  const finish = () => {
    setChanging(false);
    setTouched(null);
  };
  // The read after a lost answer can fail too: then the next one that does not tells.
  useEffect(() => {
    if (failed && data && data !== failed.known && !loading && !error) settle(failed, data);
  });

  /**
   * One write, and what is there after it, which is returned once the write was made. After
   * the drawer is closed only that is read.
   */
  const act = async (
    send: () => Promise<unknown>,
    { done, chosen = false }: Pick<Failed, "done"> & { chosen?: boolean } = {},
  ) => {
    let then: KeptListsAnswer | undefined;
    await view.write(async () => {
      setNote(null);
      let error: unknown;
      let ok = false;
      try {
        await send();
        ok = true;
      } catch (e) {
        error = e;
      }
      if (ok && chosen && alive.current) finish();
      const now = await refresh();
      if (ok) then = now;
      if (ok || !alive.current) return;
      const failed = { error, done, chosen, revision: list?.revision, known: data };
      if (now) settle(failed, now);
      else setFailed(failed);
    });
    return then;
  };
  const keep = ({ choice, revision, preview }: PreviewedChoice) => {
    setTouched({ draft: draftOf(choice), revision });
    void act(
      async () => {
        const out = await keptListsApi.keep(source, choice, preview.titles, revision);
        if (alive.current) view.show(out.list);
      },
      {
        chosen: true,
        done: ({ lists: [now] }) => !!now?.on && sameChoice(now, choice),
      },
    );
  };
  const answer = (id: number, revision: number, yes: boolean) =>
    void act(() => keptListsApi.answer(id, revision, yes), {
      done: ({ lists: [now] }) => !now?.titles.asking,
    });
  const stop = async (list: KeptList) => {
    let { revision } = list;
    for (let again = false; ; again = true) {
      const ok = await confirmDialog({
        title: t("Stop keeping these titles?"),
        message: [
          again ? t("This list was changed meanwhile.") : "",
          t("What has no copy is let go, and nothing more is looked for."),
          t("Copies stay."),
        ]
          .filter(Boolean)
          .join(" "),
        confirmLabel: t("Stop keeping"),
      });
      if (!ok || !alive.current) return;
      const now = await refresh();
      if (!now?.lists[0]?.on || !alive.current) return;
      if (now.lists[0].revision === revision) break;
      revision = now.lists[0].revision;
    }
    await act(() => keptListsApi.stop(list.id), { done: ({ lists: [now] }) => !now?.on });
  };
  const rebuild = () =>
    void act(
      async () => {
        await api.rebuildCollection(source.slice(source.indexOf(":") + 1));
        onRebuilt?.();
      },
      { done: ({ source }) => source?.why !== "not-built" },
    );

  const missing = there && !data.ready && !list?.on;
  const busy = view.writing || !!error;
  const ready = preview.current;
  const foot =
    choosing && keepable ? (
      <>
        {list?.on ? (
          <Button
            variant="outline"
            className="max-md:min-h-10"
            disabled={view.writing}
            onClick={() => {
              setNote(null);
              finish();
            }}
          >
            {t("Cancel")}
          </Button>
        ) : null}
        {missing ? null : (
          <Button
            className="h-auto min-h-9 whitespace-normal max-md:min-h-10"
            disabled={busy || !ready}
            onClick={() => ready && keep(ready)}
          >
            {view.writing ? <Spinner size={14} label={t("Saving")} /> : null}
            {keepLabel(ready, !!list?.on)}
          </Button>
        )}
      </>
    ) : there && list && asking && manage ? (
      [false, true].map((yes) => (
        <Button
          key={String(yes)}
          variant={yes ? "default" : "outline"}
          className="max-md:min-h-10"
          // The answer is about the titles on the screen.
          disabled={busy || !asked.ready}
          onClick={() => answer(list.id, list.revision, yes)}
        >
          {yes ? t("Yes") : t("No")}
        </Button>
      ))
    ) : null;
  const again = () => void refresh();
  const states = TITLE_STATES.filter(
    ({ state }) => list?.titles[state] && (list.on || OFF_STATES.has(state)),
  );
  const rows =
    list && states.length ? (
      <KeepListStates list={list} states={states} manage={manage} busy={busy} act={act} />
    ) : null;
  const goneLine = list ? versionsGoneLine(list) : null;
  // Another choice came from elsewhere while this one was being made.
  const overtaken = choosing && !!touched && touched.revision !== list?.revision && !view.writing;

  return (
    <Drawer
      open
      title={
        data && manage && !list?.on && offersKeeping(data) && data.source?.why !== "gone"
          ? t("Keep titles")
          : t("Kept titles")
      }
      description={keptListName({ source, name: view.name })}
      onClose={onClose}
      footer={
        foot ? (
          <div className="flex flex-wrap items-center justify-end gap-2">{foot}</div>
        ) : undefined
      }
    >
      <div aria-live="polite">
        {note || overtaken ? (
          <Alert variant="warning" className="mb-5">
            <AlertDescription>{note ?? t("This list was changed meanwhile.")}</AlertDescription>
          </Alert>
        ) : null}
      </div>
      <div className="space-y-5 text-sm">
        {begun && error ? <ListError error={error} onRetry={again} /> : null}
        {!there ? (
          begun && error ? null : (
            <Spinner size={18} label={t("Loading")} />
          )
        ) : (
          <>
            {!keepable ? (
              <WhyNot view={view} disabled={busy} onRebuild={rebuild} onAgain={again} />
            ) : null}
            {choosing ? (
              keepable ? (
                <>
                  {list?.on ? <Now choice={saved} versions={data.versions} /> : null}
                  {goneLine ? <p className="break-words text-fg">{goneLine}</p> : null}
                  {choice ? (
                    <KeepListPreview
                      state={preview}
                      only={(choice) => versionNames(choice, data.versions)}
                      neverRead={!!data.source?.neverRead}
                      onRetry={again}
                    />
                  ) : null}
                  {missing ? (
                    <Missing missing={data.missing} busy={loading} onAgain={again} />
                  ) : null}
                  <KeepListChoice
                    draft={draft}
                    saved={saved}
                    versions={data.versions ?? []}
                    names={!!list?.versions?.length}
                    neverRead={!!data.source?.neverRead}
                    disabled={view.writing}
                    focus={changing}
                    onChange={(draft) =>
                      setTouched((was) => ({ draft, revision: (was ?? list)?.revision }))
                    }
                  />
                </>
              ) : null
            ) : list?.on ? (
              <On
                list={list}
                versions={data.versions}
                off={data.missing.includes("keep")}
                asked={asking ? <KeepListTitles of={asked} /> : null}
                rows={rows}
                manage={manage}
                keepable={keepable}
                busy={busy}
                onChange={() => {
                  setNote(null);
                  setTouched(null);
                  setChanging(true);
                }}
                onStop={() => void stop(list)}
              />
            ) : (
              <p className="text-fg-muted">{t("Off")}</p>
            )}
            {list?.on ? null : rows}
          </>
        )}
      </div>
    </Drawer>
  );
}

const choiceDetails = (choice: KeptListChoice, versions?: KeptListVersion[]) => {
  const names = versionNames(choice, versions);
  return [
    showsLabel(choice.shows),
    choice.shows.specials ? t("Specials") : "",
    names ? t("Kept only in these versions: {names}", { names }) : "",
  ]
    .filter(Boolean)
    .join(" · ");
};

/** The choice a list has while another one is made. */
function Now({ choice, versions }: { choice: KeptListChoice; versions?: KeptListVersion[] }) {
  return (
    <p className="break-words text-fg-muted">
      {t("Now: {choice}", { choice: `${choiceLine(choice)} · ${choiceDetails(choice, versions)}` })}
    </p>
  );
}

function keepLabel(ready: PreviewedChoice | undefined, on: boolean): string {
  if (on) return t("Save");
  if (!ready) return t("Keep titles");
  if (ready.choice.now) return t("Keep future additions");
  const count = ready.preview.counts - ready.preview.stopped;
  return count > 0 ? tn(count, "Keep {count} title", "Keep {count} titles") : t("Keep this list");
}

/** How far a list is, what it asks, and what can be done with it. */
function On({
  list,
  versions,
  off,
  asked,
  rows,
  manage,
  keepable,
  busy,
  onChange,
  onStop,
}: {
  list: KeptList;
  versions?: KeptListVersion[];
  /** Keep is switched off. */
  off: boolean;
  /** The titles it asks about. */
  asked: ReactNode;
  /** Its numbers, null without any. */
  rows: ReactNode;
  manage: boolean;
  keepable: boolean;
  busy: boolean;
  onChange: () => void;
  onStop: () => void;
}) {
  const asking = list.titles.asking ?? 0;
  const lines = [
    off ? keepOffLine() : null,
    gatheringLine(list),
    troubleLine(list),
    versionsGoneLine(list),
  ].filter(Boolean);
  return (
    <>
      {asking ? (
        <section
          aria-label={t("New titles")}
          className="space-y-3 rounded-lg border border-border bg-bg-subtle p-3"
        >
          <p className="font-medium text-fg">
            {tn(asking, "{count} new title. Keep it?", "{count} new titles. Keep them?")}
          </p>
          {asked}
        </section>
      ) : null}
      {lines.map((line) => (
        <p key={line} className="break-words text-fg">
          {line}
        </p>
      ))}
      {off ? <KeepSwitchLink /> : null}
      <div>
        <p className="font-medium text-fg">{choiceLine(list)}</p>
        <p className="mt-0.5 break-words text-fg-muted">
          {choiceDetails(choiceOf(list), versions)}
        </p>
      </div>
      {rows ? (
        rows
      ) : !asking && !list.gathering && !list.has ? (
        <p className="text-fg-muted">{t("No titles yet")}</p>
      ) : null}
      {manage ? (
        <div className="flex flex-wrap gap-2">
          {asking || !keepable ? null : (
            <Button
              variant="outline"
              className="max-md:min-h-10"
              disabled={busy}
              onClick={onChange}
            >
              {t("Change")}
            </Button>
          )}
          <Button variant="outline" className="max-md:min-h-10" disabled={busy} onClick={onStop}>
            {t("Stop keeping")}
          </Button>
        </div>
      ) : null}
    </>
  );
}

function CheckAgain({ busy, onClick }: { busy: boolean; onClick: () => void }) {
  return (
    <Button
      variant="outline"
      size="sm"
      className="max-md:min-h-10"
      disabled={busy}
      onClick={onClick}
    >
      {t("Check again")}
    </Button>
  );
}

const LINK =
  "inline-flex min-h-10 items-center font-medium text-fg underline underline-offset-2 break-words";

/** What lists need that is not there, each with the page where it is set. */
export function ListNeeds({ missing }: { missing: string[] }) {
  // Each is set on a page that only the owner can open.
  const owner = !useAppOptional()?.boot.admins;
  const needs: Record<string, { text: string; to?: string }> = {
    keep: { text: keepOffLine(), to: KEEP_HREF },
    feed: { text: t("An indexer with a release feed"), to: "/sources/indexers" },
    monitor: { text: t("New releases set to “When they can play”"), to: "/services/tmdb" },
    accounts: {
      text: t("A debrid account that takes kept titles, or a Usenet provider"),
      to: "/sources/debrid",
    },
    servers: { text: t("All servers updated to this version of Ether"), to: "/cluster" },
  };
  return (
    <ul className="space-y-1 text-fg">
      {missing.map((need) => {
        const known = needs[need];
        return (
          <li key={need} className="break-words">
            {known?.to && owner ? (
              <Link to={known.to} className={LINK}>
                {known.text}
              </Link>
            ) : (
              (known?.text ?? need)
            )}
          </li>
        );
      })}
    </ul>
  );
}

/** What has to be there before a list can be switched on, in place of its button. */
function Missing({
  missing,
  busy,
  onAgain,
}: {
  missing: string[];
  busy: boolean;
  onAgain: () => void;
}) {
  return (
    <section
      aria-label={t("Still missing")}
      className="space-y-2 rounded-lg border border-border bg-bg-subtle p-3"
    >
      <p className="font-medium text-fg">{t("Still missing")}</p>
      <ListNeeds missing={missing} />
      <CheckAgain busy={busy} onClick={onAgain} />
    </section>
  );
}

/** Why the source is no list that can be kept now, with what helps. */
function WhyNot({
  view,
  disabled,
  onRebuild,
  onAgain,
}: {
  view: KeptListView;
  disabled: boolean;
  onRebuild: () => void;
  onAgain: () => void;
}) {
  const why = view.data?.source?.why;
  const admins = useAppOptional()?.boot.admins;
  const role = admins?.role;
  const mayRebuild = !role || role.fullAccess || role.permissions.includes("library.manage");
  return (
    <div className="space-y-2">
      <p className="break-words text-fg">{whyNotLine(why)}</p>
      {why === "not-built" && mayRebuild ? (
        <Button
          variant="outline"
          size="sm"
          className="max-md:min-h-10"
          disabled={disabled}
          onClick={onRebuild}
        >
          {view.writing ? <Spinner size={14} label={t("Loading")} /> : null}
          {t("Rebuild now")}
        </Button>
      ) : why === "watchlists-off" && adminsCanOpen(admins, ADMIN_ROUTES, "/viewers/watchlists") ? (
        <Link to="/viewers/watchlists" className={LINK}>
          {t("Turn it on in Viewers")}
        </Link>
      ) : why === "unread" ? (
        <CheckAgain busy={view.loading} onClick={onAgain} />
      ) : null}
    </div>
  );
}
