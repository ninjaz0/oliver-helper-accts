import { api, createLatestRequest, consumeSessionChangeNotice, createServerClock, createStatePoller, setUnauthorizedHandler, watchSessionChanges } from '../api.js';
import { createModalController } from '../modal.js';
import { accountFreshness, probeFreshness, snapshotFreshness } from '../freshness.js';
import { createCliEnrollHelper, formatDeviceLabel } from '../devices.js';
import { buildActionConfirm, grantCounts, interpretDeliveryOutcome, validateGrantDraft } from '../grants.js';
import { createBudgetAdmin } from './budgets.js';
import { migrationWarnings, preserveHiddenSettings, validateTenant, initialUserKind, tenantFields, tenantModePayload, userModeLabel } from './tenants.js';
import { createExclusiveAdmin, exclusiveStatusLabel } from './exclusive.js';
import {
  cancelOutcome, deviceFlowText, importOutcome, importSummary, keepEntries, newBatchId, pkceFailure,
  startCountdown, usageBatchOutcome,
} from './flows.js';
import {
  esc,
  fmtDateTime,
  fmtRelative,
  deviceStatusText,
  fmtRemaining,
  fmtDate,
  fmtPoolExpiry,
  endOfLocalDayISO,
  shortID,
  dispatchModeMeta,
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  eventKindLabel,
  fmtOwner,
  renderQuotaMini,
  safeOAuthURL,
  copyText,
  createToaster,
  setBusy,
  healthMeta,
  probeLevelLabel,
  swapStatusMeta,
  swapSourceLabel,
  USAGE_TZ,
  usageRange,
  usageTotals,
  usageStateMeta,
  fmtTokens,
  fmtExactInt,
  fmtDurationCompact,
  toISOTime,
  renderUsageTrendChart,
  renderQuotaHistorySVG,
  fmtPlan,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const toast = createToaster($('#toast-region'));

const clock = createServerClock();
const login = createLatestRequest();
const historyRequests = createLatestRequest();
const detailRequests = createLatestRequest();
const drafts = new Map();
let renderedTab, lastSync, grantTimer, workspaceGeneration = 0;
function draft(key, initial = {}) {
  if (!drafts.has(key)) drafts.set(key, initial);
  return drafts.get(key);
}

const state = {
  snap: null,
  tab: 'overview',
  accountScope: 'all',
  accountFilter: 'all',
  accountSearch: '',
  accountSort: '',
  auditSubTab: 'token',
  auditSearch: '',
  deviceFlowController: null,
  deviceFlowTimer: null,
  activeDeviceFlowId: null,
  usage: newUsageState(),
};

// Usage tab state. Data is loaded on demand only (never via /api/state polling).
function newUsageState() {
  return {
    range: '7d',
    tenantId: '',
    accountId: '',
    // Drill-down filters set from the breakdown table (deviceId may be '_conflict').
    deviceId: '',
    deviceLabel: '',
    model: '',
    modelLabel: '',
    quotaAccountId: '',
    includeEstimated: false,
    by: 'tenant',
    window: null,
    controller: null,
    breakdownController: null,
    quotaController: null,
  };
}

function abortUsage() {
  const u = state.usage;
  u.controller?.abort();
  u.breakdownController?.abort();
  u.quotaController?.abort();
  u.controller = null;
  u.breakdownController = null;
  u.quotaController = null;
}

const modal = $('#modal');
const modalTitle = $('#modal-title');
const modalBody = $('#modal-body');
const modalFoot = $('#modal-foot');

let modalLocked = false, closeResult;
function setModalLocked(locked) {
  modalLocked = locked;
  $('#modal-close').hidden = locked;
}

// Older multi-step forms keep their own lock until their next step is ready.
for (const event of ['cancel', 'keydown', 'click']) {
  modal.addEventListener(event, e => {
    if (!modalLocked || (event === 'keydown' && e.key !== 'Escape') ||
        (event === 'click' && e.target !== modal && !e.target.closest('#modal-close'))) return;
    e.preventDefault();
    e.stopImmediatePropagation();
  }, true);
}
const dialogs = createModalController({
  dialog: modal, title: modalTitle, body: modalBody, foot: modalFoot, close: $('#modal-close'),
}, { fallbackFocus: () => $('#page-title') });

function openModal(title, bodyHTML, footHTML = '', { locked = false, onClose } = {}) {
  if (dialogs.pending) return;
  const trigger = modal.open ? undefined : document.activeElement;
  const key = controlKey(trigger);
  modal.classList.remove('error-detail');
  setModalLocked(locked);
  return dialogs.open({ title, bodyHTML, footHTML,
    trigger: trigger && (() => trigger.isConnected ? trigger : findControl(key)),
    onClose() {
      modalBody.inert = false;
      stopDeviceFlowPoll();
      closeResult = onClose?.();
    },
  });
}

function closeModal() {
  if (!modalLocked && dialogs.close()) return closeResult;
}

async function saveModal(write, message) {
  const result = await dialogs.runPending(write);
  if (result?.ok) {
    toast(typeof message === 'function' ? message(result.result) : message, 'success');
    await refreshState();
  }
  return result;
}

// Closing the dialog only asks. Report what the server decided, because a
// login that has reached the saving stage still completes.
async function cancelDeviceFlow(flowId) {
  if (!flowId) return;
  try {
    const outcome = cancelOutcome(await api.cancelDeviceLogin(flowId));
    if (!state.snap || outcome.ended) return;
    toast(outcome.message, outcome.cancelled ? '' : 'error');
    if (!outcome.cancelled) await refreshState(true);
  } catch (err) {
    // 404: the server no longer knows this flow, so only the list can tell.
    if (err.status === 404) await refreshState(true);
    else if (err.status !== 401 && state.snap) toast('未能确认是否已取消授权，请稍后刷新列表核对', 'error');
  }
}

function stopDeviceFlowPoll(cancel = true) {
  const flowId = state.activeDeviceFlowId;
  state.activeDeviceFlowId = null;
  clearTimeout(state.deviceFlowTimer);
  state.deviceFlowTimer = null;
  state.deviceFlowController?.abort();
  state.deviceFlowController = null;
  if (cancel && flowId) cancelDeviceFlow(flowId);
}

// --- Boot & Auth ---

function showView(name) {
  $('#view-boot').hidden = name !== 'boot';
  $('#view-login').hidden = name !== 'login';
  $('#view-app').hidden = name !== 'app';
}

// The console is for platform sessions only; ordinary users belong on the portal.
function leaveForPortal() {
  poller.stop();
  window.location.replace('/');
}

function syncStatus(status) {
  const { banner, badge } = snapshotFreshness({ ...status, lastSyncedAt: status.lastSyncedAt || lastSync });
  $('#sync-banner').hidden = !banner;
  $('#sync-banner').textContent = banner;
  lastSync = status.lastSyncedAt || lastSync;
  $('#page-meta').hidden = false;
  $('#page-meta').textContent = badge + (lastSync ? ' · ' + new Date(lastSync).toLocaleTimeString() : '');
}

const poller = createStatePoller({
  clock, onStatusChange: syncStatus,
  canPoll: () => !document.hidden && !modal.open,
  onSnapshot(snap) {
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    if (state.snap?.role !== snap.role || state.snap?.tenantId !== snap.tenantId || state.snap?.selfTenantId !== snap.selfTenantId) {
      // Another tab changed the shared session. Discard stale forms and filters.
      resetWorkspace();
      showView('app');
    }
    for (const key of drafts.keys()) {
      if (key.startsWith('verify:')) drafts.delete(key);
    }
    state.snap = snap;
    if (!$('#workspace [data-composing]')) renderAll();
  },
  onError: (err) => toast(err.message || '刷新失败', 'error'),
});
const refreshState = poller.refresh;
const exclusive = createExclusiveAdmin({
  workspace: $('#workspace'), snapshot: () => state.snap, openModal, closeModal, setModalLocked,
  toast, refreshState, openConfirmDialog, pollDeviceFlow, cancelDeviceFlow, stopDeviceFlowPoll, clock,
  redraw() {
    if ($('#exclusive-slot')) renderExclusiveList(state.snap);
  },
  showList() {
    state.tab = 'exclusive';
    state.accountFilter = 'all';
    state.accountSearch = '';
    if ($('#acc-search')) $('#acc-search').value = '';
    renderAll();
  },
  focusCard(id) {
    const action = document.querySelector(`[data-exclusive][data-id="${CSS.escape(id)}"]`);
    action?.scrollIntoView({ block: 'center' });
    action?.focus({ preventScroll: true });
  },
});
const budgets = createBudgetAdmin({
  workspace: $('#workspace'), openModal, closeModal, setModalLocked, preserveView, dialogs, toast, refreshState, openConfirmDialog, clock,
  openAudit() {
    drafts.delete('history:audit');
    state.auditSearch = 'budget';
    state.auditSubTab = 'audit';
    state.tab = 'audit';
    renderAll();
  },
});

function resetWorkspace() {
  workspaceGeneration++;
  pendingRows.clear();
  clearTimeout(grantTimer);
  closeEnroll();
  login.abort();
  historyRequests.abort();
  detailRequests.abort();
  drafts.clear();
  renderedTab = lastSync = null;
  $('#sync-banner').hidden = true;
  $('#sync-banner').textContent = '';
  exclusive.reset();
  budgets.reset();
  setModalLocked(false);
  dialogs.forceClose();
  abortUsage();
  state.usage = newUsageState();
  state.snap = null;
  state.tab = 'overview';
  state.accountFilter = 'all';
  state.accountScope = 'all';
  state.accountSearch = '';
  state.accountSort = '';
  state.auditSubTab = 'token';
  state.auditSearch = '';
  $('#workspace').replaceChildren();
  setNav(false);
  $('#sidebar-role').textContent = '';
  $('#page-meta').textContent = '';
  $('#page-meta').hidden = true;
}

function resetSensitiveFields() {
  for (const [field, button] of [['key', 'key'], ['pass', 'pass']]) {
    const input = $('#login-' + field);
    input.type = 'password';
    input.value = '';
    $('#btn-toggle-' + button).setAttribute('aria-pressed', 'false');
  }
}

function loginBusy(busy) {
  for (const el of document.querySelectorAll('#login-form button, #login-form input')) el.disabled = busy;
  setBusy($('#login-submit'), busy, '正在验证…');
}

let loginMode = 'key';

function setLoginMode(mode) {
  resetSensitiveFields();
  loginMode = mode === 'account' ? 'account' : 'key';
  for (const btn of document.querySelectorAll('#login-mode [data-login-mode]')) {
    const active = btn.dataset.loginMode === loginMode;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }
  for (const el of document.querySelectorAll('#login-form [data-login-show]')) {
    el.hidden = el.dataset.loginShow !== loginMode;
  }
  $('#login-error').hidden = true;
}

function focusLogin() {
  (loginMode === 'key' ? $('#login-key') : ($('#login-user').value ? $('#login-pass') : $('#login-user'))).focus();
}

$('#login-mode').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-login-mode]');
  if (!btn || btn.dataset.loginMode === loginMode) return;
  setLoginMode(btn.dataset.loginMode);
  focusLogin();
});

function returnToLogin() {
  poller.stop();
  resetWorkspace();
  $('#toast-region').replaceChildren();
  $('#login-error').hidden = true;
  loginBusy(false);
  resetSensitiveFields();
  showView('login');
  focusLogin();
}

watchSessionChanges(returnToLogin);
setUnauthorizedHandler(() => {
  if (!$('#view-login').hidden) return;
  const expired = Boolean(state.snap);
  returnToLogin();
  if (expired) toast('会话已过期，请重新登录', 'error');
});

async function boot() {
  showView('boot');
  $('#boot-error').hidden = true;
  try {
    const sent = performance.now();
    const bootTask = login.next('boot');
    const snap = await api.state(bootTask);
    if (!login.isCurrent(bootTask)) return;
    clock.record(snap.serverTime, sent, performance.now());
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    state.snap = snap;
    enterApp();
  } catch (err) {
    if (err.status === 401) return;
    $('#boot-error-msg').textContent = err.message || '无法连接到控制面服务';
    $('#boot-error').hidden = false;
  }
}

$('#btn-boot-retry').addEventListener('click', boot);

for (const [btnId, inputId] of [['#btn-toggle-key', '#login-key'], ['#btn-toggle-pass', '#login-pass']]) {
  $(btnId).addEventListener('click', () => {
    const inp = $(inputId);
    inp.type = inp.type === 'password' ? 'text' : 'password';
    $(btnId).setAttribute('aria-pressed', String(inp.type === 'text'));
  });
}

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errEl = $('#login-error');
  const submitBtn = $('#login-submit');
  if (submitBtn.disabled) return;
  const key = $('#login-key').value.trim();
  const username = $('#login-user').value.trim();
  const password = $('#login-pass').value;
  errEl.hidden = true;
  if (loginMode === 'key' ? !key : (!username || !password)) {
    errEl.textContent = loginMode === 'key' ? '请输入管理密钥' : '请输入账号和密码';
    errEl.hidden = false;
    return;
  }
  const attempt = login.next(loginMode);
  loginBusy(true);
  try {
    const res = loginMode === 'key' ? await api.login(key, attempt) : await api.loginCredentials(username, password, attempt);
    if (!login.isCurrent(attempt)) return;
    resetSensitiveFields();
    if (res?.role !== 'platform') {
      // A regular user signed in here: their session belongs to the portal.
      leaveForPortal();
      return;
    }
    const sent = performance.now();
    const snap = await api.state(attempt);
    if (!login.isCurrent(attempt)) return;
    clock.record(snap.serverTime, sent, performance.now());
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    state.snap = snap;
    enterApp();
  } catch (err) {
    if (!login.isCurrent(attempt)) return;
    errEl.textContent = err.message || '登录失败';
    errEl.hidden = false;
  } finally {
    if (login.isCurrent(attempt)) loginBusy(false);
  }
});

$('#btn-logout').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  poller.stop();
  try {
    await api.logout();
    returnToLogin();
    toast('已退出登录');
  } catch {
    toast('服务端登出请求失败，会话可能仍有效，请重试', 'error');
    if (state.snap) poller.start();
  } finally {
    btn.disabled = false;
  }
});

function enterApp() {
  $('#toast-region').replaceChildren();
  showView('app');
  syncStatus({ lastSyncedAt: Date.now() });
  renderAll();
  poller.start();
}

$('#btn-refresh').addEventListener('click', async () => {
  const btn = $('#btn-refresh');
  setBusy(btn, true);
  if (state.tab === 'usage') loadUsage({ quota: true });
  await refreshState(false);
  setBusy(btn, false);
});

// Exclusive account events are stored under stable IDs; older events are
// already stored in Chinese. Unknown values are shown as stored.
const AUDIT_ACTIONS = {
  'exclusive.add': '添加独享账号', 'exclusive.login': '独享账号授权', 'exclusive.refresh': '独享账号续签',
  'exclusive.assign': '分配独享账号', 'exclusive.discard': '删除独享账号', 'exclusive.deliver': '下发独享账号',
  'exclusive.current_set': '设置当前账号', 'exclusive.auto_switch_set': '设置自动换号', 'exclusive.auto_switch': '自动换号',
  'exclusive.password_view': '查看独享账号密码', '创建租户': '创建用户', '更新租户': '更新用户',
};
const auditAction = (action) => AUDIT_ACTIONS[action] || action;
function auditActor(actor) {
  const who = (id) => state.snap?.tenants?.find((t) => t.id === id)?.name || shortID(id, 10);
  if (actor === 'platform_key') return '平台密钥 · platform_key';
  if (actor?.startsWith('admin:')) return '管理员 ' + who(actor.slice(6)) + ' · ' + actor;
  if (actor === 'platform') return '平台管理员（历史记录）';
  if (actor === 'scheduler' || actor?.startsWith('system:')) return '系统任务';
  if (actor?.startsWith('platform:')) return '管理员 ' + who(actor.slice(9));
  if (actor?.startsWith('tenant:')) return '用户 ' + who(actor.slice(7));
  if (actor?.startsWith('device:')) return '设备 ' + shortID(actor.slice(7), 10);
  return actor;
}

// The log stores stable IDs. Translate the words this page shows for them.
export function auditQuery(text, tenants = []) {
  const q = text.replace(/^(管理员|用户)\s+(?=\S)/, '');
  const action = Object.entries(AUDIT_ACTIONS).find(([, name]) => name === text)?.[0];
  const actor = { '管理员': 'admin:', '平台密钥': 'platform_key', '平台管理员（历史记录）': 'platform', '平台管理员': 'platform',
    '系统任务': 'scheduler', '系统': 'scheduler', '用户': 'tenant:', '设备': 'device:' };
  return action || (Object.hasOwn(actor, text) ? actor[text] : tenants.find(t => t.name === q)?.id || text);
}

// Off screen on narrow layouts, the closed navigation must not take focus.
const narrowNav = window.matchMedia('(max-width: 820px)');
function setNav(open) {
  const btn = $('#btn-mobile-menu');
  $('#sidebar').classList.toggle('is-open', open);
  $('#sidebar').inert = narrowNav.matches && !open;
  $('.main').inert = open;
  $('#nav-shade').hidden = !open;
  btn.setAttribute('aria-expanded', String(open));
  btn.setAttribute('aria-label', open ? '关闭导航' : '打开导航');
}
setNav(false);
narrowNav.addEventListener('change', () => setNav(false));
$('#btn-mobile-menu').addEventListener('click', () => {
  const open = !$('#sidebar').classList.contains('is-open');
  setNav(open);
  if (open) $('#sidebar-nav [data-tab]')?.focus();
});
function dismissNav() {
  setNav(false);
  $('#btn-mobile-menu').focus();
}
$('#nav-shade').onclick = $('#nav-close').onclick = dismissNav;
document.addEventListener('keydown', e => {
  if (modal.open || e.defaultPrevented || !$('#sidebar').classList.contains('is-open')) return;
  if (e.key === 'Escape') { e.preventDefault(); dismissNav(); }
  if (e.key !== 'Tab') return;
  const items = [...$('#sidebar').querySelectorAll('button, a')].filter(el => !el.disabled && el.getClientRects().length);
  if (document.activeElement === items.at(e.shiftKey ? 0 : -1)) {
    e.preventDefault();
    items.at(e.shiftKey ? -1 : 0)?.focus();
  }
});

$('#sidebar-nav').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-tab]');
  if (!btn) return;
  state.tab = btn.dataset.tab;
  if (state.tab === 'accounts' && renderedTab !== 'accounts') state.accountScope = 'all';
  const sameTab = state.tab === renderedTab;
  setNav(false);
  renderAll();
  if (sameTab && narrowNav.matches) $('#btn-mobile-menu').focus();
});

$('#btn-primary-cta').addEventListener('click', () => {
  const isPlatform = state.snap && state.snap.role === 'platform';
  if (state.tab === 'tenants' && isPlatform) {
    openTenantModal();
  } else if (state.tab === 'pools' && isPlatform) {
    openPoolModal();
  } else if (state.tab === 'budgets' && isPlatform) {
    budgets.edit(state.snap);
  } else if (state.tab === 'grants') {
    openGrantModal();
  } else if (isPlatform) {
    chooseAccountPurpose();
  } else {
    openGrantModal();
  }
});

// --- Render Coordinator ---

const focusTargets = 'button, input, select, textarea, a, summary, [tabindex]';
function controlKey(el) {
  if (!el) return '';
  if (el.id) return '#' + el.id;
  const data = Object.entries(el.dataset).filter(([k]) => !['origText', 'composing'].includes(k));
  return data.length ? JSON.stringify(data) : '';
}
function findControl(key) {
  return key && [...$('#workspace').querySelectorAll(focusTargets)].find(el => controlKey(el) === key);
}

// Redrawing replaces a row's buttons. Track the operation by its control key
// so that the new button stays busy and cannot send a second request.
const pendingRows = new Map();
export function markPendingRows() {
  for (const [key, pending] of pendingRows) {
    const btn = findControl(key);
    if (btn && !btn.disabled) {
      pending.button = btn;
      setBusy(btn, true, pending.label);
    }
  }
}
export async function runRow(btn, label, name, operation, { refreshOnError = false } = {}) {
  const key = controlKey(btn);
  if (pendingRows.has(key)) return;
  const generation = workspaceGeneration;
  const pending = { button: btn, label };
  pendingRows.set(key, pending);
  setBusy(btn, true, label);
  let refresh = true;
  try {
    const { message, tone = 'success' } = await operation();
    if (generation !== workspaceGeneration) return;
    toast(`${name}：${message}`, tone);
  } catch (err) {
    if (generation !== workspaceGeneration || err.status === 401) return;
    toast(`${name}：${err.message}`, 'error');
    refresh = refreshOnError;
  } finally {
    if (generation === workspaceGeneration) {
      pendingRows.delete(key);
      setBusy(btn, false);
      if (pending.button !== btn) setBusy(pending.button, false);
    }
  }
  if (refresh) await refreshState(true);
}

export function preserveView(draw) {
  const ws = $('#workspace');
  const tab = state.tab;
  const active = document.activeElement;
  const focused = ws.contains(active);
  const key = focused && controlKey(active);
  const selection = focused && active.selectionStart != null &&
    [active.selectionStart, active.selectionEnd, active.selectionDirection];
  const tables = () => [...ws.querySelectorAll('.table-wrap, .table-scroll')];
  const positions = tables().map(el => [el.scrollLeft, el.scrollTop]);
  const anchor = modal.open || focused || !window.scrollY ? null : [...ws.querySelectorAll('tbody tr')].find(row => row.getBoundingClientRect().bottom > 100);
  const anchorKey = anchor && controlKey(anchor.querySelector('[data-id], button, select') || anchor);
  const anchorTop = anchor?.getBoundingClientRect().top;
  const y = window.scrollY;
  const offset = focused && active.getBoundingClientRect().top;
  draw();
  if (tab !== state.tab) return;
  tables().forEach((el, i) => {
    el.tabIndex = 0;
    if (positions[i]) [el.scrollLeft, el.scrollTop] = positions[i];
  });
  if (modal.open) return;
  if (!focused && anchorKey && !anchor.isConnected) {
    const replacement = findControl(anchorKey)?.closest('tr');
    if (replacement) window.scrollTo(0, y + replacement.getBoundingClientRect().top - anchorTop);
  }
  if (!focused || active.isConnected || document.activeElement !== document.body) return;
  const target = findControl(key);
  if (!target || target.disabled) {
    $('#page-title').focus({ preventScroll: true });
    return;
  }
  target.focus({ preventScroll: true });
  if (selection) target.setSelectionRange(...selection);
  window.scrollTo(0, y + target.getBoundingClientRect().top - offset);
}

