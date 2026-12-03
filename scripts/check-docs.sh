#!/usr/bin/env bash
# scripts/check-docs.sh
#
# Structural gate for the docs restructure epic (agent-os-yg1.8).
#
# This script checks facts, not prose quality: do the expected files exist,
# is the README free of headings that moved elsewhere, do relative markdown
# links resolve, is every backend env var documented. It is written BEFORE
# the target docs exist, so on the current tree it is expected to fail —
# every check below turns green only when the task that owns it lands. A
# check that passes today for the wrong reason (e.g. a link-extraction regex
# that matches nothing) is worse than no check at all, so see the inline
# notes on `readme-clean` and `links` for how each check was proven to be
# able to fail.
#
# Dependency-free by design: only grep, sed, find, wc, test (plus bash
# builtins for string handling, arrays and loops) — no markdown parser, no
# npm packages, no network access.
#
# This environment has been observed (project memory: eslint-exit-code-via-
# rtk) to rewrite commands via a shell hook that can return a bogus exit
# code for at least one tool. `command` below forces the real binary
# regardless of what may be aliased/shimmed in the calling shell.

set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

CHECK_NAMES="readme-size contributing readme-clean docs-tree links navigation env-coverage line-continuation networkidle-probes locator-count-guard ws-registration close-reason getter-errors ws-read-deadline path-containment trusted-networks compose-parity ticker-stop env-hand-parse project-name-lookup stack-write-callers rclone-delete-argv goroutine-sends settings-writes push-switch-writers full-row-selects arm-refusal pipefail-grep-q awk-portability analysis-caches dockerhub-pulls safe-merge"

REQUIRED_DOCS="docs/getting-started.md
docs/how-to/deploy-production.md
docs/how-to/configure-backups.md
docs/how-to/restore-a-backup.md
docs/how-to/migrate-from-dockge.md
docs/how-to/recover-admin-access.md
docs/how-to/upgrade-and-roll-back.md
docs/reference/configuration.md
docs/reference/api.md
docs/explanation/security-model.md
docs/explanation/architecture.md
docs/help/dashboard.md
docs/help/stack-page.md
docs/help/settings.md"

# Headings that belong to CONTRIBUTING.md / docs/ once the restructure lands,
# and must no longer appear in README.md.
FORBIDDEN_HEADINGS="Project Structure
Quick Commands
Development
Branch protection
Versioning
Rolling back"

# env-coverage exceptions, one "VAR|reason" per line.
#
# ENV_EXCLUDE: read via os.Getenv() in backend/ but not Capstan configuration
# (OS/runtime-provided), so forcing docs/reference/configuration.md to list
# them as operator settings would be documentation produced to satisfy the
# gate rather than to inform an operator.
ENV_EXCLUDE="HOME|OS-provided; sole use is a default-path join for GitSSHKey (backend/internal/config/config.go:74), not an operator-facing setting"

# ENV_INCLUDE: real Capstan configuration that the literal os.Getenv("...")
# scan below can't see (e.g. read via a named constant instead of a string
# literal) but that must still be documented. Enforced explicitly rather
# than resolved heuristically from Go source.
ENV_INCLUDE="CAPSTAN_ALLOW_SCHEMA_DOWNGRADE|read via os.Getenv(allowSchemaDowngradeEnv) at backend/internal/database/migrations.go:614; the documented escape hatch for forward-compat schema checks (migrations.go:11-18)"

# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------

# Portable line count: `wc -l` trimmed of leading whitespace some wc builds emit.
line_count() {
  local n
  n=$(command wc -l < "$1")
  n="${n//[[:space:]]/}"
  printf '%s' "$n"
}

# Approximate GitHub heading-anchor slugification, without a markdown parser:
# lowercase, drop everything but [a-z0-9 -], turn spaces into hyphens. Good
# enough for this repo's headings (verified against README.md's own
# self-links, e.g. "Docker Socket & Security" -> "docker-socket--security");
# does not handle duplicate-heading disambiguation (-1, -2 suffixes) since
# this repo's docs don't have duplicate headings within a file.
#
# The character filter is a bash pattern-removal expansion, not a sed
# subprocess: heading_exists() below calls this once per heading in a file,
# for every anchor link, so a per-call fork made link-checking cost
# anchors x headings subprocesses.
#
# KNOWN LIMITATION (2026-08-07): this filter is strict ASCII (a-z0-9 space
# hyphen only), so a heading containing a Unicode letter (accented, e.g.
# "Café", or otherwise) will have that letter dropped. GitHub's real slugger
# preserves Unicode letters -- its anchor for "## Café" is "#café", not
# "#caf" -- so a link into such a heading would be reported as broken by
# this filter even though it resolves on GitHub, or vice versa if the link
# text was also mis-slugified the same way. This is a pre-existing gap, not
# a regression from a prior sed-based version of this function: that version
# happened to retain some accented letters, but only as a side effect of
# glibc locale collation under certain UTF-8 locales (`[^a-z0-9 -]` doesn't
# reliably exclude them there), not because it implemented Unicode-aware
# slugification -- its behaviour for such input was itself locale-dependent
# and not something to preserve. Verified this affects none of the headings
# actually present in README.md/CONTRIBUTING.md (all ASCII plus a few
# symbols like "→"/"–" that get stripped identically either way). If a
# future heading needs a diacritic, this function needs a real Unicode
# case-fold + letter-class check, not a bigger ASCII allowlist.
slugify() {
  local s="$1"
  s="${s,,}"
  s="${s//[^a-z0-9 -]/}"
  s="${s// /-}"
  printf '%s' "$s"
}

# Does $1 appear in file $2 as a whole token (not merely as a substring of a
# longer identifier, e.g. "PORT" inside "EXPORTED_SETTINGS")? Bounded on both
# sides by "not [A-Za-z0-9_]" or start/end of line -- deliberately loose
# about what counts as a boundary (backticks, pipes, spaces, punctuation all
# qualify) since env vars appear in markdown wrapped in all of those.
match_whole_token() {
  local needle="$1" file="$2"
  command grep -qE "(^|[^A-Za-z0-9_])${needle}([^A-Za-z0-9_]|\$)" "$file"
}

# Cache of $file -> newline-separated raw heading text, populated on first
# heading_exists() lookup for that file. Multiple anchor links commonly
# target the same file, so this avoids re-running the grep|sed heading
# extraction once per anchor. Sound only because this script never writes
# the files it reads within a single run -- if that ever changes, a cached
# entry could go stale mid-run without any error.
declare -A _HEADING_CACHE

# Does $2 (an already-slugified anchor, no leading '#') match a heading in file $1?
heading_exists() {
  local file="$1" anchor="$2" heading slug
  if [ -z "${_HEADING_CACHE[$file]+set}" ]; then
    _HEADING_CACHE["$file"]=$(command grep -E '^#+[[:space:]]' "$file" | command sed -E 's/^#+[[:space:]]*//')
  fi
  while IFS= read -r heading; do
    [ -z "$heading" ] && continue
    slug=$(slugify "$heading")
    if [ "$slug" = "$anchor" ]; then
      return 0
    fi
  done <<< "${_HEADING_CACHE[$file]}"
  return 1
}

# ---------------------------------------------------------------------------
# checks
# ---------------------------------------------------------------------------

check_readme_size() {
  local file="$REPO_ROOT/README.md"
  if [ ! -f "$file" ]; then
    echo "FAIL: readme-size - README.md not found at repo root"
    return 1
  fi
  local lines
  lines=$(line_count "$file")
  if [ "$lines" -lt 200 ]; then
    echo "PASS: readme-size - README.md is $lines lines (< 200)"
    return 0
  fi
  echo "FAIL: readme-size - README.md is $lines lines (must be under 200)"
  return 1
}

