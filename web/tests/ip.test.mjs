import assert from 'node:assert/strict';
import { test } from 'node:test';
import { addressHTML, arrange, bandHTML, countryName, detailHTML, headHTML, listHTML, notesHTML, rulesHTML, situation, span, sureHTML, timelineHTML } from '../admin/ip-view.js';
import { exclusionHTML, orderActions } from '../admin/shop.js';
import { exclusiveHome, pauseAnswer, pausedCard, qualityLine } from '../home.js';
import { orderCard } from '../shop.js';

const at = '2026-12-23T12:00:00.000Z', now = Date.parse(at), ago = min => new Date(now - min * 60000).toISOString();
const rules = (region = 'observe', score = 'observe') => ({ region, score, countries: ['CN', 'HK', 'MO'], line: 60 });
const pc = (extra = {}) => ({ id: 'd1', tenantId: 't1', tenant: '阿青', name: 'PC', ip: '8.8.8.8', place: { country: '美国', city: '洛杉矶' }, country: 'US', since: ago(494), fresh: true, switches: 2, lookup: { score: 71, grade: 'B', type: '住宅' }, ...extra });
const data = (computers, r = rules(), extra = {}) => ({ serverTime: at, rules: r, computers, used: 12, quota: 500, ...extra });
const cn = { country: 'CN', place: { country: '中国', region: '上海', city: '上海' }, rules: ['region'] };

test('what is said about a computer names the state and the reason', () => {
  const say = (c, r = rules()) => { const s = situation(pc(c), r, now); return [s.title, s.sub, !!s.todo]; };
  assert.deepEqual(say({}), ['', undefined, false]);
  assert.deepEqual(say(cn), ['会停用', '中国大陆', true]);
  assert.deepEqual(say({ rules: ['score'], lookup: { score: 41 } }), ['会停用', '评分 41', true]);
  const held = { ...cn, held: [{ rule: 'region', text: '当前 IP 在中国香港', since: ago(35) }] };
  assert.deepEqual(say(held, rules('pause')), ['已停用', '中国香港，35 分钟', true]);
  assert.equal(say({ ...held, cleaning: true }, rules('pause'))[0], '正在停用');
  assert.equal(say({ ...cn, limited: true }, rules('pause'))[0], '等你确认');
  assert.deepEqual(say({ ...cn, ownLogin: true }, rules('pause')), ['不能停用', '客户端要更新', true]);
  assert.equal(say({ unsure: 'file' })[0], '地区待确认');
  assert.equal(say({ shares: ['梅子'] })[0], '和梅子共用 IP');
  // Neither of these needs a hand, and they are not the same.
  assert.deepEqual(say({ pass: true, passEnds: '2026-12-30T12:00:00Z' }), ['已放行', '到 12-30 20:00', false]);
  assert.deepEqual(say({ waived: ago(60) }), ['已确认继续', undefined, false]);
});

test('the list has those that need a look first, and counts what the rules did', () => {
  const d = data([pc(), pc({ id: 'd2', tenant: '<b>', ...cn }), pc({ id: 'd3', tenant: '小张', lookup: { score: 41, grade: 'D' }, rules: ['score'] })]);
  const sorted = arrange(d), html = listHTML(d, sorted, 'd2');
  assert.deepEqual(sorted.todo.map(c => c.id).sort(), ['d2', 'd3']);
  assert.match(html, /要处理 2.*正常 1/s);
  assert.match(html, /&lt;b&gt;/);
  assert.match(headHTML(d, sorted), /只观察.*会停用 2 台.*<strong class="num">1<\/strong><span>中国大陆.*<strong class="num">1<\/strong><span>低于 60 分/s);
  const on = data([pc({ ...cn, held: [{ rule: 'region', text: '当前 IP 在中国大陆', since: ago(3) }] }), pc({ id: 'd4', ...cn, limited: true })], rules('pause'));
  const head = headHTML(on, arrange(on));
  assert.match(head, /地区自动停用，评分只观察.*已停用 1 台/s);
  assert.match(head, /data-ip-confirm-all>停用另外 1 台/);
  assert.match(listHTML(on, arrange(on)), /data-ip-confirm="d4"/);
  // Letting somebody through is about all of their computers.
  const several = html.match(/的所有电脑/g).length;
  assert.equal(several, 2);
  assert.doesNotMatch(listHTML(data([pc(cn)]), arrange(data([pc(cn)]))), /的所有电脑/);
});

