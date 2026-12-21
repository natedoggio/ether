# Ether owner API

## OpenAPI

`GET /ether/api/openapi.json` returns the OpenAPI 3.1 document for the owner
routes registered on the running server. In the Console, open **Plugins ›
Developer reference › Owner API docs** to search the operations and download
the same document from the more actions menu for tools that read OpenAPI.

Send the current owner credential in `X-Ether-Admin-Token`,
`Authorization: Bearer`, or `X-Plex-Token`. To change settings, also send
`X-Ether-Request: 1` and use `Content-Type: application/json` for JSON bodies.
The document records route identities and includes method-less mounts under
`x-ether-route-mounts` where operations cannot yet be enumerated. Both token scopes
can download the document, which lists only the operations and restricted path
parameter values available to the caller.

See [Settings API parity](settings-api-parity.md) for read/write paths,
environment precedence and settings that belong to the deployment.

## Owner API tokens

Sign in as the owner and open **Your account → Sign-in & devices → API tokens**.
Choose **Create token**, give it a name, select an access level, and pick an
expiry date. The console uses the end of that day in your local time zone.
Copy the token before closing the drawer. Ether stores a hash and displays the
secret only in the creation response. The list shows each active token's access level,
expiry, and last authenticated use. Open a token and choose **Revoke** in the
drawer footer to end its access immediately.

Send the token in `Authorization: Bearer <token>` or
`X-Ether-Admin-Token: <token>`. Keep it in your script's secret storage and
pass it in a header. Ether's console listener, remote access, and reverse
proxy settings also apply to these requests. For a write, send
`X-Ether-Request: 1` and use `Content-Type: application/json` for a JSON body.

```sh
curl --fail-with-body \
  -H "Authorization: Bearer $ETHER_OWNER_API_TOKEN" \
  "$ETHER_URL/ether/api/status/catalog"

curl --fail-with-body -X POST \
  -H "Authorization: Bearer $ETHER_OWNER_API_TOKEN" \
  -H 'X-Ether-Request: 1' \
  -H 'Content-Type: application/json' \
  -d '{}' "$ETHER_URL/ether/api/libraries/$LIBRARY_ID/sync"
```

`ETHER_URL`, `ETHER_OWNER_API_TOKEN`, and `LIBRARY_ID` are variables in the
calling shell. Create and revoke the token on Ether. Cluster servers must
support token records before the owner can create one. Restoring a backup
revokes existing tokens.

### Access levels

**Read only** (`read`) covers `GET /status`, `GET /status/{name}`,
`GET /llm/health`, and `GET /local-folders/health`, relative to
`/ether/api`. Named status reads include `artwork`, `cache`, `catalog`,
`catalog-jobs`, `clients`, `database`, `prefetch`, `providers`, `storage`,
`stream`, `updates`, `upload-budget`, and `widget`.

**Full access** (`full`) adds the operations in the
[full-scope allowlist](../internal/admin/owner_api_full_routes.txt) and the
`hwaccel`, `indexers`, `remote`, and `sessions` status providers. Supply the
`/ether` prefix ahead of the patterns in the allowlist. For example, use
`POST /ether/api/libraries/list` to find a library ID,
`POST /ether/api/libraries/{id}/sync` to refresh a library, and
`POST /ether/api/local-folders/roots/{id}/rescan` to scan a folder. Config
operations are available for `availability`, `downloads`, `extras`,
`personalize`, and `quality`, with read access to `transcode`.

Use an owner sign-in for console-only operations. These include token
management, changing an existing password, sending another invite, pairing, secret-bearing
configuration, backup export and restore, Live TV stream credentials, and
plugin installation and grants, including `ether plugin dev --server`.
MCP pairing continues to issue its own credentials for the MCP endpoint.

An expired, revoked, or invalid token receives HTTP 401. A valid token used
outside its scope receives HTTP 403. If failed token attempts hit the limit,
Ether responds with HTTP 429 and a `Retry-After` header.

### Manage tokens with an owner sign-in

| Request | Result |
| --- | --- |
| `GET /ether/api/owner-api-tokens` | Active token metadata in `tokens` |
| `POST /ether/api/owner-api-tokens` | HTTP 201 with the one-time `token` and its metadata in `record` |
| `DELETE /ether/api/owner-api-tokens/{id}` | HTTP 204 after revoking the token |

