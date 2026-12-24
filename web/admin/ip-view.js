// What the pages about addresses look like (docs/ip-quality). Only HTML and
// decisions, ip.js and egress.js own the data and what the buttons do.
import { esc } from '../format.js';

const MIN = 60000, HOUR = 60 * MIN, DAY = 24 * HOUR;
const pad = n => String(n).padStart(2, '0');

/** Beijing time, whatever this computer is set to. */
export function beijing(at) {
  const ms = typeof at === 'number' ? at : Date.parse(at);
  const date = new Date(ms + 8 * HOUR);
  return Number.isNaN(date.getTime()) ? '' : date.toISOString().slice(0, 19).replace('T', ' ');
}
const clockOf = at => beijing(at).slice(11, 16);
const midnight = ms => Math.floor((ms + 8 * HOUR) / DAY) * DAY - 8 * HOUR;

/** 8 小时 14 分, 1 天 4 小时, 20 分钟. */
export function span(ms) {
  const min = Math.max(0, Math.floor(ms / MIN));
  if (min < 60) return min < 1 ? '不到 1 分钟' : `${min} 分钟`;
  const h = Math.floor(min / 60), m = min % 60;
  if (h < 24) return m ? `${h} 小时 ${m} 分` : `${h} 小时`;
  return h % 24 ? `${Math.floor(h / 24)} 天 ${h % 24} 小时` : `${h / 24} 天`;
}
const rough = ms => span(ms).replace(/( 小时| 天) .*/, '$1');

// ---------- countries ----------

const own = { CN: '中国大陆', HK: '中国香港', MO: '中国澳门', TW: '中国台湾' };
const codes = 'AD AE AF AG AI AL AM AO AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BW BY BZ CA CD CF CG CH CI CK CL CM CN CO CR CU CV CW CY CZ DE DJ DK DM DO DZ EC EE EG ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GT GU GW GY HK HN HR HT HU ID IE IL IM IN IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ NA NC NE NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TG TH TJ TL TM TN TO TR TT TV TW TZ UA UG US UY UZ VA VC VE VG VI VN VU WF WS XK YE YT ZA ZM ZW'.split(' ');
let region;
export function countryName(iso) {
  if (own[iso]) return own[iso];
  try { return (region ||= new Intl.DisplayNames(['zh-Hans'], { type: 'region' })).of(iso) || iso; } catch { return iso; }
}
/** Those that can be added to the list, by their Chinese names. */
export const otherCountries = chosen => codes.filter(c => !chosen.includes(c)).map(c => [c, countryName(c)]).sort((a, b) => a[1].localeCompare(b[1], 'zh-Hans'));

export const placeText = (p) => (p ? [...new Set([p.country, p.region, p.city])].filter(Boolean).join(' · ') : '');
/** The country and the city, which is what fits into a row. */
export function placeShort(p) {
  if (!p) return '';
  const special = ['香港', '澳门', '台湾'].includes(p.region);
  return [...new Set([p.country, special ? p.region : p.city || p.region])].filter(Boolean).join(' · ');
}

// ---------- a score ----------

export const low = (lookup, line) => lookup?.score != null && lookup.score < line;
/** A value that is still to come. */
export const waits = '<span class="waits"><span class="sr-only">查询中</span></span>';
export const score = (l, line, asking) => l?.score == null ? asking ? waits : '<span class="muted">—</span>' : `<span class="ip-score${low(l, line) ? ' is-wrong' : ''}">${l.score}${l.grade ? `<i>${esc(l.grade)}</i>` : ''}</span>`;
const icon = name => `<svg class="icon" aria-hidden="true"><use href="#${name}"></use></svg>`;

// ---------- the list ----------

const reasonOf = (c, rule, line) => rule === 'region' ? countryName(c.country || '') || '不支持的地区' : c.lookup?.score != null && c.lookup.score < line ? `评分 ${c.lookup.score}` : `评分低于 ${line}`;
const since = (iso, now) => Date.parse(iso) ? '，' + rough(now - Date.parse(iso)) : '';
const PASSED = c => c.passEnds ? `到 ${beijing(c.passEnds).slice(5, 16)}` : '';

