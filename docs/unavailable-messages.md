# Recover unavailable messages

WhatsApp can deliver a message to a linked device as an “unavailable” placeholder with no content. This can happen with messages from accounts on the WhatsApp Business Platform. By default, the daemon does not ask your phone for the missing content and ignores unsolicited placeholder resends. You do not need to change your configuration when upgrading. Normal sender retries and history sync are independent of this setting.

To ask your phone to resend **new placeholders in selected chats**, list those chats when starting the daemon. For example, replace the sample number with the chat you want to recover:

```sh
./bin/whatsapp-mcp serve -recover-chats 447700900321
```

Alternatively, set `WHATSAPP_MCP_RECOVER_CHATS`. Both accept a comma-separated list of phone numbers, individual JIDs, LIDs or group JIDs. A direct chat matches its known phone-number and LID forms. To turn recovery off, remove the flag, unset the environment variable and restart `serve`. This stops future requests; it does not remove messages already recovered.

- **Chat access:** requests go to your own phone. Recovery is refused in `-read-only` mode. If `-allowed-chats` is set, every recovery chat must also be on that list.
- **Eligible messages:** only default-type placeholders are requested, never view-once or sender-drop placeholders, your own messages or messages known to be deleted. For a group, the daemon first verifies that disappearing messages are off.
- **Limits:** the daemon reserves at most 5 requests a minute, 30 an hour and 20 pending. Requests expire after 10 minutes. A reply is cached only once and only if the chat, sender and message ID match the pending request. Late replies, deleted, disappearing (including business messages), view-once, edited and protocol messages are discarded. Logs report the outcome without message IDs or placeholder types.
