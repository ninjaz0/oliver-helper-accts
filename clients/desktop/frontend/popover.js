// popover.js — tray popover (docs/desktop-ui-design.md §6.1).
import {
  carry, pressing,
  h, fill, brand, btn, call, onWindow, identityKey, createOperation, confirmationKey, accountSummary, leaveNote, switchNote, createSwitchCheck, reconcile, setDrawer, preserveFocus, spinner,
  statusPill, budgetRows, accountRow, addressRow, groupHeader, swapChip, confirmDrawer, swapDrawer,
  NoticeQueue, noticeSlot, renderNoticeSlot, renderUpdateBar,
  actionIcon, actionBusyLabel, installGuards, createSession, closeMenu, finishBoot,
  lifecycleOf, isReadOnly, accountsLocked, lifecycleTexts, renderLifecycle, acctHint, createQuitFlow, quitContent,
} from './ui.js';
import { createExclusiveCard } from './exclusive.js';
import { createBulletins } from './bulletins.js';
import { createInstaller } from './install.js';
import { trayCheckup } from './checkup.js';
import { emptyShop } from './shop.js';

const MAX_HEIGHT = 820; // with every notice at once, see maxPopoverHeight
const WIDTH = 336;

const S = {
  busy: null,   // primary action id, 'switch:<rowId>', 'swap', 'return', 'life:<op>'
  drawer: null, // null | 'return' | 'swap' | 'quit' | {type: 'switch', item}
};

const session = createSession(render);
const notices = new NoticeQueue(render);
const bulletins = createBulletins(session, text => notices.error(text), true);
session.onWarning = text => notices.error(text);
const quitLocked = () => quit.open || quit.loading || !!quit.busy || quit.quitting;
const op = createOperation(S, session, notices, render, key => {
  if (quitLocked()) return true;
  if (!S.drawer) return false;
  if (S.drawer.type === 'switch') return key !== 'switch:' + S.drawer.item.id;
  return key !== (S.drawer === 'stop' ? S.stop?.key : S.drawer);
});

const installer = createInstaller({ session, redraw: render, onError: (text) => notices.error(text) });
const updateHeld = () => !!session.update?.locked;
const exclusive = createExclusiveCard({ op, confirmExit: run => openStop('exclusive-logout', run), refresh: () => session.refresh(), onError: (text) => notices.error(text), redraw: render, signin: () => session.signin, held: updateHeld, install: installer.render, openShop: (order) => openShop(order) });

const pop = document.querySelector('.popover');
const head = document.getElementById('head');
const card = document.getElementById('card');
const actions = document.getElementById('actions');
const updateBar = document.getElementById('update');
const foot = document.getElementById('foot');
const life = document.getElementById('life');

