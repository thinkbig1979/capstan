#!/usr/bin/env node
// Lets main's post-merge CI skip a tree a pull request already tested green
// (agent-os-l5yo, ported from spec-tacular scripts/ci-tested-tree.mjs,
// capacity-rules §7.1).
//
// A pull_request run tests the merge ref: the PR head merged into the base as
// of the event. When the squash commit that lands on main has the SAME TREE,
// the push run re-tests identical content. The invariant is tree equality, not
// "same base": if main moved after the PR's CI, the trees differ and the push
// run still runs.
//
//   record --context <name>
//       PR side, run by a `record` job that needs every test job (so the
//       statuses:write token never reaches them) and runs only when all of
//       them succeeded. Writes a commit status on the PR head SHA: context
//       <name>, state success, description = the tree of GITHUB_SHA (the
//       test-merge commit, not the PR head). Never fails the job.
//   plan --contexts <a,b,...> [--lockfiles <p,q,...>]
//       main side. Writes skip=true to GITHUB_OUTPUT only when the event is a
//       push to the default branch, the commit touches none of the lockfiles,
//       and some PR the commit came from has EVERY named context green with
//       exactly the pushed commit's tree as its description.
//
// FAIL-OPEN: anything unexpected (API error, missing env, no PR, a missing or
// failed context, a description that is not a 40-hex tree SHA, another event
// or branch) means skip=false and main runs as it always did. record writes
// nothing it cannot vouch for.
//
// Env: GITHUB_TOKEN, GITHUB_REPOSITORY, GITHUB_SHA, GITHUB_OUTPUT (plan),
// GITHUB_EVENT_NAME, GITHUB_REF and DEFAULT_BRANCH (plan), PR_HEAD_SHA
// (record), GITHUB_API_URL (default https://api.github.com).
//
// Node builtins and global fetch only: it runs before anything is installed.
// Tests: node --test scripts/ci-tested-tree.test.mjs

import fs from 'node:fs';
import { pathToFileURL } from 'node:url';

/** A git tree (or commit) object id. */
export const SHA1 = /^[0-9a-f]{40}$/;

/**
 * The newest status per context, from the statuses of one commit. The API
 * lists newest first; ids are sorted anyway, so the order is not trusted.
 */
export function newestByContext(statuses) {
  const byContext = new Map();
  const sorted = [...(Array.isArray(statuses) ? statuses : [])].sort(
    (a, b) => (Number(b?.id) || 0) - (Number(a?.id) || 0),
  );
  for (const s of sorted) {
    if (s && typeof s.context === 'string' && !byContext.has(s.context)) {
      byContext.set(s.context, s);
    }
  }
  return byContext;
}

/**
 * Pure decision. `tree` is the tree of the pushed commit; `statusesByPr` is
 * [{ pr, statuses }] for each PR the commit belongs to. Skip only when some PR
 * has every required context green for exactly this tree.
 */
export function decide(tree, statusesByPr, contexts) {
  if (typeof tree !== 'string' || !SHA1.test(tree)) {
    return { skip: false, reason: 'the pushed commit has no readable tree' };
  }
  if (!Array.isArray(contexts) || contexts.length === 0) {
    return { skip: false, reason: 'no contexts to check' };
  }
  if (!Array.isArray(statusesByPr) || statusesByPr.length === 0) {
    return { skip: false, reason: 'no pull request found for this commit' };
  }
  const why = [];
  for (const entry of statusesByPr) {
    const newest = newestByContext(entry?.statuses);
    const problems = [];
    for (const context of contexts) {
      const s = newest.get(context);
      if (!s) problems.push(`${context}: no status`);
      else if (s.state !== 'success') problems.push(`${context}: ${s.state}`);
      else if (typeof s.description !== 'string' || !SHA1.test(s.description)) {
        problems.push(`${context}: description is not a tree SHA`);
      } else if (s.description !== tree) {
        problems.push(`${context}: tested ${s.description.slice(0, 12)}`);
      }
    }
    if (problems.length === 0) {
      return {
        skip: true,
        reason: `PR #${entry.pr} tested tree ${tree.slice(0, 12)} green (${contexts.join(', ')})`,
      };
    }
    why.push(`PR #${entry?.pr}: ${problems.join('; ')}`);
  }
  return {
    skip: false,
    reason: `no PR tested tree ${tree.slice(0, 12)} green: ${why.join(' | ')}`,
  };
}

/**
 * Whether this run is a push to the default branch, the only event §7.1 lets
 * skip. Schedules, dispatches and other branches always run.
 */
export function isDefaultBranchPush(env) {
  const branch = env.DEFAULT_BRANCH;
  return (
    env.GITHUB_EVENT_NAME === 'push' &&
    typeof branch === 'string' &&
    branch !== '' &&
    env.GITHUB_REF === `refs/heads/${branch}`
  );
}

/**
 * Whether a commit (GET /commits/{sha}) touches any of the lockfiles. The
 * files list is capped at 300 entries by the API, so a list that long may be
 * truncated and counts as touching them.
 */
export function touchesLockfile(commit, lockfiles) {
  const files = commit?.files;
  if (!Array.isArray(files) || files.length >= 300) return true;
  const set = new Set(lockfiles);
  return files.some(
    (f) => set.has(f?.filename) || set.has(f?.previous_filename),
  );
}

