#!/usr/bin/env bash
# Each job executes a private, verified copy, even after a cache hit.
set -euo pipefail
umask 077
[[ "$ACC_RELEASE_URL" == https://* && "$ACC_SHA256" =~ ^[a-f0-9]{64}$ ]] || exit 1
: "${GITHUB_PATH:?}"
cache="${RUNNER_TEMP:?}/acc-cache/$ACC_SHA256"
bin="$(mktemp -d "$RUNNER_TEMP/acc-bin.XXXXXXXX")"
candidate="$bin/.download"
cache_tmp=
sha256_file() {
  if command -v sha256sum >/dev/null; then
    sha256sum < "$1"
  else
    shasum -a 256 < "$1"
  fi
}
cleanup() {
  if [[ -n "$cache_tmp" ]]; then rm -f "$cache_tmp"; fi
  rm -rf "$bin"
}
trap cleanup EXIT

if [[ -f "$cache/acc" ]]; then
  cp "$cache/acc" "$candidate"
else
  curl -q --proto '=https' --proto-redir '=https' -fsSL --max-time 120 --retry 2 \
    --output "$candidate" -- "$ACC_RELEASE_URL"
fi
digest="$(sha256_file "$candidate")"
if [[ ! -s "$candidate" || "${digest%% *}" != "$ACC_SHA256" ]]; then
  echo "ACC checksum mismatch. Check the release pin and evict any corrupt cache entry." >&2
  exit 1
fi
# Publish each file by rename on its own filesystem. A failed copy must
# never become a cache hit on the next attempt.
if [[ ! -f "$cache/acc" ]]; then
  mkdir -p "$cache"
  [[ ! -d "$cache/acc" ]] || exit 1
  cache_tmp="$(mktemp "$cache/.acc.XXXXXXXX")"
  cp "$candidate" "$cache_tmp"
  # A hard link publishes the verified bytes without ever replacing a file
  # another install may have published concurrently. Both paths are in the
  # cache directory, so this is atomic on the runner filesystem.
  if ln "$cache_tmp" "$cache/acc"; then
    rm -f "$cache_tmp"
    cache_tmp=
  elif [[ -f "$cache/acc" ]]; then
    # Keep the winner, but reject a raced-in partial or corrupt cache entry.
    raced_digest="$(sha256_file "$cache/acc")"
    [[ "${raced_digest%% *}" == "$ACC_SHA256" ]] || exit 1
    rm -f "$cache_tmp"
    cache_tmp=
  else
    exit 1
  fi
fi
chmod 700 "$candidate"
mv "$candidate" "$bin/acc"
printf '%s\n' "$bin" >> "$GITHUB_PATH"
trap - EXIT
