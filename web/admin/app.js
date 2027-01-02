import { createAdministrators } from './administrators.js';
import { useKey, supportsKeys, cancelled } from '../passkeys.js';
import { createFinance } from './finance.js';
import { enter, flip, morph, refresh, startMotion } from '../motion.js';
import { api, createLatestRequest, consumeSessionChangeNotice, createServerClock, createStatePoller, setUnauthorizedHandler, setVerifyHandler, watchSessionChanges } from '../api.js';
import { createModalController } from '../modal.js';
import { createVerifier, needsStep, showSteps, signIn } from '../session.js';
import { createShopAdmin } from './shop.js';
import { probeFreshness, snapshotFreshness } from '../freshness.js';
import { formatDeviceLabel } from '../devices.js';
import { buildActionConfirm, interpretDeliveryOutcome, rented, validateGrantDraft } from '../grants.js';
import { createBudgetAdmin } from './budgets.js';
import { createDeletionAdmin } from './account-deletion.js';
import { migrationWarnings, preserveHiddenSettings, validateTenant, initialUserKind, tenantFields, tenantModePayload, userModeLabel } from './tenants.js';
import { createEgressAdmin } from './egress.js';
import { createIPAdmin } from './ip.js';
import { createAnnouncementAdmin } from './announcements.js';
import { createIncidentAdmin } from './openai-status.js';
import { createClientUpdates } from './client-updates.js';
import { createExclusiveAdmin } from './exclusive.js';
import { exclusiveForUser, exclusivePlan } from '../exclusive.js';
import { accountDetail, accountItems, accountList, accountStates, chooseAccounts } from './accounts.js';
import { createQuotaChart } from './quota-chart.js';
import { reportReads } from './report-reads.js';
import { swapAccount } from './mail-codes.js';
import { createVisits } from './churn.js';
import { createOverview } from './overview.js';
import { gather, names, plainDetail, sourceName, targetName, withRaw } from './words.js';
import { menu, menuItem, menuTrigger, startMenus } from '../menu.js';
import { createAccountLogin } from './account-login.js';
import { usageBatchOutcome } from './flows.js';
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
  accountModeMeta,
  grantKindMeta,
  grantStatusMeta,
  eventKindLabel,
  fmtOwner,
  labelled,
  dispatchModeMeta,
  fmtPlan,
  copyFrom,
  createToaster,
  fmtSystem,
  fmtTime,
  reveal,
  setBusy,
  ticked,
  healthMeta,
  probeLevelLabel,
  swapStatusMeta,
  swapSourceLabel,
  USAGE_TZ,
  usageRange,
  usageTotals,
  USAGE_STATUS,
  fmtTokens,
  fmtExactInt,
  fmtDurationCompact,
  toEpochMs,
  toISOTime,
  renderUsageTrendChart,
  renderQuotaHistorySVG,
} from '../format.js';

const $ = (sel, root = document) => root.querySelector(sel);
startMotion();
startMenus();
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
  deletionAttentionOnly: false,
  accountFilter: 'all',
  accountSearch: '',
  accountSort: '',
  accountKey: '', // the account shown on the right
  auditSubTab: 'audit',
  auditSearch: '',
  exitViews: null, // who looked at exit addresses, loaded on demand
  exitViewsController: null,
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

let targetRemoved; // of the open dialog, see onSnapshot
function openModal(title, bodyHTML, footHTML = '', { locked = false, onClose, accountId = '', onRemoved } = {}) {
  if (dialogs.pending) return;
  const trigger = modal.open ? undefined : document.activeElement;
  const key = controlKey(trigger);
  modal.classList.remove('error-detail');
  setModalLocked(locked);
  const task = dialogs.open({ title, bodyHTML, footHTML,
    trigger: trigger && (() => menuTrigger(trigger.isConnected ? trigger : findControl(key))),
    onClose() {
      modalBody.inert = false;
      delete modal.dataset.accountId;
      targetRemoved = null;
      closeResult = onClose?.();
    },
  });
  if (task && accountId) {
    modal.dataset.accountId = accountId;
    targetRemoved = onRemoved;
  }
  return task;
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

// --- Boot & Auth ---

function showView(name) {
  for (const id of ['boot', 'login', 'app']) {
    const el = $('#view-' + id), shown = id === name && el.hidden;
    el.hidden = id !== name;
    if (shown && id !== 'boot') refresh(el);
  }
}

// The console is for platform sessions only; ordinary users belong on the portal.
function leaveForPortal() {
  poller.stop();
  resetWorkspace();
  window.location.replace('/');
}

function syncStatus(status) {
  const { banner, badge, stale } = snapshotFreshness({ ...status, lastSyncedAt: status.lastSyncedAt || lastSync });
  $('#workspace').classList.toggle('is-stale-snapshot', stale);
  $('#sync-banner').hidden = !banner;
  $('#sync-banner').textContent = banner;
  lastSync = status.lastSyncedAt || lastSync;
  $('#page-meta').textContent = badge + (lastSync ? '，' + fmtTime(lastSync) : '');
  $('#btn-refresh').title = '刷新，' + $('#page-meta').textContent;
}

const poller = createStatePoller({
  clock, onStatusChange: syncStatus,
  // A dialog about one account closes when that account is removed, unless it
  // may have done that itself and finds out first.
  canPoll: () => !document.hidden && (!modal.open || (!modalLocked && !dialogs.pending && Boolean(modal.dataset.accountId))),
  onSnapshot(snap) {
    if (snap.role !== 'platform') {
      leaveForPortal();
      return;
    }
    if (state.snap?.role !== snap.role || state.snap?.tenantId !== snap.tenantId || state.snap?.selfTenantId !== snap.selfTenantId || state.snap?.loginInstance !== snap.loginInstance) {
      // Another tab changed the shared session. Discard stale forms and filters.
      resetWorkspace();
      showView('app');
    }
    for (const key of drafts.keys()) {
      if (key.startsWith('verify:')) drafts.delete(key);
    }
    const target = modal.dataset.accountId;
    if (modal.open && !modalLocked && target &&
        !snap.accounts.some(a => a.id === target) && !snap.exclusiveAccounts?.some(a => a.id === target) && !targetRemoved?.()) {
      closeModal();
      toast('账号已移除，已关闭相关窗口。');
    }
    state.snap = snap;
    if (!$('#workspace [data-composing]')) renderAll();
  },
  onError: (err) => toast(err.message || '刷新失败', 'error'),
});
const refreshState = poller.refresh;
document.addEventListener('visibilitychange', () => { if (!document.hidden) poller.wake(); });
window.addEventListener?.('online', () => poller.wake());
const deletions = createDeletionAdmin({
  snapshot: () => state.snap, openModal, closeModal, setModalLocked, toast, refreshState,
});
const openLogin = createAccountLogin({
  openModal, closeModal, snapshot: () => state.snap, refreshState, toast,
  async onSaved({ card, accountId, imported, moved }) {
    const previous = state.snap;
    if (!previous) return;
    if (card) {
      if (!['accounts', 'exclusive'].includes(state.tab) || ['pool', 'deleted'].includes(state.accountScope)) {
        state.tab = 'exclusive';
        state.accountScope = 'exclusive';
      }
    } else {
      state.tab = 'accounts';
      if (['exclusive', 'deleted'].includes(state.accountScope)) state.accountScope = 'pool';
      state.accountSearch = '';
      state.accountFilter = 'all';
      const search = $('#acc-search');
      if (search) search.value = '';
    }
    closeModal();
    renderAll();
    await refreshState(false);
    if (!state.snap || modal.open) return;
    if (['accounts', 'exclusive'].includes(state.tab)) {
      const id = card?.id || accountId || imported?.[0]?.accountId;
      if (id) {
        state.accountKey = (card ? 'exclusive:' : 'pool:') + id;
        renderAccountManagement(state.snap);
      }
      const row = [...document.querySelectorAll('[data-account-row]')].find((el) => el.dataset.accountRow === id);
      row?.scrollIntoView({ block: 'nearest' });
    }
    if (card) {
      const latest = state.snap !== previous && state.snap.exclusiveAccounts?.find((a) => a.id === card.id);
      if (latest?.canAssign) toast('授权已保存，额度已核验，可以分配', 'success');
      else if (latest?.status === 'assigned') toast('授权已更新，保留原有归属', 'success');
      else if (latest?.status === 'needs_relogin') toast('已保存，但额度核验要求重新授权，请核对工作区。', 'error');
      else toast(latest?.quotaError ? '已保存授权，' + latest.quotaError : '授权已保存，请核对列表中的额度状态。');
    } else {
      const saved = state.snap.accounts?.find((a) => a.id === accountId);
      if (imported) {
        toast(`已导入 ${imported.length} 个账号`, 'success');
      } else if (moved) toast(`${saved?.email || '账号'} 已转入「${(saved?.poolIds || []).map(id => state.snap.pools.find(p => p.id === id)?.name).filter(Boolean).join('、') || '号池'}」`, 'success');
      else toast(`已保存 ${saved?.email || saved?.label || '号池账号'}`, 'success');
    }
  },
});
const exclusive = createExclusiveAdmin({
  workspace: $('#workspace'), snapshot: () => state.snap, openModal, closeModal, setModalLocked,
  toast, refreshState, openLogin,
  redraw() {
    if ($('#account-list')) preserveView(() => renderAccountManagement(state.snap));
    else if (state.tab === 'overview') overview.render(true);
  },
  showList() {
    state.tab = 'exclusive';
    state.accountScope = 'exclusive';
    state.accountFilter = 'all';
    state.accountSearch = '';
    if ($('#acc-search')) $('#acc-search').value = '';
    renderAll();
  },
});
const finance = createFinance({ workspace: $('#workspace'), snapshot: () => state.snap, openModal, closeModal, setModalLocked, toast, clock, pageHead });
const shopAdmin = createShopAdmin({ workspace: () => $('#workspace'), snapshot: () => state.snap, openModal, closeModal, dialogs, toast, changed: () => overview.reload() });
const visits = createVisits({ workspace: $('#workspace'), toast, redraw: () => overview.draw(),
  navigate(tab) { state.tab = tab; renderAll(); },
});
const overview = createOverview({ visits: visits.summary, checks: exclusive.checks, workspace: () => $('#workspace'), snapshot: () => state.snap, clock, onTitle(title, about, done) {
  if (state.tab !== 'overview') return;
  $('#page-title').textContent = title;
  $('#page-about').textContent = about;
  $('#all-done').hidden = !done;
}, onCount(n) {
  $('#nav-todo-count').textContent = n;
  $('#nav-todo-count').hidden = !n;
} });
// A session opened with the management key has no two-step codes.
const verifyIdentity = createVerifier(() => !state.snap?.selfTenantId);
setVerifyHandler(verifyIdentity);
const egress = createEgressAdmin({ workspace: $('#workspace'), snapshot: () => state.snap, refreshState });
const ip = createIPAdmin({ workspace: $('#workspace'), snapshot: () => state.snap, egress, preserveView, onHead: pageHead, redraw: renderAll, openModal, closeModal, dialogs, runRow, toast });
/** A page below another one has a title of its own and a way back. */
function pageHead(title, back, { mono = false, actions = '' } = {}) {
  const button = $('#page-back'), slot = $('#page-actions');
  if (back !== undefined || !title) $('#page-back-text').textContent = back || '';
  if ((title || back) && $('#page-title').textContent !== title) $('#page-title').textContent = title;
  $('#page-title').classList.toggle('ip-mono', mono);
  button.hidden = !title;
  $('#btn-refresh').hidden = !!actions; // such a page has one of its own
  if (title) $('#sub-nav').hidden = true;
  if (slot.shown !== actions) { slot.innerHTML = actions; slot.shown = actions; }
}
$('#page-back').onclick = () => state.tab === 'finance' ? finance.back() : state.tab === 'churn' ? visits.back() : ip.back();
$('#page-actions').onclick = (e) => { const btn = e.target.closest('[data-ip-lookup]'); if (btn) ip.lookup(btn); };
const announcementAdmin = createAnnouncementAdmin({ workspace: $('#workspace'), openModal, closeModal, setModalLocked, toast, clock, tenants: () => state.snap.tenants });
const incidentAdmin = createIncidentAdmin({ workspace: $('#workspace'), openModal, closeModal, setModalLocked, toast });
const clientUpdates = createClientUpdates({ workspace: $('#workspace'), openModal, closeModal, setModalLocked, toast });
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

const administrators = createAdministrators({ workspace: $('#workspace'), openPerson, openPasswordReset, openModal, closeModal, dialogs,
  openConfirmDialog, toast, refreshState, signedIn, snap: () => state.snap,
  async useExisting(username) {
    await api.logout();
    returnToLogin();
    prepareLogin('account');
    $('#login-user').value = username;
    $('#login-pass').focus();
  },
});

function resetWorkspace() {
  verifyIdentity.cancel?.();
  administrators.close();
  workspaceGeneration++;
  pendingRows.clear();
  clearTimeout(grantTimer);
  login.abort();
  historyRequests.abort();
  detailRequests.abort();
  drafts.clear();
  renderedTab = lastSync = null;
  $('#sync-banner').hidden = true;
  $('#sync-banner').textContent = '';
  exclusive.reset();
  $('#deletion-alert').hidden = true;
  $('#deletion-alert-text').textContent = '';
  budgets.reset();
  ip.reset();
  pageHead();
  $('#page-title').textContent = '';
  egress.reset();
  clientUpdates.close();
  incidentAdmin.close();
  announcementAdmin.close();
  shopAdmin.reset();
  finance.close();
  visits.enter('');
  overview.reset();
  setModalLocked(false);
  dialogs.forceClose();
  abortUsage();
  state.usage = newUsageState();
  state.snap = null;
  state.tab = 'overview';
  state.accountFilter = 'all';
  state.accountScope = 'all';
  state.deletionAttentionOnly = false;
  state.accountSearch = '';
  state.accountSort = '';
  state.accountKey = '';
  state.auditSubTab = 'audit';
  state.auditSearch = '';
  clearExitViews();
  $('#workspace').replaceChildren();
  setNav(false);
  $('#sidebar-role').textContent = '';
  $('#page-meta').textContent = '';
}

function resetSensitiveFields() {
  $('#login-code').value = '';
  $('#login-code-field').hidden = true;
  for (const [field, button] of [['key', 'key'], ['pass', 'pass']]) {
    const input = $('#login-' + field);
    input.value = '';
    reveal($('#btn-toggle-' + button), input, false);
  }
}

function loginBusy(busy) {
  for (const el of document.querySelectorAll('#login-form button, #login-form input')) el.disabled = busy;
  setBusy($('#login-submit'), busy, '正在验证…');
}

let loginMode = 'account', second, consoleConfig = {};
const recover = new URLSearchParams(globalThis.location?.search).has('recover');
const allowKeys = () => supportsKeys() && consoleConfig.origin === location.origin;
function setLoginMode(mode) {
  login.abort();
  loginMode = mode;
  const primary = mode === 'account', key = mode === 'key', code = mode === 'code';
  for (const el of document.querySelectorAll('#login-form [data-login-show]')) {
    el.hidden = el.dataset.loginShow !== mode;
  }
  $('#login-code-field').hidden = !code;
  $('#login-error').hidden = true;
  $('#login-passkey').hidden = !primary || !allowKeys();
  $('#login-alternate').hidden = !(second?.totp && second.passkey && allowKeys() && !primary && !key);
  $('#login-alternate').textContent = code ? '改用通行密钥' : '改用验证码';
  $('#login-return').hidden = primary;
  $('#login-recovery').hidden = !primary || !(recover || consoleConfig.bootstrap);
  $('#login-submit').textContent = mode === 'passkey' ? '用通行密钥验证' : code ? '验证并登录' : '登录';
  $('#login-code').value = '';
  if (primary || key) { second = null; resetSensitiveFields(); }
  refresh($('#login-form'));
  if (primary) $('#login-user').focus();
  else if (key) $('#login-key').focus();
  else if (code) $('#login-code').focus();
  else $('#login-submit').focus();
}

let conditionalDue = 0;
function prepareLogin(mode = recover ? 'key' : 'account') {
  consoleConfig = {};
  setLoginMode(mode);
  startSuggestions();
}

async function readConfig(task) {
  const config = await api.consoleOptions({ signal: task.signal, timeoutMs: 5000 });
  if (!login.isCurrent(task)) return false;
  consoleConfig = config;
  if (loginMode === 'account') {
    $('#login-recovery').hidden = !config.bootstrap && !recover;
    $('#login-passkey').hidden = !allowKeys();
  }
  return true;
}

// Conditional requests can outlive their challenge while a tab is asleep.
// Restart only the suggestion, leaving anything typed into the form intact.
async function startSuggestions() {
  const task = login.next('prepare');
  let timer;
  const later = delay => {
    clearTimeout(timer);
    conditionalDue = Date.now() + delay;
    timer = setTimeout(() => {
      if (!document.hidden && login.isCurrent(task)) startSuggestions();
    }, delay);
  };
  task.signal.addEventListener('abort', () => { clearTimeout(timer); conditionalDue = 0; }, { once: true });
  try {
    if (consoleConfig.origin == null && !await readConfig(task)) return;
  } catch {
    if (login.isCurrent(task)) later(3000);
    return;
  }
  if (loginMode !== 'account' || !allowKeys()) return;
  try {
    if (!await PublicKeyCredential.isConditionalMediationAvailable?.() || !login.isCurrent(task)) return;
  } catch { return; }
  later(270000);
  try {
    const result = await useKey({ conditional: true, signal: task.signal });
    if (login.isCurrent(task)) signedIn(result);
  } catch (err) {
    if (!login.isCurrent(task) || cancelled(err)) return;
    if (err.code === 'passkey_invalid' || err.status === 401 || err.name === 'APIError' && err.status !== 429) {
      $('#login-error').textContent = err.message;
      $('#login-error').hidden = false;
    }
    later(err.status === 429 ? 60000 : 3000);
  }
}

document.addEventListener('visibilitychange', () => {
  if (!document.hidden && conditionalDue && Date.now() >= conditionalDue) startSuggestions();
});

$('#login-recovery').onclick = () => setLoginMode('key');
$('#login-return').onclick = () => prepareLogin('account');
$('#login-alternate').onclick = () => setLoginMode(loginMode === 'code' ? 'passkey' : 'code');
$('#login-passkey').onclick = () => submitLogin(true);

function returnToLogin() {
  poller.stop();
  resetWorkspace();
  $('#toast-region').replaceChildren();
  $('#login-error').hidden = true;
  loginBusy(false);
  resetSensitiveFields();
  showView('login');
  $('#auth-step').hidden = true;
  $('#auth-step').replaceChildren();
  $('#login-form').hidden = false;
  prepareLogin();
}

watchSessionChanges(returnToLogin);
setUnauthorizedHandler(status => {
  if (!$('#view-login').hidden) return;
  if (status === 403) {
    poller.stop();
    resetWorkspace();
    boot();
    return;
  }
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
    if (needsStep(err)) {
      if (recover) { returnToLogin(); return; }
      finishSteps(err.code === 'totp_setup_required' ? 'totp' : 'password');
      return;
    }
    $('#boot-error-msg').textContent = err.message || '连不上服务器，请检查网络或代理后重试';
    $('#boot-error').hidden = false;
  }
}

$('#btn-boot-retry').addEventListener('click', boot);

for (const [btnId, inputId] of [['#btn-toggle-key', '#login-key'], ['#btn-toggle-pass', '#login-pass']]) {
  $(btnId).addEventListener('click', () => {
    reveal($(btnId), $(inputId), $(inputId).type === 'password');
  });
}

$('#login-form').addEventListener('submit', event => {
  event.preventDefault();
  submitLogin(false);
});

async function submitLogin(discover) {
  if ($('#login-submit').disabled) return;
  const error = $('#login-error');
  const key = $('#login-key').value.trim(), username = $('#login-user').value.trim();
  const password = $('#login-pass').value, code = $('#login-code').value.trim();
  error.hidden = true;
  if (!discover && (loginMode === 'key' ? !key : !username || !password || loginMode === 'code' && !code)) {
    error.textContent = loginMode === 'key' ? '请输入管理密钥' : loginMode === 'code' ? '请输入验证码' : '请输入账号和密码';
    error.hidden = false;
    return;
  }
  const task = login.next(loginMode);
  loginBusy(true);
  try {
    let result;
    if (loginMode === 'account' && consoleConfig.origin == null) {
      try { if (!await readConfig(task)) return; }
      catch {
        if (!login.isCurrent(task)) return;
        loginBusy(false);
        error.textContent = '登录选项加载失败，请重试';
        error.hidden = false;
        startSuggestions();
        return;
      }
    }
    if (discover || loginMode === 'passkey') {
      result = await useKey({ options: discover ? undefined : second.passkey, signal: task.signal });
    } else if (loginMode === 'key') result = await api.login(key, task);
    else result = await signIn({ username, password, ...(code && { code }) }, task);
    if (login.isCurrent(task)) signedIn(result);
  } catch (err) {
    if (!login.isCurrent(task)) return;
    if (cancelled(err)) {
      if (discover) { loginBusy(false); startSuggestions(); }
      return;
    }
    $('#login-code').value = '';
    if (err.code === 'totp_required') {
      second = err;
      loginBusy(false);
      if (err.passkey && allowKeys()) { setLoginMode('passkey'); return; }
      if (err.totp !== false) { setLoginMode('code'); return; }
      error.textContent = '请换用支持通行密钥的浏览器，或请其他管理员重置登录方式。';
      error.hidden = false;
      return;
    }
    if (err.code === 'passkey_invalid' && !discover) {
      loginBusy(false);
      setLoginMode('account');
    }
    error.textContent = err.message || '登录失败';
    error.hidden = false;
  } finally {
    if (login.isCurrent(task)) {
      loginBusy(false);
      if (loginMode === 'account') startSuggestions();
    }
  }
}

function signedIn(result, temporary) {
  login.abort();
  if (state.snap) { poller.stop(); resetWorkspace(); }
  loginBusy(false);
  resetSensitiveFields();
  second = null;
  $('#login-user').value = '';
  if (result.role !== 'platform') return leaveForPortal();
  if (result.restricted) return finishSteps(result.restricted, temporary);
  boot();
}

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
  const snap = state.snap;
  if (!snap.selfTenantId) api.consoleOptions().then(config => {
    if (state.snap?.loginInstance !== snap.loginInstance || !config.bootstrap || modal.open) return;
    state.tab = 'administrators';
    renderAll();
    administrators.bootstrap();
  }).catch(() => {});
  $('#toast-region').replaceChildren();
  showView('app');
  syncStatus({ lastSyncedAt: Date.now() });
  renderAll();
  poller.start();
  shopAdmin.watch(n => {
    $('#nav-shop-count').textContent = n;
    $('#nav-shop-count').hidden = !n;
  });
}

