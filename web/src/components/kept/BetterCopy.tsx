import { Button, Spinner } from "@braedonsaunders/appkit-ui";
import { Search } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { t } from "../../i18n";
import { useAsync, useInterval } from "../../lib/hooks";
import { ApiError } from "../../lib/api";
import { keepIsHidden, keptListAccess } from "../../lib/keptLists";
import {
  copyBlock,
  copyOutcome,
  copyRefusal,
  copyStanding,
  copyUnchecked,
  keptCopyApi,
  outcomeMark,
} from "../../lib/keptUpgrade";
import { TitleVersions } from "./TitleVersions";

const BOX = "w-full space-y-2.5 rounded-lg border border-border bg-elevated/50 p-3.5";

/**
 * The copy of a kept film or episode, and the button that looks for a better one. It knows
 * nothing of the page around it, and shows nothing for a title without a copy. A household that
 * keeps titles in several versions sees these in its place.
 */
export function BetterCopy({ titleKey }: { titleKey: string }) {
  const several = useAppOptional()?.boot.keepVersions;
  // The settings can have lost the version that a title is kept in: its own answer says so.
  const [lost, setLost] = useState("");
  const copy = <Copy key={titleKey} titleKey={titleKey} onVersions={setLost} />;
  return several || lost === titleKey ? (
    <TitleVersions titleKey={titleKey} otherwise={copy} />
  ) : (
    copy
  );
}

function Copy({
  titleKey,
  onVersions,
}: {
  titleKey: string;
  /** The title is kept in several versions. */
  onVersions: (titleKey: string) => void;
}) {
  const access = keptListAccess(useAppOptional()?.boot.admins, ""); // of Sources alone
  const read = useAsync(
    (signal) =>
      access.view ? keptCopyApi.read(titleKey, access.manage, signal) : Promise.resolve(undefined),
    [titleKey, access.view, access.manage],
  );
  /** The newest end in the history from before the search that was seen here. */
  const [since, setSince] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const lock = useRef(false);
  const [refused, setRefused] = useState<unknown>(null);
  const inSeveral = !!read.data?.versions;
  useEffect(() => {
    if (inSeveral) onVersions(titleKey);
  }, [inSeveral, onVersions, titleKey]);
  const keep = read.data?.keeps[0];
  const title = keep?.titles[0];
  const history = read.data?.history;
  const searching = !!title?.upgrade?.searching;
  // Once a search is under way, whoever began it, a refusal from before it says nothing more.
  useEffect(() => {
    if (!searching) return;
    setRefused(null);
    setSince((was) => was ?? outcomeMark(history));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [searching]);
  // Most searches are over in a minute; one that waits can take a day.
  const [polls, setPolls] = useState(0);
  const gone = keepIsHidden(read.error);
  const signedOut = read.error instanceof ApiError && read.error.status === 401;
  // Begun here, and not read since: it goes on until a read says otherwise.
  const unread = since !== null && !!read.error;
  const looking = searching || unread;
  const every = polls >= 12 || (read.error && polls) ? 60_000 : 5000;
  useInterval(
    () => {
      setPolls((n) => n + 1);
      read.reloadIfIdle();
    },
    looking && !gone && !signedOut ? every : null,
  );
  // Let go of meanwhile. A refusal that says so stays.
  if (gone && !refused) return null;
  if (!keep || !title) return null;
  const name = title.release && !title.release.nameHidden && (
    <p className="break-words text-sm text-fg [overflow-wrap:anywhere]">{title.release.name}</p>
  );
  const unchecked = copyUnchecked(title);
  if (unchecked)
    return (
      <section aria-label={t("Kept copy")} className={BOX}>
        <h3 className="m-0">{t("Kept copy")}</h3>
        {name}
        <p className="break-words text-sm text-fg-muted">{unchecked}</p>
      </section>
    );
  if (title.state !== "ready" || !title.upgrade) return null;

  /** One request, and then the title as it is now, whatever came of it. */
  const send = async (request: () => Promise<unknown>, search: boolean) => {
    if (lock.current) return;
    lock.current = true;
    const mark = search ? outcomeMark(history) : null;
    setBusy(true);
    setRefused(null);
    setSince(null);
    setPolls(0);
    try {
      await request();
      setSince(mark);
    } catch (error) {
      setRefused(error);
    }
    await read.reload();
    lock.current = false;
    setBusy(false);
  };
  const block = copyBlock(keep, title);
  const standing = block ? { ...block, search: false } : copyStanding(title.upgrade, keep.profile);
  const refusal = refused && !looking ? copyRefusal(refused, keep.profile, !!title.pick) : null;
  const outcome = refusal || looking || busy ? null : copyOutcome(history, since);
  const clearPick = block?.clearPick || refusal?.clearPick;
  // With a title that is not kept any more nothing can be done.
  const manage = access.manage && !gone;
  return (
    <section aria-label={t("Kept copy")} className={BOX}>
      <h3 className="m-0">{t("Kept copy")}</h3>
      {name}
      {gone ? null : <p className="break-words text-sm text-fg-muted">{standing.text}</p>}
      {/* Always there, also empty: what comes into it later is read out. */}
      <div role="status" className="space-y-2.5 text-sm text-fg-muted empty:!my-0">
        {looking ? (
          <>
            <p className="text-fg">{t("Looking for a better copy…")}</p>
            <p>{t("The title keeps its copy until a better one is there.")}</p>
          </>
        ) : refusal && (gone || refusal.text !== standing.text) ? (
          <p className="break-words text-fg">{refusal.text}</p>
        ) : outcome ? (
          <p>{outcome}</p>
        ) : null}
      </div>
      <div className="flex flex-wrap items-center gap-2 empty:hidden">
        {manage && (standing.search || looking) ? (
          <Button
            variant="outline"
            size="sm"
            className="h-auto max-w-full whitespace-normal py-1.5 aria-disabled:opacity-50 max-md:min-h-10"
            // Not disabled: the focus would go.
            aria-disabled={busy || looking}
            onClick={() => {
              if (!looking) void send(() => keptCopyApi.search(titleKey), true);
            }}
          >
            {looking ? (
              <span aria-hidden>
                <Spinner size={14} />
              </span>
            ) : (
              <Search size={14} aria-hidden />
            )}
            {looking ? t("Looking for a better copy…") : t("Look for a better copy")}
          </Button>
        ) : null}
        {manage && clearPick ? (
          <Button
            variant="outline"
            size="sm"
            className="h-auto max-w-full whitespace-normal py-1.5 aria-disabled:opacity-50 max-md:min-h-10"
            aria-disabled={busy}
            onClick={() => void send(() => keptCopyApi.clearPick(titleKey), false)}
          >
            {t("Let Ether choose again")}
          </Button>
        ) : null}
        {standing.profile || refusal?.profile ? (
          <Link
            to="/releases/profiles"
            className="inline-flex items-center text-sm text-primary underline max-md:min-h-10"
          >
            {t("Open quality profiles")}
          </Link>
        ) : null}
      </div>
    </section>
  );
}