/** A minimal GitHub REST client over an injectable fetch. */
export function makeApi({ token, repo, apiUrl, fetchImpl }) {
  const base = (apiUrl || 'https://api.github.com').replace(/\/$/, '');
  const call = async (method, path, body) => {
    const res = await fetchImpl(`${base}/repos/${repo}${path}`, {
      method,
      headers: {
        Accept: 'application/vnd.github+json',
        Authorization: `Bearer ${token}`,
        'X-GitHub-Api-Version': '2022-11-28',
        ...(body ? { 'Content-Type': 'application/json' } : {}),
      },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    if (!res.ok) {
      throw new Error(`${method} ${path} -> HTTP ${res.status}`);
    }
    return res.json();
  };
  return {
    get: (path) => call('GET', path),
    post: (path, body) => call('POST', path, body),
  };
}

function requireEnv(env, names) {
  const missing = names.filter((n) => !env[n]);
  if (missing.length > 0) {
    throw new Error(`missing env: ${missing.join(', ')}`);
  }
}

async function treeOf(api, sha) {
  if (!SHA1.test(sha || '')) throw new Error(`not a commit SHA: ${sha}`);
  const commit = await api.get(`/git/commits/${sha}`);
  const tree = commit?.tree?.sha;
  if (typeof tree !== 'string' || !SHA1.test(tree)) {
    throw new Error(`commit ${sha} has no readable tree`);
  }
  return tree;
}

/** main side. Never throws: any failure is skip=false. */
export async function plan(env, fetchImpl, contexts, lockfiles = []) {
  try {
    if (!isDefaultBranchPush(env)) {
      return {
        skip: false,
        reason: `${env.GITHUB_EVENT_NAME || 'unknown event'} on ${env.GITHUB_REF || 'unknown ref'} is not a push to the default branch`,
      };
    }
    requireEnv(env, ['GITHUB_TOKEN', 'GITHUB_REPOSITORY', 'GITHUB_SHA']);
    const api = makeApi({
      token: env.GITHUB_TOKEN,
      repo: env.GITHUB_REPOSITORY,
      apiUrl: env.GITHUB_API_URL,
      fetchImpl,
    });
    const tree = await treeOf(api, env.GITHUB_SHA);
    const commit = await api.get(`/commits/${env.GITHUB_SHA}`);
    if (touchesLockfile(commit, lockfiles)) {
      return {
        skip: false,
        reason: `the commit changes a lockfile (${lockfiles.join(', ')}) or its file list is unreadable`,
      };
    }
    const prs = await api.get(`/commits/${env.GITHUB_SHA}/pulls?per_page=100`);
    const statusesByPr = [];
    for (const pr of Array.isArray(prs) ? prs : []) {
      const head = pr?.head?.sha;
      if (!SHA1.test(head || '')) continue;
      const statuses = await api.get(`/commits/${head}/statuses?per_page=100`);
      statusesByPr.push({ pr: pr.number, statuses });
    }
    return decide(tree, statusesByPr, contexts);
  } catch (e) {
    return { skip: false, reason: `could not decide (${e.message})` };
  }
}

/** PR side. Never throws; returns { written, reason }. */
export async function record(env, fetchImpl, context) {
  try {
    requireEnv(env, [
      'GITHUB_TOKEN',
      'GITHUB_REPOSITORY',
      'GITHUB_SHA',
      'PR_HEAD_SHA',
    ]);
    if (!context) throw new Error('no --context');
    if (!SHA1.test(env.PR_HEAD_SHA)) {
      throw new Error(`PR_HEAD_SHA is not a commit SHA: ${env.PR_HEAD_SHA}`);
    }
    const api = makeApi({
      token: env.GITHUB_TOKEN,
      repo: env.GITHUB_REPOSITORY,
      apiUrl: env.GITHUB_API_URL,
      fetchImpl,
    });
    // treeOf throws unless the tree is a 40-hex SHA, so nothing else is ever
    // written as the description.
    const tree = await treeOf(api, env.GITHUB_SHA);
    await api.post(`/statuses/${env.PR_HEAD_SHA}`, {
      state: 'success',
      context,
      description: tree,
    });
    return { written: true, reason: `${context} = tree ${tree}` };
  } catch (e) {
    return { written: false, reason: `not recorded (${e.message})` };
  }
}

function flag(argv, name) {
  const i = argv.indexOf(name);
  return i >= 0 ? argv[i + 1] : undefined;
}

function list(value) {
  return (value || '')
    .split(',')
    .map((c) => c.trim())
    .filter(Boolean);
}

export async function main(argv, env, fetchImpl, log = console.log) {
  const [mode] = argv;
  if (mode === 'plan') {
    const { skip, reason } = await plan(
      env,
      fetchImpl,
      list(flag(argv, '--contexts')),
      list(flag(argv, '--lockfiles')),
    );
    log(
      skip
        ? `::notice::skipping the main re-run: ${reason}`
        : `ci-tested-tree: running: ${reason}`,
    );
    if (env.GITHUB_OUTPUT) {
      fs.appendFileSync(env.GITHUB_OUTPUT, `skip=${skip}\n`);
    }
    return 0;
  }
  if (mode === 'record') {
    const { written, reason } = await record(
      env,
      fetchImpl,
      flag(argv, '--context'),
    );
    log(
      written
        ? `ci-tested-tree: ${reason}`
        : `::warning::ci-tested-tree: ${reason}`,
    );
    return 0;
  }
  log(
    'usage: ci-tested-tree.mjs plan --contexts a,b [--lockfiles p,q] | record --context name',
  );
  return 2;
}

if (import.meta.url === pathToFileURL(process.argv[1] || '').href) {
  main(process.argv.slice(2), process.env, fetch).then(
    (code) => process.exit(code),
    (e) => {
      // plan must never block main, record must never fail a PR.
      console.log(`::warning::ci-tested-tree: ${e.message}`);
      process.exit(0);
    },
  );
}
