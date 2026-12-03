// Tests for scripts/ci-tested-tree.mjs (agent-os-l5yo).
// Run: node --test scripts/ci-tested-tree.test.mjs
//
// Two halves. The first drives the decision logic over a mocked GitHub API:
// every path that is not "a PR tested exactly this tree green, on a push to
// main, with no lockfile change" must come out skip=false. The second reads
// backend.yml and frontend.yml and checks the needs/if wiring, because a test
// job skipped on a PR by a wrong guard would read as PASSING to branch
// protection and let the PR merge untested. CI_TESTED_TREE_WORKFLOWS points
// the second half at another directory (used for mutation runs).

import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  decide,
  isDefaultBranchPush,
  main,
  newestByContext,
  plan,
  record,
  touchesLockfile,
} from './ci-tested-tree.mjs';

const TREE = 'a'.repeat(40);
const OTHER_TREE = 'b'.repeat(40);
const SHA = 'c'.repeat(40);
const HEAD = 'd'.repeat(40);
const MERGE_TREE = 'e'.repeat(40);
const HEAD_TREE = 'f'.repeat(40);
const CTX = 'tested-tree/backend';
const LOCKFILES = [
  'frontend/pnpm-lock.yaml',
  'pnpm-lock.yaml',
  'backend/go.sum',
  'backend/tools/geterrors/go.sum',
];

const pushEnv = (extra = {}) => ({
  GITHUB_TOKEN: 't',
  GITHUB_REPOSITORY: 'o/r',
  GITHUB_SHA: SHA,
  GITHUB_EVENT_NAME: 'push',
  GITHUB_REF: 'refs/heads/main',
  DEFAULT_BRANCH: 'main',
  ...extra,
});

const green = (id, context = CTX, description = TREE) => ({
  id,
  context,
  state: 'success',
  description,
});

/**
 * A fake fetch over a route table: path (after /repos/o/r) -> JSON body, or a
 * number for an HTTP error status. Records every call.
 */
function fakeFetch(routes) {
  const calls = [];
  const fn = async (url, init) => {
    const p = url.replace('https://api.github.com/repos/o/r', '');
    calls.push({ method: init.method, path: p, body: init.body });
    const r = routes[p];
    if (r === undefined) return { ok: false, status: 404, json: async () => ({}) };
    if (typeof r === 'number') return { ok: false, status: r, json: async () => ({}) };
    return { ok: true, status: 200, json: async () => r };
  };
  fn.calls = calls;
  return fn;
}

const planRoutes = (over = {}) => ({
  [`/git/commits/${SHA}`]: { tree: { sha: TREE } },
  [`/commits/${SHA}`]: { files: [{ filename: 'backend/main.go' }] },
  [`/commits/${SHA}/pulls?per_page=100`]: [{ number: 7, head: { sha: HEAD } }],
  [`/commits/${HEAD}/statuses?per_page=100`]: [green(1)],
  ...over,
});

// ---- decide -----------------------------------------------------------------

test('decide: skips when a PR tested exactly this tree green', () => {
  const r = decide(TREE, [{ pr: 7, statuses: [green(1)] }], [CTX]);
  assert.equal(r.skip, true, r.reason);
});

test('decide: runs when the tested tree differs (main moved)', () => {
  const r = decide(TREE, [{ pr: 7, statuses: [green(1, CTX, OTHER_TREE)] }], [CTX]);
  assert.equal(r.skip, false);
  assert.match(r.reason, /tested bbbbbbbbbbbb/);
});

test('decide: runs when the newest status is not success', () => {
  const statuses = [green(1), { id: 2, context: CTX, state: 'failure', description: TREE }];
  assert.equal(decide(TREE, [{ pr: 7, statuses }], [CTX]).skip, false);
});

