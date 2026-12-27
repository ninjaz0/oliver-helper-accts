import assert from 'node:assert/strict';
import { test } from 'node:test';
import { api } from '../api.js';
import { createMailCodes, swapAccount, timeLeft } from '../admin/mail-codes.js';
import { createAddresses } from '../admin/mail-sources.js';
import { endingWeek, overviewHTML, todos } from '../admin/overview.js';
import { gather, plainDetail, targetName, withRaw } from '../admin/words.js';

const now = new Date(2026, 11, 23, 12).getTime(), clock = { now: () => now };
const at = h => new Date(now + h * 3600000).toISOString();
const card = { id: 'e', email: 'a@example.test', planType: 'plus', status: 'needs_relogin', tenantId: 't', serviceDays: 28, quota: [], createdAt: at(-99) };
const snap = { tenants: [{ id: 't', name: '阿青' }, { id: 'u', name: '<小林>' }], devices: [], pools: [], accounts: [{ id: 'p', email: 'p@example.test', mode: 'needs_relogin', quota: null }], exclusiveAccounts: [card], summary: { pendingSwapRequests: 3, onlineDevices: 2 } };

test('what stops a customer comes first, and nothing that waits is left out', () => {
  const list = todos(snap, { shop: { overview: { help: 2, manual: 1 } }, help: [{ id: 'o', tenantName: '老周', help: '掉线' }], topups: [{ no: 'T', tenantName: '小张', amount: 20000, problem: '金额不一致' }],
    swaps: [{ id: 's', tenantName: '陈', reason: '用完了' }], alerts: 2, errors: 1 }, clock);
  assert.deepEqual(list.map(t => t.key), ['exclusive:e', 'help:o', 'help', 'topup:T', 'manual', 'swap:s', 'swaps', 'pool:p', 'alerts', 'errors']);
  assert.equal(list[0].title, '阿青的账号登录失效');
  assert.match(list[2].title, /还有 1 个售后申请/);
  assert.match(list[6].title, /还有 2 个换号申请/);
  assert.deepEqual(todos({ ...snap, accounts: [], exclusiveAccounts: [], summary: {} }, {}, clock), []);
});

test('the page says how many accounts are short, and never draws markup from a name', () => {
  const sold = { ...card, status: 'assigned', tenantId: 'u', endsAt: at(50) };
  const page = overviewHTML({ ...snap, exclusiveAccounts: [sold, { ...sold, id: 'f' }] }, { loaded: true, shop: { overview: { todayTopups: 46000, todayOrders: 0, renewals: { plus: 3 }, waiting: { pro: 1 }, stock: { plus: 2 } } } }, clock);
  assert.match(page, /Plus[^]*缺 1 个[^]*3 天内换新 3 个，有 2 个[^]*Pro[^]*缺 1 个[^]*排队 1 个，有 0 个/);
  assert.match(page, /¥460</);
  assert.match(page, /&lt;小林&gt; 2</);
  assert.doesNotMatch(page, /<小林>/);
});

test('the week starts today and leaves out what is over', () => {
  const week = endingWeek({ ...snap, exclusiveAccounts: [{ ...card, endsAt: at(-1) }, { ...card, endsAt: at(1) }, { ...card, endsAt: at(24 * 8) }] }, now);
  assert.deepEqual(week.map(d => d.who.length), [1, 0, 0, 0, 0, 0, 0]);
});

test('the log speaks plainly and keeps what is stored', () => {
  const known = { ...snap, devices: [{ id: 'dev_b821290dd0ec', name: '林的 Mac' }], exclusiveAccounts: [{ id: 'exc_e4b3b4e8fe3e', email: 'a@example.test' }] };
  assert.equal(plainDetail('{Paused:false RebateBP:1000 RebateDays:7 TopupMin:100 TopupMax:200000 AutoReissue:true AutoReissueDaily:5}'), '暂停商店 否，返利比例 10%，返利到账天数 7，最低充值 ¥1.00，最高充值 ¥2000.00，自动补发 是，每天最多补发 5');
  assert.equal(plainDetail('device=dev_b821290dd0ec card=exc_e4b3b4e8fe3e', known), '电脑 林的 Mac 独享账号 a@example.test');
  assert.doesNotMatch(plainDetail('健康状态 probe_error (network_error)'), /probe_error|network_error/);
  assert.equal(plainDetail('{自由文字}'), '{自由文字}');
  assert.equal(targetName({ targetType: 'device', targetId: 'dev_b821290dd0ec' }, known), '林的 Mac');
  assert.equal(targetName({ targetType: 'order', targetId: 'ord_1' }, known), '订单');
  assert.match(withRaw('<b>', 'raw<i>'), /<summary>&lt;b&gt;<\/summary><code>raw&lt;i&gt;/);
  const e = { kind: 'error', detail: 'x', at: at(0) };
  assert.deepEqual(gather([{ ...e, accountLabel: 'A' }, { ...e, accountLabel: 'B' }, { ...e, accountLabel: 'C', at: at(-1) }]).map(g => g.who), [['A', 'B'], ['C']]);
});

