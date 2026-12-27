// The first page of a customer: the account in use on one computer, how much is
// left, until when, and what to do about it. Everything else comes below.
// These functions only build HTML, portal.js decides and acts.
import { formatDeviceLabel } from './devices.js';
import { quotaFreshness, windowFreshness } from './freshness.js';
import { esc, fmtPlan, fmtRelative, fmtSystem, fmtTime } from './format.js';
import { cardsInService, exclusiveDevices, exclusiveExhausted, exclusivePlan, exclusiveSelect, inUseOrder } from './exclusive.js';
import { costOf } from './coupons.js';
import { menu, menuItem } from './menu.js';
import { yuan } from './shop.js';

const DAY = 86400000;
const at = clock => typeof clock === 'number' ? clock : clock.now();

/** 21:29 for today, 12 月 26 日 for another day. */
export function fmtDay(iso, now) {
  const d = new Date(iso), t = new Date(now);
  if (Number.isNaN(d.getTime())) return '—';
  if (d.toDateString() === t.toDateString()) return fmtTime(d);
  return `${d.getFullYear() === t.getFullYear() ? '' : d.getFullYear() + ' 年 '}${d.getMonth() + 1} 月 ${d.getDate()} 日`;
}

/** 461 万, 1.2 亿. */
export function fmtWan(n) {
  const v = Number(n) || 0;
  const short = (x, unit) => `${x >= 100 ? Math.round(x) : Number(x.toFixed(1))} ${unit}`;
  return v >= 99999500 ? short(v / 1e8, '亿') : v >= 10000 ? short(v / 1e4, '万') : String(Math.round(v));
}

/** A whole number that never promises more than there is. */
export const whole = n => n > 0 && n < 1 ? '&lt;1' : String(Math.floor(n));

/** 还剩 3 天, or 已到期 once it has passed. */
export function remains(iso, clock, before = '还剩 ', after = '') {
  const ms = Date.parse(iso) - at(clock);
  if (!(ms > 0)) return '已到期';
  return before + (ms >= DAY ? `${Math.floor(ms / DAY)} 天` : ms >= 3600000 ? `${Math.floor(ms / 3600000)} 小时` : `${Math.max(1, Math.floor(ms / 60000))} 分钟`) + after;
}
export const urgent = (iso, clock) => !!iso && Date.parse(iso) - at(clock) <= 3 * DAY;

// ---------- what is left ----------

/** How long a reading counts as the present one, as quotaShown on the server. */
const SHOWN = 45 * 60000;

/** A window as it was read last. What was left then can only have become less,
 * until the reset. After that it says nothing any more, so it is not told. */
function oldWindow(name, seconds, remaining, resetAt, readAt, clock) {
  const now = at(clock), read = Date.parse(readAt), reset = Date.parse(resetAt);
  const over = reset <= now || now - read >= seconds * 1000;
  return { name, seconds, remaining: null, resetAt: resetAt || '', old: { remaining: over ? null : remaining, age: fmtRelative(readAt, now) } };
}

/** The windows of an exclusive account. remaining is null when there is no
 * present reading. Then old has the last one, unless there never was any. */
export function cardWindows(card, clock) {
  const known = !card.quotaError && windowFreshness(card.quotaValidUntil, clock).state === 'current';
  return (card.planType === 'plus' ? [18000, 604800] : [604800]).map(seconds => {
    const name = seconds === 18000 ? '5 小时' : '本周', w = known && card.quota?.find(q => q.seconds === seconds);
    if (w) {
      const row = { name, seconds, remaining: w.remaining, resetAt: w.resetAt || '' };
      const p = card.quotaForecast;
      if (p?.seconds === seconds && card.status === 'assigned' && card.autoCandidate && !card.signinLost &&
          windowFreshness(p.validUntil, clock).state === 'current' && windowFreshness(p.emptyAt, clock).state === 'current' &&
          Date.parse(p.emptyAt) < Math.min(Date.parse(w.resetAt), Date.parse(card.endsAt)) &&
          card.quota.every(q => q.remaining > 0 && windowFreshness(q.resetAt, clock).state === 'current')) {
        row.forecast = forecastText(seconds, Date.parse(p.emptyAt), w.resetAt, at(clock));
      }
      return row;
    }
    const last = card.quotaUpdatedAt && card.lastQuota?.find(q => q.seconds === seconds);
    return last ? oldWindow(name, seconds, last.remaining, last.resetAt, card.quotaUpdatedAt, clock) : { name, seconds, remaining: null, resetAt: '' };
  });
}

