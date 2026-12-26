import { Spinner } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { t, tn } from "../../i18n";
import { formatNumber } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  keptListsApi,
  type KeptListChoice,
  type KeptListPreview as Preview,
} from "../../lib/keptLists";
import { Disclosure } from "../Disclosure";
import { ListError } from "./ListError";
import { alsoIn } from "../../lib/keptVersions";

const TYPING_MS = 300;

/**
 * What was shown: a choice, the revision of the list beside which it was made, and what it
 * would begin. What is switched on is taken from here and from nowhere else.
 */
export interface PreviewedChoice {
  choice: KeptListChoice;
  revision?: number;
  preview: Preview;
}

/**
 * Previews a choice, or nothing while there is none that can be. `beside` is what the preview
 * is made beside: with another one, or another choice, `current` is gone at once and comes
 * back with a new preview.
 */
export function useListPreview(
  source: string,
  ask: { choice: KeptListChoice; revision?: number; beside: string } | null,
  typing: boolean,
) {
  const key = ask ? JSON.stringify([source, ask.choice, ask.revision, ask.beside]) : "";
  const [settled, setSettled] = useState(key);
  useEffect(() => {
    if (!typing) {
      setSettled(key);
      return;
    }
    const timer = window.setTimeout(() => setSettled(key), TYPING_MS);
    return () => window.clearTimeout(timer);
  }, [key, typing]);
  const now = settled === key ? ask : null;
  const state = useAsync<PreviewedChoice | undefined>(
    async (signal) => {
      if (!now) return undefined;
      const { choice, revision } = now;
      return { choice, revision, preview: await keptListsApi.preview(source, choice, signal) };
    },
    [],
    now ? key : "",
  );
  const done = !!now && !state.loading;
  return {
    current: done && !state.error ? state.data : undefined,
    error: done ? state.error : null,
  };
}

/** What the choice would begin. */
export function KeepListPreview({
  state,
  only,
  neverRead,
  onRetry,
}: {
  state: ReturnType<typeof useListPreview>;
  /** The names of the versions that a choice names, empty for those of the household. */
  only: (choice: KeptListChoice) => string;
  /** Some of the list was never read: its numbers are of what is known by now. */
  neverRead: boolean;
  onRetry: () => void;
}) {
  return (
    <div aria-live="polite" aria-busy={!state.current && !state.error} className="min-h-24">
      {state.error ? (
        <ListError error={state.error} onRetry={onRetry} />
      ) : state.current ? (
        <Begins of={state.current} only={only(state.current.choice)} neverRead={neverRead} />
      ) : (
        <Spinner size={18} label={t("Loading preview")} />
      )}
    </div>
  );
}

function Begins({
  of,
  only,
  neverRead,
}: {
  of: PreviewedChoice;
  only: string;
  neverRead: boolean;
}) {
  const {
    choice,
    preview: { titles, counts, stopped, films, shows, versions, without },
  } = of;
  const kept = films.kept + shows.kept;
  const kinds = [
    films.counts ? tn(films.counts, "{count} movie", "{count} movies") : "",
    shows.counts ? tn(shows.counts, "{count} show", "{count} shows") : "",
  ].filter(Boolean);
  const lines = [
    only ? t("Kept only in these versions: {names}", { names: only }) : "",
    versions?.length
      ? t("Kept in other versions too: {names}", {
          names: alsoIn(versions, films.counts > 0 && shows.counts > 0),
        })
      : "",
    kept ? tn(kept, "{count} already kept", "{count} already kept") : "",
    without
      ? t("Already kept, but not in all of these versions: {count}. They stay as they are.", {
          count: formatNumber(without),
        })
      : "",
    stopped
      ? tn(stopped, "{count} stopped by hand stays so", "{count} stopped by hand stay so")
      : "",
    shows.seasons
      ? tn(shows.seasons, "{count} season to look for", "{count} seasons to look for")
      : "",
  ].filter(Boolean);
  const details = [
    films.waiting
      ? tn(
          films.waiting,
          "{count} movie not out yet or only in cinemas",
          "{count} movies not out yet or only in cinemas",
        )
      : "",
    shows.episodes
      ? tn(shows.episodes, "{count} episode to look for", "{count} episodes to look for")
      : "",
    shows.upcoming
      ? tn(shows.upcoming, "{count} episode still to come", "{count} episodes still to come")
      : "",
    shows.episodesUnknown
      ? tn(shows.episodesUnknown, "{count} episode not known yet", "{count} episodes not known yet")
      : "",
    shows.unknown
      ? tn(
          shows.unknown,
          "{count} show whose episodes are not known yet",
          "{count} shows whose episodes are not known yet",
        )
      : "",
    shows.uncounted
      ? tn(
          shows.uncounted,
          "{count} more show, not looked at here",
          "{count} more shows, not looked at here",
        )
      : "",
  ].filter(Boolean);
  return (
    <section aria-label={t("Preview")} className="space-y-3">
      <div>
        <p className="text-base font-semibold text-fg">
          {!titles
            ? t("No titles yet")
            : choice.now
              ? t("Nothing to keep now")
              : choice.first
                ? tn(titles, "{first} of {count} title", "{first} of {count} titles", {
                    first: formatNumber(counts),
                  })
                : tn(titles, "{count} title", "{count} titles")}
        </p>
        {kinds.length ? <p className="mt-0.5 text-fg-muted">{kinds.join(" · ")}</p> : null}
      </div>
      {neverRead ? (
        <p className="text-fg">
          {t("Not all of this list has been read yet. The rest is kept too.")}
        </p>
      ) : null}
      {choice.now || choice.first ? null : (
        <p className="text-fg-muted">{t("Titles added to the list later are kept too.")}</p>
      )}
      {lines.length ? (
        <ul className="space-y-1 text-fg">
          {lines.map((line) => (
            <li key={line} className="break-words">
              {line}
            </li>
          ))}
        </ul>
      ) : null}
      {details.length ? (
        <Disclosure label={t("Details")}>
          <ul className="space-y-1 text-fg">
            {details.map((line) => (
              <li key={line}>{line}</li>
            ))}
          </ul>
        </Disclosure>
      ) : null}
    </section>
  );
}
