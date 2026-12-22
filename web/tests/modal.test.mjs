import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createModalController } from '../modal.js';
import { APIError } from '../api.js';

function setup() {
  const doc = { createElement: () => new Element() };
  class Element extends EventTarget {
    ownerDocument = doc;
    dataset = {};
    classList = { add() {} };
    attrs = {};
    isConnected = true;
    tabIndex = 0;
    disabled = false;
    setAttribute(k, v) { this.attrs[k] = v; }
    replaceChildren() { this.innerHTML = ''; }
    focus() { doc.activeElement = this; }
    closest() { return null; }
    matches() { return this.disabled; }
    getClientRects() { return [{}]; }
  }
  const els = Object.fromEntries(['dialog', 'body', 'title', 'foot', 'confirm', 'close', 'cancel', 'live', 'field', 'preset']
    .map(key => [key, new Element()]));
  const { dialog, close, field, preset, cancel, confirm } = els;
  preset.disabled = true;
  dialog.querySelectorAll = () => [close, field, preset, cancel, confirm];
  dialog.querySelector = () => null;
  dialog.insertBefore = el => { els.check = el; };
  dialog.showModal = () => { dialog.open = true; };
  dialog.close = () => { dialog.open = false; };
  const controller = createModalController(els);
  const open = options => controller.open({ title: '确认', bodyHTML: 'draft', footHTML: 'actions', ...options });
  function send(el, name, props = {}) {
    return el.dispatchEvent(Object.assign(new Event(name, { cancelable: true }), props));
  }
  return { controller, open, doc, send, ...els };
}

test('only current tasks may mutate or close a replaced dialog', () => {
  const { controller: c, open, dialog, title, live } = setup();
  const one = open();
  assert.equal(dialog.attrs['aria-modal'], 'true');
  assert.equal(dialog.attrs['aria-labelledby'], title.id);
  const two = c.nextTask();
  assert.ok(one.signal.aborted && two.taskToken > one.taskToken);
  assert.equal(c.update(one, () => assert.fail()), false);
  const three = open({ title: '其他表单' });
  assert.ok(two.signal.aborted && three.instanceId > one.instanceId);
  assert.equal(c.close(two), false);
  assert.equal(c.announce('迟到', two), false);
  assert.equal(live.textContent, '');
  assert.equal(title.textContent, '其他表单');
});

test('submission synchronously snapshots input and blocks all exits and duplicate writes', async () => {
  const { open, controller: c, dialog, send, close, cancel, confirm, field, live, preset, body } = setup();
  open();
  const gate = Promise.withResolvers();
  const payload = { account: { id: 'a' } };
  const done = c.runPending(async data => { await gate.promise; return data; }, { payload });
  payload.account.id = 'b';
  assert.ok(c.pending && [close, cancel, confirm, field].every(el => el.disabled));
  assert.match(live.textContent, /正在处理/);
  assert.equal(live.attrs['aria-live'], 'polite');
  assert.equal(send(dialog, 'cancel'), false);
  assert.equal(send(dialog, 'submit'), false);
  send(close, 'click');
  send(cancel, 'click');
  send(dialog, 'click');
  send(dialog, 'keydown', { key: 'Escape' });
  assert.equal(c.close(), false);
  assert.equal(open(), null);
  await c.runPending(() => assert.fail());
  assert.ok(dialog.open && body.inert);
  gate.resolve();
  assert.deepEqual(await done, { ok: true, result: { account: { id: 'a' } } });
  assert.ok(!dialog.open && !field.disabled && preset.disabled && !body.inert);
});

test('a definite rejection preserves input and unlocks', async () => {
  const { open, controller: c, body, live, field } = setup();
  open();
  const result = await c.runPending(() => { throw new APIError('状态冲突', 409); });
  assert.equal(result.uncertain, false);
  assert.equal(body.innerHTML, 'draft');
  assert.equal(live.textContent, '状态冲突');
  assert.ok(!field.disabled && !c.pending);
});

test('timeout blocks retry until an adopted read proves no change, confirmed commit closes', async () => {
  const { open, controller: c, dialog, check, live } = setup();
  open();
  const fail = () => { throw new APIError('timeout', 0); };
  await c.runPending(fail, { verify: async () => ({ adopted: false, committed: false }) });
  assert.match(live.textContent, /结果待核对/);
  assert.ok(!check.hidden && !c.close());
  assert.equal(await c.reconcile(), false);
  assert.equal(await c.reconcile(async () => ({ adopted: true })), false);
  assert.equal(await c.runPending(() => assert.fail()), undefined);
  assert.ok(await c.reconcile(async () => ({ adopted: true, committed: false })));
  assert.ok(dialog.open && !c.pending);
  await c.runPending(fail);
  assert.ok(await c.reconcile(async () => ({ adopted: true, committed: true })));
  assert.equal(dialog.open, false);
});

test('force close invalidates late errors and successes without unlocking a new write', async () => {
  for (const error of [true, false]) {
    const { open, controller: c, dialog, confirm, live } = setup();
    open();
    const a = Promise.withResolvers(), b = Promise.withResolvers();
    const first = c.runPending(() => a.promise);
    c.forceClose();
    open();
    const second = c.runPending(() => b.promise);
    if (error) a.reject(new Error('stale')); else a.resolve();
    await first;
    assert.ok(dialog.open && confirm.disabled && c.pending);
    assert.doesNotMatch(live.textContent, /stale/);
    b.resolve();
    await second;
  }
});

test('Tab cycles in both directions and Escape restores the replacement trigger', () => {
  const { open, send, dialog, close, confirm, field, doc } = setup();
  let row = close;
  open({ trigger: () => row, initialFocus: field });
  assert.equal(doc.activeElement, field);
  confirm.focus();
  send(dialog, 'keydown', { key: 'Tab' });
  assert.equal(doc.activeElement, close);
  send(dialog, 'keydown', { key: 'Tab', shiftKey: true });
  assert.equal(doc.activeElement, confirm);
  row = field;
  send(dialog, 'keydown', { key: 'Escape' });
  assert.equal(doc.activeElement, field);
});

test('without a resource verifier the only timeout exit is an explicit full reload', async () => {
  const { open, controller: c, doc, check, send } = setup();
  let reloads = 0;
  doc.defaultView = { location: { reload() { reloads++; } } };
  open();
  await c.runPending(() => { throw new TypeError('network'); });
  assert.ok(!check.hidden && !c.close());
  assert.match(check.textContent, /重新加载.*清除草稿/);
  send(check, 'click');
  assert.equal(reloads, 1);
  assert.equal(c.pending, true);
});
