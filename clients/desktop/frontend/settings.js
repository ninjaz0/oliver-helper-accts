// settings.js — settings window (docs/desktop-ui-design.md §6.2).
import { carry, enter, still, pressing, sure, openModal, spinner, reportButton,
  h, fill, icon, brand, btn, call, onWindow, identityKey, createOperation, confirmationKey, accountSummary, leaveNote, switchNote, createSwitchCheck, reconcile, setDrawer, preserveFocus, isMac, setTheme,
  statusPill, budgetRows, accountRow, swapChip, swapDrawer, NoticeQueue, noticeSlot, renderNoticeSlot,
  UPDATING, updateVisible, progressLine, toggle, toggleBusy, segmented, confirmDialog as ask, modalOpen, exitText, copyText, moreButton,
  actionIcon, actionBusyLabel, installGuards, createSession, closeMenu, finishBoot,
  lifecycleOf, isReadOnly, accountsLocked, lifecycleTexts, renderLifecycle, acctHint, createQuitFlow, quitDialog, viewNow,
} from './ui.js';
import { createAutoSwitch, createExclusiveCard } from './exclusive.js';
import { createBulletins } from './bulletins.js';
import { createInstaller } from './install.js';
import { createCheckup } from './checkup.js';
import { createShop, emptyShop } from './shop.js';
import { quotaPreference } from './quota.js';

const TABS = [
  { id: 'accounts', icon: 'user', label: '账号' },
  { id: 'shop', icon: 'bag', label: '商店' },
  { id: 'env', icon: 'layers', label: '环境' },
  { id: 'general', icon: 'settings', label: '通用' },
];
// Not every user can buy here.
const tabs = () => TABS.filter((t) => t.id !== 'shop' || session.view?.shop || S.tab === 'shop');

const S = {
  tab: 'accounts',
  busy: null,        // operation key
  swapOpen: false,
  checking: false,
  exportBusy: false,
  launchBusy: false,
  bgBusy: '',        // '' | 'confirm' (modal open) | 'call' (set_background_hosting in flight)
  expiryBusy: false,
  themePending: null,
};

let settingsVisible = true;
const session = createSession(render);
const notices = new NoticeQueue(render);
const bulletins = createBulletins(session, text => notices.error(text));
session.onWarning = text => notices.error(text);
session.onLogout = exit => notices.info(exitText(exit, true), { action: 'logout', tone: 'info', ttl: 15000 });
const quitLocked = () => quit.open || quit.loading || !!quit.busy || quit.quitting;
const op = createOperation(S, session, notices, render, () => quitLocked() || !!S.bgBusy);

const installer = createInstaller({ session, redraw: render, onError: (text) => notices.error(text) });
const codexInstaller = createInstaller({ session, redraw: render, onError: (text) => notices.error(text), codex: true });
const exclusiveCard = createExclusiveCard({ op, confirmExit: run => doRestore(run), refresh: () => session.refresh(), onError: (text) => notices.error(text), redraw: render, signin: () => session.signin, install: installer.render, openShop: (order) => setTab('shop', order ? 'renew:' + order : ''), held: () => !!session.update?.locked });

const $ = (id) => document.getElementById(id);
const tabsEl = $('tabs');
const titleEl = $('page-title');
const pillSlot = $('page-pill');
const actionsEl = $('page-actions');
const scroll = $('scroll');
const pages = { accounts: $('page-accounts'), shop: $('page-shop'), env: $('page-env'), general: $('page-general') };
const slots = { shop: noticeSlot(), accounts: noticeSlot(), env: noticeSlot(), general: noticeSlot() };

const shopRoot = h('div', { class: 'page' });
const shop = createShop({ root: shopRoot, actions: actionsEl, notices, now: () => viewNow(session.view),
  shown: () => S.tab === 'shop' && settingsVisible && !!session.view?.shop,
  useCard: (email) => { setTab('accounts'); exclusiveCard.look(email); } });
$('page-shop').append(slots.shop, shopRoot);

// ---------- rail ----------

const railPill = h('span', { class: 'rail__pill', 'aria-hidden': 'true' });
const accountDot = h('span', { class: 'rail__dot', hidden: true, 'aria-hidden': 'true' });
const tabButtons = TABS.map((t, i) => {
  const cap = h('span', { class: 'rail__cap' }, icon(t.icon, 'icon--20'));
  if (t.id === 'accounts') cap.append(accountDot);
  const b = h('button', {
    type: 'button', class: 'rail__item', role: 'tab', id: 'tab-' + t.id,
    'aria-controls': 'page-' + t.id, 'aria-selected': i === 0 ? 'true' : 'false', tabIndex: i === 0 ? 0 : -1,
  }, cap, h('span', { class: 'rail__label' }, t.label));
  b.addEventListener('click', () => setTab(t.id));
  return b;
});
tabsEl.append(railPill, ...tabButtons);
tabsEl.addEventListener('keydown', (e) => {
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
  e.preventDefault();
  const list = tabs(), i = list.findIndex((t) => t.id === S.tab);
  const next = list[(i + (e.key === 'ArrowDown' ? 1 : list.length - 1)) % list.length];
  setTab(next.id);
  tabButtons[TABS.indexOf(next)].focus();
});

const verBtn = h('button', { type: 'button', class: 'btn btn--ghost rail__ver' });
verBtn.addEventListener('click', () => setTab('general', 'update'));
document.querySelector('.rail').append(verBtn);

function placeTabs() {
  const list = tabs();
  tabButtons.forEach((b, i) => { b.hidden = !list.includes(TABS[i]); });
  railPill.style.setProperty('--i', String(list.findIndex((t) => t.id === S.tab)));
}

function setTab(tab, section) {
  checkup.close();
  if (!pages[tab]) tab = 'accounts';
  const changed = tab !== S.tab, order = (id) => TABS.findIndex((t) => t.id === id);
  const side = Math.sign(order(tab) - order(S.tab));
  S.tab = tab;
  const i = TABS.findIndex((t) => t.id === tab);
  tabButtons.forEach((b, j) => {
    b.setAttribute('aria-selected', j === i ? 'true' : 'false');
    b.tabIndex = j === i ? 0 : -1;
  });
  placeTabs();
  for (const [id, el] of Object.entries(pages)) el.hidden = id !== tab;
  closeMenu();
  if (changed && tab === 'general') refreshOutbox();
  if (changed) {
    closeSwap(true);
    scroll.scrollTop = 0;
  }
  render();
  bulletins.navigate(tab === 'accounts' ? section : undefined);
  if (tab === 'shop') shop.open(section);
  if (tab === 'env' && section === 'checkup-error') checkup.fromTray();
  // The page comes from the side its entry in the rail is on.
  if (changed) enter(pages[tab], { y: 10 * side });
  const target = { update: updateSection, maintenance: maintSection }[section];
  if (target) {
    requestAnimationFrame(() => target.scrollIntoView({ block: 'start', behavior: changed || still() ? 'auto' : 'smooth' }));
  }
}

// ---------- shared pieces ----------

function section(title, trailing, ...body) {
  return h('div', { class: 'section' },
    h('div', { class: 'section-h' }, h('span', null, title), trailing || null),
    ...body);
}

function settingRow({ title, desc, descWarn, end, id, strong }) {
  return h('div', { class: 'row setting-row' },
    h('div', { class: 'setting-row__text' },
      h('div', { class: 'setting-row__title' + (strong ? ' is-strong' : ''), id }, title),
      desc ? h('div', { class: 'setting-row__desc' + (descWarn ? ' is-warn' : '') }, desc) : null),
    end ? h('div', { class: 'setting-row__end' }, end) : null);
}

let confirmation;
async function confirmDialog(options, item) {
  if (modalOpen() || S.busy || quitLocked()) return false;
  closeSwap(true);
  const snap = session.snap, binding = confirmationKey(snap, item);
  if (!binding || !snap?.version || snap.stale) {
    notices.error('状态未确认，请刷新或升级后台组件');
    session.refresh();
    return false;
  }
  const ok = await ask({ ...options, body: accountSummary(snap, item) + '。' + options.body,
    register: cancel => { confirmation = { binding, item, cancel }; } });
  confirmation = null;
  return ok && session.visible && binding === confirmationKey(session.snap, item);
}

const noticeHandlers = {
  get busy() { return S.busy || quitLocked(); },
  action(n) {
    if (n.onAction) return n.onAction();
    if (n.action === 'request_swap') {
      setTab('accounts');
      return openSwap();
    }
    if (n.action) op(n.action, () => call(n.action));
  },
  dismiss(n) { notices.dismiss(n.id); },
  next() { notices.next(); },
  shown(n) { notices.shown(settingsVisible && !document.hidden ? n.id : ''); },
};

// ---------- accounts page ----------

