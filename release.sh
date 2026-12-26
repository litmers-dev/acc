#!/usr/bin/env bash
# Build only. Publishing and choosing the trusted API endpoint are separate steps.
set -euo pipefail
cd "$(dirname "$0")"
version="${1:?pass a version such as v0.1.0}"
[[ "$version" =~ ^[a-zA-Z0-9._-]+$ ]] || exit 1
api="${2:-}"
if [[ -n "$api" && ! "$api" =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]]; then
  echo 'Expected an HTTPS origin' >&2
  exit 1
fi
export CGO_ENABLED=0 GOWORK=off
mkdir -p dist
for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do
  GOOS="${target%-*}" GOARCH="${target#*-}" go build -p 2 -tags=nethttpomithttp2 -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$version -X main.defaultAPI=$api" -o "dist/acc-$target" .
done
install -m 644 skill/SKILL.md dist/SKILL.md
cd dist
if command -v sha256sum >/dev/null 2>&1; then
  checksum() { sha256sum "$@"; }
elif command -v shasum >/dev/null 2>&1; then
  checksum() { shasum -a 256 "$@"; }
else
  echo 'A SHA-256 checksum utility is required (sha256sum or shasum)' >&2
  exit 1
fi
checksum acc-{linux-amd64,linux-arm64,darwin-amd64,darwin-arm64} > checksums.txt
checksum SKILL.md >> checksums.txt
