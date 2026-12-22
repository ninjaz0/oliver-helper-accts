// popover.js — tray popover (docs/desktop-ui-design.md §6.1).
import {
  h, fill, brand, btn, call, on, reconcile, setDrawer, preserveFocus, spinner,
  statusPill, budgetRows, accountRow, groupHeader, swapChip, confirmDrawer, swapDrawer,
  NoticeQueue, noticeSlot, renderNoticeSlot, renderUpdateBar,
  actionIcon, actionBusyLabel, installGuards, createSession, closeMenu, finishBoot,
  lifecycleOf, isReadOnly, accountsLocked, lifecycleTexts, renderLifecycle, acctHint, createQuitFlow, quitContent,
} from './ui.js';
import { createExclusiveCard } from './exclusive.js';

const MAX_HEIGHT = 640;
const WIDTH = 336;

const S = {
  busy: null,   // primary action id, 'switch:<rowId>', 'swap', 'return', 'life:<op>'
  drawer: null, // null | 'return' | 'swap' | 'quit' | {type: 'switch', item}
};

const session = createSession(render);
const notices = new NoticeQueue(render);
const exclusive = createExclusiveCard({ op, onError: (text) => notices.error(text), redraw: render });

const pop = document.querySelector('.popover');
const head = document.getElementById('head');
const card = document.getElementById('card');
const actions = document.getElementById('actions');
const updateBar = document.getElementById('update');
const foot = document.getElementById('foot');
const life = document.getElementById('life');

const crashBanner = h('div', { class:'notice notice--warn crash-banner', hidden:true });
head.after(crashBanner);
async function refreshCrashes() {
  crashBanner.hidden = true;
  if (session.snap?.config?.autoSendCrashReports) return;
  try {
    const list = await call('get_pending_crashes');
    if (!list?.length) return;
    fill(crashBanner, h('div', { class:'notice__body' }, 'Oliver ACCTS 上次意外退出'),
      h('div', { class:'notice__end' },
        btn({ label:'发送报告', variant:'ghost', size:'sm', onClick:() =>
          call('open_window', { window:'settings', tab:'general', section:'feedback',
            prefill:{ kind:'crash', category:'crash', crashIds:list.map(c => c.id) } }).catch(e => notices.error(e.message)) }),
        btn({ label:'忽略', variant:'ghost', size:'sm', onClick:async () => {
          try { await call('dismiss_crash', { all:true }); crashBanner.hidden = true; }
          catch (e) { notices.error(e.message); }
        } })));
    crashBanner.hidden = false;
  } catch (e) { notices.error(e.message); }
}
const slot = noticeSlot();
document.getElementById('notices').replaceWith(slot);

const returnDrawer = confirmDrawer({
  key: 'ret', gapless: true, text: '将上传最新凭据并恢复原登录。', confirmLabel: '确认归还', busyLabel: '归还中…',
  onConfirm: doReturn, onCancel: closeDrawers,
});
document.getElementById('return-drawer').replaceWith(returnDrawer.el);

const switchDrawer = confirmDrawer({
  key: 'sw', text: '将先归还当前账号，再切换到目标账号。', confirmLabel: '归还并切换', busyLabel: '切换中…',
  onConfirm: () => S.drawer && S.drawer.item && doSwitch(S.drawer.item), onCancel: closeDrawers,
});
const swap = swapDrawer({ onSubmit: doSwap, onCancel: closeDrawers });

// Quit confirmation (contract §3/§4): a gapless drawer under the footer power button.
const quit = createQuitFlow(onQuitChange);
const quitPanel = h('div', { class: 'drawer__panel', role: 'group', 'aria-label': '退出 Oliver ACCTS' });
const quitDrawer = h('div', { class: 'drawer drawer--gapless drawer--quit' }, h('div', { class: 'drawer__inner' }, quitPanel));
quitDrawer.inert = true;
document.getElementById('quit-drawer').replaceWith(quitDrawer);
session.onQuitRequested = (p) => {
  if (!p.window || p.window === 'popover') quit.start();
};

const cloudList = h('div', { class: 'acct-list', role: 'list', 'aria-label': '云端' });
const localList = h('div', { class: 'acct-list', role: 'list', 'aria-label': '本机' });
const loading = h('div', { class: 'pop-loading', 'aria-label': '正在加载' }, spinner());

// ---------- rendering ----------

