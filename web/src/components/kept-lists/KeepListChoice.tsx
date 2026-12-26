import { Input, Switch } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, type ReactNode } from "react";
import { t } from "../../i18n";
import {
  KEEP_EVERYTHING,
  sameChoice,
  versionName,
  type KeptListChoice,
  type KeptListShows,
  type KeptListVersion,
} from "../../lib/keptLists";
import { HOUSEHOLD } from "../../lib/keptVersions";
import { Disclosure } from "../Disclosure";

/** A collection has no more titles, and the server takes no higher number. */
const MAX_FIRST = 5000;

/** A choice as it is being made: its number may still be none that can be sent. */
export interface ChoiceDraft {
  scope: "all" | "first" | "now";
  number: string;
  shows: KeptListShows;
  /** The versions it names, null for those of the household. */
  versions: string[] | null;
  /** The number is being typed. */
  typing?: boolean;
}

export const draftOf = ({ first, now, shows, versions }: KeptListChoice): ChoiceDraft => ({
  scope: now ? "now" : first ? "first" : "all",
  number: String(first || 25),
  shows,
  versions: versions?.length ? versions : null,
});

/** The number of a draft's first titles, or null while it cannot be sent. */
function firstOf({ scope, number }: ChoiceDraft): number | null {
  if (scope !== "first") return 0;
  const first = /^\d+$/.test(number.trim()) ? Number(number) : 0;
  return first >= 1 && first <= MAX_FIRST ? first : null;
}

/** The choice that a draft is, or null while its number or its versions cannot be sent. */
export function choiceOfDraft(draft: ChoiceDraft): KeptListChoice | null {
  const { scope, shows, versions } = draft;
  const first = firstOf(draft);
  if (first === null || versions?.length === 0) return null;
  return { first, now: scope === "now", shows, ...(versions ? { versions } : {}) };
}

/** How much of a show is kept. With all seasons, later episodes are kept as well. */
export function showsLabel({ seasons, future }: KeptListShows): string {
  if (seasons === "all") return t("All seasons");
  return future ? t("New episodes only") : t("No episodes of shows");
}

/** What of a list is kept, closed while it is everything. */
export function KeepListChoice({
  draft,
  saved,
  versions,
  names,
  neverRead,
  disabled,
  focus,
  onChange,
}: {
  draft: ChoiceDraft;
  /** The choice the list has now. */
  saved: KeptListChoice;
  /** The versions it can name; with one alone there is nothing to choose, unless it `names` some. */
  versions: KeptListVersion[];
  /** The list names versions, also ones that are gone: the way back is there. */
  names: boolean;
  /** Some of the list was never read: nobody can tell its first titles or what is new. */
  neverRead: boolean;
  disabled: boolean;
  /** Opens it and goes there: whoever pressed "Change" came for this. */
  focus: boolean;
  onChange: (draft: ChoiceDraft) => void;
}) {
  const id = useId();
  const scopes = useRef<HTMLFieldSetElement>(null);
  const began = useRef(focus);
  useEffect(() => {
    if (began.current) scopes.current?.querySelector<HTMLInputElement>("input:checked")?.focus();
  }, []);
  const { scope, number, shows } = draft;
  const valid = firstOf(draft) !== null;
  const change = (part: Partial<ChoiceDraft>) => onChange({ ...draft, typing: false, ...part });
  const amounts: Pick<KeptListShows, "seasons" | "future">[] = [
    { seasons: "all", future: saved.shows.seasons === "all" ? saved.shows.future : true },
    { seasons: "none", future: true },
    // It can only be set elsewhere, and stays as it is while something else is changed.
    ...(saved.shows.seasons === "none" && !saved.shows.future
      ? [{ seasons: "none" as const, future: false }]
      : []),
  ];
  return (
    <Disclosure
      label={t("Choose")}
      defaultOpen={focus || !sameChoice(choiceOfDraft(draft), KEEP_EVERYTHING)}
    >
      <fieldset ref={scopes} disabled={disabled} className="space-y-1">
        <legend className="mb-1 font-medium text-fg">{t("Titles")}</legend>
        <Option
          name={`${id}-scope`}
          checked={scope === "all"}
          onSelect={() => change({ scope: "all" })}
        >
          {t("Everything")}
        </Option>
        <Option
          name={`${id}-scope`}
          checked={scope === "first"}
          disabled={neverRead && scope !== "first"}
          describedBy={neverRead ? `${id}-never-read` : undefined}
          onSelect={() => change({ scope: "first" })}
        >
          {t("Only the first titles")}
        </Option>
        {scope === "first" ? (
          <div className="pb-2 pl-7">
            <Input
              type="text"
              inputMode="numeric"
              aria-label={t("How many titles")}
              aria-invalid={!valid}
              aria-describedby={valid ? undefined : `${id}-number`}
              className="w-28 tabular-nums max-md:min-h-10"
              value={number}
              onChange={(e) => change({ number: e.currentTarget.value, typing: true })}
            />
            {valid ? null : (
              <p id={`${id}-number`} role="alert" className="mt-1 text-xs text-danger">
                {t("Enter a number from 1 to {max}.", { max: MAX_FIRST })}
              </p>
            )}
          </div>
        ) : null}
        <Option
          name={`${id}-scope`}
          checked={scope === "now"}
          disabled={neverRead && scope !== "now"}
          describedBy={neverRead ? `${id}-never-read` : undefined}
          onSelect={() => change({ scope: "now" })}
        >
          {saved.releases
            ? t("Only movies that come out from now on")
            : t("Only what is added from now on")}
        </Option>
        {neverRead ? (
          <p id={`${id}-never-read`} className="pl-7 text-xs text-fg-muted">
            {t("One of its lists or accounts was never read completely.")}
          </p>
        ) : null}
      </fieldset>
      <fieldset disabled={disabled} className="space-y-1">
        <legend className="mb-1 font-medium text-fg">{t("Shows not kept yet")}</legend>
        {amounts.map((amount) => (
          <Option
            key={`${amount.seasons} ${amount.future}`}
            name={`${id}-shows`}
            checked={
              shows.seasons === amount.seasons &&
              (amount.seasons === "all" || shows.future === amount.future)
            }
            onSelect={() => change({ shows: { ...shows, ...amount } })}
          >
            {showsLabel({ ...shows, ...amount })}
          </Option>
        ))}
        <label className="flex min-h-10 cursor-pointer items-center justify-between gap-4 text-fg">
          {t("Specials")}
          <Switch
            aria-label={t("Specials")}
            checked={shows.specials}
            disabled={disabled}
            onChange={(e) => change({ shows: { ...shows, specials: e.currentTarget.checked } })}
          />
        </label>
      </fieldset>
      {versions.length > 1 || names ? (
        <Versions
          named={draft.versions}
          all={versions}
          disabled={disabled}
          on={focus}
          onChange={(versions) => change({ versions })}
        />
      ) : null}
    </Disclosure>
  );
}