const swap = swapDrawer({ onSubmit: doSwap, onCancel: () => closeSwap() });
const cloudCard = h('div', { class: 'card', role: 'list', 'aria-label': '云端账号' });
const localCard = h('div', { class: 'card', role: 'list', 'aria-label': '本机账号' });
const cloudChipSlot = h('span');
const cloudSection = section('云端账号', cloudChipSlot, cloudCard);
const localSection = section('本机账号', null, localCard);
const lifePanel = h('div', { class: 'life-panel', hidden: true });
pages.accounts.append(bulletins.root, slots.accounts, lifePanel, cloudSection, localSection);

const lifeHandlers = {
  recheck: () => op('life:recheck', () => call('resolve_conflict', { action: 'recheck' })),
  keepLocal: () => op('life:keep', () => call('resolve_conflict', { action: 'keep_local' })),
  retryReturn: () => op('life:retry', () => call('retry_pending_return')),
  retryStop: () => op('life:stop', () => call('stop_hosting')),
  exportDiagnostics: () => exportDiagnostics(),
};

/** Active cloud row that carries the long-offline hint (none when a pending-return card shows it). */
function hintRowId(v) {
  const lc = lifecycleOf(v);
  if (!lc.longOfflineHint || lc.pendingReturn) return '';
  const it = ((v && v.switcherItems) || []).find((i) => i.source === 'cloud' && i.isActive);
  return it ? it.id : '';
}

function openSwap() {
  if (S.busy || quitLocked() || accountsLocked(session.view) || session.view?.swapControl?.state !== 'available') return;
  S.swapOpen = true;
  render();
  requestAnimationFrame(() => {
    if (!S.swapOpen) return;
    setDrawer(swap.el, true);
    swap.input.focus({ preventScroll: true });
  });
}

function closeSwap(silent) {
  const was = S.swapOpen;
  swap.input.value = '';
  S.swapOpen = false;
  swap.busy = false;
  setDrawer(swap.el, false);
  if (was && !silent) {
    render();
    cloudChipSlot.querySelector('button')?.focus();
  }
}

async function doSwap(reason) {
  if (!S.swapOpen || S.busy || session.view?.swapControl?.state !== 'available') return;
  swap.busy = true;
  swap.render();
  const result = await op('swap', () => call('request_swap', { reason: reason.trim() }));
  swap.busy = false;
  if (result && S.swapOpen) {
    swap.input.value = '';
    closeSwap();
    notices.info(result.message || '已提交换号申请');
  } else {
    swap.render();
  }
}

const checkSwitch = createSwitchCheck(session, notices);
async function switchTo(item) {
  if (!session.view || S.busy || quitLocked() || modalOpen()) return;
  const snap = await checkSwitch(item);
  if (!snap || snap !== session.snap || S.tab !== 'accounts' || S.busy || quitLocked() || modalOpen() || !session.visible) return;
  const expectedVersion = snap.version, note = switchNote(snap.view, snap);
  const ok = !note || await confirmDialog({ title: '切换账号？', body: note, confirmLabel: '切换' }, item);
  if (ok) op('switch:' + item.id, () => call('switch_account_if_match', { expectedVersion, source: item.source, id: item.targetId }));
}

async function removeLocal(item) {
  const ok = await confirmDialog({ title: '移除这个本机账号？', body: '移除后将删除该账号在本地保存的登录副本。', confirmLabel: '移除', danger: true }, item);
  if (ok) op('remove:' + item.id, () => call('remove_personal_slot', { id: item.targetId }));
}

function settingsRow(item, v) {
  const locked = !!S.busy || accountsLocked(v);
  const actions = [];
  const choose = v.chooseHostingAccount && item.source === 'cloud';
  const sw = btn({
    label: choose ? '开启托管' : '切换', variant: 'secondary', size: 'sm',
    cls: choose ? '' : 'acct-row__switch' + (item.isActive ? ' is-placeholder' : ''),
    disabled: locked || item.isActive, fkey: 'switch:' + item.id, onClick: () => switchTo(item),
  });
  if (item.isActive) { sw.setAttribute('aria-hidden', 'true'); sw.tabIndex = -1; }
  actions.push(sw);
  if (item.source !== 'cloud') {
    actions.push(moreButton(() => [
      { label: '移除', icon: 'trash', danger: true, disabled: locked || item.isActive, onSelect: () => removeLocal(item) },
    ], { fkey: 'more:' + item.id }));
  }
  const row = accountRow(item, { mode: 'settings', switching: S.busy === 'switch:' + item.id, actions });
  if (item.id !== hintRowId(v)) return row;
  row.removeAttribute('role'); // the wrapper is the list item
  return h('div', { class: 'acct-item', role: 'listitem' }, row, acctHint(lifecycleOf(v).longOfflineHint));
}

function renderAccounts(snap, v) {
  const items = (v && v.switcherItems) || [];
  const cloud = items.filter((i) => i.source === 'cloud');
  const local = items.filter((i) => i.source !== 'cloud');

  renderLifecycle(lifePanel, v, {
    busy: S.busy, hintPlaced: !!hintRowId(v), exportBusy: S.exportBusy, handlers: lifeHandlers,
  });

  const chip = snap && snap.enrolled ? swapChip(v.swapControl, {
    disabled: !!S.busy || accountsLocked(v),
    onClick: () => (S.swapOpen ? closeSwap() : openSwap()),
  }) : null;
  if (S.swapOpen && (!chip || accountsLocked(v) || v.swapControl?.state !== 'available')) closeSwap(true);

  const exclusive = snap?.enrolled && v.userKind === 'exclusive';
  const title = exclusive ? '我的账号' : '云端账号';
  cloudSection.querySelector('.section-h > span').textContent = title;
  cloudCard.setAttribute('aria-label', title);
  cloudCard.classList.toggle('is-exclusive', !!exclusive);
  cloudCard.setAttribute('role', exclusive ? 'group' : 'list');
  if (!exclusive) exclusiveCard.hide();
  const cloudNodes = [];
  if (chip) cloudNodes.push(swap.el);
  // Pool budgets never apply to exclusive cards.
  if (snap?.enrolled && !exclusive) cloudNodes.push(...budgetRows(v));
  if (!snap) {
    cloudNodes.push(h('div', { class: 'list-empty' }, '正在加载…'));
  } else if (!snap.enrolled) {
    cloudNodes.push(h('div', { class: 'empty-state empty-state--settings' },
      brand(40),
      h('div', { class: 'empty-state__title' }, '登录后即可使用云端账号'),
      btn({ label: '登录', variant: 'primary', size: 'sm', disabled: isReadOnly(v), fkey: 'empty:login', onClick: openLogin })));
  } else if (exclusive) {
    cloudNodes.push(...exclusiveCard.render(v, S.busy));
  } else if (!cloud.length && v.shop) {
    cloudNodes.push(emptyShop(() => setTab('shop')));
  } else if (!cloud.length) {
    cloudNodes.push(h('div', { class: 'list-empty' }, snap.cloudListHint || '暂无可用账号'));
  } else {
    cloudNodes.push(...cloud.map((it) => settingsRow(it, v)));
  }
  preserveFocus(cloudChipSlot, () => fill(cloudChipSlot, checkup.entry(true), chip));
  preserveFocus(cloudCard, () => reconcile(cloudCard, cloudNodes));

  const localNodes = local.length
    ? local.map((it) => settingsRow(it, v))
    : [h('div', { class: 'list-empty list-empty--left' }, snap ? '暂无本机账号' : '')];
  preserveFocus(localCard, () => reconcile(localCard, localNodes));
}

function openLogin() {
  call('open_window', { window: 'login' }).catch((e) => notices.error(e.message));
}

function renderHeader(snap, v) {
  titleEl.textContent = TABS.find((t) => t.id === S.tab).label;
  if (S.tab !== 'accounts') {
    fill(pillSlot);
    if (S.tab === 'shop') shop.header();
    else if (S.tab === 'env') preserveFocus(actionsEl, () => fill(actionsEl, checkup.entry()));
    else fill(actionsEl);
    return;
  }
  carry(pillSlot, () => fill(pillSlot, statusPill(v || { statusText: '连接中', pillTone: 'busy' })));
  const acts = (v && v.primaryActions) || [];
  const nodes = acts.map((a) => btn({
    label: a.label, icon: actionIcon(a), size: 'sm',
    variant: a.prominent ? 'primary' : 'secondary',
    disabled: a.disabled || !snap || isReadOnly(v) || (!!S.busy && S.busy !== a.id),
    busy: S.busy === a.id, busyLabel: actionBusyLabel(a), fkey: 'act:' + a.id,
    onClick: () => runAction(a),
  }));
  preserveFocus(actionsEl, () => fill(actionsEl, bulletins.history, ...nodes));
}