/** What the list says about a computer: whether it needs a look, and why. */
export function situation(c, rules, now) {
  const line = rules.line, held = c.held || [], would = (c.rules || []).filter(r => !held.some(h => h.rule === r));
  if (held.length) {
    const why = held.map(h => h.rule === 'region' ? h.text.replace(/^当前 IP 在/, '') : reasonOf(c, 'score', line)).join('，');
    return { todo: true, held: true, tone: 'bad', title: c.cleaning ? '正在停用' : '已停用', why, sub: why + since(held[0].since, now) };
  }
  if (would.length) {
    const why = would.map(r => reasonOf(c, r, line)).join('，');
    if (c.limited) return { todo: true, limited: true, tone: 'warn', title: '等你确认', why, sub: why };
    if (c.ownLogin && would.some(r => rules[r] === 'pause')) return { todo: true, tone: 'warn', title: '不能停用', why, sub: '客户端要更新' };
    return { todo: true, would: true, tone: 'warn', title: '会停用', why, sub: why };
  }
  if (c.unsure) return { todo: true, title: { sources: '两处地区不一致', file: '地区待确认', crowd: '多人同时换到' }[c.unsure] };
  if (c.shares?.length) return { todo: true, title: `和${c.shares.slice(0, 2).join('、')}${c.shares.length > 2 ? `等 ${c.shares.length} 人` : ''}共用 IP` };
  if (c.silent) return { todo: true, title: '没有 IP 记录' };
  if (c.moved) return { todo: true, title: '2 小时内换过地区' };
  if (c.pass) return { title: '已放行', sub: PASSED(c) };
  if (c.waived) return { title: '已确认继续' };
  return { title: '' };
}

const order = s => s.held ? 0 : s.limited ? 1 : s.would ? 2 : s.tone ? 3 : 4;
/** The computers with what is said about them, those that need a look first. */
export function arrange(data) {
  const now = Date.parse(data.serverTime);
  const all = data.computers.map(c => ({ ...c, is: situation(c, data.rules, now) }));
  const name = (a, b) => a.tenant.localeCompare(b.tenant, 'zh-Hans') || a.name.localeCompare(b.name, 'zh-Hans') || (a.id < b.id ? -1 : 1);
  return { todo: all.filter(c => c.is.todo).sort((a, b) => order(a.is) - order(b.is) || name(a, b)), fine: all.filter(c => !c.is.todo).sort(name) };
}

/** The button that lets a user through, for how long is in its menu. */
export function passMenu(c, computers, { cls = 'btn btn--sm', at = 'row' } = {}) {
  const id = `ip-pass-${at}-${c.id || c.tenantId}`.replace(/[^\w-]/g, '_'), more = computers.filter(x => x.tenantId === c.tenantId).length > 1;
  const item = (days, text) => `<button type="button" role="menuitem" class="menu__item" data-ip-pass="${esc(c.tenantId)}" data-days="${days}" data-who="${esc(c.tenant)}"><span>${text}</span></button>`;
  return `<span class="menu-anchor" data-key="${esc(id)}-at"><button type="button" class="${cls}" data-pass-tenant="${esc(c.tenantId)}" popovertarget="${esc(id)}" aria-haspopup="menu">放行</button>
    <span class="menu" id="${esc(id)}" popover role="menu" aria-label="放行多久">${more ? `<span class="menu__head">${esc(c.tenant)}的所有电脑</span>` : ''}${item(1, '1 天')}${item(7, '7 天')}${item(0, '一直')}</span></span>`;
}
export const unpass = (c, cls = 'btn btn--sm') => `<button type="button" class="${cls}" data-ip-unpass="${esc(c.tenantId)}" data-who="${esc(c.tenant)}">取消放行</button>`;
const confirmOne = (c, cls = 'btn btn--sm') => `<button type="button" class="${cls}" data-ip-confirm="${esc(c.id)}">停用</button>`;

