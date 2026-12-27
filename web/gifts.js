// Gift codes as the customer and the console show them.
import { esc } from './format.js';

const plans = { plus: 'Plus', pro: 'Pro' };

/** The code is behind the #, which a browser sends to nobody. */
export const giftLink = (code, origin = location.origin) => `${origin}/gift/#gift=${encodeURIComponent(code)}`;
/** What somebody forwards to a friend. */
export const giftText = (g, origin) => g.card ? `你收到一份礼物\n${giftLink(g.code, origin)}` : `送你一个 ${plans[g.plan] || g.name} 独享账号，可用 ${g.days} 天。打开链接领取：\n${giftLink(g.code, origin)}`;

/** A code by its form, or ''. The server has the last word. */
export function giftCode(text) {
  const code = String(text).toUpperCase().replace(/[\s-]/g, '');
  return /^[A-HJKMNP-Z2-9]{16}$/.test(code) ? code.match(/.{4}/g).join('-') : '';
}
/** From #redeem= or #gift=: which of them, and the code. */
export function giftFrom(hash) {
  const all = new URLSearchParams(String(hash).replace(/^#/, ''));
  for (const kind of ['redeem', 'gift']) {
    const code = giftCode(all.get(kind) || '');
    if (code) return { kind, code };
  }
  return null;
}

export const giftWhat = g => `<div class="gift-what"><strong>${esc(g.name)}</strong><span>${g.days} 天${g.waits ? '，补货后交付' : ''}</span></div>`;
export const giftStates = { open: '没兑换', disabled: '已停用', redeemed: '已兑换', returned: '已退回', refunded: '已退款' };

/** The file with the codes of a batch. The mark in front is for Excel. */
export const giftFile = (codes, origin) => '﻿' + ['礼品码,领取链接', ...codes.map(c => `${c},${giftLink(c, origin)}`)].join('\r\n') + '\r\n';
export const giftFileName = (note, now) => {
  const d = new Date(now), day = [d.getFullYear(), d.getMonth() + 1, d.getDate()].map(n => String(n).padStart(2, '0')).join('-');
  return ['礼品码', note.replace(/[\\/:*?"<>|\u0000-\u001f]/g, ' ').replace(/\s+/g, ' ').trim(), day].filter(Boolean).join(' ') + '.csv';
};
