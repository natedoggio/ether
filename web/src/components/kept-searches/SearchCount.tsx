import { Spinner } from "@braedonsaunders/appkit-ui";
import { t, tn } from "../../i18n";
import { useAsync, useDebouncedValue } from "../../lib/hooks";
import {
  keptSearchesApi,
  keptSearchWords,
  type KeptSearchPreview,
  type SearchedAt,
} from "../../lib/keptSearches";
import { ErrorPanel } from "../feedback";

const TYPING_MS = 300;

/** What would be looked for at an indexer; nothing is asked while `at` is null. */
export function useSearchCount(at: SearchedAt | null) {
  const key = at ? JSON.stringify(at) : "";
  const settled = useDebouncedValue(key, TYPING_MS);
  const now = settled === key ? at : null;
  const state = useAsync(
    (signal) => (now ? keptSearchesApi.preview(now, signal) : Promise.resolve(undefined)),
    [],
    now ? key : "",
  );
  const done = !!now && !state.loading;
  return {
    count: done && !state.error ? state.data : undefined,
    error: done ? state.error : null,
    reload: state.reload,
  };
}

export function SearchCount({ state }: { state: ReturnType<typeof useSearchCount> }) {
  return (
    <div aria-live="polite" aria-busy={!state.count && !state.error} className="min-h-12 text-sm">
      {state.error ? (
        <ErrorPanel
          error={new Error(keptSearchWords(state.error))}
          messageAsTitle
          onRetry={() => void state.reload()}
        />
      ) : state.count ? (
        <Count of={state.count} />
      ) : (
        <Spinner size={18} label={t("Loading preview")} />
      )}
    </div>
  );
}

function Count({ of }: { of: KeptSearchPreview }) {
  const { films, episodes, seasons, searches, notAuto, unread, passed, sources } = of;
  const elsewhere = passed.no_source ?? 0;
  const others = Object.values(passed).reduce((sum, n) => sum + n, unread - elsewhere);
  const kinds = [
    films ? tn(films, "{count} movie", "{count} movies") : "",
    seasons ? tn(seasons, "{count} season", "{count} seasons") : "",
    episodes ? tn(episodes, "{count} episode", "{count} episodes") : "",
  ].filter(Boolean);
  const [limited] = sources;
  const lines = [
    searches && limited
      ? limited.days
        ? tn(limited.days, "About {count} day", "About {count} days")
        : t("The daily limit leaves nothing for this.")
      : "",
    elsewhere ? t("Nothing for them can come from here: {count}", { count: elsewhere }) : "",
    others ? t("Left out for now: {count}", { count: others }) : "",
    notAuto
      ? t("Episodes left out, because their shows add nothing by themselves: {count}", {
          count: notAuto,
        })
      : "",
  ].filter(Boolean);
  return (
    <div className="space-y-1">
      <p className="font-medium text-fg">
        {kinds.length
          ? t("Without a copy: {titles}", { titles: kinds.join(" · ") })
          : t("No kept title is without a copy.")}
      </p>
      {lines.map((line) => (
        <p key={line} className="break-words text-fg-muted">
          {line}
        </p>
      ))}
    </div>
  );
}
