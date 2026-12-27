// Rewards for inviting friends, as the customer and the console show them. Who
// counts, what was paid and what comes next is all said by the server.
import { esc } from './format.js';
import { yuanShort } from './levels.js';

const money = cents => yuanShort(cents).slice(1);
const dayText = iso => { const d = new Date(iso); return `${d.getMonth() + 1} 月 ${d.getDate()} 日`; };
const check = '<svg class="icon" aria-hidden="true"><use href="#i-check"></use></svg>';

/** What somebody forwards to a friend. link is the same as in the usage card. */
export const inviteText = link => `我在用 Oliver ACCTS 的 ChatGPT 独享账号，用这个链接注册：\n${link}`;

/** Said once. It may have settled a debt, so it does not say that the balance has grown. */
const reached = n => `邀请满 ${n.need} 位，获得 ${money(n.amount)} 元奖励`;

/** The next reward: how many friends are missing, or when it arrives. */
export function goalNext(g, now) {
  const next = g.steps.find(s => !s.got);
  if (!next) return g.steps.length ? `${money(g.rewards)} 元奖励已全部拿到` : '邀请好友';
  const missing = next.need - g.counted, amount = `${money(next.amount)} 元`;
  if (missing > g.soon.length) return `${g.counted || g.soon.length ? '再邀请' : '邀请'} ${missing - g.soon.length} 位${g.counted || g.soon.length ? '' : '好友'}，多返 ${amount}`;
  const at = g.soon[missing - 1];
  return at && Date.parse(at) > now ? `${amount}预计 ${dayText(at)}发放` : `${amount}马上发放`;
}

/** How far so many friends come, in percent. Every step is as wide as the others,
 * so the first ones stay within reach. */
export function goalFill(steps, friends) {
  let from = 0;
  for (const [i, s] of steps.entries()) {
    if (friends < s.need) return (i + (friends - from) / (s.need - from)) / steps.length * 100;
    from = s.need;
  }
  return 100;
}

export function goalBar(g) {
  if (!g.steps.length) return '';
  return `<div class="goal" data-key="goal"><div class="goal__track" aria-hidden="true"><i class="goal__soon" style="translate:${goalFill(g.steps, g.counted + g.soon.length) - 100}%"></i><i class="goal__done" style="translate:${goalFill(g.steps, g.counted) - 100}%"></i></div>
    <ol>${g.steps.map(s => `<li class="goal__step${s.got ? ' is-got' : ''}${s.got && s.need === g.fresh?.need ? ' is-fresh' : ''}"><span class="goal__dot">${s.got ? check : ''}</span><strong class="num">${money(s.amount)} 元</strong><span class="num">满 ${s.need} 位</span>${s.got ? '<span class="sr-only">，已拿到</span>' : ''}</li>`).join('')}</ol></div>`;
}

const friendText = {
  counted: () => '<span class="is-fine">已计入</span>',
  soon: (f, g, now) => Date.parse(f.at) > now ? `${dayText(f.at)}计入` : '马上计入',
  small: (f, g) => `<span class="row-note">实付不到 ${yuanShort(g.min)}</span>`,
  other: () => '<span class="row-note">这单不计入</span>',
  gift: () => '<span class="row-note">礼品不计入</span>', // comes with gift codes
  queued: () => '<span class="row-note">还没交付</span>',
  refunded: () => '<span class="row-note">已退款</span>',
  none: () => '<span class="row-note">还没下单</span>',
};

/** Why nobody can sign up with the code now, or nothing. */
function problem(v, g) {
  if (g.code) return null;
  if (!v.code) return ['还没有邀请码', g.served ? '请联系管理员开通。' : '第一次买的账号交付后自动获得'];
  return [v.status !== 'active' ? '邀请码已停用' : v.maxUses && v.used >= v.maxUses ? '邀请名额已用完' : '邀请码已过期', '请联系管理员。'];
}

