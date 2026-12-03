#!/usr/bin/env bash
# safe-merge.sh: squash-merge a capstan PR only when it is safe to land as tested.
#
# Implements ~/.claude/capacity-rules.md §7.2 (agent-os-zq6l). Main's branch
# protection does not require branches to be up to date (strict: false), so the
# up-to-date rule for the excluded classes lives here, not in GitHub.
#
# Usage: scripts/safe-merge.sh <pr-number> [--dry-run]
#        scripts/safe-merge.sh --classify <path>...   (print each path's class, or "-")
#        scripts/safe-merge.sh --check-globs          (every excluded glob matches a tracked file)
#
# A PR merges when ALL of these hold:
#   - it is open, not a draft, and GitHub reports it mergeable;
#   - every required check of the base branch's protection (read at run time)
#     completed with success on the PR head, and every other check run on the
#     head is complete with success, skipped or neutral;
#   - the head GitHub reports is the head fetched from refs/pull/<n>/head;
#   - EITHER it is up to date (the base branch tip is an ancestor of its head),
#     OR (batch mode) it touches no EXCLUDED_CLASSES path, the files it changes
#     do not overlap the files the base branch changed since its tested base,
#     and `git merge-tree` of the base tip and its head is clean.
# The merge itself is `gh pr merge --squash --match-head-commit <head>`; the
# script then prints the landed tree next to the predicted one.
#
# Exit: 0 merged (or --dry-run would merge), 1 refused, 2 usage or tooling
# error, 3 merged but the landed tree differs from the predicted tree.
# Test: bash scripts/safe-merge.test.sh (offline; run by scripts/check-docs.sh).

set -euo pipefail
# sort and comm must agree on one collation.
export LC_ALL=C

# Paths that always rebase onto the base branch and re-test before merging,
# as "class|glob". `**` crosses `/`, a leading `**/` also matches no directory,
# `*` and `?` stop at `/`. This list is the single source of the excluded set.
EXCLUDED_CLASSES=(
  # migrations and schema
  "schema|backend/internal/database/migrations.go"
  "schema|backend/internal/database/database.go"
  # lockfiles and the manifests they are resolved from
  "lockfile|pnpm-lock.yaml"
  "lockfile|frontend/pnpm-lock.yaml"
  "lockfile|**/go.sum"
  "lockfile|**/go.mod"
  "lockfile|package.json"
  "lockfile|frontend/package.json"
  "lockfile|pnpm-workspace.yaml"
  "lockfile|frontend/pnpm-workspace.yaml"
  # CI config, image and deploy, CI guard and merge tooling
  "ci-config|.github/**"
  "ci-config|backend/.golangci.yml"
  "ci-config|frontend/eslint.config.js"
  "ci-config|frontend/tsconfig*.json"
  "ci-config|tsconfig.e2e.json"
  "ci-config|frontend/knip*.jsonc"
  "ci-config|frontend/vite.config.ts"
  "ci-config|backend/tools/**"
  "ci-config|docker/**"
  "ci-config|docker-compose*.yaml"
  "ci-config|scripts/**"
  # shared test and e2e helpers
  "test-helpers|testing/tests/playwright/helpers/**"
  "test-helpers|playwright.config.ts"
  "test-helpers|frontend/vitest.config.ts"
  "test-helpers|frontend/src/test/**"
  "test-helpers|backend/internal/integrationtest/harness.go"
  "test-helpers|**/testhelpers*_test.go"
  "test-helpers|backend/testdata/**"
  # auth: middleware (registration and every guard), sessions, wiring, client
  "auth|backend/internal/middleware/**"
  "auth|backend/internal/handlers/auth.go"
  "auth|backend/internal/database/users.go"
  "auth|backend/cmd/server/main.go"
  "auth|backend/cmd/server/admin.go"
  "auth|backend/internal/config/config.go"
  "auth|backend/internal/handlers/ws.go"
  "auth|backend/internal/handlers/settings.go"
  "auth|frontend/src/pages/LoginPage.tsx"
  "auth|frontend/src/pages/SetupPage.tsx"
  "auth|frontend/src/stores/authStore.ts"
  "auth|frontend/src/hooks/useAuth.ts"
  "auth|frontend/src/components/auth/**"
)