const weekday = date => '周' + '日一二三四五六'[date.getDay()];

function forecastText(seconds, empty, reset, now) {
  const delta = empty - now;
  if (delta <= 1800000) return '半小时内用完';
  if (delta > 2 * DAY) return '撑不到' + weekday(new Date(reset)) + '重置';
  if (delta > DAY) return weekday(new Date(empty)) + '用完';
  const short = seconds === 18000;
  const d = new Date(empty);
  if (short) d.setMinutes(d.getMinutes() + 30);
  const h = d.getHours(), today = d.toDateString() === new Date(now).toDateString();
  const day = today ? '今天' : '明天';
  const when = h >= 18 ? (today ? '今晚' : '明晚') : day + (h < 6 ? '凌晨' : h < 12 ? '上午' : h < 13 ? '中午' : '下午');
  return when + (short ? ` ${h > 12 ? h - 12 : h} 点左右` : '') + '用完';
}

export const forecastHTML = w => w.forecast ? `<div class="quota-forecast">照现在的速度，<span>${esc(w.forecast)}</span></div>` : '';

/** The windows of an account of a pool, which counts what has been used. */
export function poolWindows(account, clock) {
  const q = account.quota;
  if (!q) return [];
  const fresh = quotaFreshness(q, clock, account.rateLimitResetAt);
  return ['primary', 'secondary'].flatMap((key, i) => {
    const used = q[key + 'UsedPercent'], there = i ? q.hasSecondaryWindow : q.hasPrimaryWindow;
    if (!Number.isFinite(used) || there === false || (!there && !used)) return [];
    const seconds = q[key + 'WindowSeconds'];
    const name = seconds === 604800 ? '本周' : seconds >= 86400 ? `${Math.round(seconds / 86400)} 天` : seconds ? `${Math.round(seconds / 3600)} 小时` : i ? '本周' : '5 小时';
    const remaining = Math.min(100, Math.max(0, 100 - used)), resetAt = q[key + 'ResetAt'], readAt = account.quotaUpdatedAt;
    return [fresh[key].stale || at(clock) - Date.parse(readAt) >= SHOWN ? oldWindow(name, seconds || Infinity, remaining, resetAt, readAt, clock) : { name, seconds, remaining, resetAt }];
  });
}

const tone = n => n <= 10 ? 'meter--danger' : n <= 30 ? 'meter--warn' : '';
const shown = w => w.remaining ?? w.old?.remaining ?? null;
const bar = (w, cls) => `<progress class="meter ${cls}" aria-label="${esc(w.name)}还剩" max="100" value="${shown(w) ?? 0}"></progress>`;
const figure = (w, now, i) => `<div class="figure${w.old ? ' is-old' : ''}" data-key="${esc(w.name)}"><div class="figure__name">${esc(w.name)}还剩</div>
  <div class="figure__value num">${shown(w) === null ? '—' : `<span>${whole(shown(w))}</span><small>%</small>`}</div>
  ${bar(w, tone(shown(w) ?? 100) || (i ? 'meter--second' : 'meter--first'))}
  <div class="figure__note">${w.old ? w.old.remaining === null ? '已重置' : esc(w.old.age) : w.remaining === null ? '还没有读数' : w.resetAt ? `${esc(fmtDay(w.resetAt, now))} 重置` : '&nbsp;'}</div>${forecastHTML(w)}</div>`;