test('a score on its way is not a missing one', () => {
  const show = extra => { const d = data([pc(extra)]), sorted = arrange(d); return [listHTML(d, sorted), detailHTML(sorted.fine[0], d)]; };
  for (const html of show({ lookup: undefined, asking: true })) {
    assert.match(html, /class="waits"/);
    assert.doesNotMatch(html, /—/);
  }
  for (const html of show({ lookup: undefined })) {
    assert.match(html, /—/);
    assert.doesNotMatch(html, /class="waits"/);
  }
  assert.doesNotMatch(show({ asking: true })[0], /class="waits"/);
  assert.match(qualityLine({ place: '美国 洛杉矶', asking: true }), /class="waits".*美国 洛杉矶/s);
  assert.doesNotMatch(qualityLine({ place: '美国 洛杉矶' }), /class="waits"/);
});

test('the pane tells how long and what the computer has now', () => {
  const c = { ...pc({ ...cn, held: [{ rule: 'region', text: '当前 IP 在中国大陆', since: ago(3) }], account: 'card@example.com', endsAt: '2027-01-10T12:00:00Z' }) };
  c.is = situation(c, rules('pause'), now);
  const html = detailHTML(c, data([c], rules('pause')));
  assert.match(html, /已停用，中国大陆.*8 小时 14 分.*已恢复原登录.*card@example\.com.*18 天/s);
  assert.equal(span(59000), '不到 1 分钟');
  assert.equal(span(28 * 3600e3), '1 天 4 小时');
});

test('why nothing is judged is said once', () => {
  assert.match(notesHTML(data([], rules(), { resting: { region: '观测入口异常', score: '观测入口异常' } })), /观测入口异常，两条规则暂时不判断/);
  const one = notesHTML(data([], rules(), { resting: { region: '地区库不可用' }, lookups: 'CleanIP 额度已用完' }));
  assert.match(one, /地区库不可用，地区规则暂时不判断.*CleanIP 额度已用完，评分规则暂时不判断/s);
  assert.doesNotMatch(notesHTML(data([], rules(), { lookups: 'CleanIP 额度快用完' })), /不判断/);
  assert.equal(notesHTML(data([], rules('observe', 'off'), { lookups: '没有可用的 CleanIP 密钥' })), '');
});

const page = {
  from: ago(7 * 1440), asOf: at, records: [
    { id: 3, deviceId: 'd1', kind: 'address', start: ago(60), end: at, open: true, ip: '223.5.5.5', country: 'CN', place: cn.place, lookup: { score: 71, grade: 'B' } },
    { id: 2, deviceId: 'd1', kind: 'gap', start: ago(120), end: ago(60) },
    { id: 1, deviceId: 'd1', kind: 'address', start: ago(7 * 1440), startedBeforeWindow: true, end: ago(120), ip: '8.8.8.8', country: 'US', place: { country: '美国', city: '洛杉矶' } }],
};
const more = { countries: ['CN'], line: 60, changes: [
  { id: 1, deviceId: 'd1', kind: 'hit', at: now / 1000 - 58 * 60 }, { id: 2, kind: 'ban', detail: 'a@example.com', at: now / 1000 - 3 * 86400 }, { id: 3, deviceId: 'd9', kind: 'continue', score: 41, at: now / 1000 - 86400 }] };

test('the time line puts addresses, gaps and what happened in one order', () => {
  const html = timelineHTML(page, more, { deviceId: 'd1' });
  assert.match(html, /今天.*19:00.*223\.5\.5\.5.*中国 · 上海.*会停用，19:02 起.*18:00.*没有记录.*20 日.*a@example\.com 被封.*更早.*8\.8\.8\.8/s);
  assert.doesNotMatch(html, /确认继续使用/); // another computer
  const paused = { ...more, changes: [...more.changes, { id: 9, deviceId: 'd1', kind: 'pause', at: now / 1000 - 57 * 60 }] };
  assert.match(timelineHTML(page, paused, { deviceId: 'd1' }), /已停用，19:03 起/);
  const band = bandHTML(page, more);
  assert.match(band, /is-c0.*>美国<.*is-gap.*is-listed/s);
  assert.match(band, /账号被封/);
  // Without what the rules did it still stands.
  assert.match(timelineHTML(page, null), /223\.5\.5\.5/);
});