/** The page about invitations while rewards are open. parts has what all pages share. */
export function goalPage(v, { now, link, yuan, panel }) {
  const g = v.goal, wrong = problem(v, g), ready = !wrong, more = g.steps.some(s => !s.got);
  const [title, note] = g.fresh ? [reached(g.fresh), wrong ? `${wrong[0]}，${wrong[1]}` : more ? goalNext(g, now) : ''] : wrong || [goalNext(g, now), ''];
  const wait = v.rebateDays ? `交付 ${v.rebateDays} 天后` : '交付后', limit = v.maxUses ? `可邀请 ${v.maxUses} 人，已用 ${v.used} 人。` : '';
  return `<div class="band"><div class="wrap lead lead--goal"><h1>${esc(title)}</h1>${note ? `<p class="lead__note">${esc(note)}</p>` : ''}
      ${goalBar(g)}
      ${ready ? `<div class="lead__do"><button type="button" class="btn btn--primary btn--lg" data-copy="${esc(inviteText(link(g.code)))}">复制邀请链接</button><button type="button" class="btn btn--lg goal__code" data-copy="${esc(g.code)}" aria-label="复制邀请码 ${esc(g.code)}"><span class="mono" id="invite-code">${esc(g.code)}</span><svg class="icon" aria-hidden="true"><use href="#i-copy"></use></svg></button></div>
      <p class="lead__note">${more ? `好友下单${wait}计入，每次下单另返 ${v.rebateBp / 100}%。` : `好友下单返 ${v.rebateBp / 100}%，${wait}到账。`}${limit}</p>`
      : v.code || g.served ? '' : '<div class="lead__do"><button type="button" class="btn btn--primary btn--lg" data-go="shop">去商店</button></div>'}</div></div>
    ${v.invited || v.earned || g.rewards ? `<div class="wrap home"><section class="stats" data-key="sums"><div class="stat"><span class="stat__label">已邀请</span><span class="stat__value num">${v.invited} 人</span></div>
      <div class="stat"><span class="stat__label">待到账</span><span class="stat__value num">${yuan(v.pending)}</span></div><div class="stat"><span class="stat__label">累计到账</span><span class="stat__value num">${yuan(v.earned + g.rewards)}</span></div></section>
      ${g.friends.length ? panel('好友', `<div class="table-wrap"><table class="table-rows"><thead><tr><th>好友</th><th>进度</th><th>待到账</th><th>已返</th></tr></thead><tbody>${g.friends.map(f =>
        `<tr><td class="cell-main">${esc(f.name)}</td><td>${(friendText[f.state] || (() => '—'))(f, g, now)}</td><td class="num">${f.pending ? yuan(f.pending) : '—'}</td><td class="num">${f.paid ? yuan(f.paid) : '—'}</td></tr>`).join('')}</tbody></table></div>`) : ''}</div>` : ''}`;
}

/** Said on the first page: a step was reached, or one friend is missing to it. */
export function inviteNews(n) {
  if (n?.kind !== 'got' && n?.kind !== 'near') return '';
  const got = n.kind === 'got';
  return `<div class="wrap"><section class="level-up coupon-news invite-news" aria-label="邀请奖励">${got ? `<span class="goal__dot is-got">${check}</span>` : ''}<div class="level-up__text"><strong>${got ? reached(n) : `再邀请 1 位，多返 ${money(n.amount)} 元`}</strong></div>
    <button type="button" class="btn" data-invite-go>${got ? '看看' : '去邀请'}</button>
    <button type="button" class="icon-btn" data-invite-close aria-label="关闭"><svg class="icon" aria-hidden="true"><use href="#i-close"></use></svg></button></section></div>`;
}

// ---------- for the console ----------

/** What saving pays at once, and the button that does it. */
export const dueText = due => due.people ? `保存后马上发给 ${due.people} 人，共 ¥${(due.amount / 100).toFixed(2)}` : '';
export const dueButton = due => due.people ? `保存并发放 ¥${(due.amount / 100).toFixed(2)}` : '保存';

/** Steps as they were typed, need and amount as text, amounts read by parse. An
 * empty line is a step that is not used and says 0 to the server. */
export function readSteps(lines, parse) {
  let last = 0;
  return lines.map(([need, amount], i) => {
    if (!need.trim() && !amount.trim()) return { need: 0, amount: 0 };
    const n = Number(need), pays = parse(amount);
    if (!need.trim() || !Number.isInteger(n) || n < 1 || n > 1000) throw new Error(`第 ${i + 1} 档的人数须为 1 至 1000`);
    if (!(pays >= 1 && pays <= 100000)) throw new Error(`第 ${i + 1} 档的奖励须为 0.01 至 1000 元`);
    if (n <= last) throw new Error(`第 ${i + 1} 档的人数须比上一档多`);
    last = n;
    return { need: n, amount: pays };
  });
}
