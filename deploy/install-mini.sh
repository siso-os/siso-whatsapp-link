#!/bin/bash
# Build for the mini (darwin/arm64), copy the binary and the launchd job, (re)load it, and check /healthz and /health.
#   deploy/install-mini.sh            install or upgrade and start (KeepAlive: it runs 24/7)
#   deploy/install-mini.sh --dry-run  check live switches, envAliases and unknown keys; build and change nothing
#   deploy/install-mini.sh --stop     unload the job (the link and the store stay on disk)
# Listens on the mini's loopback and its tailnet address only.
# The switches WA_SEND, WA_READ_RECEIPTS, WA_AGENT_CHATS, WA_REACT_ONLY_CHATS, WA_AGENT_SEND_PER_DAY and WA_AGENT_REACT
# carry over from the running job (else the installed plist, else 0/0/none/none/0/0), so a deploy never silently flips
# sending. WA_REACT_ONLY_CHATS (jids of personal 1:1 chats) lets the agent token only react there (the gateway refuses
# its sends with 403); the reaction works there whatever WA_ALLOW_REACT says. WA_ALLOW_REACT=1 (alias of WA_AGENT_REACT,
# default 0) also lets the agent token react in WA_AGENT_CHATS, the group. Override one by
# setting it: WA_SEND=0 deploy/install-mini.sh (WA_AGENT_CHATS= with nothing unbinds the agent chat;
# WA_AGENT_SEND_PER_DAY=0 drops the old daily cap, leaving the 0.5 runaway breaker; WA_BREAKER_UNANSWERED=20 lets 20 agent
# sends in a row go unanswered before it holds (unset 15, 0 leaves only the burst and duplicate rules)). 0.6 adds
# switches that carry over the same way and are written only when set (an empty WA_QUIET would switch quiet hours off):
# WA_CLIENT_CHATS, WA_PARTNER_OWNED_CHATS, WA_LIVE_FREEZE_CHATS, WA_NO_MONEY_CHATS (jids: full content scan, agency brand,
# release hold, money refusal), WA_CHAT_POLICY (path), WA_RULES_FILE (private rules JSON), WA_QUIET (22:00-07:30 unless set),
# WA_TZ, WA_AGENT_PREFIX, WA_LINK_HOSTS, WA_LIVE_FROZEN (1 while a release hold is active). 0.7 adds two more, carried the same way: WA_PROACTIVE_PER_DAY (unprompted posts one chat
# gets in any 24 h: unset 4, 0 off) and WA_PROACTIVE_UNANSWERED (unprompted posts in a row with nobody writing: unset off).
# Before this a redeploy dropped both and the gateway fell back to its defaults without saying so.
# 0.8 adds WA_AGENT_READ_ALL (1: the agent token reads every chat, personal ones included; it still never writes in a
# personal chat), carried the same way: WA_AGENT_READ_ALL=1 deploy/install-mini.sh turns it on, =0 off.
# WA_REACT_ONLY_CHATS is read for the 403 only: the react bypass is gone. Override the host with WA_HOST=<host>.
# Chat ids are never printed: the script shows how many are bound.
set -euo pipefail
cd "$(dirname "$0")/.."
HOST=${WA_HOST:-mac-mini}
SSH=(ssh -o ConnectTimeout=10 -o RequestTTY=no -o RemoteCommand=none "$HOST")
LABEL=com.siso.whatsapp-link
DRY_RUN=0
if [ "${1:-}" = "--stop" ]; then
  "${SSH[@]}" "launchctl bootout gui/\$(id -u)/$LABEL 2>/dev/null; echo stopped"
  exit 0
elif [ "${1:-}" = "--dry-run" ]; then
  DRY_RUN=1
fi
TSIP=$("${SSH[@]}" '/Applications/Tailscale.app/Contents/MacOS/Tailscale ip -4 2>/dev/null | head -1')
[ -n "$TSIP" ] || { echo "no tailnet address on $HOST" >&2; exit 1; }