function render() {
  const snap = session.snap;
  const v = session.view;
  const lc = lifecycleOf(v);
  const ro = isReadOnly(v);
  renderHead(v);
  // Read-only rejects every write (contract §4): a confirm drawer left open would only fail.
  if ((ro || lc.conflicts?.length) && S.drawer && S.drawer !== 'quit') closeDrawers(true, true);
  const list = notices.items(v, session.coreError, { exclude: lifecycleTexts(lc), readOnly: ro, egress: session.egressNotice });
  renderNoticeSlot(slot, list, notices.page, noticeHandlers);
  renderLifecycle(life, v, {
    busy: S.busy, hintPlaced: !!hintRowId(v), exportLabel: '导出诊断', handlers: lifeHandlers,
  });
  renderCard(snap, v);
  renderActions(snap, v);
  renderUpdateBar(updateBar, session.update, {
    disabled: ro,
    apply: () => call('apply_update_now').catch((e) => notices.error(e.message)),
    details: () => call('open_window', { window: 'settings', tab: 'general', section: 'update' }).catch(() => {}),
  });
  renderFoot(snap, ro);
  renderQuit(lc);
  returnDrawer.render();
  switchDrawer.render();
  swap.render();
}

/** Row under which the long-offline hint goes: the active cloud account, unless a pending-return card carries it. */
function hintRowId(v) {
  const lc = lifecycleOf(v);
  if (!lc.longOfflineHint || lc.pendingReturn) return '';
  const it = ((v && v.switcherItems) || []).find((i) => i.source === 'cloud' && i.isActive);
  return it ? it.id : '';
}

const lifeHandlers = {
  recheck: () => op('life:recheck', () => call('resolve_conflict', { action: 'recheck' })),
  keepLocal: () => op('life:keep', () => call('resolve_conflict', { action: 'keep_local' })),
  retryReturn: () => op('life:retry', () => call('retry_pending_return')),
  retryStop: () => op('life:stop', () => call('stop_hosting')),
  exportDiagnostics: () => call('open_window', { window: 'settings', tab: 'general', section: 'maintenance' })
    .catch((e) => notices.error(e.message)),
};

function renderHead(v) {
  const title = v ? v.headerTitle : 'Oliver ACCTS';
  const sub = v ? v.headerSubtitle : '';
  const pillView = v || { statusText: '连接中', pillTone: 'busy' };
  fill(head,
    brand(24),
    h('div', { class: 'pop-head__text' },
      h('div', { class: 'pop-head__title', title }, title),
      sub ? h('div', { class: 'pop-head__sub', title: sub }, sub) : null),
    statusPill(pillView),
  );
}

function rowsFor(items, v, listEl) {
  const locked = !!S.busy || accountsLocked(v);
  listEl.classList.toggle('is-locked', locked);
  const hintId = hintRowId(v);
  const nodes = [];
  for (const item of items) {
    nodes.push(accountRow(item, {
      mode: 'popover',
      disabled: accountsLocked(v),
      switching: S.busy === 'switch:' + item.id,
      onClick: onRowClick,
    }));
    if (item.id === hintId) nodes.push(acctHint(lifecycleOf(v).longOfflineHint));
    if (S.drawer && S.drawer.type === 'switch' && S.drawer.item.id === item.id) nodes.push(switchDrawer.el);
  }
  preserveFocus(listEl, () => reconcile(listEl, nodes));
  return listEl;
}

function renderCard(snap, v) {
  if (!snap || !v) {
    reconcile(card, [loading]);
    return;
  }
  const items = v.switcherItems || [];
  const cloud = items.filter((i) => i.source === 'cloud');
  const isExclusive = snap.enrolled && v.userKind === 'exclusive';
  // The exclusive card fills this window; personal logins stay in settings.
  const local = isExclusive ? [] : items.filter((i) => i.source !== 'cloud');
  card.classList.toggle('is-exclusive', isExclusive);
  if (!isExclusive) exclusive.hide();
  const nodes = [];
  if (!snap.enrolled) {
    nodes.push(h('div', { class: 'empty-state' },
      brand(40),
      h('div', { class: 'empty-state__title' }, '登录后即可使用云端账号'),
      local.length ? h('div', { class: 'empty-state__sub' }, '本机账号仍可在下方切换') : null));
  } else if (isExclusive) {
    nodes.push(...exclusive.render(v, S.busy));
  } else {
    const chip = swapChip(v.swapControl, {
      disabled: !!S.busy || accountsLocked(v),
      onClick: () => toggleDrawer('swap'),
    });
    if (cloud.length || chip) nodes.push(groupHeader(v.chooseHostingAccount ? '云端 · 选择账号开启托管' : '云端', chip));
    if (chip) nodes.push(swap.el);
    nodes.push(...budgetRows(v));
    if (cloud.length) nodes.push(rowsFor(cloud, v, cloudList));
    else nodes.push(h('div', { class: 'list-empty' }, snap.cloudListHint || '暂无可用账号'));
  }
  if (local.length) {
    const hdr = groupHeader('本机');
    if (nodes.length) hdr.classList.add('group-h--second');
    nodes.push(hdr, rowsFor(local, v, localList));
  }
  // A drawer whose anchor vanished closes itself.
  if (S.drawer === 'swap' && !(snap.enrolled && v.swapControl && v.swapControl.state === 'available')) closeDrawers(true);
  if (S.drawer && S.drawer.type === 'switch' && !items.some((i) => i.id === S.drawer.item.id && !i.isActive)) closeDrawers(true);
  preserveFocus(card, () => reconcile(card, nodes));
}