test('decide: runs when a required context is missing', () => {
  const r = decide(TREE, [{ pr: 7, statuses: [green(1)] }], [CTX, 'tested-tree/frontend']);
  assert.equal(r.skip, false);
  assert.match(r.reason, /tested-tree\/frontend: no status/);
});

test('decide: runs when the description is not a tree SHA', () => {
  const r = decide(TREE, [{ pr: 7, statuses: [green(1, CTX, 'ok')] }], [CTX]);
  assert.equal(r.skip, false);
});

test('decide: runs with no PR, no contexts, or an unreadable tree', () => {
  assert.equal(decide(TREE, [], [CTX]).skip, false);
  assert.equal(decide(TREE, [{ pr: 7, statuses: [green(1)] }], []).skip, false);
  assert.equal(decide('nope', [{ pr: 7, statuses: [green(1)] }], [CTX]).skip, false);
});

test('decide: a second PR can vouch when the first cannot', () => {
  const r = decide(
    TREE,
    [
      { pr: 6, statuses: [green(1, CTX, OTHER_TREE)] },
      { pr: 7, statuses: [green(2)] },
    ],
    [CTX],
  );
  assert.equal(r.skip, true);
  assert.match(r.reason, /PR #7/);
});

test('newestByContext: highest id wins, whatever the order', () => {
  const m = newestByContext([
    { id: 1, context: CTX, state: 'failure' },
    { id: 3, context: CTX, state: 'success' },
    { id: 2, context: CTX, state: 'error' },
  ]);
  assert.equal(m.get(CTX).state, 'success');
});

// ---- event and lockfile gates ------------------------------------------------

test('isDefaultBranchPush: only push on refs/heads/<default>', () => {
  assert.equal(isDefaultBranchPush(pushEnv()), true);
  for (const e of ['schedule', 'workflow_dispatch', 'pull_request']) {
    assert.equal(isDefaultBranchPush(pushEnv({ GITHUB_EVENT_NAME: e })), false, e);
  }
  assert.equal(isDefaultBranchPush(pushEnv({ GITHUB_REF: 'refs/heads/feat/x' })), false);
  assert.equal(isDefaultBranchPush(pushEnv({ DEFAULT_BRANCH: '' })), false);
  assert.equal(isDefaultBranchPush(pushEnv({ DEFAULT_BRANCH: undefined })), false);
});

test('touchesLockfile: each lockfile, renames, and the 300-file cap', () => {
  for (const f of LOCKFILES) {
    assert.equal(touchesLockfile({ files: [{ filename: f }] }, LOCKFILES), true, f);
  }
  assert.equal(
    touchesLockfile({ files: [{ filename: 'x', previous_filename: 'backend/go.sum' }] }, LOCKFILES),
    true,
  );
  assert.equal(touchesLockfile({ files: [{ filename: 'backend/main.go' }] }, LOCKFILES), false);
  const many = Array.from({ length: 300 }, (_, i) => ({ filename: `f${i}` }));
  assert.equal(touchesLockfile({ files: many }, LOCKFILES), true);
  assert.equal(touchesLockfile({}, LOCKFILES), true);
});

// ---- plan ----------------------------------------------------------------------

test('plan: skips on a push to main of a tested tree', async () => {
  const r = await plan(pushEnv(), fakeFetch(planRoutes()), [CTX], LOCKFILES);
  assert.equal(r.skip, true, r.reason);
});

test('plan: never skips a schedule, dispatch or other branch, and calls no API', async () => {
  for (const extra of [
    { GITHUB_EVENT_NAME: 'schedule' },
    { GITHUB_EVENT_NAME: 'workflow_dispatch' },
    { GITHUB_EVENT_NAME: 'pull_request', GITHUB_REF: 'refs/pull/7/merge' },
    { GITHUB_REF: 'refs/heads/release' },
  ]) {
    const f = fakeFetch(planRoutes());
    const r = await plan(pushEnv(extra), f, [CTX], LOCKFILES);
    assert.equal(r.skip, false, JSON.stringify(extra));
    assert.equal(f.calls.length, 0);
  }
});

test('plan: runs when the commit changes a lockfile', async () => {
  const routes = planRoutes({
    [`/commits/${SHA}`]: { files: [{ filename: 'frontend/pnpm-lock.yaml' }] },
  });
  const r = await plan(pushEnv(), fakeFetch(routes), [CTX], LOCKFILES);
  assert.equal(r.skip, false);
  assert.match(r.reason, /lockfile/);
});

test('plan: fails open on an API error at every call', async () => {
  for (const p of [
    `/git/commits/${SHA}`,
    `/commits/${SHA}`,
    `/commits/${SHA}/pulls?per_page=100`,
    `/commits/${HEAD}/statuses?per_page=100`,
  ]) {
    const r = await plan(pushEnv(), fakeFetch(planRoutes({ [p]: 500 })), [CTX], LOCKFILES);
    assert.equal(r.skip, false, p);
    assert.match(r.reason, /could not decide/);
  }
});

test('plan: fails open on missing env and on no PR', async () => {
  const r1 = await plan(pushEnv({ GITHUB_TOKEN: '' }), fakeFetch(planRoutes()), [CTX], LOCKFILES);
  assert.equal(r1.skip, false);
  const r2 = await plan(
    pushEnv(),
    fakeFetch(planRoutes({ [`/commits/${SHA}/pulls?per_page=100`]: [] })),
    [CTX],
    LOCKFILES,
  );
  assert.equal(r2.skip, false);
});

test('main plan: writes skip=true / skip=false to GITHUB_OUTPUT', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ctt-'));
  const out = path.join(dir, 'out');
  const logs = [];
  const argv = ['plan', '--contexts', CTX, '--lockfiles', LOCKFILES.join(',')];
  await main(argv, pushEnv({ GITHUB_OUTPUT: out }), fakeFetch(planRoutes()), (l) => logs.push(l));
  await main(
    argv,
    pushEnv({ GITHUB_OUTPUT: out, GITHUB_EVENT_NAME: 'schedule' }),
    fakeFetch(planRoutes()),
    (l) => logs.push(l),
  );
  assert.equal(fs.readFileSync(out, 'utf8'), 'skip=true\nskip=false\n');
  assert.match(logs[0], /^::notice::skipping/);
  fs.rmSync(dir, { recursive: true });
});

