#!/bin/bash
# Bind an agent chat: add one WhatsApp group to the chats SISO agents may read and post in with the agent token.
#   deploy/bind-agent-chat.sh "HOUSE · Øresund Bakery"             look it up, add it to WA_AGENT_CHATS, reload the job
#   deploy/bind-agent-chat.sh --dry-run "HOUSE · Øresund Bakery"   look it up and say what would change; write nothing
#   deploy/bind-agent-chat.sh --replace "HOUSE · Øresund Bakery"   make it the only agent chat: every other one is unbound
# WA_AGENT_CHATS is a list. A bind adds the group and keeps every chat already bound; a group already bound changes
# nothing. (Until 9 Dec 2026 it set the whole list, so binding a second group silently unbound the others.)
# The lookup runs on the mini with the API token and keeps only groups whose name matches exactly: it prints
# "<jid> <name>" for that one match and fails on none or on more than one. No other chat name or text leaves the mini,
# and the chats already bound show only as a count (a 1:1 chat's id is a phone number).
# It writes only when the plist and the running job list the same chats (if they differ, an edit is waiting for a
# reload: settle that first), keeps the old plist beside it (.bak-<time>-bind), and puts it back if the reloaded
# gateway does not list the new set in /health.
# Override the host with WA_HOST=<host>.
set -euo pipefail
USAGE='usage: deploy/bind-agent-chat.sh [--dry-run] [--replace] "<exact group name>"'
DRY=0; REPLACE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1; shift ;;
    --replace) REPLACE=1; shift ;;
    --) shift; break ;;
    -*) echo "unknown flag $1; $USAGE" >&2; exit 2 ;;
    *) break ;;
  esac
done
NAME=${1:?$USAGE}
HOST=${WA_HOST:-mac-mini}
B64=$(printf %s "$NAME" | base64 | tr -d '\n') # the name crosses ssh as base64: no quoting surprises with non-ASCII chars like Ø
ssh -o ConnectTimeout=10 -o RequestTTY=no -o RemoteCommand=none "$HOST" bash -s -- "$B64" "$DRY" "$REPLACE" <<'REMOTE'
set -euo pipefail
NAME=$(printf %s "$1" | base64 -D); DRY=$2; REPLACE=$3
D="$HOME/Library/Application Support/siso-whatsapp-link"
L=com.siso.whatsapp-link; P="$HOME/Library/LaunchAgents/$L.plist"; U="gui/$(id -u)"
PB=/usr/libexec/PlistBuddy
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
[ "$n" -eq 1 ] || { echo "found $n groups named exactly \"$NAME\"; need exactly 1" >&2; exit 1; }
JID=$M
[[ "$JID" =~ ^[0-9-]+@g\.us$ ]] || { echo "the match is not a group jid" >&2; exit 1; }
echo "$JID $NAME"

# A chat list, one jid a line, each once, in order (the gateway splits on commas and trims the same way).
list() { printf '%s' "$1" | tr ',' '\n' | tr -d ' \t\r' | awk 'NF && !s[$0]++'; }
count() { list "$1" | grep -c . || true; }
same() { [ "$(list "$1" | sort)" = "$(list "$2" | sort)" ]; }
running() {
  launchctl print "$U/$L" 2>/dev/null | awk '/^\tenvironment = [{]/ { e = 1; next } e && /^\t[}]/ { e = 0 }
    e && $1 == "WA_AGENT_CHATS" { print $3; exit }' || true
}
CUR=$($PB -c "Print :EnvironmentVariables:WA_AGENT_CHATS" "$P" 2>/dev/null || true)
RUN=$(running)
same "$CUR" "$RUN" || {
  echo "the plist lists $(count "$CUR") agent chats and the running job $(count "$RUN"): an edit is waiting for a reload; settle that first" >&2
  exit 1
}
NOW=$(count "$CUR")
if [ "$REPLACE" = 1 ]; then NEW=$JID; else NEW="$CUR,$JID"; fi
NEW=$(list "$NEW" | paste -sd, -)
AFTER=$(count "$NEW")
if same "$NEW" "$CUR"; then echo "already bound: $NOW agent chats, nothing to change"; exit 0; fi
if [ "$REPLACE" = 1 ]; then echo "agent chats: $NOW now, $AFTER after (--replace unbinds the others)"
else echo "agent chats: $NOW now, $AFTER after"; fi
[ "$DRY" = 1 ] && { echo "dry run: nothing written"; exit 0; }

B="$P.bak-$(date +%Y%m%d-%H%M%S)-bind"
cp -p "$P" "$B"
$PB -c "Set :EnvironmentVariables:WA_AGENT_CHATS $NEW" "$P" 2>/dev/null \
  || $PB -c "Add :EnvironmentVariables:WA_AGENT_CHATS string $NEW" "$P"
plutil -lint -s "$P" >/dev/null || { cp -p "$B" "$P"; echo "the new plist did not lint; the old one is back, nothing reloaded" >&2; exit 1; }
reload() {
  launchctl bootout "$U/$L" 2>/dev/null || true; sleep 1
  launchctl bootstrap "$U" "$P" 2>/dev/null || { sleep 2; launchctl bootstrap "$U" "$P"; }
}
H=""
health() { # the reloaded gateway's /health, waiting up to 20 s for it to answer
  for _ in $(seq 1 20); do
    H=$(curl -sf -m 3 -H "Authorization: Bearer $T" http://127.0.0.1:5480/health 2>/dev/null) && return 0
    sleep 1
  done
  return 1
}
listed() { same "$(printf '%s' "$H" | jq -r '.agentChats | join(",")')" "$1"; }
if reload && health && listed "$NEW"; then
  echo "bound: $AFTER agent chats (was $NOW); agents may read and post (labelled) in $JID"
  printf '%s' "$H" | jq -r 'if .sendEnabled then "WA_SEND is on" else "WA_SEND is off: no agent can post until it is on" end'
  echo "the old plist is kept as $(basename "$B")"
else
  echo "the reloaded gateway does not list the new set; putting the old plist back" >&2
  cp -p "$B" "$P"
  if reload && health && listed "$CUR"; then echo "rolled back: $NOW agent chats, as before" >&2
  else echo "the rollback did not come up either: look at the mini now (launchctl print $U/$L)" >&2; fi
  exit 1
fi
REMOTE
