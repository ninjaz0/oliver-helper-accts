import assert from 'node:assert/strict';
import { test } from 'node:test';
import { clockText, guestPage, joinCard, missing, seats, teamFrom, teamLine, teamLink, teamList, teamOffer, teamPage, teamParts, teamText, tickTeams } from '../teams.js';
import { productCard, purchaseNote } from '../shop.js';

const code = 'K7QM3XRD9FWT', origin = 'https://accts.example.com', now = Date.parse('2026-12-27T00:00:00Z');
const team = { id: 'team_1', code, productId: 'p', name: 'Plus 独享账号', plan: 'plus', days: 28, price: 6100, need: 3, status: 'waiting', endsAt: '2026-12-27T14:36:05Z', at: '2026-12-26T15:00:00Z',
  people: [{ name: '小林', me: true }, { name: '阿' }], in: true, started: true };
const guest = { ...team, in: undefined, started: undefined, people: [{ name: '小' }, { name: '阿' }], own: 6800, deal: { price: 6100, need: 3, base: 6800, baseName: '普通价' } };
const page = (t, more) => teamPage(t, { now, ...more });
const text = html => html.replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ');

test('the link has its code where no server sees it, and nothing else is taken for one', () => {
  assert.equal(teamLink(code, origin), `${origin}/#group=${code}`);
  assert.equal(teamFrom('#group=' + code.toLowerCase()), code);
  for (const hash of ['', '#', '#invite=' + code, '#group=', '#group=<script>', '#group=' + code + 'A', '#group=K7QM3XRD9FW0']) assert.equal(teamFrom(hash), '');
  assert.equal(teamText(team, origin), `一起买 Plus 独享账号，28 天，3 人拼团每人 ¥61，还差 1 人：\n${origin}/#group=${code}`);
});

test('the clock counts down to the second and says when it is over', () => {
  assert.deepEqual([0, 999, 1000, 60000, 71 * 3600000 + 1, -5].map(clockText), ['00:00:00', '00:00:01', '00:00:01', '00:01:00', '71:00:01', '00:00:00']);
  const el = { dataset: { ends: new Date(now + 2000).toISOString() }, textContent: '00:00:02' }, root = { querySelectorAll: () => [el] };
  assert.equal(tickTeams(root, now), false);
  assert.equal(tickTeams(root, now + 1000), false);
  assert.equal(el.textContent, '00:00:01');
  assert.equal(tickTeams(root, now + 2000), true);
  assert.equal(tickTeams(root, now + 3000), true, 'until it is drawn anew');
});

test('there is a circle for each place, and others are only known by a letter', () => {
  const html = seats(team);
  assert.equal(html.match(/<li/g).length, 3);
  assert.equal(html.match(/seat--free/g).length, 1);
  assert.match(html, /aria-label="3 人团，已有 2 人"/);
  assert.match(text(html), /小 你 阿 朋友 空位/);
  assert.equal(missing(team), 1);
  assert.doesNotMatch(seats({ ...team, people: [{ name: '<b>' }] }), /<b>/);
});

test('each state of a team says one thing and offers what can be done', () => {
  assert.match(text(page(team)), /还差 1 人 剩 14:36:05 ，没凑够自动退回 ¥61 .*退出拼团.*每人各得一个独享账号，各付 ¥61/);
  const outside = page(guest);
  assert.match(outside, /data-team-join>参团 ¥61/);
  assert.doesNotMatch(outside, /data-team-share|data-team-leave|朋友</);
  const cheaper = page({ ...guest, own: 6000, deal: undefined });
  assert.match(text(cheaper), /你的价格更低，不用拼团 购买 ¥60/);
  assert.doesNotMatch(cheaper, /data-team-join/);
  // Nobody is invited any more once the time is up, whether or not the server knows it.
  for (const late of [{ ...team, closing: true }, { ...team, endsAt: new Date(now).toISOString() }]) {
    assert.match(text(page(late)), /时间到了 正在确认结果/);
    for (const html of [page(late), page({ ...guest, ...late, in: undefined, deal: guest.deal }), teamList([late], now), teamLine(late, now), teamOffer({ id: 'p' }, [late], now), guestPage(late, { now })]) {
      assert.match(html, /正在确认结果/);
      assert.doesNotMatch(html, /data-ends|data-team-share|data-team-join|data-guest="register"/);
    }
    // Whoever does not want to wait can always have the money back.
    assert.match(page(late), /data-team-leave>退出拼团/);
    assert.doesNotMatch(page({ ...guest, ...late, in: undefined }), /data-team-leave/);
  }

  const done = { ...team, status: 'done', order: 'ord_1' };
  assert.match(text(page(done, { order: { status: 'active', cardEmail: 'a@example.com' } })), /拼成了 你的账号 a@example\.com 去使用/);
  assert.match(text(page(done, { order: { status: 'queued', ahead: 2 } })), /拼成了 补货后交付，前面还有 2 单 看订单/);
  assert.match(text(page(done)), /拼成了 看订单/);
  assert.match(text(page({ ...guest, status: 'done' }, { paid: 6100 })), /这个团满了 你付的 ¥61 在余额里 自己开一团 单独买 ¥68/);
  assert.doesNotMatch(page({ ...guest, status: 'done' }), /在余额里/);
  assert.match(text(page({ ...guest, status: 'failed' })), /这个团结束了/);
  assert.match(text(page({ ...team, status: 'failed', own: 6800 })), /没拼成 ¥61 已退回余额 再开一团 单独买 ¥68/);
  assert.match(text(page({ ...team, status: 'failed', ended: true })), /拼团已结束 ¥61 已退回余额/);
  // Not for sale any more: nothing to compare it with, but the team goes on.
  assert.doesNotMatch(page({ ...guest, own: undefined, status: 'done' }), /单独买/);
});

