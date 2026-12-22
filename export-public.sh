#!/usr/bin/env bash
# Build a clean repository directory suitable for github.com/litmers-dev/acc.
set -euo pipefail
cd "$(dirname "$0")"
output="${1:-dist/acc-public-repository}"
case "$output" in /*) ;; *) output="$PWD/$output" ;; esac
rm -rf "$output"
mkdir -p "$output"
bash package.sh
tar -xzf dist/acc-cli-source.tar.gz -C "$output" --strip-components=1
rm -f "$output/.gitignore"
printf '%s\n' "Exported public ACC repository to $output"
