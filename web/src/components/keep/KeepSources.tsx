import { toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import { HOUSEHOLD, furtherVersions } from "../../lib/keptVersions";
import { keepLeavesNobody, sourcesIncomplete } from "../../lib/releaseSources";
import type { EtherConfig, ReleaseSources } from "../../lib/types";
import { SaveBar, useDraft } from "../SaveBar";
import { Note, SourceChoice, useSourceRows } from "./SourceChoice";

/** Where Keep takes copies from, within what each title's profile allows. */
export function KeepSources({
  config,
  onSaved,
}: {
  config: EtherConfig;
  /** Reads the settings again. */
  onSaved: () => Promise<void>;
}) {
  const household = config.keep?.versions?.find((v) => v.id === HOUSEHOLD);
  const saved: { sources?: ReleaseSources } = { sources: household?.sources ?? undefined };
  const { draft, setDraft, dirty, reset } = useDraft(saved);
  const rows = useSourceRows();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const sources = draft?.sources;
  // Profiles that leave somebody to ask, but nobody whom Keep may use too.
  const among = rows.data;
  const empty = among
    ? (config.quality.profiles ?? []).filter((p) => keepLeavesNobody(among, p.sources, sources))
    : [];

  async function save() {
    if (sourcesIncomplete(sources)) return;
    setSaving(true);
    setError(null);
    try {
      // Others can have changed them since this page was opened.
      const versions = (await api.getConfig()).keep?.versions ?? [];
      const household = versions.find((v) => v.id === HOUSEHOLD);
      const others = versions.filter((v) => v.id !== HOUSEHOLD);
      // The server changes this field alone, and leaves the switch as it is.
      await api.putSection("keep", {
        versions:
          sources || household?.name
            ? [{ ...household, id: HOUSEHOLD, sources }, ...others]
            : others,
      });
      toast.success(t("Saved"));
      await onSaved();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  return (
    <>
      <SourceChoice
        id="keep-sources"
        title={t("Keep takes copies from")}
        description={[
          t(
            "For kept titles only, and only within what their quality profile allows. Copies that are there already stay.",
          ),
          ...(furtherVersions(config).length
            ? [t("This also goes for every version without a choice of its own.")]
            : []),
        ].join(" ")}
        everything={{ kinds: t("As the profile"), indexers: t("As the profile") }}
        value={sources}
        rows={rows.data}
        error={rows.error}
        onRetry={() => void rows.reload()}
        disabled={saving}
        onChange={(next) => setDraft({ sources: next })}
      />
      {empty.length ? (
        <Note>
          {t("Nobody is left to ask for titles with these profiles: {names}", {
            names: empty.map((p) => p.name).join(", "),
          })}
        </Note>
      ) : null}
      <SaveBar
        dirty={dirty}
        saving={saving}
        error={error}
        disabled={sourcesIncomplete(sources)}
        onSave={() => void save()}
        onDiscard={() => {
          reset();
          setError(null);
        }}
      />
    </>
  );
}
