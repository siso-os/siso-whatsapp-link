#!/bin/bash
# Reopen an agent chat the breaker holds (0.7): the owner's switch, used when the agent has a real job in a group that
# has gone quiet (many posts in a row with no person writing there). Its unanswered run and the day's count start again.
#   deploy/reopen-agent-chat.sh "HOUSE · Øresund Bakery" "one apology card and the new rules, owner approved"
#   deploy/reopen-agent-chat.sh --dry-run "HOUSE · Øresund Bakery"       look the group up and print its numbers only
# The gateway allows one reopen per chat in 24 hours and wants the reason (8 to 200 characters); it keeps when and why.
# A client's "stop the bot" is not lifted by this. The lookup runs on the mini with the API token and keeps only groups
# whose name matches exactly AND that the agent is bound to: WhatsApp lets two groups share a name (an old copy, a test
# group), and before this a second group of the same name made the script refuse the one chat it could have reopened.
# The token never leaves the mini and is never printed. Override the host with WA_HOST=<host>.
set -euo pipefail
DRY=0
[ "${1:-}" = "--dry-run" ] && { DRY=1; shift; }
NAME=${1:?usage: deploy/reopen-agent-chat.sh [--dry-run] "<exact group name>" "<why>"}
WHY=${2:-}
[ "$DRY" = 1 ] || [ -n "$WHY" ] || { echo "a reason is required: deploy/reopen-agent-chat.sh \"<exact group name>\" \"<why>\"" >&2; exit 64; }
HOST=${WA_HOST:-mac-mini}
N64=$(printf %s "$NAME" | base64 | tr -d '\n') # both cross ssh as base64: no quoting surprises with non-ASCII chars like Ø
W64=$(printf %s "$WHY" | base64 | tr -d '\n')
ssh -o ConnectTimeout=10 -o RequestTTY=no -o RemoteCommand=none "$HOST" bash -s -- "$N64" "$DRY" "$W64" <<'REMOTE'
set -euo pipefail
NAME=$(printf %s "$1" | base64 -D); DRY=$2; WHY=$(printf %s "${3:-}" | base64 -D)
D="$HOME/Library/Application Support/siso-whatsapp-link"
T=$(cat "$D/api-token")
M=""; off=0
while :; do
  page=$(curl -sf -m 30 -H "Authorization: Bearer $T" "http://127.0.0.1:5480/chats?archived=1&limit=2000&offset=$off") \
    || { echo "the gateway did not answer /chats" >&2; exit 1; }
  M+=$(printf '%s' "$page" | jq -r --arg n "$NAME" '.chats[] | select(.isGroup and .name == $n) | .jid')$'\n'
  [ "$(printf '%s' "$page" | jq '.chats | length')" -lt 2000 ] && break
  off=$((off + 2000))
done
page=""
M=$(printf '%s' "$M" | grep . || true)
n=$(printf '%s' "$M" | grep -c . || true)
[ "$n" -ge 1 ] || { echo "found no group named exactly \"$NAME\"" >&2; exit 1; }
# Of the groups with that name, the ones the agent is bound to (the keys of /health agentChatState, 0.7).
health=$(curl -sf -m 10 -H "Authorization: Bearer $T" http://127.0.0.1:5480/health) \
  || { echo "the gateway did not answer /health" >&2; exit 1; }
B=$(printf '%s' "$health" | jq -r --arg m "$M" \
  '(.agentChatState // {}) as $s | $m | split("\n") | map(select(length > 0 and $s[.] != null)) | unique | .[]')
health=""
nb=$(printf '%s' "$B" | grep -c . || true)
if [ "$nb" -eq 0 ]; then
  echo "\"$NAME\" is not an agent chat on this gateway (WA_AGENT_CHATS), or the gateway is older than 0.7 ($n group(s) carry the name)" >&2
  exit 1
fi
[ "$nb" -eq 1 ] || { echo "found $nb agent chats named exactly \"$NAME\"; need exactly 1" >&2; exit 1; }
JID=$B
[[ "$JID" =~ ^[0-9-]+@g\.us$ ]] || { echo "the match is not a group jid" >&2; exit 1; }
state() {
  curl -sf -m 10 -H "Authorization: Bearer $T" http://127.0.0.1:5480/health \
    | jq -r --arg j "$JID" '.agentChatState[$j] // empty
        | "unanswered \(.unanswered) of \(.unansweredLimit) · today \(.day) of \(.dayLimit) · held: \(.held // "no")\(if .paused then " · paused by a client (unpause is a separate call)" else "" end)"'
}
now=$(state) || { echo "the gateway did not answer /health" >&2; exit 1; }
[ -n "$now" ] || { echo "\"$NAME\" left the agent chats while this ran; nothing reopened" >&2; exit 1; }
echo "$NAME: $now"
[ "$DRY" = 1 ] && exit 0
body=$(jq -cn --arg w "$WHY" '{why: $w}')
out=$(curl -s -m 15 -o /dev/stdout -w '\n%{http_code}' -X POST -H "Authorization: Bearer $T" -H 'Content-Type: application/json' \
  --data "$body" "http://127.0.0.1:5480/chats/$JID/reopen")
code=${out##*$'\n'}; json=${out%$'\n'*}
if [ "$code" != 200 ]; then
  echo "not reopened ($code): $(printf '%s' "$json" | jq -r '.error // "no reason given"' 2>/dev/null || echo "no reason given")" >&2
  exit 1
fi
echo "reopened: $(state)"
REMOTE
