// settings.js — settings window (docs/desktop-ui-design.md §6.2).
import { openModal, spinner, reportButton,
  h, fill, icon, brand, btn, call, on, reconcile, setDrawer, preserveFocus, isMac, setTheme,
  statusPill, budgetRows, accountRow, swapChip, swapDrawer, NoticeQueue, noticeSlot, renderNoticeSlot,
  UPDATING, updateVisible, progressLine, toggle, toggleBusy, segmented, confirmDialog, moreButton,
  actionIcon, actionBusyLabel, installGuards, createSession, closeMenu, finishBoot,
  lifecycleOf, isReadOnly, accountsLocked, lifecycleTexts, renderLifecycle, acctHint, createQuitFlow, quitDialog,
} from './ui.js';
import { createExclusiveCard } from './exclusive.js';

const TABS = [
  { id: 'accounts', icon: 'user', label: '账号' },
  { id: 'env', icon: 'layers', label: '环境' },
  { id: 'general', icon: 'settings', label: '通用' },
];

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

const session = createSession(render);
const notices = new NoticeQueue(render);
const exclusiveCard = createExclusiveCard({ op, onError: (text) => notices.error(text), redraw: render });

const $ = (id) => document.getElementById(id);
const tabsEl = $('tabs');
const titleEl = $('page-title');
const pillSlot = $('page-pill');
const actionsEl = $('page-actions');
const scroll = $('scroll');
const pages = { accounts: $('page-accounts'), env: $('page-env'), general: $('page-general') };
const slots = { accounts: noticeSlot(), env: noticeSlot(), general: noticeSlot() };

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
  const i = TABS.findIndex((t) => t.id === S.tab);
  const next = TABS[(i + (e.key === 'ArrowDown' ? 1 : TABS.length - 1)) % TABS.length];
  setTab(next.id);
  tabButtons[TABS.indexOf(next)].focus();
});

const verBtn = h('button', { type: 'button', class: 'btn btn--ghost rail__ver' });
verBtn.addEventListener('click', () => setTab('general', 'update'));
document.querySelector('.rail').append(verBtn);

