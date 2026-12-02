#!/bin/sh
# Read-only demo: mount a public GitHub repository through gitlite's FUSE.
set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
BIN="$ROOT/gitlite"
[ -x "$BIN" ] || go build -o gitlite .

REPO=${REPO:-octocat/Hello-World}
BRANCH=${BRANCH:-master}
BASE=$(mktemp -d /tmp/gitlite-demo.XXXXXX)
MNT="$BASE/repo"

cleanup() {
  "$BIN" unmount -d "$MNT" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM
mkdir -p "$MNT"

echo "== repo: $REPO@$BRANCH"
"$BIN" mount --repo "$REPO" --branch "$BRANCH" --dir "$MNT"

echo "== files"
ls -la "$MNT"
echo "== read"
cat "$MNT/README" 2>/dev/null || cat "$MNT/README.md" 2>/dev/null || true
echo "== GitHub history"
"$BIN" log -d "$MNT" -n 3
echo "== GitHub tree"
"$BIN" list -d "$MNT"
echo "== status"
"$BIN" status -d "$MNT"
echo "== info"
"$BIN" info -d "$MNT" | head -12

"$BIN" unmount -d "$MNT"
echo "== done"
