# mcp-whatsapp

Single Go binary that runs as an HTTP MCP daemon (default `127.0.0.1:8765`) wrapping [whatsmeow](https://github.com/tulir/whatsmeow) to expose a personal WhatsApp account as MCP tools. `whatsapp-mcp serve` tracks WhatsApp events, caches messages locally, serves MCP at `/mcp`, and hosts the pairing UI at `/pair`. MCP clients connect over stateless Streamable HTTP (`server.WithStateLess(true)`; MCP 2026-07-28 and older revisions, no `Mcp-Session-Id`).

## Structure

```text
cmd/whatsapp-mcp/       login, serve, transfer, smoke and healthcheck
internal/client/        whatsmeow client wrapper (send, download, events, history, features)
internal/daemon/        HTTP server, pairing state machine, /pair endpoint
internal/mcp/           mark3labs/mcp-go v1 server + tool registrations
internal/media/         OGG analysis + ffmpeg shell-out
internal/ratelimit/     outbound sends and WhatsApp number lookups
internal/security/      path allowlisting, filename sanitisation, log redaction
internal/store/         SQLite cache + queries + LID resolution + formatters
internal/transcribe/    OpenAI-compatible transcription client
internal/transfer/      optional media transfer adapter and private backend
scripts/mdtest-parity.sh  whatsmeow API drift canary
```

The binary is `bin/whatsapp-mcp`. Data lives under `./store/` (override with `-store DIR`). Keep `messages.db`, `whatsapp.db` (session) and `send-ledger.key` (created on the first keyed send) together. Never reset a live store for testing. Rebuilding loses cache history and duplicate-send protection. See [Last resort: rebuild the local store](README.md#last-resort-rebuild-the-local-store).

## Subcommands

- `login` pairs the device via QR (or `-phone` for a pairing code) and writes the session to `store/whatsapp.db`.
- `serve` starts the HTTP daemon on `127.0.0.1:<port>`, tracks events, serves MCP at `/mcp`, and hosts the pairing UI at `/pair`. It holds `store/.lock` while running and is mutually exclusive with another `serve` instance using the same store directory.
- `transfer` runs the optional media adapter behind an HTTPS reverse proxy. It uses its own MCP endpoint and the private loopback listener enabled by `serve -transfer-addr`.
- `smoke` boot-tests without connecting to WhatsApp. `make smoke` uses a temporary store.
- `healthcheck` probes local daemon readiness.

`serve -read-only` (env `WHATSAPP_MCP_READ_ONLY=1`) excludes WhatsApp mutation tools at registration; direct calls to removed tools are rejected. Downloads and history requests remain available. Read-only mode alone does not disable `/pair`. When adding a tool, classify it in both `readOnlyToolAccess` (`internal/mcp/tools.go`) and `chatToolPolicy` (`internal/mcp/allowlist.go`). For `chatScoped` tools, also specify the target argument in `chatToolArgs`.

## Testing

```bash
make test          # unit tests
make test-race     # with -race
make e2e           # spawn the binary and speak JSON-RPC over HTTP (both MCP eras; fails if a session ID is minted)
make smoke         # boot-test without connecting to WhatsApp
make vet           # go vet
make lint          # go vet and verify gofmt
```

Fixtures: `internal/store/testdata/seed.sql` seeds three chats and about twelve messages with direct/group, media, `is_from_me`, and LID-originated variants. Store tests use `openTestStore(t)` in `internal/store/testutil_test.go`. Keep tests isolated from a live WhatsApp account.

## whatsmeow upgrade cadence

Check for an upstream update roughly every 30 days:

```bash
make upgrade-check
```

`.github/workflows/ci.yml` runs this weekly. Its `mdtest parity grep` step fails if a method called on `*whatsmeow.Client` disappears upstream. The pinned version is in `go.mod` (`go.mau.fi/whatsmeow`).

## Feature implementation map

Without a chat allowlist, `serve` exposes 45 tools by default and 49 when the four WhatsApp Business label tools are enabled with `serve -enable-labels` or `WHATSAPP_MCP_LABELS=1`. Read-only mode exposes 16 tools by default or 20 when labels are enabled. The label tools are read-only; transcription is excluded from read-only mode because it uploads private audio to another service.

1. **Chat identity and pagination.** `internal/store/lid.go` resolves known `@lid` addresses via `whatsmeow_lid_map`. In `internal/store/queries.go`, `ListChatsIn` pages before loading previews and uses the JID to break ties. `fillChatState` uses the same permitted phone-number and LID addresses for previews and reactions. `ListMessagesPage` uses a cursor with timestamp, message ID and chat JID.
2. **Sending messages.** `internal/client/send.go` checks the send rate and caches acknowledged sends through `persistSent`. A send error can mean WhatsApp received the message. Do not retry automatically. For `send_message`, `internal/client/mentions.go` checks explicit `mentions` against live group membership and the `@digits` tokens in the text.
3. **Disappearing-message timers** — `internal/client/send.go` verifies group settings via `GetGroupInfo` and sets the content's `ContextInfo.Expiration` on text, replies, media (including stickers), polls, contact cards and events. Unverifiable settings refuse the send before media upload. Individual-chat timers are not exposed by whatsmeow's store API.
4. **History sync.** `-full-history` only affects new pairings (`internal/client/pairing_history.go`). `request_sync` uses a real cached message as its anchor: newest by default, oldest or timestamp-based (`internal/client/history.go`). On a sparse, unfiltered first page for one chat, `list_messages` with `backfill: true` requests up to 50 older messages from the oldest anchor, with a shared one-minute cooldown. Results arrive asynchronously. `handleHistorySync` in `internal/client/events.go` stores messages before applying votes, edits and revokes, with votes before revokes.
5. **Reactions, replies, edits, revoke, mark-read, typing, and is-on-WhatsApp** — `internal/client/features.go` wraps the corresponding whatsmeow builders (`BuildReaction`, `BuildEdit`, `BuildRevoke`) or one-shot calls (`MarkRead`, `SendChatPresence`, `IsOnWhatsApp`). Replies and reactions use the rate-limited `sendMessageWithSession`; replies are cached through `persistSent`. Quoted-message context (`internal/client/quote.go`) is captured by `normalizeIncomingMessage` (live and history) and `persistSent` into the nullable `quoted_message_id`, `quoted_chat_jid`, `quoted_sender_jid` and `quoted_text` columns: an oversized or malformed ID or JID is left out rather than truncated, the text is capped at 4 KiB, and an upsert never erases a stored quote or mixes it with a different one. `get_message_context` adds the cached original only within the reply's verified conversation (exact message ID and observed chat, including its known PN/LID alias), or `quoted_message_missing` when the original is unavailable, and errors when the target ID is cached in more than one conversation (a direct chat's LID and phone-number copies count as one, and the phone-number copy is returned); `list_messages` appends one escaped `[reply to ID: …]` annotation to a reply's line. Incoming edits and revokes (live, history sync, and our own via `EditMessage` / `DeleteMessage`) update the cached original in `internal/client/edits.go` + `internal/store/edits.go`: `edited_at` / `revoked_at` columns, only the original sender (or a group admin, for revokes) may change a row, and a revoke only sets `revoked_at` (text and media are kept; the cache never deletes a message). `StoreMessage` upserts so re-delivered messages keep edits and revokes.
6. **Group management** — `internal/client/features_groups.go` wraps `CreateGroup`, `LeaveGroup`, `GetJoinedGroups`, `GetGroupInfo`, `UpdateGroupParticipants`, `SetGroupName`, `SetGroupTopic`, `SetGroupAnnounce`, `SetGroupLocked`, `GetGroupInviteLink`, and `JoinGroupWithLink`. New groups restrict history sharing to admins. Participant changes check live permissions and skip no-op targets. Unless `send_invite=false` or a chat allowlist is active, a privacy-blocked add (`AddRequest`, error 403) sends a `waE2E.GroupInviteMessage` through `checkSendRate` in `internal/client/send.go`; an invite held by the limiter remains `invite_required` with a retry hint. Adds to LID-addressed groups go one participant per request because replies may identify a newcomer only by an unknown LID.
7. **Blocklist** — `internal/client/features_blocklist.go` wraps `GetBlocklist` and `UpdateBlocklist`. Every call fetches the full list; it does not cache a `dhash`. `get_blocklist` retains its `DHash`/`JIDs`/`Contacts` JSON shape; phone numbers come from `BlocklistItem.PN` or fall back to the LID map.
8. **Polls, contact cards, and view-once** — poll and contact-card sends live in `internal/client/features_media.go`; polls and contact cards use `sendMessageWithSession`, and votes use `sendMessage`. All three are rate-limited. vCard 3.0 synthesis is in `internal/client/vcard.go`; `ViewOnce` is plumbed through `SendMediaOptions` in `internal/client/send.go`. `SendPoll` uses `wa.BuildPollCreation` to attach the required `MessageSecret`. Vote ingest and tally are in `internal/client/events.go` (`handlePollVote` decrypts live and history votes; `aggregatedPollVotes` reads the decrypted `PollUpdates` WhatsApp attaches to a history-synced poll; both record through `recordPollVote`, which keys votes by account, not device; `migrateSchema` re-keys device-suffixed votes from older versions) and `internal/store/poll.go`. `pollCreation` reads polls from `PollCreationMessage` and its V2/V3/V5/V6 fields (WhatsApp sends single-answer polls as V3). Encrypted history updates wait in the persistent `pending_poll_votes` inbox for their poll and key, including across chunks and restarts. Replay is owner-scoped; the inbox is capped globally at 1,000 updates with 16 KiB payloads and no expiry, with oldest-first eviction and a warning about incomplete totals. Supplied history keys and PN/LID mappings are stored synchronously before replay, which uses existing events and atomically applies each tally update with its acknowledgement.
   **Stickers.** `internal/client/sticker.go` validates outgoing stickers. Live and history sync cache sticker locators, size and hashes under the `sticker` media kind. The download tool and resource use `MediaImage` encryption and the existing integrity checks. `send_file as_sticker=true` validates a static 512 × 512 WebP up to 100 KiB before upload and caches the sent sticker. Stickers are outside the automatic media archive allowlist.
9. **Presence, privacy, and status message** — `internal/client/features_privacy.go` implements own availability, privacy settings with strict enum validation, and the "About" status message.
10. **Opt-in transcription** — `internal/client/transcribe.go` downloads audio, enforces the actual Ogg/Opus duration limit, and caches transcripts through `internal/store/transcripts.go`. `internal/transcribe` uploads to the configured OpenAI-compatible endpoint, rejects redirects, and requires HTTPS plus `WHATSAPP_MCP_TRANSCRIBE_ALLOW_REMOTE=1` for non-loopback services. The shared Ogg parser rejects malformed streams rather than guessing a duration.
11. **WhatsApp Business labels** — `internal/client/labels.go` persists label edits and chat associations; label handlers run only when the opt-in flag is set. The four read-only tools live in `internal/mcp/tools_labels.go`.
12. **Media retry for expired links** — `internal/client/mediaretry.go`. When `DownloadWithMediaRetry` (the `download_media` tool and media resource reads; plain `Download` never retries) gets HTTP 403/404/410 from the CDN (`whatsmeow.ErrMediaDownloadFailedWith403/404/410`; history-synced media links carry a signed `oe=` expiry), it sends one `SendMediaRetryReceipt` to the account's own phone, built from the cached row (ID, chat, from-me, group sender; in a LID-addressed group, per live `GetGroupInfo`, the cached phone-number sender is mapped back to its LID via the device's `LIDs.GetLIDForPN`), waits up to `defaultMediaRetryTimeout` (30 s) for the matching `*events.MediaRetry`, and decrypts it with `DecryptMediaRetryNotification`. It retries the download once, checks the decrypted payload against the cached length and SHA-256, and only then stores the new direct path (`store.UpdateMediaDirectPath`). Retry responses are matched by message ID and normalized chat JID. Concurrent calls for the same message share one receipt (`mediaRetryRegistry`); a caller's ctx only ends its own wait. On demand only: nothing retries in the background.
13. **Delete for me** — `internal/client/delete_for_me.go` handles `delete_message`'s `scope` (`for_everyone`, the default revoke via `DeleteMessage`, or `for_me`) and returns a `DeleteResult` whose outcome is `refused` (nothing sent), `sent`, or `unknown` (the send call returned an error, so the request may or may not have reached WhatsApp; never retried). A delete for me sends a `deleteMessageForMe` app-state mutation through the `sendAppState` seam (`wa.SendAppState`), built from the exact cached row: index `[deleteMessageForMe, chat, message ID, from-me, participant]`, where the chat is the group JID or, for a direct chat, its LID when the mapping is known and otherwise the phone-number JID, and the participant is the sender for another member's group message and `0` otherwise. The cached sender is a bare user part that may be an unresolved LID, so its server is never assumed: it is proved by a current participant in live `GetGroupInfo` (through the `groupInfo` seam) or, for a former member, by the PN/LID map, and named in the group's addressing mode (LID or phone number); an unproved sender, a missing form or a failed lookup is refused. The timestamp is the cached one and media is never deleted. Uncached or ambiguous targets are refused. Only an accepted send, or an incoming `*events.DeleteForMe`, writes `messages.deleted_for_me_at` and a key-only `deleted_for_me` marker under every known PN/LID chat form (`internal/store/deleted_for_me.go`); `StoreMessage` reads matching markers in the same statement that writes the row, so a later delivery is never visible. Rows are never removed. Hidden rows are filtered from `ListMessages`, `GetMessageContext` and its windows and chat previews, and refused by `GetMediaInfo` (downloads and media resources), `GetPollResults` and `TranscribeAudio` (checked again after a transcript is produced); `last_message_time` ordering, files and transcripts are unchanged. Full-sync delete events are enabled independently of labels. An unresolved direct PN/LID candidate stays hidden even when its mapping arrives late. For the same ID in the opposite namespace, `distinct_alias` (`internal/store/message_db.go`) only lets an unrelated message through when the deletion recorded both forms and the current mapping proves the chats differ. Omitting scope preserves the legacy tool response.
14. **Link previews.** `serve -enable-link-previews` enables automatic previews for `send_message` unless `link_preview: false`. `textMessage` in `internal/client/send.go` combines the preview and mentions. `internal/client/linkpreview.go` fetches the first HTTP(S) URL and optional thumbnail from public addresses only, with same-origin redirects. The linked site receives the path and query. A failed page fetch leaves the text intact. Replies, captions and transfers never trigger previews.
15. **Events.** `internal/mcp/tools_events.go` exposes `create_event` and `list_events`. `internal/client/calendar_event.go` sends a rate-limited invitation with a message secret. `internal/store/calendar_event.go` reads `messages.event_json`, including cancellations but excluding deleted events. The client and store `calendar_event_edits.go` files queue encrypted organiser changes across restarts until the original and key are available (up to 1,000 per account, 16 KiB each). Cancellation wins timestamp ties. RSVP replies are not read.
16. **Read receipts.** The client and store `read_state.go` files record positive evidence in `message_reads` by owner, chat, message, direction and reader. Linked-device receipts and successful local read batches establish `read_by_me` for incoming messages. A recipient receipt establishes `read_by_other` for outgoing messages. `list_messages` and `get_message_context` report `unknown` without evidence, not an unread count.
17. **Reaction state.** `internal/client/events.go` handles live and history reactions. `internal/client/features.go` records our own successful sends. `internal/store/reactions.go` keeps the latest change per reactor and target, including removals. `list_messages` shows counts on the original message. `list_chats.last_incoming_reacted_by_me` reflects only this account’s reaction to the latest incoming message. Removal or a new incoming message resets the flag. Reactions never change `last_is_from_me` or chat order.
18. **Safe text retries.** `internal/client/send_idempotent.go` reserves an optional `client_message_id` per account before fetching a preview, sending or marking messages read. `internal/store/send_attempts.go` and `send_ledger_key.go` persist keyed hashes and outcomes. Identical retries return the recorded outcome without repeating those actions. Changed arguments conflict. An `unknown` outcome is not permission to resend. The limit is 10,000 IDs per account, with no expiry or eviction.
19. **Restricted chats.** `serve -allowed-chats` requires an already paired account. `internal/mcp/allowlist.go` and `resources.go` restrict tool calls, searches and media reads to permitted chats and verified aliases. Account-wide tools, pairing, fallback direct invitations and the transfer listener are unavailable. Permitted groups still expose participants. The local cache still receives all chats.
20. **Business messages and unavailable content.** `internal/client/business.go` extracts readable template, button and list text without caching raw interactive form responses. `internal/client/events.go` ignores phone resend envelopes, and `internal/client/recovery.go` stores a resent message only when it answers a pending request for the same chat, sender and message ID, once; otherwise it is ignored. Automatic phone recovery stays off. `serve -recover-chats` asks the phone for default-type placeholders in the listed chats only: refused in read-only mode, kept inside `-allowed-chats`, never for this account's own, deleted, view-once or disappearing messages, and limited to 5 requests a minute, 30 an hour and 20 pending, each expiring after 10 minutes. Normal sender retries and history sync still work. `internal/client/logger.go` removes identifiers and raw placeholder types from the corresponding warnings.
21. **Media archive.** `serve -archive-media image,audio,video,document` queues selected live and history attachments, even in read-only mode. `internal/client/media_archive.go` and `internal/store/media_archive.go` enforce privacy exclusions, file limits and the persistent archive budget. The worker skips view-once, disappearing, revoked and deleted-for-me media. It never asks the phone to refresh expired links.
22. **Media transfer.** `internal/transfer/adapter.go` offers `create_media_link` and, with approved source hosts and sends enabled, `send_file_from_url`. These tools are separate from the `serve` counts. `internal/transfer/backend.go` authenticates the adapter separately. `internal/transfer/fetch.go` checks HTTPS source hosts, redirects and public addresses before importing files.
23. **Connection and pairing.** `internal/daemon/server.go` serves `/healthz` (running) and `/readyz` (paired and connected). `serve -allow-remote` requires `WHATSAPP_MCP_TOKEN` for `/mcp` and `/pair`. `internal/daemon/pair_flow.go` manages pairing. In `internal/mcp/tools_query.go`, use `get_status` to distinguish an offline device from an unpaired one. Reserve `pairing_status` for authorised setup because it can return a secret QR code.