// ---- record --------------------------------------------------------------------

const recordEnv = (extra = {}) => ({
  GITHUB_TOKEN: 't',
  GITHUB_REPOSITORY: 'o/r',
  GITHUB_SHA: SHA, // the test-merge commit
  PR_HEAD_SHA: HEAD,
  ...extra,
});

test('record: writes the MERGE commit tree on the PR head, never the head tree', async () => {
  const f = fakeFetch({
    [`/git/commits/${SHA}`]: { tree: { sha: MERGE_TREE } },
    [`/git/commits/${HEAD}`]: { tree: { sha: HEAD_TREE } },
    [`/statuses/${HEAD}`]: {},
  });
  const r = await record(recordEnv(), f, CTX);
  assert.equal(r.written, true, r.reason);
  const post = f.calls.find((c) => c.method === 'POST');
  assert.equal(post.path, `/statuses/${HEAD}`);
  assert.deepEqual(JSON.parse(post.body), {
    state: 'success',
    context: CTX,
    description: MERGE_TREE,
  });
});

test('record: writes nothing on a bad tree, bad head SHA, missing context or env', async () => {
  const cases = [
    [recordEnv(), { [`/git/commits/${SHA}`]: { tree: { sha: 'x' } } }, CTX],
    [recordEnv({ PR_HEAD_SHA: 'abc' }), { [`/git/commits/${SHA}`]: { tree: { sha: TREE } } }, CTX],
    [recordEnv(), { [`/git/commits/${SHA}`]: { tree: { sha: TREE } } }, undefined],
    [recordEnv({ GITHUB_TOKEN: '' }), { [`/git/commits/${SHA}`]: { tree: { sha: TREE } } }, CTX],
  ];
  for (const [env, routes, ctx] of cases) {
    const f = fakeFetch(routes);
    const r = await record(env, f, ctx);
    assert.equal(r.written, false);
    assert.equal(f.calls.filter((c) => c.method === 'POST').length, 0);
  }
});