export const small = w => `<div class="mini${w.old ? ' is-old' : ''}" data-key="${esc(w.name)}"><div class="mini__head"><span>${esc(w.name)}</span><strong class="num">${
  shown(w) !== null ? `${whole(shown(w))}%${w.old ? `<span class="mini__age"> · ${esc(w.old.age)}</span>` : ''}` : w.old ? '已重置' : '—'}</strong></div>${bar(w, tone(shown(w) ?? 100))}</div>`;

// ---------- the top of the page ----------

const lamp = (d, paused) => paused?.[d.id] ? 'dot--warn' : d.online || d.hosting ? 'dot--online' : 'dot--offline';
/** paused: what the server says about computers that may not go on now, by id. */
export function tabs(devices, all, chosen, paused) {
  if (devices.length < 2) return '';
  return `<div class="segmented hero__computers" id="home-computers" role="group" aria-label="电脑">${devices.map(d =>
    `<button type="button" class="segmented__item${d.id === chosen ? ' is-active' : ''}" aria-pressed="${d.id === chosen}" data-key="${esc(d.id)}" data-home-device="${esc(d.id)}">
      <span class="dot ${lamp(d, paused)}"></span><span>${esc(formatDeviceLabel(d, all))}</span></button>`).join('')}</div>`;
}

/** title: whose numbers these are. side: the card on the right. */
export function hero({ above = '', title, plan = '', note = '', windows = [], actions = '', side = '', now }) {
  return `<section class="band" data-key="hero"><div class="wrap hero${side ? '' : ' hero--alone'}"><div class="hero__main">${above}
      <div class="hero__title"><h1${String(title || '').length > 34 ? ' class="is-long"' : ''}>${esc(title)}</h1>${plan ? `<span class="hero__plan">${esc(plan)}</span>` : ''}</div>
      ${note ? `<div class="hero__note">${note}</div>` : ''}
      ${windows.length ? `<div class="figures">${windows.map((w, i) => figure(w, now, i)).join('')}</div>` : ''}
      ${actions ? `<div class="hero__actions">${actions}</div>` : ''}</div>${side}</div></section>`;
}

/** Going on in spite of a low score. It names what was on the screen. */
export const pauseAnswer = (deviceId, p) => ({ deviceId, cardId: p.cardId, heldAt: p.heldAt, ...(p.line && { line: p.line }), ...(p.signin && { signin: true }) });

/** Why a computer is paused, and what its user can do. name: when several could be meant. */
export function pausedCard(id, p, name = '', cardId = '') {
  return `<aside class="due due--paused" data-key="due"><h2 class="due__title">${p.signin ? '暂时不能上号' : '已暂停'}</h2>
    <p class="due__text">${name ? `${esc(name)}：` : ''}${esc(p.text)}${p.restart ? '，没恢复就关掉 ChatGPT 再打开' : ''}。</p>
    ${p.canContinue && cardId && cardId === p.cardId && p.heldAt ? `<button type="button" class="btn btn--lg btn--block" data-ip-continue="${esc(id)}">继续使用</button>` : ''}</aside>`;
}

const helpButton = (order, cls) => order.excluded ? '' : order.help ? '<p class="due__text">售后处理中</p>'
  : `<button type="button" class="btn ${cls}" data-home-help="${esc(order.id)}">申请售后</button>`;

/** What is wrong with an account, in words for its owner, or nothing. */
export function trouble(card, clock) {
  if (card.status === 'fault') return '账号异常';
  if (card.status === 'needs_relogin') return '登录失效';
  // A reading that failed once comes back by itself. An hour of it does not.
  const since = Date.parse(card.quotaUpdatedAt) || Date.parse(card.createdAt) || 0;
  if (card.quotaFailed && !card.signinLost && at(clock) - since > 3600000) return '一直读不到额度';
  return '';
}

/** The renewal of an account: its order, its product, and whether both exist. */
export function renewalOf(card, market) {
  const order = market?.orders?.find(o => o.cardId ? o.cardId === card.id : o.cardEmail === card.email);
  const product = order && market.shop.products.find(p => p.effect === 'exclusive_renew' && p.plan === order.plan);
  return { order, product, can: !!product && !market.shop.paused && order.status === 'active' && !order.renewalId && !!order.endsAt };
}

