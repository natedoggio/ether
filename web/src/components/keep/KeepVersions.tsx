import { Button, Input, Select, Spinner, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { useAppOptional } from "../../app-context";
import { t } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";
import {
  HOUSEHOLD,
  addLines,
  forLine,
  furtherVersions,
  keptVersionsApi,
  onlyInIt,
  kindsLine,
  proposedProfile,
  keepIt,
  removeLines,
  sourcesOf,
  withProfile,
  type KeptVersion,
  type VersionDo,
} from "../../lib/keptVersions";
import { keepLeavesNobody, sourcesIncomplete, sourcesLine } from "../../lib/releaseSources";
import type { EtherConfig, KeepVersion } from "../../lib/types";
import { Drawer } from "../Drawer";
import { ErrorPanel, MutationError } from "../feedback";
import { SettingsRow } from "../SettingsRow";
import { Note, SourceChoice, useSourceRows } from "./SourceChoice";
import { VersionLine, VersionList } from "./VersionList";

const BUTTON = { size: "sm", className: "max-md:min-h-10" } as const;

/** A change to the titles that are kept now, that goes on for as long as the page is open. */
interface Work {
  id: string;
  change: VersionDo;
  left?: number;
}

/**
 * The versions that titles are kept in. A household with one sees a button and nothing else:
 * the word is explained where somebody wants a second.
 */
export function KeepVersions({
  config,
  inUse = [],
  onSaved,
}: {
  config: EtherConfig;
  /** The further versions that something is kept in. */
  inUse?: string[];
  /** Reads the settings again. */
  onSaved: () => Promise<void>;
}) {
  const app = useAppOptional();
  const versions = config.keep?.versions ?? [];
  const further = furtherVersions(config);
  // Titles can have a version that the settings do not: these are those of a backup.
  const lost = inUse.some((id) => !further.some((v) => v.id === id));
  const [editing, setEditing] = useState<KeepVersion | null>(null);
  const [asking, setAsking] = useState<{ id: string; change: VersionDo } | null>(null);
  const [work, setWork] = useState<Work | null>(null);
  const [error, setError] = useState<{ id: string; error: unknown } | null>(null);
  const stop = useRef<AbortController | null>(null);
  useEffect(() => () => stop.current?.abort(), []);
  /** Why a version is still there after it was to be taken from all titles. */
  const [stays, setStays] = useState<{ id: string; why: string } | null>(null);
  const uses = useAsync(
    (signal) =>
      further.length || lost ? keptVersionsApi.all(signal) : Promise.resolve({ versions: [] }),
    [],
    JSON.stringify([further, lost]),
  );
  const rows: (KeepVersion & { gone?: boolean })[] = [
    ...further,
    ...(uses.data?.versions ?? [])
      .filter((v) => v.gone && !further.some(({ id }) => id === v.id))
      .map(({ id, name, profile }) => ({ id, name, profile, for: "none" as const, gone: true })),
  ];
  const on = config.keep?.enabled ?? false;
  const add = () => setEditing({ id: "", name: "", profile: proposedProfile(config), for: "" });

  /**
   * Changes the versions as the settings have them now: somebody else can have changed them since
   * this page was opened. The server changes this field alone. It returns what they were.
   */
  async function save(change: (now: KeepVersion[]) => KeepVersion[]) {
    const now = (await api.getConfig()).keep?.versions ?? [];
    const next = change(now);
    if (JSON.stringify(next) !== JSON.stringify(now))
      await api.putSection("keep", { versions: next });
    await onSaved();
    const some = (of: KeepVersion[]) => of.some((v) => v.id !== HOUSEHOLD);
    if (some(next) !== some(now)) void app?.reloadBoot(); // titles are asked for their versions
    return now;
  }
  async function saved(version: KeepVersion) {
    const before = await save((now) =>
      version.id
        ? now.map((v) => (v.id === version.id ? { ...v, ...version } : v))
        : [...now, version],
    );
    const known = new Set(before.map((v) => v.id));
    setEditing(null);
    if (version.id && !known.has(version.id)) return; // somebody removed it meanwhile
    toast.success(t("Saved"));
    if (version.id || !on) return;
    // What is kept already is asked about once, if there is anything.
    const { versions: now } = await keptVersionsApi.all();
    const added = now.find((v) => !known.has(v.id) && !v.gone);
    if (added?.without) setAsking({ id: added.id, change: "add" });
  }

  async function run(id: string, change: VersionDo) {
    const controller = new AbortController();
    stop.current = controller;
    setAsking(null);
    setError(null);
    setStays(null);
    setWork({ id, change });
    try {
      // New titles do not get it any more, before it is taken from the others.
      if (change === "remove") await only(id);
      let now;
      do {
        now = await keptVersionsApi.apply(id, change, controller.signal);
        setWork({ id, change, left: now.left });
      } while (now.more);
      const { left, films, episodes, shows, chosen, only: alone } = now;
      if (change === "add") {
        if (!left)
          toast.success(
            t("The present titles have it now. Their copies follow one after the other."),
          );
      } else {
        if (!(films + episodes + shows)) await drop(id);
        if (alone)
          setStays({ id, why: [onlyInIt(alone), chosen ? keepIt(chosen) : ""].join(" ").trim() });
        else
          toast.success(
            chosen ? keepIt(chosen) : t("The present titles are not kept in it any more."),
          );
      }
    } catch (e) {
      if (!controller.signal.aborted) setError({ id, error: e });
    }
    setWork(null);
    void uses.reload();
  }
  /** No new title gets it. */
  const only = (id: string) =>
    save((now) => now.map((v) => (v.id === id ? { ...v, for: "none" as const } : v)));
  const drop = (id: string) => save((now) => now.filter((v) => v.id !== id));
  const once = (id: string, does: () => Promise<unknown>) => async () => {
    setError(null);
    setWork({ id, change: "remove" });
    try {
      await does();
      setAsking(null);
    } catch (e) {
      setError({ id, error: e });
    }
    setWork(null);
  };

  return (
    <>
      {rows.length ? (
        <VersionList label={t("Versions that titles are kept in")}>
          <VersionLine
            name={versions.find((v) => v.id === HOUSEHOLD)?.name || t("At home")}
            lines={[t("Every title, with its own quality profile")]}
          />
          {rows.map((v) => {
            const kept = uses.data?.versions.find(({ id }) => id === v.id);
            const works = work?.id === v.id ? work : null;
            const asks = asking?.id === v.id ? asking.change : null;
            const ask = (change: VersionDo) => {
              setError(null);
              setStays(null);
              setAsking({ id: v.id, change });
            };
            return (
              <VersionLine
                key={v.id}
                name={v.name ?? ""}
                lines={versionLines(v, asks || works ? undefined : kept)}
                actions={
                  asks || works ? null : (
                    <>
                      {kept?.without && on ? (
                        <Button
                          variant="outline"
                          {...BUTTON}
                          disabled={!!work}
                          onClick={() => ask("add")}
                        >
                          {t("Give it to present titles")}
                        </Button>
                      ) : null}
                      {v.gone ? null : (
                        <Button
                          variant="outline"
                          {...BUTTON}
                          aria-label={t("Edit {name}", { name: v.name ?? "" })}
                          disabled={!!work}
                          onClick={() => setEditing(v)}
                        >
                          {t("Edit")}
                        </Button>
                      )}
                      <Button
                        variant="outline"
                        {...BUTTON}
                        aria-label={t("Remove {name}", { name: v.name ?? "" })}
                        disabled={!!work}
                        onClick={() => ask("remove")}
                      >
                        {t("Remove")}
                      </Button>
                    </>
                  )
                }
              >
                {error?.id === v.id ? (
                  <p role="alert" className="break-words text-sm text-danger">
                    {errorMessage(error.error)}
                  </p>
                ) : null}
                {stays?.id === v.id ? (
                  <p role="status" className="max-w-2xl break-words text-sm text-fg">
                    {stays.why}
                  </p>
                ) : null}
                {works ? (
                  <Working work={works} onStop={() => stop.current?.abort()} />
                ) : asks === "add" ? (
                  <Question
                    id={v.id}
                    change="add"
                    title={t("Also for the titles kept now?")}
                    onClose={() => setAsking(null)}
                  >
                    {() => (
                      <Button {...BUTTON} onClick={() => void run(v.id, "add")}>
                        {t("Yes")}
                      </Button>
                    )}
                  </Question>
                ) : asks === "remove" ? (
                  <Question
                    id={v.id}
                    change="remove"
                    title={t("Take this version away?")}
                    onClose={() => setAsking(null)}
                  >
                    {(some) =>
                      some ? (
                        <>
                          {v.for === "none" ? null : (
                            <Button
                              variant="outline"
                              {...BUTTON}
                              onClick={() => void once(v.id, () => only(v.id))()}
                            >
                              {t("From new titles only")}
                            </Button>
                          )}
                          <Button
                            variant="outline"
                            {...BUTTON}
                            onClick={() => void run(v.id, "remove")}
                          >
                            {t("From present titles too")}
                          </Button>
                        </>
                      ) : (
                        <Button {...BUTTON} onClick={() => void once(v.id, () => drop(v.id))()}>
                          {t("Remove")}
                        </Button>
                      )
                    }
                  </Question>
                ) : null}
              </VersionLine>
            );
          })}
          {uses.error ? (
            <li className="px-4 py-3 sm:px-5">
              <ErrorPanel error={uses.error} onRetry={() => void uses.reload()} />
            </li>
          ) : null}
        </VersionList>
      ) : null}
      <SettingsRow
        title={t("Another version")}
        description={t("Keeps titles in one more quality, for example a smaller copy for phones.")}
        control={
          <Button variant="outline" {...BUTTON} disabled={!!work} onClick={add}>
            {t("Add another version")}
          </Button>
        }
      />
      {editing ? (
        <VersionDrawer
          config={config}
          version={editing}
          onSave={saved}
          onClose={() => setEditing(null)}
        />
      ) : null}
    </>
  );
}

function versionLines(v: KeepVersion & { gone?: boolean }, kept?: KeptVersion): string[] {
  const kinds = kept ? kindsLine(kept) : "";
  return [
    [v.profile, forLine(v.for)].filter(Boolean).join(" · "),
    v.sources ? sourcesLine(v.sources) : "",
    v.gone ? t("The settings do not have this version any more.") : "",
    kept
      ? kinds
        ? t("Kept in it: {titles}.", { titles: kinds })
        : t("Nothing is kept in it.")
      : "",
    kept?.without ? t("Present titles without it: {count}", { count: kept.without }) : "",
  ].filter(Boolean);
}

/** What a change means for the titles that are kept now, with the ways to answer. */
function Question({
  id,
  change,
  title,
  onClose,
  children,
}: {
  id: string;
  change: VersionDo;
  title: string;
  onClose: () => void;
  /** The answers but no, by whether any title is concerned. */
  children: (some: boolean) => ReactNode;
}) {
  const { data, error, loading, reload } = useAsync(
    (signal) => keptVersionsApi.preview(id, change, signal),
    [id, change],
  );
  const some = !!data && data.films + data.episodes + data.shows > 0;
  const lines = !data
    ? []
    : some
      ? change === "add"
        ? addLines(data)
        : removeLines(data)
      : [change === "add" ? t("No present title is without it.") : t("Nothing is kept in it.")];
  return (
    <section aria-label={title} className="space-y-3 text-sm">
      <div aria-live="polite" aria-busy={loading} className="space-y-1">
        <p className="font-medium text-fg">{title}</p>
        {error ? (
          <ErrorPanel error={error} onRetry={() => void reload()} />
        ) : data ? (
          lines.map((line) => (
            <p key={line} className="max-w-2xl break-words text-fg">
              {line}
            </p>
          ))
        ) : (
          <Spinner size={18} label={t("Loading preview")} />
        )}
      </div>
      <div className="flex flex-wrap gap-2">
        {data && !error && (some || change === "remove") ? children(some) : null}
        <Button variant="outline" {...BUTTON} onClick={onClose}>
          {change === "remove" ? t("Cancel") : some ? t("Not now") : t("Close")}
        </Button>
      </div>
    </section>
  );
}

function Working({ work, onStop }: { work: Work; onStop: () => void }) {
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2 text-sm">
      <p role="status" className="flex min-w-0 items-center gap-2 text-fg">
        <Spinner size={14} label={t("Loading")} />
        {work.left === undefined ? t("Working…") : t("Titles left: {count}", { count: work.left })}
      </p>
      <Button variant="outline" {...BUTTON} onClick={onStop}>
        {t("Stop")}
      </Button>
    </div>
  );
}

