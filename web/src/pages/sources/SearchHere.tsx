import { Button, SettingsSection } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { t } from "../../i18n";
import {
  canSearch,
  keptSearchesApi,
  keptSearchWords,
  unsavedIndexer,
} from "../../lib/keptSearches";
import type { Indexer } from "../../lib/types";
import { BoolRow } from "./form";
import { SearchCount, useSearchCount } from "../../components/kept-searches/SearchCount";
import { SearchProgress } from "../../components/kept-searches/SearchProgress";
import type { KeptSearchesView } from "../../components/kept-searches/useKeptSearches";

const about = () =>
  t(
    "Looks slowly here for kept titles without a copy. Its searches use at most a quarter of the daily limit.",
  );

/** At a saved indexer: looks there for what misses its copy, once that was counted. */
export function SearchHere({
  source,
  enabled,
  searches,
}: {
  source: string;
  /** It is switched on, as it is saved. */
  enabled: boolean;
  searches: KeptSearchesView;
}) {
  const [counting, setCounting] = useState(false);
  const [starting, setStarting] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const state = useSearchCount(counting ? { source } : null);
  const list = searches.of(source);
  const runs = !!list && list.state !== "finished";
  const may = searches.manage && enabled && !runs;
  if (!searches.shown || (!list && !may)) return null;
  async function start() {
    setStarting(true);
    setError(null);
    try {
      await keptSearchesApi.start(source);
      setCounting(false);
    } catch (e) {
      setError(e);
    }
    await searches.reload();
    setStarting(false);
  }
  return (
    <SettingsSection title={t("Kept titles")} description={about()}>
      <div className="space-y-3 px-4 py-3 sm:px-5">
        {list ? (
          <SearchProgress list={list} manage={searches.manage} onStopped={searches.reload} />
        ) : null}
        {counting && may ? (
          <>
            <SearchCount state={state} />
            {error ? (
              <p role="alert" className="break-words text-sm text-danger">
                {keptSearchWords(error)}
              </p>
            ) : null}
            <div className="flex flex-wrap gap-2">
              <Button
                size="sm"
                className="max-md:min-h-10"
                disabled={starting || !state.count || !canSearch(state.count)}
                onClick={() => void start()}
              >
                {t("Start")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                className="max-md:min-h-10"
                disabled={starting}
                onClick={() => setCounting(false)}
              >
                {t("Cancel")}
              </Button>
            </div>
          </>
        ) : may ? (
          <Button
            variant="outline"
            size="sm"
            className="max-md:min-h-10"
            onClick={() => {
              setError(null);
              setCounting(true);
            }}
          >
            {t("Search missing titles here")}
          </Button>
        ) : null}
      </div>
    </SettingsSection>
  );
}

/** The same for an indexer that is not saved yet: no setting of it, saving it starts it. */
export function SearchHereBox({
  draft,
  value,
  onChange,
  onVain,
}: {
  draft: Indexer;
  value: boolean;
  onChange: (value: boolean) => void;
  /** Whether the count says that nothing would be looked for. */
  onVain: (vain: boolean) => void;
}) {
  const state = useSearchCount(value ? { indexer: unsavedIndexer(draft) } : null);
  const vain = !!state.count && !canSearch(state.count);
  useEffect(() => onVain(vain), [onVain, vain]);
  return (
    <SettingsSection title={t("Kept titles")}>
      <BoolRow
        label={t("Search missing titles here")}
        help={`${about()} ${t("It starts when the indexer is saved.")}`}
        value={value}
        onChange={onChange}
      />
      {value ? (
        <div className="px-4 py-3 sm:px-5">
          <SearchCount state={state} />
        </div>
      ) : null}
    </SettingsSection>
  );
}