const crashBanner = h('div', { class:'notice notice--warn crash-banner', hidden:true });
head.after(bulletins.root, crashBanner);
async function refreshCrashes() {
  crashBanner.hidden = true;
  const epoch = session.epoch;
  try {
    const list = await call('get_pending_crashes');
    if (!list?.length || epoch !== session.epoch) return;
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
document.getElementById('return-drawer').remove();

const switchDrawer = confirmDrawer({
  key: 'sw', text: '将先归还当前账号，再切换到目标账号。', confirmLabel: '归还并切换', busyLabel: '切换中…',
  onConfirm: () => S.drawer && S.drawer.item && doSwitch(S.drawer.item), onCancel: closeDrawers,
});
const swap = swapDrawer({ onSubmit: doSwap, onCancel: closeDrawers });

// Quit confirmation (contract §3/§4): a gapless drawer under the footer power button.
const quit = createQuitFlow(onQuitChange, session, () => !!S.busy || !!S.bgBusy);
const quitPanel = h('div', { class: 'drawer__panel', role: 'group', 'aria-label': '退出 Oliver ACCTS' });
const quitDrawer = h('div', { class: 'drawer drawer--gapless drawer--quit' }, h('div', { class: 'drawer__inner' }, quitPanel));
quitDrawer.inert = true;
const overlay = h('div', { class: 'pop-confirm', hidden: true, role: 'dialog', 'aria-modal': 'true', 'aria-label': '确认操作' });
document.getElementById('quit-drawer').replaceWith(overlay);
session.onQuitRequested = (p) => {
  if (!p.window || p.window === 'popover') quit.start();
};

const cloudList = h('div', { class: 'acct-list', role: 'list', 'aria-label': '云端' });
const localList = h('div', { class: 'acct-list', role: 'list', 'aria-label': '本机' });
const loading = h('div', { class: 'pop-loading', 'aria-label': '正在加载' }, spinner());

// ---------- rendering ----------

function render() {
  bulletins.render();
  const snap = session.snap;
  if (pressing(render)) {
    exclusive.checkAccess(snap?.enrolled && S.identity === identityKey(snap) ? session.view : null, S.busy);
    return;
  }
  const v = session.view;
  const lc = lifecycleOf(v);
  const ro = isReadOnly(v);
  if (S.identity !== identityKey(snap)) {
    S.identity = identityKey(snap);
    swap.input.value = '';
    exclusive.hide();
  }
  quit.validate();
  if (S.drawer && S.drawer !== 'quit' && S.binding !== confirmationKey(snap, S.drawer.item)) {
    closeDrawers(true);
    if (!S.busy) {
      notices.error('账号或授权状态已变化，请重新确认');
      return;
    }
  }
  renderHead(v);
  // Read-only rejects every write (contract §4): a confirm drawer left open would only fail.
  if ((ro || lc.conflicts?.length) && S.drawer && S.drawer !== 'quit') closeDrawers(true, true);
  const list = notices.items(v, session.coreError, { identity: identityKey(snap), batch: snap?.grant?.generation, exclude: lifecycleTexts(lc), readOnly: ro,
    readError: session.readError, retry: () => session.refresh() });
  renderNoticeSlot(slot, list, notices.page, noticeHandlers);
  renderLifecycle(life, v, {
    busy: S.busy, hintPlaced: !!hintRowId(v), exportLabel: '导出诊断', handlers: lifeHandlers,
  });
  renderCard(snap, v);
  renderActions(snap, v);
  renderUpdateBar(updateBar, session.update, {
    disabled: ro || !!S.busy || quitLocked(),
    told: S.outcomeTold,
    apply: () => op('apply-update', () => session.updateNow('apply_update_now')),
    details: () => call('open_window', { window: 'settings', tab: 'general', section: 'update' }).catch(e => notices.error(e.message)),
  });
  renderFoot(snap, ro);
  renderQuit(lc);
  returnDrawer.render(S.drawer === 'stop'
    ? { text: accountSummary(snap) + '。将停止本机托管并尝试恢复原登录。' + leaveNote(v), confirmLabel: '确认停止' }
    : { text: accountSummary(snap) + '。将上传最新凭据并恢复原登录。', confirmLabel: '确认归还' });
  switchDrawer.render({ text: accountSummary(snap, S.drawer?.item) +
    '。' + switchNote(v, snap), confirmLabel: v?.hasActiveLease ? '归还并切换' : '确认切换' });
  swap.render();
  bulletins.root.inert = !!S.drawer;
  if (S.drawer) slot.inert = true;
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

// Keep the account card and controls untouched when only the gauge changes.
const plainMark = brand(24);
const gaugeMark = h('img', { class: 'brand-mark brand-mark--gauge', alt: '', 'aria-hidden': 'true' });
function headerMark() {
  const image = session.trayMood?.image;
  if (!image) return plainMark;
  if (gaugeMark.getAttribute('src') !== image) gaugeMark.setAttribute('src', image);
  return gaugeMark;
}
session.onTrayMood = () => {
  const mark = headerMark();
  const current = head.firstElementChild;
  if (current && current !== mark) current.replaceWith(mark);
};

function renderHead(v) {
  const title = v ? v.headerTitle : 'Oliver ACCTS';
  const sub = v ? v.headerSubtitle : '';
  const pillView = v || { statusText: '连接中', pillTone: 'busy' };
  carry(head, () => fill(head,
    headerMark(),
    h('div', { class: 'pop-head__text' },
      h('div', { class: 'pop-head__title', title }, title),
      sub ? h('div', { class: 'pop-head__sub', title: sub }, sub) : null),
    statusPill(pillView),
  ));
}

function rowsFor(items, v, listEl) {
  const locked = !!S.busy || quitLocked() || accountsLocked(v) || listEl === cloudList && updateHeld();
  listEl.classList.toggle('is-locked', locked);
  const hintId = hintRowId(v);
  const nodes = [];
  for (const item of items) {
    nodes.push(accountRow(item, {
      mode: 'popover',
      disabled: locked,
      switching: S.busy === 'switch:' + item.id,
      onClick: onRowClick,
    }));
    if (item.id === hintId) nodes.push(acctHint(lifecycleOf(v).longOfflineHint));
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

    nodes.push(...budgetRows(v));
    if (cloud.length) nodes.push(rowsFor(cloud, v, cloudList));
    else if (v.shop) nodes.push(emptyShop(() => openShop()));
    else nodes.push(h('div', { class: 'list-empty' }, snap.cloudListHint || '暂无可用账号'));
    nodes.push(addressRow(v.address));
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
  // The card of an exclusive user has its own place for this.
  const cloud = snap?.enrolled && v?.userKind !== 'exclusive' ? (v?.switcherItems || []).filter((i) => i.source === 'cloud') : [];
  const chatgpt = cloud.length ? installer.render(cloud.some((i) => i.isActive), !!(v.pause || v.pauseOver)) : { leads: false, nodes: [] };
  const nodes = acts.map((a) => btn({
    label: a.label,
    icon: actionIcon(a),
    variant: a.prominent && !chatgpt.leads ? 'primary' : 'secondary',
    disabled: quitLocked() || a.disabled || !snap || isReadOnly(v) || (!!S.busy && S.busy !== a.id),
    busy: S.busy === a.id || (a.id === 'voluntary_return' && S.busy === 'return'),
    busyLabel: actionBusyLabel(a),
    fkey: 'act:' + a.id,
    onClick: () => runAction(a),
  }));
  preserveFocus(actions, () => fill(actions, ...chatgpt.nodes, ...nodes));
  if (S.drawer === 'return' && !acts.some((a) => a.id === 'voluntary_return' && !a.disabled)) closeDrawers(true);
}

function openShop(order) {
  call('open_window', { window: 'settings', tab: 'shop', section: order ? 'renew:' + order : '' }).catch((e) => notices.error(e.message));
}

function renderFoot(snap, ro) {
  const portal = snap && snap.config && snap.config.portalUrl;
  preserveFocus(foot, () => fill(foot,
    btn({ label: '设置', icon: 'settings', variant: 'ghost', size: 'sm', fkey: 'foot:settings',
      onClick: () => call('open_window', { window: 'settings' }).catch((e) => notices.error(e.message)) }),
    session.view?.shop ? btn({ label: '商店', icon: 'bag', variant: 'ghost', size: 'sm', fkey: 'foot:shop', onClick: () => openShop() }) : null,
    portal ? btn({ label: '门户', ext: true, variant: 'ghost', size: 'sm', fkey: 'foot:portal',
      onClick: () => call('open_external', { url: portal }).catch((e) => notices.error(e.message)) }) : null,
    trayCheckup(session, notices),
    btn({ icon: 'power', iconOnly: true, variant: 'ghost', size: 'sm', title: '退出 Oliver ACCTS', cls: 'pop-foot__quit', fkey: 'foot:quit',
      disabled: !!S.busy,
      busy: quit.loading || (!quit.open && (!!quit.busy || quit.quitting)),
      onClick: () => (S.drawer === 'quit' ? quit.stay() : quit.start()) }),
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

function onQuitChange(reason) {
  if (reason === 'loading') closeDrawers(true, true);
  if (reason === 'open') {
    if (S.drawer !== 'quit') {
      openDrawer('quit');
      return;
    }
    render();
    focusQuit();
    return;
  }
  if (reason === 'close') closeDrawers(true);
  render();
  if (reason === 'focus' && S.drawer === 'quit') focusQuit();
}

// ---------- drawers ----------

function drawerEl(d) {
  if (d === 'quit') return { el: quitDrawer };
  if (d === 'return' || d === 'stop') return returnDrawer;
  if (d === 'swap') return swap;
  if (d && d.type === 'switch') return switchDrawer;
  return null;
}

function openDrawer(d) {
  if (S.busy || (d !== 'quit' && quitLocked())) return;
  if (d === 'swap' && session.view?.swapControl?.state !== 'available') return;
  const binding = confirmationKey(session.snap, d.item);
  if (d !== 'quit' && (!binding || !session.snap?.version || accountsLocked(session.view))) {
    notices.error('状态未确认，请刷新或升级后台组件');
    session.refresh();
    return;
  }
  const trigger = document.activeElement?.dataset?.fkey || (d.item ? 'row:' + d.item.id :
    d === 'swap' ? 'swap-chip' : d === 'return' ? 'act:voluntary_return' : 'foot:quit');
  closeDrawers(true, d === 'quit');
  S.trigger = d === 'quit' ? 'foot:quit' : trigger;
  S.drawer = d;
  S.binding = binding;
  S.expectedVersion = session.snap?.version;
  const api = drawerEl(d);
  const turn = ++drawerEpoch;
  fill(overlay, api.el);
  overlay.setAttribute('aria-label', d === 'swap' ? '申请换号' : d === 'quit' ? '确认退出' :
    d === 'return' ? '确认归还' : d === 'stop' ? '停止托管' : '切换账号');
  overlay.hidden = false;
  overlay.inert = true;
  for (const child of pop.children) if (child !== overlay) child.inert = true;
  setDrawer(api.el, true);
  render();
  // No transition on the overlay. Wait for the host resize and a full layout.
  function reveal() {
    if (turn !== drawerEpoch || d !== S.drawer || !session.visible) return;
    const buttons = api.el.querySelector('.drawer__btns');
    buttons.scrollIntoView({ block: 'nearest' });
    const rect = buttons.getBoundingClientRect();
    if (!rect.height || rect.bottom > window.innerHeight + 1 || rect.top < 0) {
      requestAnimationFrame(reveal);
      return;
    }
    overlay.inert = false;
    (api.input || buttons.querySelector('button'))?.focus();
  }
  requestAnimationFrame(() => requestAnimationFrame(reveal));
}

let drawerEpoch = 0;
function toggleDrawer(d) {
  if (S.drawer === d) closeDrawers();
  else openDrawer(d);
}

function closeDrawers(silent, keepQuit) {
  if (quit.busy || quit.quitting) return;
  const had = S.drawer;
  ++drawerEpoch;
  swap.input.value = '';
  if (!keepQuit && (quit.open || quit.loading)) quit.reset();
  if (!had) return;
  S.drawer = null;
  S.stop = null;
  setDrawer(drawerEl(had).el, false);
  overlay.hidden = overlay.inert = true;
  for (const child of pop.children) if (child !== overlay) child.inert = false;
  slot.inert = !slot.classList.contains('is-open');
  if (!silent) render();
  const key = S.trigger;
  requestAnimationFrame(() => {
    if (S.drawer || !session.visible) return;
    const trigger = key && pop.querySelector('[data-fkey="' + CSS.escape(key) + '"]:enabled');
    (trigger || foot.querySelector('button'))?.focus();
  });
}

// ---------- operations ----------

function runAction(a) {
  if (a.id === 'login') {
    call('open_window', { window: 'login' }).catch((e) => notices.error(e.message));
    return;
  }
  if (a.id === 'restore_personal') return openStop(a.id, () => call(a.id, a.params));
  if (a.id === 'voluntary_return') {
    toggleDrawer('return');
    return;
  }
  op(a.id, () => call(a.id, a.params));
}

function openStop(key, fn) {
  if (S.busy || quitLocked()) return;
  if (S.drawer) return;
  S.stop = { key, fn };
  openDrawer('stop');
}

async function doReturn() {
  if (!['return', 'stop'].includes(S.drawer) || overlay.inert || S.busy) return;
  returnDrawer.busy = true;
  if (S.drawer === 'stop') await op(S.stop.key, S.stop.fn);
  else await op('return', () => call('return_if_match', { expectedVersion: S.expectedVersion }));
  returnDrawer.busy = false;
  if (S.drawer) closeDrawers();
  else render();
}

const runSwitch = (item, expectedVersion) => op('switch:' + item.id, () =>
  call('switch_account_if_match', { expectedVersion, source: item.source, id: item.targetId }));

const checkSwitch = createSwitchCheck(session, notices);
async function onRowClick(item) {
  if (!session.view || S.busy || S.drawer || quitLocked()) return;
  const snap = await checkSwitch(item);
  if (!snap || snap !== session.snap || S.busy || S.drawer || quitLocked() || !session.visible) return;
  if (item.source === 'cloud' && updateHeld()) return;
  if (switchNote(snap.view, snap)) openDrawer({ type: 'switch', item });
  else await runSwitch(item, snap.version);
}

async function doSwitch(item) {
  if (overlay.inert || S.busy || S.binding !== confirmationKey(session.snap, item)) return;
  switchDrawer.busy = true;
  await runSwitch(item, S.expectedVersion);
  switchDrawer.busy = false;
  if (S.drawer) closeDrawers();
  else render();
}

async function doSwap(reason) {
  if (overlay.inert || S.drawer !== 'swap' || S.busy || session.view?.swapControl?.state !== 'available') return;
  swap.busy = true;
  swap.render();
  const result = await op('swap', () => call('request_swap', { reason: reason.trim() }));
  swap.busy = false;
  if (result && S.drawer === 'swap') {
    swap.input.value = '';
    closeDrawers();
    notices.info(result.message || '已提交换号申请');
  } else {
    render();
  }
}

const noticeHandlers = {
  get busy() { return S.busy || quitLocked(); },
  action(n) {
    if (n.onAction) return n.onAction();
    if (n.action === 'request_swap') return openDrawer('swap');
    if (n.action) {
      op(n.action, () => call(n.action));
    }
  },
  dismiss(n) { notices.dismiss(n.id); },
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
  if (S.drawer || quit.loading) {
    if (quit.loading) return quit.cancel();
    if (S.drawer === 'quit') return quit.stay();
    closeDrawers();
    return;
  }
  if (exclusive.escape()) return;
  call('close_window', { window: 'popover' }).catch(() => {});
}

card.addEventListener('keydown', (e) => {
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
  const rows = [...card.querySelectorAll('button.acct-row:enabled')];
  if (e.isComposing || !rows.includes(document.activeElement)) return;
  e.preventDefault();
  const i = rows.indexOf(document.activeElement);
  const next = e.key === 'ArrowDown' ? (i + 1) % rows.length : (i <= 0 ? rows.length - 1 : i - 1);
  rows[next].focus();
});

document.addEventListener('keydown', (e) => {
  if (!e.isComposing && !S.drawer && (e.key === 'ArrowDown' || e.key === 'ArrowUp') && document.activeElement === document.body) {
    const first = card.querySelector('button.acct-row:enabled');
    if (first) { e.preventDefault(); first.focus(); }
  }
});

// ---------- lifecycle ----------

installGuards({ onEscape });

onWindow('ui:shown', () => {
  const available = window.screen?.availHeight;
  if (available) pop.style.maxHeight = Math.min(MAX_HEIGHT, Math.max(220, available - 16)) + 'px';
  exclusive.show();
  session.refreshDesktop();
  session.refresh().then(refreshCrashes);
});
onWindow('ui:reset', () => {
  closeDrawers();
  exclusive.hide();
  closeMenu();
});
onWindow('ui:hidden', () => {
  S.outcomeTold ||= !!session.update?.outcome;
  exclusive.reset();
  closeMenu();
  closeDrawers();
  notices.clearTransient();
  if (document.activeElement && document.activeElement !== document.body) document.activeElement.blur();
  render();
});

(async () => {
  session.refreshDesktop();
  session.refresh();
  render();
  sendReady();
  refreshCrashes();
})();