async function runAction(a) {
  if (a.id === 'login') return openLogin();
  if (a.id === 'restore_personal') return doRestore();
  if (a.id === 'voluntary_return') {
    const expectedVersion = session.snap.version;
    const ok = await confirmDialog({ title: '确认归还？', body: '将上传最新凭据并恢复原登录。', confirmLabel: '确认归还' });
    if (ok) op(a.id, () => call('return_if_match', { expectedVersion }));
    return;
  }
  op(a.id, () => call(a.id, a.params));
}

// ---------- env page ----------

const componentsCard = h('div', { class: 'card' });
const homesCard = h('div', { class: 'card' });
const restoreCard = h('div', { class: 'card' });
pages.env.append(slots.env,
  section('已检测组件', null, componentsCard),
  section('凭据目录', null, homesCard),
  section('本机恢复', null, restoreCard));

const COMPONENT_ICONS = { codex_cli: 'terminal', desktop_app: 'app-window', embedded_cli: 'package' };

let probeSeq = 0, localInventory, installPhases = [];
async function probeComponents() {
  const seq = ++probeSeq;
  try {
    const result = await call('probe_components');
    if (seq !== probeSeq || !Array.isArray(result?.components)) return;
    localInventory = result;
    if (S.tab === 'env') renderEnv(session.snap, session.view);
  } catch { /* Keep the last completed probe. */ }
}

function renderEnv(snap, v) {
  const local = localInventory && (!snap?.inventoryAt || Date.parse(localInventory.inventoryAt) >= Date.parse(snap.inventoryAt));
  const comps = local ? localInventory.components : v?.components || [];
  // Look again once an installation has ended.
  const phases = [session.install?.phase || '', session.codex?.phase || ''];
  if (phases.some((p, i) => p !== (installPhases[i] || '') && (!p || p === 'done'))) probeComponents();
  installPhases = phases;
  preserveFocus(componentsCard, () => fill(componentsCard, ...comps.flatMap((c) => {
    const setup = { desktop_app: installer, codex_cli: codexInstaller }[c.id]?.row(c.state === 'missing') || {};
    return [h('div', { class: 'row env-row' },
    h('span', { class: 'env-row__lead', 'aria-hidden': 'true' }, icon(COMPONENT_ICONS[c.id] || 'package', 'icon--15')),
    h('div', { class: 'env-row__text' }, h('div', { class: 'env-row__title' }, c.title)),
    h('div', { class: 'env-row__end' },
      c.version ? h('span', { class: 'env-row__ver', title: c.version }, c.version) : null,
      h('span', { class: 'env-state env-state--' + c.state },
        h('span', { class: 'env-state__dot', 'aria-hidden': 'true' }), c.stateText),
      setup.button)), setup.below];
  })));

  const homes = (v && v.homeItems) || [];
  const paths = homes.map((x) => x.path);
  const locked = !!S.busy || accountsLocked(v);
  const dedicated = isMac() ? (snap?.config?.usageDedicatedHomes || []) : [];
  const homeRows = homes.map((x) => h('div', { class: 'row env-row env-row--2' },
    h('span', { class: 'env-row__lead', 'aria-hidden': 'true' }, icon('folder', 'icon--15')),
    h('div', { class: 'env-row__text' },
      h('div', { class: 'env-row__path' },
        h('span', { class: 'mono', title: x.path }, x.displayPath),
        x.isPrimary ? h('span', { class: 'tag' }, '主目录') : null,
        dedicated.includes(x.path) ? h('span', { class: 'tag' }, '专用目录') : null),
      h('div', { class: 'env-row__sub' }, [x.detail, snap.lifecycle?.conflicts?.[x.path],
        v.lifecycle?.conflicts?.find(c => c.home === x.path)?.text].filter(Boolean).join(' · '))),
    h('div', { class: 'env-row__end' },
      moreButton(() => [
        ...(x.isPrimary ? [] : [{ label: '设为主目录', icon: 'star', disabled: locked || !x.canSetPrimary,
          onSelect: () => changeHomes(snap, [x.path, ...paths.filter(p => p !== x.path)], '设为主目录', x.path) }]),
        ...(isMac() ? [{ label: dedicated.includes(x.path) ? '取消专用托管目录' : '标记为专用托管目录（启用旧版估算）', icon: 'folder',
          disabled: locked || !snap || session.desktop?.preferencesWritable === false,
          onSelect: () => changeDedicated(snap, x.path, !dedicated.includes(x.path)) }] : []),
        { label: '移除', icon: 'trash', danger: true, disabled: locked || !x.canRemove, onSelect: () => changeHomes(snap, paths.filter(p => p !== x.path), '移除目录', x.path) },
      ], { fkey: 'home:' + x.path }))));
  const add = h('div', { class: 'row' }, btn({
    label: '添加目录…', icon: 'plus', variant: 'ghost', cls: 'add-row', fkey: 'home:add',
    disabled: locked || !snap, busy: S.busy === 'home:add', busyLabel: '添加中…', onClick: () => addHome(snap, paths),
  }));
  const draft = S.homeDraft;
  const retry = draft && settingRow({ title: '未保存 · ' + draft.action, desc: draft.path,
    end: btn({ label: '重新核对', disabled: locked, onClick: () => {
      if (draft !== S.homeDraft) return;
      const { path, action, mark } = draft;
      const latest = session.snap;
      const current = latest.view.homeItems?.map(x => x.path) || [];
      if (mark != null) return changeDedicated(latest, path, mark);
      const next = current.filter(p => p !== path);
      if (action === '添加目录' && current.includes(path)) return notices.error('此目录已在列表中');
      if (action === '添加目录') next.push(path);
      if (action === '设为主目录' && current.includes(path)) next.unshift(path);
      if (action !== '添加目录' && !current.includes(path)) return notices.error('该目录已移除');
      changeHomes(latest, next, action, path);
    } }) });
  preserveFocus(homesCard, () => fill(homesCard, retry, ...homeRows, add));

  const r = (v && v.restore) || { enabled: false, detail: '' };
  preserveFocus(restoreCard, () => fill(restoreCard, settingRow({
    title: '恢复原登录', desc: r.warn && r.detail, descWarn: r.warn,
    end: btn({ label: '恢复…', variant: 'tonal', size: 'sm', fkey: 'restore', disabled: !r.enabled || !!S.busy || isReadOnly(v),
      busy: S.busy === 'restore', busyLabel: '恢复中…', onClick: () => doRestore() }),
  })));
}

async function changeDedicated(snap, path, mark) {
  const expectedVersion = snap.homesVersion;
  const action = mark ? '授权专用目录' : '取消专用目录';
  if (S.busy || quitLocked() || modalOpen() || !session.snap?.view.homeItems?.some(x => x.path === path)) return;
  const epoch = session.epoch;
  const options = { title: action + '？', confirmLabel: mark ? '授权' : '取消标记',
    body: path + '。专用目录可独立启用旧版用量估算。' };
  const ok = snap.version ? await confirmDialog(options) : await ask(options);
  if (epoch !== session.epoch) return;
  if (!ok) {
    if (expectedVersion !== session.snap?.homesVersion) {
      S.homeDraft = { action, path, mark };
      render();
    }
    return;
  }
  const dedicated = snap.config?.usageDedicatedHomes || [];
  const paths = dedicated.filter(p => p !== path);
  if (mark) paths.push(path);
  const result = await op('dedicated', () => {
    if (expectedVersion !== session.snap.homesVersion) throw Error('目录已变化，请重新确认');
    return call('update_preferences_if_match', { expectedVersion, usageDedicatedHomes: paths });
  });
  if (epoch !== session.epoch) return;
  S.homeDraft = result ? null : { action, path, mark };
  render();
}

// Every change of the directories puts the original login back first. Where
// ChatGPT cannot ask about running tasks itself, that ends them unasked.
// ChatGPT may have been started since the last push, so look again first.
async function restartNote() {
  await session.refresh();
  return session.view?.restoreRestartsDesktop ? '会重启 ChatGPT，运行中的任务会中断。' : '';
}

// Asks with the note the caller just read. ChatGPT may also be started while the
// question is open, which nothing on the page shows, so look once more and ask
// again when the answer was given without the warning.
async function confirmRestart(note, options) {
  const epoch = session.epoch;
  for (;;) {
    if (!await confirmDialog(options(note))) return false;
    const binding = confirmationKey(session.snap);
    const late = await restartNote();
    if (epoch !== session.epoch) return false;
    if (binding !== confirmationKey(session.snap)) {
      notices.error('账号、授权或目录已变化，请重新确认');
      return false;
    }
    if (!late || late === note) return true;
    note = late;
  }
}

