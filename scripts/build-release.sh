#!/usr/bin/env bash
# Build all targets from a single checkout with Go's pure-Go SQLite driver.
set -euo pipefail
cd "$(dirname "$0")/.."

version=$(sed -n 's/^const version = "\([0-9.]*\)"$/\1/p' main.go)
[[ -n "$version" ]] || { echo "Cannot read gateway version from main.go" >&2; exit 1; }

# The source tree must remain free of executables, even after a local build.
stage=$(mktemp -d "${TMPDIR:-/tmp}/siso-whatsapp-link.XXXXXX")
trap 'rm -rf "$stage"' EXIT
manifest="$stage/release-manifest.json"
printf '{"version":"%s","artifacts":[\n' "$version" > "$manifest"
sep=''
for target in darwin/arm64 darwin/amd64 linux/amd64; do
  os=${target%/*}
  arch=${target#*/}
  name="siso-whatsapp-link-$os-$arch"
  echo "Building $target" >&2
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false \
    -ldflags="-s -w" -o "$stage/$name" .
  sum=$(shasum -a 256 "$stage/$name")
  digest=${sum%% *}
  printf '%s  %s\n' "$digest" "$name" >> "$stage/SHA256SUMS"
  printf '%s  {"os":"%s","arch":"%s","file":"%s","sha256":"%s"}' \
    "$sep" "$os" "$arch" "$name" "$digest" >> "$manifest"
  sep=$',\n'
done
printf '\n]}\n' >> "$manifest"
(cd "$stage" && shasum -a 256 release-manifest.json >> SHA256SUMS)
trap - EXIT
printf '%s\n' "$stage"
