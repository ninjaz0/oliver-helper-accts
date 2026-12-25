// shop.js — the shop page of the settings window (docs/shop/client.md).
// Amounts are whole cents and come from the server, which checks them again. The
// page keeps nothing: what is paid or under way is asked for each time.
import { h, fill, btn, icon, spinner, brand, call, openModal, preserveFocus } from './ui.js';
import { termLeft } from './exclusive.js';
import { qrMatrix } from './qr.js';

const POLL_MS = 3000;
const CHECK_EVERY = 10; // of these, ask the provider as well
const CHECKING_MS = 5000;
const OFFLINE = '网络已断开，恢复后自动核对';
const SETTLE_MS = 60000; // somebody may still be paying when the time is over
const DAY = 86400000;

export function yuan(cents) {
  const n = Math.abs(cents);
  return `${cents < 0 ? '-' : ''}¥${Math.floor(n / 100)}.${String(n % 100).padStart(2, '0')}`;
}

/** Whole cents from what somebody typed, or NaN. Never through a float. */
export function parseYuan(text) {
  const m = /^(\d{1,7})(?:\.(\d{1,2}))?$/.exec(String(text).trim());
  return m ? Number(m[1]) * 100 + Number((m[2] || '').padEnd(2, '0')) : NaN;
}

const pad2 = (n) => String(n).padStart(2, '0');
const when = (iso) => {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? '' : `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
};
const planName = (plan) => ({ plus: 'Plus', pro: 'Pro' }[plan] || '');

export const renewalOf = (order, shop) => order.status === 'active' && !order.renewalId && order.effect !== 'manual'
  ? shop.products.find((p) => p.effect === 'exclusive_renew' && p.plan === order.plan) : undefined;

/** The orders worth a line, and what it says: what ends first, then what is
 * still to come. A renewal that waits is told on the order before it. */
export function orderLines(shop, now) {
  return shop.orders.filter((o) => !(o.pending && shop.orders.some((x) => x.id === o.parentId))).map((o) => {
    const card = o.effect !== 'manual';
    const title = card && o.cardEmail || o.name;
    const next = shop.orders.find((x) => x.id === o.renewalId);
    let text = '', left = '', soon = false;
    if (o.excluded) text = '被封，不在质保内';
    else if (o.status === 'aftersale') text = '售后中';
    else if (o.pending) text = `${when(o.renewsAt)} 换新账号`;
    else if (o.status === 'queued') text = !card ? '等待处理' : o.ahead ? `排队中 · 前面 ${o.ahead} 单` : '排队中 · 下一个';
    else if (o.renewalId) text = `${planName(o.plan)} · ${when(next?.renewsAt || o.endsAt)} 换新账号`;
    else {
      const ends = Date.parse(o.endsAt);
      text = `${planName(o.plan)} · ${when(o.endsAt)} 到期`;
      left = termLeft(o.endsAt, now);
      soon = ends - now <= 3 * DAY;
    }
    return { order: o, title, text, left, soon, renew: Date.parse(o.endsAt) > now ? renewalOf(o, shop) : undefined };
  }).sort((a, b) => (Date.parse(a.order.endsAt) || Infinity) - (Date.parse(b.order.endsAt) || Infinity) || 0);
}

export function productLine(p) {
  const limit = p.maxPerUser ? ` · 每人限购 ${p.maxPerUser} 件` : '';
  if (p.effect === 'manual') return { text: '人工服务' + limit, can: true };
  return { text: `${p.days} 天 · ${p.stock ? '有货' : p.allowQueue ? '补货后交付' : '暂时无货'}${limit}`, can: p.stock > 0 || p.allowQueue };
}

/** What became of an order, for the window after a payment. */
export function outcome(o) {
  if (o.effect === 'exclusive_renew' && (o.pending || o.status === 'queued')) return { title: '续费成功', text: o.renewsAt ? `${when(o.renewsAt)} 换新账号` : '' };
  if (o.status === 'queued') return o.effect === 'manual' ? { title: '已付款，等待处理', wait: true } :
    { title: '已付款，正在排队', text: o.ahead ? `前面 ${o.ahead} 单` : '下一个', wait: true };
  return { title: o.effect === 'exclusive_renew' ? '续费成功' : '购买成功', text: o.cardEmail ? `${planName(o.plan)} · ${o.days} 天` : '', email: o.cardEmail, ready: !!o.cardEmail };
}

/** Why what the user has clicked on is not there any more, or ''. */
function changed(product, order, was, now) {
  const p = now.products.find((x) => x.id === product);
  // Without a page to compare with, the window that opens is the first to say it.
  const old = was ? was.products.find((x) => x.id === product) : p;
  if (!p || !old || p.version !== old.version || p.price !== old.price) return '商品有变动，请重新选择';
  if (order) {
    const o = now.orders.find((x) => x.id === order);
    return o && renewalOf(o, now)?.id === product ? '' : '订单有变动，请重新选择';
  }
  return productLine(p).can ? '' : '商品有变动，请重新选择';
}

/**
 * createShop({root, actions, notices, now, shown, useCard}) — root is the page,
 * actions the right side of the title. shown() says that the page is on screen,
 * useCard(email) leads to the account that was bought.
 */
export function createShop({ root, actions, notices, now, shown, useCard }) {
  let shop = null, problem = '', checking = false, loading = false, awaited = false;
  let turn = 0, later, wanted = '';
  let modal = null; // {api, no, end}: one window at a time
  let user = 0; // whoever is signed in now
  const told = new Set(); // payments whose money was on screen, in case the core does not hear of it

  /** Why a try led nowhere. The next one makes that old news. */
  let tries = 0, opening = ''; // the button that waits for its window
  const refuse = (text) => { const mine = tries; notices.error(text, { until: () => tries !== mine, first: true }); };

  // ---------- reading ----------

  /** Reads everything again. What was read before is not shown if that fails. */
  async function load() {
    const mine = ++turn;
    clearTimeout(later);
    loading = true;
    draw();
    let r;
    const who = user;
    try { r = await call('shop_get'); } catch (e) { r = { error: { text: e.message } }; }
    if (who !== user) return null;
    // The core says what came of a request only once, so that counts even if the
    // page is being read again by now.
    // An earlier code may have been paid while its successor never got through.
    // Then nothing is known about money yet, and what is found is told as such.
    if (r.ended && !r.again) notices.info(`上次${r.topupOnly ? '充值' : '购买'}没有完成${r.others ? '' : '，没有扣款'}`, { tone: 'info', wait: true });
    else if (r.order) notices.info(`已购买「${r.order.name}」`, { wait: true });
    if (mine !== turn) return null;
    loading = false;
    checking = r.checking && (r.topupOnly ? '充值' : '购买');
    if (r.error || !r.products) {
      shop = null;
      problem = r.error?.text || '暂时读取不到商店，请重试';
    } else {
      problem = '';
      shop = { ...r, orders: r.orders || [] };
      awaited = !!r.pending;
    }
    if (checking) later = setTimeout(() => { if (shown()) load(); }, CHECKING_MS);
    // Money may come from the browser, also after the server could not be reached
    // for a while. A window that is open looks after itself.
    else if (awaited && !r.error?.code) later = setTimeout(() => { if (shown() && !modal) load(); }, CHECKING_MS);
    draw();
    for (const p of r.results || []) if (modal?.no !== p.no) {
      if (told.has(p.no)) heard(p.no);
      else notices.info(`充值成功 ${yuan(p.amount)}`, { id: 'paid:' + p.no, wait: true, onShown: () => heard(p.no) });
    }
    if (wanted && !checking && shown()) {
      const o = shop?.orders.find((x) => x.id === wanted), p = o && renewalOf(o, shop);
      wanted = '';
      if (p && !shop.paused && !modal) buy(shop, p, o);
    }
    return shop;
  }

  /** What is missing depends on the balance, so that is read again before a
   * window opens. next gets what was just read, and what was on screen when the
   * user clicked. The page can be clicked while it is being read: this read takes
   * the place of that one. */
  async function start(key, next) {
    if (checking || modal) return;
    tries++;
    notices.onChange?.(); // what the last try has said goes at once
    // The core may still wait for the answer to a request whose window was closed.
    const held = document.activeElement?.dataset?.fkey === key;
    const mine = tries, slow = setTimeout(() => { if (mine === tries && loading) { opening = key; draw(); } }, 300);
    const was = shop, fresh = await load();
    clearTimeout(slow);
    if (opening && mine === tries) {
      opening = '';
      draw();
      // While it waited it could not have the focus, and that comes back to it
      // when the window closes.
      const lost = !document.activeElement || document.activeElement === document.body;
      if (held && lost) for (const part of [actions, root]) part.querySelector(`[data-fkey="${CSS.escape(key)}"]`)?.focus({ preventScroll: true });
    }
    if (fresh && !modal && shown() && !checking && !fresh.paused) next(fresh, was);
  }

  const choose = (product, order) => start(order ? 'renew:' + order : 'buy:' + product, (fresh, was) => {
    const reason = changed(product, order, was, fresh);
    if (reason) { refuse(reason); return; }
    buy(fresh, fresh.products.find((x) => x.id === product), order && fresh.orders.find((x) => x.id === order));
  });

  const heard = (no) => { told.add(no); call('shop_seen', { no }).catch(() => {}); };

  // ---------- the page ----------

  const row = (key, title, text, ...end) => h('div', { class: 'row setting-row shop-row', role: 'listitem', dataset: { key } },
    h('div', { class: 'setting-row__text' }, h('div', { class: 'setting-row__title ellipsis', title }, title), h('div', { class: 'setting-row__desc num' }, text)),
    h('div', { class: 'setting-row__end' }, ...end));
  const tile = (key, title, text, price, buy) => h('div', { class: 'card shop-tile', role: 'listitem', dataset: { key } },
    h('div', { class: 'shop-tile__title', title }, title), h('div', { class: 'shop-tile__text num' }, text), h('div', { class: 'shop-price' }, price), buy);
  const section = (title, items, cls = 'card') => h('div', { class: 'section' }, h('div', { class: 'section-h' }, h('span', null, title)),
    h('div', { class: cls, role: 'list', 'aria-label': title }, ...items));

  const waiting = (fkey) => ({ fkey, busy: opening === fkey, busyLabel: '请稍候…' });

  function header() {
    preserveFocus(actions, () => fill(actions, shop ? [
      h('span', { class: 'shop-balance' }, '余额', h('strong', null, yuan(shop.balance))),
      shop.canTopup ? btn({ label: '充值', variant: 'secondary', size: 'sm', ...waiting('shop:topup'), disabled: shop.paused || checking, onClick: () => start('shop:topup', (fresh) => topup(fresh)) }) : null,
    ] : null));
  }

  function draw() {
    if (!shown()) return;
    header();
    preserveFocus(root, () => fill(root, ...body()));
  }

  function body() {
    const nodes = [];
    if (checking) nodes.push(h('div', { class: 'notice notice--info', role: 'status' }, spinner(), h('div', { class: 'notice__body' }, `正在核对上一次${checking}，完成后可以继续`)));
    if (!shop) {
      if (problem && !checking) nodes.push(h('div', { class: 'card empty-state', role: 'alert' }, h('div', { class: 'empty-state__title' }, problem),
        btn({ label: '重试', variant: 'secondary', size: 'sm', fkey: 'shop:retry', busy: loading, busyLabel: '读取中…', onClick: () => load() })));
      else if (!checking) nodes.push(h('div', { class: 'pop-loading', 'aria-label': '正在加载' }, spinner()));
      return nodes;
    }
    if (shop.paused) nodes.push(h('div', { class: 'notice notice--info', role: 'status' }, icon('info', 'notice__icon'), h('div', { class: 'notice__body' }, '商店维护中，暂时不能购买和充值')));
    const locked = shop.paused || checking;
    const lines = orderLines(shop, now());
    if (lines.length) {
      nodes.push(section('我的账号', lines.map((l) => row(l.order.id, l.title, l.text,
        l.left ? h('span', { class: 'shop-left num' + (l.soon ? ' is-warn' : '') }, l.left) : null,
        l.renew ? btn({ label: '续费', variant: l.soon ? 'primary' : 'secondary', size: 'sm', ...waiting('renew:' + l.order.id), disabled: locked,
          onClick: () => choose(l.renew.id, l.order.id) }) : null))));
    }
    const products = shop.products.filter((p) => p.effect !== 'exclusive_renew');
    if (products.length) {
      nodes.push(section('购买', products.map((p) => {
        const l = productLine(p);
        return tile(p.id, p.name, l.text, yuan(p.price),
          btn({ label: '购买', variant: 'secondary', size: 'sm', ...waiting('buy:' + p.id), disabled: locked || !l.can, onClick: () => choose(p.id) }));
      }), 'shop-tiles'));
    } else if (!lines.length) nodes.push(h('div', { class: 'card empty-state' }, h('div', { class: 'empty-state__title' }, '暂无商品')));
    return nodes;
  }

  // ---------- windows ----------

  const title = (text) => h('h2', { class: 'modal__title', id: 'shop-title' }, text);
  const line = (name, value, total) => h('div', { class: total ? 'is-total' : null }, h('dt', null, name), h('dd', null, value));

  /** Opens a window, or puts something else into the one that is open. */
  function dialog(cls, nodes, { no = '', end } = {}) {
    modal?.end?.();
    if (!modal) {
      const api = openModal({ role: 'dialog', labelledby: 'shop-title', onCancel: () => { if (!modal?.busy) close(true); } });
      modal = { api };
    }
    // Reuse the native dialog, but replies belong to just one step in it.
    modal = { api: modal.api, no, end, busy: false };
    modal.api.dialog.className = 'modal' + (cls ? ' ' + cls : '');
    fill(modal.api.dialog, ...nodes);
    return modal;
  }

  function close(read) {
    if (!modal) return;
    const old = modal;
    modal = null;
    old.end?.();
    for (const input of old.api.dialog.querySelectorAll('input')) input.value = '';
    old.api.close();
    if (read && shown()) load();
  }

  /** The buttons of a form, one of which sends it. Nothing can be sent twice. */
  function form(cls, nodes, label, busyLabel, send, focus) {
    const error = h('div', { class: 'shop-error', role: 'alert' });
    const ok = btn({ label, variant: 'primary', onClick: submit });
    const cancel = btn({ label: '取消', variant: 'secondary', onClick: () => close(true) });
    const m = dialog(cls, [...nodes, error, h('div', { class: 'modal__btns' }, cancel, ok)]);
    const say = (text, field) => {
      error.textContent = text || '';
      for (const i of m.api.dialog.querySelectorAll('input')) i.classList.toggle('is-invalid', !!text && i === field);
      if (text) (field || ok).focus();
    };
    m.api.presses.opened();
    async function submit(e) {
      if (m.busy || modal !== m || !m.api.presses.deliberate(e)) return;
      say('');
      const controls = [...m.api.dialog.querySelectorAll('input,button')];
      m.busy = true;
      const width = ok.offsetWidth;
      controls.forEach((c) => { c.disabled = true; });
      ok.style.minWidth = width + 'px';
      ok.classList.add('is-busy');
      fill(ok, spinner(), busyLabel);
      try { await send(say); } catch (e) { if (modal === m) say(e.message); } finally {
        m.busy = false;
        if (modal === m && ok.isConnected) {
          controls.forEach((c) => { c.disabled = false; });
          ok.classList.remove('is-busy');
          fill(ok, label);
          m.api.dialog.querySelector('.is-invalid')?.focus();
        }
      }
    }
    m.api.dialog.onkeydown = (e) => {
      if (e.key === 'Enter' && !e.isComposing && e.target.tagName === 'INPUT') { e.preventDefault(); submit(e); }
    };
    (focus || ok).focus();
    return say;
  }

  /** From the balance. What is missing is topped up first, then the user buys. All
   * that the server compares is on this window, also that they have got one before:
   * they may have bought it elsewhere, and need not have read the page or a notice. */
  function buy(now, p, o) {
    const left = now.balance - p.price;
    if (left < 0) { topup(now, -left, () => choose(p.id, o?.id)); return; }
    const detail = o ? `${planName(o.plan)} · ${when(o.endsAt)} 到期` : p.effect === 'manual' ? '' : `${planName(p.plan)} · ${p.days} 天`;
    const pass = now.confirmed ? null : h('input', { class: 'input', id: 'shop-pass', type: 'password', autocomplete: 'off', maxlength: 256, spellcheck: 'false' });
    form('', [title(o ? '续费' : '确认购买'),
      h('div', { class: 'shop-what' }, h('strong', null, o ? o.cardEmail || o.name : p.name), detail ? h('small', { class: 'num' }, detail) : null,
        !o && p.description ? h('p', null, p.description) : null),
      h('dl', { class: 'shop-sum' }, !o && p.bought ? line('已买过', `${p.bought} 件 · ${when(p.boughtAt)}`) : null, line('价格', yuan(p.price)), line('余额', yuan(now.balance)), line('付款后余额', yuan(left), true)),
      pass ? h('div', { class: 'field' }, h('label', { class: 'field__label', for: 'shop-pass' }, '登录密码'), pass) : null,
    ].filter(Boolean), `付款 ${yuan(p.price)}`, '请稍候…', async (say) => {
      const password = pass?.value || '';
      if (pass && !password) { say('请输入登录密码', pass); return; }
      if (pass) pass.value = '';
      await send({ buy: { productId: p.id, parentId: o?.id || '', price: p.price, seen: { after: now.lastOrder || '', version: p.version } } }, password, (text) => say(text, pass));
    }, pass);
  }

  /** then: what the money is for. It is offered again once that is here. */
  function topup(now, short, then) {
    if (!now.canTopup) { refuse(short ? `余额不足，还差 ${yuan(short)}，请联系管理员` : '暂未开通在线充值，请联系管理员'); return; }
    const input = h('input', { class: 'input num', id: 'shop-amount', inputmode: 'decimal', autocomplete: 'off', maxlength: 10,
      placeholder: `${yuan(now.topupMin)} 至 ${yuan(now.topupMax)}` });
    if (short) input.value = (Math.min(Math.max(short, now.topupMin), now.topupMax) / 100).toFixed(2);
    const quick = [5000, 10000, 20000].filter((n) => n >= now.topupMin && n <= now.topupMax);
    form('', [title('充值'),
      h('div', { class: 'field' }, h('label', { class: 'field__label', for: 'shop-amount' }, '金额（元）'), input),
      quick.length ? h('div', { class: 'shop-quick' }, ...quick.map((n) => btn({ label: '¥' + n / 100, variant: 'tonal', size: 'sm', onClick: () => { input.value = String(n / 100); input.focus(); } }))) : null,
    ].filter(Boolean), now.codes ? '生成付款码' : '支付宝支付', '请稍候…', async (say) => {
      const amount = parseYuan(input.value);
      if (!(amount >= now.topupMin && amount <= now.topupMax)) { say(`请输入 ${yuan(now.topupMin)} 至 ${yuan(now.topupMax)} 之间的金额`, input); return; }
      await send({ amount, ...now.codes && { way: 'code' } }, '', (text) => say(text, input), then);
    }, input);
  }

  /** Sends a purchase or a top-up. Whatever comes back that is not just what was
   * agreed to closes the window, and the shop is read again. */
  async function send(ask, password, say, then, before) {
    // A code takes some seconds, so its window is there before it. The server looks
    // first whether the one before was paid.
    if (ask.way) making(ask.amount, before?.no);
    if (before) ask = { ...ask, instead: before.no };
    const m = modal;
    // The core sends nothing new before it knows what came of the last request.
    if (before && checking) { await load(); if (modal !== m) return; }
    const back = (text) => { m.busy = false; close(true); if (text) refuse(text); };
    let r;
    try { r = await call('shop_buy', { ...ask, password }); } catch (e) { r = { checking: true, error: { text: e.message } }; }
    if (modal !== m) return; // closed meanwhile; the page tells what came of it
    const { code, text } = r.error || {};
    if (r.checking && before) {
      // Nobody knows about the new one, but the one before may have been paid.
      pay({ ...before, code: '' }, then, text || OFFLINE);
      load(); // the page behind asks, until that is clear
    } else if (r.checking) back(text); // nobody knows, the page asks
    else if (r.order) await bought(r.order);
    else if (r.payment) {
      if (r.payment.amount === ask.amount && r.payment.status === 'pending') pay(r.payment, then);
      // The one before for the same amount was paid, and nobody knew yet.
      else if (r.payment.amount === ask.amount && r.payment.status === 'paid') await arrived(r.payment, then);
      else back('付款有变动，请重新选择');
    } else if (code === 'wrong_password') say(text);
    else if (before) pay({ ...before, code: '' }, then, text || '操作未完成，请稍后重试'); // the one before may still be paid
    else back(code === 'confirm_required' ? '密码确认已过期，请重新选择' : text || '操作未完成，请稍后重试');
  }

  /** The end of a purchase. The order is read again, only then it has its account.
   * That may take a while, and the window can be closed meanwhile. */
  async function bought(order) {
    let r = outcome(order);
    const what = () => h('div', { class: 'shop-what' }, h('strong', null, r.email || order.name), r.text ? h('small', { class: 'num' }, r.text) : null);
    const m = done(r.title, what(), r.wait), o = (await load())?.orders.find((x) => x.id === order.id);
    if (modal !== m || !o) return;
    r = outcome(o);
    done(r.title, what(), r.wait, r.ready ? btn({ label: '一键上号', variant: 'primary', onClick: () => { close(); useCard(o.cardEmail); } }) : null);
  }

  function done(text, what, wait, more) {
    const m = dialog('is-done', [h('div', { class: 'shop-mark' + (wait ? ' is-wait' : ''), 'aria-hidden': 'true' }, icon(wait ? 'hourglass' : 'check')),
      title(text), what, h('div', { class: 'modal__btns' }, btn({ label: '完成', variant: 'secondary', onClick: () => close(true) }), more)]);
    m.api.dialog.querySelector('.btn--primary, .btn')?.focus();
    return m;
  }

  /** While the provider makes the code. The window can be closed: whatever is made
   * is found again by the same amount. */
  function making(amount, no) {
    const closeBtn = closing(), m = dialog('is-pay', [title('正在生成付款码'), h('div', { class: 'shop-amount num' }, yuan(amount)), noCode(spinner()), h('div', { class: 'modal__btns' }, closeBtn)], { no });
    m.api.presses.opened();
    closeBtn.focus();
  }

  /** It gets the focus while a key may still be down that sent the form. */
  const closing = () => btn({ label: '关闭', variant: 'secondary', onClick: (e) => { if (modal?.api.presses.deliberate(e)) close(true); } });

  /** What stands in the place of a code, and is just as high with its line below:
   * the window must not jump when the code comes or goes. */
  const noCode = (what) => [h('div', { class: 'shop-code is-empty' }, what), h('div', { class: 'shop-left is-blank' }, '\u00a0')];

  /** A top-up that was just made, until its money is here. It has a code, or a page
   * in the browser, and never both: they would be two payments. */
  function pay(p, then, note = '') {
    const { code, byCode } = p, lasts = (p.codeSeconds || 0) * 1000, ends = Date.now() + lasts, began = performance.now();
    // By the clock of the computer, so that it is right after a sleep, but never
    // more than has really been left: somebody may put that clock back. The time of
    // the server is corrected now and then and would make this jump.
    const rest = () => Math.min(ends - Date.now(), lasts - (performance.now() - began));
    // The code leaves the window long before it stops working for the provider. So
    // the window goes on asking for as long as the payment itself is open.
    const until = Date.parse(p.expiresAt) + SETTLE_MS;
    const state = h('div', { class: 'shop-state', role: 'status' }), left = h('div', { class: 'shop-left num', role: 'timer' });
    const closeBtn = closing();
    let timer, second, drawn, n = 0, asking = false, offline = note === OFFLINE, answer = '';
    if (offline) note = '';
    awaited = true;
    const m = dialog('is-pay', [], { no: p.no, end: () => { clearTimeout(timer); clearTimeout(second); window.removeEventListener('focus', check); } });
    const alive = () => modal === m;
    const phase = () => p.status !== 'pending' && p.status !== 'expired' ? p.status : byCode ? code && rest() > 0 && now() < until ? 'code' : 'again' : now() < Date.parse(p.expiresAt) && p.status === 'pending' ? 'page' : 'over';
    const openPage = async () => {
      try { await call('shop_pay_in_browser', { no: p.no }); } catch (e) { if (alive()) { note = e.message; say(); ask(false); } }
    };
    // What a click has led to stays until the next one or until something changes.
    // What a question has led to goes with the next answer.
    const say = () => { state.textContent = note || answer || (offline ? OFFLINE : ''); };

    function show() {
      const at = drawn = phase();
      const renew = at === 'again' && btn({ label: '重新生成', variant: 'primary', onClick: (e) => { if (m.api.presses.deliberate(e)) again().catch(() => {}); } });
      fill(m.api.dialog, title({ code: '用支付宝扫码', again: '重新生成付款码', page: '在浏览器里付款', over: '付款已超时', refunding: '退款处理中', refunded: '付款已退回' }[at]),
        h('div', { class: 'shop-amount num' }, yuan(p.amount)), ...at === 'code' ? [drawCode(code), left] : at === 'again' ? noCode(renew) : [], state,
        h('div', { class: 'modal__btns' }, closeBtn,
          at === 'page' ? btn({ label: '打开付款页', variant: 'primary', ext: true, onClick: () => { note = ''; say(); openPage(); } }) : null));
      (m.api.dialog.querySelector('.btn--primary') || closeBtn).focus();
    }

    const moved = () => { if (phase() !== drawn) { note = ''; say(); show(); } };
    function countDown() {
      clearTimeout(second);
      if (!alive()) return;
      moved();
      if (drawn !== 'code') return;
      const s = Math.ceil(rest() / 1000);
      left.textContent = `剩余 ${Math.floor(s / 60)}:${pad2(s % 60)}`;
      second = setTimeout(countDown, 250);
    }

    const again = () => send({ amount: p.amount, way: 'code' }, '', null, then, p);

    async function ask(checkNow) {
      clearTimeout(timer);
      if (asking || !alive()) return;
      asking = true;
      let r;
      try { r = await call('shop_payment', { no: p.no, check: checkNow }); } catch (e) { r = { error: { text: e.message } }; }
      asking = false;
      if (!alive()) return;
      if (r.payment?.no === p.no) {
        p = { ...r.payment, byCode };
        offline = false;
        answer = '';
        if (p.status === 'paid') { arrived(p, then); return; }
      } else {
        offline = !r.error?.code;
        answer = offline ? '' : r.error.text;
      }
      say();
      moved();
      if (waits()) timer = setTimeout(tick, POLL_MS);
    }
    const waits = () => ['code', 'again', 'page'].includes(phase()) && now() < until;
    const tick = () => { if (shown()) ask(++n % CHECK_EVERY === 0 || offline); // once back, the provider is asked at once
    else timer = setTimeout(tick, POLL_MS); };
    const check = () => { if (waits()) ask(true); };

    show();
    countDown();
    window.addEventListener('focus', check);
    timer = setTimeout(tick, POLL_MS);
    say();
    if (!byCode) openPage();
  }

  /** The money is there. Whoever came for a product goes on with it. */
  async function arrived(p, then) {
    heard(p.no);
    const say = (text) => done('充值成功', h('div', { class: 'shop-what' }, h('strong', { class: 'num' }, text)), false,
      then ? btn({ label: '继续购买', variant: 'primary', onClick: () => { close(); then(); } }) : null);
    const m = say(yuan(p.amount)), fresh = await load();
    if (modal === m && fresh) say(`余额 ${yuan(fresh.balance)}`);
    if (then) modal?.api.dialog.querySelector('.btn--primary')?.focus();
  }

  return {
    header,
    /** The page comes on screen. section may name an order to renew. */
    open(section) {
      const m = /^renew:(ord_[A-Za-z0-9]+)$/.exec(section || '');
      wanted = m?.[1] || '';
      load();
    },
    /** The window comes to the front. */
    refresh() { if (!modal) load(); },
    /** The window closes or belongs to somebody else now. */
    reset() {
      turn++;
      user++;
      awaited = false;
      clearTimeout(later);
      wanted = opening = '';
      if (modal) modal.busy = false;
      close();
      shop = null;
      problem = '';
      checking = loading = false;
    },
    draw() {
      draw();
      // The page came on screen after it was read, and somebody waits for a window.
      if (wanted && shown() && !loading && !checking && !modal) load();
    },
  };
}

function drawCode(text) {
  const m = qrMatrix(text);
  if (!m) return null;
  const size = m.length + 8; // with the quiet zone that scanners need
  const el = (tag, attrs, ...kids) => {
    const n = document.createElementNS('http://www.w3.org/2000/svg', tag);
    for (const [k, v] of Object.entries(attrs)) n.setAttribute(k, v);
    n.append(...kids);
    return n;
  };
  const dark = m.map((row, y) => row.map((on, x) => (on ? `M${x + 4} ${y + 4}h1v1h-1z` : '')).join('')).join('');
  return h('div', { class: 'shop-code' }, el('svg', { viewBox: `0 0 ${size} ${size}`, role: 'img', 'aria-label': '付款二维码', 'shape-rendering': 'crispEdges' },
    el('path', { fill: '#fff', d: `M0 0h${size}v${size}H0z` }), el('path', { fill: '#000', d: dark })));
}

/** What a user without any account sees. */
export const emptyShop = (open) => h('div', { class: 'empty-state' }, brand(40),
  h('div', { class: 'empty-state__title' }, '还没有账号'),
  btn({ label: '去商店', variant: 'primary', size: 'sm', fkey: 'empty:shop', onClick: open }));