check_contributing() {
  local contrib="$REPO_ROOT/CONTRIBUTING.md"
  local testing="$REPO_ROOT/TESTING.md"
  local ok=0 reasons=""

  if [ ! -f "$contrib" ]; then
    reasons="${reasons}CONTRIBUTING.md does not exist at repo root; "
    ok=1
  else
    local lines
    lines=$(line_count "$contrib")
    if [ "$lines" -le 30 ]; then
      reasons="${reasons}CONTRIBUTING.md is only $lines lines (must exceed 30); "
      ok=1
    fi
  fi

  if [ -f "$testing" ]; then
    reasons="${reasons}TESTING.md still exists at repo root (must be moved/removed); "
    ok=1
  fi

  if [ "$ok" -eq 0 ]; then
    echo "PASS: contributing - CONTRIBUTING.md exists and is substantive; TESTING.md absent from root"
    return 0
  fi
  echo "FAIL: contributing - $reasons"
  return 1
}

check_readme_clean() {
  local file="$REPO_ROOT/README.md"
  if [ ! -f "$file" ]; then
    echo "FAIL: readme-clean - README.md not found at repo root"
    return 1
  fi
  local found="" heading
  while IFS= read -r heading; do
    [ -z "$heading" ] && continue
    if command grep -qE "^#+[[:space:]]+${heading}[[:space:]]*\$" "$file"; then
      found="${found}${heading}; "
    fi
  done <<< "$FORBIDDEN_HEADINGS"

  if [ -z "$found" ]; then
    echo "PASS: readme-clean - README.md contains none of the contributor-only headings"
    return 0
  fi
  echo "FAIL: readme-clean - README.md still contains heading(s): $found"
  return 1
}

check_docs_tree() {
  local ok=0 reasons="" rel
  while IFS= read -r rel; do
    [ -z "$rel" ] && continue
    local f="$REPO_ROOT/$rel"
    if [ ! -f "$f" ]; then
      reasons="${reasons}missing: $rel; "
      ok=1
      continue
    fi
    local lines
    lines=$(line_count "$f")
    if [ "$lines" -le 30 ]; then
      reasons="${reasons}stub ($lines lines): $rel; "
      ok=1
    fi
  done <<< "$REQUIRED_DOCS"

  if [ "$ok" -eq 0 ]; then
    echo "PASS: docs-tree - all required docs/ pages exist and exceed 30 lines"
    return 0
  fi
  echo "FAIL: docs-tree - $reasons"
  return 1
}

# Resolves one $2=url found in $1=source file, updating the caller's `ok`
# and `reasons` (bash dynamic scoping: these are locals in check_links and
# this is only ever called from there, in the same shell -- no subshell).
resolve_link() {
  local src="$1" url="$2" path anchor target rel_src rel_target

  case "$url" in
    http://*|https://*|mailto:*)
      return 0
      ;;
  esac

  rel_src="${src#"$REPO_ROOT"/}"
  path="${url%%#*}"
  case "$url" in
    *#*) anchor="${url#*#}" ;;
    *) anchor="" ;;
  esac

  if [ -z "$path" ]; then
    target="$src"
  else
    target="$(dirname "$src")/$path"
  fi
  rel_target="${target#"$REPO_ROOT"/}"

  if [ ! -f "$target" ]; then
    reasons="${reasons}${rel_src}: link '$url' does not resolve (no file at $rel_target); "
    ok=1
    return 0
  fi

  if [ -n "$anchor" ] && ! heading_exists "$target" "$anchor"; then
    reasons="${reasons}${rel_src}: anchor '#$anchor' not found as a heading in $rel_target; "
    ok=1
  fi
}

