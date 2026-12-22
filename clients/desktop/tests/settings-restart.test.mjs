import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

const source = readFileSync(new URL('../frontend/settings.js', import.meta.url), 'utf8');

// The page builds itself on import, so take only these functions out of it.
function page(restoreRestartsDesktop, answer) {
  const from = source.indexOf('async function restartNote()');
  const to = source.indexOf('// ---------- general page');
  assert.ok(from > 0 && to > from);
  const asked = [];
  const calls = [];
  const call = async (method, params) => {
    calls.push([method, params?.homes, params?.expectedVersion]);
    return { path: '/new' };
  };
  // The page still shows ChatGPT as closed, but it was started since.
  const session = {
    epoch: 1,
    snap: { homesVersion: 'h1' },
    view: { restoreRestartsDesktop: false },
    async refresh() { session.view = { restoreRestartsDesktop }; },
  };
  const key = s => s?.homesVersion;
  const fns = new Function('session', 'confirmDialog', 'op', 'call', 'notices', 'S', 'render', 'identityKey', 'confirmationKey',
    source.slice(from, to) + '; return { changeHomes, addHome, doRestore };')(
    session, async (d) => { asked.push(d.body); return answer; }, (_, run) => run(), call, { error() {}, info() {} }, {}, () => {}, key, key);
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
