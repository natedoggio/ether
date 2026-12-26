import { Button, Input, Select, Spinner } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { t } from "../../i18n";
import { relativeTime } from "../../lib/format";
import {
  MAX_WORD,
  askersLine,
  keptRequestsApi,
  keptWord,
  requestName,
  requestWords,
  type KeptRequest,
  type RequestAnswer,
  type RequestShows,
} from "../../lib/keptRequests";
import { Disclosure } from "../Disclosure";
import { alsoIn } from "../../lib/keptVersions";

/** How much of a show a yes can keep instead of what was asked for. */
const AMOUNTS: Record<string, RequestShows> = {
  all: { seasons: "all" },
  first: { seasons: [1], future: false },
  new: { seasons: "none", future: true },
};

const amountLabel = (amount: string) =>
  amount === "all"
    ? t("All seasons")
    : amount === "first"
      ? t("The first season")
      : t("New episodes only");

/** One thing at a time is sent for a row; what went wrong stays under it. */
function useSending() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const send = async (work: () => Promise<unknown>) => {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await work();
    } catch (e) {
      setError(requestWords(e));
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, send };
}

function Failed({ error }: { error: string | null }) {
  return error ? (
    <p role="alert" className="break-words text-danger">
      {error}
    </p>
  ) : null;
}

