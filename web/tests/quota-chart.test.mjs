import assert from 'node:assert/strict';
import { test } from 'node:test';
import { accountDetail, accountItems } from '../admin/accounts.js';
import { bounds, createQuotaChart, lows, quotaChart, resets, runs, valueAt } from '../admin/quota-chart.js';

const now = Math.floor(new Date(2026, 11, 24, 18, 0).getTime() / 1000);
const min = 60, H = 3600, DAY = 86400, five = 18000, week = 604800;
const iso = t => new Date(t * 1000).toISOString();

test('a reset or a time without readings ends a line', () => {
  const reset = now - 2 * H;
  const rows = [[now - 9 * H, now - 8 * H, 90, now - 7 * H], [now - 7.9 * H, now - 7.8 * H, 60, now - 7 * H + 20], // the reset time differs a little
    [now - 6 * H, now - 6 * H, 50, reset], [now - 5.9 * H, now - 5.8 * H, 40, reset], [now - 1.9 * H, now, 99, now + 3 * H]];
  assert.deepEqual(runs(rows).map(r => r.length), [2, 2, 1]);
  assert.deepEqual(resets(rows, now), [now - 7 * H + 20, reset]);
  assert.deepEqual(resets([[now - H, now, 40, now + H]], now), [], 'still to come');
  assert.deepEqual(runs([]), []);
});

test('an untouched window has no resets, however its time moves on', () => {
  const rows = [[now - 9 * H, now - 3 * H, 100, now + 2 * H], [now - 3 * H + 600, now, 97, now + 2 * H + 300]];
  assert.equal(runs(rows).length, 1, 'using it begins no new line');
  assert.deepEqual(resets(rows, now), []);
  assert.deepEqual(resets([[now - 9 * H, now - 8 * H, 100, now - 3 * H]], now), []);
  assert.equal(runs([[now - H, now - H, 80, 0], [now - H + 600, now, 70, now + H]]).length, 1, 'a reset time that was not known');
});

test('pointing finds the closest reading and admits when there is none', () => {
  const w = { seconds: five, rows: [[now - 5 * H, now - 4 * H, 80, now], [now - 4 * H + 40 * min, now - 3 * H, 70, now]] };
  assert.deepEqual(valueAt(w, now - 4.5 * H, 'day'), [80, now - 4.5 * H]);
  assert.deepEqual(valueAt(w, now - 4 * H + 5 * min, 'day'), [80, now - 4 * H]);
  assert.deepEqual(valueAt(w, now - 4 * H + 30 * min, 'day'), [70, now - 4 * H + 40 * min]);
  assert.equal(valueAt(w, now - H, 'day'), null);
  assert.equal(valueAt({ seconds: five, rows: [] }, now, 'month'), null);
  assert.deepEqual(valueAt(w, now - 10 * H, 'month'), [70, now - 10 * H], 'the lowest of that day');
});

test('a month is thirty whole days with the lowest of each', () => {
  const [from, to] = bounds('month', now);
  assert.equal(new Date(to * 1000).getHours(), 0);
  const days = lows([[now - 2 * DAY, now - 2 * DAY + H, 30, 0], [now - 2 * DAY + H, now - 2 * DAY + H, 20, 0], [now, now, 55, 0]], from, to);
  assert.equal(days.length, 30);
  assert.deepEqual(days.slice(-4).map(d => d[2]), [null, 20, null, 55]);
  assert.deepEqual(bounds('day', now), [now - DAY, now]);
});

const windows = [{ name: '5 小时', seconds: five, remaining: 57, resetAt: iso(now + H), rows: [[now - H, now, 57, now + H]] },
  { name: '本周', seconds: week, remaining: null, resetAt: iso(now + DAY), old: { remaining: .4, age: '2 小时前' }, rows: [[now - 3 * H, now - 2 * H, .4, now + DAY]] }];