/** Finishes what a restricted session has to do, then loads the console. */
function finishSteps(restricted, temporary) {
  showView('login');
  $('#login-form').hidden = true;
  $('#auth-step').hidden = false;
  const end = () => {
    $('#auth-step').hidden = true;
    $('#auth-step').replaceChildren();
    $('#login-form').hidden = false;
  };
  const steps = async () => {
    if (consoleConfig.origin == null) {
      try { consoleConfig = await api.consoleOptions(); } catch { /* The authenticator still works. */ }
    }
    if ($('#auth-step').hidden) return;
    await showSteps($('#auth-step'), restricted, {
      temporary, allowKey: allowKeys(),
      async leave() {
        try { await api.logout(); } catch { /* the session expires by itself */ }
        end();
        returnToLogin();
      },
      done() { end(); boot(); },
    });
    const leave = $('#auth-step [data-leave]');
    if (restricted !== 'password' || !leave) return;
    leave.className = 'link-btn';
    if (!temporary && consoleConfig.bootstrap && $('#step-old')) {
      const resume = document.createElement('a');
      resume.className = 'link-btn';
      resume.textContent = '用管理密钥继续设置';
      resume.href = '/admin/?recover';
      const links = document.createElement('div');
      links.className = 'setup-links';
      leave.before(links);
      links.append(resume, leave);
    }
  };
  steps().catch((err) => {
    if (err.status === 401) return;
    end();
    $('#login-error').textContent = err.message;
    $('#login-error').hidden = false;
  });
}

$('#btn-refresh').addEventListener('click', async () => {
  const btn = $('#btn-refresh');
  setBusy(btn, true);
  if (state.tab === 'usage') loadUsage({ quota: true });
  if (state.tab === 'audit' && state.auditSubTab === 'views') loadExitViews();
  egress.refresh();
  ip.refresh();
  if (state.tab === 'shop') shopAdmin.reload();
  if (state.tab === 'finance') await finance.reload();
  if (state.tab === 'errors') $('#error-list')?.resetOrder();
  visits.reload();
  overview.reload();
  if (state.tab === 'updates') clientUpdates.reload();
  if (state.tab === 'announcements') { incidentAdmin.reload(); announcementAdmin.reload(); }
  const { adopted } = await refreshState(false);
  setBusy(btn, false);
  if (adopted) ticked(btn);
});

// Exclusive account events are stored under stable IDs; older events are
// already stored in Chinese. Unknown values are shown as stored.
const AUDIT_ACTIONS = {
  'announcement.create': '发布公告', 'announcement.edit': '修改公告', 'announcement.withdraw': '撤回公告',
  'openai_status.change': '修改 OpenAI 故障提醒',
  'churn.copy': '请求复制回访话术', 'churn.mark': '标记已联系', 'churn.undo': '恢复回访提醒',
  'exclusive.add': '添加独享账号', 'exclusive.login': '独享账号授权', 'exclusive.refresh': '独享账号续签',
  'exclusive.move': '转入号池', 'exclusive.move_failed': '没有转入号池',
  'exclusive.assign': '分配独享账号', 'exclusive.discard': '删除独享账号', 'exclusive.deliver': '下发独享账号',
  'exclusive.current_set': '设置当前账号', 'exclusive.auto_switch_set': '设置自动换号', 'exclusive.auto_switch': '自动换号',
  'exclusive.password_fill': '自动填写密码', 'exclusive.password_view': '查看独享账号密码', 'exclusive.mail_code': '读取独享账号的邮箱验证码', 'exclusive.mail_enter': '填写独享账号的邮箱验证码', 'exclusive.mail_visit': '取得查邮件用的资料', 'exclusive.mail_site': '修改取件网站',
  'exclusive.login_start': '开始在电脑上登录', 'exclusive.device_login': '电脑登录成功', 'exclusive.login_failed': '电脑登录失败',
  'exclusive.device_renew': '电脑上的登录续签', 'exclusive.device_fetch': '电脑取回登录', 'exclusive.device_lost': '电脑上的登录失效', 'exclusive.device_revoke': '撤销电脑上的登录',
  'exclusive.fault': '独享账号异常', 'exclusive.edit': '修改独享账号资料', 'exclusive.client_login': '修改独享登录方式', 'exclusive.signin_rules': '修改登录页识别规则',
  '创建租户': '创建用户', '更新租户': '更新用户',
  'client_update.test': '推送客户端测试版', 'client_update.all': '客户端转为正式版', 'client_update.hold': '暂停推送客户端',
  'badges.mode': '修改徽章开放范围',
  'tenant.insider': '修改内测用户',
  'egress.view_list': '查看设备列表的出口 IP', 'egress.view_current': '查看用户的当前出口 IP',
  'egress.view_history': '查看出口 IP 历史', 'egress.view_overview': '查看 IP 观测', 'egress.view_address': '查看 IP 详情',
  'ip.rules': '修改 IP 规则', 'ip.confirm': '确认停用', 'ip.pass': '放行 IP 规则', 'ip.unpass': '取消放行', 'ip.continue': '低分继续使用', 'shop.cover': '改为按售后处理',
  'shop.order': '下单', 'shop.cancel': '取消订单', 'shop.complete': '完成人工服务', 'shop.reissue': '补发独享账号', 'shop.answer': '回复售后申请', 'shop.refund': '订单退款',
  'shop.product_add': '新建商品', 'shop.product_update': '修改商品', 'shop.product_delete': '删除商品', 'shop.settings': '修改商店设置', 'shop.auto_reissue': '自动补发开关',
  'wallet.adjust': '调整余额', 'wallet.topup_refund': '充值退款', 'wallet.topup_refund_result': '确认退款结果',
  'client_report.create': '提交反馈', 'client_report.update': '更新反馈', 'client_report.delete': '删除反馈',
  'server_error.resolve': '解决服务端错误', 'server_error.reopen': '撤回已解决', 'server_error.delete': '删除服务端错误',
  'invite.create': '新建邀请码', 'invite.update': '修改邀请码', 'invite.goal': '修改邀请奖励',
  'price_group.add': '新建价格组', 'price_group.update': '修改价格组', 'price_group.delete': '删除价格组', 'price_group.members': '调整价格组成员', 'price_group.keep_old': '现有用户保留原价',
  'levels.open': '会员开放范围', 'levels.update': '修改会员等级', 'levels.prices': '修改会员价', 'levels.user': '给用户定级',
  'coupons.open': '优惠券开放范围', 'coupons.add': '新建优惠券活动', 'coupons.update': '修改优惠券活动', 'coupons.stop': '停用优惠券活动', 'coupons.give': '发优惠券', 'coupons.take': '收回优惠券',
  'gift.card.report': '投诉贺卡', 'gift.card.view': '查看被投诉的贺卡', 'gift.card.keep': '保留贺卡', 'gift.card.hide': '隐藏贺卡',
  'teams.open': '拼团开放范围', 'teams.offer': '拼团设置', 'team.start': '开团', 'team.join': '参团', 'team.refund': '拼团退款', 'team.end': '结束拼团',
  'gifts.open': '礼品码开放范围', 'gifts.make': '生成礼品码', 'gifts.export': '导出礼品码', 'gifts.disable': '停用或启用礼品码', 'gift.buy': '买礼品码', 'gift.redeem': '兑换礼品码', 'gift.return': '退回礼品码', 'gift.refund': '礼品码退款',
};
const auditAction = (action) => AUDIT_ACTIONS[action] || action;
function auditActor(actor) {
  const who = (id) => state.snap?.tenants?.find((t) => t.id === id)?.name || shortID(id, 10);
  if (actor === 'platform_key') return '管理密钥';
  if (actor?.startsWith('admin:')) return '管理员 ' + who(actor.slice(6));
  if (actor === 'platform') return '平台管理员（历史记录）';
  if (actor === 'scheduler' || actor?.startsWith('system:')) return '系统任务';
  if (actor?.startsWith('platform:')) return '管理员 ' + who(actor.slice(9));
  if (actor?.startsWith('tenant:')) return '用户 ' + who(actor.slice(7));
  if (actor?.startsWith('device:')) return '电脑 ' + (state.snap?.devices?.find(d => d.id === actor.slice(7))?.name || shortID(actor.slice(7), 10));
  if (actor?.startsWith('shop:')) return '商店自动';
  return actor;
}

