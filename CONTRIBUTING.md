# Contributing

## About this project

This repository wraps the [whatsmeow](https://github.com/tulir/whatsmeow) Go library to expose a personal WhatsApp account through an HTTP MCP server. The Go application adds a local SQLite message cache, LID resolution, history sync, and MCP tools.

Wire protocol issues usually belong upstream. The daemon’s pairing lifecycle, cache, tool policies and private transfer protocol belong here. Use the [feature map](AGENTS.md#feature-implementation-map) to find their owners.

## Before you start

- Open an issue before substantial work so the scope can be agreed.
- Keep each pull request focused on one logical change.
- Match the existing Go style in `cmd/` and `internal/`.
- Do not commit `.env` files, databases (`*.db`), session state, or media.
- Start from `main` on a `feat/<slug>` or `fix-<issue>` branch. Use a separate Git worktree so the main checkout stays clean.

## Build and test

Run `make check` for the same lint, race/coverage, HTTP end-to-end, smoke and pinned SDK parity checks used in CI. See the [build prerequisites](README.md#prerequisites). For a shorter feedback loop:

```bash
make test          # unit tests (use go test ./internal/<package> for one package)
make lint          # go vet and a read-only gofmt check
make test-race     # race detector without coverage
make e2e           # rebuild the binary and exercise MCP over HTTP
make smoke         # boot without connecting, using a temporary store
make parity        # check the tracked APIs in the pinned whatsmeow module
```

Do not use or reset a live store to test a refactor. Use temporary directories and synthetic messages. For tool changes, check names, schemas and results as well as which tools are available in read-only, label and chat-allowlist modes. The transfer adapter has its own tool catalogue and credentials. For cache changes, test an upgrade from an older fixture, reopening the store, and visibility after a delete for me; hiding a message must not remove its row.

`make parity` does not update dependencies. `make upgrade-check` **does**: it updates whatsmeow to `@main`, tidies modules, builds and tests. Run it in a clean feature worktree and review `go.mod` and `go.sum` before committing.

## Pull requests

- Open pull requests against `main`; the repository does not use a `dev` branch.
- Describe the user-facing change and its rationale.
- Link the issue it closes, if any.
- Call out breaking changes to MCP tool signatures or the database schema.
- Squash-merge after the required checks pass.

## Upstream issues

- Protocol issues such as authentication failures, message decryption, or presence: [whatsmeow issues](https://github.com/tulir/whatsmeow/issues).
- MCP, storage, or LID-resolution issues: this repository.

If you are unsure where an issue belongs, open an issue here for triage.

## Licence

By contributing, you agree that your contributions will be licensed under the [MIT Licence](LICENSE).
