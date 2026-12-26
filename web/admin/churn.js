import { api, createLatestRequest } from '../api.js';
import { copyText, esc, fmtPlan } from '../format.js';
import { menu, menuItem } from '../menu.js';
import { morph } from '../motion.js';

const labels = { first: '还没用上', idle: '最近没用', expired: '到期没续' };
export const scripts = {
  first: '你好，之前登录顺利吗？如果还卡在哪一步，告诉我屏幕上的提示，我来帮你看看。',
  idle: '你好，最近用 Codex 还顺手吗？如果遇到问题，我可以帮你一起看看。',
  expired: '你好，之前的套餐已经到期了。还需要继续用吗？有问题可以随时找我。',
};
const icon = name => `<svg class="icon" aria-hidden="true"><use href="#i-${name}"></use></svg>`;
const date = new Intl.DateTimeFormat('zh-CN', { timeZone: 'Asia/Shanghai', month: 'long', day: 'numeric' });
const day = at => date.format(at * 1000);
const ago = (now, at) => Math.max(0, Math.floor((now - at) / 86400));
function elapsed(v, now) {
  if (v.kind === 'first') return `交付 ${ago(now, v.start)} 天`;
  if (v.kind === 'idle') return `${ago(now, v.last)} 天没用`;
  return `到期 ${ago(now, v.end)} 天`;
}
function clue(v) {
  if (v.kind === 'first') return v.errors ? `登录报错 ${v.errors} 次` : v.seen ? '电脑已上线，未见成功登录' : '还没有绑定电脑';
  if (v.kind === 'idle') return v.frequency === 1 ? '平时几乎每天都用' : `平时约每 ${v.frequency} 天用一次`;
  return v.renewals ? `已连续续费 ${v.renewals} 次` : `${esc(fmtPlan(v.plan))} · ${day(v.end)} 到期`;
}
const attrs = (action, v) => `data-visit="${action}" data-id="${esc(v.id)}"`;
function line(v, now, selected) {
  const name = esc(v.name);
  // The coupon action belongs in this menu once the shop supports it.
  const more = menuItem(attrs('copy', v), '复制联系话术', { icon: 'i-copy' }) +
    menuItem(attrs('mark', v), '标记已联系', { icon: 'i-check' });
  return `<div data-key="visit-${esc(v.id)}" class="visit-row${selected ? ' is-chosen' : ''}">
    <button class="visit-name" ${attrs('detail', v)}>${name}</button>
    <span class="visit-kind${v.kind === 'first' ? ' is-warn' : ''}">${labels[v.kind]}</span>
    <span class="visit-age" data-kind="${labels[v.kind]}">${elapsed(v, now)}</span>
    <span class="visit-clue">${clue(v)}</span>
    <div class="visit-ops"><button class="btn btn--sm" aria-label="${name}的详情" ${attrs('detail', v)}>详情</button>
    ${menu('visit-' + v.id, v.name + '的操作', more)}</div></div>`;
}
function detail(v, now) {
  const facts = [['套餐', fmtPlan(v.plan)]];
  if (v.kind === 'first') facts.push(['交付日期', day(v.start)]);
  if (v.last) facts.push(['上次使用 Codex', day(v.last)]);
  if (v.seen) facts.push(['最近在线', new Date(v.seen * 1000).toLocaleString('zh-CN', { timeZone: 'Asia/Shanghai', month: 'long', day: 'numeric', hour: '2-digit', minute: '2-digit' })]);
  if (v.errors) facts.push(['登录报错', v.errors + ' 次']);
  if (v.kind === 'first') facts.push(['成功登录', '暂无记录']);
  if (v.days) facts.push(['此前 28 天', '用过 ' + v.days + ' 天'], ['使用频率', '约每 ' + v.frequency + ' 天一次']);
  if (v.renewals) facts.push(['连续续费', v.renewals + ' 次']);
  facts.push(['到期日期', day(v.end)]);
  return `<aside class="detail visit-detail is-open" aria-labelledby="visit-title" data-key="detail-${esc(v.id)}">
    <div class="detail__head"><h2 id="visit-title" tabindex="-1">${esc(v.name)}</h2>
    <button class="icon-btn detail__close" aria-label="关闭详情" data-visit="close">${icon('close')}</button></div>
    <div class="visit-sub${v.kind === 'first' ? ' is-warn' : ''}">${labels[v.kind]} · ${elapsed(v, now)}</div>
    <dl class="visit-facts">${facts.map(([a,b]) => `<div><dt>${a}</dt><dd>${esc(b)}</dd></div>`).join('')}</dl>
    <div class="visit-talk-head"><strong>联系话术</strong><button class="link-btn" ${attrs('copy', v)}>${icon('copy')}复制</button></div>
    <p class="visit-talk">${scripts[v.kind]}</p>
    <button class="btn btn--primary btn--block" ${attrs('mark', v)}>${icon('check')}标记已联系</button></aside>`;
}
function notice(mark) {
  return mark ? `<div class="visit-note" role="status">${icon('check')}<span>已联系「${esc(mark.name)}」，${day(mark.until)}恢复提醒</span>
    <button class="link-btn" ${attrs('undo', mark)}>撤销</button></div>` : '';
}