function setTab(tab, section) {
  if (!pages[tab]) tab = 'accounts';
  const changed = tab !== S.tab;
  S.tab = tab;
  const i = TABS.findIndex((t) => t.id === tab);
  railPill.style.setProperty('--i', String(i));
  tabButtons.forEach((b, j) => {
    b.setAttribute('aria-selected', j === i ? 'true' : 'false');
    b.tabIndex = j === i ? 0 : -1;
  });
  for (const [id, el] of Object.entries(pages)) el.hidden = id !== tab;
  closeMenu();
  if (changed) {
    closeSwap(true);
    scroll.scrollTop = 0;
  }
  render();
  const target = { update: updateSection, maintenance: maintSection, privacy: privacySection }[section];
  if (target) {
    requestAnimationFrame(() => target.scrollIntoView({ block: 'start', behavior: changed ? 'auto' : 'smooth' }));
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

const noticeHandlers = {
  action(n) {
    if (n.onAction) return n.onAction();
    if (n.id === 'egress') return session.egressRead(true);
    if (n.action === 'request_swap') {
      setTab('accounts');
      return openSwap();
    }
    if (n.action) call(n.action).then((res) => session.take(res)).catch((e) => notices.error(e.message, e.until ? { until: e.until } : undefined));
  },
  dismiss(n) { if (n.id === 'egress') session.egressRead(); else notices.dismiss(n.id); },
  next() { notices.next(); },
};

// ---------- accounts page ----------

const swap = swapDrawer({ onSubmit: doSwap, onCancel: () => closeSwap() });
const cloudCard = h('div', { class: 'card', role: 'list', 'aria-label': '云端账号' });
const localCard = h('div', { class: 'card', role: 'list', 'aria-label': '本机账号' });
const cloudChipSlot = h('span');
const cloudSection = section('云端账号', cloudChipSlot, cloudCard);
const localSection = section('本机账号', null, localCard);
const lifePanel = h('div', { class: 'life-panel', hidden: true });
pages.accounts.append(slots.accounts, lifePanel, cloudSection, localSection);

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
  S.swapOpen = true;
  render();
  requestAnimationFrame(() => {
    setDrawer(swap.el, true);
    swap.input.focus({ preventScroll: true });
  });
}

function closeSwap(silent) {
  const was = S.swapOpen;
  S.swapOpen = false;
  swap.busy = false;
  setDrawer(swap.el, false);
  if (was && !silent) render();
}

async function doSwap(reason) {
  swap.busy = true;
  swap.render();
  const result = await op('swap', () => call('request_swap', { reason: reason.trim() }));
  swap.busy = false;
  if (result) {
    swap.input.value = '';
    closeSwap();
    notices.info(result.message || '已提交换号申请');
  } else {
    swap.render();
  }
}

async function switchTo(item) {
  const v = session.view;
  if (!v || S.busy || accountsLocked(v)) return;
  if (v.hasActiveLease) {
    const ok = await confirmDialog({ title: '归还并切换？', body: '将先归还当前账号，再切换到目标账号。', confirmLabel: '归还并切换' });
    if (!ok) return;
  }
  op('switch:' + item.id, () => call('switch_account', { source: item.source, id: item.targetId }));
}

async function removeLocal(item) {
  const ok = await confirmDialog({ title: '移除这个本机账号？', body: '移除后将删除该账号在本地保存的登录副本。', confirmLabel: '移除', danger: true });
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
      { label: '移除', icon: 'trash', danger: true, disabled: locked, onSelect: () => removeLocal(item) },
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
  preserveFocus(cloudChipSlot, () => fill(cloudChipSlot, ...(chip ? [chip] : [])));
  if (S.swapOpen && (!chip || accountsLocked(v))) closeSwap(true);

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
      btn({ label: '登录', variant: 'primary', size: 'sm', fkey: 'empty:login', onClick: openLogin })));
  } else if (exclusive) {
    cloudNodes.push(...exclusiveCard.render(v, S.busy));
  } else if (!cloud.length) {
    cloudNodes.push(h('div', { class: 'list-empty' }, snap.cloudListHint || '暂无可用账号'));
  } else {
    cloudNodes.push(...cloud.map((it) => settingsRow(it, v)));
  }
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
    fill(actionsEl);
    return;
  }
  fill(pillSlot, statusPill(v || { statusText: '连接中', pillTone: 'busy' }));
  const acts = (v && v.primaryActions) || [];
  const nodes = acts.map((a) => btn({
    label: a.label, icon: actionIcon(a), size: 'sm',
    variant: a.prominent ? 'primary' : 'secondary',
    disabled: a.disabled || !snap || isReadOnly(v) || (!!S.busy && S.busy !== a.id),
    busy: S.busy === a.id, busyLabel: actionBusyLabel(a), fkey: 'act:' + a.id,
    onClick: () => runAction(a),
  }));
  preserveFocus(actionsEl, () => fill(actionsEl, ...nodes));
}

