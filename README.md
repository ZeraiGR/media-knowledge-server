# Media Knowledge server

Go API for a private video library, process health (`GET /healthz`) and PostgreSQL readiness (`GET /readyz`). The client transfers video directly to and from S3.

## Private library

Only expose the API through Tailscale Serve and the existing loopback reverse proxy. Serve strips user-supplied identity headers and supplies the signed-in user's login. Do not expose the upstream port to other networks. Configure `MK_OWNER_SHA256` with the lowercase SHA-256 hex of that exact login, plus `MK_BUCKET`, `MK_ACCESS_KEY_ID` and `MK_SECRET_ACCESS_KEY` on the server. With no library configuration the API serves only health checks. The configured API creates `library_videos` on first start.

Native clients send `X-Media-Knowledge: 1` under `/v1/videos` (externally `/api/v1/videos`). POST JSON with `title` and `bytes` for a new ID. Up to 1 GiB the response contains one 15-minute PUT URL. Upload the exact length. Set `format` to `mp4` (default), `mp3`, `m4a` or `wav` and send the corresponding Content-Type `video/mp4`, `audio/mpeg`, `audio/mp4` or `audio/wav`. POST to `/{id}/complete` verifies size, content type and S3 version via HEAD. GET lists confirmed videos and GET `/{id}/play` signs that version for 15 minutes. Keep signed URLs out of logs. Interrupted uploads can leave pending metadata or objects. Retain the source file.

## Chats

The same owner and native client checks apply to `/v1/chats`. GET lists chats.
POST with `title` and `folder` creates a chat. POST to `/{id}` edits it.
POST to `/{id}/remove` moves posts and media, including pending uploads, back to
the default chat in the same transaction. The default chat cannot be removed.

API 0.1.5 accepts POST `/v1/chats/move-folder` with `from`, `to` and the
positive chat `count` shown to the owner. It changes only the owner's folder
labels in one transaction. A count mismatch rolls back with 409. Empty folders
and tab order are separate workspace settings. Renaming uses the same operation.

Existing and legacy uploads belong to the default chat (`library`). New video
requests accept `chatId` and `description`. The video list includes both fields.
POST to `/v1/videos/{id}` with `title` and `description` updates a confirmed
recording and returns the updated list entry. The chat, object version, ID
and byte count stay unchanged. Deploy this API before enabling the pencil
in the client. At startup existing recordings default to `mp4`.
The existing 2048-byte JSON request limit applies. Schema changes are additive.
Back up `library_chats`, `library_videos` and `library_posts` with the database.

## Posts and audio (API 0.1.4)

Use GET `/v1/videos?materials=1` for the combined feed. Without this parameter
only MP4 files are returned for compatibility. Items with format `post`
carry the first 360 characters in `description`. Fetch full Markdown with
GET `/v1/posts/{id}`. POST `/v1/posts` with `chatId`, `title` and `body` creates
a post. POST `/v1/posts/{id}` updates its title and body without changing chats.
These routes require the same owner and client headers. Only post payloads
allow up to 64 KiB of JSON. Post text stays in PostgreSQL.

## Workspace sync (API 0.1.8)

Deploy the server before client 0.1.14. Startup creates library_workspace.
Include it in PostgreSQL backups along with the versioned private bucket.
GET /v1/workspace returns the owner's revision, settings and image versions.
Pass ?since=N for a revision-only reply when unchanged. POST a revision
and a partial settings object (up to 1 MiB). A stale writer gets 409 and
must read again. Keys are profile, folders, chatPins, chatOrder and record.tabs.v1.
Folder moves still use the chat API. Clients include all populated folders.

GET /v1/workspace/{slot} signs the confirmed image version. Slots are profile,
chat-{id} and cover-{id}. POST bytes and previous for a signed PUT to
videos/workspace/ in the same bucket. Send image/png for avatars or image/jpeg
for covers and include the exact length (1 MiB maximum). Repeat the POST with
the S3 version from the PUT response. The API checks HEAD before committing.
Profile removal uses version "removed" and zero bytes. Superseded objects and
versions remain private in storage. Confirm bucket permissions for this prefix
and versioning before rollout. Avoid logging links or workspace data.

## Learning plan (API 0.1.9)