# The live switches: the running job's environment block, else the plist on disk. Values only, no secrets live there.
# Also read envAliases from the host's private rules file so legacy switch names carry into the new canonical names.
LIVE=$("${SSH[@]}" bash -s -- "${WA_RULES_FILE:-}" <<'REMOTE'
L=com.siso.whatsapp-link; P="$HOME/Library/LaunchAgents/$L.plist"
EXPLICIT_RULES="${1:-}"
if launchctl print "gui/$(id -u)/$L" >/dev/null 2>&1; then
  echo "source=running"
  launchctl print "gui/$(id -u)/$L" | awk '
    /^\tenvironment = [{]/ { e = 1; next }
    e && /^\t[}]/ { e = 0 }
    e && ($1 == "WA_SEND" || $1 == "WA_READ_RECEIPTS" || $1 == "WA_AGENT_CHATS" || $1 == "WA_REACT_ONLY_CHATS" || $1 == "WA_AGENT_SEND_PER_DAY" || $1 == "WA_AGENT_REACT" || $1 == "WA_BREAKER_UNANSWERED" || $1 == "WA_CLIENT_CHATS" || $1 == "WA_PARTNER_OWNED_CHATS" || $1 == "WA_LIVE_FREEZE_CHATS" || $1 == "WA_NO_MONEY_CHATS" || $1 == "WA_CHAT_POLICY" || $1 == "WA_RULES_FILE" || $1 == "WA_QUIET" || $1 == "WA_TZ" || $1 == "WA_AGENT_PREFIX" || $1 == "WA_LINK_HOSTS" || $1 == "WA_LIVE_FROZEN" || $1 == "WA_PROACTIVE_PER_DAY" || $1 == "WA_PROACTIVE_UNANSWERED" || $1 == "WA_AGENT_READ_ALL" || $1 == "WA_AGENT_ONBOARDING_CHATS") && $2 == "=>" { print $1 "=" $3 }'
  launchctl print "gui/$(id -u)/$L" | awk '
    /^\tenvironment = [{]/ { e = 1; next }
    e && /^\t[}]/ { e = 0 }
    e && $2 == "=>" { print "livekey=" $1; val=$0; sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+=>[[:space:]]*/, "", val); print "liveval:" $1 "=" val }'
elif [ -f "$P" ]; then
  echo "source=plist"
  for k in WA_SEND WA_READ_RECEIPTS WA_AGENT_CHATS WA_REACT_ONLY_CHATS WA_AGENT_SEND_PER_DAY WA_AGENT_REACT WA_BREAKER_UNANSWERED WA_CLIENT_CHATS WA_PARTNER_OWNED_CHATS WA_LIVE_FREEZE_CHATS WA_NO_MONEY_CHATS WA_CHAT_POLICY WA_RULES_FILE WA_QUIET WA_TZ WA_AGENT_PREFIX WA_LINK_HOSTS WA_LIVE_FROZEN WA_PROACTIVE_PER_DAY WA_PROACTIVE_UNANSWERED WA_AGENT_READ_ALL WA_AGENT_ONBOARDING_CHATS; do
    v=$(/usr/libexec/PlistBuddy -c "Print :EnvironmentVariables:$k" "$P" 2>/dev/null) && echo "$k=$v"
  done
  /usr/libexec/PlistBuddy -c "Print :EnvironmentVariables" "$P" 2>/dev/null | awk '
    / = / { k=$1; v=$0; sub(/^[[:space:]]*[^[:space:]]+[[:space:]]*=[[:space:]]*/, "", v); print "livekey=" k; print "liveval:" k "=" v }'
else
  echo "source=none"
fi
RULES="$EXPLICIT_RULES"
if [ -z "$RULES" ]; then
  if [ -f "$HOME/Library/Application Support/siso-whatsapp-link/whatsapp-rules.json" ]; then
    RULES="$HOME/Library/Application Support/siso-whatsapp-link/whatsapp-rules.json"
  else
    RULES="$HOME/.config/siso-secrets/whatsapp-rules.json"
  fi
fi
if [ ! -f "$RULES" ]; then
  echo "rules_error=missing private rules file at $RULES"
elif ! jq -e 'type == "object"' "$RULES" >/dev/null 2>&1; then
  echo "rules_error=invalid JSON in private rules file at $RULES"