function renderActions(snap, v) {
  const acts = (v && v.primaryActions) || [];
  const nodes = acts.map((a) => btn({
    label: a.label,
    icon: actionIcon(a),
    variant: a.prominent ? 'primary' : 'secondary',
    disabled: a.disabled || !snap || isReadOnly(v) || (!!S.busy && S.busy !== a.id),
    busy: S.busy === a.id || (a.id === 'voluntary_return' && S.busy === 'return'),
    busyLabel: actionBusyLabel(a),
    fkey: 'act:' + a.id,
    onClick: () => runAction(a),
  }));
  preserveFocus(actions, () => fill(actions, ...nodes));
  if (S.drawer === 'return' && !acts.some((a) => a.id === 'voluntary_return' && a.confirm)) closeDrawers(true);
}

function renderFoot(snap, ro) {
  const portal = snap && snap.config && snap.config.portalUrl;
  preserveFocus(foot, () => fill(foot,
    btn({ label: '设置', icon: 'settings', variant: 'ghost', size: 'sm', fkey: 'foot:settings',
      onClick: () => call('open_window', { window: 'settings' }).catch((e) => notices.error(e.message)) }),
    portal ? btn({ label: '门户', ext: true, variant: 'ghost', size: 'sm', fkey: 'foot:portal',
      onClick: () => call('open_external', { url: portal }).catch((e) => notices.error(e.message)) }) : null,
    btn({ icon: 'power', iconOnly: true, variant: 'ghost', size: 'sm', title: '退出 Oliver ACCTS', cls: 'pop-foot__quit', fkey: 'foot:quit',
      busy: quit.loading || (!quit.open && (!!quit.busy || quit.quitting)),
      onClick: () => (S.drawer === 'quit' ? closeDrawers() : quit.start()) }),
  ));
}

function renderQuit(lc) {
  if (!quit.open) return;
  preserveFocus(quitPanel, () => fill(quitPanel, quitContent(quit, { size: 'sm', prefix: 'quit:', hint: lc.longOfflineHint })));
}

function focusQuit() {
  const el = quitPanel.querySelector(`[data-fkey="quit:${CSS.escape(quit.focusKey())}"]`) || quitPanel.querySelector('button:not(:disabled)');
  if (el) el.focus({ preventScroll: true });
}

/** Focus goes back to the power button when the quit drawer closes under it. */
function focusPower() {
  const b = foot.querySelector('[data-fkey="foot:quit"]');
  if (b && !b.disabled) b.focus({ preventScroll: true });
}

function onQuitChange(reason) {
  if (reason === 'open') {
    if (S.drawer !== 'quit') {
      openDrawer('quit');
      return;
    }
    render();
    focusQuit();
    return;
  }
  if (reason === 'close') {
    if (quitDrawer.contains(document.activeElement)) focusPower();
    setDrawer(quitDrawer, false);
    if (S.drawer === 'quit') S.drawer = null;
  }
  render();
  if (reason === 'focus' && S.drawer === 'quit') focusQuit();
}

// ---------- drawers ----------

function drawerEl(d) {
  if (d === 'quit') return { el: quitDrawer };
  if (d === 'return') return returnDrawer;
  if (d === 'swap') return swap;
  if (d && d.type === 'switch') return switchDrawer;
  return null;
}

function openDrawer(d) {
  closeDrawers(true, d === 'quit');
  S.drawer = d;
  render();
  const api = drawerEl(d);
  requestAnimationFrame(() => {
    setDrawer(api.el, true);
    if (d === 'swap') {
      card.scrollTo({ top: 0, behavior: 'smooth' });
      api.input.focus({ preventScroll: true });
    } else if (d === 'quit') {
      focusQuit();
    } else {
      const ok = api.el.querySelector('.btn--primary');
      if (ok) ok.focus({ preventScroll: true });
    }
    api.el.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
  });
}

function toggleDrawer(d) {
  if (S.drawer === d) closeDrawers();
  else openDrawer(d);
}

function closeDrawers(silent, keepQuit) {
  const had = S.drawer;
  for (const api of [returnDrawer, switchDrawer, swap]) {
    setDrawer(api.el, false);
    api.busy = false;
  }
  // A quit already in flight cannot be cancelled; its drawer stays until it resolves.
  const quitLocked = !!quit.busy || quit.quitting || !!keepQuit;
  if (!quitLocked) {
    if (quitDrawer.contains(document.activeElement)) focusPower();
    setDrawer(quitDrawer, false);
    if (quit.open || quit.loading) quit.reset();
  }
  S.drawer = quitLocked && had === 'quit' ? 'quit' : null;
  if (had && !silent) render();
}

