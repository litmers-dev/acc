#!/usr/bin/env bash
# Focused offline regression test for atomic cache publication and rollback.
set -euo pipefail
cd "$(dirname "$0")"
sandbox="$(mktemp -d)"
trap 'rm -rf "$sandbox"' EXIT
export RUNNER_TEMP="$sandbox/runner" GITHUB_PATH="$sandbox/path"
export ACC_RELEASE_URL=https://example.org/acc
export PATH="$sandbox:$PATH"
mkdir -p "$RUNNER_TEMP"

cat > "$sandbox/curl" <<'CURL'
#!/usr/bin/env bash
set -eu
while [[ "$1" != --output ]]; do shift; done
cat "$RUNNER_TEMP/fixture" > "$2"
CURL
chmod +x "$sandbox/curl"

pin_fixture() {
  printf '#!/bin/sh\necho %s\n' "$1" > "$RUNNER_TEMP/fixture"
  if command -v sha256sum >/dev/null; then
    ACC_SHA256="$(sha256sum < "$RUNNER_TEMP/fixture")"
  else
    ACC_SHA256="$(shasum -a 256 < "$RUNNER_TEMP/fixture")"
  fi
  export ACC_SHA256="${ACC_SHA256%% *}"
  cache="$RUNNER_TEMP/acc-cache/$ACC_SHA256"
}

pin_fixture v1
v1_cache="$cache/acc"
bash install.sh
v1_bin="$(cat "$GITHUB_PATH")/acc"

pin_fixture v2
v2_cache="$cache/acc"
bash install.sh
v2_bin="$(tail -n 1 "$GITHUB_PATH")/acc"
[[ "$($v1_bin)" == v1 && "$($v2_bin)" == v2 ]]

# A failed upgrade leaves both previously verified releases usable.
pin_fixture v3
v3_cache="$cache/acc"
sed 's/v3/corrupt/' "$RUNNER_TEMP/fixture" > "$RUNNER_TEMP/bad"
cp "$RUNNER_TEMP/bad" "$RUNNER_TEMP/fixture"
if bash install.sh; then
  echo 'corrupt upgrade unexpectedly succeeded' >&2
  exit 1
fi
[[ ! -e "$v3_cache" ]]
[[ "$($v1_bin)" == v1 && "$($v2_bin)" == v2 ]]
[[ -f "$v1_cache" && -f "$v2_cache" ]]

# If another installer wins the publish race, a verified winner is retained.
pin_fixture v4
v4_cache="$cache/acc"
cat > "$sandbox/ln" <<'LN'
#!/usr/bin/env bash
set -eu
/bin/cp "$1" "$2"
exit 1
LN
chmod +x "$sandbox/ln"
bash install.sh
[[ -f "$v4_cache" ]]
[[ "$(cat "$v4_cache")" == "$(cat "$RUNNER_TEMP/fixture")" ]]

echo 'Atomic installer regression passed (upgrade, rollback, raced publish)'