function row(c, data, chosen) {
  const s = c.is, bad = c.country && data.rules.countries.includes(c.country);
  return `<tr data-key="${esc(c.id)}" class="ip-row${chosen ? ' is-chosen' : ''}">
    <td><button type="button" class="acc-open" data-ip-open="${esc(c.id)}" aria-pressed="${chosen}"><span class="acc-mail">${esc(c.tenant)}</span></button><span class="acc-note">${esc(c.name)}</span></td>
    <td class="ip-mono">${c.ip ? esc(c.ip) : '<span class="muted">—</span>'}</td>
    <td class="${bad ? 'is-wrong' : ''}">${esc(placeShort(c.place)) || '<span class="muted">—</span>'}</td>
    <td>${score(c.lookup, data.rules.line, c.asking)}</td><td>${c.lookup?.type ? esc(c.lookup.type) : c.asking ? waits : '<span class="muted">—</span>'}</td>
    <td class="ip-count${c.switches > 7 ? ' is-warn' : ''}">${c.switches}</td>
    <td><div class="ip-state"><span>${s.title ? `<b class="${s.tone === 'bad' ? 'is-wrong' : s.tone === 'warn' ? 'is-warn' : ''}">${esc(s.title)}</b>` : ''}${s.sub ? `<small>${esc(s.sub)}</small>` : ''}</span>${s.limited ? confirmOne(c) : s.held || s.would ? passMenu(c, data.computers) : ''}</div></td></tr>`;
}
const heads = '<thead><tr><th><span class="sr-only">电脑</span></th><th>当前 IP</th><th>地区</th><th>评分</th><th>类型</th><th class="ip-count">7 天换 IP</th><th><span class="sr-only">情况</span></th></tr></thead>';

const stages = { off: '关', observe: '只观察', pause: '自动停用' };
export function modeText({ region: r, score: s }) {
  if (r === s) return { off: '规则已关', observe: '只观察', pause: '自动停用已打开' }[r];
  return `地区${stages[r]}，评分${stages[s]}`;
}
const figure = (n, text) => `<div class="ip-figure"><strong class="num">${n}</strong><span>${esc(text)}</span></div>`;

export function headHTML(data, { todo }) {
  const r = data.rules, held = todo.filter(c => c.is.held), would = todo.filter(c => c.is.would), limited = todo.filter(c => c.is.limited), on = r.region === 'pause' || r.score === 'pause';
  const counted = on ? held : would;
  const by = c => new Set(on ? c.held.map(h => h.rule) : c.rules);
  const place = c => on ? (c.held.find(h => h.rule === 'region')?.text || '').replace(/^当前 IP 在/, '') : countryName(c.country || '');
  return `<div class="ip-head"><div><div class="ip-mode">${modeText(r)}</div><div class="ip-total num">${on ? '已停用' : '会停用'} ${counted.length} 台</div></div>
    ${r.region === 'off' ? '' : r.countries.slice(0, 4).map(iso => figure(counted.filter(c => by(c).has('region') && place(c) === countryName(iso)).length, countryName(iso))).join('')}
    ${r.score === 'off' ? '' : figure(counted.filter(c => by(c).has('score')).length, `低于 ${r.line} 分`)}
    <div class="ip-head__ops">${limited.length ? `<button type="button" class="btn btn--primary" data-ip-confirm-all>停用另外 ${limited.length} 台</button>` : ''}<button type="button" class="btn" data-ip-rules>规则</button></div></div>`;
}

const warn = text => `<div class="usage-note usage-note--warn" role="status">${icon('i-alert')}<span>${esc(text)}</span></div>`;
export function notesHTML(data, failed) {
  const out = [], rest = data?.resting || {};
  if (failed) out.push(`${failed}${data ? `，下面是 ${beijing(data.serverTime).slice(11)} 的结果` : ''}`);
  if (data?.problem) out.push(data.problem);
  if (rest.region && rest.region === rest.score) out.push(`${rest.region}，两条规则暂时不判断`);
  else {
    if (rest.region) out.push(`${rest.region}，地区规则暂时不判断`);
    if (rest.score) out.push(`${rest.score}，评分规则暂时不判断`);
  }
  if (data?.lookups && data.rules.score !== 'off') out.push(data.lookups === 'CleanIP 额度快用完' ? data.lookups : `${data.lookups}，评分规则暂时不判断`);
  return out.map(warn).join('');
}

