#!/usr/bin/env node
// scripts/test-scope.mjs (agent-os-w1bg): which tests a change needs before
// push, per capacity-rules §4 ("where a repo has a test-scope script, its
// output decides").
//
//   node scripts/test-scope.mjs [<git range>]     default origin/main...HEAD
//   node scripts/test-scope.mjs --files <path>...  no diff: text is assumed changed
//   add --json for machine output
//
// Fails closed: a path no rule knows, a Go hunk outside any func, or a
// missing diff all widen the plan; the plan is never empty for a non-empty
// change. Files are read at the range's end commit, so past PRs replay
// against their own tree. Go importers come from `go list` on the CURRENT
// tree (an approximation for old ranges).
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const git = (args, opts = {}) =>
  execFileSync('git', args, { encoding: 'utf8', maxBuffer: 256 << 20, ...opts });

// First match wins. Order matters: tests and helpers before their parents.
export const RULES = [
  [/^\.beads\//, 'beads'],
  [/^\.github\//, 'ci-config'],
  [/^(backend\/go\.(mod|sum)|(frontend\/)?(package\.json|pnpm-lock\.yaml|pnpm-workspace\.yaml))$/, 'deps'],
  [/^backend\/internal\/database\/migrations[^/]*\.go$/, 'schema'],
  [/^backend\/(internal\/integrationtest\/|.*_test\.go$)/, 'backend-test'],
  [/^backend\/(cmd\/server\/|internal\/middleware\/|internal\/handlers\/auth[^/]*\.go$)/, 'backend-core'],
  [/^backend\/.*\.go$/, 'backend'],
  [/^frontend\/src\/test\//, 'frontend-test-helpers'],
  [/^frontend\/src\/(.*\/)?(__tests__\/|[^/]*\.test\.tsx?$)/, 'frontend-test'],
  [/^frontend\/src\//, 'frontend'],
  [/^frontend\/[^/]+$/, 'frontend-config'],
  [/^(playwright\.config\.ts|testing\/tests\/playwright\/helpers\/)/, 'e2e-helpers'],
  [/^testing\/tests\/playwright\/[^/]*\.spec\.ts$/, 'e2e-spec'],
  [/^docs\/.*\.md$/, 'help-docs'], // bundled into the in-app help (frontend/src/help/docs-raw.ts)
  [/\.md$/, 'docs'],
  [/^scripts\//, 'scripts'],
  [/^(docker\/|docker-compose[^/]*\.ya?ml$|\.dockerignore$)/, 'deploy-artefact'],
];
export const categorize = (f) => (RULES.find(([re]) => re.test(f)) || [null, 'unknown'])[1];

// Frontend file -> screen; a screen's e2e specs. a11y.spec.ts visits every screen.
const SCREENS = [
  [/^frontend\/src\/(pages\/DashboardPage|components\/dashboard\/)/, 'dashboard'],
  [/^frontend\/src\/(pages\/StackPage|components\/(stack|git)\/)/, 'stack'],
  [/^frontend\/src\/(pages\/SettingsPage|components\/settings\/)/, 'settings'],
  [/^frontend\/src\/components\/host\//, 'host'],
  [/^frontend\/src\/(pages\/(Login|Setup)Page|components\/auth\/|hooks\/useAuth)/, 'auth'],
  [/^(frontend\/src\/help\/|docs\/)/, 'help'],
];
export const SCREEN_SPECS = {
  dashboard: ['dashboard-backups.spec.ts', 'a11y.spec.ts'],
  stack: ['terminal-flow.spec.ts', 'git-commit-push.spec.ts', 'backup-flow.spec.ts', 'a11y.spec.ts'],
  settings: ['backup-flow.spec.ts', 'host-tools.spec.ts', 'a11y.spec.ts'],
  host: ['host-tools.spec.ts', 'a11y.spec.ts'],
  auth: ['auth-session.spec.ts'],
  help: ['help.spec.ts', 'a11y.spec.ts'],
};
export const screenOf = (f) => (SCREENS.find(([re]) => re.test(f)) || [null, null])[1];

// --- diff parsing -----------------------------------------------------------
// git C-quotes a path holding a `"`, a control or a non-ASCII byte
// ("frontend/src/caf\303\251.tsx"); undo it so the classifiers see the path.
export function cUnquote(s) {
  if (!s.startsWith('"')) return s;
  const bytes = [];
  const body = s.slice(1, -1);
  const esc = { n: 10, t: 9, r: 13, b: 8, f: 12, v: 11, a: 7, '"': 34, '\\': 92 };
  for (let i = 0; i < body.length; i++) {
    if (body[i] !== '\\') { bytes.push(...Buffer.from(body[i])); continue; }
    const oct = body.slice(i + 1, i + 4);
    if (/^[0-7]{3}$/.test(oct)) bytes.push(parseInt(oct, 8)), (i += 3);
    else bytes.push(esc[body[++i]] ?? body.charCodeAt(i));
  }
  return Buffer.from(bytes).toString('utf8');
}

// Split `git diff -U0` output into { file: { hunks: [{header, lines}], isNew } },
// keyed by the path on the ---/+++ lines (unquoted), not the ambiguous
// `diff --git` line. Those lines are headers only before a file's first @@.
export function parseDiff(text) {
  const out = {};
  let cur = null, head = false, a = null;
  for (const line of text.split('\n')) {
    let m;
    if (line.startsWith('diff --git ')) cur = { hunks: [], isNew: false }, head = true, a = null;
    else if (!cur) continue;
    else if (head && line.startsWith('--- ')) a = line.slice(4).replace(/\t$/, '');
    else if (head && line.startsWith('+++ ')) {
      const b = line.slice(4).replace(/\t$/, '');
      cur.isNew = a === '/dev/null';
      out[cUnquote(b === '/dev/null' ? a : b).replace(/^[ab]\//, '')] = cur;
    } else if ((m = line.match(/^@@ [^@]* @@ ?(.*)$/))) head = false, cur.hunks.push({ header: m[1], lines: [] });
    else if (/^[+-](?![+-]{2} )/.test(line) && cur.hunks.length) cur.hunks.at(-1).lines.push(line);
  }
  return out;
}

// m[1] = receiver type (methods), m[2] = func name.
const FUNC = /^func\s+(?:\(\s*(?:\w+\s+)?\*?\s*([A-Za-z_]\w*)[^)]*\)\s*)?([A-Za-z_]\w*)/;
// A method is keyed on its receiver type: its name (Run, Close) also matches
// t.Run and every other receiver's method, so it would select every test.
const ident = (m) => m && (m[1] || m[2]);
// Identifiers a Go file's hunks touch, or null when a hunk sits outside any
// func (a const, var or type change): the caller widens then. Import-only and
// comment-only hunks touch nothing a test can observe.
export function goTouchedFuncs(d) {
  const names = new Set();
  for (const h of d.hunks) {
    if (/^import\b/.test(h.header) || h.lines.every((l) => /^[+-]\s*(\/\/.*)?$/.test(l))) continue;
    const own = h.lines.map((l) => ident(l.slice(1).match(FUNC))).filter(Boolean);
    const head = ident(h.header.match(FUNC));
    if (!head && !own.length) return null;
    if (head) names.add(head);
    own.forEach((n) => names.add(n));
  }
  return names;
}

// Top-level funcs of a Go file: [{name, body}], body running to the next func.
export function goFuncs(src) {
  const parts = src.split(/^(?=func\s)/m).slice(1);
  return parts.map((p) => ({ name: p.match(FUNC)?.[2], body: p })).filter((f) => f.name);
}

const STRINGY = /(["'`])((?:(?!\1).)*[A-Za-z]{2,}(?:(?!\1).)*)\1|>([^<>{}]*[A-Za-z]{2,}[^<>{}]*)</g;
const NOT_TEXT = /^\s*(import\b|export \* from|\/\/|\*|.*\b(className|data-testid|key|href|to|variant|size|type|id)=)/;
// User-visible text changed? Returns the removed literals (for the pin sweep)
// and whether any added or removed line carries text.
export function textChanges(file, d) {
  if (!d) return { changed: true, old: [] };
  if (categorize(file) === 'help-docs') return { changed: true, old: [] };
  const go = file.endsWith('.go'), fe = /^frontend\/src\/.*\.tsx?$/.test(file);
  if (!go && !fe) return { changed: false, old: [] };
  const old = [];
  let changed = false;
  for (const l of d.hunks.flatMap((h) => h.lines)) {
    const body = l.slice(1);
    if (NOT_TEXT.test(body)) continue;
    if (go && !/(errors\.New|Errorf|Error\(|[Mm]essage|writeJSON|http\.Error|"[A-Z][a-z]+ [a-z])/.test(body)) continue;
    const lits = [...body.matchAll(STRINGY)].map((m) => (m[2] ?? m[3]).trim()).filter((s) => s.length >= 4 && !/^[\w./@-]+$/.test(s));
    if (!lits.length) continue;
    changed = true;
    if (l[0] === '-') old.push(...lits);
  }
  return { changed, old };
}

// --- tree access (at a commit, or the working tree) ---------------------------
function treeAt(rev) {
  const ref = rev || 'HEAD';
  const files = git(['ls-tree', '-r', '-z', '--name-only', ref]).split('\0').filter(Boolean);
  const cache = new Map();
  const read = (paths) => {
    const want = paths.filter((p) => !cache.has(p));
    if (want.length) {
      const out = rev ? git(['cat-file', '--batch'], { input: Buffer.from(want.map((p) => `${ref}:${p}`).join('\n') + '\n', 'utf8'), encoding: 'latin1' }) : null;
      if (rev) {
        let i = 0;
        for (const p of want) {
          const nl = out.indexOf('\n', i);
          // A missing object would read as an empty file: no imports, no tests.
          if (out.slice(i, nl).endsWith(' missing')) throw new Error(`test-scope: cannot read ${ref}:${p}`);
          const size = Number(out.slice(i, nl).split(' ')[2] || 0);
          cache.set(p, Buffer.from(out.slice(nl + 1, nl + 1 + size), 'latin1').toString('utf8'));
          i = nl + 1 + size + 1;
        }
      } else for (const p of want) cache.set(p, git(['show', `:${p}`]).toString());
    }
    return paths.map((p) => cache.get(p));
  };
  return { files, read };
}

// Reverse import walk: the vitest files that import `changed` (transitively).
export function relatedTests(changed, files, read) {
  const src = files.filter((f) => /^frontend\/src\/.*\.tsx?$/.test(f));
  const set = new Set(src);
  const rev = new Map();
  const IMP = /(?:from\s+|import\s*\(\s*|import\s+|vi\.mock\(\s*)['"]([^'"]+)['"]/g;
  const contents = read(src);
  src.forEach((f, i) => {
    for (const [, spec] of contents[i].matchAll(IMP)) {
      const base = spec.startsWith('@/') ? path.posix.join('frontend/src', spec.slice(2))
        : spec.startsWith('.') ? path.posix.join(path.posix.dirname(f), spec) : null;
      if (!base) continue;
      const hit = ['', '.ts', '.tsx', '/index.ts', '/index.tsx'].map((e) => base + e).find((c) => set.has(c));
      if (hit) (rev.get(hit) || rev.set(hit, new Set()).get(hit)).add(f);
    }
  });
  const seen = new Set(changed), queue = [...changed];
  while (queue.length) for (const n of rev.get(queue.shift()) || []) if (!seen.has(n)) seen.add(n), queue.push(n);
  return [...seen].filter((f) => categorize(f) === 'frontend-test').sort();
}

function goImporters(pkgDirs) {
  const mod = 'github.com/thinkbig1979/capstan/backend';
  let out;
  try {
    out = execFileSync('go',
      ['list', '-f', '{{.Dir}}|{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}', './...'],
      { cwd: 'backend', encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] });
  } catch { return ['backend/...']; } // cannot list importers: widen to every package
  const want = new Set(pkgDirs.map((d) => mod + d.replace(/^backend/, '')));
  const res = new Set();
  for (const line of out.split('\n').filter(Boolean)) {
    const [dir, imps] = line.split('|');
    if (imps.split(' ').some((i) => want.has(i))) res.add('backend/' + path.relative(path.resolve('backend'), dir));
  }
  return [...res];
}

// --- the plan -------------------------------------------------------------------
export function plan({ files, diffs, tree, importers = goImporters, pinSweep = () => [] }) {
  if (!files.length) throw new Error('no changed files');
  const cats = {}, widen = [], go = new Map(), feChanged = [], screens = new Set(), specs = new Set(), notes = [];
  let text = false, sharedFe = false, e2eFull = false;
  const oldText = [];
  const goPkg = (dir) => go.get(dir) || go.set(dir, { all: false, tests: new Set(), why: new Set() }).get(dir);

  for (const f of files) {
    const c = categorize(f);
    (cats[c] ||= []).push(f);
    const d = diffs?.[f];
    const t = textChanges(f, d);
    if (t.changed) text = true;
    oldText.push(...t.old);
    if (c.startsWith('backend') || c === 'schema') {
      const dir = path.posix.dirname(f.startsWith('backend/internal/integrationtest/') ? 'backend/internal/integrationtest/x' : f);
      const p = goPkg(dir);
      const touched = d && !d.isNew ? goTouchedFuncs(d) : null;
      if (c === 'backend-test' && d?.isNew) p.tests.add(`${path.posix.basename(f)}: all its tests`), p.newFiles = [...(p.newFiles || []), f];
      else if (!touched) p.all = true, p.why.add(`${f}: change outside a func or no diff`);
      else p.idents = new Set([...(p.idents || []), ...touched]);
      if (c === 'schema' || c === 'backend-core') widen.push(`${f}: ${c} change, run ${dir} plus its importers`);
      if (c !== 'backend-test') { const g = goPkg('backend/internal'); g.all = true; g.why.add('root source-guard tests (package internal)'); }
    } else if (c === 'frontend') {
      feChanged.push(f);
      const s = screenOf(f);
      if (s) screens.add(s); else sharedFe = true;
    } else if (c === 'frontend-test') feChanged.push(f);
    else if (c === 'help-docs') screens.add('help');
    else if (c === 'e2e-spec') specs.add(path.posix.basename(f));
    else if (c === 'e2e-helpers') e2eFull = true, widen.push(`${f}: e2e helper, full e2e plus a flake proof of the specs using it`);
    else if (['frontend-test-helpers', 'frontend-config', 'deps', 'ci-config', 'unknown', 'deploy-artefact'].includes(c)) {
      if (c !== 'deps' || !f.startsWith('backend/')) e2eFull = true;
      widen.push(`${f}: ${c}, full suites (PR CI runs them)${c === 'deps' || c === 'ci-config' ? '; rebase and re-test before merge (§7.2)' : ''}`);
    }
  }

  // Go: -run patterns from tests that mention a touched identifier.
  const goOut = [];
  for (const [dir, p] of [...go].sort()) {
    const testFiles = tree.files.filter((f) => path.posix.dirname(f) === dir && f.endsWith('_test.go'));
    if (!p.all) {
      const bodies = tree.read(testFiles).flatMap((s, i) => goFuncs(s).map((fn) => ({ ...fn, file: testFiles[i] })));
      const names = new Set();
      for (const fn of bodies) {
        if (!/^Test/.test(fn.name)) continue;
        if (p.newFiles?.includes(fn.file) || [...(p.idents || [])].some((id) => new RegExp(`\\b${id}\\b`).test(fn.body))) names.add(fn.name);
      }
      if (!names.size) p.all = true, p.why.add('no test mentions a touched func');
      else p.run = [...names].sort();
    }
    goOut.push({ pkg: './' + dir.replace(/^backend\/?/, ''), run: p.all ? null : `^(${p.run.join('|')})$`, why: p.all ? [...p.why] : [] });
  }
  // Source-guard tests elsewhere that name a changed Go file.
  const goChanged = files.filter((f) => f.endsWith('.go') && !f.endsWith('_test.go'));
  if (goChanged.length) {
    const allTests = tree.files.filter((f) => f.startsWith('backend/') && f.endsWith('_test.go'));
    const contents = tree.read(allTests);
    for (const [i, tf] of allTests.entries()) {
      const hits = goFuncs(contents[i]).filter((fn) => /^Test/.test(fn.name) && goChanged.some((g) => fn.body.includes(path.posix.basename(g))));
      const pkg = './' + path.posix.dirname(tf).replace(/^backend\/?/, '');
      const row = goOut.find((r) => r.pkg === pkg);
      if (!hits.length || row?.run === null) continue;
      const names = hits.map((h) => h.name);
      if (row) row.run = `^(${[...new Set([...row.run.slice(2, -2).split('|'), ...names])].sort().join('|')})$`;
      else goOut.push({ pkg, run: `^(${names.join('|')})$`, why: [], note: `source guard naming a changed file (${path.posix.basename(tf)})` });
    }
  }
  const widenGo = widen.some((w) => /schema|backend-core/.test(w));
  const importerPkgs = widenGo ? importers([...go.keys()]).map((d) => './' + d.replace(/^backend\/?/, '')) : [];

  const vitest = feChanged.length ? relatedTests(feChanged, tree.files, tree.read) : [];
  const untested = feChanged.filter((f) => categorize(f) === 'frontend' && !relatedTests([f], tree.files, tree.read).length);
  for (const s of screens) SCREEN_SPECS[s].forEach((x) => specs.add(x));
  if (sharedFe || screens.size > 1) e2eFull = true;
  const onlyBackend = Object.keys(cats).every((c) => /^backend|^schema$|^docs$|^beads$/.test(c));
  const e2e = onlyBackend && !specs.size ? { run: 'none', why: 'backend-only change runs no e2e (§4)' }
    : e2eFull ? { run: 'full', why: 'more than one screen or a shared component/helper: full e2e; PR CI (e2e-backup.yml) runs every spec on every PR, nothing extra before push' }
    : specs.size ? { run: 'specs', specs: [...specs].sort(), why: 'one screen: these specs on rtest before push (no smoke set is defined in capstan)' }
    : { run: 'none', why: 'no screen touched' };

  if (text) notes.push('user-visible text changed: full unit suite once on rtest (§4 text exception, once RT-4 holds for capstan)');
  const pins = text ? pinSweep([...new Set(oldText)]) : [];
  return {
    categories: cats, widen, text, textPins: pins,
    go: goOut, goImporters: importerPkgs, vitest, untested, e2e, notes,
    guards: files.some((f) => /^(scripts\/|docs\/|README|CONTRIBUTING|backend\/)/.test(f)) ? ['bash scripts/check-docs.sh'] : [],
  };
}

function pinSweepAt(rev) {
  return (strings) => {
    const hits = new Set();
    for (const s of strings.slice(0, 50)) {
      try {
        git(['grep', '-l', '-F', '-e', s, rev || '--cached', '--', 'frontend/src/**/__tests__/**', 'frontend/src/**/*.test.ts*', 'backend/**/*_test.go', 'testing/'])
          .split('\n').filter(Boolean).forEach((h) => hits.add(h.replace(/^[^:]+:(?=\w)/, '')));
      } catch { /* exit 1 = no match */ }
    }
    return [...hits].sort();
  };
}

function render(p) {
  const L = [];
  L.push('categories:', ...Object.entries(p.categories).map(([c, fs]) => `  ${c}: ${fs.join(', ')}`));
  L.push(`widen: ${p.widen.length ? '' : 'no'}`, ...p.widen.map((w) => `  ${w}`));
  L.push('go:', ...(p.go.length ? p.go.map((g) => `  (cd backend && go test ${g.pkg}${g.run ? ` -run '${g.run}'` : ''})${g.why.length ? `   # whole package: ${g.why.join('; ')}` : ''}${g.note ? `   # ${g.note}` : ''}`) : ['  none']));
  if (p.goImporters.length) L.push(`  importers (widen): (cd backend && go test ${p.goImporters.join(' ')})`);
  L.push('vitest:', p.vitest.length ? `  (cd frontend && node_modules/.bin/vitest run ${p.vitest.map((f) => f.replace(/^frontend\//, '')).join(' ')})` : '  none');
  if (p.untested.length) L.push(`  no vitest file imports: ${p.untested.join(', ')}`);
  L.push(`e2e: ${p.e2e.run}${p.e2e.specs ? ` (${p.e2e.specs.join(' ')})` : ''}`, `  ${p.e2e.why}`);
  L.push(`user-visible text: ${p.text ? 'yes' : 'no'}`);
  if (p.textPins.length) L.push(`  tests pinning removed text: ${p.textPins.join(', ')}`);
  if (p.guards.length) L.push(`guards: ${p.guards.join('; ')}`);
  p.notes.forEach((n) => L.push(`note: ${n}`));
  return L.join('\n');
}

function main(argv) {
  const json = argv.includes('--json');
  const args = argv.filter((a) => a !== '--json');
  let files, diffs = null, rev = null;
  if (args[0] === '--files') files = args.slice(1);
  else {
    const range = args[0] || 'origin/main...HEAD';
    rev = range.includes('..') ? range.split(/\.{2,3}/)[1] || 'HEAD' : range;
    files = git(['diff', '--name-only', '-z', range]).split('\0').filter(Boolean);
    diffs = parseDiff(git(['diff', '-U0', range]));
  }
  if (!files.length) { console.error('test-scope: no changed files'); process.exit(1); }
  const p = plan({ files, diffs, tree: treeAt(rev), pinSweep: pinSweepAt(rev) });
  console.log(json ? JSON.stringify(p, null, 2) : render(p));
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main(process.argv.slice(2));