function renderAll() {
  if (!state.snap) return;
  if (renderedTab === state.tab) return preserveView(drawPage);
  renderedTab = state.tab;
  historyRequests.abort();
  detailRequests.abort();
  drawPage();
  for (const el of document.querySelectorAll('#workspace .table-wrap')) el.tabIndex = 0;
  if (!modal.open) {
    window.scrollTo(0, 0);
    $('#page-title').focus({ preventScroll: true });
  }
}

export function nextGrantExpiry(grants, now) {
  let next = Infinity;
  for (const g of grants) {
    const at = Date.parse(g.endsAt);
    if (at > now) next = Math.min(next, at - now);
  }
  return next;
}

function drawPage() {
  const snap = state.snap;
  if (!snap) return;
  const isPlatform = snap.role === 'platform';
  $('#sidebar-role').textContent = isPlatform
    ? (snap.tenantName ? `管理员 · ${snap.tenantName}` : '平台管理员')
    : `用户 · ${snap.tenants[0]?.name || snap.tenantId}`;

  for (const btn of document.querySelectorAll('[data-platform-only="true"]')) {
    btn.hidden = !isPlatform;
  }
  if (!isPlatform && ['exclusive', 'accounts', 'tenants', 'pools', 'swaps', 'errors', 'usage', 'budgets'].includes(state.tab)) {
    state.tab = 'overview';
  }
  if (!isPlatform && state.auditSubTab === 'token') {
    state.auditSubTab = 'audit';
  }

  if (isPlatform) refreshErrorSummary();
  // Nav badges
  for (const btn of document.querySelectorAll('#sidebar-nav .nav__item')) {
    btn.classList.toggle('is-active', btn.dataset.tab === (state.tab === 'exclusive' ? 'accounts' : state.tab));
  }
  const alerts = adminAlerts(snap);
  const alertEl = $('#nav-alert-count');
  alertEl.textContent = String(alerts.size);
  alertEl.hidden = !alerts.size;
  $('#nav-tenants-count').textContent = String(snap.tenants.length);
  $('#nav-pools-count').textContent = String(snap.pools.length);
  $('#nav-accounts-count').textContent = String(snap.accounts.length + (snap.exclusiveAccounts?.length || 0));
  $('#nav-devices-count').textContent = String(snap.devices.filter((d) => d.status === 'active').length);
  $('#nav-grants-count').textContent = String(grantCounts(snap.grants).active);
  const swapEl = $('#nav-swap-count');
  const pendingSwaps = snap.summary.pendingSwapRequests || 0;
  swapEl.textContent = String(pendingSwaps);
  swapEl.hidden = !(pendingSwaps > 0);

  // Topbar title & primary action
  const metaMap = {
    overview: ['总览', isPlatform ? '添加账号' : '发放授权'],
    accounts: ['账号管理', '添加账号'],
    exclusive: ['账号管理', '添加账号'],
    tenants: ['用户管理', '新建用户'],
    pools: ['账号池', '新建账号池'],
    devices: ['设备', ''],
    grants: ['授权', '发放授权'],
    swaps: ['换号审批', ''],
    usage: ['用量统计', ''],
    budgets: ['个人额度', '设置额度'],
    errors: ['错误', ''],
    audit: ['审计', isPlatform ? '添加账号' : '发放授权'],
  };
  const [title, ctaLabel] = metaMap[state.tab] || metaMap.overview;
  $('#page-title').textContent = title;
  $('#btn-primary-cta').hidden = !ctaLabel;
  $('#btn-primary-cta-text').textContent = ctaLabel;

  const ws = $('#workspace');
  if (state.tab !== 'usage') abortUsage();
  clearTimeout(grantTimer);
  if (['overview', 'grants'].includes(state.tab)) {
    const delay = nextGrantExpiry(snap.grants, clock.now());
    if (Number.isFinite(delay)) grantTimer = setTimeout(renderAll, Math.min(Math.ceil(delay), 2147483647));
  }
  if (state.tab !== 'budgets') budgets.reset();
  switch (state.tab) {
    case 'overview':
      ws.innerHTML = renderOverview(snap);
      break;
    case 'accounts':
    case 'exclusive':
      renderAccountManagement(snap);
      break;
    case 'tenants':
      ws.innerHTML = renderTenants(snap);
      break;
    case 'pools':
      ws.innerHTML = renderPools(snap);
      break;
    case 'devices':
      drawDevices(ws, snap);
      break;
    case 'grants':
      ws.innerHTML = renderGrants(snap);
      break;
    case 'swaps':
      loadSwapRequests();
      break;
    case 'usage':
      renderUsage(snap);
      break;
    case 'budgets':
      budgets.render(snap);
      break;
    case 'errors':
      renderErrors();
      break;
    case 'audit':
      renderAudit(snap);
      break;
  }
  if (state.tab !== 'devices') closeEnroll();
  markPendingRows();
}

// --- Overview Tab ---

export function adminAlerts(snap) {
  const alerts = new Map();
  for (const a of snap.accounts) {
    const reasons = [];
    if (['needs_relogin', 'lease_lost'].includes(a.mode)) reasons.push(accountModeMeta(a.mode).label);
    if (['banned', 'auth_invalid'].includes(a.healthStatus)) reasons.push(healthMeta(a.healthStatus).label);
    if (reasons.length) alerts.set('pool:' + a.id, reasons.join('、'));
  }
  for (const a of snap.exclusiveAccounts || []) {
    if (a.status === 'needs_relogin') alerts.set('exclusive:' + a.id, '独享需重新授权');
  }
  return alerts;
}