async function changeHomes(snap, homes, action, path) {
  const expectedVersion = snap.homesVersion;
  const epoch = session.epoch;
  const note = await restartNote();
  if (epoch !== session.epoch) return;
  if (!expectedVersion || confirmationKey(snap) !== confirmationKey(session.snap)) {
    if (identityKey(snap) === identityKey(session.snap)) S.homeDraft = { action, path };
    notices.error('目录配置已变化或版本未知，请刷新后重新确认');
    session.refresh();
    return;
  }
  const hosting = session.snap.activeAccount?.source === 'cloud';
  const ok = await confirmRestart(note, (note) => ({ title: action + '？', confirmLabel: action, danger: action === '移除目录',
    body: path + '。' + (hosting ? '更改后会继续托管当前账号。' : '') + note + '移除时将清理托管凭据并尝试恢复原登录。请先确认磁盘已挂载并备份重要文件。' }));
  if (epoch !== session.epoch) return;
  if (!ok) {
    if (expectedVersion !== session.snap?.homesVersion) {
      S.homeDraft = { action, path };
      render();
    }
    return;
  }
  const result = await op('homes', () => call('set_codex_homes_if_match', { homes, expectedVersion }));
  if (epoch !== session.epoch) return;
  S.homeDraft = result ? null : { action, path };
  render();
}

async function addHome(snap, paths) {
  const epoch = session.epoch;
  const res = await op('home:add', () => call('pick_codex_home'));
  if (!res?.path || res.cancelled || epoch !== session.epoch) return;
  if (paths.includes(res.path)) {
    notices.info('此目录已在列表中', { tone: 'info' });
    return;
  }
  changeHomes(snap, [...paths, res.path], '添加目录', res.path);
}

async function doRestore(run) {
  const ok = await confirmRestart(await restartNote(), (note) => ({ title: '恢复原登录？', body: '将退出当前托管并恢复接管前的本机登录。' + leaveNote(session.view) + note, confirmLabel: '恢复' }));
  if (ok) op(run ? 'exclusive-logout' : 'restore', run || (() => call('restore_personal')));
}

// ---------- general page ----------

const THEMES = [
  { value: 'system', label: '跟随系统' },
  { value: 'light', label: '浅色' },
  { value: 'dark', label: '深色' },
];
const themeSeg = segmented({ value: 'system', options: THEMES, label: '外观', onChange: setAppearance });
const launchToggle = toggle({ checked: false, labelledby: 'pref-launch', fkey: 'pref:launch', onChange: setLaunch });
const bgToggle = toggle({ checked: false, labelledby: 'pref-bg', fkey: 'pref:bg', onChange: setBackground });
const expiryToggle = toggle({ checked: false, labelledby: 'pref-expiry', fkey: 'pref:expiry', onChange: setExpiry });
const launchDesc = h('div', { class: 'setting-row__desc', hidden: true });
const bgDesc = h('div', { class: 'setting-row__desc' });
const expiryDesc = h('div', { class: 'setting-row__desc' });
const bgApprove = btn({ label: '打开系统设置', variant: 'tonal', size: 'sm', ext: true, fkey: 'pref:bg-approve', onClick: openLoginItems });
bgApprove.hidden = true;

function toggleRow(titleText, id, desc, control, ...extra) {
  const row = h('div', { class: 'row setting-row is-toggle-row' },
    h('div', { class: 'setting-row__text' }, h('div', { class: 'setting-row__title', id }, titleText), desc),
    h('div', { class: 'setting-row__end' }, ...extra, control));
  // Clicking the row toggles; clicks on the trailing controls are their own.
  row.addEventListener('click', (e) => { if (!e.target.closest('.setting-row__end') && !control.disabled) control.click(); });
  return row;
}

const quotaPref = quotaPreference(toggleRow, session, notices, render);
const launchRow = toggleRow('开机自启', 'pref-launch', launchDesc, launchToggle);
const launchTitle = launchRow.querySelector('.setting-row__title');
const bgRow = toggleRow('登录 Mac 后在后台保持托管', 'pref-bg', bgDesc, bgToggle, bgApprove);
bgRow.hidden = true;

const autoSwitch = createAutoSwitch({ op, redraw: render, refresh: () => session.refresh(), identity: () => identityKey(session.snap),
  labelledby: 'pref-auto-switch', signin: () => session.signin });
const autoRow = toggleRow('额度用完自动切换', 'pref-auto-switch', autoSwitch.desc, autoSwitch.control);
autoRow.hidden = true;

const versionRow = h('div', { class: 'row setting-row' });
const updateRowInner = h('div', { class: 'setting-row' });
const updateDrawer = h('div', { class: 'drawer row' }, h('div', { class: 'drawer__inner' }, updateRowInner));
updateDrawer.inert = true;
const exportRow = h('div', { class: 'row setting-row' });
const accountRowEl = h('div', { class: 'row setting-row' });
const updateSection = section('版本与更新', null, h('div', { class: 'card' }, versionRow, updateDrawer));
const crashToggle = toggle({ checked:false, labelledby:'pref-crash', fkey:'pref:crash', onChange: async (enabled, revert) => {
  toggleBusy(crashToggle, true);
  try { await session.preference('update_preferences', { autoSendCrashReports:enabled }); }
  catch (e) { revert(); notices.error(e.message); }
  finally { toggleBusy(crashToggle, false); render(); }
} });
const usageStatus = h('div', { class: 'usage-status' });
const usageNote = h('div', { class: 'usage-note setting-row__desc is-warn', hidden: true },
  '检测到曾登录非托管账号，相关专用目录已自动降级为混用。');
const legacyToggle = toggle({ checked: false, labelledby: 'pref-legacy', fkey: 'pref:legacy', onChange: async (enabled, revert) => {
  toggleBusy(legacyToggle, true);
  try { await session.preference('update_preferences', { usageLegacyEstimation: enabled }); }
  catch (e) { revert(); notices.error(e.message); }
  finally { toggleBusy(legacyToggle, false); render(); }
} });

function renderUsage(usage) {
  let statusText = '待托管 / 部分覆盖';
  let pillTone = 'idle';
  let detail = '';
  if (usage?.enabledByServer === false || usage?.state === 'paused_by_server') {
    statusText = '服务端已暂停';
  } else if (usage?.needsNewSession) {
    statusText = '旧对话未计入';
    detail = '请在当前账号下新建对话';
    pillTone = 'warn';
  } else if (usage?.state === 'active') {
    statusText = '运行中';
    pillTone = 'ok';
    if (usage.lastSyncAt) detail = '最近同步 ' + new Date(usage.lastSyncAt).toLocaleTimeString();
  } else if (usage?.state === 'degraded') {
    statusText = '异常降级';
    pillTone = 'warn';
  } else if (usage?.state === 'unsupported') {
    statusText = '暂不支持';
  } else if (usage?.pendingOutbox > 0) {
    detail = usage.pendingOutbox + ' 条待同步';
  }
  const health = [
    detail, usage?.backlogFiles && '积压 ' + usage.backlogFiles + ' 个文件',
    usage?.oldestPendingAt && '最早待处理 ' + new Date(usage.oldestPendingAt).toLocaleString(),
    usage?.pendingOutbox && usage.pendingOutbox + ' 条待同步',
    usage?.droppedOutbox && '已丢弃 ' + usage.droppedOutbox + ' 条',
    usage?.coverageGapReason && '采集缺口 ' + usage.coverageGapReason,
  ].filter(Boolean);
  fill(usageStatus, statusPill({ statusText, pillTone }), [...new Set(health)].join(' · '));
  usageNote.hidden = !usage?.autoDowngradedHomes?.length;
}

const feedbackRow = settingRow({ title:'反馈问题',
  end:btn({ label:'反馈…', variant:'tonal', size:'sm', onClick:() => feedbackDialog() }) });
const outbox = h('div', { class: 'card', 'aria-label': '反馈发件箱' });
const outboxSection = section('反馈发件箱', btn({ label: '刷新', variant: 'ghost', size: 'sm', onClick: refreshOutbox }), outbox);
const crashRow = settingRow({ title: '待处理的崩溃报告',
  end: btn({ label: '查看…', variant: 'secondary', size: 'sm', onClick: () => feedbackDialog({ kind: 'crash' }) }) });
// Neither is worth a line while it is empty.
outboxSection.hidden = crashRow.hidden = true;
const gaugeToggle = toggle({ checked: true, disabled: true, labelledby: 'pref-gauge', fkey: 'pref:gauge',
  onChange: async (enabled, revert) => {
    toggleBusy(gaugeToggle, true);
    try { await call('set_tray_mood', { enabled }); }
    catch (e) { revert(); notices.error(e.message); }
    finally { toggleBusy(gaugeToggle, false); }
  } });
const gaugeRow = toggleRow(isMac() ? '菜单栏显示额度' : '任务栏显示额度', 'pref-gauge', null, gaugeToggle);
session.onTrayMood = ({ enabled }) => {
  gaugeToggle.disabled = false;
  if (!gaugeToggle.hasAttribute('aria-disabled')) gaugeToggle.setAttribute('aria-checked', String(enabled));
};

