import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Keep's own settings, on the page of the quality profiles. */
export function rows(): SettingHit[] {
  const where = `${t("Releases")} › ${t("Kept titles")}`;
  const href = "/releases/profiles";
  return [
    { key: "keep-enabled", title: t("Keep titles"), where, href },
    { key: "keep-sources-from", title: t("Keep takes copies from"), where, href },
    { key: "keep-tries", title: t("Tries for each title"), where, href },
  ];
}