function renderOverview(snap) {
  const s = snap.summary;
  const isPlatform = snap.role === 'platform';
  const alertAccounts = [...adminAlerts(snap).values()];
  const counts = grantCounts(snap.grants);

  const alertBanner = alertAccounts.length
    ? `<div class="banner banner--danger">
         <div class="banner__body">
           <svg class="icon"><use href="#i-alert"></use></svg>
           <div>
             <strong>${alertAccounts.length} 个账号异常</strong>
             <div class="cell-sub">
               ${[...new Set(alertAccounts)].slice(0, 3).map(esc).join('、')}
             </div>
           </div>
         </div>
         ${isPlatform ? '<button type="button" class="btn btn--danger btn--sm" data-nav-alert="1">处理</button>' : ''}
       </div>`
    : '';

  const recentAudit = snap.auditLogs.slice(0, 8);
  const recentToken = snap.tokenEvents.slice(0, 8);

  return `
    ${alertBanner}
    <section class="kpi-grid">
      <div class="kpi-card">
        <div class="kpi-card__label">号池账号</div>
        <div class="kpi-card__value">${s.totalAccounts}</div>
        <div class="kpi-card__sub">空闲 ${s.idleAccounts} · A 共享 ${s.sharedAccounts} · 单设备租用 ${s.leasedAccounts}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">在线设备</div>
        <div class="kpi-card__value">${s.onlineDevices}</div>
        <div class="kpi-card__sub">有效 ${snap.devices.filter((d) => d.status === 'active').length}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">生效授权</div>
        <div class="kpi-card__value">${counts.active}</div>
        <div class="kpi-card__sub">待命 ${counts.standby} · 归还中 ${counts.returning}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-card__label">告警 / 用户</div>
        <div class="kpi-card__value">${alertAccounts.length} / ${s.totalTenants}</div>
        <div class="kpi-card__sub">${alertAccounts.length > 0 ? '需处理' : '正常'}</div>
      </div>
    </section>

    <section class="split-grid">
      <div class="panel">
        <div class="panel__head">
          <h2 class="panel__title">最近操作</h2>
          <button type="button" class="btn btn--sm" data-goto-tab="audit" data-history="audit">全部</button>
        </div>
        ${recentAudit.length === 0
          ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
          : `<div class="table-wrap"><table>
              <thead><tr><th>操作</th><th>详情</th><th>时间</th></tr></thead>
              <tbody>
                ${recentAudit.map((l) => `<tr>
                  <td><div class="cell-main">${esc(auditAction(l.action))}</div><div class="cell-sub">${esc(auditActor(l.actor))}</div><div class="cell-sub">${esc(l.targetType)} ${esc(l.targetId)}</div></td>
                  <td>${esc(l.detail || '—')}</td>
                  <td class="num muted">${esc(fmtRelative(l.at))}</td>
                </tr>`).join('')}
              </tbody>
            </table></div>`}
      </div>

      <div class="panel">
        <div class="panel__head">
          <h2 class="panel__title">${isPlatform ? 'Token 记录' : '生效授权'}</h2>
          <button type="button" class="btn btn--sm" data-history="token" data-goto-tab="${isPlatform ? 'audit' : 'grants'}">全部</button>
        </div>
        ${isPlatform
          ? (recentToken.length === 0
            ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 代际</th><th>事件</th><th>时间</th></tr></thead>
                <tbody>
                  ${recentToken.map((ev) => `<tr>
                    <td><div class="cell-main">${esc(ev.accountLabel)} <span class="mono muted">#${ev.generation}</span></div><div class="cell-sub">${esc(ev.detail)}</div></td>
                    <td><span class="badge ${ev.kind === 'error' || ev.kind === 'revoke' ? 'badge--danger' : 'badge--neutral'}">${esc(eventKindLabel(ev.kind))}</span></td>
                    <td class="num muted">${esc(fmtRelative(ev.at))}</td>
                  </tr>`).join('')}
                </tbody>
              </table></div>`)
          : (snap.grants.length === 0
            ? `<div class="empty"><div class="empty__title">暂无授权</div></div>`
            : `<div class="table-wrap"><table>
                <thead><tr><th>账号 / 设备</th><th>模式</th><th>剩余</th></tr></thead>
                <tbody>
                  ${snap.grants.slice(0, 6).map((g) => `<tr>
                    <td><div class="cell-main">${esc(g.accountLabel)}</div><div class="cell-sub">${esc(g.deviceName)}</div></td>
                    <td><span class="badge ${grantKindMeta(g.kind).cls}">${grantKindMeta(g.kind).label}</span></td>
                    <td class="num">${esc(fmtRemaining(g.endsAt, clock.now()))}</td>
                  </tr>`).join('')}
                </tbody>
              </table></div>`)}
      </div>
    </section>
  `;
}

// --- Accounts Tab ---

function renderAccountManagement(snap) {
  const scope = state.tab === 'exclusive' ? 'exclusive' : state.accountScope;
  if (!$('#account-segments')) {
    $('#workspace').innerHTML = `
      <div class="segmented" id="account-segments" role="group" aria-label="账号用途">
        <button type="button" class="segmented__item" data-tab="accounts" data-scope="all">全部账号</button>
        <button type="button" class="segmented__item" data-tab="exclusive" data-scope="exclusive">独享账号</button>
        <button type="button" class="segmented__item" data-tab="accounts" data-scope="pool">号池账号</button>
      </div>
      <div class="toolbar__group">
        <input type="search" class="input input--search" id="acc-search" aria-label="搜索账号" placeholder="搜索邮箱、备注、用户或状态…" value="${esc(state.accountSearch)}">
        <select class="select" id="acc-sort" aria-label="账号排序">
          <option value="">最近添加优先</option>
          <option value="expiry" ${state.accountSort === 'expiry' ? 'selected' : ''}>最早到期优先</option>
        </select>
      </div>
      <button class="btn" id="alert-clear" data-acc-filter="all" hidden></button>
      <div id="exclusive-slot"></div>
      <div id="pool-accounts-slot"></div>`;
  }
  for (const btn of document.querySelectorAll('#account-segments [data-scope]')) {
    btn.classList.toggle('is-active', btn.dataset.scope === scope);
    btn.setAttribute('aria-pressed', String(btn.dataset.scope === scope));
  }
  $('#exclusive-slot').hidden = scope === 'pool';
  $('#pool-accounts-slot').hidden = scope === 'exclusive';
  const alerts = adminAlerts(snap);
  const onlyAlerts = state.accountFilter === 'alert';
  if (scope !== 'pool') renderExclusiveList(snap, alerts);
  if (onlyAlerts && scope !== 'pool' && ![...alerts.keys()].some(key => key.startsWith('exclusive:'))) {
    $('#exclusive-slot').innerHTML = '<div class="panel"><div class="panel__head">没有独享告警</div></div>';
  }
  $('#alert-clear').hidden = !onlyAlerts;
  $('#alert-clear').textContent = '仅显示告警（共 ' + alerts.size + '）· 清除';
  if (scope !== 'exclusive') renderAccounts(snap);
}

export function matchesSearch(query, fields) {
  const text = fields.filter(Boolean).join(' ').toLowerCase();
  return query.trim().toLowerCase().split(/\s+/).every(word => text.includes(word));
}

// Unknown and permanent expiries have no urgency, so they sort last.
export function sortByExpiry(list, field) {
  const at = a => Date.parse(a[field]) || Infinity;
  return [...list].sort((a, b) => (at(a) === at(b) ? 0 : at(a) - at(b)));
}

function renderExclusiveList(snap, alerts = adminAlerts(snap)) {
  const owners = new Map(snap.tenants.map(t => [t.id, t]));
  let cards = (snap.exclusiveAccounts || []).filter(a =>
    (state.accountFilter !== 'alert' || alerts.has('exclusive:' + a.id)) &&
    matchesSearch(state.accountSearch, [a.email, a.planType, exclusiveStatusLabel(a.status),
      owners.get(a.tenantId)?.name, owners.get(a.tenantId)?.username]));
  if (state.accountSort === 'expiry') cards = sortByExpiry(cards, 'endsAt');
  exclusive.render({ ...snap, exclusiveAccounts: cards }, (snap.exclusiveAccounts || []).length);
}

function renderAccounts(snap) {
  if (!$('#acc-table-slot')) {
    $('#pool-accounts-slot').innerHTML = `
      <div class="panel">
        <div class="panel__head">
          <h2 class="panel__title">号池账号</h2>
          <div class="toolbar">
            <div class="segmented" id="acc-filters" role="tablist" aria-label="按账号状态筛选"></div>
            <button type="button" class="btn btn--sm" data-usage-all>检测号池</button>
          </div>
        </div>
        <p class="field__hint panel__note">测额和深测会访问上游。发现严重异常时，可能触发已启用的自动换号。</p>
        <div id="acc-table-slot"></div>
      </div>
    `;
  }
  const filters = [
    ['all', `全部 (${snap.accounts.length})`],
    ['idle', `空闲 (${snap.summary.idleAccounts})`],
    ['shared', `A 共享 (${snap.summary.sharedAccounts})`],
    ['leased', `单设备租用 (${snap.summary.leasedAccounts})`],
    ['alert', `号池告警 (${[...adminAlerts(snap).keys()].filter(k => k.startsWith('pool:')).length})`],
  ];

  $('#acc-filters').innerHTML = filters.map(([k, lbl]) => `
    <button type="button" class="segmented__item ${state.accountFilter === k ? 'is-active' : ''}" data-acc-filter="${k}">${esc(lbl)}</button>
  `).join('');
  renderAccountTable(snap);
}

function renderAccountTable(snap) {
  const devicesById = new Map(snap.devices.map((d) => [d.id, d]));
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  const alerts = adminAlerts(snap);
  let filtered = snap.accounts.filter((a) => {
    if (state.accountFilter === 'alert') {
      if (!alerts.has('pool:' + a.id)) return false;
    } else if (state.accountFilter !== 'all' && a.mode !== state.accountFilter) {
      return false;
    }
    const fresh = accountFreshness(a, clock);
    return matchesSearch(state.accountSearch, [a.label, a.email, a.planType, a.chatgptAccountId,
      accountModeMeta(a.mode).label, dispatchModeMeta(a.dispatchMode).label,
      a.healthStatus && healthMeta(fresh.healthStatus).label, a.healthStatus && healthMeta(a.healthStatus).label]);
  });
  if (state.accountSort === 'expiry') filtered = sortByExpiry(filtered, 'atExpiresAt');

  $('#acc-table-slot').innerHTML = filtered.length === 0
    ? `<div class="empty">
         <div class="empty__title">${snap.accounts.length === 0 ? '暂无号池账号' : '无匹配账号'}</div>
       </div>`
    : `<div class="table-wrap"><table>
        <thead>
          <tr>
            <th>账号</th>
            <th>模式 / 状态</th>
            <th>AT / 代际</th>
            <th>账号窗口已用</th>
            <th>使用 / 池</th>
            <th class="actions-heading">操作</th>
          </tr>
        </thead>
        <tbody>
          ${filtered.map((a) => {
            const dm = dispatchModeMeta(a.dispatchMode);
            const mm = accountModeMeta(a.mode);
            const owner = fmtOwner(a.refreshOwner, devicesById);
            const poolNames = (a.poolIds || []).map((pid) => (poolsById.get(pid) ? poolsById.get(pid).name : pid));
            const canServerRefresh = a.refreshOwner === 'server' && a.hasRefreshToken && (a.mode === 'idle' || a.mode === 'shared');
            const showModeStatus = a.mode !== 'idle' || !a.dispatchMode;
            const usageText = a.mode === 'lease_lost' ? '租约已撤销' : a.dispatchMode === 'lease'
              ? (a.activeGrants > 0 ? '租用中' : '空闲')
              : (a.activeUsers === 0
                ? '0 人使用'
                : (a.activeGrants > a.activeUsers ? `${a.activeUsers} 人 · ${a.activeGrants} 台` : `${a.activeUsers} 人使用`));
            return `<tr>
              <td>
                <div class="cell-main">${esc(a.email || a.label)} ${a.planType ? `<span class="badge badge--neutral">${esc(fmtPlan(a.planType))}</span>` : ''}</div>
                ${a.email && a.label && a.label !== a.email ? `<div class="cell-sub cell-note" title="备注">${esc(a.label)}</div>` : ''}
                ${a.proxyUrl ? `<div class="cell-sub mono">${esc(a.proxyUrl)}</div>` : ''}
                ${a.lastError ? `<div class="cell-error">${esc(a.lastError)}</div>` : ''}
              </td>
              <td>
                <div class="cell-badges">
                  <span class="badge ${dm.cls}">${esc(dm.label)}</span>
                  ${showModeStatus ? `<span class="badge ${mm.cls}">${esc(mm.label)}</span>` : '<span class="badge badge--neutral">空闲</span>'}
                </div>
                <div class="owner ${owner.cls}">${esc(owner.text)}</div>
                ${renderHealthCell(a)}
              </td>
              <td>
                <div class="cell-main mono">#${a.generation} ${a.hasRefreshToken ? '' : '<span class="badge badge--warn">仅 AT</span>'}</div>
                <div class="cell-sub num">${a.atExpiresAt ? esc(fmtRemaining(a.atExpiresAt)) : '—'}</div>
              </td>
              <td>${renderQuotaMini(a.quota, false, clock, a.rateLimitResetAt)}
                ${a.quotaUpdatedAt ? `<div class="cell-sub">采样于 ${esc(fmtDateTime(a.quotaUpdatedAt))}</div>` : ''}</td>
              <td>
                <div class="cell-main num">${usageText}</div>
                <div class="cell-sub">${poolNames.length ? esc(poolNames.join('、')) : '—'}</div>
              </td>
              <td>
                <div class="row-actions">
                  ${a.mode === 'needs_relogin' || a.mode === 'lease_lost'
                    ? `<button type="button" class="btn btn--primary btn--sm" data-acc-reauth="${esc(a.id)}">重登</button>`
                    : ''}
                  <button type="button" class="btn btn--sm" data-acc-refresh="${esc(a.id)}" ${canServerRefresh ? '' : 'disabled'}>续签</button>
                  <button type="button" class="btn btn--sm" data-acc-usage="${esc(a.id)}">测额</button>
                  <button type="button" class="btn btn--sm" data-acc-probe="${esc(a.id)}">深测</button>
                  <button type="button" class="btn btn--sm" data-acc-edit="${esc(a.id)}">编辑</button>
                  ${a.dispatchMode === 'share' ? `<button type="button" class="btn btn--sm" data-budget-account="${esc(a.id)}">个人额度</button>` : ''}
                  ${a.mode === 'leased'
                    ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-acc-lost="${esc(a.id)}">标失联</button>`
                    : ''}
                  ${a.activeGrants === 0
                    ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-acc-del="${esc(a.id)}">删除</button>`
                    : ''}
                </div>
              </td>
            </tr>`;
          }).join('')}
        </tbody>
      </table></div>`;
  markPendingRows();
}

function renderHealthCell(a) {
  const fresh = accountFreshness(a, clock);
  if (fresh.healthStatus !== a.healthStatus) return '<span class="badge badge--warn">限流已过重置点，待复核</span>';
  const hm = healthMeta(a.healthStatus);
  const level = probeLevelLabel(a.healthProbeLevel);
  const reset = a.healthStatus === 'rate_limited' && a.rateLimitResetAt ? ` · ${fmtRemaining(a.rateLimitResetAt)}` : '';
  const title = [a.healthCode, a.healthCheckedAt ? fmtDateTime(a.healthCheckedAt) : ''].filter(Boolean).join(' · ');
  return `<div class="cell-badges" ${title ? `title="${esc(title)}"` : ''}>
      <span class="badge ${hm.cls}">${esc(hm.label)}</span>${level ? `<span class="cell-sub mono">${esc(level)}${esc(reset)}</span>` : ''}
    </div>
    ${a.healthCheckedAt ? `<div class="cell-sub">检测于 ${esc(fmtDateTime(a.healthCheckedAt))}</div>` : ''}
    ${a.healthStatus && a.healthStatus !== 'healthy' && a.healthReason ? `<div class="cell-sub">${esc(a.healthReason)}</div>` : ''}`;
}

// --- Usage Tab (observed Codex tokens; upstream quota % kept strictly separate) ---

const USAGE_RANGES = [
  ['24h', 1, '24 小时'],
  ['7d', 7, '7 天'],
  ['30d', 30, '30 天'],
  ['90d', 90, '90 天'],
];
const USAGE_BY = [
  ['tenant', '按用户', '用户'],
  ['account', '按账号', '账号'],
  ['device', '按设备', '设备'],
  ['model', '按模型', '模型'],
];
const USAGE_STATE_ORDER = { degraded: 0, partial: 1, unsupported: 2, paused_by_server: 3, active: 4 };

function usageRangeDays(range) {
  return (USAGE_RANGES.find(([k]) => k === range) || USAGE_RANGES[1])[1];
}

function usageRangeText(range) {
  const days = usageRangeDays(range);
  return days <= 1 ? '最近 24 个整点分桶，含当前小时' : `近 ${days} 个自然日 · 按日`;
}

function usageBaseParams() {
  const u = state.usage;
  const win = u.window || usageRange(usageRangeDays(u.range));
  return {
    from: win.from,
    to: win.to,
    tz: USAGE_TZ,
    includeEstimated: u.includeEstimated,
    tenantId: u.tenantId,
    accountId: u.accountId,
    deviceId: u.deviceId,
    model: u.model,
  };
}

function usageError(err) {
  return `<div class="usage-section-error">加载失败：${esc(err?.message || '未知错误')}</div>`;
}

function setStale(selectors, stale) {
  for (const sel of selectors) $(sel)?.classList.toggle('is-stale', stale);
}

// Replace <option>s only when the list changed so polling never closes an open dropdown.
function setSelectOptions(sel, opts, value) {
  if (!sel) return;
  const sig = JSON.stringify(opts);
  if (sel.dataset.sig !== sig) {
    sel.replaceChildren(...opts.map(([v, label]) => new Option(label, v)));
    sel.dataset.sig = sig;
  }
  if (sel.value !== value) sel.value = value;
}

function renderUsage(snap) {
  if (!$('#usage-root')) {
    $('#workspace').innerHTML = `
      <div id="usage-root" class="usage-root">
        <div class="usage-note">
          <svg class="icon" aria-hidden="true"><use href="#i-info"></use></svg>
          <span>口径：客户端上报的本机 Codex 已观测 Token 用量（不含云端任务与普通 ChatGPT 聊天），默认按北京时间（UTC+8）自然日统计；正式总数仅含高置信归属记录，严禁作为自动扣费凭证。</span>
        </div>
        <div class="usage-note usage-note--warn" id="usage-disabled" hidden>
          <svg class="icon" aria-hidden="true"><use href="#i-alert"></use></svg>
          <span id="usage-disabled-text"></span>
        </div>

        <div class="panel usage-filter-panel">
          <div class="panel__head">
            <div class="usage-filters">
              <div class="segmented" id="usage-range" role="tablist" aria-label="时间范围">
                ${USAGE_RANGES.map(([k, , label]) => `<button type="button" class="segmented__item" role="tab" data-usage-range="${k}">${label}</button>`).join('')}
              </div>
              <select class="select" id="usage-tenant" aria-label="按用户筛选"></select>
              <select class="select" id="usage-account" aria-label="按账号筛选"></select>
              <span class="usage-chips" id="usage-chips"></span>
              <label class="checkbox-row"><input type="checkbox" id="usage-est"><span>显示旧版 Codex 估算（单独分列，不并入正式总数）</span></label>
              <span class="usage-est-note" id="usage-est-note" hidden></span>
              <span class="usage-filters__spacer"></span>
              <span class="usage-updated" id="usage-updated"></span>
              <button type="button" class="btn btn--ghost-danger btn--sm" id="usage-erase" data-usage-erase hidden>擦除该用户历史用量</button>
            </div>
          </div>
        </div>

        <section class="kpi-grid kpi-grid--usage" id="usage-kpis"><div class="usage-loading">加载中…</div></section>

        <div class="panel">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">Token 用量趋势</h2>
              <div class="usage-panel-sub" id="usage-trend-sub"></div>
            </div>
          </div>
          <div class="panel__body" id="usage-trend"><div class="usage-loading">加载中…</div></div>
        </div>

        <div class="panel">
          <div class="panel__head">
            <h2 class="panel__title">用量分布</h2>
            <div class="segmented" id="usage-by" role="tablist" aria-label="分布维度">
              ${USAGE_BY.map(([k, label]) => `<button type="button" class="segmented__item" role="tab" data-usage-by="${k}">${label}</button>`).join('')}
            </div>
          </div>
          <div id="usage-breakdown"><div class="usage-loading">加载中…</div></div>
        </div>

        <div class="panel">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">设备采集状态</h2>
              <div class="usage-panel-sub">客户端每 5 分钟或状态切换时上报；仅统计使用平台托管账号期间的本机记录。</div>
            </div>
          </div>
          <div id="usage-devices"><div class="usage-loading">加载中…</div></div>
        </div>

        <div class="panel panel--quota">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">上游额度使用率历史（% · 非 Token，仅供对照）</h2>
              <div class="usage-panel-sub usage-panel-sub--quota">此处显示整个账号的使用率。个人余额和 Plus 基准请查看「个人额度」。</div>
            </div>
            <select class="select select--sm" id="usage-quota-account" aria-label="选择账号查看额度历史"></select>
          </div>
          <div class="panel__body" id="usage-quota"></div>
        </div>
      </div>
    `;
    syncUsageFilters(snap);
    loadUsage({ quota: true });
    return;
  }
  syncUsageFilters(snap);
}

function syncUsageFilters(snap) {
  const u = state.usage;
  for (const btn of document.querySelectorAll('#usage-range [data-usage-range]')) {
    const active = btn.dataset.usageRange === u.range;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }
  for (const btn of document.querySelectorAll('#usage-by [data-usage-by]')) {
    const active = btn.dataset.usageBy === u.by;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-selected', String(active));
  }

  const tenants = snap.tenants;
  const tenantOpts = [['', '全部用户'], ...tenants.map((t) => [t.id, t.name + (t.status === 'active' ? '' : '（已暂停）')])];
  if (u.tenantId && !tenants.some((t) => t.id === u.tenantId)) tenantOpts.push([u.tenantId, '已删除用户']);
  setSelectOptions($('#usage-tenant'), tenantOpts, u.tenantId);

  const accountOpts = snap.accounts.map((a) => [a.id, a.email || a.label]);
  const withMissing = (opts, id) => (id && !opts.some(([v]) => v === id) ? [...opts, [id, '已删除账号']] : opts);
  setSelectOptions($('#usage-account'), withMissing([['', '全部账号'], ...accountOpts], u.accountId), u.accountId);
  setSelectOptions($('#usage-quota-account'), withMissing([['', '选择账号…'], ...accountOpts], u.quotaAccountId), u.quotaAccountId);

  const est = $('#usage-est');
  if (est) est.checked = u.includeEstimated;
  const chips = $('#usage-chips');
  if (chips) {
    const list = [
      u.deviceId ? ['device', '设备', u.deviceLabel || (u.deviceId === '_conflict' ? '跨设备冲突' : shortID(u.deviceId, 12))] : null,
      u.model ? ['model', '模型', u.modelLabel || u.model] : null,
    ].filter(Boolean);
    const sig = JSON.stringify(list);
    if (chips.dataset.sig !== sig) {
      chips.dataset.sig = sig;
      chips.innerHTML = list.map(([kind, dim, label]) => `<span class="usage-chip">
        <span class="usage-chip__dim">${esc(dim)}</span><span class="usage-chip__label">${esc(label)}</span>
        <button type="button" class="usage-chip__clear" data-usage-clear="${esc(kind)}" aria-label="清除${esc(dim)}筛选" title="清除${esc(dim)}筛选">×</button>
      </span>`).join('');
    }
    chips.hidden = !list.length;
  }
  const erase = $('#usage-erase');
  if (erase) erase.hidden = !u.tenantId;
  const sub = $('#usage-trend-sub');
  if (sub) sub.textContent = usageCaption(u);
}

function usageCaption(u) {
  const format = iso => new Date(iso).toLocaleString('zh-CN', { timeZone: USAGE_TZ, hour12: false });
  const interval = u.window ? ' · ' + format(u.window.from) + ' 至 ' + format(u.window.to) + '（不含）' : '';
  return usageRangeText(u.range) + '（北京时间）' + interval;
}

async function loadUsage({ quota = false } = {}) {
  const u = state.usage;
  if (!$('#usage-root')) return;
  u.controller?.abort();
  const controller = new AbortController();
  u.controller = controller;
  u.window = usageRange(usageRangeDays(u.range));
  const win = u.window;
  $('#usage-trend-sub').textContent = usageCaption(u);
  const base = usageBaseParams();
  const opts = { signal: controller.signal };

  loadUsageBreakdown();
  if (quota) loadQuotaHistory();

  setStale(['#usage-kpis', '#usage-trend', '#usage-devices'], true);
  $('#usage-updated').textContent = '加载中…';
  const [summary, series, devices] = await Promise.allSettled([
    api.usageSummary(base, opts),
    api.usageSeries({ ...base, granularity: win.granularity }, opts),
    api.usageDevices({ tenantId: u.tenantId }, opts),
  ]);
  if (u.controller !== controller || controller.signal.aborted || !$('#usage-root')) return;
  u.controller = null;
  setStale(['#usage-kpis', '#usage-trend', '#usage-devices'], false);
  if ([summary, series, devices].some((r) => r.status === 'rejected' && r.reason?.status === 401)) return;

  renderUsageSummary(summary);
  $('#usage-trend').innerHTML = series.status === 'fulfilled'
    ? renderUsageTrendChart(series.value?.points, {
      granularity: series.value?.granularity || win.granularity,
      showEstimated: u.includeEstimated,
      buckets: win.buckets,
    })
    : usageError(series.reason);
  renderUsageDevices(devices);
  u.unavailable = summary.value?.available === false;
  if (u.unavailable) {
    // Zeros would read as a real measurement.
    u.breakdownController?.abort();
    u.breakdownController = null;
    for (const id of ['#usage-kpis', '#usage-trend', '#usage-devices', '#usage-breakdown']) {
      $(id).classList.remove('is-stale');
      $(id).innerHTML = '<div class="empty"><div class="empty__title">统计暂不可用</div></div>';
    }
    $('#usage-updated').textContent = '用量库不可用，恢复后请刷新';
    return;
  }
  const failed = [summary, series, devices].some((r) => r.status === 'rejected');
  $('#usage-updated').textContent = failed ? '部分数据加载失败' : `更新于 ${fmtDateTime(new Date().toISOString()).slice(11)}`;
}

function renderUsageSummary(res) {
  const slot = $('#usage-kpis');
  if (res.status === 'rejected') {
    $('#usage-disabled').hidden = true;
    slot.innerHTML = usageError(res.reason);
    return;
  }
  const s = res.value || {};
  $('#usage-disabled').hidden = s.enabled !== false;
  $('#usage-disabled-text').textContent = s.available === false
    ? '用量库打开失败，采集和统计暂不可用，与是否启用采集无关。请查看服务端日志。'
    : '管理员已在服务端停用用量采集，客户端暂不上报新记录，以下仅为历史数据。';
  const f = usageTotals(s.formal);
  const e = usageTotals(s.estimated);
  const conflictEvents = Number(s.conflictEvents) || 0;
  const payloadConflicts = Number(s.payloadConflicts) || 0;
  const states = Object.entries(s.deviceStates || {})
    .filter(([, n]) => Number(n) > 0)
    .sort(([a], [b]) => (USAGE_STATE_ORDER[b] ?? -1) - (USAGE_STATE_ORDER[a] ?? -1))
    .map(([k, n]) => `${usageStateMeta(k).label} ${Number(n)}`);
  const value = (v) => `<div class="kpi-card__value" title="${esc(fmtExactInt(v))} Token">${esc(fmtTokens(v))}</div>`;
  // Legacy estimates appear as a KPI only when explicitly requested; otherwise
  // just note that hidden estimates exist next to the checkbox.
  const showEst = state.usage.includeEstimated && e.observedTotal > 0;
  const note = $('#usage-est-note');
  if (note) {
    const hiddenEst = !state.usage.includeEstimated && e.observedTotal > 0;
    note.hidden = !hiddenEst;
    note.textContent = hiddenEst ? `另有 ${fmtTokens(e.observedTotal)} 旧版估算未显示` : '';
    note.title = hiddenEst ? `${fmtExactInt(e.observedTotal)} Token · ${fmtExactInt(e.eventCount)} 次请求` : '';
  }

  slot.innerHTML = `
    <div class="kpi-card">
      <div class="kpi-card__label">已观测总 Token（正式）</div>
      ${value(f.observedTotal)}
      <div class="kpi-card__sub">${esc(fmtExactInt(f.eventCount))} 次请求</div>
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">输入 Token</div>
      ${value(f.input)}
      <div class="kpi-card__sub">非缓存 ${esc(fmtExactInt(f.nonCachedInput))} · 缓存读取 ${esc(fmtExactInt(f.cachedInput))} · 缓存写入 ${esc(fmtExactInt(f.cacheWriteInput))}</div>
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">输出 Token</div>
      ${value(f.output)}
      <div class="kpi-card__sub" title="${esc(fmtExactInt(f.reasoningOutput))}">其中推理 ${esc(fmtTokens(f.reasoningOutput))}</div>
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">活跃采集设备</div>
      <div class="kpi-card__value">${esc(fmtExactInt(s.activeDevices || 0))}</div>
      <div class="kpi-card__sub">
        ${states.length ? esc(states.join(' · ')) : '暂无状态上报'}
        ${conflictEvents > 0 || payloadConflicts > 0 ? `<span class="kpi-card__badges">
          ${conflictEvents > 0 ? `<span class="badge badge--warn" title="同一请求被多台设备上报，已按单调规则只计一次">跨设备冲突 ${esc(fmtExactInt(conflictEvents))}</span>` : ''}
          ${payloadConflicts > 0 ? `<span class="badge badge--danger" title="同一事件的重复上报内容不一致，已保留首次记录">载荷冲突 ${esc(fmtExactInt(payloadConflicts))}</span>` : ''}
        </span>` : ''}
      </div>
    </div>
    ${showEst ? `<div class="kpi-card kpi-card--estimated">
      <div class="kpi-card__label">旧版估算 Token（独立分列）</div>
      ${value(e.observedTotal)}
      <div class="kpi-card__sub">${esc(fmtExactInt(e.eventCount))} 次请求 · 未计入正式总数</div>
    </div>` : ''}
  `;
}

async function loadUsageBreakdown() {
  const u = state.usage;
  const slot = $('#usage-breakdown');
  if (!slot) return;
  u.breakdownController?.abort();
  const controller = new AbortController();
  u.breakdownController = controller;
  const by = u.by;
  slot.classList.add('is-stale');
  try {
    const res = await api.usageBreakdown({ ...usageBaseParams(), by }, { signal: controller.signal });
    if (u.breakdownController !== controller || !slot.isConnected) return;
    slot.innerHTML = u.unavailable ? '<div class="empty"><div class="empty__title">统计暂不可用</div></div>' : renderUsageBreakdownTable(res, by);
  } catch (err) {
    if (u.breakdownController !== controller || !slot.isConnected || err.status === 401) return;
    slot.innerHTML = usageError(err);
  } finally {
    if (u.breakdownController === controller) {
      u.breakdownController = null;
      slot.classList.remove('is-stale');
    }
  }
}

function usageNumCell(v, cls = '', sub = '') {
  return `<td class="usage-num ${cls}" title="${esc(fmtExactInt(v))}">${esc(fmtTokens(v))}${sub ? `<div class="cell-sub">${sub}</div>` : ''}</td>`;
}

function renderUsageBreakdownTable(res, by) {
  const snap = state.snap;
  const showEst = state.usage.includeEstimated;
  const dimName = (USAGE_BY.find(([k]) => k === by) || USAGE_BY[0])[2];
  const rows = (res?.rows || [])
    .map((r) => ({ ...r, f: usageTotals(r.formal), e: usageTotals(r.estimated) }))
    .sort((a, b) => b.f.observedTotal - a.f.observedTotal || b.e.observedTotal - a.e.observedTotal);
  if (!rows.length) {
    return '<div class="empty"><div class="empty__title">所选范围内暂无记录</div></div>';
  }
  const total = rows.reduce((n, r) => n + r.f.observedTotal, 0);
  const tenantIds = new Set(snap.tenants.map((t) => t.id));
  const accountIds = new Set(snap.accounts.map((a) => a.id));
  return `<div class="table-wrap"><table>
    <thead><tr>
      <th>${esc(dimName)}</th>
      <th class="usage-num">正式总 Token</th>
      <th class="usage-num">非缓存输入</th>
      <th class="usage-num">缓存命中</th>
      <th class="usage-num">输出（含推理）</th>
      <th class="usage-num">请求次数</th>
      ${showEst ? '<th class="usage-num usage-num--est">旧版估算</th>' : ''}
    </tr></thead>
    <tbody>
      ${rows.map((r) => {
        const name = r.label || (r.deleted ? `已删除${dimName}` : r.key || '—');
        // Tenants/accounts drill only while they still exist (their filters are
        // selects); devices (incl. _conflict and deleted ones) and models
        // always drill, shown as removable filter chips.
        const canDrill = (by === 'tenant' && !r.deleted && tenantIds.has(r.key))
          || (by === 'account' && !r.deleted && accountIds.has(r.key))
          || ((by === 'device' || by === 'model') && r.key);
        const drill = canDrill
          ? `data-usage-drill="${esc(by)}" data-usage-key="${esc(r.key)}" data-usage-label="${esc(name)}" tabindex="0" title="点击按此${esc(dimName)}筛选"`
          : '';
        const share = total > 0 ? `占 ${(Math.round((r.f.observedTotal / total) * 1000) / 10).toFixed(1)}%` : '';
        return `<tr ${drill}>
          <td>
            <div class="cell-main ${by === 'model' ? 'mono' : ''}">${esc(name)}</div>
            ${r.subLabel ? `<div class="cell-sub">${esc(r.subLabel)}</div>` : ''}
            ${r.deleted || r.conflict ? `<div class="usage-flags">
              ${r.deleted ? '<span class="badge badge--neutral">已删除</span>' : ''}
              ${r.conflict ? '<span class="badge badge--warn" title="该维度存在被多台设备重复上报的请求，已只计一次">跨设备冲突</span>' : ''}
            </div>` : ''}
          </td>
          ${usageNumCell(r.f.observedTotal, 'usage-num--strong', esc(share))}
          ${usageNumCell(r.f.nonCachedInput, '', r.f.cacheWriteInput ? `缓存写入 ${esc(fmtTokens(r.f.cacheWriteInput))}` : '')}
          ${usageNumCell(r.f.cachedInput)}
          ${usageNumCell(r.f.output, '', r.f.reasoningOutput ? `推理 ${esc(fmtTokens(r.f.reasoningOutput))}` : '')}
          <td class="usage-num">${esc(fmtExactInt(r.f.eventCount))}</td>
          ${showEst ? usageNumCell(r.e.observedTotal, 'usage-num--est') : ''}
        </tr>`;
      }).join('')}
    </tbody>
  </table></div>`;
}

function renderUsageDevices(res) {
  const slot = $('#usage-devices');
  if (res.status === 'rejected') {
    slot.innerHTML = usageError(res.reason);
    return;
  }
  const list = (res.value?.devices || []).slice().sort((a, b) =>
    (USAGE_STATE_ORDER[a.collectionState] ?? -1) - (USAGE_STATE_ORDER[b.collectionState] ?? -1)
    || (toEpochMsSafe(b.lastSyncAt) - toEpochMsSafe(a.lastSyncAt)));
  if (!list.length) {
    slot.innerHTML = `<div class="empty"><div class="empty__title">暂无设备上报采集状态</div><div class="empty__desc">客户端升级至支持用量采集的版本并使用平台托管账号后显示。</div></div>`;
    return;
  }
  slot.innerHTML = `<div class="table-wrap"><table>
    <thead><tr><th>设备</th><th>所属用户</th><th>采集状态</th><th>24h 覆盖</th><th>最近同步</th><th>异常指标</th></tr></thead>
    <tbody>
      ${list.map((d) => {
        const sm = usageStateMeta(d.collectionState);
        const sync = toISOTime(d.lastSyncAt);
        const gaps = [
          Number(d.gapNotManagedMin) > 0 ? `非托管 ${fmtExactInt(d.gapNotManagedMin)} 分` : '',
          Number(d.gapAgentDownMin) > 0 ? `客户端未运行 ${fmtExactInt(d.gapAgentDownMin)} 分` : '',
        ].filter(Boolean).join(' · ');
        const anomalies = [
          ['超长行', d.oversizeLines, 'badge--warn'],
          ['未知格式', d.unknownFormat, 'badge--warn'],
          ['丢弃队列', d.droppedOutbox, 'badge--danger'],
        ].filter(([, n]) => Number(n) > 0);
        return `<tr>
          <td>
            <div class="cell-main">${esc(d.deviceName || (d.deleted ? '已删除设备' : shortID(d.deviceId, 12)))}</div>
            <div class="usage-flags">
              ${d.deleted ? '<span class="badge badge--neutral">已删除</span>' : ''}
              ${d.collectorVersion ? `<span class="cell-sub mono">采集器 ${esc(d.collectorVersion)}</span>` : ''}
            </div>
          </td>
          <td>${esc(d.tenantName || shortID(d.tenantId, 12))}</td>
          <td><span class="badge ${sm.cls}">${esc(sm.label)}</span></td>
          <td class="num">
            <div>${esc(fmtDurationCompact(d.coveredSeconds24h))}</div>
            ${gaps ? `<div class="cell-sub">${esc(gaps)}</div>` : ''}
          </td>
          <td class="num" ${sync ? `title="${esc(fmtDateTime(sync))}"` : ''}>${esc(sync ? fmtRelative(sync) : '从未')}</td>
          <td>${anomalies.length
            ? `<div class="usage-flags">${anomalies.map(([label, n, cls]) => `<span class="badge ${cls}">${label} ${esc(fmtExactInt(n))}</span>`).join('')}</div>`
            : '<span class="muted">无</span>'}</td>
        </tr>`;
      }).join('')}
    </tbody>
  </table></div>`;
}

function toEpochMsSafe(v) {
  const iso = toISOTime(v);
  return iso ? Date.parse(iso) : 0;
}

async function loadQuotaHistory() {
  const u = state.usage;
  const slot = $('#usage-quota');
  if (!slot) return;
  u.quotaController?.abort();
  u.quotaController = null;
  if (!u.quotaAccountId) {
    slot.classList.remove('is-stale');
    slot.innerHTML = '<div class="usage-chart-empty">选择一个账号查看窗口使用率历史</div>';
    return;
  }
  const controller = new AbortController();
  u.quotaController = controller;
  const win = u.window || usageRange(usageRangeDays(u.range));
  if (!slot.firstElementChild) slot.innerHTML = '<div class="usage-loading">加载中…</div>';
  slot.classList.add('is-stale');
  try {
    const res = await api.accountQuotaHistory(u.quotaAccountId, { from: win.from, to: win.to }, { signal: controller.signal });
    if (u.quotaController !== controller || !slot.isConnected) return;
    slot.innerHTML = renderQuotaHistorySVG(res?.points, { from: win.from, to: win.to });
  } catch (err) {
    if (u.quotaController !== controller || !slot.isConnected || err.status === 401) return;
    slot.innerHTML = usageError(err);
  } finally {
    if (u.quotaController === controller) {
      u.quotaController = null;
      slot.classList.remove('is-stale');
    }
  }
}

function handleUsageClick(e) {
  const u = state.usage;
  const rangeBtn = e.target.closest('[data-usage-range]');
  if (rangeBtn) {
    if (rangeBtn.dataset.usageRange !== u.range) {
      u.range = rangeBtn.dataset.usageRange;
      syncUsageFilters(state.snap);
      loadUsage({ quota: true });
    }
    return true;
  }
  const byBtn = e.target.closest('[data-usage-by]');
  if (byBtn) {
    if (byBtn.dataset.usageBy !== u.by) {
      u.by = byBtn.dataset.usageBy;
      syncUsageFilters(state.snap);
      loadUsageBreakdown();
    }
    return true;
  }
  const drill = e.target.closest('[data-usage-drill]');
  if (drill) {
    const key = drill.dataset.usageKey;
    let quota = false;
    if (drill.dataset.usageDrill === 'tenant') {
      u.tenantId = key;
      u.by = 'account';
    } else if (drill.dataset.usageDrill === 'account') {
      u.accountId = key;
      quota = u.quotaAccountId !== key;
      u.quotaAccountId = key;
      u.by = 'device';
    } else if (drill.dataset.usageDrill === 'device') {
      u.deviceId = key;
      u.deviceLabel = drill.dataset.usageLabel || '';
      u.by = 'model';
    } else if (drill.dataset.usageDrill === 'model') {
      u.model = key;
      u.modelLabel = drill.dataset.usageLabel || '';
      u.by = u.deviceId ? 'account' : 'device';
    }
    syncUsageFilters(state.snap);
    loadUsage({ quota });
    return true;
  }
  const clear = e.target.closest('[data-usage-clear]');
  if (clear) {
    if (clear.dataset.usageClear === 'device') {
      u.deviceId = '';
      u.deviceLabel = '';
    } else if (clear.dataset.usageClear === 'model') {
      u.model = '';
      u.modelLabel = '';
    }
    syncUsageFilters(state.snap);
    loadUsage();
    return true;
  }
  if (e.target.closest('[data-usage-erase]')) {
    const tid = u.tenantId;
    const t = state.snap.tenants.find((x) => x.id === tid);
    const name = t ? t.name : tid;
    if (!tid) return true;
    openConfirmDialog({
      title: `擦除历史用量 · ${name}`,
      message: `将永久擦除用户「${name}」(${tid}) 的全部历史 Token 记录，操作不可撤销。执行个人额度限制的 A 模式授权将暂停，请在「个人额度」重新核准剩余额度或等待下期重置。`,
      confirmLabel: '擦除',
      onConfirm: async (_, task) => {
        await api.eraseTenantUsage(tid);
        if (!dialogs.isCurrent(task)) return;
        toast('已提交擦除任务，后台完成后数据将不再显示', 'success');
        if (state.tab === 'usage') loadUsage();
      },
    });
    return true;
  }
  return false;
}

function handleUsageChange(e) {
  const u = state.usage;
  const id = e.target.id;
  if (id === 'usage-tenant') {
    u.tenantId = e.target.value;
    // Devices belong to one tenant: a device filter never carries over.
    u.deviceId = '';
    u.deviceLabel = '';
    if (u.tenantId && u.by === 'tenant') u.by = 'account';
  } else if (id === 'usage-account') {
    u.accountId = e.target.value;
    if (u.accountId && u.quotaAccountId !== u.accountId) {
      u.quotaAccountId = u.accountId;
      syncUsageFilters(state.snap);
      loadUsage({ quota: true });
      return;
    }
  } else if (id === 'usage-est') {
    u.includeEstimated = e.target.checked;
  } else if (id === 'usage-quota-account') {
    u.quotaAccountId = e.target.value;
    loadQuotaHistory();
    return;
  } else {
    return;
  }
  syncUsageFilters(state.snap);
  loadUsage();
}

// --- Swap Requests Tab ---

// Constrain the picker as well as the server-side approval transaction.
// Read budgets only when there is an actual decision to make.
async function loadSwapRequests() {
  if (!$('#swap-list')) $('#workspace').innerHTML = '<div id="swap-list"><div class="usage-loading">正在读取待审批申请…</div></div>';
  const slot = $('#swap-list');
  const filters = historyFilters('pending');
  const task = historyRequests.next('pending');
  slot.onclick = e => movePage(e, filters, loadSwapRequests);
  try {
    const page = await api.listSwapRequests(pageQuery({ ...filters, status: 'pending' }), task);
    if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
    if (filters.offset && filters.offset >= page.total) {
      filters.offset = Math.max(0, Math.ceil(page.total / pageSize) - 1) * pageSize;
      return loadSwapRequests();
    }
    preserveView(() => {
      slot.innerHTML = renderSwapRequests(page.items) + (page.total > pageSize ? pager(page.total, filters.offset) : '');
    });
  } catch (err) {
    if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
    slot.innerHTML = `<div class="budget-notice" role="alert">无法读取待审批申请，请刷新。${esc(err.message)}</div>`;
  }
}

export function renderSwapRequests(reqs) {
  return `
    <div class="panel">
      <div class="panel__head"><h2 class="panel__title">待审批换号</h2><button class="btn" data-goto-tab="audit" data-history="swaps">查询全部记录</button></div>
      ${reqs.length === 0
        ? '<div class="empty"><div class="empty__title">暂无待审批的换号申请</div></div>'
        : `<div class="table-wrap"><table>
            <thead><tr><th>用户</th><th>原账号</th><th>换号原因</th><th>探测结论</th><th>状态</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${reqs.map((r) => {
                const sm = swapStatusMeta(r.status);
                const hm = r.probeHealthStatus ? healthMeta(r.probeHealthStatus) : null;
                const level = probeLevelLabel(r.probeLevel);
                const verify = drafts.has('verify:' + r.id);
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(r.tenantName || shortID(r.tenantId, 10))}</div>
                    <div class="cell-sub">${esc(swapSourceLabel(r.triggerSource))}${r.deviceName ? ` · ${esc(r.deviceName)}` : ''} · ${esc(fmtRelative(r.createdAt))}</div>
                  </td>
                  <td>
                    <div class="cell-main">${esc(r.oldAccountLabel || '—')}</div>
                    ${r.newAccountLabel ? `<div class="cell-sub">→ ${esc(r.newAccountLabel)}</div>` : ''}
                  </td>
                  <td>${r.reason ? esc(r.reason) : '<span class="muted">—</span>'}</td>
                  <td>
                    ${hm ? `<div class="cell-badges"><span class="badge ${hm.cls}">${esc(hm.label)}</span>${level ? `<span class="cell-sub mono">${esc(level)}</span>` : ''}</div>` : '<span class="muted">—</span>'}
                    ${r.probeHealthCode ? `<div class="cell-sub mono">${esc(r.probeHealthCode)}</div>` : ''}
                    ${r.probeDetail ? `<details><summary>探测记录</summary>${esc(r.probeDetail)}</details>` : ''}
                    <div class="cell-sub">申请于 ${esc(fmtDateTime(r.createdAt))}</div>
                  </td>
                  <td>
                    <span class="badge ${sm.cls}">${esc(sm.label)}</span>
                    ${r.resolutionNote ? `<div class="cell-sub review-copy">${esc(r.resolutionNote)}</div>` : ''}
                    ${r.resolvedAt ? `<div class="cell-sub">处理于 ${esc(fmtDateTime(r.resolvedAt))}</div>` : ''}
                  </td>
                  <td>
                    ${r.status === 'pending' ? `<div class="row-actions">
                      ${verify ? '<span class="badge badge--warn">待核对，请刷新</span>' : ''}
                      <button type="button" class="btn btn--primary btn--sm" data-swap-approve="${esc(r.id)}" ${verify ? 'disabled' : ''}>批准换号</button>
                      <button type="button" class="btn btn--ghost-danger btn--sm" data-swap-reject="${esc(r.id)}" ${verify ? 'disabled' : ''}>驳回</button>
                    </div>` : ''}
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Tenants & Pools Tab ---

function renderTenants(snap) {
  const counts = new Map();
  const now = Date.parse(snap.serverTime) || Date.now();
  for (const card of snap.exclusiveAccounts || []) {
    if (card.tenantId && card.status !== 'expired' && Date.parse(card.endsAt) > now) {
      counts.set(card.tenantId, (counts.get(card.tenantId) || 0) + 1);
    }
  }
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">用户列表</h2>
        <button type="button" class="btn btn--primary btn--sm" data-action="new-tenant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>新建用户</span>
        </button>
      </div>
      ${snap.tenants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无用户</div><button type="button" class="btn btn--primary" data-action="new-tenant">新建用户</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>用户</th><th>状态</th><th>设备 / 授权</th><th>模式 / 号池</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.tenants.map((t) => {
                const bindings = t.pools || [];
                const personal = t.userKind === 'exclusive';
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(t.name)}${t.isAdmin ? ' <span class="badge badge--brand">管理员</span>' : ''}</div>
                    <div class="cell-sub">${t.username ? `<span class="mono">${esc(t.username)}</span>${personal ? '' : ' · '}` : ''}${personal ? '' : esc(t.planName)}</div>
                  </td>
                  <td>
                    <span class="badge ${t.status === 'active' ? 'badge--success' : 'badge--danger'}">${t.status === 'active' ? '正常' : '暂停'}</span>
                  </td>
                  <td class="num">
                    <div>设备 ${esc(t.activeDevices)}/${esc(t.maxDevices)}</div>
                    ${personal ? '' : `<div class="cell-sub">A 共享 ${esc(t.activeShared)} · 单设备租用 ${esc(t.activeLeases)}</div>`}
                  </td>
                  <td>
                    <div class="cell-main">${esc(userModeLabel(t, counts.get(t.id)))}${!personal && t.accessMode === 'pool_managed' && t.currentAccountLabel ? ` <span class="cell-sub">· 当前 ${esc(t.currentAccountLabel)}</span>` : ''}</div>
                    ${personal ? '' : t.accessMode === 'single'
                      ? `<div class="cell-sub">${esc(t.singleAccountLabel || '—')}</div>`
                      : (bindings.length
                        ? `<ul class="pool-binding-list">${bindings.map((b) => {
                          const expired = b.expired || fmtPoolExpiry(b.expiresAt).expired;
                          const name = b.poolName || (poolsById.get(b.poolId)?.name ?? shortID(b.poolId, 10));
                          return `<li class="pool-binding ${expired ? 'is-expired' : ''}"><span class="pool-binding__name">${esc(name)}</span><span class="pool-binding__exp">${esc(expired ? '已过期' : b.expiresAt ? `至 ${fmtDate(b.expiresAt)}` : '永久')}</span></li>`;
                        }).join('')}</ul>`
                        : '<span class="muted">—</span>')}
                  </td>
                  <td>
                    <div class="row-actions">
                      <button type="button" class="btn btn--sm" data-tenant-edit="${esc(t.id)}">编辑</button>
                      ${personal ? '' : `<button type="button" class="btn btn--sm" data-budget-tenant="${esc(t.id)}">个人额度</button>`}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Pools Tab ---

export function poolProblems(ids, alerts) {
  const counts = new Map();
  for (const id of ids) {
    const reason = alerts.get('pool:' + id);
    if (reason) counts.set(reason, (counts.get(reason) || 0) + 1);
  }
  const total = [...counts.values()].reduce((a, b) => a + b, 0);
  return total ? `<div class="cell-error">异常 ${total} 个 · ${[...counts].map(([reason, n]) => `${esc(reason)} ${n}`).join('，')}</div>` : '';
}

// Accounts that the grant dialog would offer right now.
function grantableAccounts(snap) {
  return new Set(validateGrantDraft(snap).accountOptions.filter(a => !a.disabled).map(a => a.id));
}

export function poolOccupancy(ids, accounts) {
  let occupied = 0, grants = 0, unknown = 0;
  for (const id of ids) {
    const account = accounts.get(id);
    if (!Number.isSafeInteger(account?.activeGrants)) unknown++;
    else if (account.activeGrants > 0) {
      occupied++;
      grants += account.activeGrants;
    }
  }
  return `已占用 ${occupied} 个 · 未占用 ${ids.length - occupied - unknown} 个 · 共 ${grants} 份授权` +
    (unknown ? ` · 待核对 ${unknown} 个` : '');
}

function renderPools(snap) {
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));
  const grantable = grantableAccounts(snap);
  const alerts = adminAlerts(snap);
  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">账号池</h2>
        <span class="field__hint">不含独享账号。占用含主用、待命和归还中。可发放只看账号自身条件，共享账号占用后仍可发放，具体用户和设备的限制在发放时核对。</span>
      </div>
      ${snap.pools.length === 0
        ? `<div class="empty"><div class="empty__title">暂无账号池</div><button type="button" class="btn" data-action="new-pool">新建账号池</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>名称</th><th>账号</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.pools.map((p) => {
                const names = (p.accountIds || []).map((aid) => (accsById.get(aid) ? accsById.get(aid).label : shortID(aid, 10)));
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(p.name)}</div>
                    ${p.description ? `<div class="cell-sub">${esc(p.description)}</div>` : ''}
                    ${p.showActiveUsers ? '<div class="cell-sub">展示使用人数</div>' : ''}
                  </td>
                  <td>
                    <div class="cell-main num">可发放 ${(p.accountIds || []).filter(id => grantable.has(id)).length} / ${names.length} 个</div>
                    <div class="cell-sub">${poolOccupancy(p.accountIds || [], accsById)}</div>
                    ${poolProblems(p.accountIds || [], alerts)}
                    <div class="cell-sub">${names.length ? esc(names.slice(0, 6).join('、')) + (names.length > 6 ? '…' : '') : '—'}</div>
                  </td>
                  <td>
                    <div class="row-actions">
                      <button type="button" class="btn btn--sm" data-pool-edit="${esc(p.id)}">编辑</button>
                      <button type="button" class="btn btn--sm" data-budget-pool="${esc(p.id)}">个人额度</button>
                      <button type="button" class="btn btn--ghost-danger btn--sm" data-pool-del="${esc(p.id)}">删除</button>
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Devices Tab ---

function certificateText(d) {
  if (!d.certFingerprint && !d.certIssuedAt && !d.certExpiresAt) return '证书不适用或无记录';
  const left = Date.parse(d.certExpiresAt) - clock.now();
  const status = left <= 0 ? '已过期' : left <= 7 * 86400000 ? '7 天内到期' : '';
  return '证书签发 ' + (d.certIssuedAt ? fmtDateTime(d.certIssuedAt) : '未知') +
    ' · 到期 ' + (d.certExpiresAt ? fmtDateTime(d.certExpiresAt) : '未知') + ' ' + status;
}

const enrollTenants = [];
let enroll = null;
function closeEnroll() {
  enroll?.reset();
  enroll = null;
}
function drawDevices(ws, snap) {
  enrollTenants.splice(0, Infinity, ...snap.tenants.filter(t => t.status === 'active')
    .map(t => ({ id: t.id, name: t.username ? `${t.name} · ${t.username}` : t.name })));
  if (!enroll || !$('#device-slot')) {
    closeEnroll();
    ws.innerHTML = '<div id="device-slot"></div><div id="cli-enroll-root"></div>';
    enroll = createCliEnrollHelper({ root: $('#cli-enroll-root'), clock, admin: true, tenants: enrollTenants });
  }
  $('#device-slot').innerHTML = renderDevices(snap);
}

function renderDevices(snap) {
  const grantsByDev = new Map();
  for (const g of snap.grants) {
    if (!grantsByDev.has(g.deviceId)) grantsByDev.set(g.deviceId, []);
    grantsByDev.get(g.deviceId).push(g);
  }
  // Each exclusive device uses its own card; carrier grants are not listed.
  const owners = new Map(snap.tenants.map((t) => [t.id, t]));
  const cardEmails = new Map((snap.exclusiveAccounts || []).map((a) => [a.id, a.email]));
  const exclusiveCell = (d) => {
    const owner = owners.get(d.tenantId);
    if (owner?.userKind !== 'exclusive') return '';
    const email = cardEmails.get(d.exclusiveCurrentId);
    return `<div><span class="badge badge--brand">独享</span></div><div class="cell-sub">${email ? esc(email) : '未选择账号'}</div>`;
  };

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">设备</h2>
      </div>
      ${snap.devices.length === 0
        ? `<div class="empty"><div class="empty__title">暂无设备</div><div class="empty__desc">在客户端使用账号密码登录，或用下方命令行登记。</div></div>`
        : `<div class="table-wrap"><table class="device-table">
            <thead><tr><th>设备</th><th>状态</th><th>环境</th><th>当前授权</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const devGrants = grantsByDev.get(d.id) || [];
                const activeG = devGrants.find((x) => x.status !== 'standby') || null;
                const standbyCount = devGrants.filter((x) => x.status === 'standby').length;
                const ai = d.appInfo || {};
                const appParts = [];
                if (ai.desktopAppName) appParts.push(`${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim());
                if (ai.codexCliVersion) appParts.push(`CLI ${ai.codexCliVersion}`);
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                const stText = deviceStatusText(d);
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(formatDeviceLabel(d, snap.devices))}</div>
                    <div class="cell-sub">${esc(d.tenantName)} · ${esc(d.os || '?')}/${esc(d.arch || '?')}</div>
                  </td>
                  <td>
                    <div class="cell-status">
                      <span class="dot ${dotCls}"></span>
                      <span>${esc(stText)}</span>
                    </div>
                  </td>
                  <td data-label="环境">
                    <div class="cell-sub">${esc(certificateText(d))}</div>
                    <div class="cell-main">${appParts.length ? esc(appParts.join(' · ')) : '<span class="muted">—</span>'}</div>
                  </td>
                  <td data-label="当前授权">
                    ${exclusiveCell(d) || (activeG
                      ? `<div><span class="badge ${grantKindMeta(activeG.kind).cls}">${grantKindMeta(activeG.kind).label}</span></div><div class="cell-sub">${esc(activeG.accountLabel)}${standbyCount > 0 ? ` · +${standbyCount}` : ''}</div>`
                      : standbyCount > 0
                        ? `<span class="muted">待命 ${standbyCount} 个</span>`
                        : '<span class="muted">—</span>')}
                  </td>
                  <td>
                    <div class="row-actions">
                      ${d.status === 'active'
                        ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-dev-revoke="${esc(d.id)}">吊销</button>`
                        : '<span class="muted">已失效</span>'}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Grants Tab ---

export function renderGrants(snap) {
  const devicesById = new Map(snap.devices.map((d) => [d.id, d]));
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  return `
    <div class="panel">
      <div class="panel__head">
        <h2 class="panel__title">授权</h2>
        <button type="button" class="btn btn--primary btn--sm" data-action="open-grant">
          <svg class="icon"><use href="#i-plus"></use></svg><span>发放授权</span>
        </button>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无授权</div><button type="button" class="btn btn--primary" data-action="open-grant">发放授权</button></div>`
        : `<div class="table-wrap"><table>
            <thead><tr><th>账号 / 设备</th><th>模式 / 状态</th><th>同步</th><th>剩余</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => {
                const km = grantKindMeta(g.kind);
                const sm = grantStatusMeta(g.status);
                const acc = accsById.get(g.accountId);
                const targetGen = acc ? acc.generation : 0;
                const synced = targetGen > 0 && g.lastAckGeneration >= targetGen;
                return `<tr>
                  <td>
                    <div class="cell-main">${esc(g.accountLabel)}</div>
                    <div class="cell-sub">${esc(g.tenantName)}</div>
                    <div class="cell-main cell-status">
                      <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                      <span>${esc(formatDeviceLabel(devicesById.get(g.deviceId) || { id: g.deviceId, name: g.deviceName }, snap.devices, { dangerous: true }))}</span>
                    </div>
                  </td>
                  <td>
                    <div class="cell-badges">
                      <span class="badge ${km.cls}">${km.label}</span>
                      <span class="badge ${sm.cls}">${esc(sm.label)}</span>
                    </div>
                  </td>
                  <td class="mono">
                    <div>#${g.lastAckGeneration} / #${targetGen || '?'}</div>
                    <div class="cell-sub">${g.status === 'standby' ? '待命' : synced ? '已同步' : '同步中'}</div>
                  </td>
                  <td class="num">
                    <div>${esc(fmtRemaining(g.endsAt, clock.now()))}</div>
                    <div class="cell-sub">${esc(fmtDateTime(g.endsAt))}</div>
                  </td>
                  <td>
                    <div class="row-actions">
                      ${g.kind === 'share'
                        ? `<button type="button" class="btn btn--sm" data-grant-rotate="${esc(g.id)}">换号</button>
                           <button type="button" class="btn btn--ghost-danger btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="share">收回</button>`
                        : `<button type="button" class="btn btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="lease" data-grant-hosting="${(devicesById.get(g.deviceId)?.hosting ?? g.deviceOnline) ? '1' : '0'}">${g.status === 'returning' ? '催还 / 强收' : '归还'}</button>`}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </div>
  `;
}

// --- Audit & Token Events Tab ---

const pageSize = 50;
export function pageQuery(filters) {
  const { q = '', status, kind, tenantId, offset = 0 } = filters;
  return { q: q.trim(), tenantId, status, kind, limit: pageSize, offset };
}
function pager(total, offset) {
  return `<div class="pager"><span role="status">共 ${total} 条 · 第 ${1 + Math.floor(offset / pageSize)} 页</span>
    <button class="btn btn--sm" data-page="-1" ${offset ? '' : 'disabled'}>上一页</button>
    <button class="btn btn--sm" data-page="1" ${offset + pageSize >= total ? 'disabled' : ''}>下一页</button></div>`;
}
function tenantFilter(id, value) {
  return `<select class="select" id="${id}" aria-label="筛选用户"><option value="">全部用户</option>
    ${state.snap.tenants.map(t => `<option value="${esc(t.id)}" ${t.id === value ? 'selected' : ''}>${esc(t.name)} · ${esc(t.username || t.id)}</option>`).join('')}</select>`;
}
export function historyFilters(tab) {
  return draft('history:' + tab, { offset: 0 });
}

export function movePage(event, filters, load) {
  const button = event.target.closest('[data-page]');
  if (!button || button.disabled) return false;
  const enabled = [...button.closest('.pager').querySelectorAll('button')].filter(btn => !btn.disabled);
  for (const btn of enabled) btn.disabled = true;
  const previous = filters.offset;
  filters.offset = Math.max(0, filters.offset + Number(button.dataset.page) * pageSize);
  Promise.resolve(load()).then(loaded => {
    if (loaded !== false || !button.isConnected) return;
    filters.offset = previous;
    for (const btn of enabled) btn.disabled = false;
  });
  return true;
}

function renderAudit(snap) {
  if (!$('#audit-table-slot')) {
    $('#workspace').innerHTML = `
      <div class="panel">
        <div class="panel__head">
          <div class="toolbar">
            <div class="segmented" id="audit-filters"></div>
            ${tenantFilter('audit-tenant', historyFilters(state.auditSubTab).tenantId)}
            <select class="select" id="audit-status" aria-label="换号状态">${options({'':'全部状态',pending:'待审批',approved:'已批准',auto_approved:'自动换号',rejected:'已驳回',failed:'失败'})}</select>
            <input type="search" class="input input--search" id="audit-search" placeholder="搜索日志…" value="${esc(state.auditSearch)}">
          </div>
        </div>
        <div id="audit-table-slot"></div>
      </div>
    `;
  }
  const filters = historyFilters(state.auditSubTab);
  const tenant = $('#audit-tenant');
  tenant.value = filters.tenantId || '';
  tenant.hidden = state.auditSubTab === 'token';
  const status = $('#audit-status');
  status.hidden = state.auditSubTab !== 'swaps';
  status.value = filters.status || '';
  status.onchange = () => {
    filters.status = status.value;
    filters.offset = 0;
    renderAuditTable(state.snap);
  };
  tenant.onchange = () => {
    filters.tenantId = tenant.value;
    filters.offset = 0;
    renderAuditTable(state.snap);
  };
  $('#audit-table-slot').onclick = e => movePage(e, filters, () => renderAuditTable(state.snap));
  $('#audit-filters').innerHTML = `
    ${snap.role === 'platform' ? `<button type="button" class="segmented__item ${state.auditSubTab === 'token' ? 'is-active' : ''}" data-audit-sub="token">Token 历史</button>` : ''}
    <button type="button" class="segmented__item ${state.auditSubTab === 'audit' ? 'is-active' : ''}" data-audit-sub="audit">审计历史</button>
    <button type="button" class="segmented__item ${state.auditSubTab === 'swaps' ? 'is-active' : ''}" data-audit-sub="swaps">换号记录</button>
  `;
  renderAuditTable(snap);
}

async function renderAuditTable(snap) {
  const slot = $('#audit-table-slot');
  const task = historyRequests.next(state.auditSubTab);
  const tab = state.auditSubTab;
  const filters = historyFilters(tab);
  const q = state.auditSearch.trim();
  const search = tab === 'audit' ? auditQuery(q, snap.tenants) : q;
  const list = { token: api.listTokenEvents, swaps: api.listSwapRequests, audit: api.listAuditLogs }[tab];
  let page;
  try {
    page = await list(pageQuery({ ...filters, q: search }), task);
  } catch (err) {
    if (historyRequests.isCurrent(task)) slot.textContent = err.message;
    return;
  }
  if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
  if (filters.offset && filters.offset >= page.total) {
    filters.offset = Math.max(0, Math.ceil(page.total / pageSize) - 1) * pageSize;
    return renderAuditTable(snap);
  }
  const items = page.items;
  let bodyHTML = '';
  if (tab === 'token') {
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap"><table>
          <thead><tr><th>账号</th><th>时间</th><th>代际</th><th>来源</th><th>事件</th><th>详情</th></tr></thead>
          <tbody>
            ${items.map((ev) => `<tr>
              <td class="cell-main">${esc(ev.accountLabel || ev.accountId)}</td>
              <td class="num muted">${esc(fmtDateTime(ev.at))}</td>
              <td class="mono">#${ev.generation}</td>
              <td class="mono muted">${esc(ev.source)}</td>
              <td><span class="badge ${ev.kind === 'error' || ev.kind === 'revoke' ? 'badge--danger' : 'badge--neutral'}">${esc(eventKindLabel(ev.kind))}</span></td>
              <td>${esc(ev.detail)}</td>
            </tr>`).join('')}
          </tbody>
        </table></div>`;
  } else {
    if (state.auditSubTab === 'swaps') {
      const rows = items.map(r => `<tr><td>${esc(r.id)}<div class="cell-sub">${esc(r.tenantName || r.tenantId)}</div></td>
        <td>${esc(fmtDateTime(r.createdAt))}</td><td>${esc(swapStatusMeta(r.status).label)}</td>
        <td>${esc(auditActor(r.reviewedBy) || '—')}<div class="cell-sub">${esc(fmtDateTime(r.resolvedAt))}</div></td>
        <td>${esc(r.reason)}<div class="cell-sub">${esc(r.resolutionNote)}</div>
        ${r.probeDetail ? `<details><summary>探测记录</summary>${esc(r.probeDetail)}</details>` : ''}</td></tr>`).join('');
      preserveView(() => {
        slot.innerHTML = `<div class="table-wrap"><table><thead><tr><th>申请 / 用户</th><th>申请时间</th><th>状态</th>
          <th>审核人 / 时间</th><th>说明</th></tr></thead><tbody>${rows}</tbody></table></div>` + pager(page.total, filters.offset);
      });
      return;
    }
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap"><table>
          <thead><tr><th>目标</th><th>时间</th><th>操作者</th><th>动作</th><th>详情</th></tr></thead>
          <tbody>
            ${items.map((l) => `<tr>
              <td class="mono muted">${esc(l.targetType)} ${esc(l.targetId)}</td>
              <td class="num muted">${esc(fmtDateTime(l.at))}</td>
              <td>${esc(auditActor(l.actor))}</td>
              <td class="cell-main">${esc(auditAction(l.action))}</td>
              <td class="review-copy">${esc(l.detail)}</td>
            </tr>`).join('')}
          </tbody>
        </table></div>`;
  }
  preserveView(() => { slot.innerHTML = bodyHTML + pager(page.total, filters.offset); });
}

// --- Modals ---

function pollDeviceFlow(flowId, box, showErr, onComplete, onProgress) {
  state.activeDeviceFlowId = flowId;
  state.deviceFlowController = new AbortController();
  const { signal } = state.deviceFlowController;
  let failures = 0;
  async function poll() {
    try {
      const result = await api.pollDeviceLogin(flowId, { signal });
      if (signal.aborted) return;
      failures = 0;
      if (result.status === 'completed') {
        stopDeviceFlowPoll(false);
        await onComplete(result);
        return;
      }
      onProgress?.(result);
      if (result.status === 'failed' || result.status === 'cancelled') {
        stopDeviceFlowPoll(false);
        box.replaceChildren();
        showErr(result.error || '设备码登录已终止');
        return;
      }
    } catch (err) {
      if (signal.aborted) return;
      // A missing flow will not come back: it expired or the server restarted.
      if (err.status === 404) {
        stopDeviceFlowPoll(false);
        box.replaceChildren();
        showErr('服务端已没有这次授权的记录。请先核对账号列表，确认未接入后再重新获取设备码。', true);
        return;
      }
      if (++failures >= 3) {
        stopDeviceFlowPoll(false);
        // Ask to cancel, then offer a new code only if this one is over.
        const outcome = await api.cancelDeviceLogin(flowId).then(cancelOutcome, () => null);
        box.replaceChildren();
        const over = !!(outcome?.cancelled || outcome?.ended);
        showErr(over ? '连续 3 次检查授权状态失败，本次授权已取消，请重新获取设备码。'
          : '无法确认授权结果，账号可能已经接入。请先核对账号列表，确认没有后再重新获取设备码。', !over);
        return;
      }
    }
    state.deviceFlowTimer = setTimeout(poll, 3000);
  }
  state.deviceFlowTimer = setTimeout(poll, 3000);
}

function chooseAccountPurpose() {
  openModal('添加账号 · 选择用途', `<div class="form-stack">
    <button type="button" class="btn btn--lg" id="add-exclusive">独享账号（一人独占，可多号）</button>
    <button type="button" class="btn btn--lg" id="add-pool">号池账号（A 共享 / 单设备租用）</button>
  </div>`);
  if (!window.isSecureContext || location.protocol !== 'https:') {
    $('#add-exclusive').disabled = true;
    $('#add-exclusive').textContent = '独享录入须通过 HTTPS 访问';
  }
  $('#add-exclusive').onclick = () => { closeModal(); exclusive.add(); };
  $('#add-pool').onclick = () => openOnboardingModal();
}

function openOnboardingModal(reauthAccount = null) {
  let method = 'device'; // device | pkce | import
  let dispatchMode = reauthAccount?.dispatchMode === 'lease' ? 'lease' : 'share';
  let stopCountdown = () => {};
  const isReauth = Boolean(reauthAccount);
  const importDraft = { payload: '', force: true };

  openModal(
    isReauth ? `重新登录 · ${accountName(reauthAccount)}` : '添加号池账号',
    `
      <div class="form-stack">
        ${isReauth ? `<div class="banner banner--info"><div class="banner__body">重登后将恢复为空闲状态并作废旧凭据。</div></div>` : ''}
        <div class="segmented" id="onboard-tabs">
          <button type="button" class="segmented__item is-active" aria-pressed="true" data-m="device">设备码</button>
          <button type="button" class="segmented__item" aria-pressed="false" data-m="pkce">回调 URL</button>
          <button type="button" class="segmented__item" aria-pressed="false" data-m="import">导入 JSON</button>
        </div>

        <fieldset class="form-stack fieldset-plain" id="ob-config">
          <div class="field">
            <span class="field__label">分发模式</span>
            <div class="segmented" id="ob-dispatch">
              <button type="button" class="segmented__item ${dispatchMode === 'share' ? 'is-active' : ''}" aria-pressed="${dispatchMode === 'share'}" data-dm="share">A 共享</button>
              <button type="button" class="segmented__item ${dispatchMode === 'lease' ? 'is-active' : ''}" aria-pressed="${dispatchMode === 'lease'}" data-dm="lease">单设备租用</button>
            </div>
          </div>

          <div class="field">
            <label class="field__label" for="ob-label">备注</label>
            <input id="ob-label" class="input" ${isReauth ? '' : 'maxlength="64"'} value="${esc(reauthAccount?.label || '')}" placeholder="留空使用邮箱">
          </div>

          <div class="field">
            <label class="field__label" for="ob-proxy">出口代理（可选）</label>
            <input id="ob-proxy" class="input mono" value="${esc(reauthAccount?.proxyUrl || '')}" placeholder="http://... 或 socks5://...">
          </div>
        </fieldset>
        <div class="field__hint" id="ob-locked" hidden>以上设置已用于本次授权。如需修改，请先取消或弃用当前授权。</div>

        <div id="ob-stage"></div>
        <div id="ob-err" class="form-error" role="alert" hidden></div>
      </div>
    `,
    `<button type="button" class="btn" id="ob-close">关闭</button>`,
    { onClose: () => stopCountdown() },
  );

  const stage = $('#ob-stage');
  const errEl = $('#ob-err');
  const config = $('#ob-config');
  const tabs = $('#onboard-tabs');
  const showErr = (msg) => {
    errEl.textContent = msg;
    errEl.hidden = false;
  };
  const live = () => stage.isConnected;
  // The server keeps the settings sent when a flow started. Lock them so the
  // form always shows what will be saved.
  function lockConfig(locked) {
    config.disabled = locked;
    for (const tab of tabs.querySelectorAll('[data-m]')) tab.disabled = locked;
    $('#ob-locked').hidden = !locked;
  }
  // Submissions that write cannot be abandoned midway.
  function lockAll(locked) {
    setModalLocked(locked);
    lockConfig(locked);
    $('#ob-close').disabled = locked;
  }
  function select(group, attr, value) {
    for (const el of group.querySelectorAll(`[data-${attr}]`)) {
      const on = el.dataset[attr] === value;
      el.classList.toggle('is-active', on);
      el.setAttribute('aria-pressed', String(on));
    }
  }
  const commonPayload = () => ({
    label: $('#ob-label').value.trim(),
    proxyUrl: $('#ob-proxy').value.trim(),
    dispatchMode,
    reauthAccountId: reauthAccount ? reauthAccount.id : '',
  });
  async function finished(result) {
    if (!live()) return;
    setModalLocked(false);
    closeModal();
    toast(`已接入 ${result.email || result.accountId}`, 'success');
    await refreshState(true);
  }

  $('#ob-close').addEventListener('click', closeModal);
  $('#ob-dispatch').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-dm]');
    if (!btn) return;
    dispatchMode = btn.dataset.dm;
    select(e.currentTarget, 'dm', dispatchMode);
  });
  tabs.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-m]');
    if (!btn || btn.dataset.m === method) return;
    method = btn.dataset.m;
    select(tabs, 'm', method);
    renderStage();
  });

  function renderStage() {
    stopCountdown();
    errEl.hidden = true;
    lockConfig(false);
    ({ device: renderDevice, pkce: renderPKCE, import: renderImport })[method]();
  }

  // --- Device code
  function renderDevice(again = false, unsure = false) {
    stage.innerHTML = `<button type="button" class="btn ${unsure ? '' : 'btn--primary'}" id="btn-start-device">${unsure ? '已核对未接入，重新获取设备码' : again ? '重新获取设备码' : '获取设备码'}</button>`;
    $('#btn-start-device').onclick = startDevice;
  }
  async function startDevice(ev) {
    const btn = ev.currentTarget;
    errEl.hidden = true;
    setBusy(btn, true, '获取中…');
    lockConfig(true);
    const failed = (message, unsure = false) => {
      if (!live()) return;
      stopCountdown();
      lockConfig(false);
      renderDevice(true, unsure);
      showErr(message);
      if (unsure) refreshState(true);
    };
    let res;
    try {
      res = await api.startDeviceLogin(commonPayload());
    } catch (err) {
      failed(err.message);
      return;
    }
    const url = safeOAuthURL(res.verificationUrl);
    if (!live() || !url) {
      cancelDeviceFlow(res.flowId);
      failed('验证地址不受信任');
      return;
    }
    stage.innerHTML = `<div class="form-stack" id="device-flow-box">
      <div class="highlight-code">
        <div>
          <div class="field__hint">设备码 · <span id="ob-deadline"></span></div>
          <div class="highlight-code__val">${esc(res.userCode)}</div>
        </div>
        <button type="button" class="btn btn--sm" id="btn-copy-uc">复制</button>
      </div>
      <div class="toolbar">
        <a class="btn btn--primary" href="${esc(url)}" target="_blank" rel="noopener noreferrer">打开验证页</a>
        <button type="button" class="btn btn--ghost-danger btn--sm" id="btn-cancel-device">取消授权</button>
      </div>
      <div class="field__hint" id="device-poll-status" role="status">等待授权…</div>
    </div>`;
    const box = $('#device-flow-box');
    const status = $('#device-poll-status');
    const cancelBtn = $('#btn-cancel-device');
    stopCountdown = startCountdown($('#ob-deadline'), res.expiresAt, clock);
    $('#btn-copy-uc').onclick = async () => {
      if (await copyText(res.userCode)) toast('已复制', 'success');
      else toast('复制失败，请手动选择设备码', 'error');
    };
    // Keep polling until the server confirms. It may already be saving.
    cancelBtn.onclick = async () => {
      setBusy(cancelBtn, true, '取消中…');
      try {
        const outcome = cancelOutcome(await api.cancelDeviceLogin(res.flowId));
        if (!box.isConnected) return;
        if (outcome.cancelled) {
          stopDeviceFlowPoll(false);
          failed('');
          errEl.hidden = true;
          toast(outcome.message);
          return;
        }
        status.textContent = outcome.message;
      } catch (err) {
        if (box.isConnected) status.textContent = `未能确认是否已取消：${err.message}`;
      }
      setBusy(cancelBtn, false);
    };
    pollDeviceFlow(res.flowId, box, failed, finished, (result) => {
      if (!box.isConnected) return;
      status.textContent = deviceFlowText(result);
      cancelBtn.hidden = result.canCancel === false;
    });
  }

  // --- Callback URL
  function renderPKCE(again = false) {
    stage.innerHTML = `<button type="button" class="btn btn--primary" id="btn-start-pkce">${again ? '重新生成授权链接' : '生成授权链接'}</button>`;
    $('#btn-start-pkce').onclick = startPKCE;
  }
  async function startPKCE(ev) {
    errEl.hidden = true;
    setBusy(ev.currentTarget, true, '生成中…');
    lockConfig(true);
    const ended = (message) => {
      if (!live()) return;
      stopCountdown();
      lockAll(false);
      renderPKCE(true);
      if (message) showErr(message);
    };
    let res;
    try {
      res = await api.startPKCE(commonPayload());
    } catch (err) {
      ended(err.message);
      return;
    }
    if (!live()) return;
    const url = safeOAuthURL(res.authorizeUrl);
    if (!url) {
      ended('授权地址不受信任');
      return;
    }
    stage.innerHTML = `<form class="form-stack" id="pkce-box">
      <div class="toolbar">
        <a class="btn btn--primary btn--sm" href="${esc(url)}" target="_blank" rel="noopener noreferrer">打开授权页</a>
        <button type="button" class="btn btn--sm" id="btn-copy-auth-url">复制链接</button>
        <span class="field__hint">链接 <span id="ob-deadline"></span></span>
      </div>
      <div class="field">
        <label class="field__label" for="pkce-callback">回调地址</label>
        <input id="pkce-callback" class="input mono" autocomplete="off" placeholder="http://localhost:1455/auth/callback?code=...&state=...">
      </div>
      <div class="toolbar">
        <button type="submit" class="btn btn--primary" id="btn-complete-pkce">提交</button>
        <button type="button" class="btn btn--sm" id="btn-drop-pkce">弃用此链接</button>
      </div>
    </form>`;
    const input = $('#pkce-callback');
    const submit = $('#btn-complete-pkce');
    let submitting = false;
    $('#btn-copy-auth-url').onclick = async () => {
      if (await copyText(url)) toast('已复制', 'success');
      else toast('复制失败，请右键复制“打开授权页”的链接', 'error');
    };
    $('#btn-drop-pkce').onclick = () => ended('');
    $('#pkce-box').onsubmit = async (e) => {
      e.preventDefault();
      if (submitting) return;
      errEl.hidden = true;
      const callbackUrl = input.value.trim();
      if (!callbackUrl) {
        showErr('请粘贴完整回调地址');
        input.focus();
        return;
      }
      submitting = true;
      setBusy(submit, true, '提交中…');
      input.disabled = $('#btn-drop-pkce').disabled = true;
      lockAll(true);
      try {
        await finished(await api.completePKCE({ flowId: res.flowId, callbackUrl }, { timeoutMs: 60000 }));
      } catch (err) {
        if (!live()) return;
        const failure = pkceFailure(err);
        if (!failure.retry) {
          ended(failure.message);
          if (failure.uncertain) await refreshState(true);
          return;
        }
        submitting = false;
        setModalLocked(false);
        $('#ob-close').disabled = false;
        input.disabled = $('#btn-drop-pkce').disabled = false;
        setBusy(submit, false);
        showErr(failure.message);
        input.focus();
      }
    };
    // Last, because a link that has already expired replaces this form.
    stopCountdown = startCountdown($('#ob-deadline'), res.expiresAt, clock, () => {
      if (!submitting) ended('授权链接已过期，请重新生成。');
    });
  }

  // --- Import. The draft outlives a switch to another method.
  function renderImport() {
    stage.innerHTML = `
      <form class="form-stack" id="import-form">
        <div class="field">
          <div class="toolbar">
            <label class="field__label" for="imp-payload">凭据 JSON</label>
            <button type="button" class="btn btn--sm" id="imp-pick">选择文件</button>
            <input type="file" id="imp-file" accept=".json,application/json" hidden>
          </div>
          <textarea id="imp-payload" class="textarea" spellcheck="false" placeholder='{"auth_mode":"chatgpt","tokens":{"access_token":"...","refresh_token":"...","id_token":"..."}}'></textarea>
        </div>
        <label class="checkbox-row">
          <input type="checkbox" id="imp-force">
          <span>导入后立即刷新（使旧端失效）</span>
        </label>
        <span class="field__hint">仅含 access token 的凭据没有可轮换的 refresh token，会跳过刷新，其他端不受影响。</span>
        <div><button type="submit" class="btn btn--primary" id="btn-submit-import">导入</button></div>
      </form>`;
    const text = $('#imp-payload');
    const force = $('#imp-force');
    text.value = importDraft.payload;
    force.checked = importDraft.force;
    text.oninput = () => { importDraft.payload = text.value; };
    force.onchange = () => { importDraft.force = force.checked; };
    $('#imp-pick').onclick = () => $('#imp-file').click();
    $('#imp-file').onchange = async (e) => {
      const file = e.target.files?.[0];
      e.target.value = '';
      if (!file) return;
      try {
        const content = await file.text();
        if (!text.isConnected) return;
        text.value = importDraft.payload = content;
        errEl.hidden = true;
      } catch {
        if (text.isConnected) showErr('无法读取该文件，原有内容未改动。');
      }
    };
    $('#import-form').onsubmit = submitImport;
  }

  async function submitImport(e) {
    e.preventDefault();
    const btn = $('#btn-submit-import');
    if (btn.disabled) return;
    errEl.hidden = true;
    const payload = importDraft.payload.trim();
    if (!payload) {
      showErr('请输入有效 JSON');
      return;
    }
    for (const el of e.currentTarget.elements) el.disabled = true;
    setBusy(btn, true, '导入中…');
    await sendImport({ ...commonPayload(), clientBatchId: newBatchId(), forceRefresh: importDraft.force, payload });
  }

  // The server runs each batch ID once and answers a repeat with the stored
  // result, so the same request can be sent again after a lost reply.
  async function sendImport(request) {
    lockAll(true);
    let outcome, failure;
    try {
      outcome = importOutcome(await api.importAccounts(request, { timeoutMs: 120000 }));
    } catch (err) {
      if (err.status === 401) return;
      outcome = importOutcome(err);
      failure = err;
    }
    if (!live()) return;
    if (!outcome && failure && failure.status >= 400 && failure.status < 500 && failure.status !== 408) {
      // Rejected before any entry was processed.
      lockAll(false);
      renderImport();
      showErr(failure.message);
      return;
    }
    if (outcome) await showImport(outcome, request);
    else renderUnknownImport(request);
  }

  // The connection was lost. Entries may already be saved, so the form stays
  // closed until the server's receipt is known.
  function renderUnknownImport(request) {
    lockAll(false);
    lockConfig(true);
    $('#ob-locked').hidden = true;
    stage.innerHTML = `<div class="form-stack">
      <div class="banner banner--danger"><div class="banner__body">导入结果待核对。部分凭据可能已经写入，请先查询结果，不要重复导入。</div></div>
      <div class="field__hint">批次号 <span class="mono">${esc(request.clientBatchId)}</span></div>
      <div class="toolbar"><button type="button" class="btn btn--primary" id="imp-verify">查询导入结果</button></div>
      <div class="field__hint" role="status" id="imp-verify-status"></div></div>`;
    const btn = $('#imp-verify');
    btn.onclick = async () => {
      setBusy(btn, true, '查询中…');
      try {
        const receipt = importOutcome(await api.getImportReceipt(request.clientBatchId));
        if (btn.isConnected) await showImport(receipt, request);
      } catch (err) {
        if (!btn.isConnected) return;
        setBusy(btn, false);
        if (err.status !== 404) {
          $('#imp-verify-status').textContent = err.message;
          return;
        }
        $('#imp-verify-status').textContent = '暂未查到这个批次，原请求可能仍在途中。可以稍后再查，或用同一批次号重新提交，服务端不会重复导入。';
        if (!$('#imp-resend')) {
          btn.insertAdjacentHTML('afterend', '<button type="button" class="btn" id="imp-resend">重新提交同一批次</button>');
          $('#imp-resend').onclick = (e) => {
            btn.disabled = true;
            setBusy(e.currentTarget, true, '提交中…');
            sendImport(request);
          };
        }
      }
    };
    btn.focus();
  }

  async function showImport(outcome, request) {
    await refreshState(true);
    if (!live()) return;
    const accounts = new Map((state.snap?.accounts || []).map(a => [a.id, a]));
    const labels = { committed: '已导入', failed: '失败', unknown: '未处理', interrupted: '待核对' };
    const rows = outcome.items.map((it) => {
      const account = accounts.get(it.accountId);
      const notes = [account ? accountName(account) : it.detail || it.accountId || ''];
      if (it.status === 'committed' && account && !account.hasRefreshToken) {
        notes.push(request.forceRefresh ? '仅 AT，未执行刷新' : '仅 AT');
      }
      const tone = { committed: 'success', failed: 'danger' }[it.status] || 'warn';
      return `<tr><td class="num">${it.index}</td>
        <td><span class="badge badge--${tone}">${labels[it.status] || '处理中'}</span></td>
        <td>${esc(notes.filter(Boolean).join(' · ') || '—')}</td></tr>`;
    });
    const left = outcome.items.filter(it => ['failed', 'unknown'].includes(it.status)).map(it => it.index);
    let retry = '';
    if (outcome.settled && left.length) {
      try { retry = keepEntries(request.payload, left, outcome.items.length); } catch { /* offer no retry unless the remaining entries are certain */ }
    }
    if (outcome.committed === outcome.items.length) importDraft.payload = '';
    lockAll(false);
    lockConfig(true);
    $('#ob-locked').hidden = true;
    errEl.hidden = true;
    stage.innerHTML = `<div class="form-stack">
      <strong id="imp-summary" tabindex="-1">${esc(importSummary(outcome))}</strong>
      <div class="table-wrap import-results"><table><thead><tr><th>序号</th><th>结果</th><th>账号 / 原因</th></tr></thead>
        <tbody>${rows.join('')}</tbody></table></div>
      <div class="toolbar">
        ${outcome.settled ? '' : '<button type="button" class="btn btn--primary" id="imp-refresh">刷新结果</button>'}
        ${retry ? '<button type="button" class="btn" id="imp-retry">仅保留未导入项并返回</button>' : ''}
      </div></div>`;
    if ($('#imp-refresh')) $('#imp-refresh').onclick = () => {
      renderUnknownImport(request);
      $('#imp-verify').click();
    };
    if ($('#imp-retry')) $('#imp-retry').onclick = () => {
      importDraft.payload = retry;
      renderStage();
      $('#imp-payload').focus();
    };
    $('#imp-summary').focus();
  }

  renderStage();
}

function openEditAccountModal(acc) {
  const pools = state.snap.pools || [];
  const selected = new Set(acc.poolIds || []);
  // Only highlight a stored mode; an unclassified account must not look like A.
  let dispatchMode = acc.dispatchMode === 'lease' || acc.dispatchMode === 'share' ? acc.dispatchMode : '';
  const modeLocked = acc.activeGrants > 0;
  openModal(
    `编辑 · ${acc.label}`,
    `
      <form id="edit-acc-form" class="form-stack">
        <div class="field">
          <span class="field__label">分发模式</span>
          <div class="segmented" id="ea-dispatch">
            <button type="button" class="segmented__item ${dispatchMode === 'share' ? 'is-active' : ''}" data-dm="share" ${modeLocked ? 'disabled' : ''}>A 共享</button>
            <button type="button" class="segmented__item ${dispatchMode === 'lease' ? 'is-active' : ''}" data-dm="lease" ${modeLocked ? 'disabled' : ''}>单设备租用</button>
          </div>
          ${modeLocked ? '<span class="field__hint">收回当前授权后可切换模式</span>' : ''}
        </div>
        <div class="field">
          <label class="field__label" for="ea-label">备注</label>
          <input id="ea-label" class="input" required value="${esc(acc.label)}">
        </div>
        <div class="field">
          <label class="field__label" for="ea-proxy">出口代理（可选）</label>
          <input id="ea-proxy" class="input mono" value="${esc(acc.proxyUrl || '')}" placeholder="留空直连">
        </div>
        <div class="field">
          <span class="field__label">账号池</span>
          <span class="field__hint">${esc(pools.filter(p => selected.has(p.id)).map(p => p.name).join('、') || '无')}。请在「账号池」编辑成员并预演授权影响。</span>
        </div>
      </form>
    `,
    `<button type="button" class="btn" id="ea-cancel">取消</button>
     <button type="submit" form="edit-acc-form" class="btn btn--primary" id="ea-save">保存</button>`
  );
  $('#ea-cancel').addEventListener('click', closeModal);
  if (!modeLocked) {
    $('#ea-dispatch').addEventListener('click', (e) => {
      const btn = e.target.closest('[data-dm]');
      if (!btn || btn.dataset.dm === dispatchMode) return;
      dispatchMode = btn.dataset.dm;
      for (const el of e.currentTarget.querySelectorAll('[data-dm]')) {
        el.classList.toggle('is-active', el === btn);
      }
    });
  }
  $('#edit-acc-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const label = $('#ea-label').value.trim();
    if (label !== acc.label && (![...label].length || [...label].length > 64)) {
      return dialogs.announce('备注应为 1 至 64 个字符。');
    }
    const payload = {
      label, proxyUrl: $('#ea-proxy').value.trim(),
      dispatchMode: modeLocked ? (acc.dispatchMode || '') : dispatchMode,
    };
    await saveModal(() => api.updateAccount(acc.id, payload), '已保存 ' + accountSummary(acc));
  });
}

const SWAP_TRIGGERS = [
  ['banned', '封禁/停用'],
  ['auth_invalid', '凭据失效'],
  ['downgraded', '会员降级'],
  ['rate_limited', '限流耗尽'],
];

function openTenantModal(existing = null) {
  const pools = state.snap.pools || [];
  const accounts = state.snap.accounts || [];
  let userKind = initialUserKind(existing);
  let mode = existing?.accessMode || 'pool_free';
  const triggers = new Set(existing ? (existing.swapAutoTriggers || []) : ['banned', 'auth_invalid', 'downgraded']);
  const swapPolicy = existing?.swapPolicy === 'auto' ? 'auto' : 'manual';
  // Every current binding, including expired ones, keyed by pool id.
  const self = !!existing && existing.id === (state.snap.selfTenantId || state.snap.tenantId);
  const blockers = migrationWarnings(existing, state.snap.grants, clock.now());
  const bound = new Map(((existing && existing.pools) || []).map((b) => [b.poolId, b]));
  const poolRow = (p) => {
    const b = bound.get(p.id);
    const expired = Boolean(b && (b.expired || fmtPoolExpiry(b.expiresAt).expired));
    return `<div class="pool-expiry-row ${b ? 'is-checked' : ''}" data-pool-row="${esc(p.id)}">
      <label class="checkbox-row pool-expiry-row__name">
        <input type="checkbox" name="poolIds" value="${esc(p.id)}" ${b ? 'checked' : ''}>
        <span>${esc(p.name)}</span>
        ${expired ? '<span class="badge badge--danger">已过期</span>' : ''}
      </label>
      <input type="date" class="input pool-expiry-row__date" data-pool-exp="${esc(p.id)}" aria-label="${esc(p.name)} 到期日（留空永久）"
        value="${esc(b ? fmtDate(b.expiresAt) : '')}" ${b ? '' : 'disabled'}>
    </div>`;
  };
  openModal(
    existing ? `编辑 · ${existing.name}` : '新建用户',
    `
      <form id="tenant-form" class="form-stack">
        <p class="field__hint">${existing ? esc(existing.id) : '本页新建默认个人独享，API 省略用户类型时默认号池。'} 管理员不能获配独享卡。修改密码将退出原有会话。</p>
        ${self ? '<p>正在编辑本人。停用或取消管理员须由其他管理员操作。</p>' : ''}
        <div id="tf-migration" role="status" class="review-copy" hidden></div>
        <div class="segmented segmented--fill" id="tf-kind" role="group" aria-label="用户类型">
          <button type="button" class="segmented__item" data-kind="exclusive">个人独享</button>
          <button type="button" class="segmented__item" data-kind="pool">号池模式</button>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-name">名称</label>
            <input id="tf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="用户名称">
          </div>
          <div class="field" data-fields="pool">
            <label class="field__label" for="tf-plan">套餐</label>
            <input id="tf-plan" class="input" value="${esc(existing ? existing.planName : 'Team Pro')}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-user">登录账号</label>
            <input id="tf-user" class="input" ${!existing || existing.username ? 'required' : ''} autocomplete="off" spellcheck="false" value="${esc(existing ? (existing.username || '') : '')}" placeholder="客户端与门户共用">
          </div>
          <div class="field">
            <label class="field__label" for="tf-pass">${existing && existing.hasPassword ? '重置密码' : '密码（6–128 字节）'}</label>
            <input id="tf-pass" class="input" type="password" ${existing ? '' : 'required'} autocomplete="new-password" placeholder="${existing && existing.hasPassword ? '留空不修改' : '输入密码'}">
          </div>
        </div>
        <div class="form-grid">
          <div class="field">
            <label class="field__label" for="tf-dev">设备上限</label>
            <input id="tf-dev" required class="input num" type="number" min="1" value="${esc(existing ? existing.maxDevices : 10)}">
          </div>
          ${existing ? `
          <div class="field">
            <label class="field__label" for="tf-status">状态</label>
            <select id="tf-status" ${self ? 'disabled' : ''} class="select">
              <option value="active" ${existing.status === 'active' ? 'selected' : ''}>正常</option>
              <option value="suspended" ${existing.status === 'suspended' ? 'selected' : ''}>暂停</option>
            </select>
          </div>` : ''}
        </div>
        <div class="field">
          <label class="checkbox-row">
            <input type="checkbox" id="tf-admin" ${self ? 'disabled' : ''} ${existing?.isAdmin ? 'checked' : ''}>
            <span>同时具备平台管理员权限</span>
          </label>
          <span class="field__hint">网页登录后进入管理控制台；桌面客户端始终按普通用户授权。</span>
        </div>
        <label class="checkbox-row" data-fields="exclusive">
          <input type="checkbox" role="switch" id="tf-auto-switch" ${existing?.exclusiveAutoSwitch ? 'checked' : ''}>
          <span>额度用完自动切换下一个账号</span>
        </label>
        <div class="field" data-fields="pool">
          <span class="field__label">号池策略</span>
          <div class="segmented" id="tf-mode" role="group" aria-label="号池策略">
            <button type="button" class="segmented__item" data-mode="pool_free">自选号池</button>
            <button type="button" class="segmented__item" data-mode="pool_managed">托管号池</button>
          </div>
          <details class="tenant-advanced" ${mode === 'single' ? 'open' : ''}>
            <summary>高级</summary>
            <label class="checkbox-row"><input type="checkbox" id="tf-fixed">固定单账号（旧模式）</label>
            <span class="field__hint">同一账号可能被多人同时使用，建议改用个人独享</span>
          </details>
        </div>
        <div class="field" data-fields="single">
          <label class="field__label" for="tf-single">账号</label>
          <select id="tf-single" class="select">
            <option value="">选择账号</option>
            ${accounts.map((a) => `<option value="${esc(a.id)}" ${existing?.singleAccountId === a.id ? 'selected' : ''}>${esc(a.label)} · ${esc(a.dispatchMode ? dispatchModeMeta(a.dispatchMode).label : (fmtPlan(a.planType) || a.mode))}</option>`).join('')}
          </select>
        </div>
        <div class="field" data-fields="bindings">
          <span class="field__label">账号池与有效期</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池</span>'
            : `<div class="pool-expiry-list">${pools.map(poolRow).join('')}</div>
               <span class="field__hint">用户账号长期有效；每个号池单独设置到期日，留空为永久。修改已过期号池的日期即可续期。</span>`}
        </div>
        <div class="form-stack" data-fields="managed">
          <div class="field">
            <label class="field__label" for="tf-policy">换号策略</label>
            <select id="tf-policy" class="select">
              <option value="manual" ${swapPolicy === 'manual' ? 'selected' : ''}>管理员审批</option>
              <option value="auto" ${swapPolicy === 'auto' ? 'selected' : ''}>异常自动换号</option>
            </select>
          </div>
          <div class="field">
            <span class="field__label">自动换号触发</span>
            <div class="check-list">
              ${SWAP_TRIGGERS.map(([k, lbl]) => `<label class="checkbox-row"><input type="checkbox" name="swapTriggers" value="${k}" ${triggers.has(k) ? 'checked' : ''}><span>${lbl}</span></label>`).join('')}
            </div>
          </div>
          <label class="checkbox-row"><input type="checkbox" id="tf-silent" ${existing?.swapSilentAuto ? 'checked' : ''}><span>后台检出异常时静默自动换号</span></label>
          <div class="field">
            <label class="field__label" for="tf-swap-limit">24 小时内自动换号上限（0 为不限）</label>
            <input id="tf-swap-limit" class="input num" type="number" min="0" value="${esc(existing?.swapDailyLimit ?? 3)}">
            <span class="field__hint">执行个人池额度后，确认账号封禁或窗口耗尽时在原池自动换号，不占上述次数。</span>
          </div>
        </div>
        <div id="tf-err" class="form-error" role="alert" hidden></div>
      </form>
    `,
    `<button type="button" class="btn" id="tf-cancel">取消</button>
     <button type="submit" form="tenant-form" class="btn btn--primary" id="tf-save">${existing ? '保存' : '创建'}</button>`
  );
  $('#tf-cancel').addEventListener('click', closeModal);
  $('#tenant-form').addEventListener('change', (e) => {
    const box = e.target.closest('input[name="poolIds"]');
    if (!box) return;
    const row = box.closest('[data-pool-row]');
    row.classList.toggle('is-checked', box.checked);
    row.querySelector('[data-pool-exp]').disabled = !box.checked;
  });
  const syncMode = () => {
    const fields = tenantFields(userKind, mode);
    for (const btn of document.querySelectorAll('#tf-kind [data-kind], #tf-mode [data-mode]')) {
      const active = btn.dataset.kind === userKind || btn.dataset.mode === mode;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-pressed', String(active));
    }
    const converting = existing && initialUserKind(existing) === 'pool' && fields.exclusive;
    const warning = $('#tf-migration');
    warning.hidden = !converting;
    $('#tf-save').disabled = converting && blockers.length > 0;
    if (converting) {
      warning.classList.toggle('form-error', blockers.length > 0);
      warning.textContent = blockers.length
        ? '请先在号池模式释放授权、解绑并保存，再切换独享。' + blockers.join('、')
        : '将删除所有绑定（含已过期项），清除固定账号并停用全部个人额度规则。切回不会自动恢复。' +
          [...bound.values()].map(b => (b.poolName || b.poolId) + ' ' + fmtDateTime(b.expiresAt)).join('、') +
          (existing.singleAccountId || '');
    }
    $('#tf-fixed').checked = mode === 'single';
    for (const el of document.querySelectorAll('#tenant-form [data-fields]')) {
      el.hidden = !fields[el.dataset.fields];
    }
    // Hidden date and number fields must not block native form validation.
    $('#tf-swap-limit').disabled = !fields.managed;
    for (const row of document.querySelectorAll('#tenant-form [data-pool-row]')) {
      $('[data-pool-exp]', row).disabled = !fields.bindings || !$('input[name="poolIds"]', row).checked;
    }
    $('#tf-err').hidden = true;
  };
  const review = impactReview($('#tf-save'), '确认变更');
  $('#tf-kind').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-kind]');
    if (!btn) return;
    review.invalidate();
    userKind = btn.dataset.kind;
    syncMode();
  });
  $('#tf-mode').addEventListener('click', (e) => {
    const btn = e.target.closest('[data-mode]');
    if (!btn) return;
    review.invalidate();
    mode = btn.dataset.mode;
    syncMode();
  });
  $('#tf-fixed').addEventListener('change', (e) => {
    mode = e.target.checked ? 'single' : 'pool_free';
    syncMode();
  });
  syncMode();
  $('#tenant-form').addEventListener('input', () => {
    if (blockers.length && userKind === 'exclusive') $('#tf-save').disabled = true;
  });
  $('#tenant-form').addEventListener('change', syncMode);
  $('#tenant-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('#tf-err');
    errEl.hidden = true;
    if ($('#tf-save').disabled) return;
    const poolBindings = [...document.querySelectorAll('#tenant-form input[name="poolIds"]:checked')].map((el) => {
      const poolId = el.value;
      const date = document.querySelector(`#tenant-form [data-pool-exp="${CSS.escape(poolId)}"]`).value;
      const prev = bound.get(poolId);
      // Keep the exact stored instant when the date was not edited.
      if (prev && date === fmtDate(prev.expiresAt)) return { poolId, expiresAt: prev.expiresAt || '' };
      return { poolId, expiresAt: endOfLocalDayISO(date) };
    });
    const payload = {
      name: $('#tf-name').value.trim(),
      username: $('#tf-user').value.trim(),
      password: $('#tf-pass').value,
      // Exclusive users see each card's own plan; keep no customer plan label.
      planName: userKind === 'pool' ? $('#tf-plan').value.trim() : (existing?.planName || ''),
      maxDevices: Number($('#tf-dev').value),
      ...tenantModePayload(userKind, mode, {
        exclusiveAutoSwitch: $('#tf-auto-switch').checked,
        pools: poolBindings,
        singleAccountId: $('#tf-single').value,
        swapPolicy: $('#tf-policy').value,
        swapAutoTriggers: [...document.querySelectorAll('#tenant-form input[name="swapTriggers"]:checked')].map((el) => el.value),
        swapSilentAuto: $('#tf-silent').checked,
        swapDailyLimit: $('#tf-swap-limit').value.trim() === '' ? 3 : Math.max(0, Number($('#tf-swap-limit').value) || 0),
      }),
      isAdmin: $('#tf-admin').checked,
    };
    if (payload.accessMode === 'single' && !payload.singleAccountId) {
      errEl.textContent = '请选择账号';
      errEl.hidden = false;
      return;
    }
    if (existing) payload.status = $('#tf-status').value;
    if (!existing && (!payload.username || !payload.password)) {
      errEl.textContent = '请填写登录账号和密码';
      errEl.hidden = false;
      return;
    }

    if (userKind === 'exclusive' && blockers.length) return;
    if (existing && existing.isAdmin === payload.isAdmin && !self) delete payload.isAdmin;
    preserveHiddenSettings(payload, existing);
    const problem = validateTenant(payload, self);
    if (problem) return dialogs.announce(problem);
    const removed = [...bound.keys()].filter(id => !payload.pools.some(b => b.poolId === id));
    const notices = [];
    if (existing && existing.activeDevices > payload.maxDevices) notices.push('设备数已超限，保留现有设备并暂停新增。');
    if (existing && ((payload.isAdmin !== undefined && existing.isAdmin !== payload.isAdmin) || existing.status !== payload.status || payload.password))
      notices.push('权限、状态或密码发生变化，相关会话可能退出。');
    if (existing && initialUserKind(existing) !== userKind) notices.push('即将更改用户类型，请核对权益变更。');
    for (const b of payload.pools) {
      if (b.expiresAt && bound.get(b.poolId)?.expiresAt !== b.expiresAt) {
        notices.push(b.poolId + ' 截止 ' + new Date(b.expiresAt).toString());
      }
    }
    const read = task => Promise.all(removed.map(id => api.getTenantPoolUnbindPreview(existing.id, id, removed.filter(other => other !== id), task)));
    if ((removed.length || notices.length) && !review.prepared) return review.load(read, notices.join('\n'));
    const reviewed = review.prepared;
    if (existing && userKind === 'pool' && !removed.length && payload.pools.length === bound.size &&
        payload.pools.every(b => bound.has(b.poolId) && (bound.get(b.poolId).expiresAt || '') === b.expiresAt)) {
      delete payload.pools;
    }
    // Sent even when empty: a binding that somebody else added since this form
    // opened would otherwise be removed without review.
    if (existing && payload.pools) payload.unbindDigests = Object.fromEntries((removed.length ? reviewed : []).map(p => [p.poolId, p.impactDigest]));
    const outcome = await saveModal(() => existing ? api.updateTenant(existing.id, payload) : api.createTenant(payload), existing ? '已保存用户 ' + payload.name : '已创建用户 ' + payload.name);
    if (outcome?.error?.status !== 409) return;
    const added = outcome.error.impact?.poolId;
    if (added && !removed.includes(added)) {
      const name = state.snap.pools.find(p => p.id === added)?.name || added;
      dialogs.announce(`号池「${name}」是在你打开此窗口后新增的绑定，本次未保存。请关闭后重新编辑。`);
    } else if (removed.length) await review.load(read, '请核对最新影响及保留的草稿。');
  });
}

