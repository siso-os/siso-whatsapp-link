#!/bin/bash
# Test deploy/bind-agent-chat.sh end to end against stubs: ssh runs the remote part here, and launchctl, PlistBuddy,
# plutil and curl are fakes over a temp dir (the "plist" is a key=value file). No real host, plist or gateway is touched.
#   deploy/bind-agent-chat.test.sh [script]     needs bash and jq; exit 0 when every case passes
set -u
SCRIPT=${1:-$(cd "$(dirname "$0")" && pwd)/bind-agent-chat.sh}
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
STUB=$W/stubs; mkdir -p "$STUB"
cat > "$STUB/ssh" <<'EOF'
#!/bin/bash
while [ "$1" = "-o" ]; do shift 2; done
shift # the host
sed "s#/usr/libexec/PlistBuddy#$STUB/PlistBuddy#" | "$@"
EOF
cat > "$STUB/base64" <<'EOF'
#!/bin/bash
PATH=${PATH#*:} # the real one, after this stub
if [ "${1:-}" = "-D" ]; then exec base64 --decode; fi
exec base64 "$@"
EOF
printf '#!/bin/bash\nexit 0\n' > "$STUB/sleep"
printf '#!/bin/bash\n[ "${FAIL_LINT:-0}" = 1 ] && exit 1; exit 0\n' > "$STUB/plutil"
cat > "$STUB/PlistBuddy" <<'EOF'
#!/bin/bash
[ "$1" = "-c" ] || exit 9
f=$3; set -- $2; k=${2#:EnvironmentVariables:}
case "$1" in
  Print) grep -q "^$k=" "$f" || { echo "Print: Entry, \"$2\", Does Not Exist" >&2; exit 1; }; sed -n "s/^$k=//p" "$f" ;;
  Set) grep -q "^$k=" "$f" || { echo "Set: Entry, \"$2\", Does Not Exist" >&2; exit 1; }
    grep -v "^$k=" "$f" > "$f.new"; echo "$k=$3" >> "$f.new"; mv "$f.new" "$f" ;;
  Add) [ "$3" = string ] || exit 8; echo "$k=$4" >> "$f" ;;
  *) exit 7 ;;
esac
EOF
cat > "$STUB/launchctl" <<'EOF'
#!/bin/bash
case "$1" in
  print) [ -f "$STATE/loaded" ] || exit 113
    printf 'com.siso.whatsapp-link = {\n\tactive count = 1\n\tenvironment = {\n\t\tWA_SEND => 1\n'
    [ -s "$STATE/running" ] && printf '\t\tWA_AGENT_CHATS => %s\n' "$(cat "$STATE/running")"
    printf '\t}\n\tstate = running\n\tinherited environment = {\n\t\tWA_AGENT_CHATS => decoy\n\t}\n}\n' ;;
  bootout) rm -f "$STATE/loaded" ;;
  bootstrap) # BROKEN_BOOT=1: the first start comes up with the old list, as if it never read the new plist
    if [ "${BROKEN_BOOT:-0}" = 1 ] && [ ! -f "$STATE/broke-once" ]; then touch "$STATE/broke-once" "$STATE/loaded"; exit 0; fi
    sed -n 's/^WA_AGENT_CHATS=//p' "$3" > "$STATE/running"; touch "$STATE/loaded" ;;
esac
EOF
cat > "$STUB/curl" <<'EOF'
#!/bin/bash
url="${@: -1}"
case "$url" in
  *"/chats?"*) cat "$STATE/chats.json" ;;
  */health) [ -f "$STATE/loaded" ] || exit 7
    jq -cn --arg l "$(cat "$STATE/running" 2>/dev/null)" '{sendEnabled: true, agentChats: ($l | split(",") | map(select(. != "")))}' ;;
  *) exit 22 ;;