test('record and plan agree: a recorded tree is what plan skips on', async () => {
  const f = fakeFetch({
    [`/git/commits/${SHA}`]: { tree: { sha: TREE } },
    [`/statuses/${HEAD}`]: {},
  });
  await record(recordEnv(), f, CTX);
  const description = JSON.parse(f.calls.find((c) => c.method === 'POST').body).description;
  const r = decide(TREE, [{ pr: 7, statuses: [green(1, CTX, description)] }], [CTX]);
  assert.equal(r.skip, true);
});

// ---- workflow wiring -----------------------------------------------------------

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const WF_DIR = process.env.CI_TESTED_TREE_WORKFLOWS || path.join(ROOT, '.github/workflows');
const GUARD = "${{ !cancelled() && needs.plan.outputs.skip != 'true' }}";
const PLAN_IF =
  "github.event_name == 'push' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch)";

/** Jobs of a workflow as { name -> block text }, by two-space indentation. */
function jobsOf(text) {
  const start = text.search(/^jobs:\s*$/m);
  assert.ok(start >= 0, 'no jobs: key');
  const body = text.slice(start).split('\n').slice(1);
  const jobs = new Map();
  let current = null;
  for (const line of body) {
    const m = /^ {2}([A-Za-z0-9_-]+):\s*$/.exec(line);
    if (m) {
      current = m[1];
      jobs.set(current, '');
    } else if (/^\S/.test(line)) {
      break;
    } else if (current) {
      jobs.set(current, jobs.get(current) + line + '\n');
    }
  }
  return jobs;
}

/** A job-level (four-space) scalar key. */
function key(block, name) {
  const m = new RegExp(`^ {4}${name}: (.*)$`, 'm').exec(block);
  return m ? m[1].trim() : undefined;
}

const WIRED = {
  backend: {
    gated: ['unit', 'race', 'lint'],
    names: ['Build, vet, and unit tests', 'Race detector', 'Lint (golangci-lint)'],
  },
  frontend: {
    gated: ['frontend', 'knip', 'knip-production'],
    names: ['Lint, test, and build'],
  },
};

