#!/usr/bin/env bash
# Build the gitlite binary. Pure Go; no cgo required.
set -euo pipefail
cd "$(dirname "$0")"

OUT="${OUT:-gitlite}"
CGO_ENABLED="${CGO_ENABLED:-0}"

echo "building ${OUT} (GOOS=${GOOS:-$(go env GOOS)} GOARCH=${GOARCH:-$(go env GOARCH)})"
CGO_ENABLED="$CGO_ENABLED" go build -trimpath -ldflags="-s -w" -o "$OUT" .
echo "built: $(du -h "$OUT" | cut -f1)  ${OUT}"
"$OUT" version