export function visitsHTML({ data, summary, history, chosen, mark, failed }) {
  if (failed) return '<div class="visit-note" role="alert">回访名单加载失败<button class="link-btn" data-visit="retry">重试</button></div>';
  if (!data || data.loading) return summary ? '' : '<p class="row-note" role="status">正在加载…</p>';
  const { items, total, offset, expired, renewed, now } = data;
  const month = expired ? `<span class="visit-month">本月到期 ${expired} 人，续了 ${renewed} 人</span>` : '';
  if (summary) {
    if (!total) return notice(mark);
    return `<section class="visit-mini" data-key="visits">${notice(mark)}
      <div class="visit-head"><h2 class="panel__title">待回访</h2>${month}
      <button class="link-btn" data-visit="all">查看全部 ${total} 人${icon('chevron')}</button></div>
      ${items.map(v => line(v, now, false)).join('')}</section>`;
  }
  const groups = Object.entries(labels).map(([kind, title]) => {
    const rows = items.filter(v => v.kind === kind);
    if (!rows.length) return '';
    return `<section class="visit-set" data-key="${kind}"><h2 class="visit-group${kind === 'first' ? ' is-warn' : ''}">${title}${total === items.length ? ` <span>${rows.length} 人</span>` : ''}</h2>
      ${rows.map(v => line(v, now, v.id === chosen?.id)).join('')}</section>`;
  }).join('');
  const contacts = history ? items.map(v => `<div class="visit-note" data-key="${esc(v.id)}"><span>${esc(v.name)} · ${day(v.contacted)}已联系</span>
    <button class="link-btn" ${attrs('undo', v)}>恢复提醒</button></div>`).join('') : '';
  const pager = total > items.length ? `<div class="pager"><span>${offset + 1}–${offset + items.length} / ${total}</span>
    ${offset ? '<button class="btn btn--sm" data-visit="prev">上一页</button>' : ''}
    ${offset + items.length < total ? '<button class="btn btn--sm" data-visit="next">下一页</button>' : ''}</div>` : '';
  return `<section class="visit-full">
    <div class="visit-switch"><div class="segmented">
    <button data-visit="all" aria-pressed="${!history}" class="segmented__item${history ? '' : ' is-active'}">待回访${history ? '' : ' ' + total}</button>
    <button data-visit="history" aria-pressed="${!!history}" class="segmented__item${history ? ' is-active' : ''}">已联系</button></div>${month}</div>
    ${notice(mark)}<div class="${chosen ? 'accounts-page' : ''}"><div class="visit-list">
      ${contacts || groups || `<p class="row-note">${history ? '暂无联系记录' : '暂无待回访客户'}</p>`}${pager}</div>
    ${chosen ? detail(chosen, now) : ''}</div></section>`;
}