/** A new version, or the name, the profile, the new titles and the sources of one. */
function VersionDrawer({
  config,
  version,
  onSave,
  onClose,
}: {
  config: EtherConfig;
  version: KeepVersion;
  onSave: (version: KeepVersion) => Promise<void>;
  onClose: () => void;
}) {
  const id = useId();
  const [draft, setDraft] = useState(version);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const { quality } = config;
  const profiles = (quality.profiles ?? []).map((p) => p.name);
  const outside =
    !!quality.defaultAway &&
    quality.defaultAway !== quality.default &&
    draft.profile === quality.defaultAway;
  async function save() {
    setSaving(true);
    setError(null);
    try {
      await onSave({ ...draft, name: draft.name?.trim() });
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }
  const same = withProfile(config, draft.profile ?? "", draft.id, sourcesOf(config, draft));
  const home = config.keep?.versions?.find((v) => v.id === HOUSEHOLD)?.name;
  const rows = useSourceRows();
  const own = draft.sources ?? undefined;
  const nobody =
    !!rows.data &&
    keepLeavesNobody(
      rows.data,
      quality.profiles?.find((p) => p.name === draft.profile)?.sources,
      sourcesOf(config, draft),
      { chosenHere: !!own, further: true },
    );
  const label = "block font-medium text-fg";
  return (
    <Drawer
      open
      title={version.id ? t("Edit version") : t("Add another version")}
      description={version.id ? version.name : undefined}
      onClose={onClose}
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="outline" className="max-md:min-h-10" disabled={saving} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button
            type="submit"
            form={`${id}-form`}
            className="max-md:min-h-10"
            disabled={saving || !draft.name?.trim() || !draft.profile || sourcesIncomplete(own)}
          >
            {saving ? <Spinner size={14} label={t("Saving")} /> : null}
            {t("Save")}
          </Button>
        </div>
      }
    >
      <form
        id={`${id}-form`}
        className="space-y-5 text-sm"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        {error ? <MutationError error={error} /> : null}
        <div className="space-y-1">
          <label htmlFor={`${id}-name`} className={label}>
            {t("Name")}
          </label>
          <Input
            id={`${id}-name`}
            autoFocus
            maxLength={64}
            placeholder={t("Phones")}
            className="max-md:min-h-10"
            value={draft.name ?? ""}
            onChange={(e) => setDraft({ ...draft, name: e.currentTarget.value })}
          />
        </div>
        <div className="space-y-1">
          <label htmlFor={`${id}-profile`} className={label}>
            {t("Quality profile")}
          </label>
          <Select
            id={`${id}-profile`}
            className="max-md:min-h-10"
            value={draft.profile ?? ""}
            onChange={(e) => setDraft({ ...draft, profile: e.currentTarget.value })}
          >
            {draft.profile && profiles.includes(draft.profile) ? null : (
              <option value={draft.profile ?? ""}>{draft.profile || t("None")}</option>
            )}
            {profiles.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </Select>
          <p className="text-fg-muted">
            {version.id && draft.profile !== version.profile
              ? t("Titles that have this version follow its profile. Copies that are there stay.")
              : outside
                ? t("People outside your home get this profile.")
                : null}
          </p>
          {same.length ? (
            <p className="break-words text-fg">
              {t("{name} has the same profile, so both will mostly find the same copy.", {
                name: same[0] || home || t("At home"),
              })}
            </p>
          ) : null}
        </div>
        <div className="space-y-1">
          <label htmlFor={`${id}-for`} className={label}>
            {t("Which new titles get it")}
          </label>
          <Select
            id={`${id}-for`}
            className="max-md:min-h-10"
            value={draft.for ?? ""}
            onChange={(e) =>
              setDraft({ ...draft, for: e.currentTarget.value as KeepVersion["for"] })
            }
          >
            <option value="">{t("Movies and shows")}</option>
            <option value="movie">{t("Movies")}</option>
            <option value="show">{t("Shows")}</option>
            {version.id ? <option value="none">{t("None")}</option> : null}
          </Select>
          <p className="text-fg-muted">
            {t("Titles that are kept already stay as they are until you say otherwise.")}
          </p>
        </div>
        <div className="space-y-1">
          <label htmlFor={`${id}-sources`} className={label}>
            {t("Where its copies come from")}
          </label>
          <Select
            id={`${id}-sources`}
            className="max-md:min-h-10"
            value={own ? "own" : ""}
            onChange={(e) =>
              setDraft({ ...draft, sources: e.currentTarget.value ? {} : undefined })
            }
          >
            <option value="">{home ? t("As {name}", { name: home }) : t("As at home")}</option>
            <option value="own">{t("A choice of its own")}</option>
          </Select>
          {own ? (
            <div className="!mt-3 divide-y divide-border rounded-lg border border-border">
              <SourceChoice
                id="keep-version-sources"
                title={t("This version takes copies from")}
                description={t(
                  "Only within what its quality profile allows. Copies that are there already stay.",
                )}
                everything={{ kinds: t("As the profile"), indexers: t("As the profile") }}
                value={own}
                rows={rows.data}
                error={rows.error}
                onRetry={() => void rows.reload()}
                disabled={saving}
                onChange={(next) => setDraft({ ...draft, sources: next ?? {} })}
              />
            </div>
          ) : (
            <div className="break-words text-fg-muted">
              <p>{sourcesLine(sourcesOf(config, draft))}</p>
              <p>{t("Later changes there go for this version too.")}</p>
            </div>
          )}
          {nobody ? (
            <Note>{t("With this profile nobody is left to ask for this version.")}</Note>
          ) : null}
        </div>
      </form>
    </Drawer>
  );
}