function dueCard(card, market, clock) {
  const { order, product, can } = renewalOf(card, market), wrong = trouble(card, clock);
  const renew = can ? `<button type="button" class="btn btn--primary btn--lg btn--block" data-home-renew="${esc(order.id)}">续费 ${yuan(costOf(product)).replace(/\.00$/, '')}</button>` : '';
  const answer = order?.helpReply ? `<p class="due__text">管理员回复：${esc(order.helpReply)}</p>` : '';
  if (wrong) {
    return `<aside class="due due--wrong" data-key="due"><h2 class="due__title">${order?.excluded ? '账号被封' : wrong}</h2>${order?.excluded ? '<p class="due__text">不在质保内</p>' : ''}
      ${card.endsAt ? `<p class="due__text">${remains(card.endsAt, clock)}</p>` : '<p class="due__text">已暂停计时</p>'}${answer}
      ${order ? helpButton(order, 'btn--primary btn--lg btn--block') : '<p class="due__text">请联系管理员处理</p>'}</aside>`;
  }
  if (!card.endsAt) {
    return `<aside class="due" data-key="due"><h2 class="due__title">已暂停计时</h2><p class="due__text">在电脑上登录后继续</p>${answer}</aside>`;
  }
  const days = Math.floor((Date.parse(card.endsAt) - at(clock)) / DAY), lit = Math.max(1, Math.min(28, days));
  return `<aside class="due" data-key="due"><div class="due__head"><h2 class="due__title"><span data-exclusive-expiry>${remains(card.endsAt, clock)}</span></h2>
      <time class="due__date" datetime="${esc(card.endsAt)}">${esc(fmtDay(card.endsAt, at(clock)))}到期</time></div>
    <div class="due__days" aria-hidden="true">${Array.from({ length: 28 }, (_, i) => `<i class="${i >= 28 - lit ? 'is-left' : ''}"></i>`).join('')}</div>
    ${order?.renewalId ? '<p class="due__text">已续费</p>' : renew}${answer}</aside>`;
}

// ---------- computers ----------

/** One computer in words for its owner. */
export function computerState(d, clock, paused) {
  if (d.status !== 'active') return { on: false, text: '已移除' };
  const on = !!(d.online || d.hosting);
  if (paused?.[d.id]) return { on, warn: true, paused: true, text: '已暂停' };
  const seen = d.lastSeenAt ? fmtRelative(d.lastSeenAt, at(clock)) : '还没连上过';
  if (['stopped_cleanup', 'cleanup', 'conflict', 'unconfirmed'].includes(d.localState) && !d.hosting) return { on, warn: true, text: '请在这台电脑上打开 Oliver ACCTS' };
  if (['selected', 'pending_sync'].includes(d.exclusiveDeliveryState) || d.localState === 'switching') return { on, text: on ? '正在切换账号' : '上线后切换账号' };
  if (!on) return { on, text: seen };
  return { on, text: d.hosting === false || d.localState === 'installed' ? '在线，未启用账号' : '在线' };
}

/** The address a computer reports from: how clean it is, where and of what kind. */
export function qualityLine(q) {
  if (!q || q.score == null && !q.place && !q.asking) return '';
  return `<div class="computer__ip"><span>IP 纯净度</span>${q.score == null ? q.asking ? '<span class="waits"><span class="sr-only">查询中</span></span>' : '' : `<strong class="num${q.low ? ' is-warn' : ''}">${q.score}${q.grade ? `<small>${esc(q.grade)}</small>` : ''}</strong>`}<span class="row-note">${esc([q.place, q.type].filter(Boolean).join('，'))}</span></div>`;
}

