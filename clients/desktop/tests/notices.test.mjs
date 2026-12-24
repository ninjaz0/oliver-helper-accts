import assert from 'node:assert/strict';
import { test } from 'node:test';
import { NoticeQueue } from '../frontend/notices.js';

const failure = { id: 'last_error', priority: 2, tone: 'warn', text: '连接中断，请重试' };
const view = { notices: [failure] };

test('show only the user-facing failure selected by the Go view', () => {
  const q = new NoticeQueue(() => {});
  const raw = { lastError: 'Post "https://example.test": EOF' };
  assert.deepEqual(q.items({}, '', raw), []);
  assert.deepEqual(q.items(view, '', raw), [{ ...failure, dismissible: true }]);
  q.dismiss('last_error');
  assert.deepEqual(q.items(view, '', raw), []);
  const changed = { ...failure, text: '请求超时' };
  assert.equal(q.items({ notices: [changed] }, '')[0].text, changed.text);
  q.dismiss('last_error');
  q.items({ notices: [] }, '');
  assert.equal(q.items({ notices: [changed] }, '')[0].text, changed.text);
});

test('do not repeat lifecycle, core, or local errors', () => {
  const q = new NoticeQueue(() => {});
  assert.deepEqual(q.items(view, '', { exclude: new Set([failure.text]) }), []);
  assert.equal(q.items(view, failure.text).length, 1);
  q.error(failure.text);
  assert.equal(q.items(view, '').length, 1);
});

test('defer a refused quit until the window reopens, without hiding cleanup', () => {
  const queue = new NoticeQueue(() => {});
  const v = { lifecycle: { desktopPhase: 'waiting_install' }, notices: [{ id: 'desktop_transition', action: 'retry_desktop', priority: 1 }] };
  queue.error('ChatGPT 尚未退出，退出后将自动重试');
  const items = queue.items(v);
  assert.equal(items.length, 1);
  assert.ok(items[0].defer);
  queue.dismiss(items[0].id);
  assert.deepEqual(queue.items(v), []);
  queue.clearTransient();
  assert.equal(queue.items(v).length, 1);
  queue.dismiss(items[0].id);
  v.lifecycle.desktopPhase = 'waiting_cleanup';
  assert.equal(queue.items(v).length, 1);
});

test('a completed stepper expires once per source batch, even at clock zero', t => {
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: 0 });
  const q = new NoticeQueue(() => {});
  const v = { notices: [{ id: 'return', priority: 1, stepper: { done: true } }] };
  assert.equal(q.items(v).length, 1);
  t.mock.timers.tick(1800);
  assert.deepEqual(q.items(v), []);
  t.mock.timers.tick(100);
  assert.deepEqual(q.items(v), []);
  assert.equal(q.items(v, '', { batch: 2 }).length, 1);
});

test('one dismissal covers local and pushed copies, but not another login', () => {
  const q = new NoticeQueue(() => {});
  q.error(failure.text);
  const items = q.items(view, '', { identity: 'A' });
  q.dismiss(items[0].id);
  assert.deepEqual(q.items(view, '', { identity: 'A' }), []);
  assert.equal(q.items(view, '', { identity: 'B' }).length, 1);
});

test('pending lifecycle consumes the local error and a changed failure takes priority', () => {
  const q = new NoticeQueue(() => {});
  q.error('归还结果待核实');
  assert.deepEqual(q.items({ lifecycle: { pendingReturn: {} } }), []);
  assert.deepEqual(q.items({}), []);
  const v = { notices: [failure, { id: 'hint', priority: 6, text: '提醒' }] };
  q.items(v);
  q.next();
  q.items(v);
  assert.equal(q.page, 1);
  q.items({ notices: [{ ...failure, text: '新的失败' }, v.notices[1]] });
  assert.equal(q.page, 0);
});

test('what answers the last click goes before what was there', () => {
  const q = new NoticeQueue(() => {});
  let tries = 0;
  q.error('money is in the balance');
  q.page = 1;
  q.error('price has changed', { until: () => tries > 0, first: true });
  const texts = () => q.items({}, '').map((n) => n.text);
  assert.deepEqual([texts(), q.page], [['price has changed', 'money is in the balance'], 0]);
  tries++;
  assert.deepEqual(texts(), ['money is in the balance']);
});

test('what is said only once waits until it is on screen', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const q = new NoticeQueue(() => {}), texts = () => q.items({}, '').map((n) => n.text);
  q.error('something else');
  let seen = 0;
  for (let i = 0; i < 2; i++) q.info('money has arrived', { id: 'paid:1', wait: true, onShown: () => seen++ });
  q.info('saved');
  t.mock.timers.tick(60000);
  assert.deepEqual([texts(), seen], [['something else', 'money has arrived'], 0]);
  const { id } = q.items({}, '')[1];
  q.shown(id);
  t.mock.timers.tick(3000);
  q.shown(id); // drawn again, the time goes on
  assert.deepEqual([texts().length, seen], [2, 0]);
  q.shown('err'); // something else takes its place, or the window goes
  t.mock.timers.tick(60000);
  assert.deepEqual([texts().length, seen], [2, 0]);
  q.shown(id);
  t.mock.timers.tick(4000);
  assert.deepEqual([texts(), seen], [['something else'], 1]);
  // Whoever signs in next sees none of it, and it was not seen either.
  q.items({}, '', { identity: 'A' });
  q.info('more money', { id: 'paid:2', wait: true, onShown: () => seen++ });
  assert.deepEqual(q.items({}, '', { identity: 'B' }), []);
  q.shown('paid:2');
  t.mock.timers.tick(60000);
  assert.equal(seen, 1);
});

test('the way back after a pause says it once', () => {
  const q = new NoticeQueue(() => {});
  const notice = { id: 'desktop_transition', priority: 1, tone: 'warn', text: 'IP 已合格。恢复会重启 ChatGPT，运行中的任务会中断。', action: 'retry_desktop', actionLabel: '恢复' };
  const [shown] = q.items({ notices: [notice], lifecycle: { desktopPhase: 'waiting_install' } }, '', { identity: 'a' });
  assert.equal(shown.text, notice.text);
  assert.equal(shown.defer, true);
});
