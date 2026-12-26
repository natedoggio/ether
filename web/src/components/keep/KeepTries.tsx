import { toast } from "@braedonsaunders/appkit-ui";
import { useState } from "react";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import type { EtherConfig } from "../../lib/types";
import { NumberInput } from "../fields";
import { SaveBar, useDraft } from "../SaveBar";
import { SettingsRow } from "../SettingsRow";

/** The number while nobody has set one, and the most that the server takes. */
const FIRST = 10;
const MOST = 50;

/** How many releases Keep tries for a title before it stops. */
export function KeepTries({
  config,
  onSaved,
}: {
  config: EtherConfig;
  /** Reads the settings again. */
  onSaved: () => Promise<void>;
}) {
  const { draft, setDraft, dirty, reset } = useDraft({ tries: config.keep?.tries || FIRST });
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const tries = draft?.tries ?? FIRST;
  const valid = Number.isInteger(tries) && tries >= 1 && tries <= MOST;
  const title = t("Tries for each title");

  async function save() {
    if (!valid) return;
    setSaving(true);
    setError(null);
    try {
      // The server changes this field alone.
      await api.putSection("keep", { tries });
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
      <SettingsRow
        setting="keep-tries"
        title={title}
        description={t("How many releases Keep tries for a title before it stops.")}
        control={
          <NumberInput
            aria-label={title}
            aria-invalid={!valid}
            className="w-24"
            min={1}
            max={MOST}
            step={1}
            value={tries}
            disabled={saving}
            onChange={(n) => setDraft({ tries: n })}
          />
        }
      />
      <SaveBar
        dirty={dirty}
        saving={saving}
        error={error}
        disabled={!valid}
        onSave={() => void save()}
        onDiscard={() => {
          reset();
          setError(null);
        }}
      />
    </>
  );
}