for (const [wf, spec] of Object.entries(WIRED)) {
  test(`${wf}.yml: plan gates every test job and record needs every gated job`, () => {
    const text = fs.readFileSync(path.join(WF_DIR, `${wf}.yml`), 'utf8');
    const jobs = jobsOf(text);

    const planJob = jobs.get('plan');
    assert.ok(planJob, 'no plan job');
    assert.equal(key(planJob, 'if'), PLAN_IF);
    assert.equal(key(planJob, 'needs'), undefined);
    assert.match(planJob, /statuses: read/);
    assert.match(planJob, new RegExp(`plan --contexts tested-tree/${wf} --lockfiles ${LOCKFILES.join(',')}\\s*$`, 'm'));

    const gated = [...jobs.keys()].filter((j) => j !== 'plan' && j !== 'record');
    assert.deepEqual(gated.sort(), [...spec.gated].sort(), 'gated job list');
    for (const j of gated) {
      const block = jobs.get(j);
      assert.equal(key(block, 'needs'), 'plan', `${j} needs`);
      assert.equal(key(block, 'if'), GUARD, `${j} if`);
    }

    // A gated job that may fail without failing (continue-on-error, at job or
    // step level) reports success to record, so a red run would vouch.
    for (const j of gated) {
      assert.ok(!/continue-on-error/.test(jobs.get(j)), `${j} carries continue-on-error`);
    }

    const rec = jobs.get('record');
    assert.ok(rec, 'no record job');
    assert.equal(key(rec, 'needs'), `[${spec.gated.join(', ')}]`);
    // Exact, so an `|| true` or a dropped clause cannot pass.
    assert.equal(
      key(rec, 'if'),
      "${{ !cancelled() && github.event_name == 'pull_request' && " +
        'github.event.pull_request.head.repo.full_name == github.repository && ' +
        spec.gated.map((j) => `needs.${j}.result == 'success'`).join(' && ') +
        ' }}',
    );
    // record's own write step may be non-fatal; nothing else in it.
    assert.equal((rec.match(/continue-on-error/g) || []).length, 1, 'record continue-on-error count');
    assert.match(rec, /^ {6}- name: Record the tested tree\n {8}continue-on-error: true$/m);
    // The status must land on the PR head, which is where plan looks.
    assert.match(rec, /^ {10}PR_HEAD_SHA: \$\{\{ github\.event\.pull_request\.head\.sha \}\}$/m);
    assert.match(rec, /statuses: write/);
    assert.match(rec, new RegExp(`record --context tested-tree/${wf}\\s*$`, 'm'));

    // The required status checks keep their names (branch protection).
    for (const n of spec.names) {
      assert.ok(text.includes(`    name: ${n}\n`), `required check name "${n}" missing`);
    }
  });
}

// Every workflow in the directory must carry the PR-only cancel shape, so a new
// workflow (or one missed by a sweep) cannot hide. The only exemptions are
// workflows that never run on a PR and must never be cancelled at all.
const EXEMPT = {
  // Release: tag push and dispatch only; §7.1 says release and publish
  // workflows always run. It has no concurrency block, and must not get one
  // that cancels.
  'docker-publish': 'release workflow, no PR trigger',
};
const ALL_WORKFLOWS = fs
  .readdirSync(WF_DIR)
  .filter((f) => /\.ya?ml$/.test(f))
  .map((f) => f.replace(/\.ya?ml$/, ''))
  .sort();

test('the concurrency list is derived from the directory and every exemption exists', () => {
  assert.ok(ALL_WORKFLOWS.length >= 8, `only ${ALL_WORKFLOWS.length} workflows found in ${WF_DIR}`);
  for (const wf of Object.keys(EXEMPT)) {
    assert.ok(ALL_WORKFLOWS.includes(wf), `exempt workflow ${wf} no longer exists`);
    const text = fs.readFileSync(path.join(WF_DIR, `${wf}.yml`), 'utf8');
    assert.ok(!/cancel-in-progress/.test(text), `${wf} must never cancel`);
    assert.ok(!/^\s*pull_request/m.test(text), `${wf} gained a PR trigger: give it the PR-only shape`);
  }
});

for (const wf of ALL_WORKFLOWS.filter((w) => !(w in EXEMPT))) {
  test(`${wf}.yml: cancels only superseded PR runs, never a main push`, () => {
    const text = fs.readFileSync(path.join(WF_DIR, `${wf}.yml`), 'utf8');
    assert.match(text, /^ {2}cancel-in-progress: \$\{\{ github\.event_name == 'pull_request' \}\}$/m);
    const group = /^ {2}group: (.*)$/m.exec(text)?.[1] || '';
    assert.ok(group.startsWith(`${wf}-`), group);
    assert.ok(group.includes("format('pr-{0}', github.event.pull_request.number)"), group);
    assert.ok(group.endsWith('|| github.run_id }}'), group);
    assert.ok(!group.includes('github.ref'), group);
  });
}

// ---- release gate (docker-publish.yml verify-checks) ---------------------------
// A tag on main publishes only when every check run on the commit is green.
// After agent-os-l5yo a skipped test job is normal on main, so the gate
// accepts a skipped GATED job only beside a successful plan job in the same
// workflow run (check suite).