/** detail(d): what the computer uses. Its rarer facts are in its menu. */
export function computers({ devices, all, max, clock, detail = () => '', below = () => '', extra = () => '', paused, quality }) {
  const active = devices.filter(d => d.status === 'active').length;
  return `<section class="panel" data-key="devices"><div class="panel__head"><h2 class="panel__title">电脑 <span class="panel__count num${active > max ? ' is-over' : ''}" aria-label="已登录 ${active} 台，最多 ${esc(max)} 台">${active} / ${esc(max)}</span></h2>
      <button type="button" class="link-btn" data-open-download><svg class="icon" aria-hidden="true"><use href="#i-download"></use></svg><span>下载客户端</span></button></div>
    ${devices.length ? devices.map(d => {
      const now = computerState(d, clock, paused), app = d.appInfo || {};
      const facts = [fmtSystem(d), app.desktopAppName && `${app.desktopAppName} ${app.desktopAppVersion || ''}`.trim(), app.codexCliVersion && `CLI ${app.codexCliVersion}`, extra(d)].filter(Boolean);
      return `<div class="computer${d.status === 'active' ? '' : ' is-gone'}" data-key="${esc(d.id)}"><svg class="icon computer__icon" aria-hidden="true"><use href="#i-laptop"></use></svg>
        <div class="computer__name"><div class="row-title">${esc(formatDeviceLabel(d, all))}</div>
          <div class="row-note${now.warn ? ' is-warn' : ''}"><span class="dot ${now.paused ? 'dot--warn' : now.on ? 'dot--online' : 'dot--offline'}"></span>${esc(now.text)}</div></div>
        <div class="computer__use">${d.status === 'active' ? detail(d) : ''}</div>
        ${d.status === 'active' ? menu('pc-' + d.id, `${formatDeviceLabel(d, all)} 的更多操作`, menuItem(`data-p-revoke="${esc(d.id)}"`, '移除这台电脑', { icon: 'i-trash', danger: true }), { head: facts.map(esc).join('<br>') }) : '<span></span>'}
        ${d.status === 'active' ? qualityLine(quality?.[d.id]) : ''}${below(d)}</div>`;
    }).join('') : `<div class="empty"><div class="empty__title">还没有电脑</div><button type="button" class="btn btn--primary" data-open-download>下载客户端</button></div>`}
  </section>`;
}

// ---------- a customer with accounts of their own ----------

/** The computer whose account the page is about. */
export function chosenDevice(devices, id) {
  const active = devices.filter(d => d.status === 'active');
  return active.find(d => d.id === id) || active.find(d => (d.online || d.hosting) && d.exclusiveCurrentId) ||
    active.find(d => d.exclusiveCurrentId) || active.find(d => d.online || d.hosting) || active[0];
}

const wayIn = device => device.signsIn ? '先在这台电脑上「一键上号」' : '先更新这台电脑的客户端';
function useButton(card, device, cards, busy, clock) {
  if (!device || device.exclusiveCurrentId === card.id) return '';
  const locked = device.exclusiveNeedsLogin?.includes(card.id);
  const why = card.status !== 'assigned' ? '' : locked ? wayIn(device) : exclusiveExhausted(card, clock) ? '额度用完' : null;
  if (why === '') return '';
  return why ? `<span class="row-why">${why}</span>`
    : `<button type="button" class="btn" data-exclusive-device="${esc(device.id)}" data-card="${esc(card.id)}" ${busy ? 'disabled' : ''}>切换</button>`;
}