const themeHint = h('div', { class: 'setting-row__desc' });
const maintSection = section('维护', null, h('div', { class: 'card' }, feedbackRow, crashRow, exportRow), outboxSection);

const legacyRow = toggleRow('旧版 Codex (< 0.179) 估算统计', 'pref-legacy', null, legacyToggle);
const privacySection = section('用量统计与隐私', null, h('div', { class: 'card usage-card' },
  settingRow({ title: '平台托管账号用量统计', end: usageStatus,
    desc: '只统计用量，不读取提示词和代码' }),
  legacyRow,
  usageNote,
  settingRow({ title: '出口 IP 观测',
    desc: '登录期间记录公网 IP，并向 CleanIP 查询评分，保留 180 天' })));

pages.general.append(slots.general,
  section('外观', null, h('div', { class: 'card' }, settingRow({ title: '主题', id: 'pref-theme', desc: themeHint, end: themeSeg }), gaugeRow)),
  section('偏好', null, h('div', { class: 'card' },
    launchRow,
    bgRow,
    autoRow,
    toggleRow('自动发送崩溃报告', 'pref-crash', null, crashToggle),
    toggleRow('系统通知', 'pref-expiry', expiryDesc, expiryToggle), quotaPref.row)),
  privacySection,
  updateSection,
  maintSection,
  section('账户', null, h('div', { class: 'card' }, accountRowEl)));

async function setAppearance(mode) {
  const prev = currentTheme();
  S.themePending = mode;
  setTheme(mode);
  try {
    await session.preference('set_appearance', { mode });
  } catch (e) {
    setTheme(prev);
    themeSeg.setValue(prev);
    notices.error(e.message);
  } finally {
    S.themePending = null;
    render();
  }
}

function currentTheme() {
  const t = (session.snap && session.snap.config && session.snap.config.theme) || (session.desktop && session.desktop.theme) || 'system';
  return t === 'light' || t === 'dark' ? t : 'system';
}

async function setLaunch(enabled, revert) {
  if (S.launchBusy) { revert(); return; }
  S.launchBusy = true;
  render();
  try {
    const res = await call('set_launch_at_login', { enabled });
    if (session.desktop) {
      session.desktop.launchAtLoginStatus = res.status;
      session.desktop.launchAtLogin = !!res.enabled;
      session.desktop.launchAtLoginSupported = !!res.supported;
    }
  } catch (e) {
    revert();
    notices.error(e.message);
  } finally {
    S.launchBusy = false;
    render();
  }
}

// 「登录 Mac 后在后台保持托管」(contract §2/§3/§5): explain before turning on, warn
// before turning off; a failed call puts the switch back and shows the error.
async function setBackground(enabled, revert) {
  if (S.bgBusy || S.busy || quitLocked()) { revert(); return; }
  S.bgBusy = 'confirm';
  render();
  const ok = await confirmDialog(enabled ? {
    title: '在后台保持托管？',
    body: '开启后，登录 Mac 时后台会自动向服务器核对授权，有效且本机没有冲突时才恢复托管，无需打开界面。仅退出界面不会中断托管，可随时在这里关闭。',
    confirmLabel: '开启',
  } : {
    title: '关闭后台托管？',
    body: '将停止托管并归还当前账号。之后登录 Mac 时不会自动恢复托管。',
    confirmLabel: '停止并关闭',
    danger: true,
  });
  if (!ok) {
    S.bgBusy = '';
    revert();
    render();
    return;
  }
  S.bgBusy = 'call';
  render();
  try {
    const result = await call('set_background_hosting', { enabled });
    session.takeBackground(result);
    if (result.exit) notices.info(exitText(result.exit), { tone: 'info', ttl: 15000 });
    session.refresh();
  } catch (e) {
    revert();
    notices.error(e.message);
    // A blocked turn-off keeps the off intent in Go (contract §3), so the switch
    // follows the shell's state rather than the value from before the call.
    await call('get_background_state').then((bg) => session.takeBackground(bg)).catch(() => {});
  } finally {
    S.bgBusy = '';
    render();
  }
}

function openLoginItems() {
  if (session.desktop?.background?.restoreFailed) {
    if (!bgToggle.disabled) bgToggle.click();
    return;
  }
  call('open_login_items_settings').catch((e) => notices.error(e.message));
}

async function setExpiry(enabled, revert) {
  if (S.expiryBusy) { revert(); return; }
  S.expiryBusy = true;
  render();
  try {
    await session.preference('update_preferences', { notifyExpiry: enabled });
  } catch (e) {
    revert();
    notices.error(e.message);
  } finally {
    S.expiryBusy = false;
    render();
  }
}

async function checkUpdate() {
  if (S.checking || S.busy) return;
  S.checkFailed = false;
  S.checking = true;
  render();
  try {
    await session.updateNow('check_update_now');
  } catch (e) {
    S.checkFailed = true;
    notices.error(e.message);
  } finally {
    S.checking = false;
    render();
  }
}

function applyUpdate() {
  if (!S.checking) op('apply-update', () => session.updateNow('apply_update_now'));
}

async function exportDiagnostics() {
  if (S.exportBusy) return;
  S.exportBusy = true;
  render();
  try {
    const res = await call('export_diagnostics_file');
    if (res && res.saved) {
      const generation = S.exportGeneration = Symbol();
      notices.info('已导出到 ' + res.path, {
        action: 'export',
        actionLabel: isMac() ? '在访达中显示' : '在资源管理器中显示',
        onAction: () => !S.exportBusy && generation === S.exportGeneration && call('reveal_export').catch((e) => notices.error(e.message)),
      });
    }
  } catch (e) {
    notices.error(e.message);
  } finally {
    S.exportBusy = false;
    render();
  }
}

async function doLogout() {
  const note = await restartNote();
  const expectedVersion = session.snap.version;
  const ok = await confirmRestart(note, (note) => ({ title: '退出登录？', body: '将停止本机托管并尝试恢复原登录。' + leaveNote(session.view) + note + '云端未确认时设备名额可能仍被占用。', confirmLabel: '退出登录', danger: true }));
  if (ok) op('logout', () => call('logout_if_match', { expectedVersion }));
}

