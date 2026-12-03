// Tests for scripts/test-scope.mjs (agent-os-w1bg). Run: node --test scripts/test-scope.test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { categorize, parseDiff, goTouchedFuncs, textChanges, plan, relatedTests, cUnquote } from './test-scope.mjs';

const SCRIPT = fileURLToPath(new URL('./test-scope.mjs', import.meta.url));

const fakeTree = (map) => ({ files: Object.keys(map), read: (ps) => ps.map((p) => map[p]) });
const diffOf = (file, hunks, isNew = false) =>
  parseDiff([`diff --git a/${file} b/${file}`, isNew ? '--- /dev/null' : `--- a/${file}`, `+++ b/${file}`,
    ...hunks.flatMap(([h, ...ls]) => [`@@ -1,1 +1,1 @@ ${h}`, ...ls])].join('\n'));
const noImporters = () => [];

test('categorize: every rule and the unknown fallback', () => {
  const cases = {
    'backend/internal/services/backup_restic.go': 'backend',
    'backend/internal/services/x_test.go': 'backend-test',
    'backend/internal/database/migrations.go': 'schema',
    'backend/cmd/server/main.go': 'backend-core',
    'backend/internal/middleware/auth.go': 'backend-core',
    'backend/go.sum': 'deps',
    'frontend/pnpm-lock.yaml': 'deps',
    'frontend/src/lib/format.ts': 'frontend',
    'frontend/src/lib/__tests__/format.test.ts': 'frontend-test',
    'frontend/src/test/setup.ts': 'frontend-test-helpers',
    'frontend/vite.config.ts': 'frontend-config',
    '.github/workflows/backend.yml': 'ci-config',
    'testing/tests/playwright/helpers/auth.ts': 'e2e-helpers',
    'testing/tests/playwright/help.spec.ts': 'e2e-spec',
    'docs/help/dashboard.md': 'help-docs',
    'README.md': 'docs',
    'scripts/check-docs.sh': 'scripts',
    'docker/Dockerfile': 'deploy-artefact',
    'Makefile': 'unknown',
  };
  for (const [f, c] of Object.entries(cases)) assert.equal(categorize(f), c, f);
});

test('goTouchedFuncs: method keyed on receiver type, import hunk neutral, const hunk widens', () => {
  const f = 'backend/internal/services/a.go';
  const d = diffOf(f, [['import (', '+\t"sync/atomic"'], ['func (r *execRunner) Run(ctx context.Context) error {', '+\tx := 1'], ['', '+func helper() {}']]);
  assert.deepEqual([...goTouchedFuncs(d[f])].sort(), ['execRunner', 'helper']);
  const c = diffOf(f, [['const (', '+\tlimit = 3']]);
  assert.equal(goTouchedFuncs(c[f]), null);
});

test('textChanges: JSX text and Go error strings count, classNames and imports do not', () => {
  const fe = 'frontend/src/components/A.tsx';
  assert.equal(textChanges(fe, diffOf(fe, [['', '+  <div className="flex gap-2">', "+import { x } from './y'"]])[fe]).changed, false);
  const t = textChanges(fe, diffOf(fe, [['', '-  <span>Next run in 5 minutes</span>', '+  <span>Next run soon</span>']])[fe]);
  assert.equal(t.changed, true);
  assert.deepEqual(t.old, ['Next run in 5 minutes']);
  const go = 'backend/internal/handlers/a.go';
  assert.equal(textChanges(go, diffOf(go, [['func f() {', '+\treturn fmt.Errorf("stack not found: %w", err)']])[go]).changed, true);
  assert.equal(textChanges(go, diffOf(go, [['func f() {', '+\tx := m["key"]']])[go]).changed, false);
  assert.equal(textChanges(fe, undefined).changed, true, 'no diff (--files) must assume text changed');
});

