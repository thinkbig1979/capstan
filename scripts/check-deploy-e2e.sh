#!/usr/bin/env bash
# scripts/check-deploy-e2e.sh <sha-or-tag>
#
# Deploy gate (agent-os-w1bg, capacity-rules §4): a deploy requires a green
# full e2e on the tree being deployed. Exits 0 only when GitHub Actions holds a
# completed, successful run of .github/workflows/e2e-backup.yml whose head
# commit has the SAME TREE as <sha-or-tag>, and every job in that run concluded
# "success" (a skipped job is not a pass), including both suites named below.
#
# Despite its name, e2e-backup.yml is the full e2e suite: its backup-flow job
# runs `npx playwright test` with no spec path (every spec except
# auth-session), and its auth-session job runs the rest. It runs on every PR,
# every push to main, nightly and on dispatch.
#
# §7.1 note: main CI may skip test jobs on a tree a PR run already passed. That
# skip must never apply to e2e-backup.yml, or push runs stop producing this
# record. If it ever does, the skipped jobs conclude "skipped", not "success",
# and this check refuses: it fails closed rather than reading a skip as green.
#
# Run it from inside a clone of the repo (it resolves the ref and the
# candidate runs' trees with local git; a run whose commit is not present
# locally cannot be tree-matched and does not count, so `git fetch` first).
#
# Exit codes: 0 green e2e found; 1 no green e2e for this tree; 2 could not
# decide (bad ref, gh missing, API error). The runbook treats 1 and 2 alike:
# no deploy.
set -uo pipefail

WORKFLOW="e2e-backup.yml"
REQUIRED_JOBS=("Playwright backup-flow suite" "Playwright auth-session suite")

die() { echo "check-deploy-e2e: $*" >&2; exit 2; }

[ $# -eq 1 ] || die "usage: $0 <sha-or-tag>"
command -v gh >/dev/null 2>&1 || die "gh CLI not found"

sha=$(git rev-parse --verify --quiet "$1^{commit}") || die "cannot resolve '$1' to a commit"
tree=$(git rev-parse "$sha^{tree}") || die "cannot read the tree of $sha"
echo "target: $1 = commit $sha, tree $tree"

base="repos/{owner}/{repo}/actions/workflows/$WORKFLOW/runs"
# pull_request runs are excluded: they test the PR's merge commit, whose tree
# is not the tree of the head_sha the API reports for them.
pick='.workflow_runs[] | select(.status == "completed" and .conclusion == "success" and .event != "pull_request") | "\(.id) \(.head_sha) \(.event)"'

# Candidates: green runs on the commit itself, plus recent green runs on main
# (a nightly or push on another commit with the identical tree also counts).
by_sha=$(gh api "$base?head_sha=$sha&per_page=100" --jq "$pick") || die "GitHub API error listing runs for $sha"
on_main=$(gh api "$base?branch=main&status=success&per_page=100" --jq "$pick") || die "GitHub API error listing main runs"

seen=" "
while read -r id head event; do
  [ -n "${id:-}" ] || continue
  case "$seen" in *" $id "*) continue ;; esac
  seen="$seen$id "
  run_tree=$(git rev-parse --verify --quiet "$head^{tree}") || {
    echo "skip run $id: commit $head not present locally"; continue; }
  [ "$run_tree" = "$tree" ] || continue
  jobs=$(gh api "repos/{owner}/{repo}/actions/runs/$id/jobs?per_page=100" \
    --jq '.jobs[] | "\(.conclusion)\t\(.name)"') || die "GitHub API error reading jobs of run $id"
  ok=1
  # An empty list reaches grep as one empty line, which is not success, so
  # it refuses here and again in the required-jobs loop below.
  if command grep -qv $'^success\t' <<<"$jobs"; then
    ok=0
  fi
  for want in "${REQUIRED_JOBS[@]}"; do
    command grep -qxF "success	$want" <<<"$jobs" || ok=0
  done
  if [ "$ok" = 1 ]; then
    echo "GREEN: run $id ($event) on $head, same tree, all jobs success"
    exit 0
  fi
  echo "run $id ($event) on $head has the tree but not every job succeeded:"
  printf '  %s\n' "$jobs"
done <<EOF
$by_sha
$on_main
EOF

echo "REFUSE: no green $WORKFLOW run on tree $tree. Run the e2e (gh workflow run $WORKFLOW --ref main) and wait for it." >&2
exit 1