function renderGeneral(snap, v) {
  const d = session.desktop || {};
  const ro = isReadOnly(v);
  const prefLocked = !snap || ro || d.preferencesWritable !== true;
  themeHint.textContent = ro || snap?.themeSessionOnly || d.themeSessionOnly ? '仅当前会话生效' : '';
  themeSeg.inert = !ro && d.preferencesWritable === false;
  themeSeg.setAttribute('aria-disabled', String(themeSeg.inert));
  if (themeSeg.inert) themeHint.textContent = d.preferencesReason || '偏好设置暂不可写';
  if (!S.themePending) themeSeg.setValue(currentTheme());

  autoRow.hidden = !autoSwitch.render(v, S.busy, snap?.connectionState !== 'reconnecting') || !snap?.enrolled;

  // macOS: menu bar icon at login + background hosting; Windows: start at login only.
  const mac = isMac();
  launchTitle.textContent = mac ? '登录时显示菜单栏图标' : '开机自启';
  // A switch with a write in flight is aria-disabled (toggleBusy), not disabled, so
  // it keeps keyboard focus; `disabled` only means it cannot be changed at all.
  if (!S.launchBusy) {
    launchToggle.setAttribute('aria-checked', d.launchAtLogin ? 'true' : 'false');
  }
  const launch = d.launchAtLoginStatus || 'unknown';
  launchToggle.disabled = !d.launchAtLoginSupported || launch === 'unknown';
  toggleBusy(launchToggle, S.launchBusy);
  // These rows speak up only when something is wrong or left to do. The switch
  // itself says whether it is on.
  launchDesc.hidden = false;
  launchDesc.textContent = { unknown: '读取失败，请重新打开设置核实', enabled: '', disabled: '', notRegistered: '', requiresApproval: '等待系统批准，请在登录项中允许',
    unsupported: mac ? '移到「应用程序」文件夹后可用' : '当前安装方式不支持' }[launch] ?? '状态待核实';
  launchToggle.hidden = launch === 'unknown';

  const bg = d.background;
  bgRow.hidden = !(mac && bg);
  if (mac && bg) {
    const lc = lifecycleOf(v);
    if (!S.bgBusy) bgToggle.setAttribute('aria-checked', bg.enabled ? 'true' : 'false');
    // Turning hosting back on is refused while a conflict or pending return is open.
    // Checked only while idle: during its own dialog and call the switch stays focusable.
    const blockOn = !bg.enabled && lc.canEnableHosting === false;
    bgToggle.disabled = !bg.supported || bg.systemStatus === 'notFound' || ro || (blockOn && !S.bgBusy);
    toggleBusy(bgToggle, !!S.bgBusy);
    const sysWarn = !!bg.needsApprovalAction || bg.systemStatus === 'requiresApproval' || bg.systemStatus === 'notFound';
    const bgDisabledReason = !bg.supported
      ? '移动到「应用程序」文件夹后可用'
      : ro
        ? (lc.readOnlyText || '当前为只读状态，暂不可更改')
        : blockOn
          ? (lc.stopProgress === 'running' ? lc.stopProgressText : '请先完成待归还或处理本机冲突后再开启')
          : '';
    // Approval or missing components have to be fixed first (even a resolved
    // conflict would not turn hosting on), so it is never replaced by the disabled reason.
    const asSwitched = bg.enabled ? bg.connected && !bg.outdated : bg.systemStatus !== 'enabled';
    const bgSub = (sysWarn && bg.statusText) || bgDisabledReason || (!asSwitched && bg.statusText) || '';
    bgDesc.textContent = bg.restoreFailed ? '后台没有启动' : bgSub;
    bgDesc.hidden = !bgDesc.textContent;
    bgDesc.classList.toggle('is-warn', sysWarn || ro || blockOn);
    bgApprove.hidden = !bg.needsApprovalAction && launch !== 'requiresApproval' && !bg.restoreFailed;
    if (bgApprove.dataset.retry !== String(!!bg.restoreFailed)) {
      bgApprove.dataset.retry = String(!!bg.restoreFailed);
      bgApprove.textContent = bg.restoreFailed ? '重试' : '打开系统设置';
    }
    bgApprove.disabled = ro || (bg.restoreFailed && bgToggle.disabled); // the bridge rejects open_login_items_settings while read-only
  }

  if (!S.expiryBusy) {
    expiryToggle.setAttribute('aria-checked', snap && snap.config && snap.config.notifyExpiry ? 'true' : 'false');
  }
  if (!crashToggle.hasAttribute('aria-disabled')) crashToggle.setAttribute('aria-checked', String(!!snap?.config?.autoSendCrashReports));
  crashToggle.disabled = expiryToggle.disabled = prefLocked;
  toggleBusy(expiryToggle, S.expiryBusy);
  quotaPref.render(snap, prefLocked || S.expiryBusy);
  const blocked = { denied: '已拒绝，请在系统设置中允许后回到应用', not_authorized: '尚未授权，请在系统设置中允许',
    unsupported: '系统不支持', disabled: '系统已关闭通知，请检查通知设置或系统策略',
    unavailable: '通知渠道不可用，请检查安装', delivery_failed: '通知投递失败，请检查系统设置' }[d.notificationStatus];
  expiryDesc.textContent = [snap?.config?.notifyExpiry && blocked, d.preferencesReason].filter(Boolean).join(' · ');

  renderUsage(snap?.usage);
  if (!legacyToggle.hasAttribute('aria-disabled')) {
    legacyToggle.setAttribute('aria-checked', String(mac && !!snap?.config?.usageLegacyEstimation));
  }
  legacyToggle.disabled = !mac || prefLocked;
  legacyRow.hidden = !mac;

  // 版本与更新
  const u = session.update || (d.update || {});
  const checking = S.checking || !!u.checking;
  const desc = [h('span', { class: 'mono num' }, u.currentLabel || '')];
  if (u.beta) desc.push(h('span', { class: 'tag' }, '测试版'));
  if (u.checkError) desc.push(h('span', { class: 'is-warn' }, u.checkError));
  if (u.phase === 'latest' && u.manual && !checking && !u.checkError && !S.checkFailed) {
    desc.push(h('span', { 'aria-hidden': 'true' }, '·'),
      h('span', { class: 'ok' }, icon('check-circle', 'icon--12'), '已是最新版本'));
  }
  const updating = UPDATING.has(u.phase);
  preserveFocus(versionRow, () => fill(versionRow,
    h('div', { class: 'setting-row__text' },
      h('div', { class: 'setting-row__title' }, '当前版本'),
      h('div', { class: 'setting-row__desc' }, ...desc)),
    h('div', { class: 'setting-row__end' }, btn({
      label: '检查更新', variant: 'tonal', size: 'sm', fkey: 'upd:check', busy: checking, busyLabel: '检查中…',
      disabled: updating || ro || !!S.busy, onClick: checkUpdate,
    }))));

  const show = updateVisible(u);
  if (show) {
    const failed = u.phase === 'failed', undone = u.phase === 'undone', blocked = !updating && !undone && !u.canSelfUpdate;
    const sub = updating ? u.stageText || '准备中…' : failed ? u.error || '更新失败' : blocked ? u.blockReason : u.sizeText;
    const off = ro || !!S.busy || checking, end = [];
    // It goes on by itself, so a click only spares some waiting.
    if (!updating && u.canSelfUpdate) end.push(btn({ label: failed ? '重试' : '立即更新', variant: 'primary', size: 'sm', fkey: failed ? 'upd:retry' : 'upd:apply', disabled: off, onClick: applyUpdate }));
    if (!updating && u.downloadUrl && (failed || blocked || u.locked)) {
      end.push(btn({ label: '下载安装包', variant: 'secondary', size: 'sm', fkey: 'upd:download',
        onClick: () => call('open_external', { url: u.downloadUrl }).catch((e) => notices.error(e.message)) }));
    }
    if (!updating && !u.locked && (failed || undone || !end.length)) end.unshift(reportButton(sub || u.title || '更新失败', 'update'));
    preserveFocus(updateRowInner, () => fill(updateRowInner,
      h('div', { class: 'setting-row__text' },
        h('div', { class: 'setting-row__title is-strong' }, u.locked && !updating ? u.lockText : u.title || '新版本'),
        sub ? h('div', { class: 'setting-row__desc' + (failed || blocked ? ' is-warn' : '') }, h('span', { class: 'num' }, sub)) : null),
      end.length ? h('div', { class: 'setting-row__end' }, ...end) : null,
      updating ? progressLine(u) : null));
  }
  if (updateDrawer.classList.contains('is-open') !== show) setDrawer(updateDrawer, show);

  preserveFocus(exportRow, () => fill(exportRow,
    h('div', { class: 'setting-row__text' },
      h('div', { class: 'setting-row__title' }, '导出诊断')),
    h('div', { class: 'setting-row__end' }, btn({ label: '预览', size: 'sm', variant: 'ghost', onClick: previewDiagnostics }), btn({
      label: '导出…', icon: 'upload', variant: 'tonal', size: 'sm', fkey: 'export',
      busy: S.exportBusy, busyLabel: '导出中…', disabled: !snap, onClick: exportDiagnostics,
    }))));

  const card = (v && v.accountCard) || { title: '未登录' };
  const enrolled = !!(snap && snap.enrolled);
  const descText = !enrolled ? '' : (card.canLogout ? card.detail : card.logoutHint);
  preserveFocus(accountRowEl, () => fill(accountRowEl,
    h('div', { class: 'setting-row__text' },
      h('div', { class: 'setting-row__title ellipsis', title: card.title }, card.title),
      descText ? h('div', { class: 'setting-row__desc' + (enrolled && !card.canLogout ? ' is-warn' : '') }, descText) : null),
    h('div', { class: 'setting-row__end' }, enrolled
      ? btn({ label: '退出登录', icon: 'log-out', variant: 'danger-ghost', size: 'sm', fkey: 'logout',
        disabled: !card.canLogout || ro || (!!S.busy && S.busy !== 'logout'), busy: S.busy === 'logout', busyLabel: '退出中…', onClick: doLogout })
      : btn({ label: '登录', variant: 'primary', size: 'sm', fkey: 'login', disabled: !snap || ro, onClick: openLogin }))));
}

// ---------- render ----------

function renderRail(v) {
  const tone = v && v.pillTone;
  accountDot.hidden = !(tone === 'warn' || tone === 'danger');
  accountDot.className = 'rail__dot rail__dot--' + (tone === 'danger' ? 'danger' : 'warn');
  const u = session.update || {};
  const version = u.currentVersion || (session.desktop && session.desktop.runtime && session.desktop.runtime.version) || '';
  fill(verBtn,
    u.available ? h('span', { class: 'rail__ver-dot', 'aria-hidden': 'true' }) : null,
    version ? 'v' + version : '');
  verBtn.title = u.available ? (u.title || '有新版本') : '版本与更新';
  verBtn.setAttribute('aria-label', verBtn.title + (version ? '，当前 v' + version : ''));
}

let outboxSeq = 0, box, feedbackChanged;
session.onReport = () => { if (settingsVisible && S.tab === 'general') refreshOutbox(); };
function clearOutbox() {
  outboxSeq++;
  box = null;
  fill(outbox);
}
function reportIdentity() {
  return JSON.stringify([identityKey(session.snap), session.snap?.connectionState, session.desktop?.background?.connected,
    box?.anonymous, box?.diagnosticsAvailable]);
}