GET /v1/plan returns the owner's revision, ordered queue, history of first
completions and latest reviews (Unix milliseconds), and the current clip catalog.
With ?since=N an unchanged plan returns just its revision. POST revision, queue
and history (up to 1 MiB). A stale writer gets 409 with the current plan.
Material keys use the material ID. A clip uses recordingID:annotationID.
Only existing owner materials and live fragments are returned. Changing a
fragment updates the catalog without resetting progress. Removing a recording,
post or clip invalidates the plan revision. No media bytes enter the plan.

Startup adds plan and plan_revision to library_workspace. Keep that table
in database backups. Deploy the server first. Older clients keep local plans.

## Owner account (API 0.1.10, client 0.1.17)

Startup adds library_accounts and assigns a stable UUID to the configured
owner hash. Include this table with library_workspace in PostgreSQL backups.
Existing profile fields, image versions, media, study data and plan stay in
place. The owner login check applies before the account is returned. The full
GET /v1/workspace response includes account with id, role (owner), login and
optional displayName from Tailscale Serve. The display name is a fallback
only. A saved profile name wins. A legacy POST containing the self label
“Вы” can no longer replace the stored name. Revision-only replies are unchanged.

Clients may echo the UUID in X-Media-Knowledge-Account on API requests.
A mismatched value returns 403. The UUID never grants access. Older clients
can omit it. Keep the existing private ingress and owner configuration.
Deploy this API before the new client. On rollback leave the mapping intact
to preserve the binding on the next upgrade. Do not log account responses.

## Development

Go 1.25.x. Set DATABASE_URL outside Git, then `go run ./cmd/api`. Validate with `go test -race ./...` and `go vet ./...`. Set TEST_DATABASE_URL to a disposable PostgreSQL instance for the metadata integration test.

## Releases

Push a stable `vX.Y.Z` tag. CI checks the code, builds linux/amd64, pushes a GHCR image and deploys its exact digest to the existing VPS over a dedicated SSH key. A release is published after readiness succeeds. Deployment receiver and rollback live in the main infrastructure repository. Rolling back the image retains the library table.

## Project and operations

