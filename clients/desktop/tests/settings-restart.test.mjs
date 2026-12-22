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
    calls.push([method, params?.homes]);
    return { path: '/new' };
  };
  // The page still shows ChatGPT as closed, but it was started since.
  const session = {
    view: { restoreRestartsDesktop: false },
    async refresh() { session.view = { restoreRestartsDesktop }; },
  };
  const fns = new Function('session', 'confirmDialog', 'op', 'call', 'notices',
    source.slice(from, to) + '; return { setPrimaryHome, removeHome, addHome, doRestore };')(
    session, async (d) => { asked.push(d.body); return answer; }, (_, run) => run(), call, {});
  return { ...fns, asked, calls, changes: () => calls.filter(([m]) => m === 'update_codex_homes').map(([, homes]) => homes) };
}

const changes = {
  add: [(p) => p.addHome(['/a', '/b']), ['/a', '/b', '/new']],
  primary: [(p) => p.setPrimaryHome({ path: '/b' }, ['/a', '/b']), ['/b', '/a']],
  remove: [(p) => p.removeHome({ path: '/b' }, ['/a', '/b']), ['/a']],
};
for (const [name, [run, homes]] of Object.entries(changes)) {
  test(`changing the directories warns about running tasks first · ${name}`, async () => {
    const refused = page(true, false);
    await run(refused);
    assert.equal(refused.asked.length, 1);
    assert.match(refused.asked[0], /会重启 ChatGPT，运行中的任务会中断/);
    assert.deepEqual(refused.changes(), []);

    const agreed = page(true, true);
    await run(agreed);
    assert.deepEqual(agreed.changes(), [homes]);

    const harmless = page(false, true);
    await run(harmless);
    assert.doesNotMatch(harmless.asked.join(), /中断/);
    assert.equal(harmless.asked.length, name === 'remove' ? 1 : 0);
    assert.deepEqual(harmless.changes(), [homes]);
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