test('a quota check in progress cannot be started again from overview', () => {
  const unread = { ...card, status: 'assigned', serverLogin: true, quotaError: 'offline', quotaFailed: true };
  const state = { ...snap, summary: {}, exclusiveAccounts: [unread] };
  assert.equal(todos(state, {}, clock)[0].label, '重试');
  assert.equal(todos(state, { checks: new Map([[card.id, true]]) }, clock)[0].attrs, 'disabled');
});

test('whoever waits for a code comes first, the shortest time on top, and a name is only text', () => {
  const wait = { flow: 'sgn_1', cardId: 'e', customer: '<小林>', email: 'a@example.test', until: now + 105000 };
  const codes = [{ ...wait, flow: 'sgn_0', until: now + 59000, wrong: true, orderId: 'ord_1' }, wait];
  assert.deepEqual(todos(snap, { codes }, clock).slice(0, 3).map(t => t.key), ['mail:sgn_0', 'mail:sgn_1', 'exclusive:e']);
  const page = overviewHTML(snap, { codes, loaded: true }, clock);
  assert.match(page, /&lt;小林&gt;在等邮箱验证码/);
  assert.doesNotMatch(page, /<小林>/);
  assert.match(page, /is-warn" data-mail-until="\d+">0:59<[^]*验证码不对，请用最新一封[^]*换一个账号[^]*>1:45</);
  assert.equal(page.match(/data-mail-swap/g).length, 1);
  assert.equal(timeLeft(now + 572000, now), '9:32');
  assert.equal(timeLeft(now - 1, now), '0:00');
});

test('the page keeps asking who waits, and starts anew after a failure', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'], now });
  const asked = [], answers = [];
  t.mock.method(api, 'mailCodes', known => { asked.push(known); return new Promise((ok, no) => answers.push({ ok, no })); });
  t.mock.method(api, 'enterMailCode', async () => ({ ok: true }));
  let drawn = 0;
  const settle = async () => { for (let i = 0; i < 10; i++) await Promise.resolve(); };
  const codes = createMailCodes({ clock: Date, workspace: () => null, changed: () => { drawn++; } });
  codes.start(); codes.start();
  assert.deepEqual(asked, ['']);
  answers[0].ok({ known: 'a', waiting: [{ flow: 'x', until: now + 5000 }, { flow: 'y', cardId: 'e', until: now + 100000 }] });
  await settle();
  assert.deepEqual([asked, codes.waiting().length, drawn], [['', 'a'], 2, 1]);
  t.mock.timers.tick(6000);
  assert.deepEqual(codes.waiting().map(m => m.flow), ['y']); // its time is over
  answers[1].no(Object.assign(new Error('offline'), { status: 0 }));
  await settle();
  t.mock.timers.tick(3000);
  await settle();
  assert.equal(asked[2], '');
  await codes.enter('y', '123456');
  assert.equal(codes.waiting().length, 0);
  // An older snapshot may still say that nobody got a code for it.
  const late = { ...snap, exclusiveAccounts: [], accounts: [], summary: {}, mailMissed: [{ cardId: 'e', at: at(-2) }] };
  assert.deepEqual(todos(late, { served: codes.served }, clock), []);
  t.mock.timers.tick(120000);
  assert.equal(todos(late, { served: codes.served }, clock).length, 1);
  answers[2].no(Object.assign(new Error('over'), { status: 401 }));
  await settle();
  t.mock.timers.tick(10000);
  await settle();
  assert.equal(asked.length, 3);
});

