#!/usr/bin/env bash
# Read-only audit script comparing the local fork branch against upstream refs and release tags.
# Never modifies working tree, index, branches, or running services.
# Usage:
#   scripts/fork/check-upstream.sh [--fetch] [--target <ref>]
set -euo pipefail

DO_FETCH=0
TARGET="upstream/main"
while [ $# -gt 0 ]; do
  case "$1" in
    --fetch) DO_FETCH=1; shift ;;
    --target)
      [ $# -ge 2 ] || { echo "Error: --target requires a git ref" >&2; exit 2; }
      TARGET="$2"; shift 2
      ;;
    -h|--help)
      sed -n '2,6p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$PROJECT_ROOT"

if [ "$DO_FETCH" -eq 1 ]; then
  echo ">>> Fetching upstream refs and tags..."
  git fetch upstream --tags
fi

CURRENT_BRANCH="$(git rev-parse --abbrev-ref HEAD)"
HEAD_SHA="$(git rev-parse --short HEAD)"
DIRTY_COUNT="$(git status --porcelain | wc -l | tr -d ' ')"
RERERE_ENABLED="$(git config --get rerere.enabled || echo unset)"
RERERE_AUTO="$(git config --get rerere.autoupdate || echo unset)"

echo "=== LOCAL FORK STATUS ==="
echo "Branch:   $CURRENT_BRANCH ($HEAD_SHA)"
echo "Dirty:    $DIRTY_COUNT file(s)"
echo "rerere:   enabled=$RERERE_ENABLED, autoupdate=$RERERE_AUTO"
echo

echo "=== UPSTREAM REFS & DIVERGENCE ==="
for ref in upstream/main upstream/dev "$TARGET"; do
  if ! git rev-parse --verify -q "$ref" >/dev/null; then
    continue
  fi
  # Avoid printing the same target twice if it equals main or dev
  if [ "$ref" = "$TARGET" ] && { [ "$TARGET" = "upstream/main" ] || [ "$TARGET" = "upstream/dev" ]; }; then
    continue
  fi
  ref_sha="$(git rev-parse --short "$ref")"
  ref_date="$(git log -1 --format='%ci' "$ref")"
  mb="$(git merge-base HEAD "$ref")"
  mb_short="$(git rev-parse --short "$mb")"
  mb_date="$(git log -1 --format='%cs' "$mb")"
  counts="$(git rev-list --left-right --count "HEAD...$ref")"
  ahead="$(echo "$counts" | awk '{print $1}')"
  behind="$(echo "$counts" | awk '{print $2}')"
  printf "%-18s %s (%s) | mb=%s (%s) | fork +%s / upstream -%s\n" \
    "$ref" "$ref_sha" "$ref_date" "$mb_short" "$mb_date" "$ahead" "$behind"
done
echo

# Check release tags (note: upstream releases are squash-merged onto main, so compare dates as well as ancestry)
DEV_MB=""
DEV_MB_DATE=""
if git rev-parse --verify -q upstream/dev >/dev/null; then
  DEV_MB="$(git merge-base HEAD upstream/dev)"
  DEV_MB_DATE="$(git log -1 --format='%cs' "$DEV_MB")"
fi

echo "=== LATEST RELEASE TAGS ==="
echo "(Note: upstream squash-merges release PRs onto main, so ancestry can be NO even for newer releases.)"
for pattern in 'transports/v*' 'ent-v*' 'core/v*' 'framework/v*'; do
  latest_tag="$(git tag -l "$pattern" --sort=-creatordate | head -n 1 || true)"
  [ -n "$latest_tag" ] || continue
  tag_date="$(git log -1 --format='%cs' "$latest_tag")"
  tag_sha="$(git rev-parse --short "$latest_tag")"
  rel="n/a"
  if [ -n "$DEV_MB" ]; then
    if git merge-base --is-ancestor "$DEV_MB" "$latest_tag" 2>/dev/null; then
      rel="ancestor=YES"
    elif [ "$tag_date" \> "$DEV_MB_DATE" ] || [ "$tag_date" = "$DEV_MB_DATE" ]; then
      rel="newer than dev-base ($DEV_MB_DATE) via squash release"
    else
      rel="older than dev-base ($DEV_MB_DATE)"
    fi
  fi
  printf "%-24s %s (%s) | %s\n" "$latest_tag" "$tag_sha" "$tag_date" "$rel"
