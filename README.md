# Media Knowledge server

Go API infrastructure shell with process health (`GET /healthz`) and PostgreSQL readiness (`GET /readyz`). Media upload, metadata authorization and synchronization are not implemented yet. VPS never accepts media bytes.

## Development

Go 1.25.x. Set DATABASE_URL outside Git, then `go run ./cmd/api`. Validate with `go test -race ./...` and `go vet ./...`.

## Releases

Push a stable `vX.Y.Z` tag. CI checks the code, builds linux/amd64, pushes a GHCR image and deploys its exact digest to the existing VPS over a dedicated SSH key. A release is published after readiness succeeds. Deployment receiver and rollback live in the main infrastructure repository. Database schema migrations are not implemented yet.

## Project and operations

[Architecture and infrastructure](https://github.com/ZeraiGR/media-knowledge) · [Release and deployment guide](https://github.com/ZeraiGR/media-knowledge/blob/main/docs/infrastructure.md) · [GitHub Project](https://github.com/users/ZeraiGR/projects/1) · [Detailed documentation](https://github.com/ZeraiGR/personal-docs/tree/main/src/content/docs/personal/media-knowledge)

Secrets, private deployment addresses, owner media and local AI models stay outside Git.
