import { Button, Spinner } from "@braedonsaunders/appkit-ui";
import { Bookmark, ChevronRight } from "lucide-react";
import { useState } from "react";
import { useAppOptional } from "../../app-context";
import { t, tn } from "../../i18n";
import { useAsync, useInterval } from "../../lib/hooks";
import {
  keepIsHidden,
  keptListAccess,
  keptListLine,
  keptListName,
  keptListsApi,
  offListLine,
  troubleLine,
  versionsGoneLine,
  type KeptList,
} from "../../lib/keptLists";
import { Drawer } from "../Drawer";
import { KeepListDrawer } from "./KeepListDrawer";
import { ListError } from "./ListError";
import { useKeptList } from "./useKeptList";

const POLL_MS = 30_000;

const asks = ({ titles }: KeptList) => !!titles.asking;

/**
 * Every list that is kept, behind one button: the ones that ask first. It knows nothing of
 * the page around it, and shows nothing while there is no list.
 */
export function KeptLists() {
  const { view } = keptListAccess(useAppOptional()?.boot.admins, "");
  const state = useAsync(
    (signal) => (view ? keptListsApi.all(signal) : Promise.resolve(undefined)),
    [view],
  );
  const [open, setOpen] = useState(false);
  const [source, setSource] = useState<string | null>(null);
  const hidden = !view || keepIsHidden(state.error);
  useInterval(state.reloadIfIdle, hidden || source ? null : POLL_MS);
  const lists = state.data?.lists ?? [];
  const asking = lists.filter((list) => list.on && asks(list));
  const on = lists.filter((list) => list.on && !asks(list));
  const off = lists.filter((list) => !list.on && offListLine(list));
  const some = asking.length + on.length + off.length > 0;
  // Once it was read that there is none, a read that fails is no reason to offer it.
  if (!open && (hidden || (!some && (state.data || !state.error)))) return null;
  const close = () => {
    setSource(null);
    void state.reload();
  };
  const count = asking.length + on.length;
  return (
    <div>
      <Button
        variant="outline"
        size="sm"
        className="max-md:min-h-10"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => {
          setOpen(true);
          state.reloadIfIdle();
        }}
      >
        <Bookmark size={14} aria-hidden />
        {asking.length
          ? tn(asking.length, "{count} list asks", "{count} lists ask")
          : count
            ? t("Kept lists ({count})", { count })
            : t("Kept lists")}
      </Button>
      {open ? (
        <Drawer
          open
          title={t("Kept lists")}
          onClose={() => {
            setOpen(false);
            if (source) close();
          }}
        >
          <div className="space-y-5 text-sm">
            {!view ? (
              <p className="text-fg">{t("Your permissions do not allow this.")}</p>
            ) : state.error ? (
              <ListError error={state.error} onRetry={() => void state.reload()} />
            ) : !state.data ? (
              <Spinner size={18} label={t("Loading")} />
            ) : !some ? (
              <p className="text-fg-muted">{t("No lists are kept")}</p>
            ) : null}
            {hidden ? null : <Rows lists={[...asking, ...on]} onOpen={setSource} />}
            {off.length && !hidden ? (
              <section aria-label={t("Off")} className="space-y-1">
                <h3 className="font-medium text-fg">{t("Off")}</h3>
                <Rows lists={off} onOpen={setSource} />
              </section>
            ) : null}
          </div>
          {source ? <OpenedList key={source} source={source} onClose={close} /> : null}
        </Drawer>
      ) : null}
    </div>
  );
}

function OpenedList({ source, onClose }: { source: string; onClose: () => void }) {
  return <KeepListDrawer view={useKeptList(source)} onClose={onClose} />;
}

function Rows({ lists, onOpen }: { lists: KeptList[]; onOpen: (source: string) => void }) {
  if (!lists.length) return null;
  return (
    <ul className="divide-y divide-border">
      {lists.map((list) => {
        const trouble = list.on ? [troubleLine(list), versionsGoneLine(list)].filter(Boolean) : [];
        return (
          <li key={list.id}>
            <button
              type="button"
              aria-haspopup="dialog"
              className="flex min-h-10 w-full items-center gap-3 rounded-md py-3 text-left hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
              onClick={() => onOpen(list.source)}
            >
              <span className="min-w-0 flex-1">
                <span className="block break-words font-medium text-fg">{keptListName(list)}</span>
                <span className="mt-0.5 block break-words text-xs text-fg-muted">
                  {list.on ? keptListLine(list) : offListLine(list)}
                </span>
                {trouble.map((line) => (
                  <span key={line} className="mt-0.5 block break-words text-xs text-fg-muted">
                    {line}
                  </span>
                ))}
              </span>
              <ChevronRight size={14} aria-hidden className="shrink-0 text-fg-subtle" />
            </button>
          </li>
        );
      })}
    </ul>
  );
}