test('somebody without an account sees what they get before any form', () => {
  const v = { ...guest, own: undefined, deal: undefined, list: 6800 };
  assert.match(text(guestPage(v, { now })), /朋友邀请你一起买 Plus 你自己的独享账号，用 28 天 ¥61 普通价 ¥68 3 人拼团价 小 阿 还差 1 人 剩 14:36:05 注册并参团 已有账号，登录 没凑够 3 人，¥61 全额退回余额/);
  const chat = guestPage(v, { now, inWeChat: true });
  assert.match(chat, /在浏览器打开/);
  assert.doesNotMatch(chat, /data-guest="register"/);
  for (const [status, says] of [['done', '已经满了'], ['failed', '已经结束']]) {
    const over = guestPage({ ...v, status }, { now });
    assert.match(over, new RegExp(says));
    assert.doesNotMatch(over, /data-guest="register"|data-ends/);
  }
  assert.doesNotMatch(guestPage({ ...v, list: undefined }, { now }), /普通价/);
  assert.match(text(joinCard(v)), /Plus 独享账号 28 天，还差 1 人 ¥61/);
});

test('the list says what became of every team', () => {
  const html = teamList([team, { ...team, id: '2', status: 'done', order: 'o' }, { ...team, id: '3', status: 'failed' }, { ...team, id: '4', left: true, in: undefined }], now, [{ id: 'o', status: 'queued' }]);
  assert.match(text(html), /还差 1 人 剩 14:36:05.*拼成了，等补货.*没拼成 已退回余额.*已退出 已退回余额/);
  assert.equal(html.match(/data-team-share/g).length, 1);
  assert.match(teamList([], now), /还没有拼团/);
});

test('a product offers a team, or leads to the one that waits', () => {
  const p = { id: 'p', name: 'Plus 独享账号', effect: 'exclusive', plan: 'plus', days: 28, price: 6800, stock: 1, allowQueue: true, team: { price: 6100, need: 3, hours: 24, base: 6800, baseName: '普通价' } };
  assert.match(text(productCard(p, {}, [])), /3 人拼团 ¥61/);
  assert.match(teamOffer(p, [team]), new RegExp(`data-team="${code}"[^]*拼团还差 1 人`));
  assert.doesNotMatch(productCard(p, { paused: true }, []), /拼团/);
  // Without teams the card is what it was, with gifts and without.
  const { team: _, ...plain } = p;
  for (const shop of [{}, { gifts: true }]) assert.doesNotMatch(productCard(plain, shop, []), /offer|拼团/);
  assert.equal(teamLine(undefined, now), '');
  assert.match(text(teamLine(team, now)), /Plus 拼团还差 1 人 剩 14:36:05 复制链接 我的拼团/);
  assert.doesNotMatch(teamLine({ ...team, closing: true }, now), /data-ends|data-team-share/);
  assert.deepEqual(teamParts(p.team), [['普通价', 6800], ['拼团优惠', -700]]);
  assert.deepEqual(teamParts({ price: 6100 }), [], 'whoever must not learn the normal price');
});

test('a payment for a team says so', () => {
  const t = (status, reason) => ({ status: 'paid', purchase: { name: 'Plus', team: code, status, reason } });
  assert.equal(purchaseNote(t('placed')), '已参加「Plus」的拼团');
  assert.equal(purchaseNote(t('waiting')), '正在拼团「Plus」');
  assert.equal(purchaseNote(t('failed', '这个团已经满了')), '未能拼团「Plus」：这个团已经满了。款项在充值余额中');
  assert.equal(purchaseNote({ status: 'pending', purchase: { name: 'Plus', status: 'waiting' } }), '用于购买「Plus」');
});