[Architecture and infrastructure](https://github.com/ZeraiGR/media-knowledge) · [Release and deployment guide](https://github.com/ZeraiGR/media-knowledge/blob/main/docs/infrastructure.md) · [GitHub Project](https://github.com/users/ZeraiGR/projects/1) · [Detailed documentation](https://github.com/ZeraiGR/personal-docs/tree/main/src/content/docs/personal/media-knowledge)

Secrets, private deployment addresses, owner media and local AI models stay outside Git.

## Large recordings (API 0.1.6)

Above 1 GiB, POST /v1/videos initializes a [multipart upload](https://yandex.cloud/en/docs/storage/concepts/multipart)
and returns the recording ID and partSize in bytes. Use POST
`/v1/videos/{id}/parts/{number}` to obtain a 15-minute URL just before each PUT.
Numbers start at 1. Send the exact range length and media type. Supply the PUT
response ETags in order as `{"etags":["...","..."]}` to POST `/{id}/complete`.
Retry confirmation if necessary. The API publishes metadata only after HEAD
confirms the final object size, type and version. POST `/{id}/abort` cancels
an unfinished multipart upload. The API needs permission to start, complete
and abort uploads. Check for abandoned uploads after unexpected shutdowns.
At startup the API replaces the legacy bytes constraint with a positive
size check. Deploy this API before the new client and retain the original file.

## Removing materials (API 0.1.6)

POST `/v1/chats/{id}/materials/posts/{item}/remove` or
`/v1/chats/{id}/materials/videos/{item}/remove` removes one item from its
original chat. The videos route also covers audio. POST `/v1/chats/{id}/clear`
with `{"posts":["post-id"],"videos":["recording-id"]}` removes the entire
confirmed feed, including search results outside the current view. At least
one ID is required. The maximum JSON size is 1 MiB. Any difference in either
ID set rolls back the transaction with 409. Success returns 204. Other chats
and pending uploads remain intact. Clearing works on the default chat too.

Posts are deleted. Recordings retain the object version and a removal timestamp
in PostgreSQL. Removed recordings are excluded from both feeds, playback and
editing. Existing signed links can work until expiry. S3 space is not reclaimed.

## Playback and annotations (API 0.1.7)

GET or POST `/v1/videos/{id}/position` and `/v1/videos/{id}/annotations`
use the same owner boundary as playback. Pending, foreign and removed
recordings return 404. The metadata migration adds columns to
`library_videos` on startup. Both versions start at zero and advance
independently. Send the last observed version with each update. A 409
includes the current snapshot for reconciliation.

Position data has `version`, `ms` and `op`. Use a random 32-character
lowercase hex operation ID for each write and retain it across retries.
Annotations use `version` and the complete `items` array (1 MiB request
limit). Each item needs a unique 32-character lowercase hex `id`, a
`name`, a nonnegative millisecond `ms` value and `tab` (0 note, 1 marker,
2 fragment). Only fragments have an `end`, strictly greater than `ms`.
GET annotations with `?since=version` returns only the version when unchanged.
Deploy the API before the client. No S3 changes are required.

## Private chat invitations and reader progress

The default configuration continues to serve only the owner. For an isolated
test behind the trusted Tailscale Serve proxy, set `MK_READER_ACCESS=1` and
restart the API. Never trust identity headers on an exposed upstream port.
The server advertises the feature through `account.invitations`. Disabling the
flag hides the endpoints and retains grants. Revoke them before re-enabling
if the previous readers should no longer have access.

The owner manages one-chat invitations under `/v1/invitations`. The client
hands the recipient a single-use link. Never log the token. Only the matching
login can preview and accept it within 24 hours. Every reader request checks
the active grant. On revocation already issued S3 links can work for up to
15 minutes. Deleting a chat also removes its grants.

Include `library_invitations` and `library_reader_study` in database backups.
The former stores the recipient login and a digest of a pending token. The
latter stores position and annotations by owner, reader login hash and video.
A new grant for the same login can restore that history. Calls to
`/v1/reader/grants/{grant}/videos/{id}/position` and `/annotations` require
both the current login and the matching grant. A stale write returns 409 and
the current version. Owner data and the learning plan are unaffected.

Run `go test -race -count=1 ./...` with `TEST_DATABASE_URL` pointing only
at disposable PostgreSQL. The CI job starts a separate database for this run.

## Owner transcript sync

Deploy API 0.1.12 before client 0.1.22. Startup adds `transcript` (JSONB) and
`transcript_version` (bigint) to `library_videos`. Include both in PostgreSQL
backups. The owner's catalog advertises nonzero `transcriptVersion` values.
Only the authenticated owner with a matching `X-Media-Knowledge-Account`
can GET or POST `/v1/videos/{id}/transcript` for a ready, active recording.
Reader invitations do not grant access to this text.

GET returns `{version, items}`. POST accepts the same shape with nonempty
`items` of `{ms, name}` and a request limit of 1 MiB. A successful write
returns the new version. HTTP 409 returns the current snapshot for explicit
conflict resolution. Keep transcript bodies out of logs. Speech recognition
runs on the Mac. This API stores only the resulting timed text.

## Clip collections

API v0.1.13 adds `collections` to the owner's existing `/v1/plan` snapshot.
Each entry has a stable 32-character lowercase hex `id`, a nonblank `name`
(up to 120 Unicode code points) and an ordered `clips` list of unique
`recordId:annotationId` references. Missing sources have no playable entry
in the returned clip catalog. Older clients omit collections on write, which
preserves the stored list. An explicit empty list removes all collections.
The existing revision check, ownership boundary and size limit still apply.

API v0.1.14 accepts an optional `resume` reference on a collection. The
reference must belong to that list. An empty string clears the step on
completion. Clients that omit this field keep the last step if still present.
The client only offers playback when the source is available.

## Spaced review schedule (API 0.1.15)

Owner plan snapshots now include an optional `reviews` object keyed by completed
material or clip ID. Each entry has integer `answered` and `due` timestamps in
milliseconds, `days` (0 for a short retry), `ease` in hundredths and `grade`.
The client computes the interval. The server validates bounds and uses the
existing plan revision and transaction to save it. A missing map preserves
existing entries from older clients, an empty map removes schedules. Entries
without owner history or a live source are removed. No background downloads or
notifications are triggered. Deploy before enabling review in clients.
