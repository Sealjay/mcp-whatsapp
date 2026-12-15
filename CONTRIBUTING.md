# Contributing

## Report a problem or propose a change

Open an issue before starting substantial work. Search existing issues first. If one already covers the change, add your evidence there.

- Describe the problem, the result you expected and who needs the change.
- Give the version, mode, steps and observed result needed to reproduce a bug. Use synthetic messages. Remove credentials, QR codes, phone numbers and private store paths from logs.
- State how a reviewer can tell the change works. Separate required outcomes from optional improvements. Use a checklist only for steps someone can finish independently.
- Link related issues rather than copying their requirements. Identify any dependency, blocker or decision that needs an owner.

Report MCP, cache, pairing policy and transfer adapter issues here. Report WhatsApp wire protocol issues to [whatsmeow](https://github.com/tulir/whatsmeow/issues). If you cannot tell which component failed, start here. The [feature map](AGENTS.md#feature-implementation-map) lists the relevant packages.

## Start a branch

Start from `main` in a separate Git worktree. Name your branch `feat/<slug>` or `fix-<issue>`. This repository has no `dev` branch. Keep each pull request to one change and use conventional commit messages.

Match the existing Go style in `cmd/` and `internal/`. Do not commit `.env` files, databases, session state or media.

## Build and test

Install the [build prerequisites](README.md#prerequisites). Run `make check` for the review suite used in CI. It checks formatting, runs `go vet`, tests with the race detector and reports coverage. It also runs HTTP end-to-end tests, starts the binary with a temporary store and checks the pinned whatsmeow APIs.

The checks scan the source directories, not attachments in the local store. The Make test and smoke targets ignore inherited `WHATSAPP_MCP_*` settings. `make login` and `make serve` still use them.

To investigate a failure, run the relevant check on its own:

```bash
make lint          # check formatting and run go vet
make test          # run unit tests; use go test ./internal/store for the cache alone
make test-race     # run tests with the race detector
make e2e           # rebuild the binary and test MCP over HTTP
make smoke         # start the binary without connecting to WhatsApp
make parity        # check tracked APIs without changing the whatsmeow version
```

- **Tools:** check names, schemas and results. Check availability with read-only mode, labels and a chat allowlist. Test the transfer adapter separately: it has its own tools and credentials.
- **Storage:** use temporary stores and synthetic messages. Test an upgrade from an older fixture, then reopen the store. Check that deleting a message for this account hides it from reads without removing its row. Never reset a live store for a test.
- **Dependency updates:** run `make upgrade-check` in a clean feature worktree. Unlike `make parity`, this command updates whatsmeow to `@main`, tidies modules, builds and tests. Review `go.mod` and `go.sum` before committing.

## Submit a pull request

Target `main`. Lead with what changes for the user and why. Link the relevant issue if there is one. State any breaking change, migration step, dependency or remaining risk.

Report which checks passed, failed or did not run. Passing fixture tests does not establish that a change works with a live account. Do not describe a reviewed change as merged or a merged change as deployed.

Maintainers squash-merge after the required checks pass. After merging, update `main` and remove the merged branch and worktree. Do not push to or merge another contributor’s branch without their explicit authorisation.

## Licence

Contributions use the [MIT Licence](LICENSE).