async function runAction(a) {
  if (a.id === 'login') return openLogin();
  if (a.id === 'voluntary_return' && a.confirm) {
    const ok = await confirmDialog({ title: '确认归还？', body: '将上传最新凭据并恢复原登录。', confirmLabel: '确认归还' });
    if (!ok) return;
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

function renderEnv(snap, v) {
  const comps = (v && v.components) || [];
  fill(componentsCard, ...comps.map((c) => h('div', { class: 'row env-row' },
    h('span', { class: 'env-row__lead', 'aria-hidden': 'true' }, icon(COMPONENT_ICONS[c.id] || 'package', 'icon--15')),
    h('div', { class: 'env-row__text' }, h('div', { class: 'env-row__title' }, c.title)),
    h('div', { class: 'env-row__end' },
      c.version ? h('span', { class: 'env-row__ver', title: c.version }, c.version) : null,
      h('span', { class: 'env-state env-state--' + c.state },
        h('span', { class: 'env-state__dot', 'aria-hidden': 'true' }), c.stateText)))));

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
      h('div', { class: 'env-row__sub' }, x.detail)),
    h('div', { class: 'env-row__end' },
      moreButton(() => [
        ...(x.isPrimary ? [] : [{ label: '设为主目录', icon: 'star', disabled: locked || !x.canSetPrimary,
          onSelect: () => setPrimaryHome(x, paths) }]),
        ...(isMac() ? [{ label: dedicated.includes(x.path) ? '取消专用托管目录' : '标记为专用托管目录（启用旧版估算）', icon: 'folder',
          disabled: locked || !snap,
          onSelect: () => op('dedicated', () => call('update_preferences', {
            usageDedicatedHomes: dedicated.includes(x.path) ? dedicated.filter((p) => p !== x.path) : [...dedicated, x.path],
          })) }] : []),
        { label: '移除', icon: 'trash', danger: true, disabled: locked || !x.canRemove, onSelect: () => removeHome(x, paths) },
      ], { fkey: 'home:' + x.path }))));
  const add = h('div', { class: 'row' }, btn({
    label: '添加目录…', icon: 'plus', variant: 'ghost', cls: 'add-row', fkey: 'home:add',
    disabled: locked || !snap, busy: S.busy === 'home:add', busyLabel: '添加中…', onClick: () => addHome(paths),
  }));
  preserveFocus(homesCard, () => fill(homesCard, ...homeRows, add));

  const r = (v && v.restore) || { enabled: false, detail: '' };
  preserveFocus(restoreCard, () => fill(restoreCard, settingRow({
    title: '恢复原登录', desc: r.detail, descWarn: r.warn,
    end: btn({ label: '恢复…', variant: 'tonal', size: 'sm', fkey: 'restore', disabled: !r.enabled || !!S.busy || isReadOnly(v),
      busy: S.busy === 'restore', busyLabel: '恢复中…', onClick: doRestore }),
  })));
}

// Every change of the directories puts the original login back first. Where
// ChatGPT cannot ask about running tasks itself, that ends them unasked.
// ChatGPT may have been started since the last push, so look again first.
async function restartNote() {
  await session.refresh();
  return session.view?.restoreRestartsDesktop ? '会重启 ChatGPT，运行中的任务会中断。' : '';
}

async function confirmRestart(title, confirmLabel) {
  const note = await restartNote();
  return !note || confirmDialog({ title, body: '更改目录后会继续托管当前账号。' + note, confirmLabel });
}

async function setPrimaryHome(x, paths) {
  if (!await confirmRestart('更换主目录？', '更换')) return;
  op('homes', () => call('update_codex_homes', { homes: [x.path, ...paths.filter((p) => p !== x.path)] }));
}

async function removeHome(x, paths) {
  const ok = await confirmDialog({ title: '移除这个凭据目录？', body: '不再管理该目录，目录里的文件不会被删除。' + await restartNote(), confirmLabel: '移除', danger: true });
  if (ok) op('homes', () => call('update_codex_homes', { homes: paths.filter((p) => p !== x.path) }));
}

async function addHome(paths) {
  let res;
  try {
    res = await call('pick_codex_home');
  } catch (e) {
    notices.error(e.message);
    return;
  }
  if (!res || res.cancelled || !res.path || paths.includes(res.path)) return;
  if (!await confirmRestart('添加这个凭据目录？', '添加')) return;
  op('home:add', () => call('update_codex_homes', { homes: [...paths, res.path] }));
}