Creation takes JSON with a `name` of 1–64 characters, one `scope` of `read`
or `full`, and a future `expiresAt` in Unix milliseconds. Token metadata
includes `id`, `name`, `scope`, `createdAt`, `expiresAt`, and `lastUsed`.
Use the record ID for revocation. `lastUsed` is zero until the token first
authenticates.

## Kept titles

The owner and full-scope owner API tokens can use these routes. Console
administrators need `sources.view` for GET and HEAD and `sources.manage` for
the other methods. `{key}` is the catalogue rating key of a film or an
episode. A show or season key gets HTTP 400 with code `kind_not_supported`.
Send the write headers described above. The writes take no body and no
query parameters; either gets HTTP 400 with code `invalid_request`.

| Request | Result |
| --- | --- |
| `GET /ether/api/kept` | Lists kept titles, oldest keep first |
| `GET /ether/api/kept/{key}` | Returns the keep of one film or episode |
| `PUT /ether/api/kept/{key}` | Adds the caller's reason; the first keep fixes the profile and queues the first job |
| `DELETE /ether/api/kept/{key}` | Removes the caller's own reason |
| `POST /ether/api/kept/{key}/retry` | Runs a timed wait again now |
| `POST /ether/api/kept/{key}/search` | Searches again |
| `GET /ether/api/kept/{key}/candidates` | Returns the title's last candidate review |
| `POST /ether/api/kept/{key}/candidates` | Runs a candidate review and returns it |
| `POST /ether/api/kept/{key}/pick` | Picks a release from the title's candidate review |
| `DELETE /ether/api/kept/{key}/pick` | Drops the title's pick |

The list accepts `limit` from 1 to 100 (default 50) and returns `next` when
another page may follow; pass it back as `after`. With `attention=1` the
list holds only the kept films and episodes that need the owner: their job
does (nothing could be added, a wait outlasted its bound, or the provider
wants a file selection), or a release picked by hand did not open when it
was last played (`openFailed`); `after` must be the whole `next` it
returned. The list also has `attention`, true when such a title needs the
owner or an account is frozen. While an upgrade is
still building that view, `attention` is left out and `attentionPending` is
true; the rest of the list is unchanged and `attention=1` answers HTTP 503
with code `keep_upgrading`. Until the upgrade has built the index the list
reads, both GET forms answer that 503.

