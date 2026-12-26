import { Button, Input } from "@braedonsaunders/appkit-ui";
import { useId, useState, type FormEvent } from "react";
import { MutationError } from "../../components/feedback";
import { Field } from "../../components/fields";
import { t, tn } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import type { ArrKeepAnswer } from "./ArrKeep";

/** How far Ether is with taking NZBs from an AltMount. */
export interface AltMountReading {
  state: "reading" | "done" | "login" | "away" | "other" | "broken" | "full" | "ended" | "failed";
  done: number;
  total: number;
  found: number;
}

/** What ended a reading before all files were asked for. */
function ending(state: AltMountReading["state"]): string {
  switch (state) {
    case "login":
      return t("AltMount asks for a login.");
    case "away":
      return t("AltMount doesn't answer.");
    case "other":
      return t("There is no AltMount at that address.");
    case "broken":
      return t("AltMount answers with errors.");
    case "full":
      return t("The release library is full. Give it more room and try again.");
    case "ended":
      return t("The import has gone on, or the titles were read again.");
    case "failed":
      return t("Something went wrong. Try again.");
    default:
      return "";
  }
}

function inWords(error: unknown): unknown {
  switch (error instanceof ApiError ? error.code : "") {
    case "altmount_address":
      return new Error(t("Enter an HTTP or HTTPS address."));
    case "altmount_away":
      return new Error(ending("away"));
    case "altmount_other":
      return new Error(ending("other"));
    case "altmount_broken":
      return new Error(ending("broken"));
    case "import_moved":
      return new Error(ending("ended"));
    default:
      return error;
  }
}

/**
 * Takes the NZBs of files that came from Usenet from the AltMount that got them. The address is only
 * here, and a login only until it is sent: the server stores neither.
 */
export function AltMountNzbs({
  path,
  now,
  onAnswer,
}: {
  path: string;
  now: ArrKeepAnswer;
  onAnswer: () => void;
}) {
  const id = useId();
  const [address, setAddress] = useState("");
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [login, setLogin] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const files = now.unstored ?? 0;
  const is = now.altMount;
  const reading = is?.state === "reading";
  const asks = login || is?.state === "login";
  if (!files && !is) return null;
  // A login is for one address, and for one answer.
  const forget = () => {
    setUser("");
    setPassword("");
  };
  const send = async (event: FormEvent) => {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    try {
      await apiFetch(`${path}/altmount`, {
        method: "POST",
        body: JSON.stringify(asks ? { address, user, password } : { address }),
      });
      setLogin(false);
      onAnswer();
    } catch (e) {
      const wants = e instanceof ApiError && e.code === "altmount_login";
      if (wants) setLogin(true);
      // The first time that is no mistake: the fields appear, with the reason above them.
      setError(!wants ? e : asks ? new Error(t("AltMount doesn't accept this login.")) : undefined);
    } finally {
      forget();
      setBusy(false);
    }
  };
  return (
    <div className="space-y-2">
      {files ? (
        <p>
          {tn(
            files,
            "{count} file came from Usenet, and Ether has no NZB for it. If AltMount got it, Ether can take the NZB from there.",
            "{count} files came from Usenet, and Ether has no NZBs for them. If AltMount got them, Ether can take the NZBs from there.",
            { count: formatNumber(files) },
          )}
        </p>
      ) : null}
      {is ? (
        <p role="status">
          {reading
            ? t("Asking AltMount: {done} of {total} files", {
                done: formatNumber(is.done),
                total: formatNumber(is.total),
              })
            : t("NZBs found in AltMount for {found} of {total} files", {
                found: formatNumber(is.found),
                total: formatNumber(is.total),
              })}
        </p>
      ) : null}
      {is && !reading && is.state !== "done" ? (
        <p className="text-warning">{ending(is.state)}</p>
      ) : null}
      {files && !reading ? (
        <form className="space-y-2" onSubmit={(e) => void send(e)}>
          <Field label={t("AltMount address")} htmlFor={`${id}-address`}>
            <Input
              id={`${id}-address`}
              inputMode="url"
              autoCapitalize="none"
              placeholder="http://altmount:8080"
              value={address}
              disabled={busy}
              onChange={(e) => {
                setAddress(e.target.value);
                setLogin(false);
                forget();
              }}
            />
          </Field>
          {asks ? (
            <>
              <p className="text-fg-muted">
                {t("AltMount asks for a login. Ether uses it only now and doesn't store it.")}
              </p>
              <div className="grid gap-2 sm:grid-cols-2">
                <Field label={t("Username")} htmlFor={`${id}-user`}>
                  <Input
                    id={`${id}-user`}
                    autoCapitalize="none"
                    autoComplete="off"
                    value={user}
                    disabled={busy}
                    onChange={(e) => setUser(e.target.value)}
                  />
                </Field>
                <Field label={t("Password")} htmlFor={`${id}-password`}>
                  <Input
                    id={`${id}-password`}
                    type="password"
                    autoComplete="new-password"
                    value={password}
                    disabled={busy}
                    onChange={(e) => setPassword(e.target.value)}
                  />
                </Field>
              </div>
            </>
          ) : null}
          {error ? (
            <MutationError title={t("Couldn't read AltMount")} error={inWords(error)} />
          ) : null}
          <Button
            type="submit"
            size="sm"
            variant="outline"
            disabled={busy || !address.trim() || (asks && !(user && password))}
          >
            {is ? t("Try again") : t("Get NZBs from AltMount")}
          </Button>
        </form>
      ) : null}
    </div>
  );
}