/** A title that people wait for, with a yes and a no. */
export function OpenRequest({
  request,
  profiles,
  manage,
  onDone,
}: {
  request: KeptRequest;
  profiles: string[];
  manage: boolean;
  onDone: () => Promise<unknown>;
}) {
  const id = useId();
  const { busy, error, send } = useSending();
  const [profile, setProfile] = useState("");
  const [amount, setAmount] = useState("");
  const [refusing, setRefusing] = useState(false);
  const [word, setWord] = useState("");
  const name = requestName(request);
  const waiting = request.people.filter(({ state }) => state === "open");
  const answer = (given: RequestAnswer) =>
    void send(async () => {
      try {
        await keptRequestsApi.answer(request, given);
      } finally {
        await onDone(); // also after a refusal: the request may be another one now
      }
    });
  const show = request.kind === "show";
  return (
    <li className="space-y-3 py-4" aria-label={name}>
      <div>
        <p className="break-words font-medium text-fg">{name}</p>
        <p className="mt-0.5 break-words text-xs text-fg-muted">
          {[askersLine(waiting), request.openedAt ? relativeTime(request.openedAt) : ""]
            .filter(Boolean)
            .join(" · ")}
        </p>
        {request.kept ? (
          <p className="mt-0.5 break-words text-xs text-fg-muted">
            {t("Kept already. With a yes it is kept for them too.")}
          </p>
        ) : request.versions?.length ? (
          <p className="mt-0.5 break-words text-xs text-fg-muted">
            {t("Kept in other versions too: {names}", {
              names: alsoIn(request.versions, false),
            })}
          </p>
        ) : null}
      </div>
      {!manage ? null : refusing ? (
        <form
          className="space-y-3"
          onSubmit={(e) => {
            e.preventDefault();
            answer({ yes: false, ...(word.trim() ? { word: word.trim() } : {}) });
          }}
        >
          <div className="space-y-1">
            <label htmlFor={`${id}-word`} className="block font-medium text-fg">
              {t("Why not (optional)")}
            </label>
            <Input
              id={`${id}-word`}
              autoFocus
              maxLength={MAX_WORD}
              className="max-md:min-h-10"
              value={word}
              onChange={(e) => setWord(e.currentTarget.value)}
            />
            <p className="text-xs text-fg-muted">{t("Whoever asked can read it.")}</p>
          </div>
          <div className="flex flex-wrap gap-2">
            <Button type="submit" size="sm" className="max-md:min-h-10" disabled={busy}>
              {busy ? <Spinner size={14} label={t("Loading")} /> : null}
              {t("Say no")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              className="max-md:min-h-10"
              disabled={busy}
              onClick={() => setRefusing(false)}
            >
              {t("Cancel")}
            </Button>
          </div>
        </form>
      ) : (
        <>
          <div className="flex flex-wrap gap-2">
            <Button
              size="sm"
              className="min-w-16 max-md:min-h-10"
              aria-label={t("Yes, keep {title}", { title: name })}
              disabled={busy}
              onClick={() =>
                answer({
                  yes: true,
                  ...(profile && profile !== request.profile ? { profile } : {}),
                  ...(amount ? { shows: AMOUNTS[amount] } : {}),
                })
              }
            >
              {busy ? <Spinner size={14} label={t("Loading")} /> : null}
              {t("Yes")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              className="min-w-16 max-md:min-h-10"
              aria-label={t("No to {title}", { title: name })}
              disabled={busy}
              onClick={() => setRefusing(true)}
            >
              {t("No")}
            </Button>
          </div>
          {show || (!request.kept && profiles.length > 1) ? (
            <Disclosure label={t("Choose")}>
              {request.kept || !profiles.length ? null : (
                <div className="space-y-1">
                  <label htmlFor={`${id}-profile`} className="block font-medium text-fg">
                    {t("Quality profile")}
                  </label>
                  <Select
                    id={`${id}-profile`}
                    className="max-md:min-h-10"
                    value={profile || request.profile || ""}
                    disabled={busy}
                    onChange={(e) => setProfile(e.currentTarget.value)}
                  >
                    {request.profile && profiles.includes(request.profile) ? null : (
                      <option value="">{request.profile ?? t("None")}</option>
                    )}
                    {profiles.map((name) => (
                      <option key={name} value={name}>
                        {name}
                      </option>
                    ))}
                  </Select>
                </div>
              )}
              {show ? (
                <div className="space-y-1">
                  <label htmlFor={`${id}-amount`} className="block font-medium text-fg">
                    {t("How much of it")}
                  </label>
                  <Select
                    id={`${id}-amount`}
                    className="max-md:min-h-10"
                    value={amount}
                    disabled={busy}
                    onChange={(e) => setAmount(e.currentTarget.value)}
                  >
                    <option value="">{t("What was asked for")}</option>
                    {Object.keys(AMOUNTS).map((amount) => (
                      <option key={amount} value={amount}>
                        {amountLabel(amount)}
                      </option>
                    ))}
                  </Select>
                </div>
              ) : null}
            </Disclosure>
          ) : null}
        </>
      )}
      <Failed error={error} />
    </li>
  );
}

/** What became of a title: the answer, and how it stands now after a yes. */
export function AnsweredRequest({
  request,
  manage,
  onAllowed,
}: {
  request: KeptRequest;
  manage: boolean;
  onAllowed: () => Promise<unknown>;
}) {
  const { busy, error, send } = useSending();
  const name = requestName(request);
  const refused = request.people.filter(({ state }) => state === "declined");
  const approved = request.people.filter(({ state }) => state === "approved");
  const word = refused.find(({ word }) => word)?.word;
  return (
    <li
      className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2 py-3"
      aria-label={name}
    >
      <div className="min-w-0 flex-1 basis-48">
        <p className="break-words font-medium text-fg">{name}</p>
        {approved.length ? (
          <p className="mt-0.5 break-words text-xs text-fg-muted">
            {[t("Yes"), askersLine(approved), keptWord(request.kept)].join(" · ")}
          </p>
        ) : null}
        {refused.length ? (
          <p className="mt-0.5 break-words text-xs text-fg-muted">
            {[t("No"), askersLine(refused), word].filter(Boolean).join(" · ")}
          </p>
        ) : null}
        <Failed error={error} />
      </div>
      {manage && refused.length ? (
        <Button
          variant="outline"
          size="sm"
          className="max-md:min-h-10"
          aria-label={t("Allow {title} again", { title: name })}
          disabled={busy}
          onClick={() =>
            void send(async () => {
              await keptRequestsApi.allow(request.id);
              await onAllowed();
            })
          }
        >
          {t("Allow again")}
        </Button>
      ) : null}
    </li>
  );
}
