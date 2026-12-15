#!/bin/bash
# whatsapp-mcp SessionStart hook for Claude Code.
#
# Set the binary and store paths before registering this SessionStart hook.
# It checks for a listener on the configured port, not for a valid session.

set -e

BIN="${WHATSAPP_MCP_BIN:-{{PATH_TO_REPO}}/bin/whatsapp-mcp}"
STORE="${WHATSAPP_MCP_STORE:-{{PATH_TO_REPO}}/store}"
ADDR="${WHATSAPP_MCP_ADDR:-127.0.0.1:8765}"
LOG="${WHATSAPP_MCP_LOG:-/tmp/whatsapp-mcp.log}"
DB="$STORE/whatsapp.db"

# Leave any existing listener alone.
if lsof -iTCP:"${ADDR##*:}" -sTCP:LISTEN -t >/dev/null 2>&1; then
    echo "whatsapp-mcp: already listening on $ADDR"
    exit 0
fi

# Start the daemon, detached and fully headless.
nohup "$BIN" -store "$STORE" serve -addr "$ADDR" >>"$LOG" 2>&1 &
disown
echo "whatsapp-mcp: started (pid $!) → $LOG"

# Offer the pairing page if the database is missing or its modification time passes the age check.
if [ ! -f "$DB" ] || [ -n "$(find "$DB" -mtime +18 2>/dev/null)" ]; then
    sleep 1
    if command -v open >/dev/null 2>&1; then
        open "http://$ADDR/pair" 2>/dev/null || true
    elif command -v xdg-open >/dev/null 2>&1; then
        xdg-open "http://$ADDR/pair" 2>/dev/null || true
    else
        echo "whatsapp-mcp: open http://$ADDR/pair in a browser to pair"
    fi
fi
