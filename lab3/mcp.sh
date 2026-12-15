#!/bin/bash
# Minimal MCP (Streamable HTTP) client for x-ray: initialize -> initialized -> tools/list | tools/call.
# The bearer token comes from $TOKEN and is never printed.
# usage: TOKEN=... mcp.sh <url> list | call <tool> '<json-args>'
set -euo pipefail
URL=$1; CMD=$2
H=(-H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream')
hdr=$(mktemp)
curl -s -D "$hdr" -o /dev/null "$URL" "${H[@]}" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"lab3","version":"0"}}}'
head -1 "$hdr" >&2
SID=$(grep -i '^mcp-session-id:' "$hdr" | cut -d' ' -f2 | tr -d '\r' || true); rm -f "$hdr"
[ -n "$SID" ] && H+=(-H "Mcp-Session-Id: $SID")
curl -s -o /dev/null "$URL" "${H[@]}" -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
if [ "$CMD" = list ]; then
  BODY='{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
else
  BODY="{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"$3\",\"arguments\":${4:-{\}}}}"
fi
curl -s "$URL" "${H[@]}" -d "$BODY" | sed -n 's/^data: //p;/^{/p'
