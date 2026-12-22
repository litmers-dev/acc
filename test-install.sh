#!/usr/bin/env bash
# Offline integration test with synthetic releases and transfer failures.
set -euo pipefail
cd "$(dirname "$0")"
sandbox="$(mktemp -d)"
trap 'rm -rf "$sandbox"' EXIT
export HOME="$sandbox/clean home" RUNNER_TEMP="$sandbox/runner temp"
export GITHUB_PATH="$RUNNER_TEMP/github path" ACC_RELEASE_URL=https://example.org/acc
export XDG_CONFIG_HOME="$HOME/.config" PATH="$sandbox:$PATH"
export ACC_TEST_TRANSFER=ok
mkdir "$HOME" "$RUNNER_TEMP"

cat > "$sandbox/curl" <<'CURL'
#!/usr/bin/env bash
set -eu
while [[ "$1" != --output ]]; do shift; done
[[ "$3" == -- && "$4" == "$ACC_RELEASE_URL" ]]
echo hit >> "$RUNNER_TEMP/downloads"
case "$ACC_TEST_TRANSFER" in
  ok) cat "$RUNNER_TEMP/fixture" > "$2" ;;
  corrupt) sed 's/v2/xx/' "$RUNNER_TEMP/fixture" > "$2" ;;
  truncated) head -c 5 "$RUNNER_TEMP/fixture" > "$2" ;;
  network) head -c 5 "$RUNNER_TEMP/fixture" > "$2"; exit 28 ;;
esac
if [[ -e "${2%/*}/acc" ]]; then
  echo "Found acc at its final name before verification" >&2
  exit 70
fi
CURL
chmod +x "$sandbox/curl"

release() {
  printf '#!/bin/sh\necho %s\n' "$1" > "$RUNNER_TEMP/fixture"
  if command -v sha256sum >/dev/null; then
    ACC_SHA256="$(sha256sum < "$RUNNER_TEMP/fixture")"
  else
    ACC_SHA256="$(shasum -a 256 < "$RUNNER_TEMP/fixture")"
  fi
  export ACC_SHA256="${ACC_SHA256%% *}"
  cache="$RUNNER_TEMP/acc-cache/$ACC_SHA256"
}

# Clean install, then reuse the verified cache with a fresh private executable.
release v1
original_cache="$cache/acc"
cp "$RUNNER_TEMP/fixture" "$sandbox/original release"
bash install.sh
first="$(cat "$GITHUB_PATH")"
[[ "$("$first/acc")" == v1 && ! -e "$XDG_CONFIG_HOME" ]]
mkdir -p "$XDG_CONFIG_HOME/acc"
settings="$XDG_CONFIG_HOME/acc/config.json"
printf '{"theme":"dark"}\n' > "$settings"
cp "$settings" "$sandbox/original settings"
bash install.sh
second="$(tail -n 1 "$GITHUB_PATH")"
[[ "$second" != "$first" && "$("$second/acc")" == v1 ]]
[[ "$(cat "$RUNNER_TEMP/downloads")" == hit ]]
printf '%s\n' "$first" "$second" > "$sandbox/original path"

expect_failure() {
  local rc=0
  GITHUB_PATH="${3:-$GITHUB_PATH}" bash install.sh 2>"$sandbox/error" || rc=$?
  if [[ "$rc" != "$1" ]]; then
    cat "$sandbox/error" >&2
    echo "Expected exit $1, got $rc for $2" >&2
    exit 1
  fi
  cmp "$sandbox/original path" "$GITHUB_PATH"
  cmp "$sandbox/original settings" "$settings"
  cmp "$sandbox/original release" "$first/acc"
  cmp "$sandbox/original release" "$second/acc"
  [[ "$("$first/acc")" == v1 && "$("$second/acc")" == v1 ]]
  local bins=("$RUNNER_TEMP"/acc-bin.*)
  [[ ${#bins[@]} == 2 ]] || { echo "Leaked install after $2" >&2; exit 1; }
}

expect_failure 1 "cannot append to path file" "$RUNNER_TEMP"
echo corrupt > "$original_cache"
expect_failure 1 "corrupt cache"
cp "$sandbox/original release" "$original_cache"
ACC_SHA256=../bad expect_failure 1 "malformed pin"
ACC_RELEASE_URL=http://example.org/acc expect_failure 1 "HTTP"
[[ "$(cat "$RUNNER_TEMP/downloads")" == hit ]]

release v2
ACC_TEST_TRANSFER=corrupt expect_failure 1 "corrupt download"
ACC_TEST_TRANSFER=truncated expect_failure 1 "short download"
ACC_TEST_TRANSFER=network expect_failure 28 "timeout after partial download"
ACC_SHA256="$(printf '%064d' 0)" expect_failure 1 "wrong pin"
[[ ! -e "$cache/acc" ]]

# A failed cache write must neither publish a partial hit nor poison the retry.
cat > "$sandbox/cp" <<'COPY'
#!/usr/bin/env bash
head -c 5 "$1" > "$2"
exit 74
COPY
chmod +x "$sandbox/cp"
expect_failure 74 "interrupted cache write"
rm "$sandbox/cp"
rmdir "$cache"  # Must be empty, including hidden staging files.
bash install.sh
third="$(tail -n 1 "$GITHUB_PATH")"
[[ "$(wc -l < "$GITHUB_PATH")" -eq 3 && "$("$third/acc")" == v2 ]]
cmp "$RUNNER_TEMP/fixture" "$cache/acc"
cmp "$sandbox/original release" "$original_cache"
cmp "$sandbox/original settings" "$settings"
[[ "$("$first/acc")" == v1 && "$("$second/acc")" == v1 ]]
echo "Installer passed (clean, repeat, cache, pins, HTTPS, failed transfers, retry)"
