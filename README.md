# WhatsApp MCP Server

[![License: MIT](https://img.shields.io/github/license/Sealjay/mcp-whatsapp)](LICENSE)
[![CI](https://github.com/Sealjay/mcp-whatsapp/actions/workflows/ci.yml/badge.svg)](https://github.com/Sealjay/mcp-whatsapp/actions/workflows/ci.yml)
[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-protocol-6366f1)](https://modelcontextprotocol.io/)
[![45 tools](https://img.shields.io/badge/tools-45-blue)](#tools)
[![whatsmeow](https://img.shields.io/badge/whatsmeow-multidevice-25D366?logo=whatsapp&logoColor=white)](https://github.com/tulir/whatsmeow)
[![Sealjay/mcp-whatsapp MCP server](https://glama.ai/mcp/servers/Sealjay/mcp-whatsapp/badges/score.svg?)](https://glama.ai/mcp/servers/Sealjay/mcp-whatsapp)
[![GitHub issues](https://img.shields.io/github/issues/Sealjay/mcp-whatsapp)](https://github.com/Sealjay/mcp-whatsapp/issues)

Use this [MCP](https://modelcontextprotocol.io/) server to search cached conversations, send messages and manage groups through your WhatsApp account. The Go binary uses [whatsmeow](https://github.com/tulir/whatsmeow) to connect to WhatsApp. One daemon maintains the local SQLite cache and serves multiple MCP clients.

Start `whatsapp-mcp serve` to use the default loopback address, `127.0.0.1:8765`. Pair your phone at `/pair` and connect your MCP client to `/mcp`. See [tool availability by mode](#tool-availability-by-mode) before choosing which tools a client can use.

> **Data sharing.** Anything read through MCP tools or resources (messages, contact names, media bytes) is available to your client, which may pass it to its model provider. Transcription uploads audio to the endpoint you configure.

> **Unaffiliated.** This is an independent open-source project. It is not affiliated with, endorsed by, or otherwise associated with Meta Platforms, Inc., WhatsApp, or [whatsmeow](https://github.com/tulir/whatsmeow). "WhatsApp" is a trademark of Meta Platforms, Inc., used here nominatively to describe interoperability.

## Setup

### Prerequisites

- Go 1.26+ to build from source. Use a patched toolchain (at least 1.26.12 or 1.27.5 on those release lines) for the [IDNA fix](https://pkg.go.dev/vuln/GO-2026-7051).
- A C toolchain with CGO enabled for every source build (the SQLite driver needs it).
- Make and Bash to use `make build`. On Windows, or without Make, build directly with Go: see [docs/windows.md](docs/windows.md).
- An MCP client that can reach an HTTP MCP endpoint, directly or through a bridge (Claude Code, Cursor, Claude Desktop and others).
- FFmpeg (_optional_): required only for `send_audio_message` when the input is not already `.ogg` Opus. Without it, use `send_file` to send raw audio.
- Node.js with `npx` (_optional_): only for the Claude Desktop `mcp-remote` bridge below.

### Install

```bash
git clone https://github.com/Sealjay/mcp-whatsapp.git
cd mcp-whatsapp
make build    # writes ./bin/whatsapp-mcp
```

### Pair your phone (first run only)

Start the daemon. It stays up even when unpaired, so `/pair` is available:

```bash
./bin/whatsapp-mcp serve          # listens on 127.0.0.1:8765
```

Leave that terminal running. In another terminal, open the pairing page, or visit the URL in a browser:

```bash
open http://127.0.0.1:8765/pair   # macOS; or visit the URL manually
```

Scan the QR with WhatsApp (*Settings → Linked Devices → Link a Device*). The session persists to `./store/whatsapp.db`. If WhatsApp later ends the session, `/pair` shows a fresh QR.

After pairing, run `./bin/whatsapp-mcp healthcheck` in the second terminal. Exit status 0 means ready, 1 means unavailable or unready, and 2 means invalid arguments.

- **No browser:** `./bin/whatsapp-mcp login` renders the QR in the terminal. Stop `serve` first, because `login` and `serve` cannot share a store.
- **No QR scan:** use the phone-number form on `/pair` (or `login -phone +<international number>`), then type the code into *Link a Device → Link with phone number instead*. The `+` belongs to pairing only; send recipients use digits without `+`.
- **Expired pairing attempt:** WhatsApp closes an unused pairing session once its QR codes run out (about three minutes). Opening `/pair` or requesting a pairing code then starts a new one, at most one every 30 seconds; a `/pair` tab left open does not restart it by itself.
- The `/pair/*` endpoints are CSRF-protected and rate-limited (15 GET/min, 1 reset/min, 3 code requests/min).

#### Full history at pairing

WhatsApp sends history to a linked device while it pairs, and by default the phone sends a recent window. To ask for a full history sync instead, pass `-full-history` (env `WHATSAPP_MCP_FULL_HISTORY=1`) to whichever command does the pairing (`login`, or `serve` when you pair through `/pair`). A flag wins over the variable.

- **New pairings only.** The request travels in the pairing handshake, so an already-linked device gets nothing more; unlink it and pair again.
- **The phone decides** how much it sends, and delivery and completeness are controlled by WhatsApp. A sync can run for a long while after pairing: keep the phone online and `serve` running.
- **Storage.** `messages.db` can grow substantially. By default, media downloads happen on demand.

### Connect your MCP client

`serve` serves MCP at `http://127.0.0.1:8765/mcp` (use your configured host and port if you set `WHATSAPP_MCP_ADDR`). It is stateless (no `Mcp-Session-Id`) and speaks MCP 2026-07-28 as well as older revisions. The daemon outlives client restarts, and multiple clients can share it.

**Claude Code**:

```bash
claude mcp add --transport http --scope project whatsapp http://127.0.0.1:8765/mcp
```

Project scope writes `.mcp.json` in the project. Choose user scope instead if the connection should be available across projects.

**Cursor** ([docs](https://cursor.com/docs/mcp)): add this to `.cursor/mcp.json` in a project or `~/.cursor/mcp.json` globally.

```json
{ "mcpServers": { "whatsapp": { "url": "http://127.0.0.1:8765/mcp" } } }
```

**Claude Desktop** can use a local stdio-to-HTTP bridge ([connecting local servers](https://modelcontextprotocol.io/docs/2026-07-28/develop/connect-local-servers)). Add this to `~/Library/Application Support/Claude/claude_desktop_config.json` (needs Node.js for `npx`):

```json
{ "mcpServers": { "whatsapp": { "command": "npx", "args": ["-y", "mcp-remote", "http://127.0.0.1:8765/mcp"] } } }
```

Restart the client after changing its configuration.

### Check the connection and find messages

1. Call `get_status` to check whether the device is paired and connected.
2. Call `list_chats`. If it returns no chats just after pairing, keep the phone online and the daemon running. WhatsApp may not have delivered the initial history yet.
3. To request older messages, call `request_sync` for a chat with at least one cached message. It needs a connection and cannot fill an empty cache. Call `list_messages` later to check what arrived.

For automatic backfill, call `list_messages` with `backfill: true` and one `chat_jid`. Use the first page without a cursor, sender, search term or time filter. The tool returns cached messages and a backfill status immediately.

If the page is short and the cache has an anchor, the daemon asks your phone for the missing number of messages, up to 50. The page limit defaults to 20 and cannot exceed 100. WhatsApp may return fewer messages. All automatic requests share a one-minute cooldown, including chat aliases and requests whose send outcome is uncertain. Restarting the daemon clears the cooldown. Backfill also works in read-only mode. Without `backfill`, the tool reads the cache without requesting history.

### Remote media transfer (opt-in)

Use `whatsapp-mcp transfer` when an MCP client can handle HTTPS links but cannot access the daemon's files. It serves its own bearer-authenticated MCP endpoint and talks to a separate loopback listener on `serve`. Connect existing MCP clients to their usual endpoint.

Generate two distinct tokens with `openssl rand -hex 32`. Put the backend token in the environment of both processes as `WHATSAPP_MCP_TRANSFER_BACKEND_TOKEN`. Put the public token in the adapter environment as `WHATSAPP_MCP_TRANSFER_TOKEN` and configure it as the MCP client's bearer token.

```bash
./bin/whatsapp-mcp serve -transfer-addr 127.0.0.1:8766
./bin/whatsapp-mcp transfer -origin https://whatsapp-transfer.example.org \
  -source-hosts downloads.example.org
```

Start `serve` first. The adapter listens on `127.0.0.1:8767` by default. Terminate TLS at a reverse proxy and route only `/mcp` and `/media/` to that port. Connect the client to `https://whatsapp-transfer.example.org/mcp`. Keep the private listener on loopback. Run the adapter without permissions to read the daemon's store or media root.

For Nginx, use the following locations in the HTTPS virtual host. Keep the upstream Host on the loopback address for MCP's localhost protection. Disable proxy buffering and ensure load balancers, proxies and request tracing omit media tokens and authorisation headers.

```nginx
location = /mcp {
    proxy_pass http://127.0.0.1:8767;
    proxy_set_header Host 127.0.0.1:8767;
    proxy_read_timeout 245s;
    access_log off;
    error_log /dev/null;
}

location /media/ {
    proxy_pass http://127.0.0.1:8767;
    proxy_set_header Host 127.0.0.1:8767;
    proxy_read_timeout 245s;
    proxy_buffering off;
    proxy_cache off;
    access_log off;
    error_log /dev/null;
}
```

#### Give a client a download link

Call `create_media_link(chat_jid, message_id)` with IDs from `list_messages`. It returns `url`, `expires_at`, `filename` and `size` in bytes. Preparing the link may ask your phone to recover an expired WhatsApp CDN URL.

Give the URL only to the intended importer. Anyone with it can check metadata with `HEAD` or download with `GET` without a bearer token. A range request returns the full attachment. Once a `GET` starts sending bytes, it spends the link, even if the client disconnects.

Create a new link if the old one expires or has been spent. Links last five minutes. Deletion, logout or restarting either process also invalidates them. The adapter allows 128 pending links and two simultaneous downloads.

#### Send an attachment from a URL

Call `send_file_from_url(recipient, source_url, caption?, view_once?, mark_chat_read?)` with a direct HTTPS download URL. The host must match an approved DNS name exactly and use port 443. Each redirect must meet the same rules. All addresses must be public.

The adapter allows three redirects, 30 seconds per fetch, 32 MiB per attachment and two concurrent imports. The daemon charges the send rate limit before the adapter contacts the source. It stages files under its media root and clears interrupted uploads for that store on restart.

If a send stops part-way through, check the chat before trying again. The tool requires approved source hosts and a daemon that permits sends. Restart an adapter started in read-only mode after enabling sends. Omit `-source-hosts` if clients only need download links.

## Tools

### Tool availability by mode

These counts apply to `serve` without a chat allowlist. The transfer adapter has a separate endpoint and tool catalogue.

| Mode | Labels off | Labels on |
|---|---|---|
| Full access (`serve`) | 45 tools | 49 tools |
| Read-only (`serve -read-only`) | 16 tools | 20 tools |

- `transcribe_audio` is always advertised in full-access mode but works only when `WHATSAPP_MCP_TRANSCRIBE_URL` is set. It is excluded from read-only mode because it uploads private audio to another service.
- Read-only mode removes tools that send messages, mark them read, publish presence or change the WhatsApp account. It does not prevent network access. A client can still read permitted cached data and media resources, download files and request history. Downloads, history and label syncs can write to the local cache. Read-only mode alone does not disable pairing or reset at `/pair`.

### Read / query

| Tool | Purpose |
|---|---|
| `search_contacts` | Substring search across cached contact names and phone numbers |
| `list_messages` | Search or page through messages as text with current reaction counts. If `get_message_context` reports an ambiguous ID, search within the right `chat_jid` and check the IDs in the results |
| `list_chats` | List chats with last-message preview and a separate `last_incoming_reacted_by_me` flag; sort by activity or name |
| `get_chat` | Chat metadata by JID |
| `get_message_context` | Look up a known message ID. Returns JSON with surrounding messages and the original it quotes, if available |
| `get_poll_results` | Return the tally for a poll we have cached (includes 0-vote options) |
| `list_events` | List cached WhatsApp events by start time (unfinished ones by default), including edits and marked cancellations received from the organiser; if two updates share a timestamp, cancellation takes priority, otherwise the first update wins. Deleted events and RSVPs are not included |
| `download_media` | Download persisted media to a local path |
| `request_sync` | Ask WhatsApp to backfill history for a chat that already has at least one cached message |
| `transcribe_audio` | Download an audio message, upload it to the configured speech-to-text service, and cache the transcript (opt-in; excluded from read-only mode) |

### Send

For `recipient`, use phone digits without a leading `+`, spaces or punctuation, or a full individual/group JID. The phone-number pairing option has different syntax.

| Tool | Purpose |
|---|---|
| `send_message` | Send a text message to a phone number or JID, with optional group mentions; `link_preview: bool` (default true) applies only when the daemon has [link previews](#link-previews) enabled (off by default) |
| `send_file` | Send image/video/document/raw audio, or send a static WebP sticker with `as_sticker: true`. `view_once: true` applies to image/video/audio |
| `send_audio_message` | Send a voice note (auto-converts via ffmpeg if not `.ogg` Opus); supports `view_once: bool` |
| `send_poll` | Send a poll with a question and 2+ options; `selectable_count` controls how many options a voter may pick. Generates the 32-byte `MessageSecret` required for votes to decrypt |
| `send_poll_vote` | Cast a vote on a previously-seen poll; `options` must match option names exactly |
| `create_event` | Send an event with a name, start time and optional end time, description and location that people can RSVP to; times need an explicit UTC offset and are sent to whole-second precision |
| `send_contact_card` | Send a contact card; synthesises a vCard 3.0 from `name` + `phone`, or pass a raw `vcard` to skip synthesis. Incoming contact cards are stored as text (`[Contact] Name: +phone`) |

To mention group members with `send_message`, pass their full, non-device JIDs in the optional `mentions` array. Use `get_group_info` to find the participants and the group's addressing mode. Each member needs a standalone `@<digits>` token in the message using that mode. For example, in a phone-number-addressed group:

```json
{
  "recipient": "123456@g.us",
  "message": "Thanks, @447700900001!",
  "mentions": ["447700900001@s.whatsapp.net"]
}
```

For a LID-addressed group, use the participant's LID digits in the message token. The array accepts either known JID form, once per member. Invalid or ambiguous mentions return `Success: false` without sending. Omit `mentions` or pass `[]` for ordinary text.

To retry safely, supply a `client_message_id` of 1–128 printable characters. If the connection drops, repeat **the same request with the same ID**. Once reserved, the ID covers the recipient, text, ordered mentions, `mark_chat_read` and `link_preview`. A retry returns the stored result without repeating the send, preview or read receipt. Leave the ID out for the original behaviour.

| `Outcome` | What to do |
| --- | --- |
| `confirmed` | WhatsApp acknowledged the message. `ID` is its WhatsApp message ID, not proof of delivery. |
| `unknown` | The call may still be running or WhatsApp may have received the message. Retry with the same ID to check. Check the chat before using a new ID. |
| `conflict` | You changed a reserved request. Use the original arguments to check its outcome. |
| `refused` | This call did not send a message. Resolve the reported problem. A reserved refusal is final for that ID. |

Each account can reserve 10,000 IDs. Records never expire. At capacity, existing IDs still work but new ones are refused. The retry record stores keyed hashes, the WhatsApp ID and the outcome, not the raw key or text. Sent messages are cached as usual. Back up `send-ledger.key` with `messages.db`. If the key is missing or mismatched, restore the matching pair and restart. A fresh store or an older backup cannot protect against attempts it never recorded.

### WhatsApp Business labels (opt-in)

Enable with `serve -enable-labels` or `WHATSAPP_MCP_LABELS=1`. Label tools are not advertised by default. When enabled, the server captures label changes and performs a one-time full app-state sync; `resync_labels` can refresh the local cache later. All four are read-only tools and are available in read-only mode. Personal accounts normally return an empty list.

| Tool | Purpose |
|---|---|
| `list_labels` | List cached labels with colour and chat counts |
| `list_chats_by_label` | List chats carrying a label by id or name |
| `get_chat_labels` | List labels attached to a chat |
| `resync_labels` | Re-fetch app state to refresh cached labels |

### Message actions

| Tool | Purpose |
|---|---|
| `mark_read` | Mark specific incoming message IDs as read. In groups, send one request per sender |
| `mark_chat_read` | Mark recent incoming messages across senders as read (default 50). Earlier receipts can reach senders even if a later batch fails |
| `send_reaction` | React to a message (empty emoji clears an existing reaction) |
| `send_reply` | Text reply that quotes a prior message |
| `edit_message` | Edit a previously-sent message |
| `delete_message` | Delete a message for everyone (revoke), or only for this account with `scope: for_me` |
| `send_typing` | Set per-chat composing / recording presence |

### Groups

| Tool | Purpose |
|---|---|
| `create_group` | Create a group with a name and initial participants; only admins may share group history |
| `leave_group` | Leave a group |
| `list_groups` | List all groups the user is a member of |
| `get_group_info` | Check the participants and current group settings before making changes |
| `update_group_participants` | Add / remove / promote / demote participants (`action: add\|remove\|promote\|demote`). Checks first that you are an admin; people whose privacy settings block a direct add get a group-invite card in their 1:1 chat (`send_invite`, default true; optional `invite_message` caption) |
| `set_group_name` | Change the group subject |
| `set_group_topic` | Change the group description. You must supply `topic`; use `""` to clear it |
| `set_group_announce` | Admins can choose who can post. Set `announce_only` to `true` for admins only or `false` for everyone |
| `set_group_locked` | Admins can choose who can edit group details. Set `locked` to `true` for admins only or `false` for everyone |
| `get_group_invite_link` | Get the invite link; `reset: true` revokes the previous link first |
| `join_group_with_link` | Join a group via a `chat.whatsapp.com` URL or bare invite code |

### Blocklist

| Tool | Purpose |
|---|---|
| `get_blocklist` | Return the current blocklist (JIDs, usually `@lid`, plus phone numbers where known) |
| `block_contact` | Block a contact by phone number or JID |
| `unblock_contact` | Unblock a contact |

### Privacy / presence / status

| Tool | Purpose |
|---|---|
| `send_presence` | Set own availability (`available` or `unavailable`) — distinct from per-chat `send_typing` |
| `get_privacy_settings` | Current privacy settings as JSON |
| `set_privacy_setting` | Change one privacy setting by `name` + `value` (strict enum validation; invalid combinations are rejected) |
| `set_status_message` | Update the profile "About" text; empty string clears it |

### Admin

| Tool | Purpose |
|---|---|
| `is_on_whatsapp` | Batch-check which phone numbers are registered on WhatsApp |
| `get_status` | Diagnose connection problems without retrieving a linking QR |
| `poll_messages` | Messages in arrival order as JSON, for programs that watch for new ones |
| `pairing_status` | Check `setup_state` during authorised pairing only. Keep the linking QR secret |

### Deferred

Intentionally not exposed yet:

- **`subscribe_presence`** — no persistence layer for presence events, skipped to avoid a dangling tool.
- **Profile photo setter** — upstream whatsmeow doesn't expose a user-level setter.
- **Approval-mode participants, communities, newsletters** — low-use surface, deferred.

### Implementation notes

- **LID resolution:** `@lid` JIDs are normalised to real phone numbers through whatsmeow's LID map, so contact matching works on numbers.
- **Sent-message persistence:** outgoing messages are stored locally after they are sent, so the cached conversation includes your side.
- **Disappearing-message timers:** group text, replies, media, polls and contact cards inherit the group's timer. If the group settings cannot be verified, the send is refused before any media upload. Individual-chat timers are not exposed by whatsmeow. The timer applies to the outgoing WhatsApp message; it does not make this cache purge anything.

## Serve flags and environment

Global flags go **before** the subcommand: `./bin/whatsapp-mcp -store /path/to/store -debug serve`.

- `-store DIR`: directory holding `messages.db`, `whatsapp.db` and `.lock`. The default `./store` is relative to the working directory, so use an absolute path for a service.
- `-debug` (env `WHATSAPP_MCP_DEBUG=1`): verbose logs (see [Debug logging](#debug-logging)).

`serve` flags:

- `-addr host:port` (env `WHATSAPP_MCP_ADDR`, default `127.0.0.1:8765`).
- `-allow-remote`: bind a non-loopback address. Requires `WHATSAPP_MCP_TOKEN`, a bearer token for `/mcp` and `/pair/*`; `serve` exits without it. The flag enables the bind but does not configure TLS. When exposing the daemon beyond loopback, use an HTTPS reverse proxy and keep the daemon's upstream on loopback HTTP.
- `-read-only` (env `WHATSAPP_MCP_READ_ONLY=1`): see [Tool availability by mode](#tool-availability-by-mode). `get_status` reports `read_only`, and MCP instructions report the mode. `-read-only=false` overrides an enabled environment setting; invalid environment values stop startup rather than silently enabling mutation tools.
- `-send-allowed-chats` (env `WHATSAPP_MCP_SEND_ALLOWED_CHATS`): [restrict sending](#restrict-sending-to-chats) without restricting reading.
- `-allowed-chats` (env `WHATSAPP_MCP_ALLOWED_CHATS`): restrict tool calls and media reads to the [permitted chats](#restrict-access-to-chats).
- `-enable-labels` (env `WHATSAPP_MCP_LABELS=1`, default off): enable WhatsApp Business label event capture, one-time initial sync, and four read-only label tools. The flag is set before connecting; it is not changed during a live sync.
- `-full-history` (env `WHATSAPP_MCP_FULL_HISTORY`): ask for a full history sync when pairing through `/pair`. Also accepted by `login` (see [Full history at pairing](#full-history-at-pairing)).
- `-recover-chats` (env `WHATSAPP_MCP_RECOVER_CHATS`): opt in to [unavailable-message recovery](docs/unavailable-messages.md) for specific chats. Leave both unset to keep the existing behaviour: the daemon does not ask the phone to resend unavailable messages, and normal sender retries and history sync continue. Recovery cannot be combined with `-read-only`; if you use `-allowed-chats`, every recovery chat must also be allowed.
- `-enable-link-previews` (env `WHATSAPP_MCP_LINK_PREVIEWS=1`, default off): attach link preview cards to `send_message` text; see [Link previews](#link-previews).

Environment only:

- `WHATSAPP_MCP_PUBLIC_ORIGIN`: optional exact public HTTPS origin for browser clients behind a reverse proxy, for example `https://whatsapp.example.com`. Requires `-allow-remote` and bearer authentication.
- `WHATSAPP_MCP_MEDIA_ROOT`: the allowlist root for user-supplied file paths (see [Sending and receiving files](#sending-and-receiving-files)).
- `WHATSAPP_MCP_TRANSCRIBE_URL`: enables `transcribe_audio`. Base URL of a speech-to-text service that implements the OpenAI-compatible `POST /v1/audio/transcriptions` (a local whisper.cpp or faster-whisper server, LocalAI, or a hosted API). Unset = feature off. Loopback HTTP endpoints are allowed; non-loopback endpoints require HTTPS and explicit opt-in with `WHATSAPP_MCP_TRANSCRIBE_ALLOW_REMOTE=1`. That opt-in sends audio to another service, so use a trusted endpoint. HTTP redirects are refused; configure the final transcription endpoint directly.
  Optional: `WHATSAPP_MCP_TRANSCRIBE_MODEL`, `WHATSAPP_MCP_TRANSCRIBE_LANGUAGE` (ISO 639-1; empty = autodetect), `WHATSAPP_MCP_TRANSCRIBE_TOKEN` (bearer token for the service), `WHATSAPP_MCP_TRANSCRIBE_MAX_SECONDS` (default 600). Ogg/Opus duration is checked before upload; malformed streams are rejected. Other formats rely on the service's duration limit. Transcripts are third-party content and are cached in `messages.db`. The first transcript is reused; changing the model or language affects only messages without a cached transcript.

For remote clients, put an HTTPS reverse proxy in front of the daemon and start its loopback upstream with token authentication:

```bash
WHATSAPP_MCP_TOKEN="$TOKEN" ./bin/whatsapp-mcp serve \
  -addr 127.0.0.1:8765 -allow-remote
```

Set `TOKEN` to your secret bearer token. `-allow-remote` activates token authentication even on loopback; without it, the daemon ignores `WHATSAPP_MCP_TOKEN`. The proxy must forward the `Authorization` header and set the upstream `Host` to `127.0.0.1:8765` (or the authority of your configured loopback listener). For a browser client, set `WHATSAPP_MCP_PUBLIC_ORIGIN` and preserve the incoming `Origin` header. Configure the client to use `https://whatsapp.example.com/mcp` with that bearer token.

For an archive or summarisation client, start with the explicit read-only mode:

```bash
./bin/whatsapp-mcp serve -read-only
```

### Restrict access to chats

Pair the account first. Give `-allowed-chats` a comma-separated list of phone numbers (digits), individual JIDs, LIDs or group JIDs. A supplied list must contain at least one valid chat. You cannot combine this mode with `-transfer-addr`.

- **What clients can read:** list and search tools return only permitted chats, including known phone-number and LID aliases. Group discovery lists only permitted groups. Messages show sender identifiers, not names from the private address book. The daemon still caches all chats.
- **What clients can do:** the daemon refuses other targets. Sender JIDs in replies, reactions and read requests must also be allowed. Backfill requires one verified cached chat address; it refuses ambiguous anchors. Group updates never send fallback direct invitations.
- **What clients cannot use:** account-wide tools, including blocklist, privacy, presence, status-message, group creation, group joining and labels. Unreviewed tools are unavailable. The daemon disables `/pair`, `pairing_status` and automatic re-pairing, even after logout.

### Restrict sending to chats

Give `-send-allowed-chats` the same kind of list to let tools read everything but change only the listed chats. Sends, replies, reactions, edits, deletions, read receipts, typing indicators and group changes are refused for any other chat. Account-wide changes (blocking, privacy, status message, presence, creating or joining groups) are unavailable. `transcribe_audio` is not affected. A supplied list must contain at least one valid chat. You can combine it with `-allowed-chats`, in which case a chat must be on both lists to be changed. You cannot combine it with `-read-only` or `-transfer-addr`.

For a list that changes while the daemon runs, give `-send-allowed-file` (env `WHATSAPP_MCP_SEND_ALLOWED_FILE`) a JSON file of the form `{"allowFrom": ["15550000001@s.whatsapp.net"], "groups": {"120363000000000001@g.us": {}}}`. It is re-read on every check and never written. A missing or invalid file allows nothing. Chats from `-send-allowed-chats` are allowed too. In a container, mount the file's directory rather than the file, so that editors which replace the file keep working.

### Link previews

Off by default: `send_message` sends plain text and fetches nothing. With `-enable-link-previews`, a `send_message` whose text contains an http(s) URL gets a preview card, as on a phone. The daemon fetches the first URL with the User-Agent `whatsapp-mcp link preview`, reads `og:title`, `og:description` and `og:image` (falling back to `<title>` and the meta description) and sends the text with the title, description and a JPEG thumbnail about 100 px wide. YouTube cards are marked as video previews. Short links that redirect across sites, including some `youtu.be` links, are sent as plain text.

- The daemon has five seconds to fetch the page and image. Each response must fit within 1 MiB. The daemon follows at most three same-origin redirects and sends no `Referer` header. It refuses cross-origin redirects and URLs with credentials. It uses no cookies or proxy settings.
- The daemon checks the destination address when it connects, including after a redirect. It refuses non-public addresses.
- If the page fetch fails, the daemon sends the plain text unchanged. If only the image fails, it sends the card without a thumbnail. It decodes JPEG, PNG and GIF images.
- Both the linked site and any separate public thumbnail host chosen by that site see the daemon's IP address. The linked site receives the full request path and query, including any access token. Avoid previews for sensitive or single-use links. With previews enabled, `link_preview: false` sends one message without fetching.

## Sending and receiving files

`WHATSAPP_MCP_MEDIA_ROOT` (default `<store>/uploads/`, created on first run) is the only directory the tools may touch for **user-supplied** send and output paths. The managed download cache lives separately under the store.

- **Sending:** `send_file` and `send_audio_message` take a `media_path` under the root. To send a sticker, call `send_file` with `as_sticker: true` and a static 512 × 512 `.webp` file up to 100 KiB. Leave `caption` empty and `view_once` false. `as_sticker` defaults to false, so a WebP file normally sends as an image.
- **Receiving:** Stickers appear as `sticker` media in message listings and can be downloaded as WebP. `download_media` caches to `<store>/<chat_jid>/<hex(message_id)>/<safe_filename>` (checked against the stored size and SHA-256). An optional `output_path` also writes a separate copy under the root. An existing file there is never replaced: the call succeeds without downloading again if that file already holds this media, and fails otherwise.
- **MCP resource:** `whatsapp://media/{chat_jid}/{message_id}` returns up to 5 MiB of media bytes over MCP, downloading (and, for expired links, asking your phone to re-upload) when needed. Percent-encode the chat JID, including `@` as `%40`. It is available in read-only mode. Use `download_media` with `output_path` for larger files.
- **Expired media links:** if the CDN returns HTTP 403, 404 or 410, `download_media` and `whatsapp://media/…` can request a fresh link from your phone. The daemon waits up to 30 seconds and tries the download once more. It saves the link only after the decrypted file matches the cached size and SHA-256.

Recovery works in read-only mode and only for the message you requested. It does not notify the sender or the chat. Your phone must be online and must still have the file.

Paths outside the root, including symlinks that resolve outside it, are rejected. Anything inside the root is readable and writable by the tools, so keep secrets out.

**Sandboxed clients (Claude Cowork and similar)** cannot read the daemon's cache. Point `WHATSAPP_MCP_MEDIA_ROOT` at a directory the sandbox can read and give the client this instruction:

> When calling the WhatsApp MCP's `download_media`, always pass `output_path` set to a path under your shared workspace. Without it the decrypted file lands only in the daemon's local cache, which is outside your sandbox and unreadable. `output_path` must live under `WHATSAPP_MCP_MEDIA_ROOT` on the daemon side; the basename is yours to pick.

### Archive selected media

Enable automatic archiving on the daemon with a comma-separated list of media types.

```bash
./bin/whatsapp-mcp serve -archive-media image,audio,video,document
```

The worker uses the same verified cache as `download_media`. It queues eligible live and history-sync deliveries, including deliveries received in read-only mode. It skips view-once, disappearing, revoked and delete-for-me media. Cached messages from before opt-in become eligible if WhatsApp delivers them again. Existing downloaded files stay in the cache when you disable archiving or change the list.

The default limits are 64 MiB per file and 1 GiB for the archive. Override them in bytes with `-archive-file-limit` (up to 512 MiB) and `-archive-budget`. The budget counts files added by the worker and its in-flight reservations. Manual downloads are outside the budget. The worker pauses work that exceeds available space and checks for freed space every 30 seconds. The worker publishes files in `<store>/<chat_jid>/<hex(message_id)>/<safe_filename>`, where `download_media` returns their verified paths. To see which files count against the budget, list the worker's recorded paths relative to the store directory. Substitute your own store path if needed.

```bash
sqlite3 -readonly ./store/messages.db "
  SELECT replace(chat_jid, ':', '_') || '/' || lower(hex(message_id)) || '/' || filename
  FROM media_archive_jobs WHERE state = 'archived';"
```

Remove unwanted files from this list to free space, or restart with the same `-store` and a larger budget.

Keep the same `-store` when restarting to preserve the queue and quota accounting. If the daemon stops part-way through a history batch, WhatsApp must deliver that batch again before its incomplete jobs can run. The worker logs aggregate backlog, quota pauses and expired links. It records an expired locator once and retries transient download failures once after five minutes. Use `download_media` to try phone-assisted recovery for a particular expired attachment.

### Message read evidence

`list_messages` shows a `[read_state: …]` annotation per message. `get_message_context` returns the same value in the JSON `read_state` field, including on surrounding messages and the cached quoted message.

- `read_by_me` means the paired account read an incoming message, based on a linked-device read receipt or a read receipt successfully sent by this daemon. Each successful batch from `mark_read`, `mark_chat_read` or a transfer that marks the chat contributes evidence.
- `read_by_other` means at least one other account sent a read receipt for an outgoing message. This also applies in groups.
- `unknown` means this cache lacks positive read evidence. Older or unsynchronised messages and messages with suppressed receipts can all have this state. Treat it as unknown when presenting unread status.

Read evidence survives restarts and can apply to a message cached after the receipt arrived. The tools expose these per-message states without reader identities or unread totals.

### Find chats waiting for a reply

Call `list_chats` with previews enabled (the default). Keep chats with an incoming preview where both `last_is_from_me` and `last_incoming_reacted_by_me` are `false`. A reaction from someone else does not count as your reply. When the cache knows both addresses for the same chat, the preview and flag take messages from both into account.

Reacting to the latest incoming message changes only `last_incoming_reacted_by_me` to `true`. Removing your reaction or receiving a new message resets it to `false`. The flag also works with previews off. Reactions never move a chat up the list or create an extra message.

`list_messages` shows current reaction counts alongside the original message, for example `[reactions: "👍" x2 (you)]`. It marks your emoji without naming the other people. These results reflect the reactions the cache has received.

### Edits and deletions

The cache follows edits and deletions, whether they arrive live, in history sync, or are made through `edit_message` / `delete_message`:

- **Edits** replace the cached text (or media caption) and keep the message's ID and timestamp. `list_messages` marks the row `[edited]` and searches match the new text.
- **Deletions for everyone** mark the row deleted and record when: `list_messages` shows `[deleted <time> UTC]` before the text, and `get_message_context` adds `revoked: true` and `revoked_at`. The cache never removes the message: its text, media fields, poll data and any downloaded copy are kept, and it still matches searches.
- The cache accepts edits and revokes from the original sender. In a group, an admin can also revoke another member’s message. If the original is not in the cache, there is no row to update.
- To continue a `list_messages` page, pass its `next_cursor` value as `cursor`. The cursor records a position by timestamp, message ID and chat JID, not an offset. Edits and revokes do not change that position.

- **Deletions for me** use `delete_message` with `scope: for_me` and apply to the paired account only. The cache keeps the original row, downloaded media and transcript, and hides the message from MCP reads. If a direct-chat deletion could match a message ID under the other PN/LID namespace, the cache hides that candidate too to protect deleted content.
- Leaving out `scope` preserves the original delete-for-everyone response. Explicit scopes report `sent`, `refused`, or `unknown`. For an unknown outcome, check WhatsApp before retrying.

## Running the daemon

Events reach SQLite **only while `serve` runs**. Messages sent while it is stopped reach the cache only if WhatsApp delivers them later, and delivery is controlled by WhatsApp. `request_sync` can ask for older history for one chat that already has a cached message.

Encrypted poll votes received through history sync are saved until the poll and its decryption key are available, even across sync chunks or a restart. Replay is local and does not request more history.

A file lock on `store/.lock` allows one `serve` or `login` process per store. Multiple MCP clients can share that daemon and its WhatsApp session.

Use `/readyz` to check whether the daemon can use WhatsApp. Use `/healthz` to check whether the HTTP server is running.

- `GET /readyz` returns `200 {"ready":true}` when the device is paired and connected. Otherwise it returns `503 {"ready":false}`.
- `GET /healthz` returns `200 {"ok":true}` while the HTTP server is running.
- Neither probe requires authentication, even with `-allow-remote`. They return no account identifiers. Limit network access to the listener if necessary.

For diagnosis, call `get_status`. Its `connection_state` and `connection_state_since` distinguish logout, session replacement, an outdated client, a temporary ban and a failed connection. A keepalive timeout alone does not mean the socket closed. It remains the reported state until the connection recovers or disconnects.

Run `whatsapp-mcp healthcheck` to probe readiness without curl. It uses `WHATSAPP_MCP_ADDR` or `127.0.0.1:8765`; `healthcheck -addr 127.0.0.1:PORT` overrides either. Only loopback and wildcard bind addresses are accepted, and wildcard addresses are probed via loopback. Exit status is 0 for ready, 1 for unavailable or unready, and 2 for invalid arguments. It never opens the store or sends a bearer token.

Choose one way to run the daemon:

- **macOS:** follow the [launchd agent setup steps](docs/launchd/com.sealjay.whatsapp-mcp.plist).
- **Linux:** follow the [systemd user service setup steps](docs/systemd/whatsapp-mcp.service).
- **Claude Code:** set the binary and store paths in a copy of the [startup hook](docs/hooks/setup.sh). Register it as a `SessionStart` hook. Leave the shared daemon running when the editor closes.
- **Manually:** run `./bin/whatsapp-mcp serve`.

**Docker (local access).** The image (`debian:bookworm-slim` plus ffmpeg, a few hundred MB) runs `-store /home/app/store`; persist that volume. This example publishes the host port on loopback only; do not expose it directly on a public interface. For remote clients, use an HTTPS reverse proxy and keep the daemon on loopback HTTP. Pair with a one-off `login` container first, because `login` and a running `serve` cannot share the store lock:

```bash
docker build -t whatsapp-mcp --build-arg VERSION=$(git describe --tags --always) .
docker run --rm -it -v whatsapp-mcp-store:/home/app/store whatsapp-mcp login
TOKEN=$(openssl rand -hex 32); echo "$TOKEN"
docker run -d --name whatsapp-mcp -v whatsapp-mcp-store:/home/app/store \
  -p 127.0.0.1:8765:8765 -e WHATSAPP_MCP_TOKEN="$TOKEN" \
  whatsapp-mcp serve -addr 0.0.0.0:8765 -allow-remote
```

Clients on the host send `Authorization: Bearer $TOKEN`. The daemon listens on the container interface so Docker can forward the port; the host-side mapping restricts access to loopback. Do not use this plain-HTTP setup for remote access. To re-pair, stop the serving container, rerun the `login` container and start it again.

The image includes a readiness `HEALTHCHECK`. Set `WHATSAPP_MCP_ADDR` to the same wildcard or loopback address used by `serve` when changing the port; a `serve -addr` flag is not visible to the separate health-check process. For a daemon bound to a specific non-loopback interface, disable the image health check and monitor the listener externally.

## Limitations

- **Untrusted messages:** an incoming message can contain instructions intended for your assistant. Treat message text as data, not permission to send messages or disclose private information. See [how private data, untrusted content and network access interact](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/).
- **Log redaction is obfuscation:** see [Debug logging](#debug-logging).
- **Unauthenticated probes:** `/healthz` and `/readyz` need no token.
- **Message gaps:** the cache holds only what WhatsApp delivered while `serve` was running or during a sync. It is not a complete archive. See [Running the daemon](#running-the-daemon).
- **Poll history:** pending votes are limited to 1,000 encrypted updates in total, each at most 16 KiB, with no age expiry. When full, the oldest pending update is evicted and a warning is logged. Oversized or evicted votes, history WhatsApp never delivered, and votes discarded by an older release can leave tallies incomplete.
- **One daemon per store:** a second `serve` on the same store is refused. Point extra MCP clients at the same daemon.
- **Windows:** requires CGO and a C compiler. See [docs/windows.md](docs/windows.md).
- **Upstream bounds:** message fetch and send are bounded by what [whatsmeow](https://github.com/tulir/whatsmeow) supports against the WhatsApp web multidevice API.

## Troubleshooting

Check the connection before requesting history:

1. Call `get_status`, or `GET /readyz` (`503` means not paired or disconnected), or run `whatsapp-mcp healthcheck`.
2. If the daemon is unpaired, the logs hint at it and `/pair` shows a QR. Open `http://127.0.0.1:8765/pair` and scan it, or stop `serve` and run `./bin/whatsapp-mcp login`.
3. Once connected, use `request_sync` only for a chat that already has at least one cached message.

Common problems:

- **`another whatsapp-mcp instance is already running`:** only one `serve` or `login` process can hold the store lock. Look for a stray process (`ps aux | rg whatsapp-mcp`), a container, or a service supervisor using the same `-store` directory.
- **QR doesn't display:** the terminal doesn't render half-block Unicode. Try iTerm2, Windows Terminal, or similar, or use `/pair`.
- **Device limit reached:** WhatsApp caps linked devices. Remove one from *Settings → Linked Devices* on your phone.
- **No messages loading:** the initial sync can take several minutes and depends on the phone. Check `get_status`, then use `request_sync` on a chat that has a cached message.
- **`ffmpeg not found`:** `send_audio_message` needs ffmpeg on `PATH` to convert non-Opus audio. Use `send_file` for raw audio instead.
- **Reset from `/pair`:** re-pair the same account to keep its history. To switch accounts, stop the daemon and run it with a fresh `-store` directory. Keep the original directory to return to that account.
- **Upgrading the cache:** stop the daemon and its supervisor and back up the whole `-store` directory privately before starting the new binary. On first open, it migrates `messages.db` in one transaction; a large cache can take longer to open. No re-pairing or manual SQL is needed. If migration fails, keep the store and investigate the error rather than rebuilding it.
- **Rolling back:** do not point an older binary at the migrated directory. Stop the daemon, preserve the newer store separately, and use a copy of the complete pre-upgrade backup with the old binary. That backup cannot protect against duplicate sends made after it was taken; check WhatsApp before retrying any such send.
- **Legacy cache without a recorded owner:** only if prompted, verify that the archive belongs to the saved WhatsApp account, then run `whatsapp-mcp -store DIR login -adopt-legacy-store` and restart `serve`. Adoption records ownership; it is not a schema migration. If ownership is uncertain or the saved session is missing, preserve the directory and use a fresh store.

### Last resort: rebuild the local store

Do this only when nothing above works. It is not a routine fix.

1. Stop the daemon **and** any supervisor (launchd, systemd, Docker restart policy) that would restart it.
2. Work out the actual `-store` directory in use (the default `./store` depends on the working directory).
3. Back up the **whole** store directory privately. It holds your credentials and downloaded media.
4. Understand the cost. Removing `messages.db` loses cached history, transcripts, media metadata and keys, **and all protection against duplicate sends**. Reusing an old `client_message_id` after rebuilding can send a message twice, even if you kept `send-ledger.key`. Removing `whatsapp.db` loses the device identity, so you must pair again.
5. After the backup, remove only the two named database files, `messages.db` and `whatsapp.db`, not the whole directory.
6. Pair again, either with `login` while `serve` is stopped, or with `serve` and `/pair`. `-full-history` applies only to this new pairing.
7. Expect an empty cache and no guarantee of completeness: what comes back is what WhatsApp chooses to send.

### Debug logging

Keep debug logs private. By default, the daemon writes the following to stderr:

- JIDs appear as `…<last-4>`. Whatsmeow’s own log lines show the last five digits (`****00123@s.whatsapp.net`).
- Message bodies, chat and contact names, and filenames appear as `[<length>B: text|url|command]`. Media URLs show only `<scheme>://<host>/…`.
- Error text remains visible. The daemon masks phone-number digits and drops file paths because cache paths can identify the chat.

Use `-debug` or set `WHATSAPP_MCP_DEBUG=1` only when you need message content for diagnosis. Debug logs still mask phone-number-shaped digits (`+12025550123` becomes `****50123`). Someone who knows your contacts can still recognise them.

For Claude Desktop integration issues, see the [MCP troubleshooting guide](https://modelcontextprotocol.io/docs/2026-07-28/develop/connect-local-servers#troubleshooting).

## Architecture

The daemon owns the WhatsApp session and caches events in `messages.db`. The optional transfer adapter runs separately: it calls the daemon’s private loopback backend, not WhatsApp or SQLite directly. See the [package and feature map](AGENTS.md#structure) for implementation details.

## Development

Run `make check` for the review suite. See [how to build and test](CONTRIBUTING.md#build-and-test) for individual checks, fixture guidance and intentional whatsmeow upgrades.

## Acknowledgements

This project started as a fork of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) and has since been rewritten as a single Go binary on top of [whatsmeow](https://github.com/tulir/whatsmeow).

## Licence

MIT Licence — see [LICENSE](LICENSE).
