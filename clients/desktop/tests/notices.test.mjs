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

test('tell a signed-in user once about exit address observation, after anything urgent', () => {
  const q = new NoticeQueue(() => {});
  assert.deepEqual(q.items({ notices: [] }, ''), []);
  const [first, second] = q.items(view, '', { egress: true, readOnly: true });
  assert.equal(first.id, 'last_error');
  assert.match(second.text, /公网出口 IP，供管理员查看/);
  assert.ok(second.dismissible && second.actionLabel);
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