test('plan: Go -run selects tests that mention the touched func, and falls back to the whole package', () => {
  const f = 'backend/internal/services/a.go';
  const tree = fakeTree({
    [f]: '',
    'backend/internal/services/a_test.go': 'package services\nfunc TestUsesDoIt(t *testing.T) { DoIt() }\nfunc TestOther(t *testing.T) { t.Run("x", nil) }\n',
  });
  const p = plan({ files: [f], diffs: diffOf(f, [['func DoIt() {', '+\tx := 1']]), tree, importers: noImporters });
  assert.deepEqual(p.go.find((g) => g.pkg === './internal/services').run, '^(TestUsesDoIt)$');
  assert.equal(p.go.find((g) => g.pkg === './internal').run, null, 'root source guards always run');
  assert.equal(p.e2e.run, 'none', 'backend-only runs no e2e');
  const q = plan({ files: [f], diffs: diffOf(f, [['func Unmentioned() {', '+\tx := 1']]), tree, importers: noImporters });
  assert.equal(q.go.find((g) => g.pkg === './internal/services').run, null);
});

test('plan: schema change widens to importers', () => {
  const f = 'backend/internal/database/migrations.go';
  let asked;
  const p = plan({ files: [f], diffs: diffOf(f, [['func migrate() {', '+\tx := 1']]), tree: fakeTree({ [f]: '' }),
    importers: (dirs) => { asked = dirs; return ['backend/internal/handlers']; } });
  assert.ok(asked.includes('backend/internal/database'));
  assert.deepEqual(p.goImporters, ['./internal/handlers']);
  assert.ok(p.widen.some((w) => w.includes('schema')));
});

test('plan: fails closed on unknown paths, deps, CI config and an empty change', () => {
  for (const f of ['Makefile', 'frontend/package.json', '.github/workflows/frontend.yml', 'frontend/src/test/setup.ts']) {
    const p = plan({ files: [f], diffs: null, tree: fakeTree({}), importers: noImporters });
    assert.ok(p.widen.length > 0, `${f} must widen`);
    assert.equal(p.e2e.run, 'full', `${f} must run the full e2e`);
  }
  assert.throws(() => plan({ files: [], diffs: null, tree: fakeTree({}) }), /no changed files/);
});

test('plan: one screen runs its specs, two screens or a shared module run the full e2e', () => {
  const card = 'frontend/src/components/dashboard/Card.tsx';
  const tree = fakeTree({ [card]: '', 'frontend/src/lib/util.ts': '', 'frontend/src/components/host/P.tsx': '' });
  const one = plan({ files: [card], diffs: diffOf(card, [['', '+  x()']]), tree });
  assert.equal(one.e2e.run, 'specs');
  assert.deepEqual(one.e2e.specs, ['a11y.spec.ts', 'dashboard-backups.spec.ts']);
  assert.equal(plan({ files: [card, 'frontend/src/components/host/P.tsx'], diffs: null, tree }).e2e.run, 'full');
  assert.equal(plan({ files: ['frontend/src/lib/util.ts'], diffs: null, tree }).e2e.run, 'full');
});

test('relatedTests: follows imports transitively, through the @/ alias', () => {
  const tree = fakeTree({
    'frontend/src/lib/f.ts': 'export const f = 1',
    'frontend/src/components/C.tsx': "import { f } from '@/lib/f'",
    'frontend/src/components/__tests__/C.test.tsx': "import C from '../C'",
    'frontend/src/lib/__tests__/other.test.ts': "import x from '../other'",
  });
  assert.deepEqual(relatedTests(['frontend/src/lib/f.ts'], tree.files, tree.read), ['frontend/src/components/__tests__/C.test.tsx']);
});