const link = (href, text) => `<a href="${href}" target="_blank" rel="noopener noreferrer">${text}</a>`;
/** Required by the licence wherever regions are shown. */
export function credit(geo) {
  if (!geo) return '';
  if (!geo.loaded) return `${esc(geo.problem || '尚未安装地区库')}，地区暂时未知`;
  return `地区数据：${link('https://db-ip.com', 'IP Geolocation by DB-IP')}，${link('https://creativecommons.org/licenses/by/4.0/', 'CC BY 4.0')}${geo.stale ? `，${esc(geo.version)} 已过期` : ''}`;
}

export function listHTML(data, sorted, chosen) {
  const group = (name, list) => list.length ? `<tbody data-key="${name}"><tr class="acc-group"><th colspan="7" scope="rowgroup">${name} ${list.length}</th></tr>${list.map(c => row(c, data, c.id === chosen)).join('')}</tbody>` : '';
  if (!data.computers.length) return '<div class="empty"><div class="empty__title">还没有电脑</div></div>';
  return `<table class="ip-list">${heads}${group('要处理', sorted.todo)}${group('正常', sorted.fine)}</table>`;
}
export const footHTML = data => `<span class="num">评分查询 ${data.used} / ${data.quota}</span> <span>${credit(data.geo)}</span>`;

const fact = (name, value) => value ? `<div class="fact"><span>${name}</span><span>${value}</span></div>` : '';
const op = (name, attrs, text) => `<button type="button" class="menu__item" ${attrs}>${icon(name)}<span>${text}</span></button>`;

export function detailHTML(c, data) {
  if (!c) return '';
  const now = Date.parse(data.serverTime), s = c.is, days = c.endsAt ? Math.floor((Date.parse(c.endsAt) - now) / DAY) : null, wide = 'btn btn--primary btn--block';
  const main = s.limited ? confirmOne(c, wide) : c.pass ? unpass(c, 'btn btn--block') : s.held || s.would ? passMenu(c, data.computers, { cls: wide, at: 'pane' }) : '';
  const dot = s.tone === 'bad' ? 'dot--revoked' : s.tone === 'warn' ? 'dot--warn' : 'dot--offline';
  return `<header class="detail__head"><div><h2 tabindex="-1" id="detail-title">${esc(c.tenant)}</h2><div class="row-note">${esc(c.name)}</div></div>
      <button type="button" class="icon-btn detail__close" data-ip-close aria-label="关闭"><svg class="icon"><use href="#i-close"></use></svg></button></header>
    ${s.title ? `<div class="detail__wrong"><strong><span class="dot ${dot}"></span>${esc(s.why ? `${s.title}，${s.why}` : s.title)}</strong>${s.title === '不能停用' ? `<p>${s.sub}</p>` : ''}${main}</div>` : ''}
    <div class="facts">${fact('当前 IP', c.ip ? `<span class="ip-mono">${esc(c.ip)}</span>` : '没有记录')}${fact('地区', esc(placeText(c.place)))}
      ${fact('评分', c.ip ? score(c.lookup, data.rules.line, c.asking) : '')}${fact('AI 订阅', c.lookup?.ai ?? '')}${fact('类型', esc([c.lookup?.type, natures[c.nature] || c.nature].filter(Boolean).join('，')))}
      ${fact(c.fresh ? '用了' : '最后看到', c.since ? c.fresh ? span(now - Date.parse(c.since)) : beijing(c.seen).slice(5, 16) : '')}
      ${fact('本机登录', c.held?.length ? c.cleaning ? '还没有退出' : '已恢复原登录' : '')}${fact('放行', c.pass ? PASSED(c) || '一直' : '')}${fact('低分继续使用', c.waived ? `${beijing(c.waived).slice(5, 16)} 确认` : '')}
      ${fact('账号', esc(c.account || ''))}${fact('剩余天数', days === null ? '' : days < 1 ? '不到 1 天' : `${days} 天`)}</div>
    <div class="detail__ops">${op('i-log', `data-ip-user="${esc(c.tenantId)}" data-device="${esc(c.id)}"`, '变化记录')}${c.ip ? op('i-info', `data-ip-address="${esc(c.ip)}"`, 'IP 详情') : ''}${op('i-users', `data-tenant-edit="${esc(c.tenantId)}"`, '用户资料')}</div>`;
}