Both GET forms return `keeps` and `batches`. A keep has `keepId`, `key`,
`kind` (`movie` or `episode`), `profile`, `mine` (the caller keeps it),
`keptByOthers` (someone else keeps it too), and its `titles`. When the
catalogue knows the title it has `title` and `year`, and an episode
`showTitle`, `season` and `episode`. Each title has `key`, `kind` and
`state`: `ready`, `not-held/<detail>` or `needs-you/<need>`. `pinned` is
true when the title has a strict pin; a fallback pin does not count.
`working` is true while its job is queued or running. `found` is true while
the job waits after its add of a found release did not reach an account,
for example because the account was full or adds were paced; that is not
the same as `not-held/no-release` (a search found nothing).
`not-held/adds-off` means this server does not add for the title.
`unverified` is true for a bound copy that is not proven yet; nothing is
searching for it. A title with a bound release has `release` (`name`,
`size`), `places` and `confirmedAt`. A release name that could carry a
link, a credential, a hash or control characters reads `Release name
hidden`, and then `release` also has `nameHidden: true` (so a client need
not match the text). `places` is a list of objects such as `{"service":"Real-Debrid"}`,
one for each service with a present copy covering the file, and
`confirmedAt` is the latest time an account read saw such a copy. A title
whose job is active has `batch`; `batches` gives the `total`, `finished`
and `adds` of each batch on the page, on both lists. `nextAt` is when a
timed wait runs again; a wait that only new evidence or a Search ends has
none, and neither has "no release found" or "adds off". A title whose
latest job for its current release is a pick (see Picking a release) has
`pick` with `status` (`queued`, `waiting`, `pending` or `failed`), `name`
(passed through the same rule as `release`, with `nameHidden: true` when
it is hidden), `size` when known, and
`outcome`: for a failed pick why it failed (`refused`, `failed`,
`not-arrived`, `no-account`, `gone` or `sends-spent`), otherwise
the job's outcome, for example `adds-off`. A title can be `ready` and have
a `pick` while a replacement is being added. A title whose kept copy did
not open at Play has
`openFailed` with `reason` (why the open failed: `gone`, `file-missing`,
`other-item`, `not-ready`, `not-selected`, `ambiguous`, `not-chosen`,
`wrong-file`, `refused`, `link` or `identity`), `at` (when that reason was first
seen for the title's current release), and `picked: true`
when the release was picked by hand; such a title is also on the attention
list. It goes when a kept play of the same release opens, or when the
title's release changes. The title's state does not change.

With `details=1` (given once, only as `1`) the owner and administrators with
Sources manage also get `createdAt` on each keep, and on a bound title
`boundAt`, `boundBy`, `releaseId`, `matchesPin` (a strict pin names that
release), `infoHash` for a torrent, and `copies`: each account whose copy
covers the file, once, never a copy marked gone, with `account` (the
configured provider ID), `name` when the owner named the account, `service`,
`origin` (`matched`, `added` or `served`), `status` and `seenAt`. A title
whose job is active also gets `job` with `status`, `outcome`, `reason`,
`tried`, `adds`, `coverage`, `selectionStop`, `waitingSince` and
`updatedAt`, where known. A title that has had a candidate review gets
`interactiveSearchAt`, the time of its last one. Anyone else asking gets the plain response. These
come from what Keep stored; a read asks no provider and writes nothing. A
time that is not known is left out.

`PUT` returns `keepId`, `key` and `profile`. Keeping a title that is
already kept adds the caller's reason and keeps the first keeper's profile.
A title the catalogue does not know gets HTTP 404. `DELETE` returns
`removed` and `stillKept`, true when another reason still keeps the title.
It deletes nothing on any account; the keep goes when its last reason goes.
A caller with no reason on the title gets HTTP 404.

Retry and Search each replace the title's current job with a new job in a
batch of their own and return `batch`. They answer HTTP 409 with code `busy`
while the title's job is queued or running, or an add for the title is
still being confirmed. Retry needs a timed wait, which includes "no release
found" and "adds off", and otherwise answers 409 with code `not_eligible`.
Search also replaces a wait that only new evidence ends and starts again
after a job has finished. Each new job has its own limit on adds. Retry of
a waiting pick keeps the picked release. Search answers 409 with code
`picked` while the title's latest job is a pick, waiting or failed; drop the
pick first.

### Candidate reviews

A candidate review shows the releases Keep's own search finds for a kept
film or episode and why each one it would not take was ruled out. Only the
owner and administrators with Sources manage can use the two routes. A
Sources viewer is refused with HTTP 403 on both: `admins_forbidden` on
`POST`, as on every Kept change, and `forbidden` on `GET`. Both take no body
and no query.

`POST` runs one review: one Keep torrent search for the title under its
stored profile, using the same sources, share, pacing and rules as Keep's
automatic search, and at the same time one listing read of each debrid
account that has a library listing (at most 16). It reads no file details,
checks no cache, adds nothing and changes no job. The search keeps its own
30-second limit, and one 45-second limit covers the whole review: search,
account reading and saving. A press can therefore take longer than other
Kept requests. The stored list is a snapshot of what Keep currently
considers available: the review trusts the search's own completeness, as
Keep's automatic search does. A complete search replaces the list, even
with an empty one; an incomplete search that found torrents from indexer
sources is stored with `partial` true. An incomplete search that found no
torrent from an indexer source (library rows do not count), including one
withheld for missing title evidence, stores nothing: the earlier snapshot
and its tokens stay, and the press answers 503 `search_failed`. A known
limit: a source that returns nothing without searching (an anime-only
indexer asked for a film, a source plugin the tunnel rule refuses, a
Stremio source with no usable lookup id) counts as a complete answer,
for the automatic search too, so a review whose only sources are such
saves an empty list; so does a review with every torrent source disabled.
Presses for the same title on the
same server while a review runs share that review; presses on different
servers of a cluster each run their own. Shutting the server down cancels
a running review and starts no new one. `GET` returns the
stored review and asks no indexer or account. Neither the list nor any
read of keeps loads a stored review, apart from `GET` on this route.

Each review replaces the last, including with an empty list, and is
removed with the keep. A response has `state`: `none` (never reviewed),
`ready`, `expired` (six hours after `searchedAt`, by the database clock)
or `stale` (the keep's profile or settings, or the bound release, changed
since). An expired or stale list is still returned, without tokens.
`searchedAt`, `pickableUntil` and `profile` describe it. `pinned` is true
while a strict pin chooses the release. `coverage` lists the kinds of
Keep's own source refusals the search met, as on a job. `heldIncomplete`
is true unless every active debrid account was read completely by a
listing that can prove a release is not there; accounts without a listing
(Premiumize, Debridge) and presence-only or rolling listings (TorBox,
Torrin, Debrid-Link, Offcloud) leave it true. `nonTorrents` counts other protocols left out, which Keep cannot
keep yet. `omitted` counts releases left off the list: at most 128
eligible and 64 ruled-out releases are kept, within a size limit.

`eligible` lists the releases Keep would take, best first, and `ruledOut`
the rest, in the order the release console uses. Each has `rank`, `name`,
`source`, `origin` when known, `size`, `publishedAt` when known,
`quality` (`height`, `source`, `videoCodec`, `hdr10`, `dolbyVision`,
`audioCodec`, `atmos`, `channels`, `edition`, `group`, `languages`) and
`held`: `held` (finished on an account), `pending` (on an account, not
finished, including waiting for a file selection), `none` (`heldIncomplete`
is false and no account has it) or `unknown` (`heldIncomplete` is true
and no account shows it, or the release has no info hash).
`current` is true for the release the title is bound to. Names, sources
and origins that could carry a link, a credential, a hash or control
characters read `Release name hidden`; a row whose `name` is hidden has
`nameHidden: true`, and a hidden name also hides the `edition` and `group`
read from it. On a `ready` list an eligible
release with a known source has an opaque `token`. A ruled-out release has
`reason`, one of `resolution_below`, `resolution_above`,
`quality_excluded`, `size`, `cam_screener`, `hardcoded_subs`,
`blocked_format`, `release_preference`, `blocked_term_group`,
`audio_language`, `audio_unverified`, `language`, `fallback_only`,
`below_minimum_score`, `title_mismatch`, `episode_mismatch`,
`year_mismatch`, `air_date`, `runtime`, `posted_early`,
`identity_uncertain`, `not_media`, `passworded`, `sample`, `marked_bad`,
`title_blocked`, `no_info_hash` or `not_eligible` (any other reason). No
response carries links, magnets, info hashes, release or item IDs,
credentials or cache claims.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | A body, a query or a key that is not a rating key |
| 400 | `kind_not_supported` | A show or season key |
| 403 | `admins_forbidden` | `POST` by an administrator without Sources manage |
| 403 | `forbidden` | `GET` by an administrator without Sources manage |
| 404 | `not_found` | The title is not kept as a film or episode |
| 409 | `pinned` | `POST` while a strict pin chooses the release |
| 409 | `not_released` | `POST` for a title that is not out yet |
| 409 | `changed` | The keep, its profile or the bound release changed during the review; nothing was stored |
| 503 | `search_failed` | The search failed, or was incomplete and found no torrent from an indexer source, or the title could not be read from the catalogue; nothing was stored and the earlier list stays |
| 503 | `keep_unavailable` | Keep is not available on this server, or the server is shutting down |
| 503 | `keep_upgrading` | The upgrade that adds candidate reviews has not finished |
| 500 | `keep_failed` | Any other failure |

### Picking a release

`POST /ether/api/kept/{key}/pick` takes exactly `{"token": "..."}`, a token
of an eligible release on the title's `ready` candidate list, and returns
`batch`. Only the owner and administrators with Sources manage can pick or
drop a pick. The server takes the exact release (its source, release, info
hash and file) from what the review stored; the request names nothing else.
A pick replaces a waiting job or follows a finished one, in a batch of its
own, and revokes every token of the list: another manager's older list can
no longer pick. The rows stay readable. The job then looks only for that
release. If the release is already on an account it is bound without an
add. Otherwise it is added (one job, at most ten sends) where adds are on;
where they are off the pick waits, kept, with outcome `adds-off`. Temporary
errors wait on the same release. The pick fails, and never moves to another
release, when the provider refuses the release, the add fails or does not
arrive, the job's sends run out, or a complete search no longer lists the
release. A search that misses some sources keeps waiting. On a title
that is already `ready` the bound release stays bound until the picked one
is verified and bound in its place; nothing is deleted from any account.

`DELETE /ether/api/kept/{key}/pick` takes no body and returns `cleared`. It
drops the title's pick, waiting or failed, and revokes the list's tokens. A
title with nothing bound goes back to automatic matching with a new job; a
bound title keeps its release and gets no job.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | A query, a key that is not a rating key, a `POST` body other than one non-empty `token`, or a `DELETE` body |
| 400 | `kind_not_supported` | A show or season key |
| 403 | `admins_forbidden` | An administrator without Sources manage |
| 404 | `not_found` | The title is not kept as a film or episode |
| 409 | `busy` | The title's job is queued or running, or an add of the title is still being confirmed |
| 409 | `pinned` | A strict pin chooses the release |
| 409 | `choice_stale` | The token is unknown or revoked, or the list is older than six hours or no longer matches the keep, its profile or the bound release |
| 409 | `no_pick` | `DELETE` when the title has no pick |
| 503 | `keep_unavailable` | Keep is not available on this server, or the server is shutting down |
| 503 | `keep_upgrading` | The upgrade that adds candidate reviews has not finished |
| 500 | `keep_failed` | Any other failure |

## Manage viewers

These writes use a full owner API token. Paired MCP clients with full access
can request the same changes. Ether returns `pending_approval` with an
approval ID, and the owner approves or declines it in Ask Ether.

| Owner API request | JSON body | MCP tool |
| --- | --- | --- |
| `POST /ether/api/users/local` | `name`, `username`, `password` | `viewer_create` with `method: "local"` |
| `POST /ether/api/users/invite` | `display` (the viewer's name) | `viewer_create` with `method: "invite"` and `name` |
| `POST /ether/api/users/{id}/pause` | None | `viewer_deactivate` with `viewerId` |
| `POST /ether/api/users/{id}/resume` | None | `viewer_reactivate` with `viewerId` |

Both create routes and `viewer_create` accept optional `streamLimit`,
`allowedLibraries`, and `streamPreferences`. Use library IDs from
`POST /ether/api/libraries/list`. Omitting the list or sending an empty list
allows all libraries. Omitting the stream limit or setting it to zero uses
the server limit. Omit stream preferences to inherit them. When sending
`streamPreferences`, use the same fields as the Audio & subtitles settings
(`PUT /ether/api/stream-preferences/{user}`), including `subtitleMode` and
`subtitleStyle`.

The create routes return HTTP 201 and the new viewer's `id`. The invite
route also returns the private `url`. An optional `Idempotency-Key` of
32 random bytes encoded as hex lets a retry of the same invite request
recover the original response while the link is valid. For an MCP invite,
the link is shown to the owner once after approval in the console.

Pausing ends the viewer's sessions and blocks sign-in while preserving their
history and settings. Resuming removes the pause. Plex viewers still need an
active Plex share.

## Bulk collection actions

`POST /ether/api/collections/bulk` requires owner authentication. Send JSON
with an `action` of `delete` or `rebuild` and an array of
1–500 nonblank collection IDs from `POST /ether/api/collections/list`. Use strings
for both numeric collection IDs and built-in slugs.

```json
{"ids":["42","builtin-example"],"action":"delete"}
```

A valid request returns HTTP 200 and one result per supplied ID in input order.
Items are processed independently, so some can succeed even if others fail.

```json
{
  "results": [
    {"id":"42","ok":true},
    {"id":"builtin-example","ok":false,"reason":"conflict"}
  ]
}
```

Failure reasons are `not_found`, `conflict` (for example, deleting a built-in
or editing a collection that changed concurrently), `validation`, `timeout`,
and `internal`. Invalid requests return HTTP 400 before applying any actions.

Deleting an already absent collection or setting an existing collection to its
current publication state succeeds without changing it. A successful rebuild
result means the existing refresh scheduler accepted the request. Pending
rebuilds for the same collection are coalesced. A later rebuild request after
completion schedules another build.

## Viewer recommendation languages

`GET /ether/api/viewers/{id}/recommendation-languages` returns the viewer's
saved original-language preferences as `{"languages":["ko","es"]}`.
`PUT` to the same path replaces the list. Send an empty list to clear it.
Both methods require owner authentication. Ether gives each selected language
the same ranking boost the next time it rebuilds the viewer's recommendations.