export function exclusiveHome({ cards, clock, tenant = {}, busy = false, devices = [], deviceId = '', market = null, customer = true, week = '', extra, paused, quality }) {
  const now = at(clock), ordered = cards.slice().sort(inUseOrder);
  const active = devices.filter(d => d.status === 'active'), device = chosenDevice(devices, deviceId);
  // A computer loses its account with the sign-in. That one is still what matters.
  const main = ordered.find(c => c.id === device?.exclusiveCurrentId) || (device && active.length ? ordered.find(c => c.signinLost) : ordered[0]);
  // A refused sign-in is no pause: whatever the computer uses goes on.
  const ask = device && paused?.[device.id]?.signin ? paused[device.id] : null, wanted = ask && cards.find(c => c.id === ask.cardId);
  const above = tabs(active, devices, device?.id, paused);
  if (paused) paused = Object.fromEntries(Object.entries(paused).filter(([, p]) => !p.signin));
  const question = wanted && pausedCard(device.id, ask, cards.length > 1 ? wanted.email : '', busy ? '' : ask.cardId);
  let top;
  if (!ordered.length) {
    top = hero({ above, now, title: tenant.hasExclusiveHistory ? '账号已到期' : '还没有账号', actions: customer ? '<button type="button" class="btn btn--primary btn--lg" data-home-go="shop">去商店</button>' : '' });
  } else if (!main) {
    top = hero({ above, now, title: '选一个账号', note: `给${esc(formatDeviceLabel(device, devices))}用`, side: question || '' });
  } else {
    const state = device && computerState(device, clock), wrong = trouble(main, clock);
    const note = wrong || device && paused?.[device.id] ? '' : main.signinLost ? `<span class="is-wrong">登录失效${device ? '，' + wayIn(device) : ''}</span>` : main.status === 'renewing' ? '正在恢复登录' : !device ? '还没有电脑在用'
      : device.exclusiveAllExhausted && exclusiveExhausted(main, clock) ? '<span class="is-warn">额度用完了，其他账号也没有额度</span>'
        : exclusiveExhausted(main, clock) ? '<span class="is-warn">额度用完了</span>' : state.warn || /切换/.test(state.text) ? `<span class="${state.warn ? 'is-warn' : ''}">${esc(state.text)}</span>` : '';
    top = hero({ above, now, title: main.email, plan: exclusivePlan(main), note, windows: wrong && wrong !== '一直读不到额度' ? [] : cardWindows(main, clock),
      actions: device ? '' : '<button type="button" class="btn" data-open-download>下载客户端</button>', side: device && paused?.[device.id] && !wrong ? pausedCard(device.id, paused[device.id], '', busy ? '' : main.id) : question || dueCard(main, market, clock) });
  }
  const rest = ordered.filter(c => c !== main);
  const auto = cardsInService(cards, clock) > 1 ? `<label class="switch-row"><span>额度用完自动切换</span><input type="checkbox" role="switch" data-exclusive-auto-switch
      ${tenant.exclusiveAutoSwitch ? 'checked' : ''} ${busy ? 'disabled' : ''}></label>` : '';
  const row = (c) => {
    const users = exclusiveDevices(c, devices).filter(d => d.id !== device?.id), wrong = trouble(c, clock), { order, can } = renewalOf(c, market);
    const about = [exclusivePlan(c), users.length && `${users.map(d => formatDeviceLabel(d, devices)).join('、')}在用`].filter(Boolean).join('，');
    return `<article class="account-row" data-key="${esc(c.id)}"><div class="account-row__name"><div class="row-title">${esc(c.email)}</div><div class="row-note">${esc(about)}</div></div>
      <div class="account-row__left">${wrong ? `<span class="is-wrong">${order?.excluded ? '账号被封，不在质保内' : wrong}</span>` : c.signinLost ? '<span class="is-wrong">登录失效</span>' : c.status === 'renewing' ? '<span class="row-note">正在恢复登录</span>' : cardWindows(c, clock).map(small).join('')}</div>
      <div class="account-row__end${urgent(c.endsAt, clock) ? ' is-warn' : ''}">${c.endsAt ? order?.renewalId ? '已续费' : remains(c.endsAt, clock, '', '后到期') : '已暂停计时'}</div>
      <div class="account-row__do">${wrong && order ? helpButton(order, '') : useButton(c, device, cards, busy, clock)}
        ${!wrong && can && urgent(c.endsAt, clock) ? `<button type="button" class="btn btn--primary" data-home-renew="${esc(order.id)}">续费</button>` : ''}</div></article>`;
  };
  return top + `<div class="wrap home">${rest.length || auto ? `<section class="panel" data-key="accounts"><div class="panel__head"><h2 class="panel__title">${main ? '其他账号' : '我的账号'}</h2>${auto}</div>${rest.map(row).join('')}</section>` : ''}
    <div class="home__pair" data-key="pair">${computers({ devices, all: devices, max: tenant.maxDevices, clock, extra, paused, quality,
      detail: d => exclusiveSelect(d, cards, clock, busy, devices) })}${week}</div></div>`;
}

