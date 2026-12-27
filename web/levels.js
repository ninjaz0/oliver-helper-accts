// Membership levels as the customer and the console show them. Three levels are
// three phases of the moon. Every price comes from the server.
import { esc } from './format.js';

export const yuanShort = cents => {
  const n = Math.abs(cents), rest = n % 100;
  return `¥${Math.floor(n / 100)}${rest ? `.${String(rest).padStart(2, '0')}` : ''}`;
};

const lit = ['', '<path class="moon__lit" d="M12 2a10 10 0 0 1 0 20a5.4 10 0 0 0 0-20z"/>', '<path class="moon__lit" d="M12 2a10 10 0 0 1 0 20z"/>', '<circle class="moon__lit" cx="12" cy="12" r="10"/>'];
export const moon = (rank, cls = '') => `<svg class="moon${cls && ' ' + cls}" viewBox="0 0 24 24" aria-hidden="true"><circle class="moon__dark" cx="12" cy="12" r="10"/>${lit[rank] || ''}</svg>`;

/** The level and what is missing to the next, on one line of the shop. */
export const levelLine = v => `<button type="button" class="level-line" data-levels data-key="level">${moon(v.rank)}${v.name ? `<strong>${esc(v.name)}</strong>` : ''}${
  v.next ? `<span>再消费 <span class="num">${yuanShort(v.next.need)}</span> 升到${esc(v.next.name)}</span>` : ''}<svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>`;

/** The short name of a product, unless another one would have the same. */
export function productLabel(p, products) {
  const plan = { plus: 'Plus', pro: 'Pro' }[p.plan];
  if (!plan || products.some(x => x !== p && x.plan === p.plan && x.effect === p.effect)) return p.name;
  return p.effect === 'exclusive' ? plan : p.effect === 'exclusive_renew' ? `${plan} 续费` : p.name;
}

/** What each level pays, the user's own one marked. */
export function levelTable({ level: v, products }) {
  const mine = rank => rank === v.rank ? ' is-mine' : '';
  const row = (name, cells) => `<tr><th scope="row">${esc(name)}</th>${cells.map((c, i) => `<td class="num${mine(i + 1)}">${yuanShort(c)}</td>`).join('')}</tr>`;
  return `<table class="levels"><thead><tr><td></td>${v.levels.map(l => `<th scope="col" class="levels__name${mine(l.rank)}">${moon(l.rank, 'moon--lg')}<span>${esc(l.name)}</span></th>`).join('')}</tr></thead>
    <tbody>${row('累计消费', v.levels.map(l => l.spent))}${v.products.map((x) => {
      const p = products.find(p => p.id === x.id);
      return p ? row(productLabel(p, products), x.prices) : '';
    }).join('')}</tbody></table>`;
}

/** Said once, on the first page, after a level was reached. */
export function levelUp({ level: v, products }) {
  const p = products.find(x => x.id === v.up?.productId);
  if (!p) return '';
  return `<div class="wrap"><section class="level-up" aria-label="会员等级">${moon(v.rank, 'moon--xl')}<div class="level-up__text"><strong>升到${esc(v.name)}了</strong>
      <span>${esc(productLabel(p, products))}现在 <span class="num">${yuanShort(v.up.now)}</span>，原来 <span class="num">${yuanShort(v.up.was)}</span></span></div>
    <button type="button" class="btn" data-levels>会员价</button>
    <button type="button" class="icon-btn" data-level-close aria-label="关闭"><svg class="icon" aria-hidden="true"><use href="#i-close"></use></svg></button></section></div>`;
}

/** The next thing to say about a level: reached is what is being said now. What
 * was said about another level than the present one is over, also after a refund. */
export function newsOf(reached, shop) {
  const level = shop?.level;
  if (!level) return null;
  if (reached?.shop.level.rank === level.rank) return reached;
  return level.up ? { shop, seen: false } : null;
}

/** What a price is made of, above the price itself. Nothing without a level price or
 * a coupon, which says how much it takes off. */
export const priceParts = (p, coupon) => [
  ...(p.listPrice > p.price ? [[p.listName, p.listPrice], [`${p.priceName}优惠`, p.price - p.listPrice]] : coupon ? [[p.ownName, p.price]] : []),
  ...(coupon ? [['优惠券', -coupon.off]] : [])];

// ---------- for the console ----------

/** What happens to whom when levels are opened to others: 0 nobody, 1 insiders,
 * 2 everybody. cheaper counts who pays less than while levels are closed. */
export function reachText(from, to, cheaper) {
  const count = scope => [0, cheaper.insiders, cheaper.all][scope];
  const changes = Math.abs(count(to) - count(from)), stay = Math.min(count(to), count(from));
  return `${changes} 人${to > from ? '的价格会更低' : '恢复原来的价格'}${from && to ? `，${stay} 人仍按会员价` : ''}${to ? '' : '，已有订单不变'}。`;
}

export const levelOf = (levels, u) => levels.reduce((rank, l) => u.spent >= l.spent ? Math.max(rank, l.rank) : rank, u.atLeast);

/** Who would have a lower level with these thresholds. */
export const losing = (levels, users) => users.filter(u => levelOf(levels, u) < u.rank).length;

/** A share of the normal price as a fixed one: whole yuan, or tenths below 20 yuan. */
export function discounted(price, percent, floor = 0) {
  const step = price >= 2000 ? 100 : 10;
  return Math.min(price, Math.max(floor, step, Math.floor(price * percent / 100 / step) * step));
}
