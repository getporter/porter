#!/usr/bin/env bash
# Fail when shards in .github/integration-shards.json do not specify exactly
# one of non-empty "files" or "packages", or when any tests/integration/*_test.go
# file or external integration-tagged Go package is duplicated, missing, or unknown.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
shards="$root/.github/integration-shards.json"

status=0

invalid="$(jq -r '.[] | select((((.files // []) | length) > 0) == (((.packages // []) | length) > 0)) | .name' "$shards")"
if [ -n "$invalid" ]; then
  echo "Shards must set exactly one of non-empty files or packages:" >&2; echo "$invalid" >&2; status=1
fi

filter_empty() { grep -v '^$' || true; }

actual_files="$(cd "$root/tests/integration" && ls *_test.go | sed 's/\.go$//' | sort | filter_empty)"
listed_files="$(jq -r '.[].files[]?' "$shards" | sort | filter_empty)"

if dups="$(printf '%s\n' "$listed_files" | filter_empty | uniq -d)" && [ -n "$dups" ]; then
  echo "Listed in more than one shard:" >&2; echo "$dups" >&2; status=1
fi
if missing="$(comm -23 <(printf '%s\n' "$actual_files" | filter_empty) <(printf '%s\n' "$listed_files" | filter_empty | uniq))" && [ -n "$missing" ]; then
  echo "In no shard (add to .github/integration-shards.json):" >&2; echo "$missing" >&2; status=1
fi
if extra="$(comm -13 <(printf '%s\n' "$actual_files" | filter_empty) <(printf '%s\n' "$listed_files" | filter_empty | uniq))" && [ -n "$extra" ]; then
  echo "Listed but no such file:" >&2; echo "$extra" >&2; status=1
fi

actual_pkgs="$(
  { git -C "$root" grep -l -E '^//(go:build| \+build).*\bintegration\b' -- '*_test.go' ':!tests/integration/*' || true; } \
    | while IFS= read -r f; do d="${f%/*}"; [ "$d" = "$f" ] && echo "." || echo "./$d"; done \
    | sort -u | filter_empty
)"
listed_pkgs="$(jq -r '.[].packages[]?' "$shards" | sort | filter_empty)"

if dups="$(printf '%s\n' "$listed_pkgs" | filter_empty | uniq -d)" && [ -n "$dups" ]; then
  echo "Package listed in more than one shard:" >&2; echo "$dups" >&2; status=1
fi
if missing="$(comm -23 <(printf '%s\n' "$actual_pkgs" | filter_empty) <(printf '%s\n' "$listed_pkgs" | filter_empty | uniq))" && [ -n "$missing" ]; then
  echo "Integration test package in no shard (add to .github/integration-shards.json):" >&2; echo "$missing" >&2; status=1
fi
if extra="$(comm -13 <(printf '%s\n' "$actual_pkgs" | filter_empty) <(printf '%s\n' "$listed_pkgs" | filter_empty | uniq))" && [ -n "$extra" ]; then
  echo "Listed package has no integration tests or does not exist:" >&2; echo "$extra" >&2; status=1
fi

exit $status