else
  echo "rules_ok=$RULES"
  af=$(jq -r '.envAliases.liveFrozen // empty' "$RULES" 2>/dev/null || true)
  ac=$(jq -r '.envAliases.liveFreezeChats // empty' "$RULES" 2>/dev/null || true)
  [ -n "$af" ] && echo "rules_alias_frozen=$af"
  [ -n "$ac" ] && echo "rules_alias_chats=$ac"
fi
REMOTE
)
live() { printf '%s\n' "$LIVE" | sed -n "s/^$1=//p" | head -1; }
liveval() { printf '%s\n' "$LIVE" | sed -n "s/^liveval:$1=//p" | head -1; }

RULES_ERR=$(live rules_error)
if [ -n "$RULES_ERR" ]; then
  echo "refused: $RULES_ERR (every gateway host must have a valid private rules file before deploy)" >&2
  exit 1
fi
ALIAS_FROZEN=$(live rules_alias_frozen)
ALIAS_CHATS=$(live rules_alias_chats)

# Refuse BEFORE building if the live job carries any environment key that is not carried, aliased, or system-owned.
KNOWN_KEYS="WA_SEND WA_READ_RECEIPTS WA_AGENT_CHATS WA_REACT_ONLY_CHATS WA_AGENT_SEND_PER_DAY WA_AGENT_REACT WA_BREAKER_UNANSWERED WA_CLIENT_CHATS WA_PARTNER_OWNED_CHATS WA_LIVE_FREEZE_CHATS WA_NO_MONEY_CHATS WA_CHAT_POLICY WA_RULES_FILE WA_QUIET WA_TZ WA_AGENT_PREFIX WA_LINK_HOSTS WA_LIVE_FROZEN WA_PROACTIVE_PER_DAY WA_PROACTIVE_UNANSWERED WA_AGENT_READ_ALL WA_AGENT_ONBOARDING_CHATS GOMEMLIMIT XPC_SERVICE_NAME"
UNKNOWN_KEYS=""
while IFS= read -r k; do
  [ -n "$k" ] || continue
  found=0
  for known in $KNOWN_KEYS $ALIAS_FROZEN $ALIAS_CHATS; do
    if [ "$k" = "$known" ]; then found=1; break; fi
  done
  if [ "$found" -eq 0 ]; then
    UNKNOWN_KEYS="${UNKNOWN_KEYS:+$UNKNOWN_KEYS }$k"
  fi
done < <(printf '%s\n' "$LIVE" | sed -n 's/^livekey=//p' | sort -u)
if [ -n "$UNKNOWN_KEYS" ]; then
  echo "refused: live job has uncarried env key(s): $UNKNOWN_KEYS" >&2
  echo "add each key to deploy/install-mini.sh, map it under envAliases in whatsapp-rules.json, or remove it from the live plist before deploying" >&2
  exit 1
fi

SRC=$(live source)
SEND=${WA_SEND-$(live WA_SEND)}; SEND=${SEND:-0}
RR=${WA_READ_RECEIPTS-$(live WA_READ_RECEIPTS)}; RR=${RR:-0}
AGENT=${WA_AGENT_CHATS-$(live WA_AGENT_CHATS)}
APD=${WA_AGENT_SEND_PER_DAY-$(live WA_AGENT_SEND_PER_DAY)}; APD=${APD:-0}
RONLY=${WA_REACT_ONLY_CHATS-$(live WA_REACT_ONLY_CHATS)}
REACT=${WA_ALLOW_REACT-${WA_AGENT_REACT-$(live WA_AGENT_REACT)}}; REACT=${REACT:-0}
BU=${WA_BREAKER_UNANSWERED-$(live WA_BREAKER_UNANSWERED)} # unanswered agent sends in a row before the breaker holds: empty 15, 0 off
[[ "$BU" =~ ^[0-9]{0,3}$ ]] || { echo "WA_BREAKER_UNANSWERED must be a whole number, 0 for off (got '$BU')" >&2; exit 1; }
[[ "$APD" =~ ^[0-9]{1,3}$ ]] || { echo "WA_AGENT_SEND_PER_DAY must be a whole number (got '$APD')" >&2; exit 1; }
for v in "$SEND" "$RR" "$REACT"; do
  case "$v" in 0|1) ;; *) echo "WA_SEND, WA_READ_RECEIPTS and WA_AGENT_REACT must be 0 or 1 (got '$v')" >&2; exit 1 ;; esac