// ---------- a customer of a pool ----------

/** How long each pool can be used. */
export function poolsCard(pools, clock) {
  if (!pools.length) return '';
  return `<aside class="due due--pools" data-key="due"><h2 class="due__title">号池</h2>${pools.map(p =>
    `<div class="due__pool" data-key="${esc(p.poolId)}"><span>${esc(p.poolName)}</span><strong class="${p.expired ? 'is-wrong' : p.pending || urgent(p.expiresAt, clock) ? 'is-warn' : ''}">${p.expired ? '已到期' : p.pending ? '待核对' : p.expiresAt ? remains(p.expiresAt, clock) : '长期有效'}</strong></div>`).join('')}</aside>`;
}

export const accountAbout = a => [fmtPlan(a.planType) || 'ChatGPT', a.showActiveUsers && a.dispatchMode === 'share' && a.activeUsers > 0 && `${a.activeUsers} 人在用`].filter(Boolean).join('，');

/** The accounts somebody may choose from. choices: id to the reason against it. */
export function poolAccounts(accounts, choices, clock, { empty, health, add }) {
  return `<section class="panel" data-key="accounts"><div class="panel__head"><h2 class="panel__title">可用的账号</h2>${add}</div>
    ${accounts.length ? accounts.map((a) => {
      const why = choices.get(a.id), note = [accountAbout(a), a.poolName, a.dispatchMode === 'lease' && '同时只能给一台电脑用'].filter(Boolean).join('，'), sick = health(a);
      return `<article class="account-row" data-key="${esc(a.id)}"><div class="account-row__name"><div class="row-title">${esc(a.email || a.label)}</div><div class="row-note">${esc(note)}</div></div>
        <div class="account-row__left">${sick ? `<span class="is-wrong">${esc(sick)}</span>` : poolWindows(a, clock).map(small).join('') || '<span class="row-note">暂时读不到额度</span>'}</div>
        <div class="account-row__end${urgent(a.availableUntil, clock) ? ' is-warn' : ''}">${a.availableUntil ? remains(a.availableUntil, clock, '', '后到期') : '长期有效'}</div>
        <div class="account-row__do">${why ? `<span class="row-why">${esc(why)}</span>` : ''}<button type="button" class="btn" data-p-assign="${esc(a.id)}" ${why ? 'disabled' : ''}>分配</button></div></article>`;
    }).join('') : `<div class="empty"><div class="empty__title">${empty}</div></div>`}</section>`;
}

// ---------- use ----------

/** One bar a day. The page of its own has the rest. */
export function weekHTML(data, buckets, days, today) {
  const head = total => `<div class="panel__head"><h2 class="panel__title">近 ${days} 天用量</h2><button type="button" class="link-btn link-btn--ink" data-home-go="usage"><strong class="num">${total}</strong><span class="sr-only">，查看明细</span><svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button></div>`;
  if (!data) return head('');
  const by = new Map((data.daily || []).map(d => [d.bucket, Number(d.formal?.observedTotal) || 0]));
  const values = buckets.map(b => by.get(b) || 0), max = Math.max(...values), total = values.reduce((a, b) => a + b, 0);
  if (!total) return head('') + '<div class="empty">这段时间还没有用量</div>';
  const step = Math.ceil(buckets.length / 8);
  return head(fmtWan(total)) + `<div class="week" role="img" aria-label="每天的用量，合计 ${fmtWan(total)}">${values.map((v, i) => {
    const day = buckets[i], name = day === today ? '今天' : String(Number(day.slice(8)));
    return `<div class="week__day${day === today ? ' is-today' : ''}" data-key="${esc(day)}" title="${esc(`${Number(day.slice(5, 7))} 月 ${Number(day.slice(8))} 日，${fmtWan(v)}`)}"><i style="height:${Math.max(v ? 2 : 0, Math.round(v / max * 100))}%"></i><span>${(buckets.length - 1 - i) % step ? '' : name}</span></div>`;
  }).join('')}</div>`;
}
