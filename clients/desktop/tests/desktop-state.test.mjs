import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

// Use the real session and a controllable Wails bridge. Neither a native
// window nor a network connection is needed.
globalThis.document = { addEventListener() {}, documentElement: { dataset: {}, classList: { add() {} } } };
let respond;
const events = new Map();
globalThis.window = {
  attachErrorLog() {},
  Call: { ByName: (_, method) => respond(method) },
  Events: { On: (name, fn) => events.set(name, fn) },
};
const source = (await readFile(new URL('../frontend/ui.js', import.meta.url), 'utf8'))
  .replace("import { Call, Clipboard, Events } from '/wails/runtime.js';", 'const {Call, Clipboard, Events} = window;')
  .replace("'./motion.js'", JSON.stringify(new URL('../../../web/motion.js', import.meta.url).href))
  .replace("export { NoticeQueue } from './notices.js';", '');
const { createSession } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));

test('a late desktop state response does not overwrite newer push events', async () => {
  const reads = [];
  const session = createSession(() => {});
  respond = () => new Promise(resolve => reads.push({ resolve }));
  const refresh = session.refreshDesktop();
  const pending = reads.shift();
  // Newer pushes arrive while get_desktop_state is still in flight.
  events.get('core:push')({ data: { event: 'update_state', data: { state: 'available', version: '0.5.3' } } });
  events.get('core:push')({ data: { event: 'background_state', data: { enabled: true, status: 'running' } } });
  events.get('core:push')({ data: { event: 'core_error', data: { message: 'newer error' } } });
  pending.resolve({
    update: { state: 'idle', version: '0.5.2' },
    background: { enabled: false, status: 'stopped' },
    coreError: '',
  });
  await refresh;
  assert.deepEqual(session.update, { state: 'available', version: '0.5.3' });
  assert.deepEqual(session.desktop.background, { enabled: true, status: 'running' });
  assert.equal(session.coreError, 'newer error');
});

test('tray preference and expiry win over a delayed desktop read', async () => {
  const session = createSession(() => {});
  const seen = [];
  session.onTrayMood = state => seen.push(state.serial);
  let finish;
  respond = () => new Promise(resolve => { finish = resolve; });
  const pending = session.refreshDesktop();
  const push = data => events.get('ui:tray-mood')({ data });
  push({ serial: 2, enabled: true, image: 'gauge-14' });
  push({ serial: 3, enabled: false });
  finish({ trayMood: { serial: 1, enabled: true, image: 'gauge-82' } });
  await pending;
  push({ serial: 2, enabled: true, image: 'gauge-14' });
  assert.deepEqual(seen, [2, 3]);
  assert.deepEqual(session.trayMood, { serial: 3, enabled: false });
});