export function describeImpact(p) {
  if (!p.impactDigest || !Number.isInteger(p.version)) throw new Error('预演结果不完整，请刷新核对');
  const lines = ['号池 ' + p.poolId + ' · 版本 ' + p.version,
    '账号保留。失去最后有效号池覆盖的共享授权将失效，租约将按归还规则收回，多池覆盖的授权期限可能缩短。'];
  for (const [key, label] of Object.entries({ active: '主用共享', standby: '待命', lease: '租约', shortened: '缩期', enforceRules: '执行中额度规则' })) {
    lines.push(label + ' ' + p[key].length + ' 项');
    for (const row of p[key]) lines.push(' · ' + [row.tenantId, row.id, row.accountId, row.deviceId,
      row.newEndsAt && fmtDateTime(new Date(row.newEndsAt * 1000).toISOString())].filter(Boolean).join(' / '));
  }
  if (p.remote) lines.push('号池版本已变化，当前名称 ' + p.remote.name + ' · 备注 ' + (p.remote.description || '无') +
    ' · 展示并发人数 ' + (p.remote.showActiveUsers ? '是' : '否') + '。请对照草稿，确认后将覆盖远端设置。');
  if (p.action === 'delete') lines.push('将解除绑定 ' + p.bindings.length + ' 项，移出账号 ' + p.removedAccountIds.length + ' 个。');
  if (p.action === 'membership') lines.push('移出账号 ' + (p.removedAccountIds.join('、') || '无'));
  const blocked = p.action === 'delete' && p.enforceRules.length > 0;
  if (blocked) lines.push('禁止删除，请先在「个人额度」处理上述执行规则。');
  return { blocked, text: lines.join('\n') };
}