## MCP tool descriptions and Glama

When adding or changing tool descriptions in `internal/mcp/tools*.go` or `internal/mcp/common.go`, follow these rules:

- Every tool description states its specific purpose, side effects, reversibility, return shape, and when to use it instead of alternatives. Front-load the purpose and keep the description under three sentences where possible.
- Parameter descriptions identify the JID/ID type, constraints, defaults, and group-only requirements. For send targets, reuse `recipientDesc`; for chat-scoped JIDs, reuse `jidDesc`.
- A `recipient` description must say to use phone digits without a `+` prefix. WhatsApp can silently drop messages addressed to `+`-prefixed numbers.
- Use consistent terms: "message", "chat", "recipient", and "JID". Do not repeat what the schema already says.
- Tool-level descriptions are full sentences ending with a period. Argument descriptions are sentence fragments without terminal punctuation.
- Read-only local SQLite tools use `offlineSafePrefix`.
- Avoid descriptions that merely restate a function name or omit side effects, reversibility, return shape, ID/JID guidance, or alternatives. For destructive actions, disclose permanence and whether the effect can be undone.

Keep `glama.json` valid against `https://glama.ai/mcp/schemas/server.json` and list the current maintainers. The existing `Sealjay` maintainer metadata matches the other local MCP servers; do not add fields or maintainers without a concrete reason.

