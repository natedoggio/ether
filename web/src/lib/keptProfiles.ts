import { useAppOptional } from "../app-context";
import { tn } from "../i18n";
import { ApiError, apiFetch } from "./api";
import { useAsync } from "./hooks";
import { keptListAccess } from "./keptLists";

/** What is kept with a profile, by its name: `GET /kept/profiles` in docs/admin-api.md. */
export interface KeptProfileUse {
  name: string;
  titles: number;
  shows: number;
  imports: number;
  /** There is no such profile any more, and none has taken its place. */
  gone?: boolean;
}

/** What is kept, by profile, and the ids of the further versions that something is kept in. */
export interface KeptUses {
  profiles: KeptProfileUse[];
  versions?: string[];
}

/** All of that, read again with `version`. None without permission to see Sources. */
export function useKeptUses(version: unknown): KeptUses {
  const access = keptListAccess(useAppOptional()?.boot.admins, ""); // of Sources alone
  const read = useAsync(
    (signal) =>
      access.view ? apiFetch<KeptUses>("/kept/profiles", { signal }) : Promise.resolve(undefined),
    [access.view, version],
  );
  return read.data ?? { profiles: [] };
}

export const keptUseCount = (use: KeptProfileUse | undefined) =>
  use ? use.titles + use.shows + use.imports : 0;

export const keptUseLabel = (count: number) =>
  tn(count, "{count} kept title or show", "{count} kept titles and shows");

/** The uses for which the server refuses a save that takes their profile away. */
export function profileInUse(error: unknown): KeptProfileUse[] {
  if (!(error instanceof ApiError) || error.code !== "profile_in_use") return [];
  const body = error.body as { error?: { profiles?: KeptProfileUse[] } } | undefined;
  return body?.error?.profiles ?? [];
}