// ---------- the time line of a computer ----------

/** What happened to a computer while it had an address. */
function noteOf(r, changes) {
  const from = Date.parse(r.start), to = r.open ? Infinity : Date.parse(r.end) + 15000;
  const within = changes.filter(c => c.deviceId === r.deviceId && c.at * 1000 >= from && c.at * 1000 <= to);
  const pause = within.findLast(c => c.kind === 'pause'), hit = within.findLast(c => c.kind === 'hit');
  const c = pause || hit;
  return c ? { bad: !!pause, text: `${pause ? '已停用' : '会停用'}，${clockOf(c.at * 1000)} 起` } : null;
}
const events = { ban: c => [`${c.detail} 被封`, 'is-wrong', 'dot--revoked'], pass: c => [`放行${c.detail === '一直' ? '' : ' ' + c.detail}`, '', 'dot--online'], unpass: () => ['取消放行', '', 'dot--offline'], continue: c => [`评分 ${c.score ?? 0}，用户确认继续使用`, 'is-warn', 'dot--warn'] };

function dayName(at, now) {
  const [y, m, d] = beijing(at).slice(0, 10).split('-').map(Number), today = beijing(now).slice(0, 10).split('-').map(Number);
  if (midnight(at) === midnight(now)) return '今天';
  return `${y !== today[0] ? `${y} 年 ` : ''}${y !== today[0] || m !== today[1] ? `${m} 月 ` : ''}${d} 日`;
}

/** The addresses, gaps and events of a user by day, the latest first. */
export function timelineHTML(page, more, { deviceId = '' } = {}) {
  const now = Date.parse(page.asOf), oldest = page.next && page.records.length ? Date.parse(page.records.at(-1).start) : Date.parse(page.from);
  const mine = (more?.changes || []).filter(c => events[c.kind] && c.at * 1000 >= oldest && c.at * 1000 <= now + MIN && (!c.deviceId || !deviceId || c.deviceId === deviceId));
  const rows = [...page.records.map(r => ({ at: Date.parse(r.start), r })), ...mine.map(c => ({ at: c.at * 1000, c }))].sort((a, b) => b.at - a.at);
  const days = new Map();
  for (const x of rows) {
    const key = midnight(x.at);
    if (!days.has(key)) days.set(key, []);
    days.get(key).push(x);
  }
  const several = !deviceId && new Set(page.records.map(r => r.deviceId)).size > 1;
  return [...days].map(([key, list]) => `<section class="ip-day" data-key="day-${key}"><h3>${dayName(key, now)}</h3><div>${list.map(({ r, c, at }) => {
    if (c) {
      const [text, cls, dot] = events[c.kind](c);
      return `<div class="ip-event" data-key="c${c.id}"><time>${clockOf(at)}</time><span class="${cls}"><i class="dot ${dot}"></i>${esc(text)}</span></div>`;
    }
    const time = r.startedBeforeWindow ? '更早' : clockOf(at), lasts = span((r.open ? now : Date.parse(r.end)) - at), exact = `${beijing(r.start)} 到 ${r.open ? '现在' : beijing(r.end)}`;
    const who = several ? `<small>${esc(r.deviceName)}</small>` : '';
    if (r.kind === 'gap') return `<div class="ip-step ip-step--gap" data-key="r${r.id}" title="${exact}"><time>${time}</time><span>没有记录${who}</span><span class="ip-step__long">${lasts}</span></div>`;
    const note = noteOf(r, more?.changes || []), bad = r.country && more?.countries?.includes(r.country);
    return `<button type="button" class="ip-step" data-key="r${r.id}" data-ip-address="${esc(r.ip)}" title="${exact}"><time>${time}</time><span class="ip-mono">${esc(r.ip)}${who}</span>
      <span class="${bad ? 'is-wrong' : ''}">${esc(placeShort(r.place)) || '地区未知'}</span><span>${score(r.lookup, more?.line ?? 0)}</span><span class="ip-step__type">${esc(r.lookup?.type || '')}</span>
      <span class="ip-step__long">${lasts}</span><b class="${note ? note.bad ? 'is-wrong' : 'is-warn' : ''}">${note ? note.text : ''}</b>${icon('i-chevron')}</button>`;
  }).join('')}</div></section>`).join('');
}