## Git and pull requests

- This repository has no `dev` branch. Start changes from `main` on a feature branch named `feat/<slug>` or `fix-<issue>`, using a worktree under `.claude/worktrees/`.
- Open pull requests against `main`. Squash-merge after the required checks pass, then pull, push, and remove the merged branch and worktree. Do not create a `dev` branch.
- Keep each pull request focused. Use conventional commit messages, consistent with the repository history.
- Run the repository's relevant checks before asking to merge. `make lint` includes `go vet` and formatting; run `make test` for unit tests. Use `make test-race`, `make e2e`, or `make smoke` when the change affects those paths.
- Do not merge or push changes to another contributor's branch without their explicit authorisation.

## Versioning and releases

Git tags determine the server version. There is no source version file to bump. Do not add a competing version authority or bump script.

- `make build` injects `git describe --tags --always --dirty` into `main.Version`. `whatsapp-mcp -version` prints that value.
- `cmd/whatsapp-mcp/main.go` strips a leading `v` for `internal/mcp.Version`. The daemon reports this as `serverInfo.version` in `initialize` or under `_meta["io.modelcontextprotocol/serverInfo"]` in `server/discover`. The MCP protocol revision is independent of the server version.
- Pushing a `v*` tag triggers `.github/workflows/release.yml`. It strips the `v` before building and publishing the container images.

- **PATCH** (`v0.1.x`): bug fixes, dependency updates, and documentation.
- **MINOR** (`v0.x.0`): new tools, features, and other non-breaking changes.
- **MAJOR** (`vX.0.0`): breaking changes to the MCP tool surface, configuration, or store schema that require user action.

While pre-1.0, a minor bump may include breaking changes under SemVer.

After the release changes have merged to `main`, cut a release from a clean, up-to-date `main` checkout. Confirm `git branch --show-current` is `main` before tagging:

1. Determine the bump from commits since the latest tag: breaking changes require major; a new feature or tool requires minor; otherwise use patch. An explicit `major`, `minor`, or `patch` selection overrides automatic classification.
2. Run `make lint` and `make test`; stop if either fails.
3. Create and push the matching `vMAJOR.MINOR.PATCH` tag.
4. Create the GitHub release with generated notes, for example `github-account-route gh release create vX.Y.Z --generate-notes`.
5. Report the version, release URL, and a one-line summary.

Do not push feature work directly to `main`; the pull request flow above lands the release changes before tagging.

## Language

Use British English in prose and American English in code.
