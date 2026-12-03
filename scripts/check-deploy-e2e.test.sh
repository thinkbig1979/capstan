#!/usr/bin/env bash
# Tests for scripts/check-deploy-e2e.sh (agent-os-w1bg). Runs the script in a
# throwaway git repo against a stub `gh` that serves fixture JSON through real
# jq, so the script's --jq filters are exercised as written. No network.
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-deploy-e2e.sh"
command -v jq >/dev/null 2>&1 || { echo "check-deploy-e2e.test: jq required" >&2; exit 2; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/fx" "$work/repo"

# Stub gh: `gh api <path> --jq <filter>`. Fixtures by path:
#   runs?head_sha=X  -> fx/sha-X.json   runs?branch=main -> fx/main.json
#   runs/ID/jobs     -> fx/jobs-ID.json  missing file -> empty list
#   fx/fail present  -> every call exits 1 (API error); fx/fail-sha,
#   fx/fail-main, fx/fail-jobs fail only that one call
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
fx="$GH_STUB_FX"
[ -e "$fx/fail" ] && { echo "HTTP 502" >&2; exit 1; }
path="$2"; filter="$4"
case "$path" in
  */jobs*) [ -e "$fx/fail-jobs" ] && exit 1 ;;
  *head_sha=*) [ -e "$fx/fail-sha" ] && exit 1 ;;
  *branch=main*) [ -e "$fx/fail-main" ] && exit 1 ;;
esac
case "$path" in
  */jobs*) id=${path%/jobs*}; id=${id##*/}; f="$fx/jobs-$id.json"; empty='{"jobs":[]}' ;;
  *head_sha=*) s=${path#*head_sha=}; s=${s%%&*}; f="$fx/sha-$s.json"; empty='{"workflow_runs":[]}' ;;
  *branch=main*) f="$fx/main.json"; empty='{"workflow_runs":[]}' ;;
  *) echo "stub gh: unexpected path $path" >&2; exit 3 ;;
esac
if [ -f "$f" ]; then jq -r "$filter" "$f"; else echo "$empty" | jq -r "$filter"; fi
STUB
chmod +x "$work/bin/gh"

cd "$work/repo" || exit 2
git init -q . && git config user.email t@t && git config user.name t
echo a >f && git add f && git commit -qm A && A=$(git rev-parse HEAD)
git commit -q --allow-empty -m A2 && A2=$(git rev-parse HEAD)   # same tree as A
echo b >f && git commit -qam B && B=$(git rev-parse HEAD)       # different tree

run() { printf '{"workflow_runs":[{"id":%s,"head_sha":"%s","event":"%s","status":"completed","conclusion":"%s"}]}' "$1" "$2" "$3" "$4"; }
jobs() { # jobs <id> <backup-flow conclusion> <auth-session conclusion>
  printf '{"jobs":[{"name":"Playwright backup-flow suite","conclusion":"%s"},{"name":"Playwright auth-session suite","conclusion":"%s"}]}' "$2" "$3" >"$work/fx/jobs-$1.json"; }

pass=0 fail=0
check() { # check <name> <expected exit> <ref>
  local out code
  out=$(PATH="$work/bin:$PATH" GH_STUB_FX="$work/fx" bash "$SCRIPT" "$3" 2>&1); code=$?
  if [ "$code" = "$2" ]; then pass=$((pass+1)); echo "ok   $1 (exit $code)"
  else fail=$((fail+1)); echo "FAIL $1: want exit $2, got $code"; printf '     %s\n' "$out"; fi
}
reset() { rm -f "$work/fx"/*; }

reset; run 1 "$A" push success >"$work/fx/sha-$A.json"; jobs 1 success success
check "green run on the commit passes" 0 "$A"

reset; check "no runs at all refuses" 1 "$A"

reset; run 2 "$A" push success >"$work/fx/sha-$A.json"; jobs 2 success skipped
check "a skipped auth-session job refuses" 1 "$A"

reset; run 3 "$A" schedule success >"$work/fx/sha-$A.json"; jobs 3 skipped success
check "a skipped backup-flow job refuses" 1 "$A"

reset; run 4 "$A" push success >"$work/fx/sha-$A.json"
printf '{"jobs":[{"name":"Playwright backup-flow suite","conclusion":"success"}]}' >"$work/fx/jobs-4.json"
check "a run missing the auth-session job refuses" 1 "$A"

reset; run 5 "$A" push failure >"$work/fx/sha-$A.json"; jobs 5 success success
check "a failed run refuses even when every job says success" 1 "$A"

reset; run 12 "$A" push success >"$work/fx/sha-$A.json"
check "a run with no jobs refuses" 1 "$A"

reset; run 6 "$A2" schedule success >"$work/fx/main.json"; jobs 6 success success
check "a green nightly on another commit with the same tree passes" 0 "$A"

reset; run 7 "$B" schedule success >"$work/fx/main.json"; jobs 7 success success
check "a green run on a different tree refuses" 1 "$A"

reset; run 8 "$A" pull_request success >"$work/fx/sha-$A.json"; jobs 8 success success
check "a pull_request run does not count" 1 "$A"

reset; run 9 "$A" push success >"$work/fx/sha-$A.json"; touch "$work/fx/fail"
check "an API error cannot decide" 2 "$A"

for which in sha main jobs; do
  reset; run 10 "$A" push success >"$work/fx/sha-$A.json"; jobs 10 success success; touch "$work/fx/fail-$which"
  check "an API error on the $which call alone cannot decide" 2 "$A"
done

reset; run 11 "$A" push success >"$work/fx/sha-$A.json"
printf '{"jobs":[{"name":"Playwright backup-flow suite","conclusion":"success"},{"name":"Playwright auth-session suite","conclusion":"success"},{"name":"new job","conclusion":"skipped"}]}' >"$work/fx/jobs-11.json"
check "any other job not success refuses" 1 "$A"

reset; check "an unresolvable ref cannot decide" 2 "no-such-ref"

echo "check-deploy-e2e.test: $pass passed, $fail failed"
[ "$fail" = 0 ]
