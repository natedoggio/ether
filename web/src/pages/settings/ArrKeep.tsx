import { Button, Select, Switch } from "@braedonsaunders/appkit-ui";
import { useId, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Disclosure } from "../../components/Disclosure";
import { MutationError } from "../../components/feedback";
import { KeepSwitchLink } from "../../components/keep/KeepCard";
import { ListNeeds } from "../../components/kept-lists/KeepListDrawer";
import { t, tn } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import { keepOffLine } from "../../lib/keptLists";
import { HOUSEHOLD } from "../../lib/keptVersions";
import { AltMountNzbs, type AltMountReading } from "./AltMountNzbs";

/** A version that titles can be brought in for. The first one has no profile of its own. */
export interface ArrKeepVersion {
  id: string;
  name?: string;
  profile?: string;
}

/** What a Sonarr or Radarr has that Keep can take over, and how far that is. */
export interface ArrKeepAnswer {
  state: "none" | "reading" | "ready" | "running";
  /** Which import it is: a server that is read again has another one. */
  import?: number;
  /** Keep is switched off. */
  off?: boolean;
  /** A server of an older version is there: nothing goes on. */
  olderServer?: boolean;
  /** Titles still to do, and how many of them are read and were put off. */
  titles: number;
  read: number;
  waits?: number;
  /** The accounts those wait for, which can't be read. */
  waitsFor?: string[];
  /** No account takes adds. */
  noAdds?: boolean;
  /** The version it was read for, if one was named, and those there are, if several. */
  version?: string;
  versions?: ArrKeepVersion[];
  /**
   * Kept shows of which the server has only a part, and what it would be at most to complete
   * them and those of ifFound (why is "if-missing").
   */
  parts?: number;
  partEpisodes?: number;
  /** Of these, how many are new to the shows, and so come in their other versions too. */
  partAdded?: number;
  partsOf?: {
    name: string;
    year?: number;
    of?: number;
    why?: string;
    /** So many episodes of it do not come as they are from Usenet; episodes names the first. */
    usenet?: number;
    episodes?: string[];
  }[];
  /** Kept shows that are a part too, if not all unmonitored copies of them are found. */
  ifFound?: number;
  /** Episodes that kept shows get by it, in each of their versions. */
  added?: number;
  switchedOff?: number;
  /** Files from Usenet that Ether has no NZB of, and how far it is with an AltMount's. */
  unstored?: number;
  altMount?: AltMountReading;
  /** Each title that is no such show is in one of these six. */
  films: number;
  shows: number;
  unmonitored: number;
  idle: number;
  kept: number;
  unrecognized: number;
  episodes: number;
  files: number;
  disk: number;
  unwanted: number;
  /** Of files, those the server names no download of. */
  untold?: number;
  /**
   * Movies with copies from Usenet, which are left out, and shows that come without so many
   * episodes of the kind, unless they are to be searched for. usenetOf names both.
   */
  usenet?: number;
  usenetShows?: number;
  usenetEpisodes?: number;
  /** Shows of parts with such episodes: they are in neither number, but in usenetOf. */
  usenetParts?: number;
  usenetOf?: { name: string; year?: number; of?: number }[];
  /**
   * Collections of movies that the server follows and that are no list here yet, or while it
   * runs how many are still to be switched on. Lists can lack something here (needs), and the
   * server may not have said them (unread).
   */
  collections?: number;
  collectionsOf?: string[];
  collectionsUnread?: boolean;
  /** Its version, if it is too old to say them. */
  serverTooOld?: string;
  collectionNeeds?: string[];
  /** What could not be done after the import, and can be tried again. */
  collectionsGivenUp?: string[];
  /** Titles that a person stopped here, which don't come. */
  stopped?: number;
  /** Released movies of them that the server does not have. */
  missingFilms?: number;
  missing?: { key: string; name: string; year?: number }[];
  /** The history of the server was not read to its end. */
  historyCut?: boolean;
  profiles?: { id: number; name: string; titles: number; profile?: string }[];
  choices?: string[];
  unknown: number;
  leftOut?: {
    name: string;
    year?: number;
    why: "unknown" | "unread";
    episodes?: string[];
    of?: number;
  }[];
  cut?: string[];
}