function showModalHint(text) {
  const dialog = document.querySelector('.scrim.is-open .modal');
  if (!dialog) return notices.error(text);
  let hint = dialog.querySelector('.modal-hint');
  if (!hint) {
    hint = h('div', { class: 'modal-hint', role: 'status' });
    dialog.prepend(hint);
  }
  hint.textContent = text;
  hint.scrollIntoView({ block: 'nearest' });
}

function outboxRows(data) {
  const rows = [];
  const queued = data.queued || [];
  if (!data.used && !queued.length && !data.recent?.length) return rows;
  rows.push(settingRow({ title: (data.used == null ? '总占用未知' : '全机排队 ' + data.used + ' / 20') + ' · 当前可清理 ' + queued.length + ' 条' }));
  for (const r of [...queued, ...(data.recent || [])]) {
    const title = { recoverable: '崩溃报告未送达', expired: '原身份已失效，排队已过期', configuration_error: '请检查反馈地址和证书',
      identity_changed: '反馈身份已变化', queued: '等待重试', sent: '已送达', rejected: '被拒收，请检查内容后手动反馈',
      rate_limited: '请求限流（429），请稍后手动重试' }[r.status] || '状态待核实';
    const desc = [new Date(r.at).toLocaleString(), '本机编号 ' + r.clientReportId, r.id && '跟踪编号 ' + r.id].filter(Boolean).join(' · ');
    const remove = btn({ label: '删除', variant: 'danger-ghost', size: 'sm', fkey: 'delete:' + r.clientReportId,
      onClick: async () => {
        if (data !== box) return;
        if (!sure(remove, '确认删除')) return;
        remove.disabled = true;
        try {
          await call('delete_queued_report', { id: r.clientReportId });
          await refreshOutbox();
        } catch (e) { remove.disabled = false; showModalHint(e.message); }
      } });
    const retry = data.recoverable?.includes(r.clientReportId) ? btn({ label: '重发崩溃报告', variant: 'secondary', size: 'sm',
      onClick: async () => {
        if (data !== box || retry.disabled) return;
        retry.disabled = true;
        try {
          await call('retry_crash_report', { id: r.clientReportId });
          await refreshOutbox();
        } catch (e) { retry.disabled = false; showModalHint(e.message); }
      } }) : null;
    rows.push(settingRow({ title, desc, end: r.status === 'queued' ? remove : retry }));
  }
  return rows;
}

async function refreshOutbox() {
  const seq = ++outboxSeq;
  try {
    const result = await call('get_report_outbox');
    if (seq !== outboxSeq) return;
    box = result;
    const rows = outboxRows(box);
    outboxSection.hidden = !rows.length;
    preserveFocus(outbox, () => fill(outbox, ...rows));
    const crashes = await call('get_pending_crashes').catch(() => null);
    if (seq !== outboxSeq) return;
    crashRow.hidden = !crashes?.length;
    const inline = $('feedback-queue');
    if (inline) fill(inline, ...outboxRows(box));
    feedbackChanged?.();
  } catch (e) {
    if (seq !== outboxSeq) return;
    box = null;
    outboxSection.hidden = false;
    fill(outbox, settingRow({ title: '发件箱读取失败', desc: e.message }));
    feedbackChanged?.();
  }
}
async function previewDiagnostics() {
  const epoch = session.epoch;
  try {
    const data = await call('export_diagnostics');
    if (epoch !== session.epoch || modalOpen() || quitLocked()) return;
    const m = openModal({ role: 'dialog', labelledby: 'diag-title', onCancel: () => m.close() });
    const close = btn({ label: '关闭', variant: 'secondary', onClick: () => m.close() });
    fill(m.dialog, h('h2', { id: 'diag-title', class: 'modal__title' }, '脱敏诊断预览'),
      h('textarea', { class: 'input feedback-preview', readonly: true, value: JSON.stringify(data, null, 2), 'aria-label': '诊断内容' }),
      '导出时会重新采集，请核对最终文件。', close);
    close.focus();
  } catch (e) { notices.error(e.message); }
}

function render() {
  bulletins.render();
  const snap = session.snap;
  checkup.validate();
  if (pressing(render)) {
    exclusiveCard.checkAccess(S.tab === 'accounts' && snap?.enrolled && S.identity === identityKey(snap) ? session.view : null, S.busy);
    return;
  }
  quit.validate();
  if (confirmation && confirmation.binding !== confirmationKey(snap, confirmation.item)) {
    confirmation.cancel();
    confirmation = null;
    notices.error('账号、授权或目录已变化，请重新确认');
    return;
  }
  if (S.menuVersion !== snap?.version) {
    S.menuVersion = snap?.version;
    closeMenu();
  }
  if (S.identity !== identityKey(snap)) {
    const first = !S.known; // nobody is known yet, and the shop may be reading already
    S.known = !!snap;
    S.identity = identityKey(snap);
    S.homeDraft = null;
    closeSwap(true);
    exclusiveCard.hide();
    if (!first) shop.reset();
    if (!first && S.tab === 'shop' && snap?.enrolled) shop.open();
    clearOutbox();
    if (S.tab === 'general') refreshOutbox();
  }
  feedbackChanged?.();
  const v = session.view;
  // The shop can close while its page is open, and does so at a logout.
  if (S.tab === 'shop' && v && !v.shop && !snap.stale) { shop.reset(); setTab('accounts'); return; }
  placeTabs();
  renderRail(v);
  renderHeader(snap, v);
  // The accounts page shows lifecycle cards, so its notice slot skips their texts;
  // the other pages keep them as notices (contract §1).
  const lc = lifecycleOf(v);
  const ro = isReadOnly(v);
  const list = notices.items(v, session.coreError, { identity: identityKey(snap), batch: snap?.grant?.generation, exclude: S.tab === 'accounts' ? lifecycleTexts(lc) : null, readOnly: ro,
    readError: session.readError, retry: () => session.refresh() });
  for (const [id, slot] of Object.entries(slots)) {
    renderNoticeSlot(slot, id === S.tab ? list : [], notices.page, noticeHandlers);
  }
  if (S.tab === 'accounts') renderAccounts(snap, v);
  else exclusiveCard.hide();
  if (S.tab === 'shop') shop.draw();
  if (S.tab === 'env') renderEnv(snap, v);
  if (S.tab === 'general') renderGeneral(snap, v);
  swap.render();
  if (quitModal) quitModal.render();
}

// ---------- quit (contract §4: the settings window confirms in a modal) ----------

const checkup = createCheckup({ session, notices, navigate: setTab, inventory: () => localInventory, exclusive: exclusiveCard,
  busy: () => !!S.busy || quitLocked() || !!S.bgBusy,
  actions: { ...lifeHandlers, login: openLogin, settings: openLoginItems, notice: noticeHandlers.action } });

const quit = createQuitFlow(onQuitChange, session, () => !!S.busy || !!S.bgBusy);
let quitModal = null;

function onQuitChange(reason) {
  $('quit-status').hidden = !quit.loading;
  if (reason === 'close') {
    if (quitModal) quitModal.close();
    quitModal = null;
    return;
  }
  if (reason === 'open' && !quitModal) {
    quitModal = quitDialog(quit, { hint: () => lifecycleOf(session.view).longOfflineHint });
    return;
  }
  if (quitModal) {
    quitModal.render();
    if (reason === 'open' || reason === 'focus') quitModal.focus();
  }
}

// The shell shows the popover for ⌘Q / tray「退出」and confirms there; the settings
// window only takes a quit_requested that is addressed to it.
session.onQuitRequested = (p) => {
  if (p.window !== 'settings') return;
  bulletins.close();
  if (modalOpen()) return showModalHint('请先完成或取消当前操作，再退出。');
  closeSwap(true);
  quit.start();
};

// ---------- lifecycle ----------

installGuards({
  onEscape() {
    if (checkup.close() || exclusiveCard.escape()) return;
    if (S.swapOpen) return closeSwap();
    call('close_window', { window: 'settings' }).catch(() => {});
  },
  onCloseShortcut() { call('close_window', { window: 'settings' }).catch(() => {}); },
});

document.addEventListener('keydown', (e) => {
  if (modalOpen() || e.isComposing || !(e.metaKey || e.ctrlKey) || e.altKey || e.shiftKey) return;
  const to = tabs()[['1', '2', '3', '4'].indexOf(e.key)];
  if (to) {
    e.preventDefault();
    setTab(to.id);
  }
});

