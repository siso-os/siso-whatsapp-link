#!/bin/sh
# Install siso-wa, the agents' WhatsApp CLI (apps/whatsapp-link/cli/siso-wa.mjs), on this machine, outside every git lane.
#
#   sh deploy/install-cli.sh                 install the siso-wa.mjs of this checkout (../cli/siso-wa.mjs)
#   sh deploy/install-cli.sh --file <path>   install that file. On another machine, with nothing checked out there:
#                                              ssh <host> 'sh -s -- --file <its siso-wa.mjs>' < deploy/install-cli.sh
#   sh deploy/install-cli.sh --check         say what is installed and what the launcher runs; change nothing
#                                              (exit 1 when the launcher does not run the installed copy)
#
# It puts the one file at ~/.local/lib/siso-wa/siso-wa.mjs (the copy before it at siso-wa.prev.mjs), where it came
# from in ~/.local/lib/siso-wa/SOURCE, and writes ~/.local/bin/siso-wa to run it (the launcher before it at
# ~/.local/lib/siso-wa/launcher.prev). Each file is written beside its place and renamed in, so a post that starts
# during an install runs the old copy or the new one, never half of one. The new copy must parse and answer --help
# before it replaces anything; after, the launcher must answer --help, or the old copy and launcher are put back.
# The CLI reads its config (~/.config/siso-secrets/whatsapp-agent.env) and, on any machine that sends to a client chat,
# its private rules file (~/.config/siso-secrets/whatsapp-rules.json, mode 0600; override with WA_RULES_FILE).
#
# Why (9 Dec 2026): siso-wa ran from a temporary git lane that was later removed, breaking every read and post until it
# was restored. A lane is a workspace that cleanups may remove; an installed tool lives outside one.
set -eu

LIB="$HOME/.local/lib/siso-wa"
BIN="$HOME/.local/bin"
die() { echo "install-cli: $*" >&2; exit 1; }
sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -c1-64; else shasum -a 256 "$1" | cut -c1-64; fi; }
# The node the launcher will use: ~/.local/bin/node when there is one (the Mac mini), else node on PATH (the laptop).
node_bin() { if [ -x "$BIN/node" ]; then echo "$BIN/node"; else command -v node || true; fi; }
answers_help() { "$@" --help 2>/dev/null | grep -q '^usage: siso-wa'; }

src="" check=0
while [ $# -gt 0 ]; do
  case "$1" in
    --file) [ $# -ge 2 ] || die "--file needs a path"; src=$2; shift 2 ;;
    --check) check=1; shift ;;
    *) die "unknown argument: $1 (use --file <path> or --check)" ;;
  esac
done

if [ "$check" = 1 ]; then
  if [ -f "$LIB/SOURCE" ]; then echo "installed: $(cat "$LIB/SOURCE")"; else echo "installed: nothing in $LIB"; fi
  if [ ! -f "$BIN/siso-wa" ]; then echo "launcher: missing ($BIN/siso-wa)"; exit 1; fi
  runs=$(sed -n 's/^exec .*"\([^"]*\.mjs\)".*/\1/p' "$BIN/siso-wa" | tail -n 1)
  case "$runs" in
    '$HOME/.local/lib/siso-wa/siso-wa.mjs'|"$LIB/siso-wa.mjs") echo "launcher: runs the installed copy" ;;
    *) echo "launcher: runs ${runs:-something else}, not the installed copy"; exit 1 ;;
  esac
  [ -f "$LIB/siso-wa.mjs" ] || { echo "installed copy: missing"; exit 1; }
  exit 0
fi

if [ -z "$src" ]; then
  # Read from a pipe (sh -s) there is no checkout to take the file from.
  [ -f "$0" ] || die "no siso-wa.mjs next to this script: give --file <path>"
  src="$(cd "$(dirname "$0")" && pwd)/../cli/siso-wa.mjs"
fi
[ -f "$src" ] || die "no file at $src"
src="$(cd "$(dirname "$src")" && pwd)/$(basename "$src")"
NODE=$(node_bin)
[ -n "$NODE" ] || die "no node here: $BIN/node or node on PATH"
[ ! -e "$BIN/siso-wa" ] || [ -f "$BIN/siso-wa" ] || die "$BIN/siso-wa is there and is not a file; move it first"

mkdir -p "$LIB" "$BIN"
staged="$LIB/siso-wa.new.mjs"
cp "$src" "$staged"
if ! "$NODE" --check "$staged" 2>/dev/null; then rm -f "$staged"; die "refused: $src does not parse; nothing changed"; fi
if ! answers_help "$NODE" "$staged"; then rm -f "$staged"; die "refused: $src does not answer --help; nothing changed"; fi

[ -f "$LIB/siso-wa.mjs" ] && cp -p "$LIB/siso-wa.mjs" "$LIB/siso-wa.prev.mjs"
[ -f "$BIN/siso-wa" ] && cp -p "$BIN/siso-wa" "$LIB/launcher.prev"
mv -f "$staged" "$LIB/siso-wa.mjs"
cat > "$BIN/siso-wa.new" <<'LAUNCHER'
#!/bin/sh
# siso-wa: agents post in (and read) their bound WhatsApp agent group (source: sisodias/siso apps/whatsapp-link/cli).
# Written by apps/whatsapp-link/deploy/install-cli.sh. It runs ~/.local/lib/siso-wa/siso-wa.mjs, a copy kept outside
# every git lane, so no lane cleanup can break it. What is installed: ~/.local/lib/siso-wa/SOURCE. To update, run
# install-cli.sh again (sh deploy/install-cli.sh from a checkout with apps/whatsapp-link, or --file <siso-wa.mjs>).
NODE="$HOME/.local/bin/node"
[ -x "$NODE" ] || NODE=node
exec "$NODE" "$HOME/.local/lib/siso-wa/siso-wa.mjs" "$@"
LAUNCHER
chmod 755 "$BIN/siso-wa.new"
mv -f "$BIN/siso-wa.new" "$BIN/siso-wa"

if ! answers_help "$BIN/siso-wa"; then
  if [ -f "$LIB/launcher.prev" ]; then cp -p "$LIB/launcher.prev" "$BIN/siso-wa"; else rm -f "$BIN/siso-wa"; fi
  if [ -f "$LIB/siso-wa.prev.mjs" ]; then cp -p "$LIB/siso-wa.prev.mjs" "$LIB/siso-wa.mjs"; fi
  die "the new launcher did not answer --help; the old copy and launcher are back"
fi

commit=$(git -C "$(dirname "$src")" log -1 --format=%h -- "$src" 2>/dev/null || true)
printf 'sha256=%s commit=%s from=%s installed=%s\n' "$(sum "$LIB/siso-wa.mjs")" "${commit:--}" "$src" \
  "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$LIB/SOURCE"
echo "installed siso-wa: $(cat "$LIB/SOURCE")"
echo "launcher: $BIN/siso-wa runs $LIB/siso-wa.mjs"
