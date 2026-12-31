#!/bin/sh
# Puts the newest public suffix list in the program a release builds (internal/site/list.go), and checks it. When it cannot
# be downloaded or is not a whole list, the release goes on with the copy the repo keeps, and a warning; when that one is
# not good either, it fails. Run by scripts/release.sh before each build.
#
# git ignores the file it writes: GoReleaser refuses to release from a changed tree.
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
url="${SUFFIX_LIST_URL:-https://publicsuffix.org/list/public_suffix_list.dat}"
dir="${SUFFIX_LIST_DIR:-$root/internal/site/list}"
dir="$(cd "$dir" && pwd)"

check() { (cd "$root" && go run ./internal/site/checklist "$1"); }

rm -f "$dir/refreshed.dat"
new="$(mktemp)"
trap 'rm -f "$new"' EXIT

if curl -fsSL --retry "${SUFFIX_LIST_RETRIES:-3}" --max-time 60 -o "$new" "$url" && check "$new"; then
  cat "$new" >"$dir/refreshed.dat"
  echo "Public suffix list: $(grep -m1 '^// VERSION' "$new" || echo 'downloaded')"
  exit 0
fi

if check "$dir/public_suffix_list.dat"; then
  echo "::warning title=Public suffix list::The newest list could not be used: this release has the repo's copy, which can be old."
  exit 0
fi
echo "No good public suffix list: neither the newest one nor the repo's copy." >&2
exit 1