// The log stores stable IDs. Translate the words this page shows for them.
export function auditQuery(text, tenants = []) {
  const q = text.replace(/^(管理员|用户)\s+(?=\S)/, '');
  const action = Object.entries(AUDIT_ACTIONS).find(([, name]) => name === text)?.[0];
  const actor = { '管理员': 'admin:', '平台密钥': 'platform_key', '管理密钥': 'platform_key', '平台管理员（历史记录）': 'platform', '平台管理员': 'platform',
    '系统任务': 'scheduler', '系统': 'scheduler', '用户': 'tenant:', '设备': 'device:', '电脑': 'device:', '商店自动': 'shop:' };
  return action || (Object.hasOwn(actor, text) ? actor[text] : tenants.find(t => t.name === q)?.id || text);
}

// Off screen on narrow layouts, the closed navigation must not take focus.
const narrowNav = window.matchMedia('(max-width: 900px)');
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

// Pages that belong together share one entry in the navigation.
const families = {
  tenants: [['tenants', '客户'], ['administrators', '管理员']],
  pools: [['pools', '号池'], ['swaps', '换号申请'], ['budgets', '个人额度']],
  devices: [['devices', '电脑'], ['grants', '授权'], ['egress', 'IP 观测'], ['updates', '客户端更新'], ['announcements', '公告']],
  audit: [['audit', '操作记录'], ['errors', '错误与反馈']],
};
$('#sub-nav').addEventListener('click', (e) => {
  const btn = e.target.closest('[data-tab]');
  if (!btn || btn.dataset.tab === state.tab) return;
  state.tab = btn.dataset.tab;
  renderAll();
  $('#sub-nav [data-tab="' + state.tab + '"]')?.focus({ preventScroll: true });
});

