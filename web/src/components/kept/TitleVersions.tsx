import { Button, Spinner, Switch } from "@braedonsaunders/appkit-ui";
import { Search } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { useAppOptional } from "../../app-context";
import { t, tn } from "../../i18n";
import { useAsync, useInterval } from "../../lib/hooks";
import { keptListAccess } from "../../lib/keptLists";
import { keptWord } from "../../lib/keptRequests";
import {
  copyBlock,
  copyOutcome,
  copyStanding,
  copyUnchecked,
  keptCopyApi,
  outcomeMark,
  type KeptCopyAnswer,
} from "../../lib/keptUpgrade";
import {
  HOUSEHOLD,
  keptVersionsApi,
  titleVersionRefusal,
  type TitleVersion,
} from "../../lib/keptVersions";
import { VersionLine, VersionList } from "../keep/VersionList";

/** In place of a version: the press for all of them. No version can have this id. */
const ALL = "*";

const BUTTON =
  "h-auto max-w-full whitespace-normal py-1.5 aria-disabled:opacity-50 max-md:min-h-10";

/**
 * The versions that a kept film, episode or show is kept in, and those it could be. It knows
 * nothing of the page around it, and shows nothing for a title that nobody keeps. `otherwise`
 * is there for one that is in no version but the first, in a household with that alone.
 */
export function TitleVersions({
  titleKey,
  show = false,
  otherwise = null,
}: {
  titleKey: string;
  show?: boolean;
  otherwise?: ReactNode;
}) {
  return <Versions key={titleKey} titleKey={titleKey} show={show} otherwise={otherwise} />;
}