// ---------- operations ----------

async function op(key, fn) {
  S.busy = key;
  render();
  try {
    const result = await fn();
    session.take(result);
    return result ?? true;
  } catch (e) {
    notices.error(e.message, e.until ? { until: e.until } : undefined);
    return false;
  } finally {
    S.busy = null;
    render();
  }
}

function runAction(a) {
  if (a.id === 'login') {
    call('open_window', { window: 'login' }).catch((e) => notices.error(e.message));
    return;
  }
  if (a.id === 'voluntary_return' && a.confirm) {
    toggleDrawer('return');
    return;
  }
  op(a.id, () => call(a.id, a.params));
}

async function doReturn() {
  returnDrawer.busy = true;
  const ok = await op('return', () => call('voluntary_return'));
  returnDrawer.busy = false;
  if (ok) closeDrawers();
  else render();
}

function onRowClick(item) {
  const v = session.view;
  if (!v || S.busy || item.isActive || accountsLocked(v)) return;
  if (v.hasActiveLease) {
    if (S.drawer && S.drawer.type === 'switch' && S.drawer.item.id === item.id) closeDrawers();
    else openDrawer({ type: 'switch', item });
    return;
  }
  doSwitch(item);
}

async function doSwitch(item) {
  switchDrawer.busy = true;
  const ok = await op('switch:' + item.id, () => call('switch_account', { source: item.source, id: item.targetId }));
  switchDrawer.busy = false;
  if (ok) closeDrawers();
  else render();
}

async function doSwap(reason) {
  swap.busy = true;
  swap.render();
  const result = await op('swap', () => call('request_swap', { reason: reason.trim() }));
  swap.busy = false;
  if (result) {
    swap.input.value = '';
    closeDrawers();
    notices.info(result.message || '已提交换号申请');
  } else {
    render();
  }
}

const noticeHandlers = {
  action(n) {
    if (n.onAction) return n.onAction();
    if (n.id === 'egress') return session.egressRead(true);
    if (n.action === 'request_swap') return openDrawer('swap');
    if (n.action) {
      call(n.action).then((res) => session.take(res)).catch((e) => notices.error(e.message, e.until ? { until: e.until } : undefined));
    }
  },
  dismiss(n) { if (n.id === 'egress') session.egressRead(); else notices.dismiss(n.id); },
  next() { notices.next(); },
};

// ---------- window size handshake (§7.2) ----------

let ready = false;
let lastHeight = 0;
let raf = 0;

function measure() {
  return Math.min(MAX_HEIGHT, Math.ceil(pop.getBoundingClientRect().height));
}

new ResizeObserver(() => {
  if (!ready || raf) return;
  raf = requestAnimationFrame(() => {
    raf = 0;
    const height = measure();
    if (height !== lastHeight) {
      lastHeight = height;
      call('resize_popover', { height }).catch(() => {});
    }
  });
}).observe(pop);

function sendReady() {
  lastHeight = measure();
  ready = true;
  call('ui_ready', { window: 'popover', width: WIDTH, height: lastHeight }).catch(() => {});
  finishBoot();
}

// ---------- keyboard ----------

function onEscape() {
  if (S.drawer) {
    closeDrawers();
    return;
  }
  if (exclusive.escape()) return;
  call('close_window', { window: 'popover' }).catch(() => {});
}

card.addEventListener('keydown', (e) => {
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
  const rows = [...card.querySelectorAll('button.acct-row')];
  if (!rows.length) return;
  e.preventDefault();
  const i = rows.indexOf(document.activeElement);
  const next = e.key === 'ArrowDown' ? (i + 1) % rows.length : (i <= 0 ? rows.length - 1 : i - 1);
  rows[next].focus();
});

document.addEventListener('keydown', (e) => {
  if ((e.key === 'ArrowDown' || e.key === 'ArrowUp') && document.activeElement === document.body) {
    const first = card.querySelector('button.acct-row');
    if (first) { e.preventDefault(); first.focus(); }
  }
});

// ---------- lifecycle ----------

installGuards({ onEscape });

on('ui:shown', () => {
  session.refreshDesktop();
  session.refresh().then(refreshCrashes);
});
on('ui:hidden', () => {
  closeMenu();
  exclusive.reset();
  closeDrawers();
  notices.clearTransient();
  if (document.activeElement && document.activeElement !== document.body) document.activeElement.blur();
  render();
});

(async () => {
  await session.refreshDesktop();
  await session.refresh();
  render();
  sendReady();
  refreshCrashes();
})();