test('paths git C-quotes (non-ASCII, a double quote) are read and classified', () => {
  assert.equal(cUnquote('"frontend/src/caf\\303\\251.tsx"'), 'frontend/src/café.tsx');
  assert.equal(cUnquote('"a/q\\"x.ts"'), 'a/q"x.ts');
  const dir = mkdtempSync(join(tmpdir(), 'test-scope-'));
  try {
    const g = (...a) => execFileSync('git', a, { cwd: dir, encoding: 'utf8' });
    g('init', '-q', '.'); g('config', 'user.email', 't@t'); g('config', 'user.name', 't');
    // The test file exists before the change, so only the tree listing can find it.
    mkdirSync(join(dir, 'frontend/src/components/__tests__'), { recursive: true });
    writeFileSync(join(dir, 'frontend/src/components/Ü.tsx'), 'export const U = 1\n');
    writeFileSync(join(dir, 'frontend/src/components/__tests__/Ü.test.tsx'), "import { U } from '../Ü'\n");
    writeFileSync(join(dir, 'README.md'), 'x\n'); g('add', '.'); g('commit', '-qm', 'A');
    mkdirSync(join(dir, 'backend/internal/database'), { recursive: true });
    mkdirSync(join(dir, 'frontend/src/test'), { recursive: true });
    const mig = 'backend/internal/database/migrations_café.go', helper = 'frontend/src/test/qu"ote.ts';
    writeFileSync(join(dir, mig), 'package database\n\nfunc migrateCafé() {\n\tx := 1\n}\n');
    writeFileSync(join(dir, helper), 'export const q = 1\n');
    writeFileSync(join(dir, 'frontend/src/components/Ü.tsx'), 'export const U = 2\n');
    g('add', '.'); g('commit', '-qm', 'B');
    const p = JSON.parse(execFileSync('node', [SCRIPT, 'HEAD^..HEAD', '--json'], { cwd: dir, encoding: 'utf8' }));
    assert.deepEqual(p.categories.schema, [mig]);
    assert.deepEqual(p.categories['frontend-test-helpers'], [helper]);
    assert.equal(p.categories.unknown, undefined);
    assert.ok(p.widen.some((w) => w.startsWith(`${mig}: schema`)));
    assert.equal(p.text, false, 'each diff is keyed by its real path, so no file falls back to "no diff, assume text"');
    assert.deepEqual(p.vitest, ['frontend/src/components/__tests__/Ü.test.tsx'], 'the tree listing reads non-ASCII paths');
    assert.deepEqual(p.goImporters, ['./...'], 'no go module here: go list fails, so widen to every package');
  } finally { rmSync(dir, { recursive: true, force: true }); }
});

// Replays of merged PRs (acceptance). Need history: skipped on a shallow clone.
const has = (sha) => { try { execFileSync('git', ['cat-file', '-e', `${sha}^{commit}`]); return true; } catch { return false; } };
const replay = (sha) => JSON.parse(execFileSync('node', ['scripts/test-scope.mjs', `${sha}^..${sha}`, '--json'], { encoding: 'utf8' }));

test('replay #766 (frontend, text)', { skip: !has('7f15763') && 'commit absent' }, () => {
  const p = replay('7f15763');
  assert.equal(p.text, true);
  assert.equal(p.e2e.run, 'full');
  for (const t of ['BackupStatusCard.test.tsx', 'format.test.ts', 'AutoCleanupPanel.test.tsx']) assert.ok(p.vitest.some((v) => v.endsWith(t)), t);
  assert.deepEqual(p.go, []);
});

test('replay #768 (backend)', { skip: !has('e949272') && 'commit absent' }, () => {
  const p = replay('e949272');
  assert.equal(p.e2e.run, 'none');
  const svc = p.go.find((g) => g.pkg === './internal/services');
  for (const t of ['TestResticNilOut_Restore_pl2g', 'TestExecRunner_Run_CancelKillsTheProcessGroup']) assert.match(svc.run, new RegExp(t));
  assert.deepEqual(p.vitest, []);
  assert.ok(p.guards.includes('bash scripts/check-docs.sh'));
});

test('replay #771 (deps, CI config)', { skip: !has('e1b832b') && 'commit absent' }, () => {
  const p = replay('e1b832b');
  assert.equal(p.e2e.run, 'full');
  assert.ok(p.widen.some((w) => w.includes('§7.2')));
  assert.deepEqual(p.categories.deps, ['frontend/package.json', 'frontend/pnpm-lock.yaml']);
});