test('an address shows every field that came, and none that did not', () => {
  const answer = { cleanip_score: 41, grade: 'D', native_or_broadcast: 'broadcast', risk: { vpn: true, tor: false, level: 'High', abuse_reports: 36 }, scenario_scores: { ai_subscription: 48, something_new: 12 }, scenario_limited_by: { ai_subscription: 'type' },
    location: { country: '美国', city: '<i>' }, network: { asn: 64500, prefix: '8.8.8.0/24' }, data_as_of: at };
  const html = addressHTML({ ip: '8.8.8.8', line: 60, at, latest: answer, place: { country: '美国' }, users: [{ tenant: '小张', device: 'PC', from: ago(60), to: at, open: true }], history: [{ id: 2, score: 41, type: '机房', at }, { id: 1, score: 58, at: ago(4000) }] });
  for (const text of ['36 次', 'AS64500', 'something_new', '机房，广播', '小张', '2 次查询', '8.8.8.0/24']) assert.ok(html.includes(text), text);
  assert.match(html, /VPN<\/span><span class="is-wrong">是.*Tor<\/span><span class="muted">否/s);
  assert.doesNotMatch(html, /undefined|NaN/);
  assert.match(html, /&lt;i&gt;/);
  assert.match(addressHTML({ ip: '8.8.8.8', users: [], history: [] }), /还没有|—/);
});

test('the rules and those they would pause', () => {
  assert.equal(countryName('CN'), '中国大陆');
  const html = rulesHTML(rules('pause'), [{ tenantId: 't1', tenant: '阿青', passEnds: '' }]);
  assert.match(html, /data-ip-stage="region" data-to="pause" aria-checked="true".*data-ip-country="HK".*data-ip-stage="score" data-to="observe" aria-checked="true".*1 位客户.*一直/s);
  assert.doesNotMatch(html, /<option value="CN"/);
  assert.match(sureHTML([pc(cn), pc({ rules: ['score'], lookup: { score: 41 } })], 60), /这 2 台电脑会马上退出账号.*中国 · 上海.*评分 41/s);
});

// ---------- what customers see ----------

const clock = { now: () => now, inBand: () => false };
const card = { id: 'c1', email: 'lin@example.com', planType: 'plus', status: 'assigned', endsAt: '2027-01-10T12:00:00Z', createdAt: at };
const home = (extra = {}) => exclusiveHome({ cards: [card], clock, tenant: { maxDevices: 2 }, devices: [{ id: 'd1', name: 'PC', status: 'active', online: true, exclusiveCurrentId: 'c1' }], ...extra });
test('going on names the line that was on the screen', () => {
  const p = { rule: 'score', text: 'x', title: 't', notice: 'n', canContinue: true, cardId: 'c1', heldAt: 17 };
  assert.deepEqual(pauseAnswer('d1', { ...p, line: 60 }), { deviceId: 'd1', cardId: 'c1', heldAt: 17, line: 60 });
  assert.deepEqual(pauseAnswer('d1', { ...p, line: 55, signin: true }), { deviceId: 'd1', cardId: 'c1', heldAt: 17, line: 55, signin: true });
  assert.deepEqual(pauseAnswer('d1', p), { deviceId: 'd1', cardId: 'c1', heldAt: 17 }); // from a server that does not name it
});

const low = { rule: 'score', text: '停用时 IP 评分 41，低于 60。换 IP 后自动恢复', canContinue: true, cardId: 'c1', heldAt: 17 };

test('a customer reads why a computer is paused, and only Windows needs a hand', () => {
  const mac = home({ paused: { d1: low } });
  assert.doesNotMatch(home({ paused: { d1: { ...low, cardId: 'c2' } } }), /data-ip-continue/);
  assert.doesNotMatch(home({ paused: { d1: low }, busy: true }), /data-ip-continue/);
  assert.match(mac, /已暂停.*停用时 IP 评分 41，低于 60。换 IP 后自动恢复。<.*data-ip-continue="d1">继续使用/s);
  assert.doesNotMatch(mac, /关掉 ChatGPT|还剩 <span data-exclusive-expiry/);
  assert.match(pausedCard('d1', { ...low, restart: true }), /自动恢复，没恢复就关掉 ChatGPT 再打开。/);
  const region = pausedCard('d1', { rule: 'region', text: '当前 IP 在中国大陆。换到支持的地区后自动恢复' });
  assert.doesNotMatch(region, /继续使用/);
  assert.doesNotMatch(home({ paused: { other: low } }), /继续使用/);
});

