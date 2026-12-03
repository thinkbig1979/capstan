#!/usr/bin/env bash
# Offline tests for scripts/safe-merge.sh (agent-os-zq6l). No network, no
# GitHub: a fake `gh` on PATH serves fixture JSON, and `origin` is a local bare
# repo carrying refs/heads/main and refs/pull/<n>/head.
#
# Usage: bash scripts/safe-merge.test.sh     (exit 0 = all cases passed)

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/safe-merge.sh"
[[ -f "$SCRIPT" ]] || { echo "safe-merge.test: $SCRIPT not found"; exit 1; }

ROOT="$(mktemp -d)" || { echo "safe-merge.test: mktemp failed"; exit 1; }
trap 'rm -rf "$ROOT"' EXIT

export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.invalid
export GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.invalid
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export SAFE_MERGE_SLEEP=0
# The script's scratch dirs land here, so a leak is visible to no_refs_left
# and never reaches the real /tmp.
export TMPDIR="$ROOT/tmp"
mkdir -p "$TMPDIR"

REQUIRED=("Build, vet, and unit tests" "Lint (golangci-lint)")
PR=7

# --- fake gh ---
mkdir -p "$ROOT/bin"
cat > "$ROOT/bin/gh" << 'GH'
#!/usr/bin/env bash
# Fake gh for safe-merge.test.sh. State lives in $FX.
set -euo pipefail
echo "$*" >> "$FX/gh-calls"
case "$1 ${2:-}" in
  "repo view") echo '{"nameWithOwner":"o/capstan"}'; exit 0 ;;
  "pr merge")
    if [[ -f "$FX/hang-merge" ]]; then
      # Signal case: hold the merge call open, then fail without merging.
      touch "$FX/merge-started"
      sleep 2
      exit 1
    fi
    echo "$*" > "$FX/merge-args"
    # Simulate GitHub's squash: one commit on main whose tree is main+head.
    export GIT_DIR="$FX/origin.git"
    if [[ -f "$FX/move-main-before-merge" ]]; then
      t="$(git hash-object -w --stdin <<< "moved")"
      # Add moved.txt on top of main.
      idx="$FX/idx"; rm -f "$idx"
      GIT_INDEX_FILE="$idx" git read-tree main
      GIT_INDEX_FILE="$idx" git update-index --add --cacheinfo "100644,$t,moved.txt"
      nt="$(GIT_INDEX_FILE="$idx" git write-tree)"
      nc="$(git commit-tree "$nt" -p main -m "main moved")"
      git update-ref refs/heads/main "$nc"
    fi
    head="$(git rev-parse "refs/pull/$3/head")"
    tree="$(git merge-tree --write-tree main "$head" | head -n 1)"
    sq="$(git commit-tree "$tree" -p main -m "squash #$3")"
    git update-ref refs/heads/main "$sq"
    jq --arg s "$sq" '.merged = true | .state = "closed" | .merge_commit_sha = $s' "$FX/pr.json" > "$FX/pr.tmp"
    mv "$FX/pr.tmp" "$FX/pr.json"
    exit 0 ;;
esac
if [[ "$1" == "api" ]]; then
  shift
  [[ "$1" != "--paginate" ]] || shift
  case "$1" in
    */pulls/*) cat "$FX/pr.json" ;;
    */protection) [[ -f "$FX/protection.json" ]] || { echo "HTTP 404" >&2; exit 1; }; cat "$FX/protection.json" ;;
    */check-runs*) cat "$FX/runs.json" ;;
    *) echo "fake gh: unexpected api path $1" >&2; exit 1 ;;
  esac
  exit 0
fi
echo "fake gh: unexpected call: $*" >&2
exit 1
GH
chmod +x "$ROOT/bin/gh"
export PATH="$ROOT/bin:$PATH"

# --- fixture builders ---

# new_fixture NAME: bare origin with a base commit on main, a seed clone in
# $SEED, a fresh working clone in $WORK. Exports FX.
new_fixture() {
  export FX="$ROOT/$1"
  mkdir -p "$FX"
  git init --quiet --bare -b main "$FX/origin.git"
  SEED="$FX/seed"
  git init --quiet -b main "$SEED"
  mkdir -p "$SEED/backend/internal/database" "$SEED/frontend/src"
  printf 'a\n' > "$SEED/a.txt"
  printf 'package database\n' > "$SEED/backend/internal/database/migrations.go"
  printf 'export const x = 1\n' > "$SEED/frontend/src/x.ts"
  git -C "$SEED" add -A && git -C "$SEED" commit --quiet -m base
  git -C "$SEED" remote add origin "$FX/origin.git"
  git -C "$SEED" push --quiet origin main
  BASE="$(git -C "$SEED" rev-parse HEAD)"
  # One required check via checks[] with its app, one via a bare contexts[] entry.
  printf '{"required_status_checks":{"contexts":["%s","%s"],"checks":[{"context":"%s","app_id":15368}]}}\n' \
    "${REQUIRED[0]}" "${REQUIRED[1]}" "${REQUIRED[0]}" > "$FX/protection.json"
}