test('two computers at one account are told apart, and who got no code stays on the list', () => {
  const wait = { flow: 'sgn_1', cardId: 'e', customer: '小林', email: 'a@example.test', device: '书房的电脑', until: now + 105000 };
  assert.doesNotMatch(overviewHTML(snap, { codes: [wait], loaded: true }, clock), /书房的电脑/);
  assert.match(overviewHTML(snap, { codes: [wait, { ...wait, flow: 'sgn_2', device: '<b>' }], loaded: true }, clock), /a@example.test，书房的电脑[^]*a@example.test，&lt;b&gt;/);
  const missed = { cardId: 'e', customer: '小林', email: 'a@example.test', at: at(-2), orderId: 'ord_1' };
  const state = { ...snap, exclusiveAccounts: [], accounts: [], summary: {}, mailMissed: [missed] };
  assert.deepEqual(todos(state, {}, clock).map(t => t.key), ['missed:e']);
  assert.match(overviewHTML(state, { loaded: true }, clock), /小林没等到验证码[^]*data-mail-swap="e"/);
  assert.deepEqual(todos(state, { codes: [wait] }, clock).map(t => t.key), ['mail:sgn_1']);
  assert.match(overviewHTML({ ...state, mailMissed: [{ ...missed, orderId: '' }] }, { loaded: true }, clock), /data-account-show="exclusive:e"/);
});

test('a website for the codes opens without anything about the account', () => {
  const wait = { flow: 'sgn_1', cardId: 'e', customer: '小林', email: 'a@example.test', until: now + 105000 };
  const page = site => overviewHTML(snap, { codes: [{ ...wait, site }], loaded: true }, clock);
  assert.match(page('https://codes.example.test/?a=1&b=2'), /href="https:\/\/codes.example.test\/\?a=1&amp;b=2" target="_blank" rel="noopener noreferrer"/);
  assert.match(page('https://codes.example.test/'), /data-copy-mail="a@example.test"/);
  for (const bad of ['', undefined, 'javascript:alert(1)', 'http://codes.example.test']) assert.doesNotMatch(page(bad), /打开取件网站/);
});

test('a code that the server still looks for can be entered, and asks nobody yet', () => {
  const wait = { flow: 'sgn_1', cardId: 'e', customer: '小林', email: 'a@example.test', until: now + 105000 };
  const page = more => overviewHTML(snap, { codes: [{ ...wait, ...more }], loaded: true }, clock);
  const site = { site: 'https://codes.example.test/', siteName: '<b>样例站' };
  assert.match(page({ auto: true, ...site }), /正在从「&lt;b&gt;样例站」自动取码[^]*name="code"/);
  assert.doesNotMatch(page({ auto: true, ...site }), /codes\.example/);
  assert.match(page(site), />打开「&lt;b&gt;样例站」</);
  assert.doesNotMatch(page(site), /自动取码/);
});

test('another account is only for somebody who still cannot sign in', async () => {
  const m = { flow: 'sgn_1', cardId: 'e', orderId: 'ord/1' }, sent = [];
  const ask = (ok, still) => swapAccount(m, 'sgn_1', { refresh: async () => ({ ok }), waits: key => still.includes(key), change: async (...a) => { sent.push(a); } });
  await assert.rejects(ask(false, ['sgn_1']), /请重试/); // what is on the screen may be old
  await assert.rejects(ask(true, []), /已经不在等/);
  assert.equal(sent.length, 0);
  await ask(true, ['sgn_1']);
  await ask(true, ['e']); // the wait is over, and it did not work
  assert.equal(sent.length, 2);
  assert.deepEqual(sent[0].slice(0, 2), ['POST', '/orders/ord%2F1/reissue']);
  assert.deepEqual([sent[0][2].cardId, sent[0][2].unused], ['e', true]);
});

test('an address that came with one account does not go along with the next', () => {
  const a = createAddresses();
  a.open();
  const one = 'https://one.example.test/box', typed = 'https://codes.example.test/';
  assert.equal(a.pasted(one, '', 'link'), one);
  assert.equal(a.pasted('', one, 'link'), '');
  assert.equal(a.pasted('', typed, 'site'), typed); // by hand, so it stays
  assert.equal(a.saved('site', typed), typed);
  assert.equal(a.chosen('link', typed), '');
  assert.equal(a.chosen('site', ''), typed);
  // Pasted, and then saved as a website: only for that account.
  assert.equal(a.pasted(one, typed, 'site'), one);
  assert.equal(a.saved('site', one), typed);
  assert.equal(a.pasted('', typed, 'site'), typed);
  assert.equal(a.pasted(one, '', 'link'), one);
  assert.equal(a.saved('link', one), '');
  a.forget();
  assert.equal(a.chosen('site', ''), '');
});