// Previews are read-only. Any draft edit invalidates the whole review.
function impactReview(button, label) {
  const review = document.createElement('div');
  review.className = 'impact';
  review.tabIndex = -1;
  review.hidden = true;
  modalBody.append(review);
  let prepared;
  const initial = button.textContent;
  function invalidate() {
    if (dialogs.pending) return;
    dialogs.nextTask();
    prepared = null;
    review.hidden = true;
    button.disabled = false;
    button.textContent = initial;
  }
  button.form?.addEventListener('input', invalidate);
  button.form?.addEventListener('change', invalidate);
  async function load(read, notice = '') {
    const task = dialogs.nextTask();
    if (!task) return;
    prepared = null;
    button.disabled = true;
    review.hidden = false;
    review.textContent = '正在核对变更影响…';
    try {
      const impacts = await read(task);
      if (!dialogs.isCurrent(task)) return;
      const rows = impacts.map(describeImpact);
      review.textContent = [notice, impacts.length > 1 && '以下按单池独立预演，同时变更多池可能额外失去覆盖。', ...rows.map(row => row.text)].filter(Boolean).join('\n');
      button.disabled = rows.some(row => row.blocked);
      button.textContent = label;
      prepared = impacts;
    } catch (err) {
      if (!dialogs.isCurrent(task)) return;
      review.textContent = '预演失败，未提交。' + err.message;
      button.disabled = false;
      button.textContent = '重新预演';
    }
    review.focus();
    review.scrollIntoView({ block: 'nearest' });
  }
  return { load, invalidate, get prepared() { return prepared; } };
}

