import test from 'node:test';
import assert from 'node:assert/strict';
import { cardInvite, cardRange, cardStats, displayTokens, pickStyle } from '../usage-card.js';
import { qrMatrix } from '../qr.js';

function report(rows) {
  const daily = rows.map(([bucket, observedTotal]) => ({ bucket, formal: { observedTotal }, estimated: { observedTotal: 999999 } }));
  return { available: true, daily, summary: { formal: { observedTotal: rows.reduce((sum, [, n]) => sum + n, 0) } },
    breakdown: [{ label: 'private', formal: { observedTotal: 8 } }] };
}

test('Beijing calendar periods include the current day from the first millisecond', () => {
  const at = Date.parse('2027-01-31T16:00:00Z'); // Monday, Feb 1
  for (const period of ['week', 'month']) {
    assert.deepEqual(cardRange(period, at), { from: at, to: at + 1, tz: 'Asia/Shanghai', granularity: 'day', includeEstimated: false });
  }
  assert.equal(cardRange('week', at - 1).from, at - 7 * 86400000);
  assert.equal(cardRange('month', at - 1).from, at - 31 * 86400000);
  assert.equal(cardRange('month', Date.parse('2028-02-29T12:00Z')).from, Date.parse('2028-01-31T16:00Z'));
});

test('only formal totals, no duplicate cache, group or estimate contributions, gaps break a run', () => {
  const range = cardRange('month', Date.parse('2026-12-26T12:00Z'));
  const data = report([['2026-12-25', 30000000], ['2026-12-21', 40000000],
    ['2026-12-24', 40000000], ['2026-12-26', 10000000], ['2026-12-23', 0]]);
  data.summary.formal.cachedInput = 200;
  assert.deepEqual(cardStats(data, 'month', range), {
    number: '1.2', unit: '亿 Token', dates: '2026.12.21 – 12.26', busiest: '12 月 21 日', streak: '3 天', single: '',
  });
  const late = report([['2026-12-01', 4], ['2026-12-03', 7]]);
  assert.equal(cardStats(late, 'month', range).streak, '');
  late.daily.push({ bucket: '2026-12-02', formal: { observedTotal: 8 } });
  late.summary.formal.observedTotal += 8;
  assert.equal(cardStats(late, 'month', range).streak, '3 天');
  assert.equal(cardStats(late, 'month', range).busiest, '12 月 2 日');
});

test('empty, incomplete, one-day and New Year reports do not invent history', () => {
  const range = cardRange('week', Date.parse('2027-01-01T04:00Z'));
  assert.equal(cardStats(report([]), 'week', range), null);
  assert.equal(cardStats(report([['2027-01-01', 0]]), 'week', range), null);
  for (const data of [{}, { ...report([]), available: false }, { ...report([['2027-01-01', 1]]), daily: [] },
    report([['2027-01-01', 1], ['2027-01-01', 1]]), report([['2027-01-01', Number.MAX_SAFE_INTEGER + 1]])]) {
    assert.throws(() => cardStats(data, 'week', range));
  }
  const one = cardStats(report([['2027-01-01', 8642]]), 'week', range);
  assert.equal(one.single, '本周已记录 1 天');
  assert.equal(one.dates, '2027.01.01');
  assert.equal(one.streak, '');
  const two = cardStats(report([['2026-12-31', 1], ['2027-01-01', 1]]), 'week', range);
  assert.equal(two.dates, '2026.12.31 – 2027.01.01');
  assert.equal(two.streak, '2 天');
});

test('round only at display and carry across the 亿 boundary', () => {
  for (const [n, expected] of [[1, '1 Token'], [9999, '9,999 Token'], [10000, '1 万 Token'],
    [12500, '1.3 万 Token'], [99999499, '9999.9 万 Token'], [99999500, '1 亿 Token']]) {
    const { number, unit } = displayTokens(n);
    assert.equal(number + ' ' + unit, expected);
  }
});

test('all three opening styles and both different alternatives are reachable', t => {
  const random = t.mock.method(Math, 'random', () => 0);
  assert.deepEqual([0, .5, .99].map(x => { random.mock.mockImplementation(() => x); return pickStyle(); }), [0, 1, 2]);
  for (const n of [0, 1, 2]) {
    random.mock.mockImplementation(() => 0);
    const a = pickStyle(n);
    random.mock.mockImplementation(() => .99);
    assert.deepEqual([n, a, pickStyle(n)].sort(), [0, 1, 2]);
  }
});

test('QR payload is the portal registration fragment, no email, IP, query or path', () => {
  const site = new URL('https://example.invalid/unused?private=1');
  const code = 'K7M9W2XB4R';
  assert.deepEqual(cardInvite(code, site), { code, matrix: qrMatrix('https://example.invalid/#invite=' + code) });
  for (const bad of [null, undefined, '', 'email@test', 'A'.repeat(11)]) assert.equal(cardInvite(bad, site), null);
  for (const host of ['127.0.0.1', '[::1]']) assert.equal(cardInvite(code, new URL('https://' + host)), null);
});