onWindow('ui:navigate', (p) => {
  bulletins.close();
  if (modalOpen() || quitLocked()) return showModalHint('请先完成当前操作，再重新打开所需页面。');
  if (p && p.window === 'settings') {
    setTab(p.tab || S.tab, p.section);
    if (p.section === 'feedback') feedbackDialog(p.prefill || {});
  }
});
// The collector publishes independently of daemon push events.
setInterval(() => {
  if (settingsVisible && !document.hidden && S.tab !== 'accounts' && !modalOpen() && !S.busy && !S.bgBusy && !quitLocked()) {
    session.refresh();
    if (S.tab === 'general') {
      session.refreshDesktop();
      refreshOutbox();
    }
  }
}, 15000);
onWindow('ui:shown', () => {
  exclusiveCard.show();
  settingsVisible = true;
  render(); // what waits to be seen is on screen now
  if (S.tab === 'shop') shop.refresh();
  probeComponents();
  if (S.tab === 'general') refreshOutbox();
  session.refresh();
  session.refreshDesktop();
});
onWindow('ui:reset', () => {
  checkup.close();
  confirmation?.cancel();
  closeSwap(true);
  exclusiveCard.hide();
  closeMenu();
});
// A notice that is not seen does not use up its time.
document.addEventListener('visibilitychange', () => document.hidden ? notices.shown('') : render());
onWindow('ui:hidden', () => {
  checkup.close();
  S.homeDraft = null;
  settingsVisible = false;
  notices.shown('');
  shop.reset();
  probeSeq++;
  confirmation?.cancel();
  if (!quit.busy) quit.cancel();
  closeMenu();
  exclusiveCard.reset();
  closeSwap(true);
  notices.clearTransient();
});

(async () => {
  const q = new URLSearchParams(location.search);
  session.refreshDesktop();
  session.refresh();
  setTab(q.get('tab') || 'accounts', q.get('section') || undefined);
  call('ui_ready', { window: 'settings', width: window.innerWidth, height: window.innerHeight }).catch(() => {});
  finishBoot();
})();

async function feedbackDialog(prefill = {}) {
  if (modalOpen() || quitLocked()) return showModalHint('请先完成当前操作。');
  const epoch = session.epoch;
  const site = prefill.loginSite;
  if (site === '') return notices.error('请在登录页核对服务器地址后再反馈');
  await refreshOutbox();
  const crash = prefill.kind === 'crash';
  let pending = [];
  if (crash) {
    try { pending = await call('get_pending_crashes'); }
    catch (e) { notices.error(e.message); return; }
    if (!pending.length) { notices.info('没有待发送的崩溃记录'); return; }
  }
  if (epoch !== session.epoch || modalOpen() || quitLocked()) return;
  let busy = false, identity = reportIdentity(), reviewRequired = !site && !box;
  const m = openModal({ role:'dialog', labelledby:'feedback-title', onCancel:() => {
    if (!busy) {
      feedbackChanged = null;
      m.close();
    }
  } });
  m.dialog.classList.add('feedback');
  const category = h('select', { class:'input', 'aria-label':'问题类型' });
  const names = crash ? { crash:'崩溃' } : { connect:'无法连接', switch:'切换账号', login:'登录绑定', update:'更新', other:'其他' };
  for (const [value, label] of Object.entries(names)) category.append(h('option', { value }, label));
  category.value = crash ? 'crash' : prefill.category || 'other';
  const desc = h('textarea', { class:'input', maxlength:4000, placeholder:'发生了什么？你当时在做什么？', 'aria-label':'问题描述' });
  const contact = h('input', { class:'input', maxlength:200, placeholder:'联系方式（可选）', 'aria-label':'联系方式' });
  const logs = h('input', { type:'checkbox', checked:!site });
  const confirmSite = h('input', { type:'checkbox' });
  if (site) category.disabled = true;
  const checks = pending.map(c => h('input', { type:'checkbox', checked:!prefill.crashIds?.length || prefill.crashIds.includes(c.id), value:c.id }));
  const preview = h('textarea', { class:'input feedback-preview', readonly:true, hidden:true, 'aria-label':'将发送的内容' });
  const status = h('div', { role:'status', class:'modal__body' });
  const title = h('h2', { class:'modal__title', id:'feedback-title' }, '反馈问题');
  const cancel = btn({ label:'取消', variant:'secondary', onClick:() => m.cancel() });
  const show = btn({ label:'查看将发送的内容', variant:'ghost', size:'sm', onClick:() => submit(true) });
  const send = btn({ label:'发送', variant:'primary', onClick:() => submit(false) });
  let previewId = '';
  feedbackChanged = () => {
    if (identity === reportIdentity()) return;
    identity = reportIdentity();
    reviewRequired = true;
    confirmSite.checked = false;
    previewId = preview.value = '';
    resetPreview();
    if ($('feedback-queue')) fill($('feedback-queue'));
    status.textContent = '反馈身份已变化，请重新预览后发送。';
  };
  function resetPreview() { preview.hidden = true; show.textContent = '查看将发送的内容'; }
  m.dialog.addEventListener('input', () => { previewId = ''; resetPreview(); });
  fill(m.dialog, title, category,
    prefill.title ? h('div', { class:'modal__body' }, prefill.title) : null,
    pending.map((c,i) => h('label', null, checks[i], c.process === 'desktop' ? '桌面端 ' : '后台服务 ', new Date(c.at).toLocaleString())),
    h('label', null, crash ? '问题描述（可选）' : '问题描述（必填）', desc), contact,
    h('div', { class:'feedback-options' }, site
      ? h('label', null, confirmSite, '确认匿名发送至 ', h('bdi', { dir:'ltr' }, site), '（不含日志和诊断，不自动重试）')
      : h('label', null, logs, '附带诊断信息和最近日志'), show),
    preview,
    status, h('div', { id: 'feedback-queue', hidden: true }), h('div', { class:'modal__btns' }, cancel, send));
  feedbackChanged?.();
  desc.focus();
  async function submit(view) {
    if (busy) return;
    if (site && !confirmSite.checked) { status.textContent = '请先确认反馈接收站点'; confirmSite.focus(); return; }
    const target = reportIdentity();
    if (!view && reviewRequired && !previewId) { status.textContent = '请重新查看将发送的内容'; return; }
    if (view && !preview.hidden) { resetPreview(); return; }
    const crashIds = checks.filter(c => c.checked).map(c => c.value);
    if (crash && !crashIds.length) { status.textContent = '请选择崩溃记录'; return; }
    if (!view && !crash && !desc.value.trim()) { status.textContent = '请填写问题描述'; desc.focus(); return; }
    const params = { previewId:view ? '' : previewId, kind:prefill.kind || 'manual', title:prefill.title || '', category:category.value,
      description:desc.value.trim(), contact:contact.value.trim(), includeLogs:logs.checked, crashIds };
    if (site) Object.assign(params, { loginSite: site, confirmed: confirmSite.checked, includeLogs: false, category: 'login' });
    const trigger = view ? show : send;
    const controls = [site ? confirmSite : category, desc, contact, logs, ...checks, cancel, view ? send : show];
    busy = true;
    status.textContent = '';
    controls.forEach(el => { el.disabled = true; });
    trigger.setAttribute('aria-busy', 'true');
    fill(trigger, spinner(), view ? '生成中…' : '发送中…');
    try {
      const result = await call(view ? 'preview_report' : 'submit_report', params);
      if (view) {
        if (target !== reportIdentity()) return;
        previewId = result.clientReportId;
        preview.value = JSON.stringify(result, null, 2);
        preview.hidden = false;
        preview.focus();
        preview.setSelectionRange(0, 0);
        preview.scrollTop = 0;
        return;
      }
      const done = btn({ label:'完成', variant:'primary', onClick:() => m.close() });
      const copy = btn({ label:'复制编号', variant:'secondary', onClick:async () => {
        try { await copyText(result.id); copy.textContent = '已复制'; }
        catch { status.textContent = '请手动复制编号 ' + result.id; }
      } });
      feedbackChanged = null;
      refreshOutbox();
      fill(m.dialog, title, h('p', { class:'modal__body' }, result.status === 'queued' ? '暂未送达，已排队，稍后自动重试' : result.message),
        result.id ? h('input', { class: 'input', readonly: true, value: result.id, 'aria-label': '跟踪编号' }) : null, status,
        h('div', { class:'modal__btns' }, result.id ? copy : null, done));
      done.focus();
    } catch (e) {
      status.textContent = /429|限流/.test(e.message) ? '请求限流（429），未排队，请稍后手动重试。' : e.message;
      if (/发件箱已满/.test(e.message)) $('feedback-queue').hidden = false;
      if (/预览|身份/.test(e.message)) {
        reviewRequired = true;
        previewId = '';
        resetPreview();
      }
      refreshOutbox();
      status.scrollIntoView({ block: 'nearest' });
    }
    finally {
      busy = false;
      trigger.removeAttribute('aria-busy');
      trigger.textContent = view ? (preview.hidden ? '查看将发送的内容' : '收起预览') : '发送';
      controls.forEach(el => { el.disabled = false; });
    }
  }
}
