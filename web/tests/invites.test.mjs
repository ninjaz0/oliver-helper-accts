import test from 'node:test';
import assert from 'node:assert/strict';
import { dueButton, dueText, goalBar, goalFill, goalNext, goalPage, inviteNews, inviteText, readSteps } from '../invites.js';
import { inviteFrom, inviteLink, parseYuan, yuan } from '../shop.js';

const now = new Date(2026, 11, 26, 12).getTime(), at = (m, d) => new Date(m < 12 ? 2027 : 2026, m - 1, d, 9).toISOString();
const steps = (got = 0) => [[1, 500], [3, 1000], [5, 2050], [10, 5000]].map(([need, amount], i) => ({ need, amount, ...(i < got && { got: true }) }));
const goal = (counted, got, soon = [], more = {}) => ({ steps: steps(got), counted, soon, rewards: steps().slice(0, got).reduce((n, s) => n + s.amount, 0), min: 5000, friends: [], code: 'ABC', ...more });
const invite = (g, more = {}) => ({ code: 'ABC', status: 'active', maxUses: 0, used: 0, invited: 0, pending: 0, earned: 0, rebateBp: 1000, rebateDays: 7, rebates: [], goal: g, ...more });
const parts = { now, link: code => inviteLink(code, 'https://accts.test'), yuan, panel: (title, body) => `<h2>${title}</h2>${body}` };
const page = (g, more) => goalPage(invite(g, more), parts);
const title = html => html.match(/<h1>(.*?)<\/h1>/)[1];

test('the title is the next thing to reach', () => {
  for (const [g, want] of [
    [goal(0, 0), '邀请 1 位好友，多返 5 元'],
    [goal(0, 0, [at(12, 31)]), '5 元预计 12 月 31 日发放'],
    [goal(1, 1), '再邀请 2 位，多返 10 元'],
    [goal(2, 1), '再邀请 1 位，多返 10 元'],
    [goal(1, 1, [at(12, 31)]), '再邀请 1 位，多返 10 元'],
    [goal(1, 1, [at(12, 31), at(1, 2), at(1, 5)]), '10 元预计 1 月 2 日发放'],
    [goal(2, 1, [at(12, 25)]), '10 元马上发放'],
    [goal(3, 1), '10 元马上发放'], // counted, and the reward comes with the next work of the server
    [goal(3, 2), '再邀请 2 位，多返 20.50 元'],
    [goal(12, 4), '85.50 元奖励已全部拿到'],
    [{ ...goal(3, 0), steps: [] }, '邀请好友'],
  ]) assert.equal(goalNext(g, now), want);
});