function deletePool(p) {
  openModal('删除号池 · ' + p.name, '', '<button class="btn" data-modal-cancel>取消</button><button class="btn btn--danger" id="pool-delete">预演删除</button>');
  const btn = $('#pool-delete');
  const review = impactReview(btn, '确认删除');
  const read = async task => [await api.getPoolDeletePreview(p.id, task)];
  btn.onclick = async () => {
    if (btn.disabled) return;
    if (!review.prepared) return review.load(read);
    const expectedDigest = review.prepared[0].impactDigest;
    const result = await saveModal(() => api.deletePool(p.id, { expectedDigest }), '已删除号池 ' + p.name);
    if (result?.error?.status === 409) await review.load(read, '影响已变化，请重新确认');
  };
  review.load(read);
}

function openPoolModal(existing = null) {
  const accounts = state.snap.accounts || [];
  const selected = new Set((existing && existing.accountIds) || []);
  openModal(
    existing ? `编辑 · ${existing.name}` : '新建账号池',
    `
      <form id="pool-form" class="form-stack">
        <div class="field">
          <label class="field__label" for="pf-name">名称</label>
          <input id="pf-name" class="input" required value="${esc(existing ? existing.name : '')}" placeholder="账号池名称">
        </div>
        <div class="field">
          <label class="field__label" for="pf-desc">备注（可选）</label>
          <input id="pf-desc" class="input" value="${esc(existing ? existing.description : '')}">
        </div>
        <label class="checkbox-row"><input type="checkbox" id="pf-show-users" ${existing && existing.showActiveUsers ? 'checked' : ''}><span>向用户门户展示并发使用人数</span></label>
        <div class="field">
          <span class="field__label">包含账号</span>
          ${accounts.length === 0
            ? '<span class="field__hint">暂无账号</span>'
            : `<div class="check-list">
                ${accounts.map((a) => `<label class="checkbox-row"><input type="checkbox" name="accountIds" value="${esc(a.id)}" ${selected.has(a.id) ? 'checked' : ''}><span>${esc(a.label)} (${esc(a.dispatchMode ? dispatchModeMeta(a.dispatchMode).label : (fmtPlan(a.planType) || a.mode))})</span></label>`).join('')}
              </div>`}
        </div>
      </form>
    `,
    `<button type="button" class="btn" id="pf-cancel">取消</button>
     <button type="submit" form="pool-form" class="btn btn--primary" id="pf-save">保存</button>`
  );
  $('#pf-cancel').addEventListener('click', closeModal);
  const review = impactReview($('#pf-save'), '确认保存');
  $('#pool-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    if ($('#pf-save').disabled) return;
    const accountIds = [...document.querySelectorAll('#pool-form input[name="accountIds"]:checked')].map((el) => el.value);
    const payload = {
      name: $('#pf-name').value.trim(),
      description: $('#pf-desc').value.trim(),
      accountIds,
      showActiveUsers: $('#pf-show-users').checked,
    };
    if (!existing) return saveModal(() => api.createPool(payload), '已创建号池');
    if (accountIds.length === selected.size && accountIds.every(id => selected.has(id))) delete payload.accountIds;
    const read = async task => {
      const impact = await api.postPoolMembershipPreview(existing.id, payload.accountIds, task);
      if (existing.version !== impact.version) {
        const latest = await api.state(task);
        const remote = latest.pools.find(p => p.id === existing.id);
        if (!remote || remote.version !== impact.version) throw new Error('号池版本再次变化，请重新预演');
        impact.remote = remote;
      }
      return [impact];
    };
    if (!review.prepared) return review.load(read, '请核对移出列表及影响。');
    const [p] = review.prepared;
    const outcome = await saveModal(() => api.updatePool(existing.id, {
      ...payload, expectedVersion: p.version, expectedDigest: p.impactDigest,
    }), '已保存号池 ' + payload.name);
    if (outcome?.error?.status === 409) await review.load(read, '号池已被修改，保留本地草稿，请核对新版本及移出列表。');
  });
}