/** One computer's addresses as a band: the colour is the country. */
export function bandHTML(page, more) {
  const from = Date.parse(page.from), now = Date.parse(page.asOf), all = now - from;
  if (!(all > 0)) return '';
  const x = at => Math.min(100, Math.max(0, (at - from) / all * 100)), pct = n => n.toFixed(3) + '%';
  const colours = new Map();
  const parts = [...page.records].reverse().map(r => {
    const a = x(Date.parse(r.start)), w = x(r.open ? now : Date.parse(r.end)) - a, bad = r.country && more?.countries?.includes(r.country), name = r.place ? placeShort({ ...r.place, city: '' }).split(' · ').at(-1) : '';
    if (r.kind !== 'gap' && !bad && !colours.has(name)) colours.set(name, colours.size % 3);
    const cls = r.kind === 'gap' ? 'is-gap' : bad ? 'is-listed' : 'is-c' + colours.get(name);
    return `<i class="${cls}" style="left:${pct(a)};width:${pct(w)}" title="${r.kind === 'gap' ? '没有记录' : esc(placeShort(r.place))}">${r.kind !== 'gap' && w > 5 + name.length ? esc(name) : ''}</i>`;
  });
  const count = Math.round(all / DAY), step = Math.max(1, Math.ceil(count / 10)) * DAY, days = [];
  for (let d = midnight(now); d >= from; d -= step) days.unshift(d);
  if (days.length < 2 && all <= 2 * DAY) for (let h = Math.ceil(from / (4 * HOUR)) * 4 * HOUR; h < now; h += 4 * HOUR) days.push(h);
  const hours = all <= 2 * DAY, week = '日一二三四五六';
  const labels = [...new Set(days)].filter(d => !hours || d !== midnight(now)).map(d => {
    const at = new Date(d + 8 * HOUR);
    return `<span ${x(d) > 90 ? 'style="right:0"' : `style="left:${pct(x(d))}"`}>${hours ? clockOf(d) : count <= 8 ? `<b>${d === midnight(now) ? '今天' : at.getUTCDate()}</b> 周${week[at.getUTCDay()]}` : `${at.getUTCMonth() + 1}-${pad(at.getUTCDate())}`}</span>`;
  }).join('');
  const bans = (more?.changes || []).filter(c => c.kind === 'ban' && c.at * 1000 >= from && c.at * 1000 <= now).map(c => {
    const at = x(c.at * 1000);
    return `<span class="is-wrong${at > 80 ? ' is-end' : ''}" style="${at > 80 ? `right:${pct(100 - at)}` : `left:${pct(at)}`}"><i class="dot dot--revoked"></i>${clockOf(c.at * 1000)} 账号被封</span>`;
  }).join('');
  return `<div class="ip-band" aria-hidden="true">${parts.join('')}</div><div class="ip-axis" aria-hidden="true">${labels}</div>${bans ? `<div class="ip-bans" aria-hidden="true">${bans}</div>` : ''}`;
}

// ---------- one address ----------

const uses = { ai_subscription: 'AI 订阅', office: '办公', search: '搜索', signup: '注册', payment: '支付', crypto: '加密货币', ecommerce: '电商', advertising: '广告', ticketing: '订票', facebook: 'Facebook', twitter: 'Twitter', tiktok: 'TikTok', youtube: 'YouTube', netflix: 'Netflix', disney_plus: 'Disney+', gaming: '游戏' };
const limits = { type: '类型', clean: '纯净度' };
const flags = { vpn: 'VPN', proxy: '代理', residential_proxy: '住宅代理', tor: 'Tor', relay: '中继', hosting: '机房', abuser: '滥用', mobile: '移动网络', anycast: '任播', bogon: '保留地址' };
const calm = ['mobile', 'anycast'];
const levels = { low: '低', 'very low': '很低', neutral: '中', medium: '中', elevated: '偏高', high: '高', 'very high': '很高', critical: '很高' };
const natures = { native: '原生', broadcast: '广播', dns: 'DNS' };
const kv = (name, value, cls = '') => value === '' || value == null ? '' : `<div class="fact"><span>${name}</span><span class="${cls}">${value}</span></div>`;

