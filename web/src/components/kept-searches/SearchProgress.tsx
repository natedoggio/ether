import { Button } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { t } from "../../i18n";
import {
  keptSearchesApi,
  keptSearchLine,
  keptSearchWhy,
  keptSearchWords,
  type KeptSearch,
} from "../../lib/keptSearches";

/** One line for a list of searches, with Stop while it goes on. */
export function SearchProgress({
  list,
  manage,
  onStopped,
}: {
  list: KeptSearch;
  manage: boolean;
  /** Reads it again. */
  onStopped: () => Promise<void>;
}) {
  const [stopping, setStopping] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const why = keptSearchWhy(list);
  async function stop() {
    setStopping(true);
    setError(null);
    try {
      await keptSearchesApi.stop(list.source);
    } catch (e) {
      setError(e);
    }
    await onStopped();
    setStopping(false);
  }
  return (
    <div className="space-y-1 text-sm">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <p className="min-w-0 break-words text-fg">{keptSearchLine(list)}</p>
        {manage && list.state !== "finished" ? (
          <Button
            variant="outline"
            size="sm"
            className="max-md:min-h-10"
            disabled={stopping}
            onClick={() => void stop()}
          >
            {t("Stop")}
          </Button>
        ) : null}
      </div>
      {why.length ? <p className="break-words text-fg-muted">{why.join(" · ")}</p> : null}
      {error ? (
        <p role="alert" className="break-words text-danger">
          {keptSearchWords(error)}
        </p>
      ) : null}
    </div>
  );
}
