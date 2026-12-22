import test from 'node:test';
import assert from 'node:assert/strict';
import {
  cancelOutcome, importOutcome, importSummary, keepEntries, newBatchId, pkceFailure, startCountdown,
  usageBatchOutcome, validTOTPSeed,
} from '../admin/flows.js';

test('cancellation is claimed only when the server confirms it', () => {
  assert.equal(cancelOutcome({ ok: true, cancelled: true, phase: 'cancelled' }).cancelled, true);
  for (const phase of ['completing', 'completed']) {
    const outcome = cancelOutcome({ ok: true, cancelled: false, phase });
    assert.equal(outcome.cancelled, false);
    assert.match(outcome.message, /未能取消|无法取消/);
  }
  assert.equal(cancelOutcome({ cancelled: false, phase: 'failed' }).ended, true);
  assert.equal(cancelOutcome(undefined).cancelled, false);
});

test('only a malformed callback may be corrected on the same link', () => {
  assert.equal(pkceFailure({ status: 400, code: 'pkce_callback_invalid', message: 'x' }).retry, true);
  for (const code of ['pkce_state_mismatch', 'pkce_flow_ended', 'pkce_exchange_failed']) {
    const failure = pkceFailure({ status: 400, code, message: 'x' });
    assert.equal(failure.retry, false);
    assert.match(failure.message, /重新生成/);
  }
  assert.equal(pkceFailure({ status: 0, message: 'x' }).uncertain, true);
  assert.equal(pkceFailure({ status: 500, message: 'x' }).uncertain, true);
  assert.equal(pkceFailure({ status: 409, message: '身份不一致' }).retry, false);
});

test('partial, rejected and stored batches produce the same numbered result', () => {
  const direct = importOutcome({ imported: [{ index: 2, accountId: 'b' }], failed: [{ index: 1, error: '凭据无效' }] });
  assert.deepEqual(direct.items.map(it => [it.index, it.status]), [[1, 'failed'], [2, 'committed']]);
  assert.ok(direct.settled);
  const stored = importOutcome({ items: [{ index: 0, status: 'failed', detail: '凭据无效' }, { index: 1, status: 'committed', accountId: 'b' }] });
  assert.deepEqual(stored.items.map(it => [it.index, it.status]), direct.items.map(it => [it.index, it.status]));
  const partial = importOutcome({ items: [{ index: 0, status: 'pending' }, { index: 1, status: 'unknown' }] });
  assert.equal(partial.settled, false);
  assert.equal(importSummary(partial), '成功 0 条，失败 0 条，处理中 1 条，待核对 1 条');
  assert.equal(importOutcome({ error: 'bad request' }), null);
  assert.match(newBatchId(), /^[0-9a-f]{32}$/);
});

test('a retry keeps only the failed entries and the batch wrapper', () => {
  assert.deepEqual(JSON.parse(keepEntries('[{"a":1},{"a":2},{"a":3}]', [2])), [{ a: 2 }]);
  assert.deepEqual(JSON.parse(keepEntries('{"version":1,"accounts":[{"a":1},{"a":2}]}', [1])), { version: 1, accounts: [{ a: 1 }] });
  assert.equal(keepEntries('{"a":1}', [1]), '{"a":1}');
});

test('a batch check reports its scope and never presents failures as success', () => {
  assert.deepEqual(usageBatchOutcome({ checked: 0, failed: 119, skipped: 0, scope: 'platform' }).tone, 'error');
  assert.equal(usageBatchOutcome({ checked: 3, failed: 1, skipped: 2 }).tone, 'error');
  assert.equal(usageBatchOutcome({ checked: 0, failed: 0, skipped: 5 }).tone, '');
  assert.match(usageBatchOutcome({ checked: 3, failed: 0, skipped: 2, scope: 'platform' }).message, /全部号池账号：成功 3 个，失败 0 个，跳过 2 个/);
});

test('the authenticator key preview follows the server rule', () => {
  for (const ok of ['JBSWY3DPEHPK3PXP', 'jbsw y3dp ehpk 3pxp', 'A'.repeat(18), 'A'.repeat(18) + '======']) assert.ok(validTOTPSeed(ok), ok);
  // Impossible length, short key, partial padding, set trailing bits, a code.
  for (const bad of ['A'.repeat(17), 'A'.repeat(8), 'A'.repeat(18) + '=', 'A'.repeat(17) + 'B', '123456', '']) assert.equal(validTOTPSeed(bad), false, bad);
});

test('a countdown follows the server clock, expires once and can be stopped', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  let time = Date.parse('2027-01-01T00:00:00Z');
  const clock = { now: () => time };
  const el = {};
  let expired = 0;
  startCountdown(el, '2027-01-01T00:00:02Z', clock, () => expired++);
  assert.equal(el.textContent, '剩 2 秒');
  for (let i = 0; i < 4; i++) { time += 1000; t.mock.timers.tick(1000); }
  assert.equal(expired, 1);
  const stop = startCountdown(el, '2027-01-01T00:01:00Z', clock, () => expired++);
  stop();
  time += 3600000;
  t.mock.timers.tick(3600000);
  assert.equal(expired, 1);
  startCountdown(el, undefined, clock);
  assert.equal(el.textContent, '到期时间未知');
});
