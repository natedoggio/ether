import { useCallback, useEffect, useState } from "react";
import { useAppOptional } from "../../../app-context";
import { useAsync, useInterval } from "../../../lib/hooks";
import { keepIsHidden, keptListAccess } from "../../../lib/keptLists";
import { keptTitle, refusedCopy } from "../../../lib/keptTitle";

/** The server compares what is kept with a changed block a moment after the change. */
const AFTER_A_CHANGE = [0, 2_000, 6_000, 15_000];

/**
 * The kept copy of a title that a person blocked, for whoever may see kept titles. `again`
 * reads it anew, after whatever can change that here. What happens elsewhere is seen when the
 * window gets the focus, and every 30 seconds while a copy is blocked.
 */
export function useRefusedCopy(key: string) {
  const asked = keptListAccess(useAppOptional()?.boot.admins, "").view ? key : undefined;
  const { data, error, reload, reloadIfIdle } = useAsync(
    async (signal) => (asked ? keptTitle(asked, signal) : undefined),
    [],
    asked ?? "",
  );
  const row = keepIsHidden(error) ? undefined : refusedCopy(data);
  const kept = !!data?.enabled && !keepIsHidden(error);
  const [turn, setTurn] = useState(0);
  const again = useCallback(() => setTurn((n) => n + 1), []);
  useEffect(() => {
    if (!turn || !kept) return;
    const timers = AFTER_A_CHANGE.map((ms) => setTimeout(() => void reload(), ms));
    return () => timers.forEach(clearTimeout);
    // A title that is let go meanwhile is not asked for again.
  }, [turn, kept, reload]);
  useEffect(() => {
    if (!kept) return;
    window.addEventListener("focus", reloadIfIdle);
    return () => window.removeEventListener("focus", reloadIfIdle);
  }, [kept, reloadIfIdle]);
  useInterval(reloadIfIdle, row ? 30_000 : null);
  return { row, again };
}
