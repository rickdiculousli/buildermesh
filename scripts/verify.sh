#!/bin/sh
# Incremental verify for buildermesh XS/S/M changes:
# - Uses Go's GOCACHE across worktrees via -trimpath (no -count=1).
# - Maps changed files (including embedded/testdata files under package dirs) to
#   their owning Go packages and reverse importers via `go list`.
# - Falls back to full `go test -trimpath ./...` when shared/embedded root assets change.
# - Always runs go vet, GOOS=windows go vet, and gofmt.
set -eu

DRY_RUN=0
if [ "${1:-}" = "--dry-run" ]; then
  DRY_RUN=1
fi

SCRATCH_TMP="${HOME}/.cache/bmesh-scratch/tmp"
mkdir -p "$SCRATCH_TMP"
export TMPDIR="$SCRATCH_TMP"

BASE=""
if git rev-parse --verify --quiet origin/main >/dev/null 2>&1; then
  BASE="$(git merge-base origin/main HEAD 2>/dev/null || true)"
elif git rev-parse --verify --quiet main >/dev/null 2>&1; then
  BASE="$(git merge-base main HEAD 2>/dev/null || true)"
fi

changed_files() {
  {
    if [ -n "$BASE" ]; then
      git diff --name-only "$BASE"...HEAD 2>/dev/null || true
    fi
    git diff --name-only 2>/dev/null || true
    git diff --cached --name-only 2>/dev/null || true
    git ls-files --others --exclude-standard 2>/dev/null || true
  } | sed '/^$/d' | sort -u
}

CHANGED="$(changed_files)"
FULL=0

if [ -z "$BASE" ] || [ -z "$CHANGED" ]; then
  FULL=1
else
  while IFS= read -r f; do
    case "$f" in
      skills/*|hooks/*|examples/*|testdata/*|third_party/*|.claude-plugin/*)
        FULL=1; break ;;
      docs/agents-snippet.md|docs/proposals/README.md|assets.go|plugin.json|hooks.json|go.mod|go.sum|scripts/verify.sh)
        FULL=1; break ;;
    esac
  done <<EOF
$CHANGED
EOF
fi

PKGS=""
if [ "$FULL" -eq 1 ]; then
  PKGS="./..."
else
  MOD="$(go list -m)"
  PKGS="$(
    {
      printf '%s\n' "$CHANGED" | sed 's/^/FILE /'
      go list -f '{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... | sed 's/^/DEP /'
    } | awk -v mod="$MOD" '
      $1 == "FILE" {
        files[++nfiles] = substr($0, 6)
        next
      }
      $1 == "DEP" {
        pkg = $2
        known[pkg] = 1
        for (i = 3; i <= NF; i++) {
          imp = $i
          if (index(imp, mod) == 1) {
            rev[imp] = rev[imp] " " pkg
          }
        }
      }
      END {
        qlen = 0
        for (k = 1; k <= nfiles; k++) {
          f = files[k]
          # Map file to nearest ancestor Go package (covers .go, //go:embed, and pkg/testdata).
          if (index(f, "/") == 0) {
            cand = mod
            if (cand in known && !(cand in seen)) {
              seen[cand] = 1
              q[++qlen] = cand
            }
            continue
          }
          dir = f
          while (sub(/\/[^\/]+$/, "", dir) > 0) {
            cand = mod "/" dir
            if (cand in known) {
              if (!(cand in seen)) {
                seen[cand] = 1
                q[++qlen] = cand
              }
              break
            }
          }
        }
        for (i = 1; i <= qlen; i++) {
          cur = q[i]
          n = split(rev[cur], deps, " ")
          for (j = 1; j <= n; j++) {
            d = deps[j]
            if (d != "" && !(d in seen)) {
              seen[d] = 1
              q[++qlen] = d
            }
          }
        }
        for (p in seen) print p
      }
    ' | sort
  )"
fi

if [ "$DRY_RUN" -eq 1 ]; then
  if [ -n "$PKGS" ]; then
    printf 'test: go test -trimpath %s\n' "$(printf '%s' "$PKGS" | tr '\n' ' ' | sed 's/ $//')"
  else
    printf 'test: (no Go packages affected)\n'
  fi
  exit 0
fi

if [ -n "$PKGS" ]; then
  # shellcheck disable=SC2086
  go test -trimpath $PKGS
fi
go vet ./...
GOOS=windows go vet ./...
UNFMT="$(gofmt -l .)"
if [ -n "$UNFMT" ]; then
  printf 'gofmt needed:\n%s\n' "$UNFMT" >&2
  exit 1
fi