test('the bar goes on by the same width for each step, and never past the end', () => {
  assert.deepEqual([0, 1, 2, 3, 4, 5, 10, 99].map(n => goalFill(steps(), n)), [0, 25, 37.5, 50, 62.5, 75, 100, 100]);
  // What was paid keeps its number of friends, also if the steps are others now.
  const moved = [{ need: 3, amount: 1, got: true }, { need: 3, amount: 1 }, { need: 4, amount: 1 }];
  assert.ok([0, 1, 2, 3, 4, 5].map(n => goalFill(moved, n)).every((x, i, all) => Number.isFinite(x) && x >= (all[i - 1] ?? 0) && x <= 100));
  const html = goalBar({ ...goal(3, 2, [at(12, 31)]), fresh: { need: 3, amount: 1000 } });
  assert.equal(html.match(/is-got/g).length, 2);
  assert.equal(html.match(/is-fresh/g).length, 1);
  assert.equal(html.match(/，已拿到/g).length, 2);
  assert.match(html, /goal__soon" style="translate:-37.5%"><\/i><i class="goal__done" style="translate:-50%"/);
  assert.equal(goalBar({ steps: [] }), '');
});

test('what is copied opens the registration with the code', () => {
  const html = page(goal(2, 1));
  const copied = html.match(/btn--primary btn--lg" data-copy="([^"]*)"/)[1].replaceAll('&amp;', '&');
  assert.equal(copied, inviteText('https://accts.test/#invite=ABC'));
  assert.equal(inviteFrom(copied.slice(copied.indexOf('#'))), 'ABC');
  assert.match(html, /好友下单交付 7 天后计入，每次下单另返 10%。</);
  assert.match(page(goal(2, 1), { rebateDays: 0, maxUses: 5, used: 2 }), /好友下单交付后计入，每次下单另返 10%。可邀请 5 人，已用 2 人。/);
  assert.match(page(goal(10, 4)), /好友下单返 10%，交付 7 天后到账。/);
});

test('without a code that works nothing can be copied, and it says why', () => {
  const none = { code: undefined };
  for (const [more, v, want, note] of [
    [none, { code: undefined }, '还没有邀请码', /第一次买的账号交付后自动获得.*data-go="shop"/s],
    [{ ...none, served: true }, { code: undefined }, '还没有邀请码', /请联系管理员开通。/],
    [none, { status: 'disabled' }, '邀请码已停用', /请联系管理员。/],
    [none, { maxUses: 3, used: 3 }, '邀请名额已用完', /请联系管理员。/],
    [none, {}, '邀请码已过期', /请联系管理员。/],
    [{ ...none, fresh: { need: 1, amount: 500 } }, { status: 'disabled' }, '邀请满 1 位，获得 5 元奖励', /邀请码已停用，请联系管理员。/],
  ]) {
    const html = page(goal(1, 1, [], more), v);
    assert.equal(title(html), want);
    assert.match(html, note);
    assert.doesNotMatch(html, /data-copy/);
    assert.equal(html.includes('data-go'), note.source.includes('data-go'), want);
  }
});

test('friends are listed with what is known of them, names escaped', () => {
  const friends = ['counted', 'soon', 'small', 'other', 'queued', 'refunded', 'none', 'later'].map(state => ({ name: '<***', state, pending: 0, paid: 0, ...(state === 'soon' && { at: at(1, 2), pending: 990 }), ...(state === 'counted' && { paid: 1880 }) }));
  const html = page(goal(1, 1, [at(1, 2)], { friends }), { invited: 8, earned: 1880, pending: 990 });
  for (const text of ['已计入', '1 月 2 日计入', '实付不到 ¥50', '这单不计入', '还没交付', '已退款', '还没下单', '¥9.90', '¥18.80']) assert.ok(html.includes(text), text);
  assert.match(html, /累计到账<\/span><span class="stat__value num">¥23\.80/);
  assert.doesNotMatch(html, /<\*|undefined|NaN/);
  assert.doesNotMatch(page(goal(0, 0)), /stats/, 'nothing to count yet');
});

test('a reward that has just come is said first, with the next one below', () => {
  const html = page(goal(3, 2, [], { fresh: { need: 3, amount: 1500 } }));
  assert.equal(title(html), '邀请满 3 位，获得 15 元奖励');
  assert.match(html, /再邀请 2 位，多返 20.50 元/);
  assert.match(inviteNews({ kind: 'got', need: 3, amount: 1500 }), /邀请满 3 位，获得 15 元奖励.*看看/s);
  assert.match(inviteNews({ kind: 'near', need: 5, amount: 2000 }), /再邀请 1 位，多返 20 元.*去邀请/s);
  for (const n of [undefined, null, {}, { kind: 'else' }]) assert.equal(inviteNews(n), '');
});

test('steps are read as typed, an empty line says 0', () => {
  const read = lines => readSteps(lines, parseYuan);
  assert.deepEqual(read([['1', '5'], ['', ' '], ['5', '20.5'], ['', '']]), [{ need: 1, amount: 500 }, { need: 0, amount: 0 }, { need: 5, amount: 2050 }, { need: 0, amount: 0 }]);
  for (const [lines, want] of [
    [[['1', '']], /第 1 档的奖励/], [[['', '5']], /第 1 档的人数/], [[['0', '5']], /人数/], [[['1.5', '5']], /人数/], [[['x', '5']], /人数/], [[['1001', '5']], /人数/],
    [[['1', '0']], /奖励/], [[['1', '-1']], /奖励/], [[['1', '1.234']], /奖励/], [[['1', '1000.01']], /奖励/],
    [[['3', '5'], ['', ''], ['3', '6']], /第 3 档的人数须比上一档多/],
  ]) assert.throws(() => read(lines), want);
  assert.equal(dueText({ people: 0, amount: 0 }), '');
  assert.equal(dueText({ people: 3, amount: 2500 }), '保存后马上发给 3 人，共 ¥25.00');
  assert.equal(dueButton({ people: 3, amount: 2500 }), '保存并发放 ¥25.00');
  assert.equal(dueButton({ people: 0, amount: 0 }), '保存');
});
