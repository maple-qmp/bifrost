#!/usr/bin/env bash
# Prepare a safe upstream merge on a temporary sync branch.
# Always refuses a dirty working tree and snapshots local BifrostLocal data before merging.
# Usage:
#   scripts/fork/prepare-sync.sh <upstream-ref-or-tag> [--no-backup] [--fetch]
set -euo pipefail

if [ $# -lt 1 ]; then
  echo "Usage: $0 <upstream-ref-or-tag> [--no-backup] [--fetch]" >&2
  exit 2
fi

TARGET=""
DO_BACKUP=1
DO_FETCH=0
while [ $# -gt 0 ]; do
  case "$1" in
    --no-backup) DO_BACKUP=0; shift ;;
    --fetch) DO_FETCH=1; shift ;;
    -h|--help)
      sed -n '2,5p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    -*) echo "Unknown flag: $1" >&2; exit 2 ;;
    *)
      if [ -z "$TARGET" ]; then
        TARGET="$1"
      else
        echo "Unexpected positional argument: $1" >&2
        exit 2
      fi
      shift
      ;;
  esac
done

[ -n "$TARGET" ] || { echo "Error: target ref/tag is required" >&2; exit 2; }

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$PROJECT_ROOT"

if [ -n "$(git status --porcelain)" ]; then
  echo "Error: working tree is not clean. Commit or clean changes before syncing." >&2
  git status -s >&2
  exit 1
fi

if [ "$DO_FETCH" -eq 1 ]; then
  echo ">>> Fetching upstream refs and tags..."
  git fetch upstream --tags
fi

if ! git rev-parse --verify -q "$TARGET" >/dev/null; then
  echo "Error: git ref not found: $TARGET" >&2
  exit 1
fi

# Ensure git rerere is enabled locally
git config --local rerere.enabled true
git config --local rerere.autoupdate true

# Snapshot local service data (DB migrations can be one-way)
APP_DIR="${BIFROST_APP_DIR:-$HOME/Library/Application Support/BifrostLocal}"
if [ "$DO_BACKUP" -eq 1 ] && [ -d "$APP_DIR" ]; then
  BACKUP_ROOT="$HOME/Library/Application Support/BifrostLocal-backups"
  BACKUP_DIR="$BACKUP_ROOT/$(date +%Y%m%d-%H%M%S)"
  mkdir -p "$BACKUP_ROOT"
  cp -R "$APP_DIR" "$BACKUP_DIR"
  echo ">>> Backed up local data to: $BACKUP_DIR"
fi

SAFE_LABEL="$(echo "$TARGET" | tr '/:' '--' | tr -cd 'a-zA-Z0-9._-')"
SYNC_BRANCH="sync/upstream-${SAFE_LABEL}-$(date +%Y%m%d)"
if git rev-parse --verify -q "refs/heads/$SYNC_BRANCH" >/dev/null; then
  SYNC_BRANCH="${SYNC_BRANCH}-$(date +%H%M%S)"
fi

echo ">>> Creating branch $SYNC_BRANCH from $(git rev-parse --abbrev-ref HEAD) ($(git rev-parse --short HEAD))"
git switch -c "$SYNC_BRANCH"

echo ">>> Starting merge (--no-ff --no-commit) with $TARGET"
set +e
git merge --no-ff --no-commit "$TARGET"
MERGE_EXIT=$?
set -e

if [ "$MERGE_EXIT" -eq 0 ]; then
  echo ">>> Merge applied cleanly (uncommitted on $SYNC_BRANCH)."
  echo "Next: run verification gates from docs/fork-maintenance.md, then commit."
  exit 0
fi

CONFLICTS="$(git diff --name-only --diff-filter=U | sort -u)"
COUNT="$(echo "$CONFLICTS" | sed '/^$/d' | wc -l | tr -d ' ')"
echo
echo "=== CONFLICTS TO RESOLVE ($COUNT) ==="
echo "$CONFLICTS"
echo
echo "Resolution order:"
echo "  1. Generated OpenAPI: resolve YAML files, then run (cd docs/openapi && python3 bundle.py)"
echo "  2. Go checksums: resolve go.mod, then run go mod tidy inside each affected module dir"
echo "  3. Code/schema conflicts: check docs/fork-maintenance.md checklist (Close(), keyless, hash, cipher)"
echo "  4. Re-run verification gates, then commit merge and switch/merge back to dev"
echo
echo "To abort cleanly: git merge --abort && git switch dev && git branch -D $SYNC_BRANCH"
exit 1
