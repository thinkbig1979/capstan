// Tests for scripts/test-scope.mjs (agent-os-w1bg). Run: node --test scripts/test-scope.test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { categorize, parseDiff, changedTests, textChanges, plan, relatedTests, cUnquote, treeAt } from './test-scope.mjs';

const SCRIPT = fileURLToPath(new URL('./test-scope.mjs', import.meta.url));

const fakeTree = (map) => ({ files: Object.keys(map), read: (ps) => ps.map((p) => map[p]) });
const diffOf = (file, hunks, isNew = false) =>
  parseDiff([`diff --git a/${file} b/${file}`, isNew ? '--- /dev/null' : `--- a/${file}`, `+++ b/${file}`,
    ...hunks.flatMap(([h, ...ls]) => [`@@ -1,1 +1,1 @@ ${h}`, ...ls])].join('\n'));
const noImporters = () => [];
const has = (sha) => { try { execFileSync('git', ['cat-file', '-e', `${sha}^{commit}`]); return true; } catch { return false; } };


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

test('changedTests: only Test funcs changed gives their names; a helper or var change gives null', () => {
  const f = 'backend/internal/services/a_test.go';
  assert.deepEqual([...changedTests(diffOf(f, [['func TestA(t *testing.T) {', '+\tx := 1']])[f])], ['TestA']);
  assert.equal(changedTests(diffOf(f, [['func newFixture(t *testing.T) *fx {', '+\tx := 1']])[f]), null);
  assert.equal(changedTests(diffOf(f, [['var (', '+\tlimit = 3']])[f]), null);
  assert.deepEqual([...changedTests(diffOf(f, [['func TestA(t *testing.T) {', '+\t// why']])[f])], []);
  // Names -run cannot select would give a vacuous "ok [no tests to run]": widen.
  for (const decl of ['func TestMain(m *testing.M) {', 'func (f *fixture) TestHelper(t *testing.T) {', 'func Testable(t *testing.T) {',
    'func BenchmarkA(b *testing.B) {', 'func FuzzA(f *testing.F) {', 'func ExampleA() {']) {
    assert.equal(changedTests(diffOf(f, [[decl, '+\tx := 1']])[f]), null, decl);
  }
});

test('textChanges: reviewer shapes count as text; pure markup does not', () => {
  const fe = 'frontend/src/components/A.tsx';
  const t = (...lines) => textChanges(fe, diffOf(fe, [['', ...lines]])[fe]);
  assert.equal(t('+  <div className="flex gap-2">', "+import { x } from './y'"), false);
  assert.equal(t('+  <div className={cn("flex gap-3", open && "ring-1")}>'), false, 'cn() class list');
  assert.equal(t('+  const c = clsx("p-1 text-sm", x)'), false, 'clsx() class list');
  assert.equal(t('-  <Button className="p-1">Delete</Button>', '+  <Button className="p-1">Remove</Button>'), true, 'className beside text');
  assert.equal(t('+            Remove this stack'), true, 'JSX text on its own line');
  assert.equal(t('+  {count} stacks running'), true, 'text around an expression');
  assert.equal(t('+  <button className="p-1" aria-label="Close dialog">'), true, 'aria-label beside className');
  assert.equal(t('-  <span>Next run in 5 minutes</span>'), true);
  const go = 'backend/internal/handlers/a.go';
  const g = (...lines) => textChanges(go, diffOf(go, [['func f() {', ...lines]])[go]);
  assert.equal(g('+\treturn fmt.Errorf("stack not found: %w", err)'), true);
  assert.equal(g('+\t\tMsg: "stack is locked",'), true, 'Msg field');
  assert.equal(g('+\t\tReason: "busy",'), true, 'Reason field');
  assert.equal(g('+const lockedMessage = "Another operation is running"'), true, 'message const');
  assert.equal(g('+\tslog.Info("stack locked", "id", id)'), false, 'log call');
  assert.equal(g('+\tName string `json:"name,omitempty"`'), false, 'struct tag');
  assert.equal(g('+\tx := y + 1'), false);
  assert.equal(textChanges(fe, undefined), true, 'no diff (--files) must assume text changed');
});