test('the chart says the numbers of now, marks old ones, and names days only for a month', () => {
  const html = quotaChart({ windows, now });
  assert.match(html, /19:00 重置<strong class="num">57%/);
  assert.match(html, /trace__now is-old">2 小时前<strong class="num">&lt;1%/);
  assert.match(html, /aria-valuetext="5 小时还剩 57%，本周还剩 &lt;1%"/);
  assert.equal(html.match(/trace__dot is-old/g).length, 1);
  assert.match(quotaChart({ windows: [{ ...windows[0], resetAt: iso(now + 7 * H) }], now }), />01:00 重置</, 'an hour, although it is tomorrow');
  assert.match(quotaChart({ windows: [{ ...windows[1], resetAt: iso(now + 7 * H), old: undefined, remaining: 5 }], now }), />12 月 25 日 重置</);
  assert.doesNotMatch(html, /每天最低|trace__bar|NaN|Infinity|undefined/);
  const month = quotaChart({ windows, now, range: 'month' });
  assert.equal(month.match(/每天最低/g).length, 1, 'not for the week');
  assert.equal(month.match(/class="trace__bar"/g).length, 1);
  assert.match(quotaChart({ windows: [{ name: '5 小时', seconds: five, remaining: null, resetAt: iso(now - H), old: { remaining: null, age: '' }, rows: [] }], now }), /17:00 已重置/);
  assert.match(quotaChart({ windows: [{ ...windows[0], name: '<b>', rows: [] }], now, failed: true }), /&lt;b&gt;[^]*图表读取失败[^]*data-quota-retry/);
});

test('a lone reading between two gaps is a spot', () => {
  const one = quotaChart({ now, windows: [{ ...windows[0], rows: [[now - 9 * H, now - 9 * H, 80, now - 5 * H], [now - H, now, 57, now + H]] }] });
  assert.equal(one.match(/trace__spot/g).length, 1);
});

const card = { id: 'e', email: 'a@example.test', planType: 'plus', status: 'assigned', tenantId: 'u', createdAt: iso(now - DAY), endsAt: iso(now + 9 * DAY), quotaValidUntil: iso(now + H), quotaUpdatedAt: iso(now - 60),
  quota: [{ seconds: five, remaining: 70, resetAt: iso(now + H) }, { seconds: week, remaining: 41, resetAt: iso(now + DAY) }] };

test('the pane asks once for each reading and shows what it knows meanwhile', async () => {
  const asked = [], clock = { now: () => now * 1000 };
  let answer = async () => ({ available: true, windows: [{ seconds: five, rows: [[now - 3 * H, now - 2 * H, 90, now + H]] }] }), drawn = 0;
  const chart = createQuotaChart({ clock, load: (id, from, { signal }) => { asked.push([id, from, signal]); return answer(); }, changed: () => { drawn++; } });
  const pane = (over = {}) => accountDetail(accountItems({ exclusiveAccounts: [{ ...card, ...over }] }, { clock })[0], { clock, chart: chart.html });
  const settle = () => new Promise(r => setTimeout(r, 5));
  assert.match(pane(), /data-key="remaining"[^]*70%[^]*41%/);
  assert.doesNotMatch(pane(), /detail__windows|读取失败/);
  assert.equal(asked.length, 1, 'drawing again asks nobody');
  await settle();
  assert.equal(drawn, 1);
  assert.equal(pane().match(/trace__line/g).length, 3, 'the history, and the newest reading of both');
  chart.choose('week');
  assert.match(pane(), /aria-pressed="true" data-quota-range="week"/);
  assert.equal(asked.length, 2, 'more days');
  await settle();
  chart.choose('day'); pane();
  assert.equal(asked.length, 2, 'fewer days are there already');
  answer = async () => { throw new Error('offline'); };
  pane({ quotaUpdatedAt: iso(now - 30) });
  assert.equal(asked.length, 3, 'a new reading');
  await settle();
  const failed = pane({ quotaUpdatedAt: iso(now - 30) });
  assert.match(failed, /图表读取失败/);
  assert.equal(failed.match(/trace__line/g).length, 3, 'what was there stays');
  assert.equal(asked.length, 3, 'not over and over');
  chart.retry(); pane({ quotaUpdatedAt: iso(now - 30) });
  assert.equal(asked.length, 4);

  // Another account at once: the answer for the first one no longer counts.
  let late;
  answer = () => new Promise(r => { late = r; });
  pane({ id: 'one' });
  answer = async () => ({ available: true, windows: [] });
  pane({ id: 'two' });
  assert.ok(asked.at(-2)[2].aborted);
  await settle(); drawn = 0;
  late({ available: true, windows: [{ seconds: five, rows: [[now - H, now - H, 5, 0]] }] });
  await settle();
  assert.equal(drawn, 0);
});

test('without a history there are meters, and nothing is asked for an account that was never read', async () => {
  let asked = 0;
  const clock = { now: () => now * 1000 }, chart = createQuotaChart({ clock, load: async () => { asked++; return { available: false, windows: [] }; }, changed() {} });
  const pane = over => accountDetail(accountItems({ exclusiveAccounts: [{ ...card, ...over }] }, { clock })[0], { clock, chart: chart.html });
  assert.match(pane({ quota: [], quotaValidUntil: '', quotaUpdatedAt: '' }), /detail__windows/);
  assert.equal(asked, 0);
  pane({});
  await new Promise(r => setTimeout(r, 5));
  assert.match(pane({}), /detail__windows[^]*70%/);
});

test('pool readings stay within the scale before history arrives', () => {
  const clock = { now: () => now * 1000 };
  const account = { id: 'pool', quotaUpdatedAt: iso(now), quota: {
    hasPrimaryWindow: true, primaryWindowSeconds: five, primaryUsedPercent: -7,
    hasSecondaryWindow: true, secondaryWindowSeconds: week, secondaryUsedPercent: 112,
  } };
  const item = accountItems({ accounts: [account] }, { clock })[0];
  const chart = createQuotaChart({ clock, load: async () => ({ available: true, windows: [] }), changed() {} });
  assert.match(chart.html(item), /5 小时还剩 100%，本周还剩 0%/);
});

test('leaving the chart restores the accessible current reading', t => {
  const handlers = {}, attrs = {}, cross = { hidden: true, style: {} };
  const area = { contains: () => false, setAttribute: (k, v) => { attrs[k] = String(v); } };
  const root = {
    classList: { toggle() {} }, querySelectorAll: () => [],
    querySelector: sel => sel === '.trace__area' ? area : cross,
    addEventListener: (key, fn) => { handlers[key] = fn; },
  };
  globalThis.document = { querySelector: () => root };
  t.after(() => { delete globalThis.document; });
  const chart = createQuotaChart({ clock: { now: () => now * 1000 }, load: async () => ({ available: true, windows: [] }), changed() {} });
  chart.html({ id: 'test', windows, raw: card });
  chart.listen(root);
  const press = key => handlers.keydown({ key, target: { closest: () => area }, preventDefault() {} });
  press('Home');
  assert.equal(attrs['aria-valuenow'], '0');
  press('Escape');
  assert.equal(attrs['aria-valuenow'], '100');
  assert.equal(attrs['aria-valuetext'], '5 小时还剩 57%，本周还剩 <1%');
});

test('an older server can omit windows through multiple refreshes', async () => {
  const chart = createQuotaChart({ clock: { now: () => now * 1000 }, load: async () => ({ points: [] }), changed() {} });
  const item = { id: 'test', windows, raw: card };
  chart.html(item);
  await Promise.resolve();
  assert.equal(chart.html(item), '');
  chart.html({ ...item, raw: { ...card, quotaUpdatedAt: iso(now) } });
});

test('a failed chart leaves hourly data usable and offers retry', async () => {
  let answer = { available: true, windows: [{ seconds: five, rows: [[now - 9 * H, now - 8 * H, 90, now - 5 * H]] }] };
  const chart = createQuotaChart({ clock: { now: () => now * 1000 }, load: async () => answer, changed() {} });
  const item = { id: 'test', windows, raw: card };
  chart.html(item);
  await Promise.resolve();
  const lines = chart.html(item).match(/trace__line/g).length;
  answer = { available: true, chartFailed: true, points: [{}], windows: [] };
  const later = { ...item, raw: { ...card, quotaUpdatedAt: iso(now) } };
  chart.html(later);
  await Promise.resolve();
  assert.match(chart.html(later), /图表读取失败[^]*data-quota-retry/);
  assert.equal(chart.html(later).match(/trace__line/g).length, lines, 'what was there stays');
});
