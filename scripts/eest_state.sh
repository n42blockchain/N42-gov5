#!/usr/bin/env bash
# eest_state.sh: runs every state test of a pinned execution-specs release and
# demands the exact number of passed cases, no failure and no skip.
#
# The release archive is fetched once into EEST_CACHE (default
# ~/.cache/n42-eest) and checked against its sha256; only state_tests is kept.
# EEST_ARCHIVE names a local copy of the archive to use instead of a download.
set -euo pipefail

tag=v21.0.3
sha=46bd48fb71a23da084218fe856fe442ab0c8d00c85c1c1aead0d2a965804fd24
cases=83559
url="https://github.com/ethereum/execution-specs/releases/download/tests%40${tag}/fixtures.tar.gz"

root="$(cd "$(dirname "$0")/.." && pwd)"
cache="${EEST_CACHE:-$HOME/.cache/n42-eest}"
dir="$cache/$tag-${sha:0:12}"

if [ ! -f "$dir/complete" ]; then
  mkdir -p "$cache"
  work="$(mktemp -d "$cache/fetch.XXXXXX")"
  trap 'rm -rf "$work"' EXIT
  archive="${EEST_ARCHIVE:-}"
  if [ -z "$archive" ]; then
    archive="$work/fixtures.tar.gz"
    echo "==> fetching $url"
    curl -fsSL --retry 3 -o "$archive" "$url"
  fi
  echo "$sha  $archive" | sha256sum -c -
  mkdir "$work/out"
  tar -xzf "$archive" -C "$work/out" --no-same-owner fixtures/state_tests
  touch "$work/out/complete"
  rm -rf "$dir"
  mv "$work/out" "$dir"
fi

log="$(mktemp)"
trap 'rm -rf "$log" "${work:-}"' EXIT
cd "$root"
N42_EEST_DIR="$dir/fixtures" N42_EEST_FORKS=all \
  "${GO:-go}" test -count=1 -v -timeout 30m -tags "${BUILD_TAGS:-nosqlite,noboltdb}" -run '^TestEESTStateTests$' ./tests/ >"$log" 2>&1 || {
  grep -E -- '--- FAIL|^FAIL|^panic|eest_state_test.go' "$log" | head -60
  exit 1
}
result="$(grep -o 'EEST state tests: .*' "$log")"
echo "$tag $result"
[ "$result" = "EEST state tests: $cases passed, 0 failed, 0 skipped" ] || {
  echo "expected $cases passed, 0 failed, 0 skipped" >&2
  exit 1
}