const publishText = () => fs.readFileSync(path.join(WF_DIR, 'docker-publish.yml'), 'utf8');

/** The gate's inline github-script body, de-indented. */
function gateScript(text) {
  const lines = text.split('\n');
  const start = lines.findIndex((l) => /^ {10}script: \|\s*$/.test(l));
  assert.ok(start >= 0, 'no script: | block');
  const body = [];
  for (const l of lines.slice(start + 1)) {
    if (l.trim() !== '' && !l.startsWith(' '.repeat(12))) break;
    body.push(l.slice(12));
  }
  return body.join('\n');
}

test('docker-publish GATED lists exactly the jobs plan gates, and PLAN is their plan job', () => {
  const text = publishText();
  const m = /^ +const GATED = new Set\(\[(.*)\]\)$/m.exec(text);
  assert.ok(m, 'no GATED set');
  const listed = [...m[1].matchAll(/'([^']+)'/g)].map((x) => x[1]).sort();
  const expected = [];
  for (const [wf, spec] of Object.entries(WIRED)) {
    const jobs = jobsOf(fs.readFileSync(path.join(WF_DIR, `${wf}.yml`), 'utf8'));
    for (const j of spec.gated) expected.push(key(jobs.get(j), 'name'));
    assert.equal(/^ +const PLAN = '(.*)'$/m.exec(text)?.[1], key(jobs.get('plan'), 'name'));
  }
  assert.deepEqual(listed, expected.sort());
});

async function runGate(checkRuns) {
  const failed = [];
  const core = { info() {}, setFailed: (m) => failed.push(m) };
  const github = {
    rest: { checks: { listForRef: 'listForRef' } },
    paginate: async () => checkRuns,
  };
  const context = { eventName: 'push', repo: { owner: 'o', repo: 'r' }, sha: SHA, ref: 'refs/tags/v1.0.0' };
  const AsyncFunction = Object.getPrototypeOf(async () => {}).constructor;
  await new AsyncFunction('github', 'context', 'core', gateScript(publishText()))(github, context, core);
  return failed;
}

const run = (name, conclusion, suite) => ({ name, status: 'completed', conclusion, check_suite: { id: suite } });

test('release gate: skipped tests beside a successful plan in the same run publish', async () => {
  const failed = await runGate([
    run('Main re-run plan', 'success', 1),
    run('Build, vet, and unit tests', 'skipped', 1),
    run('Race detector', 'skipped', 1),
    run('Record tested tree', 'skipped', 1),
    run('Docs structure and coverage gates', 'success', 2),
  ]);
  assert.deepEqual(failed, []);
});

test('release gate: a skipped gated job without that run\'s plan success is refused', async () => {
  const cases = {
    'no plan at all': [run('Race detector', 'skipped', 1)],
    'plan in another run': [run('Main re-run plan', 'success', 2), run('Race detector', 'skipped', 1)],
    'plan skipped': [run('Main re-run plan', 'skipped', 1), run('Race detector', 'skipped', 1)],
    'plan failed': [run('Main re-run plan', 'failure', 1), run('Race detector', 'skipped', 1)],
    'no suite ids': [
      { name: 'Main re-run plan', status: 'completed', conclusion: 'success' },
      { name: 'Race detector', status: 'completed', conclusion: 'skipped' },
    ],
  };
  for (const [label, runs] of Object.entries(cases)) {
    const failed = await runGate(runs);
    assert.equal(failed.length, 1, label);
    // A failed plan is already refused as a failing check; the rest by the skip rule.
    assert.match(failed[0], label === 'plan failed' ? /Main re-run plan: failure/ : /Race detector: skipped/, label);
  }
});

test('release gate: a skipped job that plan does not gate still passes as before', async () => {
  assert.deepEqual(await runGate([run('Record tested tree', 'skipped', 1), run('X', 'success', 2)]), []);
});
