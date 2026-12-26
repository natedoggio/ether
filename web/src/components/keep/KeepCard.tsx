import { SettingsSection, Switch, toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import type { EtherConfig } from "../../lib/types";
import { ErrorPanel, MutationError } from "../feedback";
import { settingHref } from "../SettingFocus";
import { SettingsRow } from "../SettingsRow";
import { KeepSources } from "./KeepSources";
import { KeepTries } from "./KeepTries";
import { KeepVersions } from "./KeepVersions";

/** Where Keep is switched on. */
export const KEEP_HREF = settingHref("/releases/profiles", "keep-enabled");

/** What GET /status/keep says that the switch shows. */
interface KeepStatus {
  /** What is kept is read and ready to play. */
  ready?: { built: boolean };
  /** Missing while Keep has no store on this server. */
  adds?: { available: boolean };
}

const LINK =
  "inline-flex min-h-10 items-center font-medium text-fg underline underline-offset-2 break-words";

/** The way to the switch, for the owner: nobody else may change a server setting. */
export function KeepSwitchLink() {
  const app = useAppOptional();
  if (!app || app.boot.admins) return null;
  return (
    <Link to={KEEP_HREF} className={LINK}>
      {t("Switch Keep on")}
    </Link>
  );
}

/** The switch for Keep as a whole, with what Keep still needs. */
export function KeepCard({
  config,
  inUse,
  onSaved,
}: {
  config: EtherConfig;
  /** The further versions that something is kept in. */
  inUse?: string[];
  /** Reads the settings again. */
  onSaved: () => Promise<void>;
}) {
  const on = config.keep?.enabled ?? false;
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const title = t("Keep titles");

  async function turn(enabled: boolean) {
    setSaving(true);
    setError(null);
    try {
      // The server changes this field alone: another page may have saved the rest.
      await api.putSection("keep", { enabled });
      toast.success(enabled ? t("Keep is on") : t("Keep is off"));
    } catch (e) {
      setError(e);
    }
    // Also after a failure: somebody else may have used the switch.
    await onSaved();
    setSaving(false);
  }

  return (
    <SettingsSection title={t("Kept titles")}>
      <SettingsRow
        setting="keep-enabled"
        title={title}
        description={
          <div className="max-w-2xl space-y-1">
            <p>
              {t(
                "Titles you keep get a copy before anybody plays them. Ether looks for it, adds it to your debrid account or saves it from Usenet, and gets it again if it is lost.",
              )}
            </p>
            <p>
              {t(
                "Switching it off deletes nothing. Ether just stops looking for copies and adding them, and plays these titles like any other.",
              )}
            </p>
          </div>
        }
        control={
          <Switch
            aria-label={title}
            checked={on}
            disabled={saving}
            onChange={(e) => void turn(e.currentTarget.checked)}
          />
        }
      />
      {error ? (
        <div className="px-4 py-3 sm:px-5">
          <MutationError error={error} />
        </div>
      ) : null}
      {on ? <KeepNeeds config={config} /> : null}
      <KeepSources config={config} onSaved={onSaved} />
      <KeepTries config={config} onSaved={onSaved} />
      <KeepVersions config={config} inUse={inUse} onSaved={onSaved} />
    </SettingsSection>
  );
}

/** What is missing before Keep can do its work, read when it is switched on. */
function KeepNeeds({ config }: { config: EtherConfig }) {
  const status = useAsync(
    async (signal) =>
      (await apiFetch<{ value: KeepStatus | null }>("/status/keep", { signal })).value,
    [],
  );
  const plugins = useAsync((signal) => api.indexerOrder(signal), []);
  const { data } = status;
  const preparing = data?.adds !== undefined && !data.ready?.built;
  useInterval(status.reloadIfIdle, preparing ? 3000 : null);
  if (status.error)
    return (
      <div className="px-4 py-3 sm:px-5">
        <ErrorPanel error={status.error} onRetry={() => void status.reload()} />
      </div>
    );
  if (data === undefined) return null;
  const needs: { key: string; text: string; to?: string }[] = [];
  if (!data?.adds) needs.push({ key: "store", text: t("Keep is not available on this server.") });
  else {
    if (preparing)
      needs.push({ key: "preparing", text: t("Ether is still preparing its database for Keep.") });
    if (!data.adds.available && !config.usenet?.providers?.some((p) => p.enabled))
      needs.push({
        key: "accounts",
        text: t("A debrid account that takes kept titles, or a Usenet provider"),
        to: "/sources/debrid",
      });
    // While the plugins are not known nobody can say that there is no indexer.
    if (
      plugins.data &&
      ![...(config.indexers ?? []), ...plugins.data.plugins].some((ix) => ix.enabled)
    )
      needs.push({ key: "indexers", text: t("An indexer"), to: "/sources/indexers" });
  }
  if (!needs.length) return null;
  return (
    <section
      aria-label={t("Still missing")}
      role="status"
      className="space-y-1 px-4 py-3 text-sm sm:px-5"
    >
      <p className="font-medium text-fg">{t("Still missing")}</p>
      <ul className="space-y-1 text-fg">
        {needs.map(({ key, text, to }) => (
          <li key={key} className="break-words">
            {to ? (
              <Link to={to} className={LINK}>
                {text}
              </Link>
            ) : (
              text
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}
