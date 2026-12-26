import { useAppOptional } from "../../app-context";
import { useAsync, useInterval } from "../../lib/hooks";
import { keepIsHidden, keptListAccess } from "../../lib/keptLists";
import { keptSearchesApi } from "../../lib/keptSearches";

const POLL_MS = 30_000;

/** The lists of searches, read again while one goes on. Nothing is asked unless `on`. */
export function useKeptSearches(on: boolean) {
  const { view, manage } = keptListAccess(useAppOptional()?.boot.admins, "");
  const asks = on && view;
  const { data, error, reload, reloadIfIdle } = useAsync(
    (signal) => (asks ? keptSearchesApi.all(signal) : Promise.resolve(undefined)),
    [asks],
  );
  const lists = asks ? (data?.searches ?? []) : [];
  useInterval(reloadIfIdle, lists.some(({ state }) => state !== "finished") ? POLL_MS : null);
  return {
    /** Keep is there for this caller, as far as is known. */
    shown: asks && !!data && !keepIsHidden(error),
    manage,
    of: (source: string) => lists.find((list) => list.source === source),
    reload,
  };
}

export type KeptSearchesView = ReturnType<typeof useKeptSearches>;