async function doRestore() {
  const ok = await confirmDialog({ title: '恢复原登录？', body: '将退出当前托管并恢复接管前的本机登录。' + await restartNote(), confirmLabel: '恢复' });
  if (ok) op('restore', () => call('restore_personal'));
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

const launchRow = toggleRow('开机自启', 'pref-launch', launchDesc, launchToggle);
const launchTitle = launchRow.querySelector('.setting-row__title');
const bgRow = toggleRow('登录 Mac 后在后台保持托管', 'pref-bg', bgDesc, bgToggle, bgApprove);
bgRow.hidden = true;

const versionRow = h('div', { class: 'row setting-row' });
const updateRowInner = h('div', { class: 'setting-row' });
const updateDrawer = h('div', { class: 'drawer row' }, h('div', { class: 'drawer__inner' }, updateRowInner));
updateDrawer.inert = true;
const exportRow = h('div', { class: 'row setting-row' });
const accountRowEl = h('div', { class: 'row setting-row' });
const updateSection = section('版本与更新', null, h('div', { class: 'card' }, versionRow, updateDrawer));
const crashToggle = toggle({ checked:false, labelledby:'pref-crash', fkey:'pref:crash', onChange: async (enabled, revert) => {
  toggleBusy(crashToggle, true);
  try { session.take(await call('update_preferences', { autoSendCrashReports:enabled })); }
  catch (e) { revert(); notices.error(e.message); }
  finally { toggleBusy(crashToggle, false); render(); }
} });
const usageStatus = h('div', { class: 'usage-status' });
const usageNote = h('div', { class: 'usage-note setting-row__desc is-warn', hidden: true },
  '检测到曾登录非托管账号，相关专用目录已自动降级为混用。');
const legacyDesc = h('div', { class: 'setting-row__desc' });
const legacyToggle = toggle({ checked: false, labelledby: 'pref-legacy', fkey: 'pref:legacy', onChange: async (enabled, revert) => {
  toggleBusy(legacyToggle, true);
  try { session.take(await call('update_preferences', { usageLegacyEstimation: enabled })); }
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
  fill(usageStatus, statusPill({ statusText, pillTone }), detail || null);
  usageNote.hidden = !usage?.autoDowngradedHomes?.length;
}

const feedbackRow = settingRow({ title:'反馈问题', desc:'把问题和诊断日志发送给管理员',
  end:btn({ label:'反馈…', variant:'tonal', size:'sm', onClick:() => feedbackDialog() }) });
const maintSection = section('维护', null, h('div', { class: 'card' }, feedbackRow, exportRow));

const privacySection = section('用量统计与隐私', null, h('div', { class: 'card usage-card' },
  settingRow({ title: '平台托管账号用量统计', end: usageStatus,
    desc: '使用平台托管账号期间默认自动统计本机 Codex 已观测的 Token 数量、模型与时间；仅在本机解析 Token 计数字段，绝不提取、存储或上传提示词、代码、文件路径及本机个人账号数据。推荐使用 Codex 0.179 及以上版本以获得精准统计。' }),
  toggleRow('旧版 Codex (< 0.179) 估算统计', 'pref-legacy', legacyDesc, legacyToggle),
  usageNote,
  settingRow({ title: '出口 IP 观测',
    desc: '服务器开启此功能后，只要软件在运行且已登录（包括托盘、后台运行和未开启托管时），约每 5 秒记录一次 ACCTS 服务器看到的本机公网 IP，并据此估算国家和城市，不使用定位。平台管理员可查看当前地址和变化记录，记录保留 180 天。使用代理或分流时，这个地址可能与其他应用或网站看到的不同。不记录其他网络活动。退出登录或完全退出软件即停止。' })));

pages.general.append(slots.general,
  section('外观', null, h('div', { class: 'card' }, settingRow({ title: '主题', id: 'pref-theme', end: themeSeg }))),
  section('偏好', null, h('div', { class: 'card' },
    launchRow,
    bgRow,
    toggleRow('自动发送崩溃报告', 'pref-crash', h('div', { class:'setting-row__desc' }, '发送崩溃栈、诊断和最近日志。后台未连接或设备未验证时以未验证身份发送，不含后台日志和诊断。'), crashToggle),
    toggleRow('授权到期前提醒', 'pref-expiry', expiryDesc, expiryToggle))),
  privacySection,
  updateSection,
  maintSection,
  section('账户', null, h('div', { class: 'card' }, accountRowEl)));

async function setAppearance(mode) {
  const prev = currentTheme();
  S.themePending = mode;
  setTheme(mode);
  try {
    session.take(await call('set_appearance', { mode }));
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
  if (S.bgBusy) { revert(); return; }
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
    session.takeBackground(await call('set_background_hosting', { enabled }));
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
  call('open_login_items_settings').catch((e) => notices.error(e.message));
}

async function setExpiry(enabled, revert) {
  if (S.expiryBusy) { revert(); return; }
  S.expiryBusy = true;
  render();
  try {
    session.take(await call('update_preferences', { notifyExpiry: enabled }));
  } catch (e) {
    revert();
    notices.error(e.message);
  } finally {
    S.expiryBusy = false;
    render();
  }
}

async function checkUpdate() {
  S.checking = true;
  render();
  try {
    const st = await call('check_update_now');
    if (st) session.update = st;
  } catch (e) {
    notices.error(e.message);
  } finally {
    S.checking = false;
    render();
  }
}

function applyUpdate() {
  call('apply_update_now').catch((e) => notices.error(e.message));
}

async function exportDiagnostics() {
  S.exportBusy = true;
  render();
  try {
    const res = await call('export_diagnostics_file');
    if (res && res.saved) {
      notices.info('已导出到 ' + res.path, {
        actionLabel: isMac() ? '在访达中显示' : '在资源管理器中显示',
        onAction: () => call('reveal_export').catch((e) => notices.error(e.message)),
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
  const ok = await confirmDialog({ title: '退出登录？', body: '退出后将恢复原登录并释放当前设备名额。' + await restartNote(), confirmLabel: '退出登录', danger: true });
  if (ok) op('logout', () => call('logout'));
}

function renderGeneral(snap, v) {
  const d = session.desktop || {};
  const ro = isReadOnly(v);
  if (!S.themePending) themeSeg.setValue(currentTheme());

  // macOS: menu bar icon at login + background hosting; Windows: start at login only.
  const mac = isMac();
  launchTitle.textContent = mac ? '登录时显示菜单栏图标' : '开机自启';
  // A switch with a write in flight is aria-disabled (toggleBusy), not disabled, so
  // it keeps keyboard focus; `disabled` only means it cannot be changed at all.
  if (!S.launchBusy) {
    launchToggle.setAttribute('aria-checked', d.launchAtLogin ? 'true' : 'false');
  }
  launchToggle.disabled = d.launchAtLoginSupported === false;
  toggleBusy(launchToggle, S.launchBusy);
  launchDesc.hidden = d.launchAtLoginSupported !== false;
  launchDesc.textContent = mac ? '移动到「应用程序」文件夹后可用' : '当前安装方式不支持';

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
    const bgSub = (sysWarn && bg.statusText) || bgDisabledReason || bg.statusText || '';
    bgDesc.textContent = bgSub;
    bgDesc.hidden = !bgSub;
    bgDesc.classList.toggle('is-warn', sysWarn || ro || blockOn);
    bgApprove.hidden = !bg.needsApprovalAction;
    bgApprove.disabled = ro; // the bridge rejects open_login_items_settings while read-only
  }

  if (!S.expiryBusy) {
    expiryToggle.setAttribute('aria-checked', snap && snap.config && snap.config.notifyExpiry ? 'true' : 'false');
  }
  if (!crashToggle.hasAttribute('aria-disabled')) crashToggle.setAttribute('aria-checked', String(!!snap?.config?.autoSendCrashReports));
  crashToggle.disabled = !snap || ro;
  expiryToggle.disabled = !snap || ro;
  toggleBusy(expiryToggle, S.expiryBusy);
  expiryDesc.textContent = (v && v.expiryReminder) || '';

  renderUsage(snap?.usage);
  if (!legacyToggle.hasAttribute('aria-disabled')) {
    legacyToggle.setAttribute('aria-checked', String(mac && !!snap?.config?.usageLegacyEstimation));
  }
  legacyToggle.disabled = !mac || !snap || ro;
  legacyDesc.textContent = mac
    ? '仅对缺少账号身份字段的旧版日志进行本机估算。估算结果单独展示，目录曾混用个人账号时会自动停用。'
    : 'Windows 暂不支持旧版估算。请升级至 Codex 0.179 或更高版本以统计托管账号用量。';

  // 版本与更新
  const u = session.update || (d.update || {});
  const checking = S.checking || !!u.checking;
  const desc = [h('span', { class: 'mono num' }, u.currentLabel || '')];
  if (u.phase === 'latest' && u.manual) {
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
      disabled: updating || ro, onClick: checkUpdate,
    }))));

  const show = updateVisible(u);
  if (show) {
    const failed = u.phase === 'failed';
    let sub = u.canSelfUpdate ? u.sizeText : (u.blockReason || u.sizeText);
    if (updating) sub = u.stageText || '准备中…';
    if (failed) sub = u.error || '更新失败';
    let end = null;
    if (failed) end = btn({ label: '重试', variant: 'primary', size: 'sm', fkey: 'upd:retry', disabled: ro, onClick: applyUpdate });
    else if (!updating && u.canSelfUpdate) end = btn({ label: '立即更新', variant: 'primary', size: 'sm', fkey: 'upd:apply', disabled: ro, onClick: applyUpdate });
    else if (!updating && u.downloadUrl) {
      end = btn({ label: '下载安装包', variant: 'secondary', size: 'sm', fkey: 'upd:download',
        onClick: () => call('open_external', { url: u.downloadUrl }).catch((e) => notices.error(e.message)) });
    }
    preserveFocus(updateRowInner, () => fill(updateRowInner,
      h('div', { class: 'setting-row__text' },
        h('div', { class: 'setting-row__title is-strong' }, u.title || '新版本'),
        sub ? h('div', { class: 'setting-row__desc' + (failed ? ' is-warn' : '') }, h('span', { class: 'num' }, sub)) : null),
      failed ? reportButton(sub || u.title || '更新失败', 'update') : null,
      end ? h('div', { class: 'setting-row__end' }, end) : null,
      updating ? progressLine(u) : null));
  }
  if (updateDrawer.classList.contains('is-open') !== show) setDrawer(updateDrawer, show);

  preserveFocus(exportRow, () => fill(exportRow,
    h('div', { class: 'setting-row__text' },
      h('div', { class: 'setting-row__title' }, '导出诊断'),
      h('div', { class: 'setting-row__desc' }, '生成脱敏日志，便于排查问题')),
    h('div', { class: 'setting-row__end' }, btn({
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

function renderFeedbackIdentity() {
  const hint = $('feedback-identity');
  if (!hint) return;
  hint.hidden = !!session.snap?.enrolled && session.desktop?.background?.connected !== false &&
    !['revoked', 'login_required', 'cert_expired'].includes(session.snap?.connectionState);
}

function render() {
  renderFeedbackIdentity();
  const snap = session.snap;
  const v = session.view;
  renderRail(v);
  renderHeader(snap, v);
  // The accounts page shows lifecycle cards, so its notice slot skips their texts;
  // the other pages keep them as notices (contract §1).
  const lc = lifecycleOf(v);
  const ro = isReadOnly(v);
  const list = notices.items(v, session.coreError, { exclude: S.tab === 'accounts' ? lifecycleTexts(lc) : null, readOnly: ro, egress: session.egressNotice });
  for (const [id, slot] of Object.entries(slots)) {
    renderNoticeSlot(slot, id === S.tab ? list : [], notices.page, noticeHandlers);
  }
  if (S.tab === 'accounts') renderAccounts(snap, v);
  else exclusiveCard.hide();
  if (S.tab === 'env') renderEnv(snap, v);
  if (S.tab === 'general') renderGeneral(snap, v);
  swap.render();
  if (quitModal) quitModal.render();
}

// ---------- quit (contract §4: the settings window confirms in a modal) ----------

const quit = createQuitFlow(onQuitChange);
let quitModal = null;

function onQuitChange(reason) {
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
  if (p.window === 'settings') quit.start();
};

// ---------- lifecycle ----------

installGuards({
  onEscape() {
    if (exclusiveCard.escape()) return;
    if (S.swapOpen) return closeSwap();
    call('close_window', { window: 'settings' }).catch(() => {});
  },
  onCloseShortcut() { call('close_window', { window: 'settings' }).catch(() => {}); },
});

document.addEventListener('keydown', (e) => {
  if (!(e.metaKey || e.ctrlKey) || e.altKey || e.shiftKey) return;
  const i = ['1', '2', '3'].indexOf(e.key);
  if (i >= 0) {
    e.preventDefault();
    setTab(TABS[i].id);
  }
});

on('ui:navigate', (p) => {
  if (p && p.window === 'settings') {
    setTab(p.tab || S.tab, p.section);
    if (p.section === 'feedback') feedbackDialog(p.prefill || {});
  }
});
// The collector publishes independently of daemon push events.
let settingsVisible = true;
setInterval(() => {
  if (settingsVisible && !document.hidden && S.tab === 'general') session.refresh();
}, 15000);
on('ui:shown', () => {
  settingsVisible = true;
  session.refresh();
  session.refreshDesktop();
});
on('ui:hidden', () => {
  settingsVisible = false;
  closeMenu();
  exclusiveCard.reset();
  closeSwap(true);
  notices.clearTransient();
});

(async () => {
  const q = new URLSearchParams(location.search);
  await session.refreshDesktop();
  if (isMac() && session.desktop && !session.desktop.background) {
    call('get_background_state').then((bg) => session.takeBackground(bg)).catch(() => {});
  }
  await session.refresh();
  setTab(q.get('tab') || 'accounts', q.get('section') || undefined);
  call('ui_ready', { window: 'settings', width: window.innerWidth, height: window.innerHeight }).catch(() => {});
  finishBoot();
})();

async function feedbackDialog(prefill = {}) {
  const crash = prefill.kind === 'crash';
  let pending = [];
  if (crash) {
    try { pending = await call('get_pending_crashes'); }
    catch (e) { notices.error(e.message); return; }
    if (!pending.length) { notices.info('没有待发送的崩溃记录'); return; }
  }
  let busy = false;
  const m = openModal({ role:'dialog', labelledby:'feedback-title', onCancel:() => { if (!busy) m.close(); } });
  m.dialog.classList.add('feedback');
  const category = h('select', { class:'input', 'aria-label':'问题类型' });
  const names = crash ? { crash:'崩溃' } : { connect:'无法连接', switch:'切换账号', login:'登录绑定', update:'更新', other:'其他' };
  for (const [value, label] of Object.entries(names)) category.append(h('option', { value }, label));
  category.value = crash ? 'crash' : prefill.category || 'other';
  const desc = h('textarea', { class:'input', maxlength:4000, placeholder:'发生了什么？你当时在做什么？', 'aria-label':'问题描述' });
  const contact = h('input', { class:'input', maxlength:200, placeholder:'联系方式（可选）', 'aria-label':'联系方式' });
  const logs = h('input', { type:'checkbox', checked:true });
  const checks = pending.map(c => h('input', { type:'checkbox', checked:!prefill.crashIds?.length || prefill.crashIds.includes(c.id), value:c.id }));
  const preview = h('textarea', { class:'input feedback-preview', readonly:true, hidden:true, 'aria-label':'将发送的内容' });
  const status = h('div', { role:'status', class:'modal__body' });
  const title = h('h2', { class:'modal__title', id:'feedback-title' }, '反馈问题');
  const cancel = btn({ label:'取消', variant:'secondary', onClick:() => m.cancel() });
  const show = btn({ label:'查看将发送的内容', variant:'ghost', size:'sm', onClick:() => submit(true) });
  const send = btn({ label:'发送', variant:'primary', onClick:() => submit(false) });
  let previewId = '';
  function resetPreview() { preview.hidden = true; show.textContent = '查看将发送的内容'; }
  m.dialog.addEventListener('input', () => { previewId = ''; resetPreview(); });
  fill(m.dialog, title, category,
    prefill.title ? h('div', { class:'modal__body' }, prefill.title) : null,
    pending.map((c,i) => h('label', null, checks[i], c.process === 'desktop' ? '桌面端 ' : '后台服务 ', new Date(c.at).toLocaleString())),
    h('label', null, crash ? '问题描述（可选）' : '问题描述（必填）', desc), contact,
    h('div', { class:'feedback-options' }, h('label', null, logs, '附带诊断信息和最近日志'), show),
    h('div', { id:'feedback-identity', class:'setting-row__desc' }, '当前无法验证设备。反馈将以未验证身份发送，不含后台日志和诊断。'),
    preview, h('div', { class:'setting-row__desc' }, '不会包含登录凭据或令牌，本机个人账号邮箱会被隐去。'),
    status, h('div', { class:'modal__btns' }, cancel, send));
  renderFeedbackIdentity();
  desc.focus();
  async function submit(view) {
    if (busy) return;
    if (view && !preview.hidden) { resetPreview(); return; }
    const crashIds = checks.filter(c => c.checked).map(c => c.value);
    if (crash && !crashIds.length) { status.textContent = '请选择崩溃记录'; return; }
    if (!view && !crash && !desc.value.trim()) { status.textContent = '请填写问题描述'; desc.focus(); return; }
    const params = { previewId:view ? '' : previewId, kind:prefill.kind || 'manual', title:prefill.title || '', category:category.value,
      description:desc.value.trim(), contact:contact.value.trim(), includeLogs:logs.checked, crashIds };
    const trigger = view ? show : send;
    const controls = [category, desc, contact, logs, ...checks, cancel, view ? send : show];
    busy = true;
    status.textContent = '';
    controls.forEach(el => { el.disabled = true; });
    trigger.setAttribute('aria-busy', 'true');
    fill(trigger, spinner(), view ? '生成中…' : '发送中…');
    try {
      const result = await call(view ? 'preview_report' : 'submit_report', params);
      if (view) {
        previewId = result.clientReportId;
        preview.value = JSON.stringify(result, null, 2);
        preview.hidden = false;
        preview.focus();
        return;
      }
      const done = btn({ label:'完成', variant:'primary', onClick:() => m.close() });
      const copy = btn({ label:'复制编号', variant:'secondary', onClick:async () => {
        try { await navigator.clipboard.writeText(result.id); copy.textContent = '已复制'; }
        catch { status.textContent = '请手动复制编号 ' + result.id; }
      } });
      fill(m.dialog, title, h('p', { class:'modal__body' }, result.message), status,
        h('div', { class:'modal__btns' }, result.id ? copy : null, done));
      done.focus();
    } catch (e) { status.textContent = e.message; }
    finally {
      busy = false;
      trigger.removeAttribute('aria-busy');
      trigger.textContent = view ? (preview.hidden ? '查看将发送的内容' : '收起预览') : '发送';
      controls.forEach(el => { el.disabled = false; });
    }
  }
}