function openGrantModal() {
  const snap = state.snap;
  const leasedDeviceIds = new Set(snap.grants.filter((g) => g.kind === 'lease').map((g) => g.deviceId));
  const grantCountByDev = new Map();
  for (const g of snap.grants) grantCountByDev.set(g.deviceId, (grantCountByDev.get(g.deviceId) || 0) + 1);
  let kind = 'share';
  let minutes = 1440;
  let term = '';
  const tenantsById = new Map(snap.tenants.map((t) => [t.id, t]));
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));
  // A grant may follow pool expiry only when one of the device tenant's
  // unexpired pools covers the account; returns the covering end or null.
  function poolCoverage(accountId, deviceId) {
    const dev = snap.devices.find((d) => d.id === deviceId);
    const tenant = dev && tenantsById.get(dev.tenantId);
    if (!tenant || !accountId) return null;
    let covered = false;
    let until = 0;
    for (const b of tenant.pools || []) {
      if (b.expired || !(poolsById.get(b.poolId)?.accountIds || []).includes(accountId)) continue;
      if (!b.expiresAt) return { until: '' };
      covered = true;
      until = Math.max(until, Date.parse(b.expiresAt));
    }
    return covered ? { until: new Date(until).toISOString() } : null;
  }

  function renderForm(accountId = '', deviceId = '') {
    const denied = validateGrantDraft({ ...snap, kind }).accountOptions
      .filter(a => a.dispatchMode === kind && ['banned', 'auth_invalid'].includes(a.healthStatus));
    const eligibleAccounts = snap.accounts.filter((a) => {
      if (['banned', 'auth_invalid'].includes(a.healthStatus)) return false;
      if (a.refreshOwner !== 'server') return false;
      if (kind === 'share') {
        return a.dispatchMode === 'share' && (a.mode === 'idle' || a.mode === 'shared');
      }
      return a.dispatchMode === 'lease' && a.mode === 'idle' && a.hasRefreshToken;
    });
    const eligibleDevices = snap.devices.filter((d) => d.status === 'active' &&
      tenantsById.get(d.tenantId)?.status === 'active' && tenantsById.get(d.tenantId)?.userKind !== 'exclusive' && (kind === 'share' || !leasedDeviceIds.has(d.id)));
    // Mirror what the <select>s will show: a stale choice renders "请重新选择".
    const pick = (list, id) => (list.some((x) => x.id === id) ? id : id ? '' : (list[0]?.id || ''));
    const selAccount = pick(eligibleAccounts, accountId);
    const selDevice = pick(eligibleDevices, deviceId);
    const coverage = poolCoverage(selAccount, selDevice);
    // Default to following the pool whenever the account is covered.
    const follow = coverage !== null && term !== 'custom';

    openModal(
      '发放授权',
      `
        <form id="grant-form" class="form-stack">
          <div class="field">
            <span class="field__label">模式</span>
            <div class="segmented" id="gr-kind">
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">A 共享</button>
              <button type="button" class="segmented__item ${kind === 'lease' ? 'is-active' : ''}" data-k="lease">单设备租用</button>
            </div>
          </div>

          <div class="field">
            <label class="field__label" for="gr-acc">账号 (${eligibleAccounts.length})</label>
            <select id="gr-acc" class="select" required>
              ${denied.map(a => `<option disabled>${esc(a.label)} · ${esc(a.reason)}</option>`).join('')}
              ${accountId && eligibleAccounts.length && !eligibleAccounts.some((a) => a.id === accountId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligibleAccounts.length === 0
                ? '<option value="">无可用账号</option>'
                : eligibleAccounts.map((a) => `<option value="${esc(a.id)}" ${a.id === accountId ? 'selected' : ''}>${esc(a.label)}${kind === 'share' ? ` (${a.activeUsers} 人使用)` : ''}</option>`).join('')}
            </select>
          </div>

          <div class="field">
            <label class="field__label" for="gr-dev">设备 (${eligibleDevices.length})</label>
            <select id="gr-dev" class="select" required>
              ${snap.devices.filter(d => d.status === 'active' && tenantsById.get(d.tenantId)?.status !== 'active')
                .map(d => `<option disabled>${esc(formatDeviceLabel(d, snap.devices))} · 用户已暂停或不存在</option>`).join('')}
              ${deviceId && eligibleDevices.length && !eligibleDevices.some((d) => d.id === deviceId)
                ? '<option value="">请重新选择</option>' : ''}
              ${eligibleDevices.length === 0
                ? '<option value="">无可用设备</option>'
                : eligibleDevices.map((d) => {
                  const cnt = grantCountByDev.get(d.id) || 0;
                  const extra = cnt > 0 ? ` · 已有 ${cnt}` : '';
                  return `<option value="${esc(d.id)}" ${d.id === deviceId ? 'selected' : ''}>${esc(formatDeviceLabel(d, snap.devices))} · ${esc(d.tenantName)} (${d.online ? '在线' : '离线'}${extra})</option>`;
                }).join('')}
            </select>
          </div>

          <div class="field">
            <span class="field__label">有效期</span>
            <div class="segmented" id="gr-term">
              <button type="button" class="segmented__item ${follow ? 'is-active' : ''}" data-term="follow" ${coverage ? '' : 'disabled'}>跟随号池到期</button>
              <button type="button" class="segmented__item ${follow ? '' : 'is-active'}" data-term="custom">自定义时长</button>
            </div>
            ${follow
              ? `<span class="field__hint">${coverage.until ? `授权将于 ${esc(fmtDateTime(coverage.until))} 随号池到期，续费后自动顺延` : '号池为永久有效，授权长期有效直至收回'}</span>`
              : `${coverage ? '' : '<span class="field__hint">该账号不在设备所属用户的有效号池中，仅可指定时长（跨池特批不受号池到期影响）</span>'}
                <div class="segmented" id="gr-presets">
                  ${[[60, '1 小时'], [360, '6 小时'], [1440, '24 小时'], [10080, '7 天'], [43200, '30 天']].map(([m, lbl]) =>
                    `<button type="button" class="segmented__item ${minutes === m ? 'is-active' : ''}" data-min="${m}">${lbl}</button>`
                  ).join('')}
                </div>
                <input id="gr-minutes" class="input num" type="number" min="1" max="43200" value="${minutes}">
                ${coverage?.until ? `<span class="field__hint">超过号池到期日（${esc(fmtDateTime(coverage.until))}）的部分将自动截断</span>` : ''}`}
          </div>

          <div id="gr-err" class="form-error" hidden></div>
        </form>
      `,
      `<button type="button" class="btn" id="gr-cancel">取消</button>
       <button type="submit" form="grant-form" class="btn btn--primary" id="gr-submit" ${eligibleAccounts.length && eligibleDevices.length ? '' : 'disabled'}>确认</button>`
    );

    const readMinutes = () => {
      const el = $('#gr-minutes');
      if (el) minutes = el.value;
    };
    $('#gr-cancel').addEventListener('click', closeModal);
    $('#gr-kind').addEventListener('click', (e) => {
      const b = e.target.closest('[data-k]');
      if (!b || b.dataset.k === kind || $('#gr-submit').dataset.origText) return;
      kind = b.dataset.k;
      readMinutes();
      renderForm($('#gr-acc').value || accountId, $('#gr-dev').value);
    });
    $('#gr-term').addEventListener('click', (e) => {
      const b = e.target.closest('[data-term]');
      if (!b || b.disabled || $('#gr-submit').dataset.origText) return;
      readMinutes();
      term = b.dataset.term;
      renderForm($('#gr-acc').value, $('#gr-dev').value);
    });
    for (const sel of ['#gr-acc', '#gr-dev']) {
      $(sel).addEventListener('change', () => {
        readMinutes();
        renderForm($('#gr-acc').value, $('#gr-dev').value);
      });
    }
    $('#gr-minutes')?.addEventListener('input', () => {
      readMinutes();
      for (const el of document.querySelectorAll('#gr-presets [data-min]')) el.classList.remove('is-active');
    });
    $('#gr-presets')?.addEventListener('click', (e) => {
      const b = e.target.closest('[data-min]');
      if (!b) return;
      minutes = Number(b.dataset.min);
      $('#gr-minutes').value = String(minutes);
      for (const el of document.querySelectorAll('#gr-presets .segmented__item')) {
        el.classList.toggle('is-active', Number(el.dataset.min) === minutes);
      }
    });
    $('#grant-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const errEl = $('#gr-err');
      errEl.hidden = true;
      if (dialogs.pending || $('#gr-submit').disabled) return;
      try {
        const selAcc = $('#gr-acc').value;
        const selDev = $('#gr-dev').value;
        if (!selAcc || !selDev) {
          throw new Error('请选择账号和设备');
        }
        const followPool = follow && selAcc === selAccount && selDev === selDevice;
        const raw = $('#gr-minutes')?.value;
        const validation = validateGrantDraft({ ...state.snap, accountId: selAcc, deviceId: selDev,
          kind, minutes: raw, followPoolExpiry: followPool });
        if (!validation.ok) throw new Error(Object.values(validation.errors)[0]);
        const outcome = await dialogs.runPending(() => api.createGrant(followPool
          ? { accountId: selAcc, deviceId: selDev, kind, followPoolExpiry: true }
          : { accountId: selAcc, deviceId: selDev, kind, minutes: Number(raw), followPoolExpiry: false }));
        if (!outcome?.ok) return;
        const res = outcome.result;
        const result = interpretDeliveryOutcome(res);
        toast([res.id, result.message, res.deliveryReason].filter(Boolean).join(' · '), result.needsReview ? 'error' : 'success');
        await refreshState();
      } catch (err) {
        errEl.textContent = err.message;
        errEl.hidden = false;
      }
    });
  }

  renderForm();
}

function accountName(a, id) {
  if (!a) return id;
  if (!a.email) return [a.label, a.id].filter(Boolean).join(' · ');
  return a.label && a.label !== a.email ? `${a.label}（${a.email}）` : a.email;
}

function accountSummary(a) {
  return [a.label, a.email, a.id].filter(Boolean).join(' · ');
}

// The server applies the approval's own rules to each account, so the list
// cannot offer a target that the approval would refuse.
async function approveSwapRequest(id) {
  openModal('批准换号申请', '<div id="swap-loading" role="status">正在核对可用账号…</div>',
    '<button type="button" class="btn" data-modal-cancel>取消</button>');
  const loading = $('#swap-loading');
  let targets;
  try {
    ({ targets } = await api.swapTargets(id));
  } catch (err) {
    if (loading.isConnected) loading.textContent = `无法核对可用账号。${err.message}`;
    return;
  }
  if (!loading.isConnected) return;
  openConfirmDialog({
    reviewId: id, title: '批准换号申请', danger: false, blocked: !targets.some(t => t.eligible),
    message: `申请 ${id}。说明将写入审计，申请人可见。`, fields: swapTargetField(targets),
    withReason: true, reasonLimit: 200, confirmLabel: '批准',
    onConfirm: async reason => {
      const res = await api.approveSwap(id, $('#swap-target').value, reason);
      return res.message || '云端已变更，设备端结果待核对';
    },
  });
}

export function swapTargetField(targets) {
  const usable = targets.filter(t => t.eligible);
  const name = t => esc(targets.some(o => o !== t && o.label === t.label) ? `${t.label} · ${t.accountId}` : t.label);
  return `<div class="field"><label class="field__label" for="swap-target">目标账号（${usable.length} 个可用）</label>
    <select class="select" id="swap-target" ${usable.length ? '' : 'disabled'}>
      <option value="">${usable.length ? '自动选择' : '没有可用账号'}</option>
      ${usable.map(t => `<option value="${esc(t.accountId)}">${name(t)}</option>`).join('')}
      ${targets.filter(t => !t.eligible).map(t => `<option disabled>${name(t)} · ${esc(t.reason)}</option>`).join('')}
    </select></div>`;
}

function openConfirmDialog({ title, message, confirmLabel, danger = true, withReason = false, reasonLimit, onConfirm, reviewId, fields = '', blocked = false }) {
  openModal(
    title,
    `
      <div class="form-stack">
        <p class="review-copy">${esc(message)}</p>
        ${fields}
        ${withReason ? `<div class="field"><label class="field__label" for="cfm-reason">原因说明（可选）</label><input id="cfm-reason" class="input" placeholder="记录到审计日志"><span class="field__hint" id="reason-size"></span></div>` : ''}
      </div>
    `,
    `<button type="button" class="btn" id="cfm-cancel">取消</button>
     <button type="button" class="btn ${danger ? 'btn--danger' : 'btn--primary'}" id="cfm-ok">${esc(confirmLabel)}</button>`
  );
  $('#cfm-cancel').addEventListener('click', closeModal);
  if (reasonLimit) {
    const reason = $('#cfm-reason');
    reason.oninput = () => {
      const count = [...reason.value.trim()].length;
      $('#reason-size').textContent = count + ' / ' + reasonLimit;
      $('#cfm-ok').disabled = blocked || count > reasonLimit;
    };
    reason.oninput();
  }
  $('#cfm-ok').addEventListener('click', async () => {
    const reason = withReason ? $('#cfm-reason').value.trim() : '';
    if (reasonLimit && [...reason].length > reasonLimit) return;
    const result = await dialogs.runPending((_, task) => onConfirm(reason, task));
    if (reviewId && (result?.ok || result?.error?.status === 409)) {
      drafts.set('verify:' + reviewId, true);
      if (!result.ok) {
        closeModal();
        toast(result.error.message, 'error');
      }
      const row = document.querySelector(`[data-swap-reject="${CSS.escape(reviewId)}"]`)?.closest('.row-actions');
      if (row) {
        for (const el of row.querySelectorAll('select,button')) el.disabled = true;
        row.insertAdjacentHTML('afterbegin', '<span class="badge badge--warn">待核对，请刷新</span>');
      }
      if (!result.ok) await refreshState();
    }
    if (result?.ok) {
      if (typeof result.result === 'string') toast(result.result, 'success');
      await refreshState();
    }
  });
}

// --- Delegated Workspace Event Listeners ---

// Polls use the last committed query. Never replace a live search input.
function applySearch(input) {
  if (input.id === 'acc-search' && input.value !== state.accountSearch) {
    state.accountSearch = input.value;
    renderAccountManagement(state.snap);
  } else if (input.id === 'audit-search' && input.value !== state.auditSearch) {
    historyFilters(state.auditSubTab).offset = 0;
    state.auditSearch = input.value;
    renderAuditTable(state.snap);
  }
}

$('#workspace').addEventListener('compositionstart', (e) => {
  e.target.dataset.composing = 'true';
});
$('#workspace').addEventListener('compositionend', (e) => {
  delete e.target.dataset.composing;
  applySearch(e.target);
});
$('#workspace').addEventListener('input', (e) => {
  if (!e.isComposing && !e.target.dataset.composing) applySearch(e.target);
});

$('#workspace').addEventListener('change', (e) => {
  if (state.snap && state.tab === 'usage') handleUsageChange(e);
  if (e.target.id === 'acc-sort') {
    state.accountSort = e.target.value;
    preserveView(() => renderAccountManagement(state.snap));
  }
});
$('#workspace').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && e.target.matches?.('[data-usage-drill]')) e.target.click();
});