function Versions({
  titleKey,
  show,
  otherwise,
}: {
  titleKey: string;
  show: boolean;
  otherwise: ReactNode;
}) {
  const access = keptListAccess(useAppOptional()?.boot.admins, ""); // of Sources alone
  const read = useAsync(
    (signal) =>
      access.view
        ? keptCopyApi.read(titleKey, access.manage && !show, signal)
        : Promise.resolve(undefined),
    [titleKey, show, access.view, access.manage],
  );
  const [busy, setBusy] = useState("");
  const lock = useRef(false);
  const [refused, setRefused] = useState<{ id: string; error: unknown } | null>(null);
  /** The way back ("") or a version that would go for good, before it is done. */
  const [asking, setAsking] = useState<string | null>(null);
  /** By the version, the newest end in the history from before a search that was begun here. */
  const [since, setSince] = useState<Record<string, string>>({});
  /** The same from a search for all of them, until it shows which it was begun for. */
  const [pressed, setPressed] = useState<Record<string, string> | null>(null);
  const [polls, setPolls] = useState(0);
  const keep = read.data?.keeps[0];
  const is = read.data?.versions;
  const working = keep?.titles.some((row) => row.working || row.upgrade?.searching);
  useInterval(
    () => {
      setPolls((n) => n + 1);
      read.reloadIfIdle();
    },
    working && !show ? (polls >= 12 || read.error ? 60_000 : 5000) : null,
  );
  useEffect(() => {
    if (!pressed || busy) return; // not read since
    const began = Object.entries(pressed).filter(
      ([id, mark]) =>
        outcomeMark(historyOf(read.data, id)) !== mark ||
        read.data?.keeps[0]?.titles.some(
          (row) => (row.version ?? HOUSEHOLD) === id && (row.working || row.upgrade?.searching),
        ),
    );
    setPressed(null);
    setSince((was) => ({ ...was, ...Object.fromEntries(began) }));
  }, [pressed, busy, read.data]);
  if (!keep || read.data === undefined) return null;
  if (!is) return <>{otherwise}</>;

  /** One request, and then the title as it is now, whatever came of it. */
  const send = async (id: string, request: () => Promise<unknown>) => {
    if (lock.current) return;
    lock.current = true;
    setBusy(id || HOUSEHOLD);
    setRefused(null);
    setAsking(null);
    setPolls(0);
    try {
      await request();
    } catch (error) {
      setRefused({ id, error });
    }
    await read.reload();
    lock.current = false;
    setBusy("");
  };
  const kept = is.all.filter((v) => v.kept).map(({ id }) => id);
  const nameOf = (v: TitleVersion) => v.name || (v.id === HOUSEHOLD ? t("At home") : v.profile);
  const asHousehold = () => void send("", () => keptVersionsApi.asHousehold(titleKey, kept));
  const choose = (id: string, on: boolean) =>
    void send(id, () =>
      keptVersionsApi.choose(
        titleKey,
        is.all.map((v) => v.id).filter((one) => (one === id ? on : kept.includes(one))),
        kept,
      ),
    );
  const rows = is.all.map((v) => {
    const row = keep.titles.find((r) => (r.version ?? HOUSEHOLD) === v.id);
    return {
      v,
      row,
      about: row && v.kept ? copyLines(row, v, keep, read.data, since[v.id]) : null,
    };
  });
  /** One search is for all of them, where more than one could be looked for. */
  const together =
    access.manage &&
    !show &&
    kept.length > 1 &&
    rows.some(({ about }) => about?.search || about?.looking);
  const allLooking = !rows.some(({ about }) => about?.search && !about.busy);
  const searchAll = () => {
    if (busy || allLooking) return;
    const marks = Object.fromEntries(
      rows
        // For a better copy, and not one that was looked for already.
        .filter(({ about, row }) => row?.state === "ready" && about && !about.busy)
        .map(({ v }) => [v.id, outcomeMark(historyOf(read.data, v.id))]),
    );
    void send(ALL, async () => {
      await keptCopyApi.search(titleKey);
      setPressed(marks);
    });
  };
  /** That of a version whose profile replaces no copy, for a refusal that is about that. */
  const offProfile =
    rows.find(({ v, row }) => v.kept && row?.upgrade?.state === "off")?.v.profile || keep.profile;
  const goes = is.all.filter((v) => is.goes.includes(v.id)).map(nameOf);
  const answers = (yes: () => void) => (
    <div className="flex flex-wrap gap-2">
      <Button size="sm" className={BUTTON} onClick={yes}>
        {t("Yes")}
      </Button>
      <Button variant="outline" size="sm" className={BUTTON} onClick={() => setAsking(null)}>
        {t("Cancel")}
      </Button>
    </div>
  );
  const state = is.byShow
    ? t("Goes with its show")
    : is.chosen
      ? t("Chosen for this title")
      : is.goes.length
        ? ""
        : t("As the household has it");
  return (
    <section
      aria-label={t("Kept versions")}
      className="w-full rounded-lg border border-border bg-elevated/50"
    >
      <h3 className="m-0 px-4 pt-3 sm:px-5">{t("Kept versions")}</h3>
      {together ? (
        <div className="space-y-2 px-4 pt-3 sm:px-5">
          <Button
            size="sm"
            className={BUTTON}
            // Not disabled: the focus would go.
            aria-disabled={!!busy || allLooking}
            onClick={searchAll}
          >
            <Search size={14} aria-hidden />
            {t("Search for all versions")}
          </Button>
          <p className="break-words text-sm text-fg-muted">
            {t("Looks for the copies that are missing and for better ones, with one search.")}
          </p>
          {refused?.id === ALL ? (
            <p role="alert" className="break-words text-sm text-fg">
              {titleVersionRefusal(refused.error, offProfile)}
            </p>
          ) : null}
        </div>
      ) : null}
      <VersionList label={t("Kept versions")}>
        {rows.map(({ v, row, about }) => {
          const refusal =
            refused?.id === v.id
              ? titleVersionRefusal(refused.error, v.profile || keep.profile)
              : null;
          return (
            <VersionLine
              key={v.id}
              name={nameOf(v)}
              lines={[
                [v.profile || keep.profile, standing(v, row?.status, show)]
                  .filter(Boolean)
                  .join(" · "),
                ...(about?.lines ?? []),
              ]}
              actions={
                access.manage && !is.byShow ? (
                  <Switch
                    aria-label={nameOf(v)}
                    checked={v.kept}
                    // Not disabled: the focus would go.
                    aria-disabled={!!busy}
                    onChange={(e) => {
                      const on = e.currentTarget.checked;
                      if (busy) return;
                      if (v.final && !on) setAsking(v.id);
                      else choose(v.id, on);
                    }}
                  />
                ) : null
              }
            >
              {refusal ? (
                <p role="alert" className="break-words text-sm text-fg">
                  {refusal}
                </p>
              ) : null}
              {asking === v.id ? (
                <>
                  <p role="status" className="break-words text-sm text-fg">
                    {t(
                      "New titles do not get this version, so it cannot be switched on again here. The copy stays on your accounts.",
                    )}
                  </p>
                  {answers(() => choose(v.id, false))}
                </>
              ) : null}
              {access.manage && about && (about.search || about.looking || about.clearPick) ? (
                <div className="flex flex-wrap gap-2">
                  {about.search || about.looking ? (
                    <Button
                      variant="outline"
                      size="sm"
                      className={BUTTON}
                      // Not disabled: the focus would go.
                      aria-disabled={!!busy || about.busy}
                      onClick={() => {
                        if (about.busy) return;
                        const mark = outcomeMark(historyOf(read.data, v.id));
                        void send(v.id, async () => {
                          await keptCopyApi.search(titleKey, v.id);
                          if (row?.state === "ready") setSince((was) => ({ ...was, [v.id]: mark }));
                        });
                      }}
                    >
                      {about.busy ? (
                        <span aria-hidden>
                          <Spinner size={14} />
                        </span>
                      ) : (
                        <Search size={14} aria-hidden />
                      )}
                      {row?.state !== "ready"
                        ? t("Search")
                        : about.busy
                          ? t("Looking for a better copy…")
                          : t("Look for a better copy")}
                    </Button>
                  ) : null}
                  {about.clearPick ? (
                    <Button
                      variant="outline"
                      size="sm"
                      className={BUTTON}
                      aria-disabled={!!busy}
                      onClick={() => void send(v.id, () => keptCopyApi.clearPick(titleKey, v.id))}
                    >
                      {t("Let Ether choose again")}
                    </Button>
                  ) : null}
                </div>
              ) : null}
            </VersionLine>
          );
        })}
      </VersionList>
      <div className="space-y-3 border-t border-border px-4 py-3 text-sm text-fg-muted sm:px-5">
        {state ? <p>{state}</p> : null}
        {refused &&
        !(together && refused.id === ALL) &&
        !is.all.some(({ id }) => id === refused.id) ? ( // also of one that is gone
          <p role="alert" className="break-words text-fg">
            {titleVersionRefusal(refused.error, keep.profile)}
          </p>
        ) : null}
        {asking === "" ? (
          <>
            <p className="break-words text-fg">
              {tn(
                goes.length,
                "It is not kept in this version any more then: {names}. The copies stay on your accounts.",
                "It is not kept in these versions any more then: {names}. The copies stay on your accounts.",
                { names: goes.join(", ") },
              )}
            </p>
            {answers(asHousehold)}
          </>
        ) : access.manage && !is.byShow && (is.chosen || is.goes.length) ? (
          <Button
            variant="outline"
            size="sm"
            className={BUTTON}
            aria-disabled={!!busy}
            onClick={() => {
              if (busy) return;
              if (is.goes.length) setAsking("");
              else asHousehold();
            }}
          >
            {t("As the household has it")}
          </Button>
        ) : null}
      </div>
    </section>
  );
}