$('#btn-primary-cta').addEventListener('click', () => {
  const isPlatform = state.snap && state.snap.role === 'platform';
  if (state.tab === 'finance' && isPlatform) {
    finance.write();
  } else if (state.tab === 'announcements' && isPlatform) {
    announcementAdmin.write();
  } else if (state.tab === 'administrators' && isPlatform) {
    administrators.add();
  } else if (state.tab === 'tenants' && isPlatform) {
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
  const data = Object.entries(el.dataset).filter(([k]) => !['origText', 'composing', 'busy', 'done', 'copyText', 'key'].includes(k));
  return data.length ? JSON.stringify(data) : '';
}
function findControl(key) {
  return key && [...$('#workspace').querySelectorAll(focusTargets)].find(el => controlKey(el) === key);
}

// Redrawing replaces a row's buttons. Track the operation by its control key
// so that the new button stays busy and cannot send a second request.
const pendingRows = new Map();
export function markPendingRows() {
  if (!pendingRows.size) return;
  // A single action can appear in the list and twice in its detail pane.
  for (const btn of $('#workspace').querySelectorAll('button')) {
    const pending = pendingRows.get(controlKey(btn));
    if (pending && !btn.disabled) {
      pending.buttons.add(btn);
      setBusy(btn, true, pending.label);
    }
  }
}
export async function runRow(btn, label, name, operation, { refreshOnError = false } = {}) {
  const key = controlKey(btn);
  if (pendingRows.has(key)) return;
  const generation = workspaceGeneration;
  const pending = { buttons: new Set([btn]), label };
  pendingRows.set(key, pending);
  setBusy(btn, true, label);
  markPendingRows();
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
      for (const button of pending.buttons) setBusy(button, false);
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

// Two tabs that share one page. Going between them is a filter, not a new page.
const pageOf = tab => tab === 'exclusive' ? 'accounts' : tab;
const navOrder = tab => [...document.querySelectorAll('#sidebar-nav [data-tab]')].findIndex(btn => btn.dataset.tab === navTab(tab));
const navTab = tab => ({ administrators: 'tenants', churn: visits.origin(), exclusive: 'accounts', swaps: 'pools', budgets: 'pools', grants: 'devices', egress: 'devices', updates: 'devices', announcements: 'devices', errors: 'audit' }[tab] || tab);

function renderAll() {
  if (!state.snap) return;
  if (renderedTab === pageOf(state.tab)) return preserveView(drawPage);
  const from = renderedTab;
  if (from === 'churn' || from === 'finance') pageHead();
  finance.close();
  renderedTab = pageOf(state.tab);
  historyRequests.abort();
  detailRequests.abort();
  $('#workspace').replaceChildren();
  drawPage();
  // The page comes from the side its entry in the navigation is on.
  if (from) enter($('#workspace'), { y: 10 * (Math.sign(navOrder(state.tab) - navOrder(from)) || 1) });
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
  $('#sidebar-role').textContent = snap.tenantName || '管理员';

  for (const btn of document.querySelectorAll('[data-platform-only="true"]')) {
    btn.hidden = !isPlatform;
  }
  if (!isPlatform && ['churn', 'exclusive', 'accounts', 'administrators', 'tenants', 'pools', 'swaps', 'errors', 'usage', 'budgets', 'egress', 'updates', 'announcements', 'shop', 'finance'].includes(state.tab)) {
    state.tab = 'overview';
  }

  if (isPlatform) refreshErrorSummary();
  const attention = isPlatform && ['accounts', 'exclusive'].includes(state.tab) && snap.summary.deletionAttention;
  $('#deletion-alert').hidden = !attention;
  $('#deletion-alert-text').textContent = attention
    ? `${attention} 个已删除的账号还没退出登录，请在 ChatGPT 设置里退出所有设备` : '';
  // Nav badges
  for (const btn of document.querySelectorAll('#sidebar-nav .nav__item')) {
    btn.classList.toggle('is-active', btn.dataset.tab === navTab(state.tab));
  }
  const alerts = { size: accountItems(snap, { clock }).filter(i => i.wrong).length };
  const alertEl = $('#nav-alert-count');
  alertEl.textContent = String(alerts.size);
  alertEl.hidden = !alerts.size;
  const swapEl = $('#nav-swap-count');
  const pendingSwaps = snap.summary.pendingSwapRequests || 0;
  swapEl.textContent = String(pendingSwaps);
  swapEl.hidden = !(pendingSwaps > 0);
  $('#nav-ip-count').textContent = String(snap.ipAttention || 0);
  $('#nav-ip-count').hidden = !snap.ipAttention;

  // Topbar title & primary action
  const metaMap = {
    overview: ['总览', '添加账号'],
    churn: ['客户回访', ''],
    accounts: ['账号', '添加账号'],
    exclusive: ['账号', '添加账号'],
    tenants: ['用户', '新建用户'],
    administrators: ['用户', '添加管理员'],
    pools: ['号池', '新建号池'],
    swaps: ['号池', ''],
    budgets: ['号池', '设置额度'],
    devices: ['电脑', ''],
    egress: ['电脑', ''],
    updates: ['电脑', ''],
    announcements: ['电脑', '写公告'],
    grants: ['电脑', '发放授权'],
    shop: ['商店', ''],
    finance: ['财务', '记一笔'],
    usage: ['用量', ''],
    errors: ['记录', ''],
    audit: ['记录', ''],
  };
  const [title, ctaLabel] = metaMap[state.tab] || metaMap.overview;
  if (state.tab !== 'overview') {
    if (state.tab !== 'egress' || !$('#ip-address, #exit-rows')) $('#page-title').textContent = title;
    $('#page-about').textContent = '';
    $('#all-done').hidden = true;
  }
  $('#btn-badge-mode').hidden = state.tab !== 'tenants' || !isPlatform;
  $('#btn-primary-cta').hidden = !ctaLabel;
  $('#btn-primary-cta-text').textContent = ctaLabel;
  const family = families[navTab(state.tab)];
  $('#sub-nav').hidden = !family;
  morph($('#sub-nav'), (family || []).map(([id, name]) => `<button type="button" class="segmented__item${id === state.tab ? ' is-active' : ''}" data-key="${id}" data-tab="${id}" ${id === state.tab ? 'aria-current="page"' : ''}>${name}</button>`).join(''));
  // A poll must not bring the top rows into view and mark them read.
  if (!$('#error-list')) $('#sub-nav .is-active')?.scrollIntoView?.({ block: 'nearest', inline: 'center' });

  const ws = $('#workspace');
  if (state.tab !== 'usage') abortUsage();
  clearTimeout(grantTimer);
  if (['overview', 'grants'].includes(state.tab)) {
    const delay = nextGrantExpiry(snap.grants, clock.now());
    if (Number.isFinite(delay)) grantTimer = setTimeout(renderAll, Math.min(Math.ceil(delay), 2147483647));
  }
  if (state.tab !== 'overview') overview.render(false);
  visits.enter(isPlatform && ['overview', 'churn'].includes(state.tab) ? state.tab : '');

  if (state.tab !== 'administrators') administrators.close();
  if (state.tab !== 'budgets') budgets.reset();
  if (state.tab !== 'shop') shopAdmin.close();
  if (state.tab !== 'egress') ip.leave();
  if (state.tab !== 'devices' && state.tab !== 'egress') egress.close();
  if (state.tab !== 'updates') clientUpdates.close();
  if (state.tab !== 'announcements') { incidentAdmin.close(); announcementAdmin.close(); }
  if (state.tab !== 'audit' || !isPlatform) clearExitViews();
  switch (state.tab) {
    case 'overview':
      overview.render(true);
      break;
    case 'accounts':
    case 'exclusive':
      renderAccountManagement(snap);
      break;
    case 'churn':
      pageHead('客户回访', visits.origin() === 'tenants' ? '用户' : '总览');
      visits.draw();
      break;
    case 'administrators':
      administrators.show(snap);
      break;
    case 'tenants':
      morph(ws, '<div><div class="tools tools--end"><button class="link-btn" data-visit="all">客户回访<svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button></div>' + renderTenants(snap) + '</div>');
      break;
    case 'pools':
      morph(ws, renderPools(snap));
      break;
    case 'devices':
      drawDevices(ws, snap);
      if (isPlatform) egress.list(snap);
      break;
    case 'egress':
      ip.show();
      break;
    case 'announcements':
      incidentAdmin.show();
      announcementAdmin.show();
      break;
    case 'updates':
      clientUpdates.show();
      break;
    case 'finance':
      finance.show();
      break;
    case 'shop':
      shopAdmin.show();
      break;
    case 'grants':
      morph(ws, renderGrants(snap));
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
    if (a.status === 'fault') alerts.set('exclusive:' + a.id, '独享登录异常');
  }
  return alerts;
}

// --- Accounts Tab ---

const wideDetail = window.matchMedia('(min-width: 1240px)');
wideDetail.addEventListener?.('change', () => { if ($('#account-list')) renderAccountManagement(state.snap); });

function renderAccountManagement(snap) {
  const scope = state.tab === 'exclusive' ? 'exclusive' : state.accountScope;
  if (!$('#account-segments')) {
    $('#workspace').innerHTML = `
      <div class="accounts-page"><div class="accounts-page__list">
        <div class="tools">
          <div class="segmented" id="account-segments" role="group" aria-label="账号用途">
            <button type="button" class="segmented__item" data-tab="accounts" data-scope="all">全部 <span class="num"></span></button>
            <button type="button" class="segmented__item" data-tab="exclusive" data-scope="exclusive">独享 <span class="num"></span></button>
            <button type="button" class="segmented__item" data-tab="accounts" data-scope="pool">号池 <span class="num"></span></button>
            <button type="button" class="segmented__item" data-tab="accounts" data-scope="deleted">已删除</button>
          </div>
          <button type="button" class="link-btn" data-fin="batch">批量补填成本</button>
          <div class="tools__more" id="account-tools">
            <input type="search" class="input input--search" id="acc-search" aria-label="搜索账号" placeholder="搜索" value="${esc(state.accountSearch)}">
            <select class="select" id="acc-state" aria-label="按状态筛选"></select>
            <select class="select" id="acc-sort" aria-label="账号排序">
              <option value="">最近添加优先</option>
              <option value="expiry" ${state.accountSort === 'expiry' ? 'selected' : ''}>最早到期优先</option>
            </select>
            <span id="account-menu"></span>
          </div>
        </div>
        <div id="account-list"></div>
        <div id="deleted-accounts-slot" hidden></div></div>
        <aside class="detail" id="account-detail" aria-labelledby="detail-title"></aside></div>`;
  }
  const items = accountItems(snap, { clock, checks: exclusive.checks }), count = { all: items.length, exclusive: snap.exclusiveAccounts?.length || 0, pool: snap.accounts.length };
  for (const btn of document.querySelectorAll('#account-segments [data-scope]')) {
    btn.classList.toggle('is-active', btn.dataset.scope === scope);
    btn.setAttribute('aria-pressed', String(btn.dataset.scope === scope));
    const n = $('.num', btn);
    if (n) n.textContent = count[btn.dataset.scope];
  }
  morph($('#account-menu'), menu('accounts', '更多操作', menuItem('data-usage-all', '检测号池', { icon: 'i-check' }) +
    (snap.clientLogin ? menuItem('data-exclusive="settings"', `独享登录方式：${{ on: '用户电脑', test: '仅内测' }[snap.clientLogin] || '服务器'}`, { icon: 'i-key' }) : ''), { cls: 'btn btn--icon' }));
  const history = $('#deleted-accounts-slot'), deleted = scope === 'deleted';
  history.hidden = !deleted;
  $('#account-list').hidden = $('#account-tools').hidden = deleted;
  if (deleted) deletions.history(history, state.deletionAttentionOnly);
  const pools = scope === 'pool' ? ['all', 'alert', 'idle', 'shared', 'leased'] : scope === 'exclusive' ? ['all', 'alert', 'ready', 'assigned'] : Object.keys(accountStates);
  if (!pools.includes(state.accountFilter)) state.accountFilter = 'all';
  setSelectOptions($('#acc-state'), pools.map(k => [k, accountStates[k]]), state.accountFilter);
  if (deleted) { showDetail(null); return; }
  const list = chooseAccounts(items, { scope, filter: state.accountFilter, search: state.accountSearch, sort: state.accountSort }, matchesSearch);
  // The list and the pane agree: an account that is not listed is not shown.
  let chosen = list.find(i => i.key === state.accountKey);
  if (!chosen) {
    state.accountKey = '';
    if (wideDetail.matches) chosen = list.find(i => i.wrong) || list[0];
  }
  morph($('#account-list'), accountList(list, chosen?.key, { empty: items.length ? '没有匹配的账号' : '还没有账号' }));
  showDetail(chosen);
  markPendingRows();
}

const quota = createQuotaChart({
  clock,
  load: (id, from, opts) => api.accountQuotaHistory(id, { from: from * 1000 }, opts),
  changed: () => { if ($('#account-detail')) renderAccountManagement(state.snap); },
});
quota.listen();

let forecastTimer;
function showDetail(item) {
  clearTimeout(forecastTimer);
  const delay = Date.parse(item?.raw.quotaForecast?.validUntil) - clock.now() - clock.uncertaintyMs();
  if (delay > 0) forecastTimer = setTimeout(() => {
    if ($('#account-detail')) renderAccountManagement(state.snap);
  }, Math.ceil(delay));
  const pane = $('#account-detail'), other = pane.dataset.shown !== (item?.key || '');
  pane.dataset.shown = item?.key || '';
  pane.classList.toggle('is-open', !!item && !!state.accountKey);
  // On a narrow window the pane lies over the list, and only when it was asked for.
  pane.inert = !item || !wideDetail.matches && !state.accountKey;
  const devicesById = new Map(state.snap.devices.map(d => [d.id, d]));
  const html = item ? accountDetail(item, { clock, checks: exclusive.checks, owner: o => fmtOwner(o, devicesById).text, chart: quota.html }) : '';
  if (other) { pane.innerHTML = html; pane.scrollTop = 0; } else morph(pane, html);
  quota.draw();
}
function closeDetail() {
  const key = state.accountKey;
  state.accountKey = '';
  renderAccountManagement(state.snap);
  [...document.querySelectorAll('[data-account-open]')].find(el => el.dataset.accountOpen === key)?.focus({ preventScroll: true });
}
document.addEventListener('keydown', (e) => {
  if (e.defaultPrevented || modal.open || wideDetail.matches || !state.accountKey || !$('#account-list')) return;
  if (e.key === 'Escape') { closeDetail(); return; }
  // When the pane fills the screen, the list behind it is out of sight.
  const pane = $('#account-detail');
  if (e.key !== 'Tab' || !pane.contains(e.target) || pane.offsetWidth < document.documentElement.clientWidth) return;
  const items = [...pane.querySelectorAll('button:enabled, summary')].filter(el => el.getClientRects().length);
  if (items.length && (e.target === items.at(e.shiftKey ? 0 : -1) || (e.shiftKey && e.target.id === 'detail-title'))) {
    e.preventDefault();
    items.at(e.shiftKey ? -1 : 0).focus();
  }
});

export function matchesSearch(query, fields) {
  const text = fields.filter(Boolean).join(' ').toLowerCase();
  return query.trim().toLowerCase().split(/\s+/).every(word => text.includes(word));
}

// Unknown and permanent expiries have no urgency, so they sort last.
export function sortByExpiry(list, field) {
  const at = a => Date.parse(a[field]) || Infinity;
  return [...list].sort((a, b) => (at(a) === at(b) ? 0 : at(a) - at(b)));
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
  ['device', '按电脑', '电脑'],
  ['model', '按模型', '模型'],
];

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
              <label class="checkbox-row"><input type="checkbox" role="switch" id="usage-est"><span>显示旧版 Codex 估算</span></label>
              <span class="usage-est-note" id="usage-est-note" hidden></span>
              <span class="usage-filters__spacer"></span>
              <span class="usage-updated" id="usage-updated"></span>
              <button type="button" class="btn btn--ghost-danger btn--sm" id="usage-erase" data-usage-erase hidden>擦除该用户历史用量</button>
            </div>
          </div>
        </div>

        <section class="kpi-grid kpi-grid--usage" id="usage-kpis"><div class="usage-loading is-late">加载中…</div></section>

        <div class="panel">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">每天的用量</h2>
              <div class="usage-panel-sub" id="usage-trend-sub"></div>
            </div>
          </div>
          <div class="panel__body" id="usage-trend"><div class="usage-loading is-late">加载中…</div></div>
        </div>

        <div class="panel">
          <div class="panel__head">
            <h2 class="panel__title">分布</h2>
            <div class="segmented" id="usage-by" role="tablist" aria-label="分布维度">
              ${USAGE_BY.map(([k, label]) => `<button type="button" class="segmented__item" role="tab" data-usage-by="${k}">${label}</button>`).join('')}
            </div>
          </div>
          <div id="usage-breakdown"><div class="usage-loading is-late">加载中…</div></div>
        </div>

        <div class="panel">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">电脑上报情况</h2>
            </div>
          </div>
          <div id="usage-devices"><div class="usage-loading is-late">加载中…</div></div>
        </div>

        <div class="panel panel--quota">
          <div class="panel__head">
            <div>
              <h2 class="panel__title">账号额度走势</h2>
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
  if (!u.window) return '';
  const day = ms => { const d = new Date(ms + 8 * 3600000); return `${d.getUTCMonth() + 1} 月 ${d.getUTCDate()} 日`; };
  return u.range === '24h' ? '最近 24 小时' : `${day(toEpochMs(u.window.from))}至 ${day(toEpochMs(u.window.to) - 1)}`;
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

  renderUsageSummary(summary, devices.value?.devices);
  $('#usage-trend').innerHTML = series.status === 'fulfilled'
    ? renderUsageTrendChart(series.value?.points, {
      granularity: series.value?.granularity || win.granularity,
      showEstimated: u.includeEstimated,
      buckets: win.buckets,
    })
    : usageError(series.reason);
  $('#usage-devices').innerHTML = devices.status === 'fulfilled' ? renderUsageDevices(devices.value?.devices || []) : usageError(devices.reason);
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

function renderUsageSummary(res, devices = []) {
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
  const reviews = usageTotals(s.autoReview).eventCount;
  const conflictEvents = Number(s.conflictEvents) || 0;
  const payloadConflicts = Number(s.payloadConflicts) || 0;
  const missed = devices.filter((d) => d.status === 'missed' && (!state.usage.deviceId || d.deviceId === state.usage.deviceId)).length;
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

  morph(slot, `
    <div class="kpi-card">
      <div class="kpi-card__label">总量</div>
      ${value(f.observedTotal)}
      <div class="kpi-card__sub">${esc(fmtExactInt(f.eventCount))} 次请求</div>
      ${reviews > 0 ? `<div class="kpi-card__sub">自动审查 ${esc(fmtExactInt(reviews))} 次</div>` : ''}
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">输入</div>
      ${value(f.input)}
      <div class="kpi-card__sub">非缓存 ${esc(fmtExactInt(f.nonCachedInput))} · 缓存读取 ${esc(fmtExactInt(f.cachedInput))} · 缓存写入 ${esc(fmtExactInt(f.cacheWriteInput))}</div>
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">输出</div>
      ${value(f.output)}
      <div class="kpi-card__sub" title="${esc(fmtExactInt(f.reasoningOutput))}">其中推理 ${esc(fmtTokens(f.reasoningOutput))}</div>
    </div>
    <div class="kpi-card">
      <div class="kpi-card__label">有用量的电脑</div>
      <div class="kpi-card__value">${esc(fmtExactInt(s.activeDevices || 0))}</div>
      <div class="kpi-card__sub">
        ${missed ? `${missed} 台有漏记` : ''}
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
  `);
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
      <th class="usage-num">总量</th>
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

export function renderUsageDevices(devices) {
  if (!devices.length) return '<div class="empty"><div class="empty__title">还没有电脑上报</div></div>';
  const order = Object.keys(USAGE_STATUS);
  const list = [...devices].sort((a, b) => order.indexOf(a.status) - order.indexOf(b.status) || toEpochMsSafe(b.lastSyncAt) - toEpochMsSafe(a.lastSyncAt));
  const count = (key) => list.reduce((m, d) => m.set(key(d), (m.get(key(d)) || 0) + 1), new Map());
  const name = (d) => JSON.stringify([d.tenantId, d.deviceName]), names = count(name);
  return labelled(`<div class="table-wrap"><table class="list-table">
    <thead><tr><th>电脑</th><th>用户</th><th>用量记录</th><th>24 小时托管</th><th>最近收到用量</th></tr></thead>
    <tbody>
      ${list.map((d) => {
        const [label, cls] = USAGE_STATUS[d.status] || USAGE_STATUS.idle;
        const about = [fmtSystem(d), d.collectorVersion, names.get(name(d)) > 1 && `${fmtDateTime(d.createdAt).slice(5)} 登录`].filter(Boolean).join(' · ');
        const unread = (Number(d.oversizeLines) || 0) + (Number(d.unknownFormat) || 0);
        const lost = [Number(d.droppedOutbox) > 0 && `${fmtExactInt(d.droppedOutbox)} 次请求没记上`, unread > 0 && `${fmtExactInt(unread)} 条读不了`].filter(Boolean).join('，');
        const sync = toISOTime(d.lastSyncAt), reported = toISOTime(d.statusReportedAt);
        return `<tr>
          <td><div class="cell-main">${esc(d.deviceName)}</div><div class="cell-sub">${esc(about)}</div></td>
          <td>${esc(d.tenantName || shortID(d.tenantId, 12))}</td>
          <td><div><span class="badge ${cls}">${label}</span></div>${lost ? `<div class="cell-sub">${esc(lost)}</div>` : ''}</td>
          <td class="num"><div>${reported ? esc(fmtDurationCompact(d.coveredSeconds24h)) : '—'}</div>${!d.current && reported ? `<div class="cell-sub">截至 ${esc(fmtRelative(reported))}</div>` : ''}</td>
          <td class="num" ${sync ? `title="${esc(fmtDateTime(sync))}"` : ''}>${sync ? esc(fmtRelative(sync)) : '<span class="muted">还没有</span>'}</td>
        </tr>`;
      }).join('')}
    </tbody>
  </table></div>`);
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
      message: `将永久擦除用户「${name}」(${tid}) 的全部历史 Token 记录，操作不可撤销。执行个人额度限制的共享授权将暂停，请在「个人额度」重新核准剩余额度或等待下期重置。`,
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
  if (!$('#swap-list')) $('#workspace').innerHTML = '<div id="swap-list"><div class="usage-loading is-late">正在读取待审批申请…</div></div>';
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
      morph(slot, renderSwapRequests(page.items) + (page.total > pageSize ? pager(page.total, filters.offset) : ''));
    });
  } catch (err) {
    if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
    slot.innerHTML = `<div class="budget-notice" role="alert">无法读取待审批申请，请刷新。${esc(err.message)}</div>`;
  }
}

export function renderSwapRequests(reqs) {
  const all = '<div class="tools tools--end"><button type="button" class="link-btn" data-goto-tab="audit" data-history="swaps"><span>全部换号记录</span><svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button></div>';
  if (!reqs.length) return all + '<div class="empty"><div class="empty__title">没有要处理的换号申请</div></div>';
  return labelled(`${all}<div class="table-wrap"><table class="list-table">
      <thead><tr><th>用户</th><th>现在的账号</th><th>原因</th><th>检测结果</th><th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
      <tbody>${reqs.map((r) => {
        const hm = r.probeHealthStatus ? healthMeta(r.probeHealthStatus) : null, verify = drafts.has('verify:' + r.id), level = probeLevelLabel(r.probeLevel);
        const probe = [level && `检测方式 ${level}`, r.probeHealthCode, r.probeDetail].filter(Boolean).join('\n');
        return `<tr data-key="${esc(r.id)}">
          <td><div class="cell-main">${esc(r.tenantName || shortID(r.tenantId, 10))}</div><div class="cell-sub">${esc([swapSourceLabel(r.triggerSource), r.deviceName, fmtRelative(r.createdAt)].filter(Boolean).join('，'))}</div></td>
          <td>${esc(r.oldAccountLabel || '—')}${r.newAccountLabel ? `<div class="cell-sub">换成 ${esc(r.newAccountLabel)}</div>` : ''}</td>
          <td class="cell-note">${esc(r.reason || '没有填写')}</td>
          <td>${hm ? esc(hm.label) : '没有检测'}${probe ? `<details class="raw"><summary>探测记录</summary><code>${esc(probe)}</code></details>` : ''}
            ${r.status === 'pending' ? '' : `<div class="cell-sub">${esc(swapStatusMeta(r.status).label)}</div>`}${r.resolutionNote ? `<div class="cell-sub review-copy">${esc(r.resolutionNote)}</div>` : ''}${r.resolvedAt ? `<div class="cell-sub">处理于 ${esc(fmtDateTime(r.resolvedAt))}</div>` : ''}</td>
          <td>${r.status === 'pending' ? `<div class="row-actions">${verify ? '<span class="badge badge--warn">待核对，请刷新</span>' : ''}
            <button type="button" class="btn btn--sm btn--ghost-danger" data-swap-reject="${esc(r.id)}" ${verify ? 'disabled' : ''}>驳回</button>
            <button type="button" class="btn btn--sm btn--primary" data-swap-approve="${esc(r.id)}" ${verify ? 'disabled' : ''}>批准</button></div>` : ''}</td></tr>`;
      }).join('')}</tbody></table></div>`);
}

// --- Tenants & Pools Tab ---

$('#btn-badge-mode').onclick = async () => {
  const task = openModal('成就徽章', '<div class="empty">正在加载…</div>');
  if (!task) return;
  try {
    const { mode } = await api.badgeMode(task);
    if (!dialogs.isCurrent(task)) return;
    openModal('成就徽章', '<div class="segmented" role="radiogroup" aria-label="开放范围">' +
      [['off', '关闭'], ['test', '内测'], ['all', '全部']].map(([id, name]) =>
        '<label class="segmented__item"><input type="radio" name="badge-mode" value="' + id + '"' +
        (id === mode ? ' checked' : '') + '><span>' + name + '</span></label>').join('') + '</div>',
    '<button type="button" class="btn btn--primary" id="badge-mode-save">保存</button>');
    const modes = modalBody.querySelector('.segmented');
    modes.onchange = () => {
      for (const radio of modes.querySelectorAll('input')) radio.parentElement.classList.toggle('is-active', radio.checked);
    };
    modes.onchange();
    $('#badge-mode-save').onclick = () => {
      const next = modalBody.querySelector('input:checked')?.value;
      if (next) saveModal((_, token) => api.setBadgeMode(next, token), '设置已保存');
    };
  } catch {
    dialogs.update(task, () => { modalBody.textContent = '无法读取开放范围，请关闭后重试'; });
  }
};

// What a person has, the same for customers and administrators, and the way
// to give them more.
function openPerson(id) {
  const snap = state.snap;
  const person = snap?.role === 'platform' && snap.tenants.find(t => t.id === id);
  if (!person) return;
  const personal = person.userKind === 'exclusive', active = person.status === 'active';
  const devices = snap.devices.filter(d => d.tenantId === id && d.status === 'active');
  const cards = exclusiveForUser(snap, id, clock);
  const pools = personal || person.accessMode === 'single' ? [] : person.pools || [];
  const over = b => b.expired || fmtPoolExpiry(b.expiresAt).expired;
  const row = (name, value, about = '') => `<li class="login-row"><div><div class="cell-main">${esc(name)}</div>${about ? `<div class="cell-sub">${esc(about)}</div>` : ''}</div><span>${esc(value)}</span></li>`;
  const accounts = [
    ...cards.map(a => row(a.email, a.endsAt ? '至 ' + fmtDate(a.endsAt) : '已暂停计时', exclusivePlan(a))),
    ...pools.map(b => row(b.poolName || b.poolId, over(b) ? '已到期' : b.expiresAt ? '至 ' + fmtDate(b.expiresAt) : '长期', '号池')),
    ...(person.accessMode === 'single' && person.singleAccountId ? [row(person.singleAccountLabel || '固定账号', '长期', '固定账号')] : []),
  ];
  const using = d => personal ? cards.find(a => a.id === d.exclusiveCurrentId)?.email
    : snap.grants.find(g => g.deviceId === d.id && g.status !== 'standby')?.accountLabel;
  const section = (title, rows) => `<section><div class="field__label">${title}</div>${rows.length ? `<ul class="login-list">${rows.join('')}</ul>` : ''}</section>`;
  openModal([person.name, person.username].filter(Boolean).join(' · '), `<div class="form-stack" data-person-detail>
    ${section(accounts.length ? '账号' : '还没有账号', accounts)}
    ${section(devices.length ? '电脑' : '还没有电脑', devices.map(d => row(formatDeviceLabel(d, snap.devices), d.online ? '在线' : '离线', using(d))))}</div>`,
  `<button type="button" class="btn" id="person-edit">编辑</button>
    ${active && (!personal || !cards.length) ? `<button type="button" class="btn ${personal ? '' : 'btn--primary'}" id="person-pool">绑定号池</button>` : ''}
    ${active && personal ? '<button type="button" class="btn btn--primary" id="person-assign">分配账号</button>' : ''}`);
  const latest = () => state.snap.tenants.find(t => t.id === id) || person;
  $('#person-edit').onclick = () => openTenantModal(latest());
  for (const [button, act] of [['#person-pool', () => openTenantModal(latest(), 'pool')], ['#person-assign', () => exclusive.assignTo(latest())]]) {
    if ($(button)) $(button).onclick = act;
  }
}

function renderTenants(snap) {
  const counts = new Map();
  const now = Date.parse(snap.serverTime) || Date.now();
  for (const card of snap.exclusiveAccounts || []) {
    if (card.tenantId && card.status !== 'expired' && Date.parse(card.endsAt) > now) {
      counts.set(card.tenantId, (counts.get(card.tenantId) || 0) + 1);
    }
  }
  const poolsById = new Map(snap.pools.map((p) => [p.id, p]));

  const customers = snap.tenants.filter(t => !t.staff);
  if (!customers.length) return '<div class="empty"><div class="empty__title">还没有用户</div><button type="button" class="btn btn--primary" data-action="new-tenant">新建用户</button></div>';
  return labelled(`<div class="table-wrap"><table class="list-table">
      <thead><tr><th>用户</th><th>账号</th><th>电脑</th><th></th><th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
      <tbody>${customers.map((t) => {
        const bindings = t.pools || [], personal = t.userKind === 'exclusive', n = counts.get(t.id) || 0;
        const about = [t.username, !personal && t.planName, t.isAdmin && '管理员', t.insider && '内测'].filter(Boolean).join('，');
        const uses = personal ? n ? `${n} 个独享账号` : '没有账号' : { pool_free: '自己选号池账号', pool_managed: '管理员分配', single: '固定账号' }[t.accessMode] || userModeLabel(t);
        const what = personal ? n > 1 && t.exclusiveAutoSwitch ? '自动切换' : '' : t.accessMode === 'single' ? t.singleAccountLabel || '还没指定账号' : t.accessMode === 'pool_managed' && t.currentAccountLabel ? `现在用 ${t.currentAccountLabel}` : '';
        const pools = personal || t.accessMode === 'single' ? [] : bindings.map((b) => {
          const over = b.expired || fmtPoolExpiry(b.expiresAt).expired, name = b.poolName || (poolsById.get(b.poolId)?.name ?? shortID(b.poolId, 10));
          return `<span class="${over ? 'is-wrong' : ''}">${esc(name)}${over ? ' 已到期' : b.expiresAt ? ` 至 ${esc(fmtDate(b.expiresAt))}` : ''}</span>`;
        });
        const more = (t.username && !t.isAdmin ? menuItem(`data-tenant-reset="${esc(t.id)}"`, '重置密码', { icon: 'i-key' }) : '') +
          (personal ? '' : menuItem(`data-budget-tenant="${esc(t.id)}"`, '个人额度', { icon: 'i-budget' }));
        return `<tr data-key="${esc(t.id)}">
          <td><button type="button" class="person-name" data-customer-info="${esc(t.id)}">${esc(t.name)}</button><div class="cell-sub">${esc(about)}</div></td>
          <td>${esc(uses)}${what ? `<div class="cell-sub">${esc(what)}</div>` : ''}${pools.length ? `<div class="cell-sub">${pools.join('，')}</div>` : ''}</td>
          <td class="num">${esc(t.activeDevices)} / ${esc(t.maxDevices)}${personal || !(t.activeShared || t.activeLeases) ? '' : `<div class="cell-sub">${[t.activeShared && `共享 ${t.activeShared}`, t.activeLeases && `租用 ${t.activeLeases}`].filter(Boolean).join('，')}</div>`}</td>
          <td>${t.status === 'active' ? '' : '<span class="badge badge--danger">已暂停</span>'}</td>
          <td><div class="row-actions"><button type="button" class="btn btn--sm" data-tenant-edit="${esc(t.id)}">编辑</button>${more ? menu('tenant-' + t.id, `${t.name} 的更多操作`, more) : ''}</div></td></tr>`;
      }).join('')}</tbody></table></div>`);
}

// --- Pools Tab ---

export function poolProblems(ids, alerts) {
  const counts = new Map();
  for (const id of ids) {
    const reason = alerts.get('pool:' + id);
    if (reason) counts.set(reason, (counts.get(reason) || 0) + 1);
  }
  const total = [...counts.values()].reduce((a, b) => a + b, 0);
  return total ? `<div class="is-wrong">${total} 个有问题：${[...counts].map(([reason, n]) => `${esc(reason)} ${n}`).join('，')}</div>` : '';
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
  return `${occupied} 个在用，${ids.length - occupied - unknown} 个空着` + (grants > occupied ? `，共 ${grants} 份授权` : '') +
    (unknown ? `，${unknown} 个待核对` : '');
}

function renderPools(snap) {
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));
  const grantable = grantableAccounts(snap);
  const alerts = adminAlerts(snap);
  if (!snap.pools.length) return '<div class="empty"><div class="empty__title">还没有号池</div><button type="button" class="btn btn--primary" data-action="new-pool">新建号池</button></div>';
  return labelled(`<div class="table-wrap"><table class="list-table">
      <thead><tr><th>号池</th><th>现在能发放</th><th>账号</th><th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
      <tbody>${snap.pools.map((p) => {
        const ids = p.accountIds || [], names = ids.map(id => accsById.get(id)?.email || accsById.get(id)?.label || shortID(id, 10));
        return `<tr data-key="${esc(p.id)}">
          <td><div class="cell-main">${esc(p.name)}</div><div class="cell-sub">${esc([p.description, p.showActiveUsers && '用户能看到使用人数'].filter(Boolean).join('，'))}</div></td>
          <td><div class="cell-main num">${ids.filter(id => grantable.has(id)).length} / ${ids.length} 个</div><div class="cell-sub">${poolOccupancy(ids, accsById)}</div>${poolProblems(ids, alerts)}</td>
          <td class="cell-note">${names.length ? esc(names.slice(0, 4).join('，')) + (names.length > 4 ? ` 等 ${names.length} 个` : '') : '还没有账号'}</td>
          <td><div class="row-actions"><button type="button" class="btn btn--sm" data-pool-edit="${esc(p.id)}">编辑</button>${menu('pool-' + p.id, `${p.name} 的更多操作`,
            menuItem(`data-budget-pool="${esc(p.id)}"`, '个人额度', { icon: 'i-budget' }) + menuItem(`data-pool-del="${esc(p.id)}"`, '删除', { icon: 'i-trash', danger: true }))}</div></td></tr>`;
      }).join('')}</tbody></table></div>`);
}