test('an account that is not covered has no after-sales, and the console shows why', () => {
  const order = { id: 'o1', cardId: 'c1', status: 'active', effect: 'exclusive', plan: 'plus', name: 'Plus', cash: 1, bonus: 0, refundedCash: 0, refundedBonus: 0, paidAt: at, endsAt: '2027-01-10T12:00:00Z', excluded: true };
  const market = { orders: [order], shop: { products: [], paused: false } }, broken = { ...card, status: 'fault' };
  const html = exclusiveHome({ cards: [broken], clock, devices: [{ id: 'd1', name: 'PC', status: 'active', exclusiveCurrentId: 'c1' }], market });
  assert.match(html, /账号被封.*不在质保内.*还剩/s);
  assert.doesNotMatch(html, /data-home-help/);
  assert.match(exclusiveHome({ cards: [broken], clock, devices: [{ id: 'd1', name: 'PC', status: 'active', exclusiveCurrentId: 'c1' }], market: { ...market, orders: [{ ...order, excluded: false }] } }), /data-home-help/);
  assert.match(orderCard(order, false, now), /被封，不在质保内/);
  assert.doesNotMatch(orderCard(order, false, now), /data-help=/);
  assert.equal(orderActions(order)[0], 'cover');
  const why = exclusionHTML({ device: 'PC', closedAt: now / 1000, waivedAt: now / 1000 - 9000, waivedIp: '8.8.8.8', waivedScore: 44, usedFrom: now / 1000 - 8000, usedTo: now / 1000 - 60, usedIp: '8.8.8.8', usedScore: 41, notice: 'IP 评分 44，低于 60。继续使用后，如果账号被封，不补发、不退款。' });
  assert.match(why, /被封，不在质保内.*确认继续使用.*PC.*44 分.*低分使用.*41 分.*当时的提示.*不补发、不退款/s);
  assert.equal(exclusionHTML(null), '');
});

test('a quota warning does not claim that score decisions have stopped', () => {
  const warning = notesHTML(data([], rules('observe', 'pause'), { used: 400, lookups: 'CleanIP 额度快用完' }));
  assert.match(warning, /额度快用完/);
  assert.doesNotMatch(warning, /暂时不判断/);
  assert.match(notesHTML(data([], rules(), { used: 500, lookups: 'CleanIP 额度已用完' })), /评分规则暂时不判断/);
});

test('address headings use only numeric percentages, as in the overview', () => {
  const render = (score, ai, time = at) => addressHTML({ users: [], history: [], latest: {
    cleanip_score: score, scenario_scores: { ai_subscription: ai }, data_as_of: time,
  } });
  const top = render('unavailable', 'unknown').split('ip-cols')[0];
  assert.doesNotMatch(top, /unavailable|unknown/);
  assert.match(render(0, 100), />0<.*>100</s);
  assert.doesNotMatch(render(-1, 101, 1e20), /RangeError|>101<|>-1</);
});

test('a zero-score continuation survives the omitted zero in the changes response', () => {
  const html = timelineHTML(page, { changes: [{ id: 7, kind: 'continue', at: now / 1000 }] });
  assert.match(html, /评分 0，用户确认继续使用/);
});

test('a customer sees how clean the address of a computer is, as far as it is known', () => {
  const html = home({ quality: { d1: { place: '日本 东京', score: 83, grade: 'A', type: '住宅' }, other: { place: '美国', score: 9 } } });
  assert.match(html, /IP 纯净度.*83<small>A<\/small>.*日本 东京，住宅/s);
  assert.doesNotMatch(html, /美国/);
  assert.match(qualityLine({ place: '美国 洛杉矶', score: 41, low: true }), /is-warn">41<\/strong>/);
  assert.match(qualityLine({ place: '日本 东京' }), /IP 纯净度<\/span><span class="row-note">日本 东京</);
  assert.match(qualityLine({ score: 0, place: '<b>' }), />0<.*&lt;b&gt;/s);
  assert.equal(qualityLine(undefined), '');
  assert.equal(qualityLine({}), '');
});

test('a refused sign-in is no pause, and its user may go on', () => {
  const ask = { ...low, signin: true, text: '当前 IP 评分 41，低于 60。换 IP 后再上号' };
  const html = home({ paused: { d1: ask } });
  assert.match(html, /暂时不能上号<.*当前 IP 评分 41，低于 60。换 IP 后再上号。<.*data-ip-continue="d1">继续使用/s);
  assert.doesNotMatch(html, /已暂停/);
  // A computer that has no account yet, and one that uses another account.
  const second = { ...card, id: 'c2', email: 'second@example.com' };
  for (const exclusiveCurrentId of ['', 'c2']) {
    const devices = [{ id: 'd1', name: 'PC', status: 'active', online: true, exclusiveCurrentId }];
    assert.match(home({ cards: [card, second], devices, paused: { d1: ask } }), /lin@example\.com：当前 IP 评分 41.*data-ip-continue="d1"/s);
  }
  assert.doesNotMatch(home({ paused: { d1: { ...ask, cardId: 'gone' } } }), /data-ip-continue/);
});