# Prints every markdown link URL in $1, one per line, in document order.
#
# This is the single producer of "what does this file link to". check-links
# and check-navigation both need that answer and must agree on it: a
# navigation check that recognized a link the link checker did not (or the
# reverse) would let a page be simultaneously a dead end and fully linked.
#
# An unterminated code fence is reported as a trailing "FENCE <lineno>" line
# on the same stream (0 when the file is well-formed). Callers consume this
# function through `< <(extract_links ...)`, which runs it in a SUBSHELL, so
# a global set inside it would never reach the caller — the fence report has
# to travel on stdout with the URLs. The sentinel contains a space, and
# neither extraction pattern can produce a URL containing one ([^)]+ for
# inline links, [^[:space:]>]+ for reference definitions), so it can never
# be confused with a real link.
#
# Extraction is line-by-line (rather than grep over the whole file) so we
# can track fence state: link-like syntax inside a ``` or ~~~ fenced code
# block is example text, not a real markdown link, and must not be scanned.
#
# Trimming and matching use bash's builtin [[ =~ ]] / parameter expansion
# instead of a sed/grep subprocess per line: a ~1,000-line doc times
# several doc sources means thousands of forked processes if each line
# spawns one, which measured 6.6x slower than the whole-file grep this
# replaced. Builtins keep the per-line cost to zero forks.
extract_links() {
  local src="$1"
  local line trimmed url marker rest match is_footnote
  local in_fence=0 fence_char="" fence_open_line=0 lineno=0
  # bash's own parser trips on a literal \( \) inside a [[ =~ <pattern> ]]
  # written inline, so the patterns live in variables and are referenced
  # unquoted (quoting here would make =~ match them as a literal string).
  local inline_link_re='\[[^]]*\]\(([^)]+)\)'
  local refdef_re='^\[[^]]+\]:[[:space:]]*<?([^[:space:]>]+)>?.*'

  while IFS= read -r line || [ -n "$line" ]; do
    lineno=$((lineno + 1))

    if [[ "$line" =~ ^[[:space:]]*(.*)$ ]]; then
      trimmed="${BASH_REMATCH[1]}"
    else
      trimmed="$line"
    fi

    # Fence delimiters: ``` or ~~~, 3+ chars, optionally indented, opening
    # may carry an info string (e.g. ```bash). A fence only closes against
    # its own character -- a ~~~ block is not closed by ```.
    if [[ "$trimmed" =~ ^(\`\`\`+|~~~+) ]]; then
      marker="${BASH_REMATCH[1]}"
      if [ "$in_fence" -eq 1 ]; then
        [ "${marker:0:1}" = "$fence_char" ] && { in_fence=0; fence_char=""; fence_open_line=0; }
      else
        in_fence=1
        fence_char="${marker:0:1}"
        fence_open_line="$lineno"
      fi
      continue
    fi
    [ "$in_fence" -eq 1 ] && continue

    # Footnote definitions ([^1]: prose...) are not reference-style links --
    # the marker matches that regex and its body is prose, not a URL -- but
    # the prose can still hold a genuine inline link, so only the
    # reference-definition pass below is skipped for these lines, not the
    # inline pass. Matched against $trimmed so an indented footnote is
    # still recognized.
    is_footnote=0
    [[ "$trimmed" =~ ^\[\^ ]] && is_footnote=1

    # Inline links: [text](url). Looped so a line with more than one link
    # is fully scanned, same as the old per-line grep -oE did.
    rest="$line"
    while [[ "$rest" =~ $inline_link_re ]]; do
      url="${BASH_REMATCH[1]}"
      match="${BASH_REMATCH[0]}"
      printf '%s\n' "$url"
      rest="${rest#*"$match"}"
    done

    # Reference-style link definitions: [label]: url  (optionally <url>,
    # optionally followed by a "title" or 'title' -- title text is discarded).
    if [ "$is_footnote" -eq 0 ] && [[ "$line" =~ $refdef_re ]]; then
      url="${BASH_REMATCH[1]}"
      printf '%s\n' "$url"
    fi
  done < "$src"

  if [ "$in_fence" -eq 1 ]; then
    printf 'FENCE %s\n' "$fence_open_line"
  else
    printf 'FENCE 0\n'
  fi
}

# Prints every docs/**/*.md path relative to the repo root, sorted, one per
# line. Shared by check-navigation's orphan and dead-end passes so the two
# cannot disagree about which files are "the docs".
docs_pages() {
  [ -d "$REPO_ROOT/docs" ] || return 0
  command find "$REPO_ROOT/docs" -type f -name '*.md' | sed "s|^$REPO_ROOT/||" | sort
}

# Collapses "." and "x/.." segments in the repo-root-relative path $1 and
# prints the result, so two spellings of the same page compare equal.
#
# check-links never needed this: it only asks whether a target exists, and
# the kernel resolves "a/../b" for it. check-navigation compares paths as
# strings ("is THIS page among the README's targets"), where docs/./api.md
# and docs/api.md must not read as two different pages.
#
# Pure bash on purpose: realpath is not in the dependency-free set this
# script is held to, and this touches no filesystem, so it also works for a
# path that does not exist.
normalize_rel_path() {
  local seg
  local -a stack=()
  local IFS='/'
  for seg in $1; do
    case "$seg" in
      ''|'.') continue ;;
      '..') [ "${#stack[@]}" -gt 0 ] && unset 'stack[-1]' ;;
      *) stack+=("$seg") ;;
    esac
  done
  printf '%s\n' "${stack[*]}"
}

check_links() {
  local ok=0 reasons="" total_links=0
  local -a sources=()

  [ -f "$REPO_ROOT/README.md" ] && sources+=("$REPO_ROOT/README.md")
  [ -f "$REPO_ROOT/CONTRIBUTING.md" ] && sources+=("$REPO_ROOT/CONTRIBUTING.md")
  if [ -d "$REPO_ROOT/docs" ]; then
    while IFS= read -r f; do
      sources+=("$f")
    done < <(command find "$REPO_ROOT/docs" -type f -name '*.md')
  fi

  local src url rel_src
  for src in "${sources[@]}"; do
    rel_src="${src#"$REPO_ROOT"/}"
    while IFS= read -r url; do
      [ -z "$url" ] && continue
      case "$url" in
        "FENCE 0") continue ;;
        "FENCE "*)
          reasons="${reasons}${rel_src}: unterminated code fence opened at line ${url#FENCE } (rest of file not checked for links); "
          ok=1
          continue
          ;;
      esac
      total_links=$((total_links + 1))
      resolve_link "$src" "$url"
    done < <(extract_links "$src")
  done

  if [ "$ok" -eq 0 ]; then
    echo "PASS: links - all $total_links relative link(s)/anchor(s)/reference-definition(s) resolved across README.md, CONTRIBUTING.md and docs/**"
    return 0
  fi
  echo "FAIL: links - $reasons"
  return 1
}

# The docs index every page must be reachable from, and the anchor on it.
# Kept as constants because both passes below refer to them and a change to
# the README's index heading has to move them together.
NAV_INDEX_FILE="README.md"
NAV_INDEX_ANCHOR="documentation"

# check_navigation guards the gap PR #170 exposed: --check=links verifies that
# links RESOLVE, and never that a page HAS any. README indexed all 11 pages
# while four of them linked nowhere at all, and every check stayed green. That
# only became load-bearing once yg1.6 started deep-linking users from inside
# the app into a page mid-tree, dropping a reader somewhere with no route out.
#
# Two properties, checked over the same page list so they cannot disagree:
#
#   (a) no orphans   - README links to every docs/**/*.md
#   (b) no dead ends - every docs/**/*.md links back to the README index
#
# (b) subsumes "has at least one outbound link", but a page with zero links is
# reported separately from one that links elsewhere and merely never comes
# home: they are different mistakes and the fix differs.
check_navigation() {
  local ok=0 orphans="" no_links="" no_index=""
  local readme="$REPO_ROOT/$NAV_INDEX_FILE"

  if [ ! -f "$readme" ]; then
    echo "FAIL: navigation - $NAV_INDEX_FILE not found at repo root"
    return 1
  fi

  local pages
  pages="$(docs_pages)"
  if [ -z "$pages" ]; then
    # Without this the loops below iterate zero times and the check reports a
    # pass having verified nothing -- the exact failure mode this script's
    # header warns about.
    echo "FAIL: navigation - no docs/**/*.md pages found; the check would otherwise pass vacuously"
    return 1
  fi

  local page url path anchor target dir
  local n_pages=0 links_seen reaches_index

  # (a) Everything the README points at, as normalized repo-relative paths,
  # in a "|a|b|c|" string so membership is a glob test with no arrays.
  local readme_targets="|"
  while IFS= read -r url; do
    case "$url" in
      "FENCE "*|http://*|https://*|mailto:*) continue ;;
    esac
    path="${url%%#*}"
    [ -z "$path" ] && continue
    readme_targets="${readme_targets}$(normalize_rel_path "$path")|"
  done < <(extract_links "$readme")

  while IFS= read -r page; do
    [ -z "$page" ] && continue
    n_pages=$((n_pages + 1))
    case "$readme_targets" in
      *"|$page|"*) ;;
      *)
        orphans="${orphans}$page; "
        ok=1
        ;;
    esac
  done <<< "$pages"

  # (b) Every page's own outbound links, resolved relative to that page.
  while IFS= read -r page; do
    [ -z "$page" ] && continue
    links_seen=0
    reaches_index=0
    dir="$(dirname "$page")"

    while IFS= read -r url; do
      case "$url" in
        "FENCE "*) continue ;;
      esac
      links_seen=$((links_seen + 1))
      case "$url" in
        http://*|https://*|mailto:*) continue ;;
      esac
      path="${url%%#*}"
      case "$url" in
        *#*) anchor="${url#*#}" ;;
        *) anchor="" ;;
      esac
      [ -z "$path" ] && continue
      target="$(normalize_rel_path "$dir/$path")"
      if [ "$target" = "$NAV_INDEX_FILE" ] && [ "${anchor,,}" = "$NAV_INDEX_ANCHOR" ]; then
        reaches_index=1
      fi
    done < <(extract_links "$REPO_ROOT/$page")

    if [ "$links_seen" -eq 0 ]; then
      no_links="${no_links}$page; "
      ok=1
    elif [ "$reaches_index" -eq 0 ]; then
      no_index="${no_index}$page; "
      ok=1
    fi
  done <<< "$pages"

  if [ "$ok" -eq 0 ]; then
    echo "PASS: navigation - all $n_pages docs page(s) are linked from $NAV_INDEX_FILE and link back to $NAV_INDEX_FILE#$NAV_INDEX_ANCHOR"
    return 0
  fi

  local reasons=""
  [ -n "$orphans" ] && reasons="${reasons}not linked from $NAV_INDEX_FILE (orphan): $orphans"
  [ -n "$no_links" ] && reasons="${reasons}no outbound links at all (dead end): $no_links"
  [ -n "$no_index" ] && reasons="${reasons}no link back to $NAV_INDEX_FILE#$NAV_INDEX_ANCHOR: $no_index"
  echo "FAIL: navigation - $reasons"
  return 1
}

check_env_coverage() {
  local config_doc="$REPO_ROOT/docs/reference/configuration.md"
  local backend_dir="$REPO_ROOT/backend"

  if [ ! -d "$backend_dir" ]; then
    echo "FAIL: env-coverage - backend/ directory not found"
    return 1
  fi

  # Literal os.Getenv("NAME") calls, excluding _test.go files.
  local -a vars=()
  local line fname var already
  while IFS= read -r line; do
    fname="${line%%:*}"
    case "$fname" in
      *_test.go) continue ;;
    esac
    var=$(printf '%s\n' "$line" | command sed -E 's/^[^:]+:[0-9]+:.*Getenv\("([A-Za-z_][A-Za-z0-9_]*)"\).*/\1/')
    already=0
    for v in "${vars[@]:-}"; do
      [ "$v" = "$var" ] && already=1 && break
    done
    [ "$already" -eq 0 ] && vars+=("$var")
  done < <(command grep -rnE 'os\.Getenv\("[A-Za-z_][A-Za-z0-9_]*"\)' "$backend_dir" --include='*.go')

  # Non-literal Getenv(IDENT) calls: extraction can't resolve the variable
  # name without evaluating Go, so these are reported but not enforced. This
  # is the extraction's known blind spot (see e.g.
  # backend/internal/database/migrations.go's allowSchemaDowngradeEnv) —
  # surfaced here rather than silently dropped.
  local -a nonliteral=()
  while IFS= read -r line; do
    fname="${line%%:*}"
    case "$fname" in
      *_test.go) continue ;;
    esac
    nonliteral+=("${line#"$REPO_ROOT"/}")
  done < <(command grep -rnE 'os\.Getenv\(' "$backend_dir" --include='*.go' \
             | command grep -vE 'os\.Getenv\("[A-Za-z_][A-Za-z0-9_]*"\)')

  if [ "${#vars[@]}" -eq 0 ]; then
    echo "FAIL: env-coverage - no literal os.Getenv(\"...\") calls found in backend/ (extraction may be broken)"
    return 1
  fi

  # Drop excluded (OS/runtime-provided) vars.
  local -a filtered=()
  local v exvar exreason skip
  for v in "${vars[@]}"; do
    skip=0
    while IFS='|' read -r exvar exreason; do
      [ -z "$exvar" ] && continue
      if [ "$v" = "$exvar" ]; then
        skip=1
        break
      fi
    done <<< "$ENV_EXCLUDE"
    [ "$skip" -eq 0 ] && filtered+=("$v")
  done
  vars=("${filtered[@]}")

  # Add included vars (real config, invisible to the literal scan) that
  # aren't already present.
  local incvar increason already
  while IFS='|' read -r incvar increason; do
    [ -z "$incvar" ] && continue
    already=0
    for v in "${vars[@]:-}"; do
      [ "$v" = "$incvar" ] && already=1 && break
    done
    [ "$already" -eq 0 ] && vars+=("$incvar")
  done <<< "$ENV_INCLUDE"

  local nonliteral_note=""
  if [ "${#nonliteral[@]}" -gt 0 ]; then
    nonliteral_note=" [note: ${#nonliteral[@]} non-literal os.Getenv() call(s) found, checked via ENV_INCLUDE where applicable: ${nonliteral[*]}]"
  fi

  if [ ! -f "$config_doc" ]; then
    echo "FAIL: env-coverage - docs/reference/configuration.md does not exist; ${#vars[@]} var(s) to document (${vars[*]}) are undocumented${nonliteral_note}"
    return 1
  fi

  local -a missing=()
  for v in "${vars[@]}"; do
    if ! match_whole_token "$v" "$config_doc"; then
      missing+=("$v")
    fi
  done

  if [ "${#missing[@]}" -gt 0 ]; then
    echo "FAIL: env-coverage - variable(s) missing from docs/reference/configuration.md: ${missing[*]}${nonliteral_note}"
    return 1
  fi

  echo "PASS: env-coverage - all ${#vars[@]} required var(s) documented in docs/reference/configuration.md${nonliteral_note}"
  return 0
}

# check_line_continuation delegates to scripts/check-line-continuation.sh so the
# rule is also runnable on its own against an arbitrary path (the sibling
# script takes file arguments; this dispatcher does not). It is folded in here
# rather than added as a second CI step because this job already runs
# check-docs.sh, so no workflow edit is needed to make it a required gate.
check_line_continuation() {
  local script="$SCRIPT_DIR/check-line-continuation.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: line-continuation - $script not found"
    return 1
  fi

  local out status
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: line-continuation - ${out#line-continuation: }"
    return 0
  fi
  echo "FAIL: line-continuation - a comment follows a backslash continuation, which ends the command there:"
  echo "$out"
  return 1
}

# check_networkidle_probes delegates to scripts/check-networkidle-probes.sh for
# the same reason line-continuation does: the rule stays runnable on its own,
# and folding it in here makes it a required gate without a workflow edit.
check_networkidle_probes() {
  local script="$SCRIPT_DIR/check-networkidle-probes.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: networkidle-probes - $script not found"
    return 1
  fi

  # The check's own controls run FIRST. A check that passes because it has
  # silently stopped working is indistinguishable from a clean tree, and this
  # one is required on main -- so prove it still fires, both ways, before
  # believing anything it reports.
  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: networkidle-probes - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: networkidle-probes - ${self#networkidle-probes }; ${out#networkidle-probes: }"
    return 0
  fi
  echo "FAIL: networkidle-probes - the E2E settle helper's copy of the app's WS-invalidation debounce has drifted, or could not be read:"
  echo "$out"
  return 1
}

# check_locator_count_guard delegates to scripts/check-locator-count-guard.sh
# for the same reason line-continuation and networkidle-probes do: the rule
# stays runnable on its own, and folding it in here makes it a required gate
# without a workflow edit (agent-os-o1jp.5).
check_locator_count_guard() {
  local script="$SCRIPT_DIR/check-locator-count-guard.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: locator-count-guard - $script not found"
    return 1
  fi

  # Prove the check still fires, both ways, before believing its verdict on
  # the tree -- same reasoning as networkidle-probes's self-test-first order.
  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: locator-count-guard - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: locator-count-guard - ${self#locator-count-guard }; ${out#locator-count-guard: }"
    return 0
  fi
  echo "FAIL: locator-count-guard - a count()-guard in testing/tests/playwright/ wraps an expect(...) call that can be silently skipped:"
  echo "$out"
  return 1
}

# check_ws_registration delegates to scripts/check-ws-registration.sh: exactly
# one upgrader.Upgrade( site in backend/internal/handlers/, exactly one caller
# of upgradeConnection, and no ConnectionManager registration outside serveWS
# (agent-os-o1jp.2, the ratchet for agent-os-o1jp.1's serveWS refactor). Same
# self-test-first shape as networkidle-probes: a scanner that has silently
# stopped firing looks exactly like a clean tree.
check_ws_registration() {
  local script="$SCRIPT_DIR/check-ws-registration.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: ws-registration - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: ws-registration - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: ws-registration - ${self#ws-registration }; ${out#ws-registration: }"
    return 0
  fi
  echo "FAIL: ws-registration - a WebSocket upgrade or ConnectionManager registration exists outside serveWS (agent-os-o1jp.1 routes every WS handler through it):"
  echo "$out"
  return 1
}

# check_path_containment delegates to scripts/check-path-containment.sh: no Go
# code outside backend/internal/pathutil/ decides path containment with a
# lexical prefix test (agent-os-qags.2; the escape it prevents is
# agent-os-z91e.22). Self-test first, same reasoning as ws-registration.
check_path_containment() {
  local script="$SCRIPT_DIR/check-path-containment.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: path-containment - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: path-containment - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: path-containment - ${self#path-containment }; ${out#path-containment: }"
    return 0
  fi
  echo "FAIL: path-containment - lexical path containment outside pathutil (use pathutil.IsContained, which resolves symlinks):"
  echo "$out"
  return 1
}

# check_trusted_networks delegates to scripts/check-trusted-networks.sh: no
# template or doc recommends all of RFC 1918 as TRUSTED_NETWORKS or
# AUTH_DISABLED_ALLOWED_NETWORKS (agent-os-qags.10, safe-defaults rule 12).
# Self-test first, same reasoning as ws-registration.
check_trusted_networks() {
  local script="$SCRIPT_DIR/check-trusted-networks.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: trusted-networks - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: trusted-networks - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: trusted-networks - ${self#trusted-networks }; ${out#check-trusted-networks: }"
    return 0
  fi
  echo "FAIL: trusted-networks - a template or doc recommends all of RFC 1918 as a trusted network (ship the narrow value):"
  echo "$out"
  return 1
}

# check_ticker_stop delegates to scripts/check-ticker-stop.sh: no non-test Go
# file under backend/internal or backend/cmd waits on a ticker or timer channel
# with no stop case (agent-os-z91e.31, safe-defaults rule 3; the class
# agent-os-z91e.17 fixed). Self-test first, same reasoning as ws-registration.
check_ticker_stop() {
  local script="$SCRIPT_DIR/check-ticker-stop.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: ticker-stop - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: ticker-stop - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: ticker-stop - ${self#ticker-stop }; ${out#check-ticker-stop: }"
    return 0
  fi
  echo "FAIL: ticker-stop - a backend loop waits on a ticker or timer with no stop case (select on ctx.Done() beside it):"
  echo "$out"
  return 1
}

# check_env_hand_parse delegates to scripts/check-env-hand-parse.sh: no
# non-test Go file under backend/internal or backend/cmd looks for "=" with a
# strings or bytes call outside its allowlisted functions (the start of a hand
# parse of KEY=value); a stack's env is resolved with
# compose-go through resolveComposeEnv (agent-os-1106). Self-test first, same
# reasoning as ws-registration.
check_env_hand_parse() {
  local script="$SCRIPT_DIR/check-env-hand-parse.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: env-hand-parse - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: env-hand-parse - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: env-hand-parse - ${self#env-hand-parse }; ${out#check-env-hand-parse: }"
    return 0
  fi
  echo "FAIL: env-hand-parse - a strings/bytes call looking for \"=\" outside the allowlist, or a stale allowlist entry:"
  echo "$out"
  return 1
}

# check_project_name_lookup delegates to scripts/check-project-name-lookup.sh:
# no non-test Go file under backend/internal or backend/cmd filters a query on
# project_name outside GetStackByProjectName, which reports a name two stacks
# share as ambiguous instead of picking the first row (agent-os-z91e.39; the
# class agent-os-z91e.19 fixed). Self-test first, same reasoning as
# ws-registration.
check_project_name_lookup() {
  local script="$SCRIPT_DIR/check-project-name-lookup.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: project-name-lookup - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: project-name-lookup - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: project-name-lookup - ${self#project-name-lookup }; ${out#check-project-name-lookup: }"
    return 0
  fi
  echo "FAIL: project-name-lookup - a backend query filters on project_name outside GetStackByProjectName (use that lookup, it reports a shared name as ambiguous):"
  echo "$out"
  return 1
}

# check_stack_write_callers delegates to scripts/check-stack-write-callers.sh:
# no handler calls UpsertStack outside StacksHandler.Create (a whole-row write
# from a stale read reverts a scanner column) and every handler DeleteStack
# runs inside a scanner WithLock func literal (a scan that globbed the file
# earlier would write the row back as a ghost). The class agent-os-z91e.23
# fixed (agent-os-qags.24). Self-test first, same reasoning as ws-registration.
check_stack_write_callers() {
  local script="$SCRIPT_DIR/check-stack-write-callers.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: stack-write-callers - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: stack-write-callers - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: stack-write-callers - ${self#stack-write-callers }; ${out#check-stack-write-callers: }"
    return 0
  fi
  echo "FAIL: stack-write-callers - a handler writes a whole stacks row or deletes one outside the scanner lock (one-column UPDATE instead; DeleteStack inside ScannerService.WithLock):"
  echo "$out"
  return 1
}

# check_rclone_delete_argv delegates to scripts/check-rclone-delete-argv.sh: no
# non-test Go file builds an rclone delete-capable argv (sync, move, delete,
# purge, ...) outside RcloneManager.Sync and RestoreRepo, so the z91e.9 delete
# cap cannot be bypassed by a new call site (agent-os-qags.17). Self-test first,
# same reasoning as ws-registration.
check_rclone_delete_argv() {
  local script="$SCRIPT_DIR/check-rclone-delete-argv.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: rclone-delete-argv - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: rclone-delete-argv - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: rclone-delete-argv - ${self#rclone-delete-argv }; ${out#rclone-delete-argv: }"
    return 0
  fi
  echo "FAIL: rclone-delete-argv - an rclone delete-capable argv sits outside Sync/RestoreRepo (route it through RcloneManager.Sync, which enforces the delete cap):"
  echo "$out"
  return 1
}

# check_goroutine_sends delegates to scripts/check-goroutine-sends.sh: a channel
# send inside a goroutine body is a select case or an allowlisted, reasoned
# exception (agent-os-qags.18, safe-defaults rule 3; the class agent-os-z91e.1
# fixed in logs.go). Self-test first, same reasoning as ws-registration.
check_goroutine_sends() {
  local script="$SCRIPT_DIR/check-goroutine-sends.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: goroutine-sends - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: goroutine-sends - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: goroutine-sends - ${self#goroutine-sends }; ${out#goroutine-sends: }"
    return 0
  fi
  echo "FAIL: goroutine-sends - a goroutine sends on a channel with a bare statement (make it a select case beside ctx.Done(), or allowlist it with a reason):"
  echo "$out"
  return 1
}

# check_settings_writes delegates to scripts/check-settings-writes.sh: no
# handler or services func writes several settings through raw SetSetting
# calls, which half-applies a form or a scan result on a storage fault
# (agent-os-u0nd, agent-os-qz9b). Self-test first, same
# reasoning as ws-registration.
check_settings_writes() {
  local script="$SCRIPT_DIR/check-settings-writes.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: settings-writes - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: settings-writes - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: settings-writes - ${self#settings-writes }; ${out#check-settings-writes: }"
    return 0
  fi
  echo "FAIL: settings-writes - a function writes several settings one key at a time (collect them and call SetSettings once):"
  echo "$out"
  return 1
}

# check_push_switch_writers delegates to scripts/check-push-switch-writers.sh:
# only SetDirectoryPushEnabled writes directories.git_push_enabled, so a
# rescan or a credential save cannot arm a later push, whether by writing the
# column or by calling the setter (agent-os-k81p.6).
# Self-test first, same reasoning as ws-registration.
check_push_switch_writers() {
  local script="$SCRIPT_DIR/check-push-switch-writers.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: push-switch-writers - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: push-switch-writers - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: push-switch-writers - ${self#push-switch-writers }; ${out#check-push-switch-writers: }"
    return 0
  fi
  echo "FAIL: push-switch-writers - something other than SetDirectoryPushEnabled writes git_push_enabled, or something other than UpdatePushEnabled calls it:"
  echo "$out"
  return 1
}

# check_full_row_selects delegates to scripts/check-full-row-selects.sh: in
# package database a full-row column list or Scan target list for a table with
# a column constant appears only in that constant and its scan function, so a
# new reader cannot drift from the row (agent-os-rh7m, agent-os-w068).
# Self-test first, same reasoning as ws-registration.
check_full_row_selects() {
  local script="$SCRIPT_DIR/check-full-row-selects.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: full-row-selects - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: full-row-selects - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: full-row-selects - ${self#full-row-selects }; ${out#check-full-row-selects: }"
    return 0
  fi
  echo "FAIL: full-row-selects - a database reader copies a full-row column or Scan list (use the table's <x>Columns constant and scan<X> function):"
  echo "$out"
  return 1
}

# check_arm_refusal delegates to scripts/check-arm-refusal.sh: a scheduler arm
# function that refuses to arm on an error calls a recorder the UI reads, not
# only a log line (agent-os-n8b4; the class agent-os-awfh and agent-os-7yjx
# fixed). Self-test first, same reasoning as ws-registration.
check_arm_refusal() {
  local script="$SCRIPT_DIR/check-arm-refusal.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: arm-refusal - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: arm-refusal - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: arm-refusal - ${self#arm-refusal }; ${out#check-arm-refusal: }"
    return 0
  fi
  echo "FAIL: arm-refusal - a scheduler arm function refuses with only a log line (call a record...() function the UI reads, or mark it with a reason):"
  echo "$out"
  return 1
}

# check_compose_parity delegates to scripts/check-compose-parity.sh: dev and
# prod compose agree on init, the identical-path stacks mount and the env keys
# (agent-os-qags.6, safe-defaults rule 17). Self-test first, same reasoning as
# ws-registration. Needs the docker compose plugin (no daemon): when it is
# missing the script FAILS, it does not skip.
check_compose_parity() {
  local script="$SCRIPT_DIR/check-compose-parity.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: compose-parity - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: compose-parity - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: compose-parity - ${self#compose-parity }; ${out#check-compose-parity: }"
    return 0
  fi
  echo "FAIL: compose-parity - docker-compose.yaml and docker-compose.prod.yaml disagree on init, the identical-path stacks mount or env keys:"
  echo "$out"
  return 1
}

# check_ws_read_deadline delegates to scripts/check-ws-read-deadline.sh: no
# *_test.go under backend/internal/handlers/ bounds a wait with a fixed
# wall-clock duration; test waits use the absolute hangGuardDeadline(t)
# instead, directly or via time.Until(...) (agent-os-euyg, the ratchet for the
# class agent-os-o1jp.8 half-converted; widened to four syntactic shapes by
# agent-os-jar5, whose seven sites euyg had measured and deliberately left
# unreddened).
#
# THIS CHECK EXISTS BECAUSE THE PREVIOUS FIX HAD NO RATCHET. o1jp.8 converted
# three of eight sites and named the other five open in its own close reason;
# nothing watched that declared remainder, so the five survived and two more
# grew beside them within a day (PR #297). A remainder in prose regrows; a
# remainder in a required check cannot.
#
# Same self-test-first shape as ws-registration and networkidle-probes, and for
# the same reason: a scanner that has silently stopped firing looks exactly like
# a clean tree. Unlike getter-errors this has NO skip path -- it needs only
# bash, find, grep and awk, so it runs wherever this script runs, and a scan
# root it cannot read is a FAILURE rather than a pass (see the script header).
check_ws_read_deadline() {
  local script="$SCRIPT_DIR/check-ws-read-deadline.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: ws-read-deadline - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: ws-read-deadline - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: ws-read-deadline - ${self#ws-read-deadline }; ${out#ws-read-deadline: }"
    return 0
  fi
  echo "FAIL: ws-read-deadline - a handlers test sets a WebSocket deadline to now+duration, so its pass depends on the clock rather than on the condition it waits for:"
  echo "$out"
  return 1
}

# check_getter_errors is a WIRING check, and only that.
#
# Until agent-os-qyg7.2 it delegated to scripts/check-getter-errors.sh, a
# 692-line wrapper around a 1,207-line go/ast program enforcing a per-file
# COUNT baseline. That pair is deleted. The class -- an error softened into an
# "absent" signal (`x, e := f()` read only as `e == nil`) or merged into a
# value test (`if e != nil || v`) -- is now owned by the typed go/analysis
# analyzer in backend/tools/geterrors, which reports ZERO on the tree and runs
# as `go vet -vettool` in the "Build, vet, and unit tests" job of
# .github/workflows/backend.yml, one of main's required checks. A baseline
# moves; a zero does not, so a new site is now a hard failure rather than a
# number someone can raise.
#
# THE SKIP PATH IS GONE, and that is a repair rather than a loss. The old
# function had TWO branches and CI always took the one a local run does not:
# .github/workflows/docs.yml has no setup-go, so in CI the no-Go branch ran (a
# grep of backend.yml) while `bash scripts/check-docs.sh` on a developer
# machine ran the scanner instead. A local exit 0 proved nothing about the
# branch CI actually executes. There is now ONE branch, identical everywhere,
# needing no Go -- so what is verified here is what runs here.
#
# WHY NOT RUN THE ANALYZER HERE. It needs Go, the module cache and the backend
# module, all of which this workflow deliberately does not have; rebuilding it
# would duplicate a required job. What this check CAN prove is the one thing
# that actually failed before -- agent-os-946e: no workflow invoked the scanner
# at all, so the ratchet ran on developer machines only and agent-os-ozt0's
# drift reached main unseen. A reassurance that cannot be verified where it is
# made is how that happened, and a grep needs no Go.
check_getter_errors() {
  local analyzer="$REPO_ROOT/backend/tools/geterrors"
  local enforcer="$REPO_ROOT/.github/workflows/backend.yml"

  if [ ! -d "$analyzer" ]; then
    echo "FAIL: getter-errors - $analyzer not found, so the analyzer that owns the softened/merged error class is gone"
    return 1
  fi

  # `command grep`, not bare grep: a tool wrapping grep in this repo has
  # silently swallowed a compound grep before, and a sweep that never ran
  # looks exactly like a clean one. The old line 874 here used bare grep.
  #
  # Both patterns are COMMANDS, not the bare path: "tools/geterrors" also
  # appears in that step's own comment prose, so a predicate keyed on it can
  # never report missing while the comment stands -- a check that cannot fail
  # is not a check. Verified two-sided: with the vet line replaced by `true`
  # this function returns 1 and names what is gone.
  local missing=""
  command grep -q -- 'go vet -vettool=' "$enforcer" 2>/dev/null || missing="$missing go-vet-vettool"
  command grep -q -- 'go build -C tools/geterrors' "$enforcer" 2>/dev/null || missing="$missing go-build-C-tools/geterrors"
  command grep -q -- 'go test -C tools/geterrors' "$enforcer" 2>/dev/null || missing="$missing go-test-C-tools/geterrors"

  if [ -n "$missing" ]; then
    echo "FAIL: getter-errors - $enforcer no longer invokes the analyzer (missing:$missing),"
    echo '  so nothing enforces the softened (`x, e := f()` read only as `e == nil`) or'
    echo '  merged (`if e != nil || v`) error shapes. Restore the "Getter-errors analyzer"'
    echo "  step in that workflow's \"Build, vet, and unit tests\" job, or point this check"
    echo "  at whatever replaced it. Do not relax this into a SKIP: the class regrew"
    echo "  unwatched once already under a green gate."
    return 1
  fi

  echo "PASS: getter-errors - backend/tools/geterrors exists and .github/workflows/backend.yml runs it as a go vet -vettool step in a required job"
  return 0
}

# check_close_reason runs ONLY the self-test of scripts/check-close-reason.sh.
# The check itself gates `bd close` on a bug bead's close reason carrying the
# four class-sweep fields (agent-os-o1jp.6), and it needs the beads tracker,
# which a CI runner does not have (.beads/ is gitignored, the dolt remote is
# ssh-only, and a bead closes ~30 s AFTER its PR merges, so a PR-time gate
# could never read the reason anyway). What CI CAN prove is that the checker
# still discriminates: its fixtures are files, so the self-test runs here and
# a broken checker turns this gate red rather than silently passing every
# close it is later asked to gate (as a local PreToolUse hook on `bd close`).
check_close_reason() {
  local script="$SCRIPT_DIR/check-close-reason.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: close-reason - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: close-reason - the check's own self-test failed, so its verdict on any close reason cannot be trusted:"
    echo "$self"
    return 1
  fi
  echo "PASS: close-reason - ${self#close-reason }"
  return 0
}

# A pipe into `grep -q` in a script that sets pipefail. grep -q exits on its
# first match; the writer still writing gets SIGPIPE, pipefail reports 141,
# and a line that IS present reads as absent. OBSERVED (agent-os-ufof): on
# the real ALLOWLISTs the pipe form falsely missed 3/4900 lookups in
# check-goroutine-sends.sh and 4/5000 in check-path-containment.sh, the
# here-string form 0, and that is what made check-docs.sh report 21/22 on a
# first run and 22/22 on a rerun. agent-os-7dkt hit the same trap in
# check-close-reason.sh. Use a here-string: command grep -q PAT <<<"$x".
PIPE_GREP_Q='(^|[^|])\|[[:space:]]*(command[[:space:]]+)?grep[[:space:]]+([^|;&]*[[:space:]])?(-[A-Za-z]*q[A-Za-z]*|--quiet|--silent)([[:space:]]|$)'

# pipefail_grep_q_sites FILE...: print file:line:text for every non-comment
# pipe into grep -q in a FILE that sets pipefail.
pipefail_grep_q_sites() {
  local f
  for f in "$@"; do
    command grep -qE '^[^#]*set[[:space:]]+-[A-Za-z]*o[[:space:]]+pipefail' "$f" || continue
    command grep -nHE "$PIPE_GREP_Q" "$f" | command grep -vE '^[^:]+:[0-9]+:[[:space:]]*#'
  done
}

check_pipefail_grep_q() {
  # Controls first, so a zero over scripts/ means the scanner can still see a
  # site: a planted pipe must be found, a here-string and a pipefail-free file
  # must not.
  # The fixture text is assembled from $pf and $bar so this file's own source
  # never holds the shape it scans for.
  local tmp hits pf='pipe''fail' bar='|'
  tmp=$(mktemp -d) || { echo "FAIL: pipefail-grep-q - could not create a temp directory"; return 1; }
  printf '%s\n' "set -uo $pf" "if printf x $bar command grep -qF k; then :; fi" > "$tmp/planted.sh"
  printf '%s\n' "set -uo $pf" 'if command grep -qF k <<<x; then :; fi' 'a || grep -q b c' > "$tmp/herestring.sh"
  printf '%s\n' 'set -u' "echo x $bar grep -q y" > "$tmp/no-pipefail.sh"
  hits=$(pipefail_grep_q_sites "$tmp/planted.sh" "$tmp/herestring.sh" "$tmp/no-pipefail.sh")
  rm -rf "$tmp"
  if [ "$(printf '%s' "$hits" | command grep -c .)" -ne 1 ] || [[ "$hits" != *planted.sh:2:* ]]; then
    echo "FAIL: pipefail-grep-q - controls: want exactly the planted pipe (planted.sh:2), got:"
    echo "${hits:-<nothing>}"
    return 1
  fi

  local files=("$SCRIPT_DIR"/*.sh) n=0 f
  for f in "${files[@]}"; do
    command grep -qE '^[^#]*set[[:space:]]+-[A-Za-z]*o[[:space:]]+pipefail' "$f" && n=$((n + 1))
  done
  if [ "$n" -eq 0 ]; then
    echo "FAIL: pipefail-grep-q - no script under scripts/ sets pipefail; the scan reached nothing"
    return 1
  fi
  hits=$(pipefail_grep_q_sites "${files[@]}")
  if [ -n "$hits" ]; then
    echo "FAIL: pipefail-grep-q - a pipe into grep -q under pipefail reads a present line as absent when the writer gets SIGPIPE. Use a here-string (command grep -q PAT <<<\"\$x\"):"
    echo "${hits//$REPO_ROOT\//}"
    return 1
  fi
  echo "PASS: pipefail-grep-q - controls passed (1 planted pipe found, 0 false hits); $n pipefail script(s) scanned, 0 pipes into grep -q"
  return 0
}

# awk-portability: every awk-using scripts/check-*.sh runs its --self-test under
# mawk, the awk on the CI runners (agent-os-55re). A script that passes under
# gawk, the awk on most dev boxes, can fail under mawk: PR #613's
# check-full-row-selects.sh passed 11/11 locally and failed 4/11 on CI because
# mawk creates `a[k]` before it evaluates `(k in a ? ...)` on the right-hand
# side (fixed in 81ecfd0). Each check below already runs its own self-test under
# the default awk; this one repeats the awk-using ones under mawk, so the next
# gawk-only construct fails here and not on a red CI run.
#
# MECHANISM: a temp dir holding `awk -> mawk`, put first on PATH for the child
# only. The scripts call `command awk`, which is a PATH lookup. The shim is
# proven first (the shimmed `awk -W version` must say mawk); a shim that did
# not take effect would re-run the default awk and read as a pass.
# SELECTION: scripts/check-*.sh with a non-comment `awk` and a --self-test.
# Awk users with no --self-test are named in the PASS line, not hidden.
# SKIP (rc 3) when mawk is not installed: loud, counted, never a silent pass.
# BLIND SPOT: self-tests only. An awk path that only a scan of the real tree
# reaches is not run under mawk here.
check_awk_portability() {
  local mawk=""
  if [ -x /usr/bin/mawk ]; then
    mawk=/usr/bin/mawk
  else
    mawk=$(command -v mawk 2>/dev/null || true)
  fi
  if [ -z "$mawk" ]; then
    echo "SKIP: awk-portability - no mawk on this box, so the awk self-tests ran under the default awk only; CI runs mawk"
    return 3
  fi

  local shim
  shim=$(mktemp -d) || { echo "FAIL: awk-portability - could not create a temp directory"; return 1; }
  ln -s "$mawk" "$shim/awk"
  local shimmed default
  shimmed=$(PATH="$shim:$PATH" awk -W version 2>&1 | head -n 1)
  default=$(awk -W version 2>&1 | head -n 1)
  case "$shimmed" in
    mawk*) ;;
    *)
      rm -rf "$shim"
      echo "FAIL: awk-portability - the PATH shim did not make awk resolve to mawk (awk -W version said: ${shimmed:-<nothing>}); a self-test run through it would still use the default awk"
      return 1
      ;;
  esac

  local f name body ran=0 failed="" out status skipped_names=""
  for f in "$SCRIPT_DIR"/check-*.sh; do
    name=$(basename "$f")
    [ "$name" = "check-docs.sh" ] && continue
    body=$(command grep -vE '^[[:space:]]*#' "$f")
    command grep -qE '(^|[^A-Za-z_./-])awk([[:space:]]|$)' <<<"$body" || continue
    if ! command grep -qF -- '--self-test' <<<"$body"; then
      skipped_names="$skipped_names $name"
      continue
    fi
    out=$(PATH="$shim:$PATH" bash "$f" --self-test 2>&1)
    status=$?
    ran=$((ran + 1))
    if [ "$status" -ne 0 ]; then
      failed="$failed $name"
      echo "FAIL: awk-portability - $name --self-test failed under $shimmed (exit $status):"
      echo "$out"
    fi
  done
  rm -rf "$shim"

  if [ "$ran" -eq 0 ]; then
    echo "FAIL: awk-portability - no scripts/check-*.sh combines awk with a --self-test; the scan reached nothing"
    return 1
  fi
  if [ -n "$failed" ]; then
    echo "FAIL: awk-portability - self-test failed under mawk, the awk on CI, for:$failed (gawk-only awk construct; see 81ecfd0)"
    return 1
  fi
  echo "PASS: awk-portability - $ran awk self-test(s) passed under $shimmed (default awk: ${default:-unknown})${skipped_names:+; awk users with no --self-test, not run:$skipped_names}"
  return 0
}

# check_dockerhub_pulls delegates to scripts/check-dockerhub-pulls.sh: CI and
# the release build pull no image from Docker Hub outside a reasoned
# allowlist, and every pull from the ECR Public mirror is paced or retried
# (agent-os-an6d). Self-test first, same reasoning as ws-registration.
check_dockerhub_pulls() {
  local script="$SCRIPT_DIR/check-dockerhub-pulls.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: dockerhub-pulls - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: dockerhub-pulls - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  # The ECR Public login script the check requires jobs to run (rule 2e) has
  # its own self-test; a login that fails closed or leaks the token would
  # defeat what the check enforces (agent-os-rcbn).
  local login="$SCRIPT_DIR/ecr-public-login.sh" login_self
  if [ ! -f "$login" ]; then
    echo "FAIL: dockerhub-pulls - $login not found"
    return 1
  fi
  login_self=$(bash "$login" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: dockerhub-pulls - scripts/ecr-public-login.sh --self-test failed:"
    echo "$login_self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: dockerhub-pulls - ${self#dockerhub-pulls }; ${out#check-dockerhub-pulls: }"
    return 0
  fi
  echo "FAIL: dockerhub-pulls - CI pulls from Docker Hub, or pulls from the ECR Public mirror without pacing or a retry:"
  echo "$out"
  return 1
}

# check_safe_merge runs scripts/safe-merge.test.sh, the offline tests of the
# merge script (agent-os-zq6l): a fake gh and local bare repos, no network. The
# script gates merges rather than scanning the tree, so its tests are the check.
check_safe_merge() {
  local test="$SCRIPT_DIR/safe-merge.test.sh"
  if [ ! -f "$test" ]; then
    echo "FAIL: safe-merge - $test not found"
    return 1
  fi
  local out status
  out=$(bash "$test" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: safe-merge - $(tail -n 1 <<<"$out")"
    return 0
  fi
  echo "FAIL: safe-merge - scripts/safe-merge.test.sh exited $status:"
  echo "$out"
  return 1
}

# check_analysis_caches delegates to scripts/check-analysis-caches.sh: on a
# self-hosted runner every golangci-lint, go vet and staticcheck step runs over
# a per-run GOCACHE under RUNNER_TEMP, so an analyzer verdict never comes from
# a cache an earlier job left on the runner (agent-os-p01q, agent-os-ldtp).
# Self-test first, same reasoning as ws-registration.
check_analysis_caches() {
  local script="$SCRIPT_DIR/check-analysis-caches.sh"
  if [ ! -f "$script" ]; then
    echo "FAIL: analysis-caches - $script not found"
    return 1
  fi

  local self status
  self=$(bash "$script" --self-test 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "FAIL: analysis-caches - the check's own self-test failed, so its verdict on the tree cannot be trusted:"
    echo "$self"
    return 1
  fi

  local out
  out=$(bash "$script" 2>&1)
  status=$?
  if [ "$status" -eq 0 ]; then
    echo "PASS: analysis-caches - ${self#analysis-caches }; ${out#check-analysis-caches: }"
    return 0
  fi
  echo "FAIL: analysis-caches - a self-hosted analysis step has no per-run cache:"
  echo "$out"
  return 1
}

# ---------------------------------------------------------------------------
# dispatch
# ---------------------------------------------------------------------------

usage() {
  cat <<USAGE >&2
Usage: $(basename "$0") [--check=<name>]

Valid check names:
  readme-size    README.md is under 200 lines
  contributing   CONTRIBUTING.md exists and is substantive; TESTING.md absent from root
  readme-clean   README.md has no contributor-only headings
  docs-tree      required docs/ pages exist and are non-stub
  links          relative markdown links and anchors resolve
  navigation     no docs page is an orphan or a dead end
  env-coverage   every backend os.Getenv var is documented
  line-continuation  no comment line follows a backslash continuation
  networkidle-probes the E2E settle helper's debounce constant still matches the app's
  locator-count-guard no count()-guard in testing/tests/playwright/ wraps an expect(...)
  ws-registration one WS upgrade path and no ConnectionManager registration outside serveWS
  close-reason   the bug-bead close-reason checker's self-test (the checker itself needs the tracker)
  getter-errors  backend/tools/geterrors exists and backend.yml still runs it as a vettool
  ws-read-deadline no handlers test bounds a wait with a fixed wall-clock duration instead of hangGuardDeadline(t)
  path-containment no lexical path containment check outside backend/internal/pathutil/
  trusted-networks no template or doc recommends all of RFC 1918 as TRUSTED_NETWORKS
  compose-parity dev and prod compose agree on init, the identical-path stacks mount and env keys
  ticker-stop    no backend ticker or timer wait without a stop case (for range t.C, time.Tick, bare <-t.C)
  project-name-lookup no backend query filters on project_name outside GetStackByProjectName
  stack-write-callers no handler calls UpsertStack outside StacksHandler.Create or DeleteStack outside a scanner WithLock
  rclone-delete-argv no rclone delete-capable argv (sync, move, purge, ...) outside RcloneManager.Sync and RestoreRepo
  goroutine-sends no bare channel send inside a goroutine body (a select case, or an allowlisted reason)
  settings-writes no handler func with more than one raw SetSetting, or one inside a loop (SetSettings instead)
  push-switch-writers only SetDirectoryPushEnabled writes directories.git_push_enabled, and only UpdatePushEnabled calls it (writer AND caller)
  full-row-selects no database reader hand-copies a full-row column or Scan list (<x>Columns / scan<X> instead)
  arm-refusal     no scheduler arm function refuses with only a log line (a record...() call, or a reasoned marker)
  pipefail-grep-q no pipe into grep -q in a script that sets pipefail (a here-string instead)
  awk-portability every awk-using check-*.sh --self-test also passes under mawk, the awk on CI
  analysis-caches every golangci-lint, go vet and staticcheck step on a self-hosted job runs over a per-run GOCACHE
  dockerhub-pulls no CI or release image pull from Docker Hub; ECR Public mirror pulls paced or retried
  safe-merge      scripts/safe-merge.sh refuses what it must (offline tests: excluded class behind main, overlap, red checks)

With no arguments, all checks run and a summary is printed.
USAGE
}

run_check() {
  case "$1" in
    readme-size)  check_readme_size ;;
    contributing) check_contributing ;;
    readme-clean) check_readme_clean ;;
    docs-tree)    check_docs_tree ;;
    links)        check_links ;;
    navigation)   check_navigation ;;
    env-coverage) check_env_coverage ;;
    line-continuation) check_line_continuation ;;
    networkidle-probes) check_networkidle_probes ;;
    locator-count-guard) check_locator_count_guard ;;
    ws-registration) check_ws_registration ;;
    close-reason) check_close_reason ;;
    getter-errors) check_getter_errors ;;
    ws-read-deadline) check_ws_read_deadline ;;
    path-containment) check_path_containment ;;
    trusted-networks) check_trusted_networks ;;
    compose-parity) check_compose_parity ;;
    ticker-stop) check_ticker_stop ;;
    env-hand-parse) check_env_hand_parse ;;
    project-name-lookup) check_project_name_lookup ;;
    stack-write-callers) check_stack_write_callers ;;
    rclone-delete-argv) check_rclone_delete_argv ;;
    goroutine-sends) check_goroutine_sends ;;
    settings-writes) check_settings_writes ;;
    push-switch-writers) check_push_switch_writers ;;
    full-row-selects) check_full_row_selects ;;
    arm-refusal) check_arm_refusal ;;
    pipefail-grep-q) check_pipefail_grep_q ;;
    awk-portability) check_awk_portability ;;
    analysis-caches) check_analysis_caches ;;
    dockerhub-pulls) check_dockerhub_pulls ;;
    safe-merge) check_safe_merge ;;
    *) return 2 ;;
  esac
}

main() {
  local requested=""

  if [ "$#" -gt 0 ]; then
    case "$1" in
      --check=*) requested="${1#--check=}" ;;
      -h|--help) usage; exit 0 ;;
      *)
        echo "Unknown argument: $1" >&2
        usage
        exit 2
        ;;
    esac
  fi

  if [ -n "$requested" ]; then
    case " $CHECK_NAMES " in
      *" $requested "*) ;;
      *)
        echo "Unknown check: '$requested'" >&2
        usage
        exit 2
        ;;
    esac
    run_check "$requested"
    exit $?
  fi

  local failed=0 skipped=0 name rc
  for name in $CHECK_NAMES; do
    run_check "$name"
    rc=$?
    case "$rc" in
      0) ;;
      # 3 = the check could not run here and said so out loud. Not a pass,
      # not a failure; counted and named. No check returns 3 today --
      # check_getter_errors was the last one and agent-os-qyg7.2 removed its
      # skip path -- but the accounting stays, because the alternative when
      # the next un-runnable check appears is a silent PASS.
      3) skipped=$((skipped + 1)) ;;
      *) failed=$((failed + 1)) ;;
    esac
  done

  set -- $CHECK_NAMES
  local total="$#"

  echo "----"
  if [ "$skipped" -gt 0 ]; then
    echo "Summary: $((total - failed - skipped))/$total checks passed, $skipped skipped (see SKIP above)"
  else
    echo "Summary: $((total - failed))/$total checks passed"
  fi
  [ "$failed" -eq 0 ]
}

main "$@"