function chart(history, line) {
  // One point a day at most, the last ones, the oldest on the left.
  const days = new Map();
  for (const h of history) { const d = beijing(h.at).slice(5, 10); if (h.score != null && !days.has(d)) days.set(d, h.score); }
  const points = [...days].slice(0, 7).reverse();
  if (points.length < 2) return '';
  const all = [...points.map(p => p[1]), line], lo = Math.min(...all) - 4, hi = Math.max(...all) + 8;
  const X = i => 18 + i * 364 / (points.length - 1), Y = v => 104 - (v - lo) / (hi - lo) * 92;
  return `<svg class="ip-chart" viewBox="0 0 400 132" role="img" aria-label="评分变化：${points.map(p => `${p[0]} ${p[1]}`).join('，')}"><path class="ip-chart__line" d="M0 ${Y(line).toFixed(1)}H400"/><text class="ip-chart__limit" x="400" y="${(Y(line) - 6).toFixed(1)}" text-anchor="end">${line}</text>
    <polyline points="${points.map((p, i) => `${X(i).toFixed(1)},${Y(p[1]).toFixed(1)}`).join(' ')}"/>${points.map((p, i) => `<circle cx="${X(i).toFixed(1)}" cy="${Y(p[1]).toFixed(1)}" r="${i === points.length - 1 ? 5 : 3.2}"/><text x="${X(i).toFixed(1)}" y="${(Y(p[1]) - 10).toFixed(1)}" text-anchor="middle" class="ip-chart__value">${p[1]}</text><text x="${X(i).toFixed(1)}" y="128" text-anchor="middle">${p[0]}</text>`).join('')}</svg>`;
}

export function addressHTML(a, now) {
  const v = a.latest, line = a.line ?? 60, last = a.history?.[0], big = (name, n, extra = '', cls = '') => `<div><div class="ip-mode">${name}</div><div class="ip-big ${cls}">${n ?? '—'}${extra}</div></div>`;
  const n = v?.network || {}, l = v?.location || {}, risk = v?.risk || {}, bars = v?.scenario_scores || {}, by = v?.scenario_limited_by || {};
  // The latest answer is raw. Match the score columns used in the list.
  const percent = n => Number.isFinite(n) && n >= 0 && n <= 100 ? Math.trunc(n) : undefined;
  const total = percent(v?.cleanip_score);
  const names = [...Object.keys(uses), ...Object.keys(bars).filter(k => !uses[k])].filter(k => percent(bars[k]) != null);
  const level = String(risk.level ?? '');
  const people = `<section><h2>谁在用</h2>${a.users.length ? a.users.map(u => `<div class="ip-user"><b>${esc(u.tenant)}</b><span>${esc(u.device)}</span><span>${beijing(u.from).slice(5, 16)} 到${u.open ? '现在' : ` ${beijing(u.to).slice(5, 16)}`}</span></div>`).join('') : '<div class="muted">没有记录</div>'}</section>`;
  if (!v) return `<div class="ip-top">${big('评分', null)}</div><div class="ip-cols"><section><h2>网络</h2>${kv('地区库', esc(placeText(a.place)) || '未知')}</section>${people}</div>`;
  return `<div class="ip-top">${big('评分', total, v.grade ? `<small>${esc(v.grade)}</small>` : '', total < line ? 'is-wrong' : '')}${big('AI 订阅', percent(bars.ai_subscription))}${chart(a.history || [], line)}</div>
    <div class="ip-cols"><section><h2>风险</h2>${kv('等级', esc(levels[level.toLowerCase()] || level), /high|critical/i.test(level) ? 'is-wrong' : '')}${kv('举报', risk.abuse_reports != null ? `${esc(risk.abuse_reports)} 次` : '')}${Object.entries(flags).filter(([k]) => typeof risk[k] === 'boolean').map(([k, name]) => kv(name, risk[k] ? '是' : '否', risk[k] ? calm.includes(k) ? '' : 'is-wrong' : 'muted')).join('')}</section>
      <section><h2>用途<small>受限于</small></h2>${names.map(k => `<div class="ip-use${k === 'ai_subscription' ? ' is-main' : ''}"><span>${esc(uses[k] || k)}</span><i><i style="width:${percent(bars[k])}%"></i></i><b class="num">${percent(bars[k])}</b><small>${esc(limits[by[k]] || by[k] || '')}</small></div>`).join('')}</section>
      <section><h2>网络</h2>${kv('类型', esc([last?.type, natures[v.native_or_broadcast] || v.native_or_broadcast].filter(Boolean).join('，')))}${kv('地区', esc([l.country, l.region, l.city].filter(Boolean).join(' · ')))}${kv('地区库', esc(placeText(a.place)))}${kv('时区', esc(l.timezone))}${kv('ASN', n.asn ? `AS${esc(n.asn)}` : '')}${kv('运营方', esc(n.organization || n.as_name))}${kv('运营商', esc(n.isp))}${kv('公司', esc(n.company))}${kv('号段', esc(n.prefix), 'ip-mono')}${kv('注册机构', esc(n.rir))}${kv('主机名', esc(n.hostname), 'ip-mono')}${kv('数据时间', beijing(v.data_as_of).slice(5, 16))}${kv('查询时间', beijing(a.at).slice(5, 16))}</section></div>
    <div class="ip-cols ip-cols--end">${people}<section><h2>原始返回</h2><div class="fact"><span>${a.history.length} 次查询</span><button type="button" class="fact__go" data-ip-raw>查看${icon('i-chevron')}</button></div></section></div>`;
}