# commit_on REF FROM PATH CONTENT...: commit files on top of FROM, set REF in seed.
commit_on() {
  local ref="$1" from="$2"; shift 2
  git -C "$SEED" checkout --quiet -B "$ref" "$from"
  while (($# > 0)); do
    mkdir -p "$(dirname "$SEED/$1")"
    printf '%s\n' "$2" > "$SEED/$1"
    git -C "$SEED" add -- "$1"
    shift 2
  done
  git -C "$SEED" commit --quiet -m "$ref"
  git -C "$SEED" rev-parse HEAD
}

# advance_main PATH CONTENT...: move origin main forward.
advance_main() {
  local c
  c="$(commit_on main "$(git -C "$SEED" rev-parse main)" "$@")"
  git -C "$SEED" push --quiet origin main
}

# publish_pr SHA [CHECK_CONCLUSION]: refs/pull/$PR/head, pr.json, runs.json.
publish_pr() {
  local sha="$1" concl="${2:-success}"
  git -C "$SEED" push --quiet origin "$sha:refs/pull/$PR/head"
  printf '{"state":"open","draft":false,"mergeable":true,"mergeable_state":"clean","merged":false,"head":{"sha":"%s"},"base":{"ref":"main"}}\n' "$sha" > "$FX/pr.json"
  printf '{"check_runs":[{"id":1,"name":"%s","head_sha":"%s","status":"completed","conclusion":"%s","app":{"id":15368}},{"id":2,"name":"%s","head_sha":"%s","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"Docs structure and coverage gates","head_sha":"%s","status":"completed","conclusion":"success","app":{"id":15368}}]}\n' \
    "${REQUIRED[0]}" "$sha" "$concl" "${REQUIRED[1]}" "$sha" "$sha" > "$FX/runs.json"
  WORK="$FX/work"
  rm -rf "$WORK"
  git clone --quiet "$FX/origin.git" "$WORK"
}

# run_merge ARGS...: run the script in $WORK; sets OUT and RC.
run_merge() {
  OUT="$(cd "$WORK" && bash "$SCRIPT" "$@" 2>&1)"
  RC=$?
}

PASS=0
FAIL=0
CASE=""
ok() { PASS=$((PASS + 1)); echo "ok   - $CASE"; }
bad() {
  FAIL=$((FAIL + 1))
  echo "FAIL - $CASE: $*"
  echo "$OUT" | sed 's/^/       | /'
}
expect_rc() { [[ "$RC" == "$1" ]] || { bad "exit $RC, want $1"; return 1; }; }
expect_out() { [[ "$OUT" == *"$1"* ]] || { bad "output lacks: $1"; return 1; }; }
expect_no_out() { [[ "$OUT" != *"$1"* ]] || { bad "output has: $1"; return 1; }; }
no_refs_left() {
  local left
  left="$(git -C "$WORK" for-each-ref refs/safe-merge)"
  [[ -z "$left" ]] || { bad "refs left behind: $left"; return 1; }
  left="$(ls -A "$TMPDIR")"
  [[ -z "$left" ]] || { bad "scratch left behind in TMPDIR: $left"; return 1; }
}
no_merge_call() { [[ ! -e "$FX/merge-args" ]] || { bad "gh pr merge was called: $(cat "$FX/merge-args")"; return 1; }; }

# --- cases ---

CASE="A: excluded-class PR behind main is refused, naming the file and its class"
new_fixture a
head="$(commit_on pr "$BASE" backend/internal/database/migrations.go 'package database // v2')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out "'backend/internal/database/migrations.go' is in excluded class 'schema' and the PR is behind main" \
  && expect_out "VERDICT refused" && no_merge_call && no_refs_left && ok

CASE="A2: the same refusal under --dry-run"
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "excluded class 'schema'" && no_merge_call && ok

CASE="B: the same excluded-class PR rebased onto main passes (dry run)"
new_fixture b
advance_main a.txt 'a2'
head="$(commit_on pr "$(git -C "$SEED" rev-parse main)" backend/internal/database/migrations.go 'package database // v2')"
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 0 && expect_out "VERDICT up-to-date" && expect_out "DRY RUN" && no_merge_call && ok

CASE="C: a file-disjoint PR behind main passes in batch mode (dry run, no merge call)"
new_fixture c
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 0 && expect_out "VERDICT batch" && no_merge_call && ok

CASE="D: a PR behind main that changes a file main also changed is refused"
new_fixture d
head="$(commit_on pr "$BASE" a.txt 'a-pr' frontend/src/x.ts 'export const x = 2')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "'a.txt' changed both in the PR and on main" && ok

CASE="E: a file-disjoint PR whose merge-tree conflicts (file vs directory) is refused"
new_fixture e
head="$(commit_on pr "$BASE" docs/notes/x.md 'n')"
advance_main docs/notes 'a file where the PR has a directory'
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "git merge-tree of main and the PR head is not clean" && expect_no_out "changed both" && ok

CASE="F: a failed required check is refused"
new_fixture f
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
publish_pr "$head" failure
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "required check 'Build, vet, and unit tests' (app 15368) is failed (failure)" && ok

CASE="G: unreadable branch protection is a tooling error, no merge"
new_fixture g
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
publish_pr "$head"
rm "$FX/protection.json"
run_merge "$PR"
expect_rc 2 && expect_out "cannot read branch protection" && no_merge_call && ok

CASE="H: a batch merge squashes with --match-head-commit and the landed tree matches"
new_fixture h
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
args="$(cat "$FX/merge-args" 2>/dev/null)"
expect_rc 0 && expect_out "landed tree matches the predicted tree" && no_refs_left \
  && { [[ "$args" == "pr merge $PR --repo o/capstan --squash --match-head-commit $head" ]] || bad "merge args: $args"; } && ok

CASE="I: main moving between the check and the merge exits 3 MISMATCH"
new_fixture i
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
publish_pr "$head"
touch "$FX/move-main-before-merge"
run_merge "$PR"
expect_rc 3 && expect_out "MISMATCH" && expect_out "CI on main is the gate" && ok

CASE="J: renaming a file OUT of an excluded path while behind main is refused"
new_fixture j
git -C "$SEED" checkout --quiet -B pr "$BASE"
git -C "$SEED" mv backend/internal/database/migrations.go backend/internal/database/old_migrations.go
git -C "$SEED" commit --quiet -m rename
head="$(git -C "$SEED" rev-parse HEAD)"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "'backend/internal/database/migrations.go' is in excluded class 'schema'" && ok

CASE="K: a PR head that moved after GitHub reported it is refused"
new_fixture k
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
publish_pr "$head"
newer="$(commit_on pr "$head" frontend/src/x.ts 'export const x = 3')"
git -C "$SEED" push --quiet origin "+$newer:refs/pull/$PR/head"
run_merge "$PR" --dry-run
expect_rc 1 && expect_out "PR head moved" && ok

CASE="L: one path per excluded class classifies, an ordinary path does not"
OUT="$(bash "$SCRIPT" --classify \
  backend/internal/database/migrations.go pnpm-lock.yaml frontend/pnpm-lock.yaml backend/go.sum \
  backend/tools/geterrors/go.sum .github/workflows/backend.yml scripts/safe-merge.sh \
  docker-compose.prod.yaml testing/tests/playwright/helpers/docker-fixture.ts \
  backend/internal/handlers/testhelpers_test.go backend/internal/middleware/csrf.go \
  frontend/src/components/auth/AuthPage.tsx frontend/src/pages/Dashboard.tsx \
  backend/internal/handlers/compose.go go.sum \
  frontend/tsconfig.app.json tsconfig.e2e.json frontend/knip.production.jsonc backend/testdata/env-files/simple.env 2>&1)"
RC=$?
want="schema	backend/internal/database/migrations.go
lockfile	pnpm-lock.yaml
lockfile	frontend/pnpm-lock.yaml
lockfile	backend/go.sum
lockfile	backend/tools/geterrors/go.sum
ci-config	.github/workflows/backend.yml
ci-config	scripts/safe-merge.sh
ci-config	docker-compose.prod.yaml
test-helpers	testing/tests/playwright/helpers/docker-fixture.ts
test-helpers	backend/internal/handlers/testhelpers_test.go
auth	backend/internal/middleware/csrf.go
auth	frontend/src/components/auth/AuthPage.tsx
-	frontend/src/pages/Dashboard.tsx
-	backend/internal/handlers/compose.go
lockfile	go.sum
ci-config	frontend/tsconfig.app.json
ci-config	tsconfig.e2e.json
ci-config	frontend/knip.production.jsonc
test-helpers	backend/testdata/env-files/simple.env"
expect_rc 0 && { [[ "$OUT" == "$want" ]] || bad "classify output differs"; } && ok

CASE="N: a non-ASCII excluded path behind main is refused, naming the path"
new_fixture n
head="$(commit_on pr "$BASE" "scripts/café.sh" 'echo hi')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out "'scripts/café.sh' is in excluded class 'ci-config'" && no_merge_call && ok

CASE="O: an excluded path holding a double quote behind main is refused, naming the path"
new_fixture o
head="$(commit_on pr "$BASE" 'frontend/src/test/a"b.ts' 'x')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out "'frontend/src/test/a\"b.ts' is in excluded class 'test-helpers'" && no_merge_call && ok

CASE="P: renaming OUT of a non-ASCII excluded path behind main is refused"
new_fixture p
advance_main "backend/internal/middleware/çsrf.go" 'package middleware'
git -C "$SEED" checkout --quiet -B pr main
mkdir -p "$SEED/backend/internal/web"
git -C "$SEED" mv "backend/internal/middleware/çsrf.go" "backend/internal/web/çsrf.go"
git -C "$SEED" commit --quiet -m rename
head="$(git -C "$SEED" rev-parse HEAD)"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out "'backend/internal/middleware/çsrf.go' is in excluded class 'auth'" && no_merge_call && ok

CASE="Q: a path holding a newline behind main is refused as unclassifiable"
new_fixture q
head="$(commit_on pr "$BASE" $'frontend/src/x\ny.ts' 'x')"
advance_main a.txt 'a2'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out 'cannot classify path "frontend/src/x\ny.ts' && no_merge_call && ok

# up_to_date_pr NAME: an up-to-date, otherwise mergeable PR, for the refusal cases.
up_to_date_pr() {
  new_fixture "$1"
  head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
  publish_pr "$head"
}
edit_json() { jq "$2" "$FX/$1" > "$FX/$1.tmp" && mv "$FX/$1.tmp" "$FX/$1"; }

CASE="R: a closed PR is refused"
up_to_date_pr r
edit_json pr.json '.state = "closed"'
run_merge "$PR"
expect_rc 1 && expect_out "PR is closed, not open" && no_merge_call && ok

CASE="S: a draft PR, and a PR with no draft field, are refused"
up_to_date_pr s
edit_json pr.json '.draft = true'
run_merge "$PR"
if expect_rc 1 && expect_out "PR is a draft (draft=true)" && no_merge_call; then
  edit_json pr.json 'del(.draft)'
  run_merge "$PR"
  expect_rc 1 && expect_out "PR is a draft (draft=null)" && no_merge_call && ok
fi

CASE="T: mergeable=false, and mergeable still null after polling, are refused"
up_to_date_pr t
edit_json pr.json '.mergeable = false | .mergeable_state = "dirty"'
run_merge "$PR"
if expect_rc 1 && expect_out "PR is not mergeable (mergeable=false, state=dirty)" && no_merge_call; then
  edit_json pr.json '.mergeable = null | .mergeable_state = "unknown"'
  run_merge "$PR"
  expect_rc 1 && expect_out "PR is not mergeable (mergeable=null, state=unknown)" && no_merge_call && ok
fi

CASE="U: a queued or failed NON-required check is refused"
up_to_date_pr u
edit_json runs.json '(.check_runs[] | select(.id == 3)) |= (.status = "queued" | .conclusion = null)'
run_merge "$PR"
if expect_rc 1 && expect_out "check 'Docs structure and coverage gates' is pending (queued)" && no_merge_call; then
  edit_json runs.json '(.check_runs[] | select(.id == 3)) |= (.status = "completed" | .conclusion = "failure")'
  run_merge "$PR"
  expect_rc 1 && expect_out "check 'Docs structure and coverage gates' is failed (failure)" && no_merge_call && ok
fi

CASE="V: a same-named required check from another app does not satisfy it (checks[] and contexts[] entries)"
up_to_date_pr v
edit_json runs.json '.check_runs |= map(.app.id = 999)'
run_merge "$PR"
expect_rc 1 && expect_out "required check 'Build, vet, and unit tests' (app 15368) is missing" \
  && expect_out "required check 'Lint (golangci-lint)' (app 15368) is missing" && no_merge_call && ok

CASE="W: in batch mode, main changing a lockfile, test helper or schema file is refused, naming it"
new_fixture w
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
advance_main frontend/pnpm-lock.yaml 'lock2' backend/testdata/f.env 'X=1' backend/internal/database/migrations.go 'package database // main'
publish_pr "$head"
run_merge "$PR"
expect_rc 1 && expect_out "main changed 'frontend/pnpm-lock.yaml' (excluded class 'lockfile')" \
  && expect_out "main changed 'backend/testdata/f.env' (excluded class 'test-helpers')" \
  && expect_out "main changed 'backend/internal/database/migrations.go' (excluded class 'schema')" && no_merge_call && ok

CASE="X: in batch mode, main changing ci-config or auth files is left to main CI (dry run passes)"
new_fixture x
head="$(commit_on pr "$BASE" frontend/src/x.ts 'export const x = 2')"
advance_main .github/workflows/ci.yml 'on: push' backend/internal/middleware/auth.go 'package middleware'
publish_pr "$head"
run_merge "$PR" --dry-run
expect_rc 0 && expect_out "VERDICT batch" && no_refs_left && ok

CASE="Y: a copy record (C) before an excluded path is parsed as two paths; the excluded path is still refused"
new_fixture y
big="$(seq 1 200)"
git -C "$SEED" checkout --quiet -B main "$BASE"
printf '%s\n' "$big" > "$SEED/frontend/src/big.ts"
git -C "$SEED" add -A && git -C "$SEED" commit --quiet -m big && git -C "$SEED" push --quiet origin main
BASE2="$(git -C "$SEED" rev-parse main)"
git -C "$SEED" checkout --quiet -B pr "$BASE2"
printf '%s\n201\n' "$big" > "$SEED/frontend/src/big.ts"
printf '%s\n' "$big" > "$SEED/frontend/src/big_copy.ts"
mkdir -p "$SEED/scripts" && printf 'echo\n' > "$SEED/scripts/zz.sh"
git -C "$SEED" add -A && git -C "$SEED" commit --quiet -m copy
head="$(git -C "$SEED" rev-parse HEAD)"
advance_main a.txt 'a2'
publish_pr "$head"
# Fixture proof: git must emit a C record for this diff, or the case tests nothing.
copies="$(git -C "$SEED" diff --name-status -M -C "$BASE2" "$head" | command grep -c '^C')"
run_merge "$PR"
if [[ "$copies" != 1 ]]; then
  bad "fixture produced $copies copy records, want 1"
else
  expect_rc 1 && expect_out "'scripts/zz.sh' is in excluded class 'ci-config'" && no_merge_call && no_refs_left && ok
fi

CASE="Z: TERM during the merge call still removes the scratch dir and the fetched refs (exit 143)"
up_to_date_pr z
touch "$FX/hang-merge"
(cd "$WORK" && exec bash "$SCRIPT" "$PR") > "$FX/z.out" 2>&1 &
zpid=$!
for _ in $(seq 1 100); do [[ -e "$FX/merge-started" ]] && break; sleep 0.1; done
kill -TERM "$zpid"
wait "$zpid"
RC=$?
OUT="$(cat "$FX/z.out")"
if [[ ! -e "$FX/merge-started" ]]; then
  bad "the script never reached gh pr merge"
else
  expect_rc 143 && no_refs_left && ok
fi

CASE="M: every excluded-class glob matches a tracked file in this repo; a stale one is caught"
# The real checkout keeps its own git config (CI may need safe.directory).
OUT="$(cd "$SCRIPT_DIR/.." && env -u GIT_CONFIG_GLOBAL -u GIT_CONFIG_NOSYSTEM bash "$SCRIPT" --check-globs 2>&1)"
RC=$?
expect_rc 0 && expect_out "excluded-class globs match a tracked file" && {
  # Control: a repo without the excluded paths must report stale globs.
  OUT="$(cd "$FX/work" && bash "$SCRIPT" --check-globs 2>&1)"
  RC=$?
  expect_rc 1 && expect_out "stale glob, matches no tracked file: ci-config|frontend/eslint.config.js"
} && ok

echo "safe-merge.test: $PASS passed, $FAIL failed"
((FAIL == 0 && PASS > 0))