/** In which versions the titles are kept that the list brings. */
function Versions({
  named,
  all,
  disabled,
  on,
  onChange,
}: {
  named: string[] | null;
  all: KeptListVersion[];
  disabled: boolean;
  /** The list is on: what is chosen counts from now on. */
  on: boolean;
  onChange: (named: string[] | null) => void;
}) {
  const id = useId();
  return (
    <fieldset disabled={disabled} aria-describedby={`${id}-counts`} className="space-y-1">
      <legend className="mb-1 font-medium text-fg">{t("Versions of titles not kept yet")}</legend>
      <Option name={`${id}-versions`} checked={!named} onSelect={() => onChange(null)}>
        {t("As the household keeps new titles")}
      </Option>
      <Option
        name={`${id}-versions`}
        checked={!!named}
        onSelect={() => onChange(named ?? [HOUSEHOLD])}
      >
        {t("Only in these versions")}
      </Option>
      {named ? (
        <div className="pb-2 pl-7">
          {all.map((version) => (
            <label
              key={version.id}
              className="flex min-h-10 cursor-pointer items-center gap-3 text-fg"
            >
              <input
                type="checkbox"
                checked={named.includes(version.id)}
                onChange={(e) => {
                  const checked = e.currentTarget.checked;
                  onChange(
                    all
                      .map((one) => one.id)
                      .filter((one) => (one === version.id ? checked : named.includes(one))),
                  );
                }}
                className="size-4 shrink-0 accent-primary"
              />
              <span className="min-w-0 break-words">{versionName(version)}</span>
            </label>
          ))}
          {named.length ? null : (
            <p role="alert" className="mt-1 text-xs text-danger">
              {t("Choose at least one version.")}
            </p>
          )}
        </div>
      ) : null}
      <p id={`${id}-counts`} className="text-xs text-fg-muted">
        {on
          ? t(
              "This is for titles that Keep takes from now on. What is kept already stays in its versions, and nothing is searched for because of this choice.",
            )
          : t("What is kept already stays in its versions.")}
      </p>
    </fieldset>
  );
}

export function Option({
  name,
  checked,
  disabled,
  describedBy,
  onSelect,
  children,
}: {
  name: string;
  checked: boolean;
  disabled?: boolean;
  describedBy?: string;
  onSelect: () => void;
  children: ReactNode;
}) {
  return (
    <label
      className={`flex min-h-10 items-center gap-3 ${disabled ? "text-fg-muted" : "cursor-pointer text-fg"}`}
    >
      <input
        type="radio"
        name={name}
        checked={checked}
        disabled={disabled}
        aria-describedby={describedBy}
        onChange={onSelect}
        className="size-4 shrink-0 accent-primary"
      />
      <span className="min-w-0 break-words">{children}</span>
    </label>
  );
}