/** Where a title is with one version. */
function standing(v: TitleVersion, status: string | undefined, show: boolean): string {
  if (!v.kept) return t("Not kept in it");
  if (!show) return status ? keptWord(status) : "";
  return v.wanted === undefined
    ? ""
    : tn(v.wanted, "{held} of {count} episode", "{held} of {count} episodes", {
        held: v.held ?? 0,
      });
}

type Row = KeptCopyAnswer["keeps"][number]["titles"][number];

const historyOf = (answer: KeptCopyAnswer | undefined, id: string) =>
  answer?.history?.filter((e) => (e.version ?? HOUSEHOLD) === id);

/** What there is to say of the copy in one version, and what a person can do about it. */
function copyLines(
  row: Row,
  v: TitleVersion,
  keep: KeptCopyAnswer["keeps"][number],
  answer: KeptCopyAnswer | undefined,
  since: string | undefined,
) {
  const looking = !!row.working || !!row.upgrade?.searching;
  const busy = looking && !row.follows; // else a search takes the place of what waits
  const block = copyBlock(keep, row);
  const unchecked = copyUnchecked(row);
  if (row.state !== "ready" || !row.upgrade)
    return {
      lines: [
        unchecked,
        block?.clearPick ? block.text : "",
        row.noSources ? t("With this profile nobody is left to ask for this version.") : "",
      ].filter(Boolean),
      looking,
      busy,
      search:
        !block &&
        !unchecked &&
        row.status !== "ready" &&
        (row.status !== "downloading" || !!row.follows),
      clearPick: block?.clearPick,
    };
  const words = block
    ? { ...block, search: false }
    : copyStanding(row.upgrade, v.profile || keep.profile);
  const outcome = looking ? null : copyOutcome(historyOf(answer, v.id), since ?? null);
  return {
    lines: [
      row.release && !row.release.nameHidden ? row.release.name : "",
      words.text,
      outcome ?? "",
    ].filter(Boolean),
    looking,
    busy,
    search: words.search,
    clearPick: block?.clearPick,
  };
}