done
[[ "$AGENT" =~ ^[0-9A-Za-z@.,_:-]*$ ]] || { echo "WA_AGENT_CHATS must be jids, comma-separated" >&2; exit 1; }
[[ "$RONLY" =~ ^[0-9A-Za-z@.,_:-]*$ ]] || { echo "WA_REACT_ONLY_CHATS must be jids, comma-separated" >&2; exit 1; }
NCHATS=$(printf '%s' "$AGENT" | tr ',' '\n' | grep -c . || true)
NRONLY=$(printf '%s' "$RONLY" | tr ',' '\n' | grep -c . || true)
echo "switches (from $SRC unless set by you): WA_SEND=$SEND WA_READ_RECEIPTS=$RR WA_AGENT_CHATS=<$NCHATS bound> WA_REACT_ONLY_CHATS=<$NRONLY bound> WA_AGENT_SEND_PER_DAY=$APD WA_AGENT_REACT=$REACT WA_BREAKER_UNANSWERED=${BU:-15(default)}"

# Carry legacy alias values into canonical switch names when the canonical switch is unset.
MAPPED_NOTE=""
if [ -z "${WA_LIVE_FROZEN+x}" ] && [ -z "$(live WA_LIVE_FROZEN)" ] && [ -n "$ALIAS_FROZEN" ]; then
  av=$(liveval "$ALIAS_FROZEN")
  if [ -n "$av" ]; then
    WA_LIVE_FROZEN="$av"
    MAPPED_NOTE="$MAPPED_NOTE WA_LIVE_FROZEN=$av(from-alias)"
  fi
fi
if [ -z "${WA_LIVE_FREEZE_CHATS+x}" ] && [ -z "$(live WA_LIVE_FREEZE_CHATS)" ] && [ -n "$ALIAS_CHATS" ]; then
  av=$(liveval "$ALIAS_CHATS")
  if [ -n "$av" ]; then
    WA_LIVE_FREEZE_CHATS="$av"
    an=$(printf '%s' "$av" | tr ',' '\n' | grep -c . || true)
    MAPPED_NOTE="$MAPPED_NOTE WA_LIVE_FREEZE_CHATS=<$an>(from-alias)"
  fi
fi

# The 0.6 and 0.7 switches: each is written into the job only when it has a value (live value, or one you set now).
SAFE_VALUE='^[-0-9A-Za-z@.,_:/ +]*$'
EXTRA=""; CARRIED=""; EXTRA_KEYS=""
for k in WA_CLIENT_CHATS WA_PARTNER_OWNED_CHATS WA_LIVE_FREEZE_CHATS WA_NO_MONEY_CHATS WA_CHAT_POLICY WA_RULES_FILE WA_QUIET WA_TZ WA_AGENT_PREFIX WA_LINK_HOSTS WA_LIVE_FROZEN WA_PROACTIVE_PER_DAY WA_PROACTIVE_UNANSWERED WA_AGENT_READ_ALL WA_AGENT_ONBOARDING_CHATS; do
  v=${!k-$(live "$k")}
  [ -n "$v" ] || continue
  [[ "$v" =~ $SAFE_VALUE ]] || { echo "$k has a character a job setting cannot carry" >&2; exit 1; }
  case "$k" in WA_PROACTIVE_*) # the gateway reads anything else as "unset" and falls back to its default, silently
    [[ "$v" =~ ^[0-9]{1,3}$ ]] || { echo "$k must be a whole number, 0 for off (got '$v')" >&2; exit 1; }
    CARRIED="$CARRIED $k=$v" ;;
  WA_AGENT_READ_ALL)
    [[ "$v" =~ ^[01]$ ]] || { echo "$k must be 0 or 1 (got '$v')" >&2; exit 1; } ;;
  esac
  EXTRA="$EXTRA    <key>$k</key><string>$v</string>"$'\n'
  EXTRA_KEYS="${EXTRA_KEYS:+$EXTRA_KEYS }$k"