// --- Devices Tab ---

function drawDevices(ws, snap) {
  if (!$('#device-slot')) ws.innerHTML = '<div id="device-slot"></div>';
  // The poll must not deselect an address that is being copied. The time
  // since a device was online changes every minute and is filled in.
  const slot = $('#device-slot');
  const html = renderDevices(snap);
  if (slot.shown !== html) morph(slot, html);
  slot.shown = html;
  slot.querySelectorAll('[data-dev-status]').forEach((el, i) => { el.textContent = deviceStatusText(snap.devices[i]); });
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
  const uses = (d) => {
    if (owners.get(d.tenantId)?.userKind === 'exclusive') return cardEmails.get(d.exclusiveCurrentId) || '还没选账号';
    const list = grantsByDev.get(d.id) || [], used = list.find(g => g.status !== 'standby'), spare = list.filter(g => g.status === 'standby').length;
    return [used?.accountLabel, spare && `${spare} 个备用`].filter(Boolean).join('，') || '没有授权';
  };
  const exits = snap.role === 'platform';
  return labelled(`${exits ? '<div id="exit-notes"></div>' : ''}
      ${snap.devices.length === 0
        ? '<div class="empty"><div class="empty__title">还没有电脑</div></div>'
        : `<div class="table-wrap"><table class="device-table list-table">
            <thead><tr><th>电脑</th><th>状态</th><th>在用的账号</th>${exits ? '<th>出口 IP</th>' : ''}<th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
            <tbody>
              ${snap.devices.map((d) => {
                const ai = d.appInfo || {}, name = formatDeviceLabel(d, snap.devices);
                const facts = [`${fmtSystem(d)}${d.arch ? ' ' + d.arch : ''}`, ai.desktopAppName && `${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim(), ai.codexCliVersion && `CLI ${ai.codexCliVersion}`].filter(Boolean);
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.online ? 'dot--online' : 'dot--offline';
                return `<tr data-key="${esc(d.id)}">
                  <td><div class="cell-main">${esc(name)}</div>
                    <div class="cell-sub">${exits ? `<button type="button" class="link" data-exit-user="${esc(d.tenantId)}">${esc(d.tenantName)}</button>` : esc(d.tenantName)}</div></td>
                  <td><div class="cell-status"><span class="dot ${dotCls}"></span><span data-dev-status></span></div></td>
                  <td class="cell-note">${esc(uses(d))}</td>
                  ${exits ? `<td class="exit-cell" ${d.status === 'active' ? `data-exit-device="${esc(d.id)}"` : ''}><span class="muted">—</span></td>` : ''}
                  <td><div class="row-actions">${menu('dev-' + d.id, `${name} 的更多操作`, d.status === 'active' ? menuItem(`data-dev-revoke="${esc(d.id)}"`, '移除这台电脑', { icon: 'i-trash', danger: true }) : '', { head: facts.map(esc).join('<br>') })}</div></td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
      ${exits ? '<p class="field__hint exit-foot" id="exit-foot"></p>' : ''}`);
}

// --- Grants Tab ---

export function renderGrants(snap) {
  const devicesById = new Map(snap.devices.map((d) => [d.id, d]));
  const accsById = new Map(snap.accounts.map((a) => [a.id, a]));

  if (!snap.grants.length) return '<div class="empty"><div class="empty__title">还没有授权</div><button type="button" class="btn btn--primary" data-action="open-grant">发放授权</button></div>';
  return labelled(`<div class="table-wrap"><table class="list-table">
      <thead><tr><th>电脑</th><th>账号</th><th>状态</th><th>有效期</th><th class="actions-heading"><span class="sr-only">操作</span></th></tr></thead>
      <tbody>${snap.grants.map((g) => {
        const generation = accsById.get(g.accountId)?.generation || 0, synced = generation > 0 && g.lastAckGeneration >= generation;
        const name = formatDeviceLabel(devicesById.get(g.deviceId) || { id: g.deviceId, name: g.deviceName }, snap.devices, { dangerous: true });
        const share = g.kind === 'share', hosting = (devicesById.get(g.deviceId)?.hosting ?? g.deviceOnline) ? '1' : '0';
        const end = share ? menuItem(`data-grant-release="${esc(g.id)}" data-grant-kind="share"`, '收回', { icon: 'i-trash', danger: true }) : '';
        const main = share ? g.rental ? '' : `<button type="button" class="btn btn--sm" data-grant-rotate="${esc(g.id)}">换号</button>`
          : `<button type="button" class="btn btn--sm" data-grant-release="${esc(g.id)}" data-grant-kind="lease" data-grant-hosting="${hosting}">${g.status === 'returning' ? '催还或强制收回' : '归还'}</button>`;
        return `<tr data-key="${esc(g.id)}">
          <td><div class="cell-main cell-status"><span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span><span>${esc(name)}</span></div><div class="cell-sub">${esc(g.tenantName)}</div></td>
          <td><div class="cell-main">${esc(g.accountLabel)}</div><div class="cell-sub">${esc(grantKindMeta(g).label)}</div></td>
          <td>${esc(grantStatusMeta(g.status).label)}<div class="cell-sub">${g.status === 'standby' ? '' : synced ? '电脑已更新' : '等电脑更新'}</div></td>
          <td class="num">${esc(fmtRemaining(g.endsAt, clock.now()))}<div class="cell-sub">${g.endsAt ? esc(fmtDateTime(g.endsAt)) : ''}</div></td>
          <td><div class="row-actions">${main}${menu('grant-' + g.id, '更多操作', end, { head: `登录版本：电脑第 ${esc(g.lastAckGeneration ?? 0)} 版，最新第 ${generation || '?'} 版` })}</div></td></tr>`;
      }).join('')}</tbody></table></div>`);
}

// --- Audit & Token Events Tab ---

const pageSize = 50;
export function pageQuery(filters) {
  const { q = '', status, kind, tenantId, offset = 0 } = filters;
  return { q: q.trim(), tenantId, status, kind, limit: pageSize, offset };
}
function pager(total, offset) {
  if (!offset && total <= pageSize) return `<div class="pager"><span role="status">共 ${total} 条</span></div>`;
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

function renderAudit(snap, table = true) {
  if (!$('#audit-table-slot')) {
    if (state.auditSubTab === 'views') loadExitViews();
    $('#workspace').innerHTML = `
      <div class="panel">
        <div class="tools">
          <div class="segmented" id="audit-filters"></div>
          <div class="tools__more">
            ${tenantFilter('audit-tenant', historyFilters(state.auditSubTab).tenantId)}
            <select class="select" id="audit-status" aria-label="换号状态">${options({'':'全部状态',pending:'待审批',approved:'已批准',auto_approved:'自动换号',rejected:'已驳回',failed:'失败'})}</select>
            <input type="search" class="input input--search" id="audit-search" aria-label="搜索记录" placeholder="搜索" value="${esc(state.auditSearch)}">
          </div>
        </div>
        <div id="audit-table-slot"></div>
      </div>
    `;
  }
  const filters = historyFilters(state.auditSubTab);
  const views = state.auditSubTab === 'views';
  const tenant = $('#audit-tenant');
  tenant.value = filters.tenantId || '';
  tenant.hidden = state.auditSubTab === 'token' || views;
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
  const tabs = `
    <button type="button" class="segmented__item ${state.auditSubTab === 'audit' ? 'is-active' : ''}" data-audit-sub="audit">管理操作</button>
    <button type="button" class="segmented__item ${state.auditSubTab === 'token' ? 'is-active' : ''}" data-audit-sub="token">账号登录与检测</button>
    <button type="button" class="segmented__item ${state.auditSubTab === 'swaps' ? 'is-active' : ''}" data-audit-sub="swaps">换号</button>
    ${snap.role === 'platform' ? `<button type="button" class="segmented__item ${views ? 'is-active' : ''}" data-audit-sub="views">查看出口 IP</button>` : ''}
  `;
  const bar = $('#audit-filters');
  if (bar.shown !== tabs) {
    bar.innerHTML = tabs;
    bar.shown = tabs;
  }
  if (table) renderAuditTable(snap);
}

function clearExitViews() {
  state.exitViewsController?.abort();
  state.exitViewsController = null;
  state.exitViews = null;
  if (state.auditSubTab === 'views') state.auditSubTab = 'audit';
}

async function loadExitViews() {
  if (state.snap?.role !== 'platform') return;
  state.exitViewsController?.abort();
  const controller = state.exitViewsController = new AbortController();
  let loaded;
  try {
    loaded = await api.egressViews({ signal: controller.signal });
  } catch (err) {
    loaded = { error: err.message };
  }
  if (controller.signal.aborted || state.snap?.role !== 'platform' || state.tab !== 'audit') return;
  state.exitViewsController = null;
  state.exitViews = loaded;
  if (state.auditSubTab === 'views') renderAuditTable(state.snap);
}

// The latest 200 views arrive at once, so they are searched here.
function renderExitViews(snap, slot) {
  if (!state.exitViews?.views) {
    slot.innerHTML = state.exitViews?.error ? `<div class="usage-section-error">${esc(state.exitViews.error)}</div>` : '<div class="usage-loading">读取中…</div>';
    return;
  }
  const q = state.auditSearch.trim().toLowerCase();
  const compact = q.replace(/\s+/g, '');
  const names = new Map([...snap.tenants, ...snap.devices].map((x) => [x.id, x.name]));
  const target = (l) => names.get(l.targetId) || `${l.targetType} ${shortID(l.targetId, 10)}`;
  const items = state.exitViews.views.filter((l) => !q || auditAction(l.action).toLowerCase().replace(/\s+/g, '').includes(compact) ||
    `${l.actor} ${auditActor(l.actor)} ${l.action} ${auditAction(l.action)} ${l.targetType} ${target(l)} ${l.detail}`.toLowerCase().includes(q));
  slot.innerHTML = items.length === 0 ? '<div class="empty"><div class="empty__title">暂无记录</div></div>'
    : `<div class="table-wrap"><table class="list-table">
        <thead><tr><th>做了什么</th><th>时间</th><th>谁</th><th>对象</th><th>详情</th></tr></thead>
        <tbody>${items.map((l) => `<tr>
          <td class="cell-main">${esc(auditAction(l.action))}</td>
          <td class="num">${esc(fmtDateTime(l.at))}</td>
          <td>${esc(auditActor(l.actor))}</td>
          <td class="muted">${esc(target(l))}</td>
          <td>${esc(l.detail)}</td>
        </tr>`).join('')}</tbody></table></div>`;
}

/** The old list stays, dimmed and out of reach, until the next one is here. */
function waitFor(slot) {
  if (!slot.firstElementChild) return;
  slot.classList.add('is-stale');
  slot.inert = true;
}
function arrived(slot) {
  slot.classList.remove('is-stale');
  slot.inert = false;
}

async function renderAuditTable(snap) {
  const slot = $('#audit-table-slot');
  const task = historyRequests.next(state.auditSubTab);
  const tab = state.auditSubTab;
  if (tab === 'views') {
    arrived(slot);
    renderExitViews(snap, slot);
    return;
  }
  const filters = historyFilters(tab);
  const q = state.auditSearch.trim();
  const search = tab === 'audit' ? auditQuery(q, snap.tenants) : q;
  const list = { token: api.listTokenEvents, swaps: api.listSwapRequests, audit: api.listAuditLogs }[tab];
  let page;
  try {
    page = await list(pageQuery({ ...filters, q: search }), task);
  } catch (err) {
    if (!historyRequests.isCurrent(task)) return;
    arrived(slot);
    slot.innerHTML = `<div class="usage-section-error">${esc(err.message)}</div>`;
    return;
  }
  if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
  arrived(slot);
  if (filters.offset && filters.offset >= page.total) {
    filters.offset = Math.max(0, Math.ceil(page.total / pageSize) - 1) * pageSize;
    return renderAuditTable(snap);
  }
  const items = page.items;
  let bodyHTML = '';
  if (tab === 'token') {
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap" data-key="token"><table class="list-table">
          <thead><tr><th>账号</th><th>时间</th><th>发生了什么</th><th>来自</th></tr></thead>
          <tbody>${gather(items).map(ev => `<tr data-key="${esc(ev.id)}">
              <td class="cell-main cell-note">${esc(ev.who.length > 1 ? `${ev.who[0]} 等 ${ev.who.length} 个` : ev.who[0])}${ev.who.length > 1 ? `<details class="raw"><summary>都是哪些</summary><code>${esc(ev.who.join('\n'))}</code></details>` : ''}</td>
              <td class="num">${esc(fmtDateTime(ev.at))}</td>
              <td class="${ev.kind === 'error' || ev.kind === 'revoke' ? 'is-wrong' : ''}">${withRaw(`${eventKindLabel(ev.kind)}${ev.detail ? '：' + plainDetail(ev.detail, snap) : ''}`, `${ev.detail || ''}\n第 ${ev.generation ?? 0} 版登录`)}</td>
              <td>${esc(sourceName(ev.source))}</td></tr>`).join('')}</tbody></table></div>`;
  } else {
    if (state.auditSubTab === 'swaps') {
      const rows = items.map(r => `<tr data-key="${esc(r.id)}"><td class="cell-main">${esc(r.tenantName || r.tenantId)}</td>
        <td>${esc(fmtDateTime(r.createdAt))}</td><td>${esc(swapStatusMeta(r.status).label)}</td>
        <td>${esc(auditActor(r.reviewedBy) || '—')}<div class="cell-sub">${esc(fmtDateTime(r.resolvedAt))}</div></td>
        <td>${esc(r.reason)}<div class="cell-sub">${esc(r.resolutionNote)}</div>
        <details class="raw"><summary>排查信息</summary><code>${esc([r.id, r.probeDetail].filter(Boolean).join('\n'))}</code></details></td></tr>`).join('');
      preserveView(() => {
        morph(slot, `<div class="table-wrap" data-key="swaps"><table class="list-table"><thead><tr><th>用户</th><th>申请时间</th><th>状态</th>
          <th>谁处理的</th><th>说明</th></tr></thead><tbody>${rows}</tbody></table></div>` + pager(page.total, filters.offset));
      });
      return;
    }
    bodyHTML = items.length === 0
      ? `<div class="empty"><div class="empty__title">暂无记录</div></div>`
      : `<div class="table-wrap" data-key="audit"><table class="list-table">
          <thead><tr><th>做了什么</th><th>时间</th><th>谁</th><th>详情</th></tr></thead>
          <tbody>${items.map((l) => {
            const about = targetName(l, snap), detail = plainDetail(l.detail, snap);
            return `<tr data-key="${esc(l.id)}">
              <td class="cell-main">${esc(auditAction(l.action))}${about ? `<div class="cell-sub">${esc(about)}</div>` : ''}</td>
              <td class="num">${esc(fmtDateTime(l.at))}</td>
              <td>${esc(auditActor(l.actor))}</td>
              <td class="review-copy">${withRaw(detail || '—', [l.detail, l.actor, `${l.targetType || ''} ${l.targetId || ''}`].filter(Boolean).join('\n'))}</td></tr>`;
          }).join('')}</tbody></table></div>`;
  }
  preserveView(() => morph(slot, labelled(bodyHTML) + pager(page.total, filters.offset)));
}

// --- Modals ---

function chooseAccountPurpose() {
  openModal('添加账号 · 选择用途', `<div class="form-stack">
    <div class="field">
      <button type="button" class="btn btn--lg" id="add-exclusive">独享账号 · 一人独占，可多号</button>
      <div class="field__hint">授权链接 / 设备码 · 先录入账号资料</div>
    </div>
    <div class="field">
      <button type="button" class="btn btn--lg" id="add-pool">号池账号 · 共享或单设备租用</button>
      <div class="field__hint">授权链接 / 设备码 / 导入 JSON</div>
    </div>
  </div>`);
  if (!window.isSecureContext || location.protocol !== 'https:') {
    $('#add-exclusive').disabled = true;
    $('#add-exclusive').textContent = '独享录入须通过 HTTPS 访问';
  }
  $('#add-exclusive').onclick = () => { closeModal(); exclusive.add(); };
  $('#add-pool').onclick = () => openLogin();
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
            <button type="button" class="segmented__item ${dispatchMode === 'share' ? 'is-active' : ''}" data-dm="share" ${modeLocked ? 'disabled' : ''}>共享</button>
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
          <input id="ea-proxy" data-sensitive class="input mono" value="${esc(acc.proxyUrl || '')}" placeholder="留空直连">
        </div>
        <div class="field">
          <span class="field__label">账号池</span>
          <span class="field__hint">${esc(pools.filter(p => selected.has(p.id)).map(p => p.name).join('、') || '无')}。请在「账号池」编辑成员并预演授权影响。</span>
        </div>
      </form>
    `,
    `<button type="button" class="btn" id="ea-cancel">取消</button>
     <button type="submit" form="edit-acc-form" class="btn btn--primary" id="ea-save">保存</button>`,
    { accountId: acc.id }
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

// The temporary password is shown once and never stored by this page.
function openPasswordReset(t) {
  openConfirmDialog({
    title: `重置密码 · ${t.name}`, confirmLabel: '生成临时密码',
    message: t.isAdmin ? '原密码立即失效，此账号会退出所有网页。' : '请先核对对方最近的订单号、充值时间和金额，确认是本人。临时密码 24 小时内有效，登录后必须修改。',
    fields: `<label class="checkbox-row"><input type="checkbox" id="reset-devices" checked><span>同时退出全部电脑</span></label>`,
    onConfirm: async () => {
      const res = await api.resetPassword(t.id, $('#reset-devices').checked);
      // This dialog closes first.
      setTimeout(() => {
        openModal(`临时密码 · ${t.name}`, `<div class="form-stack"><div class="highlight-code"><div><div class="field__hint">只显示这一次，${esc(res.validHours)} 小时内有效</div>
          <div class="highlight-code__val" id="temp-password" data-sensitive>${esc(res.password)}</div></div><button type="button" class="btn btn--sm" data-copy="temp-password">复制</button></div>
          ${res.devicesLeft ? '<p class="form-error">部分电脑未能退出，请到设备列表核对。</p>' : ''}</div>`,
        '<button type="button" class="btn btn--primary" data-modal-cancel>已转告用户</button>');
        const copy = $('[data-copy="temp-password"]');
        if (copy) copy.onclick = () => copyFrom(copy, res.password);
      });
    },
  });
}

function openTenantModal(existing = null, kind = initialUserKind(existing)) {
  const pools = state.snap.pools || [];
  const accounts = state.snap.accounts || [];
  let userKind = kind;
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
            ${existing ? '<span class="field__hint">改密码会退出原有登录</span>' : ''}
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
            <input type="checkbox" role="switch" id="tf-insider" ${existing?.insider ? 'checked' : ''}>
            <span>内测用户</span>
          </label>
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
            <label class="checkbox-row"><input type="checkbox" role="switch" id="tf-fixed">固定单账号（旧模式）</label>
            <span class="field__hint">同一账号可能被多人同时使用，建议改用个人独享</span>
          </details>
        </div>
        <div class="field" data-fields="single">
          <label class="field__label" for="tf-single">账号</label>
          <select id="tf-single" class="select">
            <option value="">${existing?.accessMode === 'single' && !existing.singleAccountId ? '未指定账号' : '选择账号'}</option>
            ${accounts.map((a) => `<option value="${esc(a.id)}" ${existing?.singleAccountId === a.id ? 'selected' : ''}>${esc(a.label)} · ${esc(a.dispatchMode ? dispatchModeMeta(a.dispatchMode).label : (fmtPlan(a.planType) || a.mode))}</option>`).join('')}
          </select>
        </div>
        <div class="field" data-fields="bindings">
          <span class="field__label">账号池与有效期</span>
          ${pools.length === 0
            ? '<span class="field__hint">暂无账号池</span>'
            : `<div class="pool-expiry-list">${pools.map(poolRow).join('')}</div>
               <span class="field__hint">留空为永久。</span>`}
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
          <label class="checkbox-row"><input type="checkbox" role="switch" id="tf-silent" ${existing?.swapSilentAuto ? 'checked' : ''}><span>后台检出异常时静默自动换号</span></label>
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
      insider: $('#tf-insider').checked,
    };
    const unassigned = existing?.accessMode === 'single' && !existing.singleAccountId;
    if (payload.accessMode === 'single' && !payload.singleAccountId && !unassigned) {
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
    if (existing && Boolean(existing.insider) === payload.insider) delete payload.insider;
    preserveHiddenSettings(payload, existing);
    const problem = validateTenant(payload, self);
    if (problem) return dialogs.announce(problem);
    const removed = [...bound.keys()].filter(id => !payload.pools.some(b => b.poolId === id));
    const notices = [];
    if (existing && existing.activeDevices > payload.maxDevices) notices.push('设备数已超限，保留现有设备并暂停新增。');
    if (existing && (existing.status !== payload.status || payload.password))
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

export function describeImpact(p, known = names(state.snap)) {
  const say = id => id && (known.get(id) || id);
  if (!p.impactDigest || !Number.isInteger(p.version)) throw new Error('预演结果不完整，请刷新核对');
  const lines = ['账号会保留。只靠这个号池的授权会失效，也在其他号池里的可能缩短有效期。'];
  for (const [key, label] of Object.entries({ active: '使用中', standby: '备用', lease: '旧版租用', shortened: '缩短有效期', enforceRules: '执行中的个人额度' })) {
    if (!p[key].length) continue;
    lines.push(label + ' ' + p[key].length + ' 项');
    for (const row of p[key]) lines.push(' · ' + [say(row.tenantId), key === 'enforceRules' && (row.name || row.id), say(row.accountId), say(row.deviceId),
      row.newEndsAt && fmtDateTime(new Date(row.newEndsAt * 1000).toISOString())].filter(Boolean).join(' / '));
  }
  if (p.remote) lines.push('号池版本已变化，当前名称 ' + p.remote.name + ' · 备注 ' + (p.remote.description || '无') +
    ' · 展示并发人数 ' + (p.remote.showActiveUsers ? '是' : '否') + '。请对照草稿，确认后将覆盖远端设置。');
  if (p.action === 'delete') lines.push('将解除绑定 ' + p.bindings.length + ' 项，移出账号 ' + p.removedAccountIds.length + ' 个。');
  if (p.action === 'membership') lines.push('移出账号 ' + (p.removedAccountIds.map(say).join('、') || '无'));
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
      const rows = impacts.map(p => describeImpact(p));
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
        <label class="checkbox-row"><input type="checkbox" role="switch" id="pf-show-users" ${existing && existing.showActiveUsers ? 'checked' : ''}><span>向用户门户展示并发使用人数</span></label>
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
  const leasedDeviceIds = new Set(snap.grants.filter(rented).map((g) => g.deviceId));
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
              <button type="button" class="segmented__item ${kind === 'share' ? 'is-active' : ''}" data-k="share">共享</button>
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
      if (!b || b.dataset.k === kind || $('#gr-submit').dataset.busy) return;
      kind = b.dataset.k;
      readMinutes();
      renderForm($('#gr-acc').value || accountId, $('#gr-dev').value);
    });
    $('#gr-term').addEventListener('click', (e) => {
      const b = e.target.closest('[data-term]');
      if (!b || b.disabled || $('#gr-submit').dataset.busy) return;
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
/** Whose request this is. */
function swapAbout(id) {
  const cells = [...document.querySelectorAll('#swap-list tr[data-key]')].find(row => row.dataset.key === id)?.cells;
  return cells ? `${cells[0].querySelector('.cell-main').textContent}，现在用 ${cells[1].firstChild.textContent}。` : '';
}

async function approveSwapRequest(id) {
  openModal('批准换号申请', '<div id="swap-loading" role="status" class="is-late">正在核对可用账号…</div>',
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
    message: swapAbout(id) + '说明会给申请人看到。', fields: swapTargetField(targets),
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
        ${message ? `<p class="review-copy">${esc(message)}</p>` : ''}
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

$('#deletion-review').addEventListener('click', () => {
  if (state.snap?.role !== 'platform') return;
  state.tab = 'accounts';
  state.accountScope = 'deleted';
  state.deletionAttentionOnly = true;
  deletions.reset($('#deleted-accounts-slot'));
  renderAll();
  $('#account-segments [data-scope="deleted"]').focus();
});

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

$('#workspace').addEventListener('submit', async (e) => {
  const form = e.target.closest('[data-mail-code]');
  if (!form) return;
  e.preventDefault();
  const btn = form.querySelector('.btn--primary');
  if (btn.disabled) return;
  setBusy(btn, true);
  try {
    await overview.codes.enter(form.dataset.mailCode, form.elements.code.value);
    toast('已提交', 'success');
  } catch (err) {
    toast(err.message, 'error');
    form.elements.code.select();
  } finally {
    setBusy(btn, false);
  }
});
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
  if (e.target.id === 'acc-state') {
    state.accountFilter = e.target.value;
    renderAccountManagement(state.snap);
  }
  if (e.target.id === 'acc-sort') {
    state.accountSort = e.target.value;
    flip($('#workspace'), () => preserveView(() => renderAccountManagement(state.snap)), 'tr[data-key]');
  }
});
$('#workspace').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && e.target.matches?.('[data-usage-drill]')) e.target.click();
});

$('#workspace').addEventListener('click', async (e) => {
  const snap = state.snap;
  if (!snap) return;

  const visit = e.target.closest('[data-visit]');
  if (visit && snap.role === 'platform') return visits.click(visit);
  if (ip.click(e)) return;

  const page = e.target.closest('[data-deletion-offset], [data-deletion-filter]');
  if (page) {
    if (page.dataset.deletionFilter) state.deletionAttentionOnly = page.dataset.deletionFilter === 'attention';
    await deletions.history($('#deleted-accounts-slot'), state.deletionAttentionOnly, Number(page.dataset.deletionOffset || 0));
    return;
  }
  const segment = e.target.closest('#account-segments [data-scope]');
  if (segment) {
    state.tab = segment.dataset.tab;
    state.accountScope = segment.dataset.scope;
    if (state.accountScope === 'deleted') {
      state.deletionAttentionOnly = false;
      deletions.reset($('#deleted-accounts-slot'));
    }
    renderAll();
    return;
  }

  const open = e.target.closest('[data-account-open], [data-account-show]');
  if (open) {
    if (open.dataset.accountShow) Object.assign(state, { tab: 'accounts', accountScope: 'all', accountSearch: '', accountFilter: 'all' });
    state.accountKey = open.dataset.accountOpen || open.dataset.accountShow;
    if (open.dataset.accountShow) renderAll(); else renderAccountManagement(snap);
    if (!wideDetail.matches) $('#detail-title')?.focus({ preventScroll: true });
    return;
  }
  if (e.target.closest('[data-account-close]')) { closeDetail(); return; }
  const chart = e.target.closest('[data-quota-range], [data-quota-retry]');
  if (chart) {
    if (chart.dataset.quotaRange) quota.choose(chart.dataset.quotaRange); else quota.retry();
    renderAccountManagement(snap);
    return;
  }
  const log = e.target.closest('[data-account-log]');
  if (log) {
    drafts.delete('history:audit');
    Object.assign(state, { tab: 'audit', auditSubTab: 'audit', auditSearch: log.dataset.accountLog });
    renderAll();
    return;
  }
  const order = e.target.closest('[data-shop-order]');
  if (order) {
    const found = overview.order(order.dataset.shopOrder);
    if (found) shopAdmin.order(found);
    return;
  }
  const copyMail = e.target.closest('[data-copy-mail]');
  if (copyMail) { copyFrom(copyMail, copyMail.dataset.copyMail); return; }
  const swapCode = e.target.closest('[data-mail-swap]');
  if (swapCode) {
    const key = swapCode.dataset.mailSwap, m = overview.waits(key);
    if (m) openConfirmDialog({
      title: '换一个账号 · ' + m.customer, message: '收回当前的卡，按剩余时间补发一张新卡。没有库存时排在队首。', confirmLabel: '换一个账号',
      onConfirm: () => swapAccount(m, key, { refresh: refreshState, waits: overview.waits, change: api.shopChange }),
    });
    return;
  }
  const goShop = e.target.closest('[data-goto-shop]');
  if (goShop) {
    shopAdmin.open(goShop.dataset.gotoShop);
    state.tab = 'shop';
    renderAll();
    return;
  }
  if (e.target.closest('[data-deletion-review]')) { $('#deletion-review').click(); return; }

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
    const wasViews = state.auditSubTab === 'views';
    draft('searches')[state.auditSubTab] = state.auditSearch;
    state.auditSubTab = auditSub.dataset.auditSub;
    if (wasViews) {
      state.exitViewsController?.abort();
      state.exitViewsController = null;
      if (state.exitViews) delete state.exitViews.views;
    }
    $('#audit-search').value = state.auditSearch = draft('searches')[state.auditSubTab] || '';
    waitFor($('#audit-table-slot'));
    preserveView(() => renderAudit(snap));
    if (state.auditSubTab === 'views') loadExitViews();
    return;
  }

  const exitUser = e.target.closest('[data-exit-user]');
  if (exitUser) {
    ip.user(exitUser.dataset.exitUser);
    state.tab = 'egress';
    renderAll();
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
    if (acc) openLogin({ account: acc });
    return;
  }

  const rowAccount = id => accountName(snap.accounts.find(a => a.id === id), id);
  const refBtn = e.target.closest('[data-acc-refresh]');
  if (refBtn) {
    const id = refBtn.dataset.accRefresh;
    runRow(refBtn, '续期中', rowAccount(id), async () => {
      await api.refreshAccount(id);
      return { message: '登录已续期' };
    }, { refreshOnError: true });
    return;
  }

  const usageBtn = e.target.closest('[data-acc-usage]');
  if (usageBtn) {
    const id = usageBtn.dataset.accUsage;
    runRow(usageBtn, '读取中', rowAccount(id), async () => {
      await api.checkAccountUsage(id);
      return { message: '额度已更新' };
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
    runRow(probeBtn, '检测中', rowAccount(id), async () => {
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
      message: swapAbout(id) + '驳回后继续用现在的账号，说明会给申请人看到。',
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
    if (snap.role === 'platform') await deletions.open(delAccBtn.dataset.accDel);
    return;
  }

  // Tenant & Pool actions
  const customer = e.target.closest('[data-customer-info]');
  if (customer) {
    openPerson(customer.dataset.customerInfo);
    return;
  }
  const tenEditBtn = e.target.closest('[data-tenant-edit]');
  if (tenEditBtn) {
    const t = snap.tenants.find((x) => x.id === tenEditBtn.dataset.tenantEdit);
    if (t) openTenantModal(t);
    return;
  }
  const resetBtn = e.target.closest('[data-tenant-reset]');
  if (resetBtn) {
    const t = snap.tenants.find(x => x.id === resetBtn.dataset.tenantReset);
    if (t) openPasswordReset(t);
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
      title: '移除 · ' + formatDeviceLabel(d, snap.devices, { dangerous: true }),
      message: buildActionConfirm('revokeDevice', d, snap).message,
      confirmLabel: '移除',
      withReason: true,
      onConfirm: async (reason) => {
        await api.revokeDevice(d.id, reason);
        return `${formatDeviceLabel(d, snap.devices)} 已移除`;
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
      res => (grant.status === 'standby' ? '已收回待命授权，不影响当前登录。' :
        interpretDeliveryOutcome(res, 'release').message));
    openModal(confirm.title, `<p class="review-copy">${esc(confirm.message)}</p>`,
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
const reportStates = { new: '新', triaged: '已看', resolved: '已解决', ignored: '已忽略' };
const resolved = r => r.status === 'resolved' || !!r.resolvedAt;
const resolveLabel = r => resolved(r) ? '撤回解决' : '标为已解决';
const serverState = r => resolved(r) ? '已解决' : r.seen ? '已看' : r.reopened ? '复发' : '新';
function setResolution(path, r, patch) {
  if (r.id) return api.errorLogs(path, 'PATCH', patch || { expectedVersion: r.version, status: resolved(r) ? 'triaged' : 'resolved' });
  const action = resolved(r) ? 'reopen' : 'resolve';
  return api.errorLogs(`${path}/${action}?expectedVersion=${encodeURIComponent(r.version)}`, 'POST', {});
}
function options(labels, selected) {
  return Object.entries(labels).map(([v, label]) => `<option value="${v}" ${v === selected ? 'selected' : ''}>${label}</option>`).join('');
}
let summaryRequest = 0;
async function refreshErrorSummary() {
  const request = ++summaryRequest, current = state.snap;
  try {
    const { newReports, openReports, newServerErrors, openServerErrors } = await api.errorLogs('error-logs/summary');
    if (request !== summaryRequest || current !== state.snap || current?.role !== 'platform') return;
    const unread = newReports + (newServerErrors ?? openServerErrors);
    const badge = $('#nav-error-count');
    badge.textContent = unread;
    badge.hidden = !unread;
    overview.setErrors(unread);
    if ($('#report-count')) {
      $('#report-count').textContent = openReports ?? newReports;
      $('#server-count').textContent = openServerErrors;
    }
  } catch (err) {
    if (request === summaryRequest && state.tab === 'errors') toast(err.message, 'error');
  }
}

function errorTime(t) {
  const iso = new Date(t * 1000).toISOString();
  return `<span class="num muted" title="${fmtDateTime(iso)}">${fmtRelative(iso)}</span>`;
}
function renderErrors() {
  if ($('#error-list')) { $('#error-list').poll(); return; }
  $('#workspace').innerHTML = `<div class="panel"><div class="panel__head"><div class="toolbar toolbar--filters">
    <div class="segmented" id="error-tabs">
      <button class="segmented__item is-active">客户端上报 · <span id="report-count">…</span> 未解决</button>
      <button class="segmented__item">服务端错误 · <span id="server-count">…</span> 未解决</button>
    </div>
    ${tenantFilter('report-tenant', draft('reports', { offset: 0 }).tenantId)}
    <input type="search" class="input input--search" id="error-search" placeholder="搜索反馈和错误…">
    <select class="select" aria-label="状态" id="error-filter"></select>
    <select class="select" aria-label="类型" id="error-kind">${options({'':'全部类型', ...reportNames})}</select>
    </div></div><div id="error-list"></div></div>`;
  const slot = $('#error-list'), search = $('#error-search'), filter = $('#error-filter'), kind = $('#error-kind');
  const tabs = [...$('#error-tabs').children];
  const tenant = $('#report-tenant');
  const view = draft('inbox', { tab: 0 });
  const generation = workspaceGeneration;
  const reads = reportReads(slot, modal, () => {
    if (generation === workspaceGeneration) refreshErrorSummary();
  });
  let client, filters, timer;
  // Hold the order across pages, not the data. A poll still gets current
  // versions, while our own reads and edits cannot move a row past the pager.
  let order, revision = 0;
  function resetOrder() {
    historyRequests.abort();
    revision++;
    order = null;
    if (filter.value === 'new') filters.offset = 0;
    waitFor(slot);
  }
  function selectTab(i) {
    clearTimeout(timer);
    detailRequests.abort();
    view.tab = i;
    tabs.forEach((b, j) => b.classList.toggle('is-active', i === j));
    client = i === 0;
    filters = draft(client ? 'reports' : 'server', { offset: 0 });
    filter.innerHTML = options(client ? { '':'全部状态', ...reportStates } : { all:'全部状态', open:'未解决', new:'新', triaged:'已看', resolved:'已解决' }, filters.status);
    kind.hidden = tenant.hidden = !client;
    kind.value = filters.kind || '';
    search.value = filters.q || '';
    resetOrder();
    load();
  }
  async function load() {
    if (!slot.isConnected || search.dataset.composing) return;
    const task = historyRequests.next(client ? 'reports' : 'server');
    const path = client ? 'client-reports' : 'server-errors';
    try {
      const ids = client && order ? order.slice(filters.offset, filters.offset + pageSize) : null;
      const page = client ? await api.listReports(ids
        ? { ids: ids.join(','), limit: pageSize }
        : { ...pageQuery(filters), openFirst: true }, task) :
        await api.errorLogs(path + '?' + new URLSearchParams({ q: search.value.trim(), state: order ? 'all' : filter.value }));
      if (!historyRequests.isCurrent(task) || !slot.isConnected) return;
      // A rollback mid-visit can leave us talking to a server that ignores ids.
      if (ids && (page.total > ids.length || page.items.some(r => !ids.includes(r.id)))) {
        order = null;
        return load();
      }
      const total = order?.length ?? page.total;
      if (client && filters.offset && filters.offset >= total) {
        filters.offset = Math.max(0, Math.ceil(total / pageSize) - 1) * pageSize;
        return load();
      }
      const items = client ? page.items : page;
      const byID = new Map(items.map(r => [r.id || r.fingerprint, r]));
      const rows = order ? (ids || order).map(id => byID.get(id)).filter(Boolean) : items;
      // Only the server-error list is unpaged. Older report lists need offsets.
      const fullOrder = !client ? [...byID.keys()] :
        Array.isArray(page.order) && page.order.length === page.total ? page.order : null;
      if (!order && rows.length && (filter.value === 'new' || total > pageSize)) order = fullOrder;
      const people = names(state.snap);
      const columns = client ? ['类型','标题','用户 / 电脑','版本 / 系统','状态','时间'] : ['级别','组件','消息','次数','首次出现','最近出现','状态'];
      const table = rows.length ? labelled(`<div class="table-wrap" data-key="${path}"><table class="list-table"><thead><tr>${columns.map(c => `<th>${c}</th>`).join('')}<th><span class="sr-only">操作</span></th></tr></thead><tbody>${rows.map(r => {
        const id = r.id || r.fingerprint;
        const title = r.title || r.description || r.message || '无标题';
        const type = client ? reportNames[r.kind] : r.level === 'panic' ? '崩溃' : '错误';
        const color = client ? {manual:'brand',error:'warn',crash:'danger'}[r.kind] : r.level === 'panic' ? 'danger' : 'warn';
        const fresh = reads.isNew(r);
        const status = fresh ? (r.reopened ? '复发' : '新') : client ? reportStates[r.status] : serverState(r);
        const mark = fresh ? `<strong class="error-new">${status}</strong>` : status;
        return `<tr tabindex="0" data-key="${esc(id)}" data-error="${esc(id)}" class="error-row${resolved(r) ? ' is-resolved' : ''}">
          <td><span class="badge badge--${color}">${type}</span></td>
          ${client ? '' : `<td>${esc(r.component)}</td>`}
          <td><div class="cell-main error-title" title="${esc(title)}">${esc(title)}${client && r.count > 1 ? ' ×' + r.count : ''}</div></td>
          ${client ? `<td class="error-owner">${r.verified ? esc((people.get(r.tenantId) || '未知用户') + ' / ' + (people.get(r.deviceId) || '未知电脑')) : '<span class="badge badge--neutral">未验证</span>'}</td>
            <td>${esc(r.appVersion)} / ${esc(r.os)}</td><td>${mark}</td><td>${errorTime(r.createdAt)}</td>` :
          `<td>${r.count}</td><td>${errorTime(r.firstSeen)}</td><td>${errorTime(r.lastSeen)}</td><td>${mark}</td>`}
          <td><div class="row-actions"><button class="btn btn--sm" data-resolve="${esc(id)}">${resolveLabel(r)}</button></div></td></tr>`;
      }).join('')}</tbody></table></div>`) : '<div class="empty"><div class="empty__title">暂无记录</div></div>';
      arrived(slot);
      preserveView(() => morph(slot, table + (client ? pager(total, filters.offset) : '')));
      reads.observe(byID, task.signal);
      slot.refresh = (retain) => {
        if (retain && !order) order = fullOrder;
        return load();
      };
      slot.onclick = async e => {
        if (client && movePage(e, filters, () => { revision++; waitFor(slot); return load(); })) return;
        const id = e.target.closest('[data-error]')?.dataset.error;
        const row = byID.get(id);
        if (!row) return;
        const button = e.target.closest('[data-resolve]');
        const item = path + '/' + encodeURIComponent(id);
        const current = revision;
        if (button) button.disabled = true;
        await reads.beforeEdit(row);
        if (current !== revision || !slot.isConnected || slot.inert || generation !== workspaceGeneration) {
          if (button) button.disabled = false;
          return;
        }
        if (!button) return openError(item, !!row.id, slot);
        let saved = false;
        try {
          await setResolution(item, row);
          saved = true;
        } catch (err) {
          if (slot.isConnected) toast(err.message, 'error');
        } finally {
          if (button.isConnected) button.disabled = false;
          if (slot.isConnected && current === revision) slot.refresh(saved);
          if (generation === workspaceGeneration) refreshErrorSummary();
        }
      };
      slot.onkeydown = e => { if (e.key === 'Enter' && e.target.dataset.error) e.target.click(); };
    } catch (err) {
      if (historyRequests.isCurrent(task) && slot.isConnected) {
        waitFor(slot);
        toast(err.message, 'error');
        return false;
      }
    }
  }
  slot.resetOrder = resetOrder;
  slot.poll = load;
  tabs.forEach((b,i) => { b.onclick = () => selectTab(i); });
  function changed(e) {
    if (e.isComposing) return;
    clearTimeout(timer);
    detailRequests.abort();
    resetOrder();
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
    const logs = block('客户端日志', p.logs, 'error-logs', `<select class="select select--sm" id="log-level" aria-label="日志级别">${options({'':'全部级别', ERROR:'错误', WARN:'警告', INFO:'信息'})}</select>`);
    const json = value => value && JSON.stringify(value, null, 2);
    const details = client ? `<div class="toolbar"><span>${reportNames[r.kind]} · 服务端接收 ${errorTime(r.createdAt)} · 客户端报告发生时间 ${esc(occurredText(p.occurredAt))}</span>
      <select class="select" aria-label="处理状态" id="report-status">${options(reportStates,local?.status ?? r.status)}</select></div>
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
       ${client ? `<button class="btn" id="error-toggle">${resolveLabel(r)}</button>` : ''}
       <button class="btn btn--primary" id="error-save">${client ? '保存' : resolveLabel(r)}</button>`);
    modal.classList.add('error-detail');
    for (const b of modal.querySelectorAll('[data-copy]')) {
      b.onclick = () => copyFrom(b, $('#' + b.dataset.copy).textContent);
    }
    if (logs) $('#log-level').onchange = e => {
      $('#error-logs').textContent = p.logs.split('\n').filter(l => !e.target.value || l.includes(' ' + e.target.value + ' ')).join('\n');
    };
    let base = r;
    const values = () => ({ status: $('#report-status').value, adminNote: $('#report-note').value });
    function showVersion(conflict) {
      const el = $('#report-version');
      el.classList.toggle('form-error', conflict);
      el.hidden = !conflict;
      el.textContent = conflict
        ? '记录已变化。本地草稿已保留，请对照后再保存。\n远端状态 ' + reportStates[base.status] + '\n远端备注 ' + (base.adminNote || '空') : '';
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
    const del = $('#error-delete'), save = $('#error-save'), toggle = $('#error-toggle');
    const back = document.createElement('button');
    back.className = 'btn';
    back.textContent = '返回详情';
    modalFoot.append(back);
    function deleting(active) {
      back.hidden = !active;
      save.hidden = active;
      if (toggle) toggle.hidden = active;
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
        if (!remove) return setResolution(path, base, patch);
        return api.errorLogs(`${path}?expectedVersion=${encodeURIComponent(base.version)}`, 'DELETE');
      });
      if (result?.ok) {
        drafts.delete(draftKey);
        if (slot.isConnected) slot.refresh(!remove && (!client || patch.status === 'resolved' || resolved(base)));
        refreshErrorSummary();
      } else if (result?.error?.status === 409 && client) {
        const request = dialogs.nextTask();
        del.disabled = true;
        save.disabled = toggle.disabled = true;
        try {
          const latest = await api.errorLogs(path);
          dialogs.update(request, () => {
            const edits = reportChanges(base, values());
            if (!('status' in edits)) $('#report-status').value = latest.status;
            if (!('adminNote' in edits)) $('#report-note').value = latest.adminNote || '';
            base = latest;
            $('#report-note').oninput();
            showVersion(true);
            toggle.textContent = resolveLabel(base);
            del.disabled = save.disabled = toggle.disabled = false;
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
    if (toggle) toggle.onclick = () => {
      $('#report-status').value = resolved(base) ? 'triaged' : 'resolved';
      $('#report-status').onchange();
      change(false);
    };
    save.onclick = () => change(false);
  } catch (err) {
    if (detailRequests.isCurrent(task)) toast(err.message, 'error');
  }
}
boot().finally(() => {
  const notice = consumeSessionChangeNotice();
  if (notice) toast(notice, 'error');
});