export function createVisits({ workspace, navigate, redraw, toast }) {
  const reads = createLatestRequest(), actions = createLatestRequest();
  let view = '', state = {}, timer, noticeTimer, busy = false, origin = 'overview', opening;
  function draw() {
    if (view === 'overview') redraw();
    if (view === 'churn') morph(workspace, visitsHTML(state));
  }
  function clearMark() {
    clearTimeout(noticeTimer);
    state.mark = null;
  }
  async function load(offset = 0, open) {
    if (!view) return;
    clearTimeout(timer);
    const task = reads.next(view);
    const mode = state.summary ? 'summary' : state.history ? 'contacted' : 'all';
    try {
      const data = await api.visits(mode, offset, task);
      if (!reads.isCurrent(task)) return;
      state.data = data;
      state.failed = false;
      if (data.loading) timer = setTimeout(() => load(offset, open), 3000);
      else if (open && data.items.some(v => v.id === open.id && v.version === open.version)) state.chosen = open;
      else if (state.chosen && !data.items.some(v => v.id === state.chosen.id && v.version === state.chosen.version)) state.chosen = null;
      if (!data.loading) timer = setTimeout(() => load(data.offset), 60000);
    } catch (err) {
      if (!reads.isCurrent(task)) return;
      state.data = state.chosen = null;
      state.failed = err.status !== 404 || !state.summary;
      if (state.failed) timer = setTimeout(() => load(offset, open), 60000);
    }
    draw();
    if (open && state.chosen) document.getElementById('visit-title')?.focus();
    if (open && !state.data?.loading && !state.chosen && !state.failed) toast('客户状态已变化，已更新名单');
  }
  function enter(next) {
    if (view === next) return;
    reads.abort();
    actions.abort();
    clearTimeout(timer);
    clearMark();
    busy = false;
    view = next;
    state = { summary: next === 'overview' };
    if (view) load(0, opening);
    opening = null;
  }
  function close() {
    const id = state.chosen?.id;
    state.chosen = null;
    draw();
    if (id) workspace.querySelector(`[data-visit="detail"][data-id="${CSS.escape(id)}"]`)?.focus();
  }
  async function copy(row) {
    const page = state;
    // Safari needs the write in the click handler. The audit runs independently
    // of the action lock, even if the administrator leaves the page.
    const writing = copyText(scripts[row.kind]).catch(() => false);
    const audit = api.visitAction(row.id, 'copy', row.version).then(() => null, err => err);
    const copied = await writing;
    if (state !== page) return;
    toast(copied ? '已复制' : '请打开详情手动复制', copied ? 'success' : 'error');
    audit.then(err => {
      if (!err || state !== page) return;
      if (err.status !== 409) {
        toast(copied ? '已复制，操作记录写入失败' : '操作记录写入失败', 'error');
        return;
      }
      // A later mark, page change or another customer's details take priority.
      if (!state.data?.items.some(v => v.id === row.id && v.version === row.version)) return;
      toast('客户状态已变化，请核对后再联系', 'error');
      if (state.chosen?.id === row.id) state.chosen = null;
      load(state.data.offset);
    });
  }
  async function click(button) {
    const { visit: action, id } = button.dataset;
    if (busy) return;
    if (action === 'close') return close();
    if (action === 'retry') return load();
    if (action === 'all' && view !== 'churn') {
      origin = view || 'tenants';
      navigate('churn');
      return;
    }
    const { data, mark } = state;
    if (!data || data.loading) return;
    if (['all', 'history', 'prev', 'next'].includes(action)) {
      clearMark();
      state.chosen = null;
      const page = action === 'prev' || action === 'next';
      if (!page) state.history = action === 'history';
      state.data = null;
      draw();
      return load(page ? data.offset + (action === 'next' ? 30 : -30) : 0);
    }
    const row = action === 'undo' && mark?.id === id ? mark : data.items.find(v => v.id === id);
    if (!row) return;
    if (action === 'copy') return copy(row);
    busy = true;
    const request = actions.next(id);
    try {
      const result = await api.visitAction(id, action, row.version, request);
      if (!actions.isCurrent(request)) return;
      clearMark();
      if (action === 'detail') {
        if (state.summary) {
          origin = 'overview';
          opening = result;
          navigate('churn');
          return;
        }
        state.chosen = result;
        draw();
        document.getElementById('visit-title')?.focus();
        return;
      }
      if (action === 'mark') {
        state.mark = { id, name: row.name, version: result.mark, until: result.until };
        noticeTimer = setTimeout(() => { clearMark(); draw(); }, 10000);
      }
      state.chosen = null;
      await load(data.offset);
    } catch (err) {
      if (!actions.isCurrent(request)) return;
      toast(err.message, 'error');
      state.chosen = null;
      await load(data.offset);
    } finally {
      if (actions.isCurrent(request)) busy = false;
    }
  }
  workspace.addEventListener('keydown', e => {
    if (view !== 'churn' || !state.chosen || e.defaultPrevented) return;
    if (e.key === 'Escape') { e.preventDefault(); close(); }
    if (e.key === 'Tab' && !matchMedia('(min-width: 1240px)').matches) {
      const buttons = [...workspace.querySelectorAll('.visit-detail button')];
      if (document.activeElement === buttons.at(e.shiftKey ? 0 : -1) || e.shiftKey && e.target.id === 'visit-title') {
        e.preventDefault();
        buttons.at(e.shiftKey ? -1 : 0)?.focus();
      }
    }
  });
  return { enter, click, draw, summary: () => view === 'overview' ? visitsHTML(state) : '',
    reload: () => load(state.data?.offset), back: () => navigate(origin), origin: () => origin };
}
