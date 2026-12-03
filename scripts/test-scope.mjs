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

const FUNC = /^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)/;
// A name `go test -run` can select: a top-level TestX where X is not
// lowercase. TestMain, methods, helpers, Benchmark/Fuzz/Example are not; a
// -run naming only those matches nothing and reads "ok [no tests to run]".
const RUNNABLE = /^func\s+Test(?![a-z])(?!Main\b)\w*\s*\(/;
// The Test funcs a _test.go diff changes, or null when a hunk touches anything
// else (a helper, a var, an import of a file that is not new): the caller then
// runs the whole package. Comment-only hunks touch nothing.
export function changedTests(d) {
  const names = new Set();
  for (const h of d.hunks) {
    if (h.lines.every((l) => /^[+-]\s*(\/\/.*)?$/.test(l))) continue;
    const decls = [h.header, ...h.lines.map((l) => l.slice(1))].filter((x) => FUNC.test(x));
    if (!decls.length || decls.some((x) => !RUNNABLE.test(x))) return null;
    decls.forEach((x) => names.add(x.match(FUNC)[1]));
  }
  return names;
}

// Top-level funcs of a Go file: [{name, body}], body running to the next func.
export function goFuncs(src) {
  const parts = src.split(/^(?=func\s)/m).slice(1);
  return parts.map((p) => ({ name: p.match(FUNC)?.[1], test: RUNNABLE.test(p), body: p })).filter((f) => f.name);
}

// User-visible text: over-flagging is the accepted direction (§4 widens on
// doubt). Frontend: the values of attributes that never render are stripped,
// then any string literal, JSX text node or bare text line left counts. Go:
// any string literal outside a log call or an import spec counts.
const ATTR = /\b(className|variant|size|key|data-testid|id|href|to|type|ref|role|src)=(\{[^{}]*\}|"[^"]*"|'[^']*')/g;
const LIT = /"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|`([^`\n]*)`/g;
const SKIP = /^\s*(import\b|export \* from|\/\/|\/?\*|package\b)/;
const GO_LOG = /\b(log|slog|logger|logging)\.\w+\(/;
const words = (s) => /[A-Za-z]{2,}/.test(s);
export function textChanges(file, d) {
  if (!d || categorize(file) === 'help-docs') return true;
  const go = file.endsWith('.go') && !file.endsWith('_test.go'), fe = categorize(file) === 'frontend';
  if (!go && !fe) return false;
  for (const l of d.hunks.flatMap((h) => h.lines)) {
    let body = l.slice(1);
    if (SKIP.test(body) || (go && (GO_LOG.test(body) || /^\s*(\w+\s+)?"[^"]*"\s*$/.test(body)))) continue;
    const found = [];
    if (fe) {
      body = body.replace(ATTR, '').replace(/\b(cn|clsx|twMerge)\([^()]*\)/g, ''); // class lists are not text
      for (const m of body.matchAll(/>([^<>]*)</g)) if (words(m[1].replace(/\{[^{}]*\}/g, ''))) found.push(m[1]);
      const bare = body.replace(/\{[^{}]*\}/g, ' ');
      if (!/["'`<>=;(){}]/.test(bare) && words(bare)) found.push(bare);
    }
    for (const m of body.matchAll(LIT)) {
      const v = m[1] ?? m[2] ?? m[3];
      if (words(v) && !(go && m[3] !== undefined && /^\w+:"/.test(v))) found.push(v); // a Go struct tag is not text
    }
    if (found.length) return true;
  }
  return false;
}

// --- tree access (at a commit, or the working tree) ---------------------------
export function treeAt(rev) {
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
export function plan({ files, diffs, tree, importers = goImporters }) {
  if (!files.length) throw new Error('no changed files');
  const cats = {}, widen = [], go = new Map(), feChanged = [], screens = new Set(), specs = new Set(), notes = [];
  let text = false, sharedFe = false, e2eFull = false;
  const goPkg = (dir) => go.get(dir) || go.set(dir, { all: false, tests: new Set(), why: new Set() }).get(dir);

  for (const f of files) {
    const c = categorize(f);
    (cats[c] ||= []).push(f);
    const d = diffs?.[f];
    if (textChanges(f, d)) text = true;
    if (c.startsWith('backend') || c === 'schema') {
      const dir = path.posix.dirname(f.startsWith('backend/internal/integrationtest/') ? 'backend/internal/integrationtest/x' : f);
      const p = goPkg(dir);
      if (c !== 'backend-test') p.all = true, p.why.add(`${f} changed`);
      else if (d?.isNew) p.newFiles = [...(p.newFiles || []), f];
      else {
        const t = d && changedTests(d);
        if (t) p.tests = new Set([...p.tests, ...t]);
        else p.all = true, p.why.add(`${f}: change outside a Test func, or no diff`);
      }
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

  // Go: the whole package for any changed non-test file (identifier-keyed
  // -run selection missed callers reached through fixtures, and census tests
  // that name no caller). A change confined to tests runs just those tests.
  const goOut = [];
  for (const [dir, p] of [...go].sort()) {
    if (!p.all) {
      const newOnes = (p.newFiles || []).flatMap((f) => goFuncs(tree.read([f])[0] || '').filter((fn) => fn.test).map((fn) => fn.name));
      p.run = [...new Set([...p.tests, ...newOnes])].sort();
      if (!p.run.length) p.all = true, p.why.add('no Test func found in the changed tests');
    }
    goOut.push({ pkg: './' + dir.replace(/^backend\/?/, ''), run: p.all ? null : `^(${p.run.join('|')})$`, why: p.all ? [...p.why] : [] });
  }
  // Tests in other packages that read a changed file by name: a source guard
  // naming services/git.go, a test reading frontend/src/types/index.ts or
  // docker/Dockerfile. Matched inside string literals anywhere in the test
  // file (a path is often a package-level var), and the whole file's tests run.
  // Also: a test outside the root guard package that parses Go source and
  // reaches outside its own directory ("..") is a cross-package census
  // (database's TestEverySettingsKeyIsClassified walks internal/ and cmd/);
  // it runs whenever any non-test Go file changes.
  const named = files.filter((f) => !/(_test\.go|\.test\.tsx?)$/.test(f)).map((f) => path.posix.basename(f));
  const goSrc = files.some((f) => f.endsWith('.go') && !f.endsWith('_test.go'));
  if (named.length) {
    const allTests = tree.files.filter((f) => f.startsWith('backend/') && f.endsWith('_test.go'));
    const contents = tree.read(allTests);
    for (const [i, tf] of allTests.entries()) {
      const lits = [...contents[i].matchAll(LIT)].map((m) => m[1] ?? m[2] ?? m[3]);
      const crossScan = goSrc && !/^backend\/internal\/[^/]+_test\.go$/.test(tf)
        && /\bparser\.Parse|\bpackages\.Load\(|\btoken\.NewFileSet\(/.test(contents[i]) && lits.some((v) => v === '..' || v.startsWith('../'));
      if (!crossScan && !named.some((b) => lits.some((v) => v === b || v.endsWith('/' + b)))) continue;
      const pkg = './' + path.posix.dirname(tf).replace(/^backend\/?/, '');
      const names = goFuncs(contents[i]).filter((fn) => fn.test).map((fn) => fn.name);
      const row = goOut.find((r) => r.pkg === pkg);
      if (!names.length || row?.run === null) continue;
      if (row) row.run = `^(${[...new Set([...row.run.slice(2, -2).split('|'), ...names])].sort().join('|')})$`;
      else goOut.push({ pkg, run: `^(${names.join('|')})$`, why: [], note: `${crossScan ? 'cross-package source scan' : 'reads a changed file by name'} (${path.posix.basename(tf)})` });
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
  return {
    categories: cats, widen, text,
    go: goOut, goImporters: importerPkgs, vitest, untested, e2e, notes,
    guards: files.some((f) => /^(scripts\/|docs\/|README|CONTRIBUTING|backend\/)/.test(f)) ? ['bash scripts/check-docs.sh'] : [],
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
  if (p.guards.length) L.push(`guards: ${p.guards.join('; ')}`);
  p.notes.forEach((n) => L.push(`note: ${n}`));
  return L.join('\n');
}

const fail = (msg) => { console.error(`test-scope: ${msg}`); process.exit(2); };

function main(argv) {
  const json = argv.includes('--json');
  const args = argv.filter((a) => a !== '--json');
  let files, diffs = null, rev = null;
  if (args[0] === '--files') files = args.slice(1);
  else {
    const range = args[0] || 'origin/main...HEAD';
    rev = range.includes('..') ? range.split(/\.{2,3}/)[1] || 'HEAD' : range;
    // Fail closed, never a plan: an end git cannot resolve (a shallow clone
    // keeps a commit but not its parent) would otherwise die mid-diff.
    const ends = range.includes('..') ? range.split(/\.{2,3}/).map((e) => e || 'HEAD') : [range];
    const missing = ends.filter((e) => { try { git(['rev-parse', '--verify', '--quiet', `${e}^{commit}`], { stdio: ['ignore', 'pipe', 'ignore'] }); return false; } catch { return true; } });
    if (missing.length) fail(`cannot resolve ${missing.join(', ')} in range ${range} (shallow clone? fetch more history)`);
    try {
      files = git(['diff', '--name-only', '-z', range], { stdio: ['ignore', 'pipe', 'pipe'] }).split('\0').filter(Boolean);
      diffs = parseDiff(git(['diff', '-U0', range], { stdio: ['ignore', 'pipe', 'pipe'] }));
    } catch (e) { fail(`git diff ${range} failed: ${String(e.stderr || e.message).trim().split('\n')[0]}`); }
  }
  if (!files.length) { console.error('test-scope: no changed files'); process.exit(1); }
  const p = plan({ files, diffs, tree: treeAt(rev) });
  console.log(json ? JSON.stringify(p, null, 2) : render(p));
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main(process.argv.slice(2));