interface Choice {
  import?: number;
  profiles: Record<string, string>;
  disk: boolean;
  /** Search for what came from Usenet there and can't be brought over. */
  usenet: boolean;
  whole?: boolean;
  collections?: boolean;
}

const nameOf = (v: ArrKeepVersion) =>
  v.name || (v.id === HOUSEHOLD ? t("At home") : (v.profile ?? ""));

const versionGone = () => t("The household does not have this version any more.");

/** A refusal in words, where it is one of a version. */
function inWords(error: unknown): unknown {
  switch (error instanceof ApiError ? error.code : "") {
    case "import_version":
      return new Error(versionGone());
    case "import_changed":
      return new Error(
        t("The server was read again in the meantime. Look at the new numbers and confirm them."),
      );
    case "older_server":
      return new Error(t("Update all Ether servers first."));
    default:
      return error;
  }
}

/** Has Keep take over the titles of a connection: read, looked at, and then confirmed. */
export function ArrKeep({
  connection,
  app,
  disabled,
}: {
  connection: string;
  app: string;
  /** The connection is switched off: an import that is there goes on, and none begins. */
  disabled?: boolean;
}) {
  const path = `/arr-integrations/${encodeURIComponent(connection)}/keep`;
  const query = useRef(""); // the choice that the numbers are with
  const answer = useAsync(
    (signal) => apiFetch<ArrKeepAnswer>(path + query.current, { signal }),
    [path],
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [chosen, setChosen] = useState("");
  const id = useId();
  const now = answer.data;
  useInterval(
    answer.reloadIfIdle,
    now?.state === "reading" || now?.state === "running" || now?.altMount?.state === "reading"
      ? 3000
      : null,
  );
  if (!now) return null;
  const left = !!now.collectionsGivenUp?.length;
  if ((now.off || disabled) && now.state === "none" && !left) return null;
  const versions = now.versions ?? [];
  const into = versions.find((v) => v.id === chosen);
  const named = versions.find((v) => v.id === now.version);
  // Without versions to choose from there is only the first one.
  const gone = !!now.version && now.version !== HOUSEHOLD && !named;
  const send = async (method: "GET" | "POST" | "DELETE", to = "", body?: unknown) => {
    setBusy(true);
    setError(undefined);
    if (method !== "GET") query.current = "";
    try {
      answer.setData(
        await apiFetch<ArrKeepAnswer>(path + to, {
          method,
          body: body === undefined ? undefined : JSON.stringify(body),
        }),
      );
      return true;
    } catch (e) {
      setError(e);
      if (method !== "GET") void answer.reload(); // else what is shown stays as it was
      return false;
    } finally {
      setBusy(false);
    }
  };
  const end = (label: string) => (
    <Button
      type="button"
      size="sm"
      variant="outline"
      disabled={busy}
      onClick={() => void send("DELETE")}
    >
      {label}
    </Button>
  );
  return (
    <div className="space-y-3 border-t border-border pt-4 text-sm">
      <h4 className="font-semibold">{t("Keep titles from {app}", { app })}</h4>
      {now.off ? (
        <div>
          <p className="text-warning">{keepOffLine()}</p>
          <KeepSwitchLink />
        </div>
      ) : null}
      {now.olderServer && !now.off ? (
        <p className="text-warning">{t("Update all Ether servers first.")}</p>
      ) : null}
      {left ? (
        <GivenUp
          now={now}
          busy={busy || !!now.off}
          onRetry={() => void send("POST", "/retry")}
          onDismiss={() => void send("DELETE", "/given-up")}
        />
      ) : null}
      {now.state === "none" && !now.off && !disabled ? (
        <>
          <p className="text-fg-muted">
            {t(
              "Ether can keep the titles {app} has, with the copies that are on your debrid accounts already. It reads them first, and keeps nothing before you confirm.",
              { app },
            )}
          </p>
          {versions.length ? (
            <div className="space-y-1">
              <div className="grid items-center gap-1 sm:grid-cols-2 sm:gap-3">
                <label htmlFor={id}>{t("Keep them in the version")}</label>
                <Select
                  id={id}
                  value={into?.id ?? ""}
                  disabled={busy}
                  onChange={(e) => setChosen(e.currentTarget.value)}
                >
                  <option value="">{t("As new titles")}</option>
                  {versions.map((v) => (
                    <option key={v.id} value={v.id}>
                      {nameOf(v)}
                    </option>
                  ))}
                </Select>
              </div>
              <p className="text-fg-muted">
                {into?.profile
                  ? t("Its quality profile is {profile}.", { profile: into.profile }) + " "
                  : null}
                {into
                  ? t(
                      "Titles that are kept in another version get this one too. New titles are kept in this version alone. All of them count as chosen by hand, so later changes for all titles pass them over.",
                    )
                  : t(
                      "New titles get the versions that the household keeps new titles in. What is kept already stays as it is.",
                    )}
              </p>
              {app === "Sonarr" ? (
                <p>{t("With several servers, read the one with the most episodes first.")}</p>
              ) : null}
            </div>
          ) : null}
          {left ? (
            <p>
              {t(
                "If the titles are read again, the collections above are no longer tried. Those that {app} still monitors are offered again.",
                { app },
              )}
            </p>
          ) : null}
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={busy}
            onClick={() => void send("POST", "", into ? { version: into.id } : undefined)}
          >
            {t("Read titles")}
          </Button>
        </>
      ) : null}
      {now.state !== "none" && named ? (
        <p className="[overflow-wrap:anywhere]">
          {named.profile
            ? t("For the version {version}, with the quality profile {profile}", {
                version: nameOf(named),
                profile: named.profile,
              })
            : t("For the version {version}", { version: nameOf(named) })}
        </p>
      ) : null}
      {now.state !== "none" && gone ? <p className="text-warning">{versionGone()}</p> : null}
      {now.state === "reading" ? (
        <>
          <p role="status">
            {now.read < now.titles
              ? t("Reading titles: {read} of {total}", {
                  read: formatNumber(now.read),
                  total: formatNumber(now.titles),
                })
              : t("Reading where the files came from")}
          </p>
          {end(t("Cancel"))}
        </>
      ) : null}
      {now.state === "running" ? (
        <>
          <p role="status">
            {!now.titles
              ? null
              : tn(now.titles, "{count} title still to do", "{count} titles still to do", {
                  count: formatNumber(now.titles),
                })}
            {now.collections ? (
              <span className="block">
                {tn(
                  now.collections,
                  "{count} collection still to switch on",
                  "{count} collections still to switch on",
                  { count: formatNumber(now.collections) },
                )}
              </span>
            ) : null}
          </p>
          <p className="text-fg-muted">
            {t(
              "This goes on without this page. Titles that aren't on your accounts are added a few at a time.",
            )}
          </p>
          {now.waits ? (
            <p className="text-fg-muted">
              {tn(
                now.waits,
                "{count} title is tried again later because something didn't answer.",
                "{count} titles are tried again later because something didn't answer.",
                { count: formatNumber(now.waits) },
              )}
              {now.waitsFor?.length ? (
                <>
                  {" "}
                  {t("Waiting for {accounts}, which can't be read now.", {
                    accounts: now.waitsFor.join(", "),
                  })}
                </>
              ) : null}
            </p>
          ) : null}
          {now.noAdds ? <NoAdds /> : null}
          {end(t("Stop"))}
        </>
      ) : null}
      {now.state === "ready" ? (
        <Summary
          key={now.import} // another one is another question
          now={now}
          app={app}
          busy={busy}
          gone={gone}
          onNumbers={async (disk, usenet) => {
            const to = `?disk=${disk}` + (usenet ? "&usenet=true" : "");
            const done = await send("GET", to);
            if (done) query.current = to;
            return done;
          }}
          nzbs={<AltMountNzbs path={path} now={now} onAnswer={() => void answer.reload()} />}
          onConfirm={(choice) => void send("POST", "/confirm", choice)}
          cancel={end(t("Cancel"))}
        />
      ) : null}
      {error ? <MutationError error={inWords(error)} /> : null}
    </div>
  );
}

/** What an import could not do in a day, and the ways on. */
function GivenUp({
  now,
  busy,
  onRetry,
  onDismiss,
}: {
  now: ArrKeepAnswer;
  busy: boolean;
  onRetry: () => void;
  onDismiss: () => void;
}) {
  const names = now.collectionsGivenUp ?? [];
  return (
    <div className="space-y-2" role="status">
      {names.length ? (
        <>
          <p className="text-warning">
            {t("Ether tried for a day and couldn't switch these collections on:")}
          </p>
          <ul className="max-h-64 space-y-1 overflow-y-auto">
            {names.map((name, i) => (
              <li key={i} className="[overflow-wrap:anywhere]">
                {name}
              </li>
            ))}
          </ul>
        </>
      ) : null}
      <div className="flex flex-wrap gap-2">
        <Button type="button" size="sm" disabled={busy} onClick={onRetry}>
          {t("Try again")}
        </Button>
        <Button type="button" size="sm" variant="outline" disabled={busy} onClick={onDismiss}>
          {t("Dismiss")}
        </Button>
      </div>
    </div>
  );
}

function NoAdds() {
  return (
    <p className="text-warning">
      {t(
        "No debrid account takes new torrents now, and there is no Usenet provider. Titles that aren't on your accounts wait.",
      )}
    </p>
  );
}

function Counts({ of }: { of: [string, number][] }) {
  const some = of.filter(([, n]) => n > 0);
  return some.length ? (
    <dl className="grid grid-cols-[1fr_auto] gap-x-4 gap-y-1">
      {some.map(([label, n]) => (
        <div key={label} className="contents">
          <dt className="text-fg-muted">{label}</dt>
          <dd className="text-end tabular-nums">{formatNumber(n)}</dd>
        </div>
      ))}
    </dl>
  ) : null;
}

function Summary({
  now,
  app,
  busy,
  gone,
  onNumbers,
  onConfirm,
  nzbs,
  cancel,
}: {
  now: ArrKeepAnswer;
  app: string;
  busy: boolean;
  /** Its version is not there any more, so it can only be cancelled. */
  gone: boolean;
  /** Asks for the numbers with what is only on a disk and what came from Usenet, or without. */
  onNumbers: (disk: boolean, usenet: boolean) => Promise<boolean>;
  onConfirm: (choice: Choice) => void;
  nzbs: ReactNode;
  cancel: ReactNode;
}) {
  const id = useId();
  const [disk, setDisk] = useState(false);
  const [usenet, setUsenet] = useState(false);
  const [whole, setWhole] = useState(false);
  // For a further version it is not what a list does: that keeps as new titles are kept.
  const fromUsenet = !!now.usenet || !!now.usenetShows || !!now.usenetParts;
  const further = !!now.version && now.version !== HOUSEHOLD;
  const [follow, setFollow] = useState(!further);
  const [profiles, setProfiles] = useState<Record<string, string>>(() =>
    Object.fromEntries((now.profiles ?? []).map((p) => [p.id, p.profile ?? ""])),
  );
  const counts: [string, number][] = [
    [t("Movies"), now.films],
    [t("Shows"), now.shows],
    [t("Unmonitored, kept only if found"), now.unmonitored],
    [t("Unmonitored, nothing to look for"), now.idle],
    [
      now.version
        ? t("Kept in this version already, left as they are")
        : t("Kept already, left as they are"),
      now.kept,
    ],
    [t("Stopped here, left out"), now.stopped ?? 0],
    [t("Not recognized"), now.unrecognized],
  ];
  const contents: [string, number][] = [
    [t("Episodes"), now.episodes],
    [t("Files to look for on your accounts"), now.files],
    [t("Files of unmonitored titles, kept only if found"), now.unwanted],
    [t("Only on a disk"), now.disk],
  ];
  const leftOut = now.leftOut ?? [];
  const more = now.unknown - leftOut.length;
  const parts = (now.parts ?? 0) + (now.ifFound ?? 0);
  const added = (now.added ?? 0) + (whole ? (now.partAdded ?? 0) : 0);
  return (
    <>
      <Counts of={counts} />
      <Counts of={contents} />
      {now.version ? (
        <p className="text-fg-muted">
          {t(
            "Nothing was looked for on your accounts yet, so these numbers are the most it can come to.",
          )}
        </p>
      ) : null}
      {added ? (
        <p>
          {tn(
            added,
            "Shows that are kept already get {count} more episode. It is searched for in the versions that they have already, too.",
            "Shows that are kept already get {count} more episodes. They are searched for in the versions that they have already, too.",
            { count: formatNumber(added) },
          )}
        </p>
      ) : null}
      {now.switchedOff ? (
        <p>
          {tn(
            now.switchedOff,
            "{count} episode that {app} monitors is switched off in Ether. It stays off.",
            "{count} episodes that {app} monitors are switched off in Ether. They stay off.",
            { count: formatNumber(now.switchedOff), app },
          )}
        </p>
      ) : null}
      {now.ifFound ? (
        <p>
          {tn(
            now.ifFound,
            "{count} unmonitored show that you keep already gets this version only if Ether finds all of its copies.",
            "{count} unmonitored shows that you keep already get this version only if Ether finds all of their copies.",
            { count: formatNumber(now.ifFound) },
          )}
        </p>
      ) : null}
      {parts ? <Parts now={now} app={app} busy={busy} whole={whole} onWhole={setWhole} /> : null}
      {fromUsenet ? <Usenet now={now} /> : null}
      {nzbs}
      <Collections
        now={now}
        app={app}
        busy={busy}
        further={further}
        follow={follow}
        onFollow={setFollow}
      />
      {now.untold ? (
        <p>
          {tn(
            now.untold,
            "{app} doesn't say which download {count} file is from. If it isn't on your accounts, it is searched for.",
            "{app} doesn't say which downloads {count} files are from. Those that aren't on your accounts are searched for.",
            { count: formatNumber(now.untold), app },
          )}
        </p>
      ) : null}
      {now.historyCut ? (
        <p>
          {t(
            "{app} didn't answer for all of its history. Some copies can't be found without it. Cancel and read the titles again later to look for them.",
            { app },
          )}
        </p>
      ) : null}
      {now.unknown ? (
        <Disclosure
          label={t("Not recognized, or not all of it: {count}", {
            count: formatNumber(now.unknown),
          })}
        >
          <ul className="max-h-64 space-y-1 overflow-y-auto">
            {leftOut.map((title, i) => (
              <li key={i} className="[overflow-wrap:anywhere]">
                {title.year ? `${title.name} (${title.year})` : title.name}
                {title.episodes?.length ? (
                  <span className="text-fg-muted">
                    {" "}
                    {title.episodes.join(", ")}
                    {(title.of ?? 0) > title.episodes.length
                      ? ` +${formatNumber((title.of ?? 0) - title.episodes.length)}`
                      : null}
                  </span>
                ) : null}
                {title.why === "unread" ? (
                  <span className="text-fg-muted"> {t("Couldn't be read")}</span>
                ) : null}
              </li>
            ))}
            {more > 0 ? <li className="text-fg-muted">+{formatNumber(more)}</li> : null}
          </ul>
        </Disclosure>
      ) : null}
      {now.profiles?.length ? (
        <fieldset className="space-y-2">
          <legend className="mb-1 font-medium">{t("Quality profiles")}</legend>
          {now.profiles.map((p) => (
            <div key={p.id} className="grid items-center gap-1 sm:grid-cols-2 sm:gap-3">
              <label htmlFor={`${id}-${p.id}`} className="[overflow-wrap:anywhere]">
                {p.name || t("Profile {profile}", { profile: p.id })}{" "}
                <span className="text-fg-muted">({formatNumber(p.titles)})</span>
              </label>
              <Select
                id={`${id}-${p.id}`}
                value={profiles[p.id] ?? ""}
                disabled={busy}
                onChange={(e) => setProfiles({ ...profiles, [p.id]: e.currentTarget.value })}
              >
                <option value="">{t("The profile of its library")}</option>
                {now.choices?.map((name) => (
                  <option key={name} value={name}>
                    {name}
                  </option>
                ))}
              </Select>
            </div>
          ))}
          <p className="text-fg-muted">
            {t(
              "Playing goes by the profile of the library, whatever you choose here. Where a kept copy isn't good enough for that one, Ether searches when you play the title.",
            )}
          </p>
        </fieldset>
      ) : null}
      {now.disk ? (
        <label className="flex items-center justify-between gap-3">
          <span>{t("Also get what is only on a disk")}</span>
          <Switch
            checked={disk}
            disabled={busy}
            onChange={(e) => {
              const to = e.currentTarget.checked;
              // What comes to a kept show depends on it, so the numbers do.
              const asked = now.version ? onNumbers(to, usenet) : Promise.resolve(true);
              void asked.then((done) => done && setDisk(to));
            }}
          />
        </label>
      ) : null}
      {/* Also with none that can't: a copy whose NZB is here is only looked at behind the confirmation. */}
      <label className="flex items-center justify-between gap-3">
        <span>{t("Search for copies from Usenet that can't be brought over")}</span>
        <Switch
          checked={usenet}
          disabled={busy}
          onChange={(e) => {
            const to = e.currentTarget.checked;
            void onNumbers(disk, to).then((done) => done && setUsenet(to));
          }}
        />
      </label>
      {now.cut?.length ? (
        <p>
          {t(
            "Ether can't read the whole list of {accounts}. A copy it doesn't see counts as missing.",
            {
              accounts: now.cut.join(", "),
            },
          )}
        </p>
      ) : null}
      {now.noAdds ? <NoAdds /> : null}
      <p className="text-fg-muted">
        {t(
          "What isn't on your accounts is searched for like any missing title. Import lists, tags, folders, naming, blocklists, delay profiles, indexers and minimum availability aren't brought over.",
        )}
      </p>
      <p>
        {t(
          "Leave {app} on until all titles are in, then switch it off, or both will add titles. Deleting a title with its files there can delete it from your account.",
          { app },
        )}
      </p>
      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          size="sm"
          disabled={busy || gone}
          onClick={() =>
            onConfirm({
              import: now.import,
              profiles,
              disk,
              usenet,
              ...(parts ? { whole } : {}),
              ...(now.collections && !now.collectionNeeds?.length ? { collections: follow } : {}),
            })
          }
        >
          {t("Keep")}
        </Button>
        {cancel}
      </div>
    </>
  );
}

/** The titles that have copies from Usenet which can't be brought over. */
function Usenet({ now }: { now: ArrKeepAnswer }) {
  const films = now.usenet ?? 0;
  const shows = now.usenetShows ?? 0;
  const count = films + shows + (now.usenetParts ?? 0);
  const shown = now.usenetOf ?? [];
  return (
    <div className="space-y-2">
      {films ? (
        <p>
          {tn(
            films,
            "{count} title has a copy from Usenet whose NZB Ether doesn't have. Without the NZB it is left out, and a later import finds it again.",
            "{count} titles have copies from Usenet whose NZBs Ether doesn't have. Without the NZBs they are left out, and a later import finds them again.",
            { count: formatNumber(films) },
          )}
        </p>
      ) : null}
      {shows ? (
        <p>
          {tn(
            shows,
            "{count} show comes without the episodes that have copies from Usenet: {episodes}. They are switched off there, and you can switch each one on.",
            "{count} shows come without the episodes that have copies from Usenet: {episodes}. They are switched off there, and you can switch each one on.",
            { count: formatNumber(shows), episodes: formatNumber(now.usenetEpisodes ?? 0) },
          )}
        </p>
      ) : null}
      <Disclosure
        label={t("Titles with copies from Usenet: {count}", { count: formatNumber(count) })}
      >
        <ul className="max-h-64 space-y-1 overflow-y-auto">
          {shown.map((title, i) => (
            <li key={i} className="[overflow-wrap:anywhere]">
              {title.year ? `${title.name} (${title.year})` : title.name}
              {title.of ? (
                <span className="text-fg-muted">
                  {" "}
                  {tn(title.of, "{count} episode", "{count} episodes", {
                    count: formatNumber(title.of),
                  })}
                </span>
              ) : null}
            </li>
          ))}
          {count > shown.length ? (
            <li className="text-fg-muted">+{formatNumber(count - shown.length)}</li>
          ) : null}
        </ul>
      </Disclosure>
    </div>
  );
}

/** The collections whose new movies the server takes in, and what it lacks of them. */
function Collections({
  now,
  app,
  busy,
  further,
  follow,
  onFollow,
}: {
  now: ArrKeepAnswer;
  app: string;
  busy: boolean;
  /** It is for a version beside the first one. */
  further: boolean;
  follow: boolean;
  onFollow: (follow: boolean) => void;
}) {
  const count = now.collections ?? 0;
  const names = now.collectionsOf ?? [];
  const missing = now.missingFilms ?? 0;
  const films = now.missing ?? [];
  if (now.collectionsUnread)
    return (
      <p className="text-warning">
        {now.serverTooOld
          ? t(
              "{app} {version} is too old to say which collections it monitors. Its titles come over without the collections.",
              { app, version: now.serverTooOld },
            )
          : t(
              "{app} didn't say which collections it monitors. Its titles come over without the collections. Cancel and read the titles again to bring them too.",
              { app },
            )}
      </p>
    );
  return (
    <>
      {count ? (
        <div className="space-y-2">
          <p>
            {tn(
              count,
              "{count} movie collection is monitored there. Ether can keep its new movies from now on. What {app} has unmonitored stays out.",
              "{count} movie collections are monitored there. Ether can keep their new movies from now on. What {app} has unmonitored stays out.",
              { count: formatNumber(count), app },
            )}
          </p>
          <Disclosure label={t("Monitored collections: {count}", { count: formatNumber(count) })}>
            <ul className="max-h-64 space-y-1 overflow-y-auto">
              {names.map((name, i) => (
                <li key={i} className="[overflow-wrap:anywhere]">
                  {name}
                </li>
              ))}
              {count > names.length ? (
                <li className="text-fg-muted">+{formatNumber(count - names.length)}</li>
              ) : null}
            </ul>
          </Disclosure>
          {now.collectionNeeds?.length ? (
            <div>
              <p className="text-warning">
                {t("Without these the collections are not brought over:")}
              </p>
              <ListNeeds missing={now.collectionNeeds} />
            </div>
          ) : (
            <label className="flex items-center justify-between gap-3">
              <span>
                {t("Keep their new movies")}
                <span className="block text-fg-muted">
                  {t("Only movies that come out from now on")}
                </span>
                <span className="block text-fg-muted">
                  {t("Ether adds collections for this that your apps don't show.")}
                  {further
                    ? " " +
                      t(
                        "They are kept in the versions that new titles get, not in this one, so this is off.",
                      )
                    : null}
                </span>
              </span>
              <Switch
                checked={follow}
                disabled={busy}
                onChange={(e) => onFollow(e.currentTarget.checked)}
              />
            </label>
          )}
        </div>
      ) : null}
      {missing ? (
        <Disclosure
          label={t("Released, not in {app}: {count}", {
            count: formatNumber(missing),
            app,
          })}
        >
          <ul className="max-h-64 overflow-y-auto">
            {films.map((film) => (
              <li key={film.key}>
                <Link
                  to={`/libraries?title=${encodeURIComponent(film.key)}`}
                  className="inline-flex min-h-10 items-center underline underline-offset-2 [overflow-wrap:anywhere]"
                >
                  {film.year ? `${film.name} (${film.year})` : film.name}
                </Link>
              </li>
            ))}
            {missing > films.length ? (
              <li className="text-fg-muted">+{formatNumber(missing - films.length)}</li>
            ) : null}
          </ul>
        </Disclosure>
      ) : null}
    </>
  );
}

/** The kept shows of which the server has only a part, and whether they come in too. */
function Parts({
  now,
  app,
  busy,
  whole,
  onWhole,
}: {
  now: ArrKeepAnswer;
  app: string;
  busy: boolean;
  whole: boolean;
  onWhole: (whole: boolean) => void;
}) {
  const parts = now.parts ?? 0;
  const maybe = now.ifFound ?? 0;
  const shown = now.partsOf ?? [];
  const more = parts + maybe - shown.length;
  const missing = (n: number) =>
    tn(n, "{count} episode to search for", "{count} episodes to search for", {
      count: formatNumber(n),
    });
  const upTo = (n: number) =>
    tn(n, "Up to {count} episode to search for", "Up to {count} episodes to search for", {
      count: formatNumber(n),
    });
  return (
    <div className="space-y-2">
      {parts ? (
        <p>
          {tn(
            parts,
            "{count} show is kept already, and {app} has only a part of it. It gets this version only if you say so here.",
            "{count} shows are kept already, and {app} has only a part of them. They get this version only if you say so here.",
            { count: formatNumber(parts), app },
          )}
        </p>
      ) : null}
      <Disclosure
        label={
          maybe
            ? t("Shows that may have only a part: {count}", { count: formatNumber(parts + maybe) })
            : t("Shows with only a part: {count}", { count: formatNumber(parts) })
        }
      >
        <ul className="max-h-64 space-y-1 overflow-y-auto">
          {shown.map((show, i) => (
            <li key={i} className="[overflow-wrap:anywhere]">
              {show.year ? `${show.name} (${show.year})` : show.name}
              {show.why === "if-missing" ? (
                <span className="text-fg-muted">
                  {" "}
                  {show.of ? `${upTo(show.of)}. ` : null}
                  {t("Only if copies are missing")}
                </span>
              ) : show.of ? (
                <span className="text-fg-muted"> {missing(show.of)}</span>
              ) : null}
              {show.usenet ? (
                <span className="block text-fg-muted">
                  {t("Not brought over, from Usenet: {episodes}", {
                    episodes:
                      (show.episodes ?? []).join(", ") +
                      (show.usenet > (show.episodes ?? []).length
                        ? ` +${formatNumber(show.usenet - (show.episodes ?? []).length)}`
                        : ""),
                  })}
                </span>
              ) : null}
            </li>
          ))}
          {more > 0 ? <li className="text-fg-muted">+{formatNumber(more)}</li> : null}
        </ul>
      </Disclosure>
      <label className="flex items-center justify-between gap-3">
        <span>
          {t("Keep these shows whole in this version")}
          {now.partEpisodes ? (
            <span className="block text-fg-muted">
              {(maybe ? upTo : missing)(now.partEpisodes)}.{" "}
              {t("What {app} doesn't monitor is searched for too.", { app })}
            </span>
          ) : null}
        </span>
        <Switch
          checked={whole}
          disabled={busy}
          onChange={(e) => onWhole(e.currentTarget.checked)}
        />
      </label>
    </div>
  );
}