test('plan: a changed non-test Go file runs its whole package; a test-only change runs just its tests', () => {
  const f = 'backend/internal/services/a.go', tf = 'backend/internal/services/a_test.go';
  const tree = fakeTree({ [f]: '', [tf]: 'package services\nfunc TestA(t *testing.T) {}\n' });
  const p = plan({ files: [f], diffs: diffOf(f, [['func DoIt() {', '+\tx := 1']]), tree, importers: noImporters });
  assert.equal(p.go.find((g) => g.pkg === './internal/services').run, null);
  assert.equal(p.go.find((g) => g.pkg === './internal').run, null, 'root source guards always run');
  assert.equal(p.e2e.run, 'none', 'backend-only runs no e2e');
  const q = plan({ files: [tf], diffs: diffOf(tf, [['func TestA(t *testing.T) {', '+\tx := 1']]), tree, importers: noImporters });
  assert.deepEqual(q.go, [{ pkg: './internal/services', run: '^(TestA)$', why: [] }]);
  const nf = 'backend/internal/services/main_test.go';
  const n = plan({ files: [nf], diffs: diffOf(nf, [['', '+func TestMain(m *testing.M) { m.Run() }']], true),
    tree: fakeTree({ [nf]: 'package services\nfunc TestMain(m *testing.M) { m.Run() }\n' }), importers: noImporters });
  assert.equal(n.go[0].run, null, 'a new file holding only TestMain runs the whole package');
});

// The reviewer's two fail-open shapes, against this repo's real services tests.
const realTree = has('HEAD') ? treeAt('HEAD') : null;
for (const [label, hunk] of [
  ['leakBranch: a new method calling gitCommandUnredacted (census TestRawGitCallers9wwa)', ['func (s *GitService) Status() {', '+func (s *GitService) leakBranch() string {', '+\treturn s.gitCommandUnredacted("branch")', '+}']],
  ['PullVerified: a 1-line edit reached by tests through fixtures', ['func (s *GitService) PullVerified(ctx context.Context) error {', '+\tx := 1']],
]) {
  test(`reviewer shape ${label} runs ./internal/services whole`, { skip: !realTree?.files.includes('backend/internal/services/git.go') && 'tree absent' }, () => {
    const f = 'backend/internal/services/git.go';
    const p = plan({ files: [f], diffs: diffOf(f, [hunk]), tree: realTree, importers: noImporters });
    assert.equal(p.go.find((g) => g.pkg === './internal/services').run, null);
  });
}

test('plan: a cross-package source scan runs on any non-test Go change; a same-dir parser test does not', () => {
  const tree = fakeTree({
    'backend/internal/services/a.go': '',
    'backend/internal/database/scan_test.go': 'package database\nfunc TestScan(t *testing.T) { walk(filepath.Join("..", ".."), parser.ParseFile) }\n',
    'backend/internal/models/local_test.go': 'package models\nfunc TestLocal(t *testing.T) { parser.ParseFile(fset, "x.go", nil, 0) }\n',
  });
  const f = 'backend/internal/services/a.go';
  const p = plan({ files: [f], diffs: diffOf(f, [['func DoIt() {', '+\tx := 1']]), tree, importers: noImporters });
  assert.deepEqual(p.go.find((g) => g.pkg === './internal/database')?.run, '^(TestScan)$');
  assert.equal(p.go.find((g) => g.pkg === './internal/models'), undefined);
  const t = plan({ files: ['frontend/src/lib/x.ts'], diffs: null, tree, importers: noImporters });
  assert.equal(t.go.find((g) => g.pkg === './internal/database'), undefined, 'no Go source changed');
});