$('#workspace').addEventListener('click', async (e) => {
  const snap = state.snap;
  if (!snap) return;

  const segment = e.target.closest('#account-segments [data-scope]');
  if (segment) {
    state.tab = segment.dataset.tab;
    state.accountScope = segment.dataset.scope === 'pool' ? 'pool' : 'all';
    renderAll();
    return;
  }

  const navAlert = e.target.closest('[data-nav-alert]');
  if (navAlert) {
    state.tab = 'accounts';
    state.accountScope = 'all';
    state.accountSearch = '';
    state.accountFilter = 'alert';
    renderAll();
    return;
  }

  if (state.tab === 'usage' && handleUsageClick(e)) return;

  const budgetBtn = e.target.closest('[data-budget-tenant], [data-budget-pool], [data-budget-account]');
  if (budgetBtn && snap.role === 'platform') {
    const { budgetTenant, budgetPool, budgetAccount } = budgetBtn.dataset;
    budgets.edit(snap, { tenantId: budgetTenant, scope: budgetAccount ? 'account' : budgetPool ? 'pool' : '', targetId: budgetAccount || budgetPool });
    return;
  }

  const gotoTab = e.target.closest('[data-goto-tab]');
  if (gotoTab) {
    state.tab = gotoTab.dataset.gotoTab;
    if (gotoTab.dataset.history) {
      state.auditSubTab = gotoTab.dataset.history;
      state.auditSearch = '';
      drafts.delete('history:' + state.auditSubTab);
    }
    renderAll();
    return;
  }

  const accFilter = e.target.closest('[data-acc-filter]');
  if (accFilter) {
    state.accountFilter = accFilter.dataset.accFilter;
    preserveView(() => renderAccountManagement(snap));
    return;
  }

  const auditSub = e.target.closest('[data-audit-sub]');
  if (auditSub) {
    draft('searches')[state.auditSubTab] = state.auditSearch;
    state.auditSubTab = auditSub.dataset.auditSub;
    $('#audit-search').value = state.auditSearch = draft('searches')[state.auditSubTab] || '';
    $('#audit-table-slot').replaceChildren();
    preserveView(() => renderAudit(snap));
    return;
  }

  const actionEl = e.target.closest('[data-action]');
  if (actionEl) {
    const act = actionEl.dataset.action;
    if (act === 'new-tenant') openTenantModal();
    else if (act === 'new-pool') openPoolModal();
    else if (act === 'open-grant') openGrantModal();
    return;
  }

  // Account row actions
  const reauthBtn = e.target.closest('[data-acc-reauth]');
  if (reauthBtn) {
    const acc = snap.accounts.find((a) => a.id === reauthBtn.dataset.accReauth);
    if (acc) openOnboardingModal(acc);
    return;
  }

  const rowAccount = id => accountName(snap.accounts.find(a => a.id === id), id);
  const refBtn = e.target.closest('[data-acc-refresh]');
  if (refBtn) {
    const id = refBtn.dataset.accRefresh;
    runRow(refBtn, '续签中', rowAccount(id), async () => {
      const res = await api.refreshAccount(id);
      return { message: `续签成功，已更新至 Gen #${res.generation}` };
    }, { refreshOnError: true });
    return;
  }

  const usageBtn = e.target.closest('[data-acc-usage]');
  if (usageBtn) {
    const id = usageBtn.dataset.accUsage;
    runRow(usageBtn, '测额中', rowAccount(id), async () => {
      await api.checkAccountUsage(id);
      return { message: '已更新额度读数' };
    });
    return;
  }

  const usageAllBtn = e.target.closest('[data-usage-all]');
  if (usageAllBtn) {
    runRow(usageAllBtn, '检测中…', '检测号池', async () => usageBatchOutcome(await api.checkAllUsage(false, { timeoutMs: 120000 })),
      { refreshOnError: true });
    return;
  }

  const probeBtn = e.target.closest('[data-acc-probe]');
  if (probeBtn) {
    const id = probeBtn.dataset.accProbe;
    runRow(probeBtn, '深测中', rowAccount(id), async () => {
      const res = await api.probeAccount(id, true);
      const r = res.result || {};
      const at = r.checkedAt || res.checkedAt;
      const source = probeFreshness({ level: r.level, cached: r.cached, checkedAt: at && fmtDateTime(at) });
      return {
        message: `${healthMeta(r.status).label}${r.status !== 'healthy' && r.reason ? `，${r.reason}` : ''}（${source}）`,
        tone: r.status === 'healthy' ? 'success' : 'error',
      };
    }, { refreshOnError: true });
    return;
  }

  const approveBtn = e.target.closest('[data-swap-approve]');
  if (approveBtn) {
    if (!approveBtn.disabled) approveSwapRequest(approveBtn.dataset.swapApprove);
    return;
  }

  const rejectBtn = e.target.closest('[data-swap-reject]');
  if (rejectBtn) {
    const id = rejectBtn.dataset.swapReject;
    if (rejectBtn.disabled || drafts.has('verify:' + id)) return;
    openConfirmDialog({
      reviewId: id, title: '驳回换号申请',
      message: '申请 ' + id + '。驳回后用户继续使用当前账号，说明可能对申请人可见。',
      reasonLimit: 200,
      confirmLabel: '驳回',
      withReason: true,
      onConfirm: async (reason) => {
        await api.rejectSwap(id, reason);
        return '已驳回';
      },
    });
    return;
  }

  const editAccBtn = e.target.closest('[data-acc-edit]');
  if (editAccBtn) {
    const acc = snap.accounts.find((a) => a.id === editAccBtn.dataset.accEdit);
    if (acc) openEditAccountModal(acc);
    return;
  }

  const lostBtn = e.target.closest('[data-acc-lost]');
  if (lostBtn) {
    const acc = snap.accounts.find((a) => a.id === lostBtn.dataset.accLost);
    if (!acc) return;
    openConfirmDialog({
      title: `标记失联 · ${acc.label}`,
      message: accountSummary(acc) + '。将中止当前租约并锁定该账号，之后需重新登录。',
      confirmLabel: '确认',
      withReason: true,
      onConfirm: async (reason) => {
        await api.markAccountLost(acc.id, reason);
        return accountSummary(acc) + ' 已标记失联';
      },
    });
    return;
  }

  const delAccBtn = e.target.closest('[data-acc-del]');
  if (delAccBtn) {
    const acc = snap.accounts.find((a) => a.id === delAccBtn.dataset.accDel);
    if (!acc) return;
    openConfirmDialog({
      title: `删除 · ${acc.label}`,
      message: accountSummary(acc) + '。永久删除该账号及相关记录，不可撤销。',
      confirmLabel: '删除',
      onConfirm: async () => {
        await api.deleteAccount(acc.id);
        return accountSummary(acc) + ' 已删除';
      },
    });
    return;
  }

  // Tenant & Pool actions
  const tenEditBtn = e.target.closest('[data-tenant-edit]');
  if (tenEditBtn) {
    const t = snap.tenants.find((x) => x.id === tenEditBtn.dataset.tenantEdit);
    if (t) openTenantModal(t);
    return;
  }
  const poolEditBtn = e.target.closest('[data-pool-edit]');
  if (poolEditBtn) {
    const p = snap.pools.find((x) => x.id === poolEditBtn.dataset.poolEdit);
    if (p) openPoolModal(p);
    return;
  }
  const poolDelBtn = e.target.closest('[data-pool-del]');
  if (poolDelBtn) {
    const p = snap.pools.find((x) => x.id === poolDelBtn.dataset.poolDel);
    if (!p) return;
    deletePool(p);
    return;
  }

  // Device revoke
  const revDevBtn = e.target.closest('[data-dev-revoke]');
  if (revDevBtn) {
    const d = snap.devices.find((x) => x.id === revDevBtn.dataset.devRevoke);
    if (!d) return;
    openConfirmDialog({
      title: '吊销 · ' + formatDeviceLabel(d, snap.devices, { dangerous: true }),
      message: buildActionConfirm('revokeDevice', d, snap).message,
      confirmLabel: '吊销',
      withReason: true,
      onConfirm: async (reason) => {
        await api.revokeDevice(d.id, reason);
        return '云端已吊销 ' + d.id + '，请核对本机清理结果';
      },
    });
    return;
  }

  // Grant rotate / release
  const rotGrantBtn = e.target.closest('[data-grant-rotate]');
  if (rotGrantBtn) {
    const id = rotGrantBtn.dataset.grantRotate;
    const expired = grant => grant.endsAt && Date.parse(grant.endsAt) <= clock.now() + clock.uncertaintyMs();
    function confirmRotation() {
      const grant = state.snap?.grants.find(g => g.id === id);
      if (!grant || !['active', 'standby'].includes(grant.status) || expired(grant)) return false;
      const detail = buildActionConfirm('rotate', grant, state.snap);
      openModal(detail.title, `<p class="review-copy">${esc(detail.message)}</p>`,
        '<button class="btn" data-modal-cancel>取消</button><button class="btn btn--primary" id="rotate-ok">确认换号</button>');
      const submit = $('#rotate-ok');
      submit.onclick = async () => {
        if (expired(grant)) {
          submit.disabled = true;
          dialogs.announce('授权到期待核对，请关闭后刷新。');
          return;
        }
        const result = await saveModal((_, { signal }) => api.rotateGrant(id, '', { expectedStatus: detail.expectedStatus, signal }),
          res => res.status === 'standby' ? '已替换待命账号' : '云端已变更，设备端结果待核对');
        if (result?.error?.status !== 409 || result.error.code !== 'grant_status_changed') return;
        submit.disabled = true;
        const token = dialogs.taskToken;
        const fresh = await refreshState(true);
        if (!dialogs.isCurrent(token)) return;
        if (fresh.adopted && confirmRotation()) dialogs.announce('授权状态已变化，请重新确认。');
        else dialogs.announce('授权状态已变化，请关闭后刷新核对。');
      };
      return true;
    }
    if (!confirmRotation()) toast('授权状态待核对，请刷新。');
    return;
  }

  const relGrantBtn = e.target.closest('[data-grant-release]');
  if (relGrantBtn) {
    const gid = relGrantBtn.dataset.grantRelease;
    const grant = snap.grants.find(g => g.id === gid);
    if (!grant) return;
    const confirm = buildActionConfirm('release', grant, snap);
    const release = force => saveModal(() => api.releaseGrant(gid, { force, expectedStatus: confirm.expectedStatus }),
      res => gid + ' · ' + (grant.status === 'standby' ? '已收回待命授权，不影响当前登录。' :
        interpretDeliveryOutcome(res, 'release').message) + (res.deliveryState ? ' · ' + res.deliveryState : ''));
    openModal(confirm.title, `<p class="review-copy">${esc(confirm.message)}<br>${esc(gid)}</p>`,
      `<button class="btn" data-modal-cancel>取消</button>
       ${grant.kind === 'lease' ? '<button id="rel-force" class="btn btn--danger">强制收回…</button>' : ''}
       <button class="btn btn--primary" id="rel-ok">${esc(confirm.title)}</button>`);
    $('#rel-ok').onclick = () => release(false);
    if ($('#rel-force')) $('#rel-force').onclick = () => {
      const force = buildActionConfirm('forceRelease', grant, snap);
      openModal(force.title, `<p class="review-copy">${esc(force.message)}</p>`,
        '<button class="btn" data-modal-cancel>取消</button><button id="force-ok" class="btn btn--danger">确认强制收回</button>');
      $('#force-ok').onclick = () => release(true);
    };
  }
});

// --- Platform error inbox ---
const reportNames = { manual: '反馈', crash: '崩溃', error: '错误' };
const reportStates = { new: '新', triaged: '处理中', resolved: '已解决', ignored: '已忽略' };
const serverState = r => r.resolvedAt ? '已处理' : r.reopened ? '复发' : '未处理';
function options(labels, selected) {
  return Object.entries(labels).map(([v, label]) => `<option value="${v}" ${v === selected ? 'selected' : ''}>${label}</option>`).join('');
}
async function refreshErrorSummary() {
  const current = state.snap;
  try {
    const { newReports, openServerErrors } = await api.errorLogs('error-logs/summary');
    if (current !== state.snap || state.snap?.role !== 'platform') return;
    const badge = $('#nav-error-count');
    badge.textContent = newReports + openServerErrors;
    badge.hidden = !(newReports + openServerErrors);
    if ($('#report-count')) {
      $('#report-count').textContent = newReports;
      $('#server-count').textContent = openServerErrors;
    }
  } catch (err) {
    if (state.tab === 'errors') toast(err.message, 'error');
  }
}

function errorTime(t) {
  const iso = new Date(t * 1000).toISOString();
  return `<span class="num muted" title="${fmtDateTime(iso)}">${fmtRelative(iso)}</span>`;
}
function renderErrors() {
  if ($('#error-list')) { $('#error-list').refresh(); return; }
  $('#workspace').innerHTML = `<div class="panel"><div class="panel__head"><div class="toolbar">
    <div class="segmented" id="error-tabs">
      <button class="segmented__item is-active">客户端上报 (<span id="report-count">…</span>)</button>
      <button class="segmented__item">服务端错误 (<span id="server-count">…</span>)</button>
    </div>
    ${tenantFilter('report-tenant', draft('reports', { offset: 0 }).tenantId)}
    <input type="search" class="input input--search" id="error-search" placeholder="搜索反馈和错误…">
    <select class="input" aria-label="状态" id="error-filter"></select>
    <select class="input" aria-label="类型" id="error-kind">${options({'':'全部类型', ...reportNames})}</select>
    </div></div><div id="error-list"></div></div>`;
  const slot = $('#error-list'), search = $('#error-search'), filter = $('#error-filter'), kind = $('#error-kind');
  const tabs = [...$('#error-tabs').children];
  const tenant = $('#report-tenant');
  const view = draft('inbox', { tab: 0 });
  let client, filters, timer;
  function selectTab(i) {
    clearTimeout(timer);
    detailRequests.abort();
    view.tab = i;
    tabs.forEach((b, j) => b.classList.toggle('is-active', i === j));
    client = i === 0;
    filters = draft(client ? 'reports' : 'server', { offset: 0 });
    filter.innerHTML = options(client ? { '':'全部状态', ...reportStates } : { all:'全部状态', open:'未处理', resolved:'已处理' }, filters.status);
    kind.hidden = tenant.hidden = !client;
    kind.value = filters.kind || '';
    search.value = filters.q || '';
    slot.replaceChildren();
    load();
  }
  async function load() {
    if (!slot.isConnected || search.dataset.composing) return;
    const task = historyRequests.next(client ? 'reports' : 'server');
    const path = client ? 'client-reports' : 'server-errors';
    try {
      const page = client ? await api.listReports(pageQuery(filters), task) :
        await api.errorLogs(path + '?' + new URLSearchParams({ q: search.value.trim(), state: filter.value, limit: 100 }));
      if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
      if (client && filters.offset && filters.offset >= page.total) {
        filters.offset = Math.max(0, Math.ceil(page.total / pageSize) - 1) * pageSize;
        return load();
      }
      const rows = client ? page.items : page;
      const columns = client ? ['编号','类型','标题','用户 / 设备','版本 / 系统','状态','时间'] : ['级别','组件','消息','次数','首次出现','最近出现','状态'];
      const table = rows.length ? `<div class="table-wrap"><table><thead><tr>${columns.map(c => `<th>${c}</th>`).join('')}</tr></thead><tbody>${rows.map(r => {
        const id = r.id || r.fingerprint;
        const title = r.title || r.description || r.message || '无标题';
        const type = client ? reportNames[r.kind] : r.level === 'panic' ? '崩溃' : '错误';
        const color = client ? {manual:'brand',error:'warn',crash:'danger'}[r.kind] : r.level === 'panic' ? 'danger' : 'warn';
        const badge = `<span class="badge badge--${color}">${type}</span>`;
        return `<tr tabindex="0" data-error="${esc(id)}">
          ${client ? `<td class="mono">${esc(id)}</td><td>${badge}</td>` : `<td>${badge}</td><td>${esc(r.component)}</td>`}
          <td><div class="cell-main error-title" title="${esc(title)}">${esc(title)}</div>${client && r.count > 1 ? ' ×' + r.count : ''}</td>
          ${client ? `<td>${r.verified ? esc(r.tenantId + ' / ' + r.deviceId) : '<span class="badge badge--neutral">未验证</span>'}</td>
            <td>${esc(r.appVersion)} / ${esc(r.os)}</td><td>${reportStates[r.status]}</td><td>${errorTime(r.createdAt)}</td>` :
          `<td>${r.count}</td><td>${errorTime(r.firstSeen)}</td><td>${errorTime(r.lastSeen)}</td><td>${serverState(r)}</td>`}</tr>`;
      }).join('')}</tbody></table></div>` : '<div class="empty"><div class="empty__title">暂无记录</div></div>';
      preserveView(() => { slot.innerHTML = table + (client ? pager(page.total, filters.offset) : ''); });
      slot.onclick = e => {
        if (client && movePage(e, filters, load)) return;
        const id = e.target.closest('[data-error]')?.dataset.error;
        if (id) openError(path + '/' + encodeURIComponent(id), client, slot);
      };
      slot.onkeydown = e => { if (e.key === 'Enter' && e.target.dataset.error) e.target.click(); };
    } catch (err) {
      if (historyRequests.isCurrent(task) && slot.isConnected) {
        toast(err.message, 'error');
        return false;
      }
    }
  }
  slot.refresh = load;
  tabs.forEach((b,i) => { b.onclick = () => selectTab(i); });
  function changed(e) {
    if (e.isComposing) return;
    clearTimeout(timer);
    historyRequests.abort();
    detailRequests.abort();
    Object.assign(filters, { offset: 0, q: search.value, status: filter.value,
      kind: client ? kind.value : '', tenantId: client ? tenant.value : '' });
    timer = setTimeout(load, e.target === search ? 250 : 0);
  }
  search.oninput = search.oncompositionend = changed;
  tenant.onchange = filter.onchange = kind.onchange = changed;
  selectTab(view.tab);
}

export function reportChanges(base, values) {
  const patch = { expectedVersion: base.version };
  for (const key of ['status', 'adminNote']) {
    if (values[key] !== (base[key] || '')) patch[key] = values[key];
  }
  return patch;
}

function occurredText(value) {
  const ms = Date.parse(value);
  if (!value || !Number.isFinite(ms)) return '未提供有效时间';
  return fmtDateTime(new Date(ms).toISOString()) + (ms > clock.now() + 300000 ? '（客户端时间偏快）' : '');
}

async function openError(path, client, slot) {
  const task = detailRequests.next(path);
  try {
    const r = await api.errorLogs(path);
    if (!detailRequests.isCurrent(task) || !slot.isConnected || modal.open) return;
    const draftKey = 'note:' + path;
    const local = drafts.get(draftKey);
    const p = r.payload || {}, d = p.diagnostics || {};
    const block = (title, value, id, filter = '') => value ? `<details><summary>${title}</summary>
      ${filter} <button class="btn" data-copy="${id}">复制</button><pre id="${id}" class="mono">${esc(value)}</pre></details>` : '';
    const stack = block('崩溃栈', p.crash?.stack || r.stack, 'error-stack');
    const logs = block('客户端日志', p.logs, 'error-logs', `<select id="log-level" aria-label="日志级别">${options({'':'全部级别', ERROR:'错误', WARN:'警告', INFO:'信息'})}</select>`);
    const json = value => value && JSON.stringify(value, null, 2);
    const details = client ? `<div class="toolbar">${reportNames[r.kind]} · 服务端接收 ${errorTime(r.createdAt)} · 客户端报告发生时间 ${esc(occurredText(p.occurredAt))}
      <select class="input" aria-label="处理状态" id="report-status">${options(reportStates,local?.status ?? r.status)}</select></div>
      <strong>${esc(r.title)}</strong><pre>${esc(r.description || '未填写描述')}</pre>
      <div>联系方式　${esc(r.contact || '未填写')}</div>
      <div>环境　${esc([r.appVersion,r.os,r.arch,r.tenantId || '未验证',r.deviceId,d.connection,d.lifecycle?.intent,d.authMode].filter(Boolean).join(' / '))}</div>
      ${stack}${logs}${block('界面错误',json(p.uiErrors),'error-ui')}${block('诊断信息',json(d),'error-data')}
      <label class="field">管理员备注<textarea class="input" maxlength="4000" id="report-note">${esc(local?.adminNote ?? r.adminNote)}</textarea></label>
      <div class="review-copy" id="report-version" role="status"></div>` :
      `<div>${serverState(r)} · 共 ${r.count} 次 · ${errorTime(r.lastSeen)}</div><pre>${esc(r.message)}</pre>${stack}${block('最近上下文', r.context, 'error-context')}`;
    openModal(client ? r.id : '服务端错误 · ' + r.component, `<div class="form-stack">${details}</div>`,
      `<button class="btn btn--danger" id="error-delete">删除</button>
       ${client ? `<a class="btn" href="/api/${path}/download" download>下载 JSON</a>` : ''}
       ${client || !r.resolvedAt ? `<button class="btn btn--primary" id="error-save">${client ? '保存' : '标记已处理'}</button>` : ''}`);
    modal.classList.add('error-detail');
    for (const b of modal.querySelectorAll('[data-copy]')) {
      b.onclick = async () => toast(await copyText($('#' + b.dataset.copy).textContent) ? '已复制' : '复制失败');
    }
    if (logs) $('#log-level').onchange = e => {
      $('#error-logs').textContent = p.logs.split('\n').filter(l => !e.target.value || l.includes(' ' + e.target.value + ' ')).join('\n');
    };
    let base = r;
    const values = () => ({ status: $('#report-status').value, adminNote: $('#report-note').value });
    function showVersion(conflict) {
      const el = $('#report-version');
      el.classList.toggle('form-error', conflict);
      el.textContent = '服务端版本 ' + base.version + (conflict
        ? ' 已变化。本地草稿已保留，请对照后再保存。\n远端状态 ' + reportStates[base.status] + '\n远端备注 ' + (base.adminNote || '空') : '');
    }
    if (client) {
      const remember = () => {
        const patch = reportChanges(base, values());
        if (Object.keys(patch).length === 1) drafts.delete(draftKey);
        else drafts.set(draftKey, patch);
      };
      $('#report-note').oninput = $('#report-status').onchange = remember;
      showVersion(!!local && local.expectedVersion !== base.version);
    }
    const del = $('#error-delete'), save = $('#error-save');
    const back = document.createElement('button');
    back.className = 'btn';
    back.textContent = '返回详情';
    modalFoot.append(back);
    function deleting(active) {
      back.hidden = !active;
      if (save) save.hidden = active;
      del.textContent = active ? '确认永久删除' : '删除';
      modalBody.inert = active;
      dialogs.announce(active ? '删除后无法恢复，确定继续吗？' : '');
      (active ? back : del).focus();
    }
    back.hidden = true;
    back.onclick = () => deleting(false);
    function escape(e) {
      if (!back.isConnected || back.hidden || dialogs.pending || (e.type === 'keydown' && e.key !== 'Escape')) return;
      e.preventDefault();
      e.stopImmediatePropagation();
      deleting(false);
    }
    modal.addEventListener('keydown', escape, { capture: true, signal: task.signal });
    modal.addEventListener('cancel', escape, { capture: true, signal: task.signal });
    async function change(remove) {
      const patch = client && !remove && reportChanges(base, values());
      if (patch && Object.keys(patch).length === 1) return dialogs.announce('没有待保存的更改');
      const result = await dialogs.runPending(async () => {
        if (!remove) return client ? api.errorLogs(path, 'PATCH', patch) : api.errorLogs(path + '/resolve', 'POST', {});
        return api.errorLogs(client ? `${path}?expectedVersion=${base.version}` : path, 'DELETE');
      });
      if (result?.ok) {
        drafts.delete(draftKey);
        if (slot.isConnected) slot.refresh();
        refreshErrorSummary();
      } else if (result?.error?.status === 409 && client) {
        const request = dialogs.nextTask();
        del.disabled = true;
        save.disabled = true;
        try {
          const latest = await api.errorLogs(path);
          dialogs.update(request, () => {
            const edits = reportChanges(base, values());
            if (!('status' in edits)) $('#report-status').value = latest.status;
            if (!('adminNote' in edits)) $('#report-note').value = latest.adminNote || '';
            base = latest;
            $('#report-note').oninput();
            showVersion(true);
            del.disabled = save.disabled = false;
          });
        } catch {
          dialogs.announce('无法读取最新版本，草稿已保留，请重新打开详情。', request);
        }
      }
    }
    del.onclick = () => {
      if (back.hidden) return deleting(true);
      deleting(false);
      change(true);
    };
    if (save) save.onclick = () => change(false);
  } catch (err) {
    if (detailRequests.isCurrent(task)) toast(err.message, 'error');
  }
}
boot().finally(() => {
  const notice = consumeSessionChangeNotice();
  if (notice) toast(notice, 'error');
});
