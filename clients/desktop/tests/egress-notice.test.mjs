import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

// Use the real session and a controllable Wails bridge. Neither a native
// window nor a network connection is needed.
globalThis.document = { documentElement: { dataset: {}, classList: { add() {} } } };
let respond;
const events = new Map();
globalThis.window = {
  attachErrorLog() {},
  Call: { ByName: (_, method) => respond(method) },
  Events: { On: (name, fn) => events.set(name, fn) },
};
const source = (await readFile(new URL('../frontend/ui.js', import.meta.url), 'utf8'))
  .replace("import { Call, Clipboard, Events } from '/wails/runtime.js';", 'const {Call, Clipboard, Events} = window;')
  .replace("export { NoticeQueue } from './notices.js';", '');
const { createSession } = await import('data:text/javascript;base64,' + Buffer.from(source).toString('base64'));
const settle = () => new Promise(resolve => setImmediate(resolve));
let revision = 0;
const snap = enrolled => ({ hostRevision: ++revision, enrolled, view: {}, connectionState: 'disconnected' });
const push = enrolled => events.get('core:push')({ data: { event: 'snapshot', data: snap(enrolled) } });

function fixture(ack = () => ({})) {
  const reads = [];
  const shown = [];
  const session = createSession(() => shown.push(session.egressNotice));
  respond = method => {
    if (method === 'get_snapshot') return snap(true);
    if (method === 'get_desktop_state') return new Promise((resolve, reject) => reads.push({ resolve, reject }));
    if (method === 'ack_egress_notice') return ack();
    throw new Error(method);
  };
  return { session, reads, shown };
}

test('the first signed-in snapshot rechecks a pending notice before displaying it', async () => {
  for (const alreadySignedIn of [false, true]) {
    const { session, reads, shown } = fixture();
    const boot = session.refreshDesktop();
    reads.shift().resolve({ egressNotice: true });
    await boot;
    await session.refresh();
    assert.ok(!shown.includes(true), 'pre-login desktop state flashed');
    assert.equal(reads.length, 1);
    reads.shift().resolve({ egressNotice: alreadySignedIn });
    await settle();
    assert.equal(session.egressNotice, alreadySignedIn);
    push(true);
    assert.equal(reads.length, 0, 'ordinary refreshes should not recheck');
  }
});

test('a desktop response from before the first login push cannot restore the notice', async () => {
  const { session, reads, shown } = fixture();
  const boot = session.refreshDesktop();
  const stale = reads.shift();
  push(true);
  assert.equal(reads.length, 1);
  reads.shift().resolve({ egressNotice: false });
  await settle();
  stale.resolve({ egressNotice: true });
  await boot;
  assert.ok(!shown.includes(true));
  assert.equal(session.egressNotice, false);
});

test('a background-only update cannot be mistaken for the full desktop state', async () => {
  const { session, reads, shown } = fixture();
  const boot = session.refreshDesktop();
  const stale = reads.shift();
  session.takeBackground({ enabled: true });
  push(true);
  stale.resolve({ egressNotice: true });
  await boot;
  assert.ok(!shown.includes(true));
  assert.equal(reads.length, 1);
  reads.shift().resolve({ background: { enabled: true } });
  await settle();
  assert.equal(session.egressNotice, false);
});

test('a failed recheck retains the disclosure and a late response cannot undo dismissal', async () => {
  const { session, reads } = fixture();
  const boot = session.refreshDesktop();
  reads.shift().resolve({ egressNotice: true });
  await boot;
  push(true);
  reads.shift().reject(new Error('unavailable'));
  await settle();
  assert.equal(session.egressNotice, true);
  const pending = session.refreshDesktop();
  await session.egressRead(false);
  reads.shift().resolve({ egressNotice: true });
  await pending;
  assert.equal(session.egressNotice, false);
});

test('desktop refresh waits for a pending notice acknowledgement', async () => {
  let finish;
  const { session, reads, shown } = fixture(() => new Promise(resolve => { finish = resolve; }));
  push(true);
  reads.shift().resolve({ egressNotice: true });
  await settle();
  assert.equal(session.egressNotice, true);
  shown.length = 0;
  const ack = session.egressRead(false);
  const refresh = session.refreshDesktop();
  await settle();
  assert.equal(reads.length, 0, 'the notice file is not written yet');
  finish({});
  await ack;
  await settle();
  reads.shift().resolve({ egressNotice: false });
  await refresh;
  assert.ok(!shown.includes(true));
});

test('a late desktop state response does not overwrite newer push events', async () => {
  const { session, reads } = fixture();
  const refresh = session.refreshDesktop();
  const pending = reads.shift();
  // Newer pushes arrive while get_desktop_state is still in flight.
  events.get('core:push')({ data: { event: 'update_state', data: { state: 'available', version: '0.5.3' } } });
  events.get('core:push')({ data: { event: 'background_state', data: { enabled: true, status: 'running' } } });
  events.get('core:push')({ data: { event: 'core_error', data: { message: 'newer error' } } });
  pending.resolve({
    egressNotice: false,
    update: { state: 'idle', version: '0.5.2' },
    background: { enabled: false, status: 'stopped' },
    coreError: '',
  });
  await refresh;
  assert.deepEqual(session.update, { state: 'available', version: '0.5.3' });
  assert.deepEqual(session.desktop.background, { enabled: true, status: 'running' });
  assert.equal(session.coreError, 'newer error');
});
