import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

const source = readFileSync(new URL('../frontend/settings.js', import.meta.url), 'utf8');
const shared = readFileSync(new URL('../frontend/ui.js', import.meta.url), 'utf8');
const leaveNote = new Function(shared.match(/const leaveNote = [\s\S]*?;\n/)[0] + 'return leaveNote;')();

// The page builds itself on import, so take only these functions out of it.
function page(restoreRestartsDesktop, answer) {
  const from = source.indexOf('async function restartNote()');
  const to = source.indexOf('// ---------- general page');
  const logout = source.indexOf('async function doLogout()');
  const logoutEnd = source.indexOf('function renderGeneral(');
  assert.ok(from > 0 && to > from && logout > to && logoutEnd > logout);
  const asked = [];
  const calls = [];
  const call = async (method, params) => {
    calls.push([method, params?.homes, params?.expectedVersion]);
    return { path: '/new' };
  };
  // The page still shows ChatGPT as closed, but it was started since.
  const session = {
    epoch: 1,
    snap: { version: 'v1', homesVersion: 'h1', activeAccount: { source: 'cloud' } },
    view: { restoreRestartsDesktop: false },
    started: restoreRestartsDesktop,
    async refresh() { session.view = { restoreRestartsDesktop: session.started }; },
  };
  const key = s => s?.homesVersion;
  const fns = new Function('session', 'confirmDialog', 'op', 'call', 'notices', 'S', 'render', 'identityKey', 'confirmationKey', 'leaveNote',
    source.slice(from, to) + source.slice(logout, logoutEnd) + '; return { changeHomes, addHome, doRestore, doLogout };')(
    session, async (d) => { asked.push(d.body); return typeof answer === 'function' ? answer(session, asked.length) : answer; }, (_, run) => run(), call, { error() {}, info() {} }, {}, () => {}, key, key, leaveNote);
  return { ...fns, session, asked, calls,
    changes: () => calls.filter(([m]) => m === 'set_codex_homes_if_match').map(([, homes, version]) => [homes, version]) };
}

const changes = {
  add: [(p) => p.addHome(p.session.snap, ['/a', '/b']), ['/a', '/b', '/new']],
  primary: [(p) => p.changeHomes(p.session.snap, ['/b', '/a'], '设为主目录', '/b'), ['/b', '/a']],
  remove: [(p) => p.changeHomes(p.session.snap, ['/a'], '移除目录', '/b'), ['/a']],
};
for (const [name, [run, homes]] of Object.entries(changes)) {
  test(`changing the directories warns about running tasks first · ${name}`, async () => {
    const settle = () => new Promise(resolve => setImmediate(resolve));
    const refused = page(true, false);
    await run(refused);
    await settle();
    assert.equal(refused.asked.length, 1);
    assert.match(refused.asked[0], /会重启 ChatGPT，运行中的任务会中断/);
    assert.deepEqual(refused.changes(), []);

    const agreed = page(true, true);
    await run(agreed);
    await settle();
    assert.deepEqual(agreed.changes(), [[homes, 'h1']]);

    const harmless = page(false, true);
    await run(harmless);
    await settle();
    assert.equal(harmless.asked.length, 1);
    assert.doesNotMatch(harmless.asked[0], /中断/);
    assert.deepEqual(harmless.changes(), [[homes, 'h1']]);
  });
}

test('restoring the original login says it as well', async () => {
  const refused = page(true, false);
  await refused.doRestore();
  assert.match(refused.asked[0], /运行中的任务会中断/);
  assert.deepEqual(refused.calls, []);
  const harmless = page(false, true);
  await harmless.doRestore();
  assert.doesNotMatch(harmless.asked[0], /中断/);
  assert.deepEqual(harmless.calls.map(([m]) => m), ['restore_personal']);
});

test('leaving a rented account says that it becomes free', async () => {
  for (const run of [(p) => p.doRestore(), (p) => p.doLogout()]) {
    const rented = page(false, false);
    rented.session.refresh = async () => {};
    rented.session.view = { hasActiveRental: true };
    await run(rented);
    assert.match(rented.asked[0], /会空出来/);
  }
  assert.equal(leaveNote({ hasActiveShare: true }), '');
  assert.match(leaveNote({ hasActiveLease: true, hasActiveRental: true }), /先归还/);
});

const whileOpen = {
  remove: [(p) => p.changeHomes(p.session.snap, ['/a'], '移除目录', '/b'), 'set_codex_homes_if_match'],
  restore: [(p) => p.doRestore(), 'restore_personal'],
  logout: [(p) => p.doLogout(), 'logout_if_match'],
};
for (const [name, [run, method]] of Object.entries(whileOpen)) {
  test(`ChatGPT started while the question is open is asked about again · ${name}`, async () => {
    const start = (second) => (session, n) => { session.started = true; return n === 1 || second; };
    const refused = page(false, start(false));
    await run(refused);
    assert.equal(refused.asked.length, 2);
    assert.doesNotMatch(refused.asked[0], /中断/);
    assert.match(refused.asked[1], /会重启 ChatGPT，运行中的任务会中断/);
    assert.deepEqual(refused.calls, []);

    const agreed = page(false, start(true));
    await run(agreed);
    assert.equal(agreed.asked.length, 2);
    assert.deepEqual(agreed.calls.map(([m]) => m), [method]);

    // The account or the directories changed as well: nothing is carried over.
    const changed = page(false, (session) => {
      session.refresh = async () => { session.snap = { ...session.snap, homesVersion: 'h2' }; };
      return true;
    });
    await run(changed);
    assert.equal(changed.asked.length, 1);
    assert.deepEqual(changed.calls, []);
  });
}

test('a directory change promises to go on hosting only while hosting', async () => {
  const hosting = page(false, false);
  await hosting.changeHomes(hosting.session.snap, ['/a'], '移除目录', '/b');
  assert.match(hosting.asked[0], /继续托管当前账号/);
  const stopped = page(false, false);
  stopped.session.snap.activeAccount = { source: 'none' };
  await stopped.changeHomes(stopped.session.snap, ['/a'], '移除目录', '/b');
  assert.doesNotMatch(stopped.asked[0], /继续托管/);
});