done
echo "unprompted-post limits:${CARRIED:- none set (the gateway default: 4 a day per chat, no in-a-row lock)}"
[ -n "$MAPPED_NOTE" ] && echo "mapped legacy aliases:$MAPPED_NOTE"
echo "extra switches carried: ${EXTRA_KEYS:-none}"
if [ "$DRY_RUN" -eq 1 ]; then
  echo "dry run: nothing built, copied or restarted; all live env keys accounted for"
  exit 0
fi

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$tmp/siso-whatsapp-link" .
RHOME=$("${SSH[@]}" 'echo $HOME')
sed -e "s#__HOME__#$RHOME#g" -e "s#__LISTEN__#127.0.0.1:5480,$TSIP:5480#" \
  -e "s#__WA_SEND__#$SEND#" -e "s#__WA_READ_RECEIPTS__#$RR#" -e "s#__WA_AGENT_CHATS__#$AGENT#" -e "s#__WA_REACT_ONLY_CHATS__#$RONLY#" \
  -e "s#__WA_AGENT_SEND_PER_DAY__#$APD#" -e "s#__WA_AGENT_REACT__#$REACT#" -e "s#__WA_BREAKER_UNANSWERED__#$BU#" \
  deploy/com.siso.whatsapp-link.plist > "$tmp/$LABEL.plist.in"
printf '%s' "$EXTRA" > "$tmp/extra"
sed -e '/__EXTRA_ENV__/{r '"$tmp/extra" -e 'd;}' "$tmp/$LABEL.plist.in" > "$tmp/$LABEL.plist"
"${SSH[@]}" 'mkdir -p ~/.local/siso-whatsapp-link ~/Library/LaunchAgents && chmod 700 ~/.local/siso-whatsapp-link'
scp -q -o RequestTTY=no -o RemoteCommand=none "$tmp/siso-whatsapp-link" "$HOST:.local/siso-whatsapp-link/siso-whatsapp-link.new"
scp -q -o RequestTTY=no -o RemoteCommand=none "$tmp/$LABEL.plist" "$HOST:Library/LaunchAgents/$LABEL.plist"
"${SSH[@]}" "set -e; cd ~/.local/siso-whatsapp-link; mv siso-whatsapp-link.new siso-whatsapp-link; \
  launchctl bootout gui/\$(id -u)/$LABEL 2>/dev/null || true; \
  for i in \$(seq 1 40); do launchctl print gui/\$(id -u)/$LABEL >/dev/null 2>&1 || break; sleep 0.5; done; \
  launchctl bootstrap gui/\$(id -u) ~/Library/LaunchAgents/$LABEL.plist; sleep 3; \
  curl -sf -m 5 http://127.0.0.1:5480/healthz && launchctl print gui/\$(id -u)/$LABEL | grep -E '^\s*(state|pid) |WA_' | grep -v -e WA_AGENT_CHATS -e WA_REACT_ONLY_CHATS -e WA_CLIENT_CHATS -e WA_PARTNER_OWNED_CHATS -e WA_LIVE_FREEZE_CHATS -e WA_NO_MONEY_CHATS -e WA_AGENT_ONBOARDING_CHATS"

# The link must come back signed in from session.db. If it does not, stop: re-pairing is the owner's QR scan, not ours.
"${SSH[@]}" bash -s <<'REMOTE'
T=$(cat "$HOME/Library/Application Support/siso-whatsapp-link/api-token")
for i in $(seq 1 15); do
  s=$(curl -sf -m 5 -H "Authorization: Bearer $T" http://127.0.0.1:5480/health \
    | jq -c '{version, state: .link.state, loggedIn: .link.loggedIn, connected: .link.connected, sendEnabled, agentChats: (.agentChats|length), agentBreaker}')
  case "$s" in *'"loggedIn":true'*'"connected":true'*) echo "health: $s"; exit 0 ;; esac
  sleep 2
done
echo "BLOCKED: the link is not signed in and connected after the restart (health: ${s:-no answer}); do not re-pair from here" >&2
exit 1
REMOTE
echo "installed on $HOST, tailnet http://$TSIP:5480"