// ---------- the rules ----------

const seg = (name, on, label) => `<div class="segmented" role="radiogroup" aria-label="${label}">${Object.entries(stages).map(([k, text]) => `<button type="button" role="radio" class="segmented__item${k === on ? ' is-active' : ''}" data-ip-stage="${name}" data-to="${k}" aria-checked="${k === on}">${text}</button>`).join('')}</div>`;
export function rulesHTML(r, passed) {
  return `<div class="ip-rules"><section><div class="ip-rule"><b>不支持的地区</b>${seg('region', r.region, '不支持的地区')}</div>
      <div class="ip-chips">${r.countries.map(iso => `<button type="button" class="ip-chip" data-ip-country="${esc(iso)}" aria-label="移除${esc(countryName(iso))}">${esc(countryName(iso))}${icon('i-close')}</button>`).join('')}
        <select class="select select--sm" id="ip-add" aria-label="添加地区"><option value="">添加</option>${otherCountries(r.countries).map(([iso, name]) => `<option value="${iso}">${esc(name)}</option>`).join('')}</select></div></section>
    <section><div class="ip-rule"><label for="ip-line"><b>评分低于</b></label><input class="input" id="ip-line" type="number" inputmode="numeric" min="1" max="100" value="${esc(r.line)}">${seg('score', r.score, '评分低于')}</div></section>
    ${passed.length ? `<section><details><summary><b>已放行</b><span>${passed.length} 位客户</span></summary>${passed.map(c => `<div class="fact"><span>${esc(c.tenant)}</span><span class="ip-passed">${PASSED(c) || '一直'}${unpass(c)}</span></div>`).join('')}</details></section>` : ''}
    <div class="form-error" role="alert" id="ip-error" hidden></div></div>`;
}
/** Who will be paused by switching on, before it happens. */
export function sureHTML(list, line) {
  return `<p>这 ${list.length} 台电脑会马上退出账号，ChatGPT 会重启。</p><div class="ip-sure">${list.map(c => `<div class="ip-user"><b>${esc(c.tenant)}</b><span>${esc(c.name)}</span><span>${esc([(c.rules || []).includes('region') ? placeShort(c.place) || countryName(c.country) : '', (c.rules || []).includes('score') ? `评分 ${c.lookup?.score ?? `低于 ${line}`}` : ''].filter(Boolean).join('，'))}</span></div>`).join('')}</div><div class="form-error" role="alert" id="ip-error" hidden></div>`;
}
