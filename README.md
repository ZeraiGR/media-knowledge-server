# Media Knowledge server

Go API for a private video library, process health (`GET /healthz`) and PostgreSQL readiness (`GET /readyz`). The client transfers video directly to and from S3.

## Private library

Only expose the API through Tailscale Serve and the existing loopback reverse proxy. Serve strips user-supplied identity headers and supplies the signed-in user's login. Do not expose the upstream port to other networks. Configure `MK_OWNER_SHA256` with the lowercase SHA-256 hex of that exact login, plus `MK_BUCKET`, `MK_ACCESS_KEY_ID` and `MK_SECRET_ACCESS_KEY` on the server. With no library configuration the API serves only health checks. The configured API creates `library_videos` on first start.

Native clients send `X-Media-Knowledge: 1` under `/v1/videos` (externally `/api/v1/videos`). POST JSON with `title` and `bytes` for a new ID and a 15-minute PUT URL. Upload the exact length as `video/mp4` (1 GiB maximum). POST to `/{id}/complete` verifies size, content type and S3 version via HEAD. GET lists confirmed videos and GET `/{id}/play` signs that version for 15 minutes. Keep signed URLs out of logs. Interrupted uploads can leave pending metadata or objects. Retain the source file.

## Chats

The same owner and native client checks apply to `/v1/chats`. GET lists chats.
POST with `title` and `folder` creates a chat. POST to `/{id}` edits it.
POST to `/{id}/remove` moves its videos, including pending uploads, back to
the default chat in the same transaction. The default chat cannot be removed.

Existing and legacy uploads belong to the default chat (`library`). New video
requests accept `chatId` and `description`. The video list includes both fields.
POST to `/v1/videos/{id}` with `title` and `description` updates a confirmed
recording and returns the updated list entry. The chat, object version, ID
and byte count stay unchanged. Deploy this API before enabling the pencil
in the client. No schema migration is required.
The existing 2048-byte JSON request limit applies. Schema changes are additive.
Back up both `library_chats` and `library_videos` with the database.

## Development

Go 1.25.x. Set DATABASE_URL outside Git, then `go run ./cmd/api`. Validate with `go test -race ./...` and `go vet ./...`. Set TEST_DATABASE_URL to a disposable PostgreSQL instance for the metadata integration test.

## Releases

Push a stable `vX.Y.Z` tag. CI checks the code, builds linux/amd64, pushes a GHCR image and deploys its exact digest to the existing VPS over a dedicated SSH key. A release is published after readiness succeeds. Deployment receiver and rollback live in the main infrastructure repository. Rolling back the image retains the library table.

## Project and operations

[Architecture and infrastructure](https://github.com/ZeraiGR/media-knowledge) · [Release and deployment guide](https://github.com/ZeraiGR/media-knowledge/blob/main/docs/infrastructure.md) · [GitHub Project](https://github.com/users/ZeraiGR/projects/1) · [Detailed documentation](https://github.com/ZeraiGR/personal-docs/tree/main/src/content/docs/personal/media-knowledge)

Secrets, private deployment addresses, owner media and local AI models stay outside Git.