done
echo

# Also show top 10 newest transports/v* tags
echo "Recent transports/v* tags:"
git tag -l 'transports/v*' --sort=-creatordate | head -n 10 | while read -r t; do
  d="$(git log -1 --format='%cs' "$t")"
  s="$(git rev-parse --short "$t")"
  flag=""
  if [ -n "$DEV_MB" ]; then
    if git merge-base --is-ancestor "$DEV_MB" "$t" 2>/dev/null; then
      flag=" [ancestor>=dev-base]"
    elif [ "$d" \> "$DEV_MB_DATE" ]; then
      flag=" [newer-date, squash]"
    fi
  fi
  printf "  %s  %s  (%s)%s\n" "$t" "$s" "$d" "$flag"
done
echo

if ! git rev-parse --verify -q "$TARGET" >/dev/null; then
  echo "Target ref not found: $TARGET" >&2
  exit 1
fi

MB="$(git merge-base HEAD "$TARGET")"
echo "=== BREAKING / MIGRATION SIGNALS IN $MB..$TARGET ==="
BREAKING_HITS="$(git log --oneline "$MB..$TARGET" | grep -iE '(\!:|\bbreaking\b|migration[- ]guide|v3\.0|refactor\(configstore\)|refactor\(routing\))' | head -n 20 || true)"
if [ -n "$BREAKING_HITS" ]; then
  echo "$BREAKING_HITS"
else
  echo "(none matched)"
fi
echo

TMP_FORK="$(mktemp)"
TMP_UP="$(mktemp)"
TMP_OVERLAP="$(mktemp)"
trap 'rm -f "$TMP_FORK" "$TMP_UP" "$TMP_OVERLAP"' EXIT

git diff --name-only "$MB..HEAD" | sort -u > "$TMP_FORK"
git diff --name-only "$MB..$TARGET" | sort -u > "$TMP_UP"
comm -12 "$TMP_FORK" "$TMP_UP" > "$TMP_OVERLAP"

OVERLAP_COUNT="$(wc -l < "$TMP_OVERLAP" | tr -d ' ')"
echo "=== OVERLAPPING FILES ($TARGET vs HEAD since $(git rev-parse --short "$MB")): $OVERLAP_COUNT ==="
if [ "$OVERLAP_COUNT" -eq 0 ]; then
  echo "(no overlapping files)"
  exit 0
fi

# Classify overlaps into practical conflict-handling tiers
echo "[Generated - regenerate, never hand-merge]"
grep -E '^(docs/openapi/openapi\.json|docs/openapi/openapi\.yaml)$' "$TMP_OVERLAP" || echo "  (none)"

echo "[Lock/Sum files - run go mod tidy per module]"
grep -E '(^|/)go\.sum$' "$TMP_OVERLAP" || echo "  (none)"

echo "[High-frequency repeat conflict points]"
grep -E '^(framework/configstore/(migrations|rdb|clientconfig)\.go|framework/configstore/tables/provider\.go|transports/config\.schema\.json|transports/bifrost-http/handlers/providers\.go|transports/bifrost-http/lib/validator_test\.go|ui/lib/store/apis/providersApi\.ts)$' "$TMP_OVERLAP" || echo "  (none)"

echo "[Other shared files]"
grep -vE '^(docs/openapi/openapi\.json|docs/openapi/openapi\.yaml)$' "$TMP_OVERLAP" \
  | grep -vE '(^|/)go\.sum$' \
  | grep -vE '^(framework/configstore/(migrations|rdb|clientconfig)\.go|framework/configstore/tables/provider\.go|transports/config\.schema\.json|transports/bifrost-http/handlers/providers\.go|transports/bifrost-http/lib/validator_test\.go|ui/lib/store/apis/providersApi\.ts)$' \
  | head -n 60 || true