# In batch mode, a change on the BASE side in one of these classes also forces
# a rebase: the PR's run never saw it, and it can change untouched code
# (a dependency bump, a shared helper, the schema). ci-config and auth on the
# base side are left to the base branch's own CI.
BASE_SIDE_CLASSES=" lockfile test-helpers schema "

# The GitHub Actions app. A required check whose protection entry names no app
# is matched against this one.
ACTIONS_APP_ID=15368

REMOTE="${SAFE_MERGE_REMOTE:-origin}"
# Seconds between polls of GitHub's computed fields. Tests set 0.
POLL_SLEEP="${SAFE_MERGE_SLEEP:-2}"

usage() {
  echo "usage: ${0##*/} <pr-number> [--dry-run] | --classify <path>..." >&2
  exit 2
}

die() {
  echo "safe-merge: error: $*" >&2
  exit 2
}

# Anchored ERE for a path glob.
glob_to_regex() {
  local g="$1" out="^" c i=0
  if [[ "$g" == '**/'* ]]; then
    out+="(.*/)?"
    i=3
  fi
  while ((i < ${#g})); do
    c="${g:i:1}"
    if [[ "$c" == "*" ]]; then
      if [[ "${g:i+1:1}" == "*" ]]; then
        out+=".*"
        i=$((i + 1))
      else
        out+="[^/]*"
      fi
    elif [[ "$c" == "?" ]]; then
      out+="[^/]"
    elif [[ "$c" =~ [][.^\$\(\)+{}\|\\] ]]; then
      out+="\\$c"
    else
      out+="$c"
    fi
    i=$((i + 1))
  done
  printf '%s$' "$out"
}

CLASS_NAMES=()
CLASS_REGEXES=()
for entry in "${EXCLUDED_CLASSES[@]}"; do
  CLASS_NAMES+=("${entry%%|*}")
  CLASS_REGEXES+=("$(glob_to_regex "${entry#*|}")")
done

# Print the excluded class of a path, or nothing.
class_of() {
  local i
  for i in "${!CLASS_REGEXES[@]}"; do
    if [[ "$1" =~ ${CLASS_REGEXES[$i]} ]]; then
      printf '%s' "${CLASS_NAMES[$i]}"
      return 0
    fi
  done
}

# --check-globs: every EXCLUDED_CLASSES glob must match a tracked file, so a
# renamed or deleted path cannot silently drop out of its class.
if [[ "${1:-}" == "--check-globs" ]]; then
  # -z for the same reason as changed_paths: unquoted, byte-exact paths.
  tracked=()
  while IFS= read -r -d '' f; do tracked+=("$f"); done < <(git ls-files -z)
  # The process substitution hides git's exit status; an empty list catches a failure.
  ((${#tracked[@]} > 0)) || die "git ls-files listed nothing (run from a checkout)"
  stale=0
  for i in "${!CLASS_REGEXES[@]}"; do
    hit=0
    for f in "${tracked[@]}"; do
      if [[ "$f" =~ ${CLASS_REGEXES[$i]} ]]; then
        hit=1
        break
      fi
    done
    if ((!hit)); then
      echo "safe-merge: stale glob, matches no tracked file: ${EXCLUDED_CLASSES[$i]}" >&2
      stale=1
    fi
  done
  ((!stale)) || exit 1
  echo "safe-merge: all ${#EXCLUDED_CLASSES[@]} excluded-class globs match a tracked file"
  exit 0
fi

if [[ "${1:-}" == "--classify" ]]; then
  shift
  (($# > 0)) || usage
  for p in "$@"; do
    c="$(class_of "$p")"
    printf '%s\t%s\n' "${c:--}" "$p"
  done
  exit 0
fi

pr=""
dry_run=0
for arg in "$@"; do
  case "$arg" in
    --dry-run) dry_run=1 ;;
    -h | --help) usage ;;
    -*) echo "safe-merge: unknown option: $arg" >&2; usage ;;
    *)
      [[ -z "$pr" ]] || usage
      pr="$arg"
      ;;
  esac
done
[[ "$pr" =~ ^[0-9]+$ ]] || usage

command -v gh > /dev/null || die "gh not found on PATH"
command -v jq > /dev/null || die "jq not found on PATH"
command -v git > /dev/null || die "git not found on PATH"
git rev-parse --git-dir > /dev/null 2>&1 || die "not inside a git checkout"

repo_json="$(gh repo view --json nameWithOwner)" || die "cannot resolve repo (run from a checkout)"
repo="$(jq -r '.nameWithOwner' <<< "$repo_json")" || die "cannot read repo name"
[[ "$repo" =~ ^[^/]+/[^/]+$ ]] || die "unexpected repo name: $repo"

refusals=()
refuse() { refusals+=("$*"); }

fetch_pr() { gh api "repos/$repo/pulls/$pr"; }

pr_json="$(fetch_pr)" || die "cannot fetch PR #$pr in $repo"
# `mergeable` is null while GitHub computes it; poll briefly.
for _ in 1 2 3 4 5; do
  [[ "$(jq -r '.mergeable' <<< "$pr_json")" != "null" ]] && break
  sleep "$POLL_SLEEP"
  pr_json="$(fetch_pr)" || die "cannot fetch PR #$pr in $repo"
done

state="$(jq -r '.state' <<< "$pr_json")" || die "malformed PR JSON"
draft="$(jq -r '.draft' <<< "$pr_json")" || die "malformed PR JSON"
mergeable="$(jq -r '.mergeable' <<< "$pr_json")" || die "malformed PR JSON"
mstate="$(jq -r '.mergeable_state // "unknown"' <<< "$pr_json")" || die "malformed PR JSON"
head_sha="$(jq -r '.head.sha' <<< "$pr_json")" || die "malformed PR JSON"
base_ref="$(jq -r '.base.ref' <<< "$pr_json")" || die "malformed PR JSON"
[[ "$head_sha" =~ ^[0-9a-f]{40}$ ]] || die "cannot resolve head SHA for PR #$pr"
[[ "$base_ref" =~ ^[A-Za-z0-9._/-]+$ ]] || die "cannot resolve base branch for PR #$pr"

[[ "$state" == "open" ]] || refuse "PR is $state, not open"
[[ "$draft" == "false" ]] || refuse "PR is a draft (draft=$draft)"
[[ "$mergeable" == "true" ]] || refuse "PR is not mergeable (mergeable=$mergeable, state=$mstate)"

# --- checks on the head SHA ---

# Required contexts come from branch protection at run time, so the list
# cannot drift from GitHub's. Unreadable or empty fails closed.
prot="$(gh api "repos/$repo/branches/$base_ref/protection")" \
  || die "cannot read branch protection of $base_ref (needed for the required checks)"
# One "name<TAB>app id" line per required check. checks[] carries the app;
# a bare contexts[] entry, or an app id of null or -1 ("any app"), is pinned to
# the Actions app, so a same-named check from another app cannot satisfy it.
required_tsv="$(jq -r --argjson actions "$ACTIONS_APP_ID" '
  .required_status_checks as $r
  | ([($r.checks // [])[] | {name: .context, app: (if (.app_id // -1) == -1 then $actions else .app_id end)}]) as $checks
  | $checks + [($r.contexts // [])[] | select(. as $c | $checks | map(.name) | index($c) | not) | {name: ., app: $actions}]
  | unique_by(.name) | .[] | [.name, (.app | tostring)] | @tsv' <<< "$prot")" \
  || die "malformed branch protection JSON for $base_ref"
[[ -n "$required_tsv" ]] || die "branch protection of $base_ref names no required checks; refusing to judge a PR against nothing"
required="$(cut -f1 <<< "$required_tsv")"

head_runs="$(gh api --paginate "repos/$repo/commits/$head_sha/check-runs?per_page=100" | jq -s '[.[].check_runs[]?]')" \
  || die "cannot read check-runs for $head_sha"
jq -e 'type == "array" and all(.[];
    type == "object" and (.id | type) == "number" and (.name | type) == "string"
    and (.status | type) == "string" and (.conclusion | type) as $c | $c == "string" or $c == "null")' \
  <<< "$head_runs" > /dev/null || die "malformed check-runs for $head_sha (need id, name, status, conclusion on every run)"

while IFS=$'\t' read -r name app; do
  [[ -n "$name" ]] || continue
  [[ "$app" =~ ^[0-9]+$ ]] || die "required check '$name' has no usable app id ($app)"
  # Latest run (highest id) of this name FROM THIS APP wins, so a re-run
  # replaces an earlier failure and another app's same-named run counts for nothing.
  verdict="$(jq -r --arg n "$name" --arg a "$app" '
    [.[] | select(.name == $n and ((.app.id // "none") | tostring) == $a)] | sort_by(.id) | last
    | if . == null then "missing"
      elif .status != "completed" then "pending (" + .status + ")"
      elif .conclusion == "success" then "ok"
      else "failed (" + (.conclusion // "no conclusion") + ")" end' <<< "$head_runs")" \
    || die "malformed check-runs: cannot judge required check '$name'"
  [[ "$verdict" == "ok" ]] || refuse "required check '$name' (app $app) is $verdict on head ${head_sha:0:12}"
done <<< "$required_tsv"

named="$(jq -R . <<< "$required" | jq -s .)" || die "cannot build the required-check list"
# Captured, not read from `< <(jq ...)`: a jq error there is invisible to
# set -e, the loop would see no lines and the merge would go ahead.
others="$(jq -r --argjson named "$named" '
  group_by(.name) | map(sort_by(.id) | last)
  | map(select(.name as $n | $named | index($n) | not))
  | .[]
  | (if .status != "completed" then "pending (" + .status + ")"
     elif (.conclusion | IN("success", "skipped", "neutral")) then empty
     else "failed (" + (.conclusion // "no conclusion") + ")" end) as $v
  | [.name, $v] | @tsv' <<< "$head_runs")" \
  || die "malformed check-runs: cannot judge the other checks on $head_sha"
while IFS=$'\t' read -r name verdict; do
  [[ -n "$name" ]] || continue
  refuse "check '$name' is $verdict on head ${head_sha:0:12}"
done <<< "$others"

# --- git: up to date, or batch mode ---

base_tmp="refs/safe-merge/$pr/base"
head_tmp="refs/safe-merge/$pr/head"
# On every exit, including INT and TERM: drop the fetched refs (a worktree
# shares refs with the main repo, so they would pile up there) and the scratch
# directory. The trap is armed before the directory exists, so no window
# leaves one behind. mktemp makes it under $TMPDIR, else /tmp.
scratch=""
cleanup() {
  git update-ref -d "$base_tmp" 2> /dev/null || true
  git update-ref -d "$head_tmp" 2> /dev/null || true
  [[ -z "$scratch" ]] || rm -rf -- "$scratch"
}
trap cleanup EXIT
# Explicit, not relied on: bash 5.2 already runs the EXIT trap on TERM
# (probed 2026-12-03), so these only pin the exit codes and the behaviour.
trap 'exit 130' INT
trap 'exit 143' TERM
scratch="$(mktemp -d)" || die "mktemp failed"
git fetch --quiet --no-tags "$REMOTE" "+refs/heads/$base_ref:$base_tmp" "+refs/pull/$pr/head:$head_tmp" \
  || die "cannot fetch $base_ref and refs/pull/$pr/head from $REMOTE"
base_sha="$(git rev-parse --verify "$base_tmp^{commit}")" || die "cannot resolve fetched $base_ref"
fetched_head="$(git rev-parse --verify "$head_tmp^{commit}")" || die "cannot resolve fetched PR head"
if [[ "$fetched_head" != "$head_sha" ]]; then
  refuse "PR head moved: GitHub reports ${head_sha:0:12}, $REMOTE has ${fetched_head:0:12}; re-run"
fi

# The tested base is approximated by the merge base. The run actually tested
# the PR merged into the base tip of its run start, a descendant of the merge
# base, so `merge-base..base` is a SUPERSET of `tested-base..base`: this can
# over-refuse, never under-refuse. Once ci-tested-tree records the tested base
# (agent-os-l5yo), switch to that record.
merge_base="$(git merge-base "$base_sha" "$fetched_head")" || die "no merge base between $base_ref and PR #$pr"

# Print one path per line, made safe for the line-based checks below: a path
# holding a newline cannot be one line, so it is printed escaped behind a
# leading `"`, which the unparseable-path refusal catches.
emit_path() {
  if [[ "$1" == *$'\n'* ]]; then
    printf '"%s\n' "${1//$'\n'/\\n}"
  else
    printf '%s\n' "$1"
  fi
}

# Changed paths between two commits, renames and copies counted on both sides.
# Read with -z: without it git C-quotes a path holding non-ASCII bytes or `"`
# ("scripts/caf\303\251.sh"), and the quote defeats every anchored class regex.
# -z records are NUL-separated: a status, then one path, or two for R and C.
changed_paths() {
  local raw="$scratch/diff" status a b
  git diff -z --name-status -M -C "$1" "$2" > "$raw" || return 1
  while IFS= read -r -d '' status; do
    IFS= read -r -d '' a || return 1
    emit_path "$a"
    case "$status" in
      R* | C*)
        IFS= read -r -d '' b || return 1
        emit_path "$b"
        ;;
    esac
  done < "$raw"
}

pr_files="$(changed_paths "$merge_base" "$fetched_head")" || die "cannot diff PR #$pr"
pr_files="$(sort -u <<< "$pr_files")"
[[ -n "$pr_files" ]] || refuse "PR changes no files against $base_ref"

up_to_date=0
if git merge-base --is-ancestor "$base_sha" "$fetched_head"; then
  up_to_date=1
fi

mode="up-to-date"
if ((!up_to_date)); then
  mode="batch"
  excluded_hit=0
  while IFS= read -r f; do
    [[ -n "$f" ]] || continue
    # Backstop: a quoted or escaped path cannot be classified, so refuse it.
    if [[ "$f" == '"'* ]]; then
      excluded_hit=1
      refuse "cannot classify path $f (quoted or holds a newline) and the PR is behind $base_ref: rebase onto $base_ref and re-test"
      continue
    fi
    c="$(class_of "$f")"
    if [[ -n "$c" ]]; then
      excluded_hit=1
      refuse "'$f' is in excluded class '$c' and the PR is behind $base_ref (${base_sha:0:12} is not in its head): rebase onto $base_ref and re-test"
    fi
  done <<< "$pr_files"

  base_files="$(changed_paths "$merge_base" "$base_sha")" || die "cannot diff $base_ref since the merge base"
  base_files="$(sort -u <<< "$base_files")"
  while IFS= read -r f; do
    [[ -n "$f" ]] || continue
    if [[ "$f" == '"'* ]]; then
      refuse "cannot classify $base_ref-side path $f (holds a newline): rebase onto $base_ref and re-test"
      continue
    fi
    c="$(class_of "$f")"
    if [[ -n "$c" && "$BASE_SIDE_CLASSES" == *" $c "* ]]; then
      refuse "$base_ref changed '$f' (excluded class '$c') since ${merge_base:0:12} and the PR was never tested against it: rebase onto $base_ref and re-test"
    fi
  done <<< "$base_files"

  if ((!excluded_hit)); then
    overlap="$(comm -12 <(printf '%s\n' "$pr_files") <(printf '%s\n' "$base_files"))"
    while IFS= read -r f; do
      [[ -n "$f" ]] || continue
      refuse "'$f' changed both in the PR and on $base_ref since ${merge_base:0:12}: rebase onto $base_ref and re-test"
    done <<< "$overlap"
  fi
fi

# Predicted landed tree. Exit 1 is a conflict; anything else is a tool error.
set +e
mt_out="$(git merge-tree --write-tree "$base_sha" "$fetched_head" 2> "$scratch/merge-tree.err")"
mt_rc=$?
set -e
predicted_tree=""
case "$mt_rc" in
  0) predicted_tree="$(head -n 1 <<< "$mt_out")" ;;
  1) refuse "git merge-tree of $base_ref and the PR head is not clean: rebase onto $base_ref and re-test" ;;
  *) die "git merge-tree failed (exit $mt_rc; needs git >= 2.38): $(cat "$scratch/merge-tree.err")" ;;
esac
head_tree="$(git rev-parse --verify "$fetched_head^{tree}")" || die "cannot resolve PR head tree"

echo "safe-merge: PR #$pr head ${head_sha:0:12}, $base_ref ${base_sha:0:12}, merge base ${merge_base:0:12}"
echo "safe-merge: predicted landed tree ${predicted_tree:-<none>}"
echo "safe-merge: PR head tree          $head_tree"

if ((${#refusals[@]} > 0)); then
  echo "safe-merge: VERDICT refused"
  echo "safe-merge: REFUSED PR #$pr ($repo, head ${head_sha:0:12}):" >&2
  for r in "${refusals[@]}"; do echo "  - $r" >&2; done
  exit 1
fi

echo "safe-merge: VERDICT $mode"
if ((dry_run)); then
  echo "safe-merge: DRY RUN, would squash-merge PR #$pr ($repo) at head $head_sha"
  exit 0
fi

# --match-head-commit makes GitHub reject the merge if the head moved. It does
# not pin the base: the landed-tree comparison below catches a moved base.
gh pr merge "$pr" --repo "$repo" --squash --match-head-commit "$head_sha" \
  || die "gh pr merge failed for PR #$pr"

merge_sha=""
for _ in 1 2 3 4 5; do
  after="$(fetch_pr)" || die "merged, but cannot re-read PR #$pr"
  if [[ "$(jq -r '.merged' <<< "$after")" == "true" ]]; then
    merge_sha="$(jq -r '.merge_commit_sha // empty' <<< "$after")"
    [[ -z "$merge_sha" ]] || break
  fi
  sleep "$POLL_SLEEP"
done
[[ "$merge_sha" =~ ^[0-9a-f]{40}$ ]] || die "merge requested but no merge SHA visible yet; check PR #$pr"

git fetch --quiet --no-tags "$REMOTE" "+refs/heads/$base_ref:$base_tmp" || die "merged as $merge_sha, but cannot fetch $base_ref"
landed_tree="$(git rev-parse --verify "$merge_sha^{tree}")" || die "merged as $merge_sha, but it is not in the fetched $base_ref"

echo "safe-merge: merged PR #$pr ($repo) as $merge_sha (head was $head_sha)"
echo "safe-merge: landed tree    $landed_tree"
echo "safe-merge: predicted tree $predicted_tree"
if [[ "$landed_tree" != "$predicted_tree" ]]; then
  echo "safe-merge: MISMATCH: the landed tree is not the one checked. $base_ref most likely moved between the check and the merge." >&2
  echo "  Inspect: git diff $predicted_tree $landed_tree" >&2
  echo "  CI on $base_ref is the gate for this tree; do not tag or deploy before it is green." >&2
  exit 3
fi
echo "safe-merge: landed tree matches the predicted tree"