test('plan: a test in another package that reads a changed file by name is selected', () => {
  const tree = fakeTree({
    'frontend/src/types/index.ts': '',
    'backend/internal/handlers/rgug_test.go': 'package handlers\nvar p = filepath.Join("..", "frontend", "src", "types", "index.ts")\nfunc TestTypes(t *testing.T) {}\n',
    'backend/internal/version/ld_test.go': 'package version\nconst d = "../../../docker/Dockerfile"\nfunc TestLd(t *testing.T) {}\n',
  });
  const p = plan({ files: ['frontend/src/types/index.ts', 'docker/Dockerfile'], diffs: null, tree, importers: noImporters });
  assert.deepEqual(p.go.map((g) => [g.pkg, g.run]).sort(), [['./internal/handlers', '^(TestTypes)$'], ['./internal/version', '^(TestLd)$']]);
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

test('relatedTests: a vi.mock() of a module and a directory index import both count', () => {
  const tree = fakeTree({
    'frontend/src/lib/api.ts': 'export const get = 1',
    'frontend/src/types/index.ts': 'export type T = 1',
    'frontend/src/__tests__/mocks.test.tsx': "vi.mock('@/lib/api', () => ({}))",
    'frontend/src/__tests__/types.test.ts': "import type { T } from '@/types'",
  });
  assert.deepEqual(relatedTests(['frontend/src/lib/api.ts'], tree.files, tree.read), ['frontend/src/__tests__/mocks.test.tsx']);
  assert.deepEqual(relatedTests(['frontend/src/types/index.ts'], tree.files, tree.read), ['frontend/src/__tests__/types.test.ts']);
});

test('plan: a docs change is the in-app help screen: help specs and text', () => {
  const p = plan({ files: ['docs/help/dashboard.md'], diffs: null, tree: fakeTree({}) });
  assert.equal(p.e2e.run, 'specs');
  assert.deepEqual(p.e2e.specs, ['a11y.spec.ts', 'help.spec.ts']);
  assert.equal(p.text, true);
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

// Replays of merged PRs (acceptance). They need BOTH ends of `sha^..sha`: a
// self-hosted runner's persistent workspace can hold a commit without its
// parent (Frontend CI run 47113794287), so checking `sha` alone is not enough.
const replaySkip = (sha, exists = has) => {
  const missing = [`${sha}^`, sha].filter((r) => !exists(r));
  return missing.length ? `missing ${missing.join(' and ')}` : false;
};

test('replaySkip: skips when either end of the range is missing, and names it', () => {
  assert.equal(replaySkip('abc', () => true), false);
  assert.equal(replaySkip('abc', (r) => r !== 'abc^'), 'missing abc^');
  assert.equal(replaySkip('abc', (r) => r !== 'abc'), 'missing abc');
  assert.equal(replaySkip('abc', () => false), 'missing abc^ and abc');
});

test('test-scope fails closed, no plan, when a range end cannot be resolved', () => {
  const dir = mkdtempSync(join(tmpdir(), 'test-scope-'));
  try {
    const g = (...a) => execFileSync('git', a, { cwd: dir, encoding: 'utf8' });
    g('init', '-q', '.'); g('config', 'user.email', 't@t'); g('config', 'user.name', 't');
    writeFileSync(join(dir, 'a.go'), 'package a\n'); g('add', '.'); g('commit', '-qm', 'root');
    let r;
    try { execFileSync('node', [SCRIPT, 'HEAD^..HEAD'], { cwd: dir, encoding: 'utf8', stdio: 'pipe' }); } catch (e) { r = e; }
    assert.ok(r, 'must exit non-zero');
    assert.equal(r.status, 2);
    assert.equal(r.stdout, '', 'no plan printed');
    assert.match(r.stderr, /^test-scope: cannot resolve HEAD\^ in range HEAD\^\.\.HEAD/);
    assert.doesNotMatch(r.stderr, /\n\s+at /, 'no stack trace');
  } finally { rmSync(dir, { recursive: true, force: true }); }
});

const replay = (sha) => JSON.parse(execFileSync('node', ['scripts/test-scope.mjs', `${sha}^..${sha}`, '--json'], { encoding: 'utf8' }));

test('replay #766 (frontend, text)', { skip: replaySkip('7f15763') }, () => {
  const p = replay('7f15763');
  assert.equal(p.text, true);
  assert.equal(p.e2e.run, 'full');
  for (const t of ['BackupStatusCard.test.tsx', 'format.test.ts', 'AutoCleanupPanel.test.tsx']) assert.ok(p.vitest.some((v) => v.endsWith(t)), t);
  assert.deepEqual(p.go, []);
});

test('replay #768 (backend)', { skip: replaySkip('e949272') }, () => {
  const p = replay('e949272');
  assert.equal(p.e2e.run, 'none');
  assert.equal(p.go.find((g) => g.pkg === './internal/services').run, null, 'whole package');
  assert.deepEqual(p.vitest, []);
  assert.ok(p.guards.includes('bash scripts/check-docs.sh'));
});

test('replay #771 (deps, CI config)', { skip: replaySkip('e1b832b') }, () => {
  const p = replay('e1b832b');
  assert.equal(p.e2e.run, 'full');
  assert.ok(p.widen.some((w) => w.includes('§7.2')));
  assert.deepEqual(p.categories.deps, ['frontend/package.json', 'frontend/pnpm-lock.yaml']);
});