esac
EOF
chmod +x "$STUB"/*

G1=120363000000000001@g.us; G4=120363000000000004@g.us; G5=120363000000000005@g.us
DM=447700900111@s.whatsapp.net # a 1:1 chat's id is a phone number: it must never be printed
pass=0; fail=0
ok() {
  if eval "$2"; then pass=$((pass + 1)); else fail=$((fail + 1)); echo "FAIL [$CASE] $1: $(tr '\n' '|' <<<"$OUT")"; fi
}
fresh() { # $1 the plist's WA_AGENT_CHATS ("-": no key), $2 the running job's
  ST=$(mktemp -d "$W/st.XXXX"); local A="$ST/home/Library/Application Support/siso-whatsapp-link"
  mkdir -p "$A" "$ST/home/Library/LaunchAgents"; echo tok > "$A/api-token"
  P="$ST/home/Library/LaunchAgents/com.siso.whatsapp-link.plist"
  { echo WA_SEND=1; [ "$1" = - ] || echo "WA_AGENT_CHATS=$1"; } > "$P"
  printf '%s' "$2" > "$ST/running"; touch "$ST/loaded"
  cat > "$ST/chats.json" <<J
{"chats":[{"jid":"$G1","name":"North Group","isGroup":true},
{"jid":"120363000000000002@g.us","name":"Dup","isGroup":true},{"jid":"120363000000000003@g.us","name":"Dup","isGroup":true},
{"jid":"447700900000@s.whatsapp.net","name":"North Group","isGroup":false},
{"jid":"$G4","name":"HOUSE · Øresund Bakery","isGroup":true},{"jid":"$G5","name":"Other","isGroup":true}]}
J
}
run() { # extra env as arguments; the case's arguments in ARGS
  OUT=$(env PATH="$STUB:$PATH" STUB="$STUB" STATE="$ST" HOME="$ST/home" WA_HOST=stub "$@" bash "$SCRIPT" "${ARGS[@]}" 2>&1)
  # shellcheck disable=SC2034 # RC is read inside ok's eval
  RC=$?
}
plistv() { sed -n 's/^WA_AGENT_CHATS=//p' "$P"; }
baks() { local n=0 f; for f in "$ST/home/Library/LaunchAgents/"*.bak-*-bind; do [ -e "$f" ] && n=$((n + 1)); done; echo "$n"; }

CASE=append; fresh "$G4,$DM" "$G4,$DM"; ARGS=("North Group"); run
ok "exit 0" '[ $RC = 0 ]'; ok "prints the one match" 'grep -qx "$G1 North Group" <<<"$OUT"'
ok "counts" 'grep -q "agent chats: 2 now, 3 after" <<<"$OUT"'; ok "bound line" 'grep -q "^bound: 3 agent chats (was 2)" <<<"$OUT"'
ok "keeps the others and appends" '[ "$(plistv)" = "$G4,$DM,$G1" ]'; ok "the job runs it" '[ "$(cat "$ST/running")" = "$G4,$DM,$G1" ]'
ok "one backup" '[ "$(baks)" = 1 ]'; ok "never prints a 1:1 id" '! grep -q 447700900 <<<"$OUT"'
ok "says WA_SEND" 'grep -q "WA_SEND is on" <<<"$OUT"'

CASE=again; run
ok "exit 0" '[ $RC = 0 ]'; ok "already bound" 'grep -q "already bound: 3 agent chats, nothing to change" <<<"$OUT"'
ok "no second backup" '[ "$(baks)" = 1 ]'; ok "plist unchanged" '[ "$(plistv)" = "$G4,$DM,$G1" ]'

CASE=dry-run; ARGS=(--dry-run "Other"); run
ok "exit 0" '[ $RC = 0 ]'; ok "counts" 'grep -q "agent chats: 3 now, 4 after" <<<"$OUT"'
ok "says dry" 'grep -q "dry run: nothing written" <<<"$OUT"'; ok "plist unchanged" '[ "$(plistv)" = "$G4,$DM,$G1" ]'
ok "no backup" '[ "$(baks)" = 1 ]'

CASE=replace; ARGS=(--replace "Other"); run
ok "exit 0" '[ $RC = 0 ]'; ok "says so" 'grep -q "agent chats: 3 now, 1 after (--replace unbinds the others)" <<<"$OUT"'
ok "only it in the plist" '[ "$(plistv)" = "$G5" ]'; ok "only it running" '[ "$(cat "$ST/running")" = "$G5" ]'

CASE=flags-any-order; fresh "$G4" "$G4"; ARGS=(--replace --dry-run "Other"); run
ok "exit 0" '[ $RC = 0 ]'; ok "dry" 'grep -q "dry run: nothing written" <<<"$OUT"'; ok "untouched" '[ "$(plistv)" = "$G4" ]'

CASE=plist-differs-from-job; fresh "$G4,$DM" "$G4"; ARGS=("North Group"); run
ok "exit 1" '[ $RC = 1 ]'; ok "explains" 'grep -q "the plist lists 2 agent chats and the running job 1" <<<"$OUT"'
ok "untouched" '[ "$(plistv)" = "$G4,$DM" ]'; ok "no backup" '[ "$(baks)" = 0 ]'

CASE=same-set-other-order; fresh "$DM, $G4" "$G4,$DM"; ARGS=("North Group"); run
ok "exit 0" '[ $RC = 0 ]'; ok "appends" '[ "$(plistv)" = "$DM,$G4,$G1" ]'

CASE=none-bound-yet; fresh - ""; ARGS=("North Group"); run
ok "exit 0" '[ $RC = 0 ]'; ok "0 to 1" 'grep -q "agent chats: 0 now, 1 after" <<<"$OUT"'; ok "adds the key" '[ "$(plistv)" = "$G1" ]'

CASE=rollback; fresh "$G4" "$G4"; ARGS=("North Group"); run BROKEN_BOOT=1
ok "exit 1" '[ $RC = 1 ]'; ok "puts it back" 'grep -q "putting the old plist back" <<<"$OUT"'
ok "rolled back" 'grep -q "rolled back: 1 agent chats, as before" <<<"$OUT"'
ok "plist restored" '[ "$(plistv)" = "$G4" ]'; ok "job restored" '[ "$(cat "$ST/running")" = "$G4" ]'

CASE=bad-plist; fresh "$G4" "$G4"; ARGS=("North Group"); run FAIL_LINT=1
ok "exit 1" '[ $RC = 1 ]'; ok "says lint" 'grep -q "did not lint" <<<"$OUT"'; ok "restored" '[ "$(plistv)" = "$G4" ]'

CASE=no-match; fresh "$G4" "$G4"; ARGS=("Nope"); run
ok "exit 1" '[ $RC = 1 ]'; ok "found 0" 'grep -q "found 0 groups named exactly" <<<"$OUT"'
CASE=two-match; ARGS=("Dup"); run
ok "exit 1" '[ $RC = 1 ]'; ok "found 2" 'grep -q "found 2 groups named exactly" <<<"$OUT"'
CASE=unicode-name; ARGS=("HOUSE · Øresund Bakery"); run
ok "exit 0" '[ $RC = 0 ]'; ok "already bound" 'grep -q "already bound: 1 agent chats" <<<"$OUT"'
CASE=unknown-flag; ARGS=(--force "North Group"); run
ok "exit 2" '[ $RC = 2 ]'; ok "names it" 'grep -q "unknown flag --force" <<<"$OUT"'
CASE=no-name; ARGS=(); run
ok "fails" '[ $RC != 0 ]'; ok "usage" 'grep -q "usage:" <<<"$OUT"'

echo "bind-agent-chat: $pass passed, $fail failed"
[ "$fail" = 0 ]
