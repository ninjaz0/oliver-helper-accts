import {
  api, consumeSessionChangeNotice, createLatestRequest, createServerClock,
  createStatePoller, setUnauthorizedHandler, watchSessionChanges,
} from './api.js';
import { needsStep, passwordProblem, showSteps, signIn } from './session.js';
import { createShop } from './shop.js';
import { createModalController } from './modal.js';
import { resolveDownloadTargets } from './download.js';
import { createCliEnrollHelper, describeDeviceStatus, formatDeviceLabel, renderDeviceCapacity } from './devices.js';
import { buildActionConfirm, grantCounts, interpretDeliveryOutcome, rented, renderGrantTerm, validateGrantDraft } from './grants.js';
import { accountFreshness, countdownText, snapshotFreshness, windowFreshness } from './freshness.js';
import { exclusiveForUser, exclusivePortal, exclusiveSelect, exclusiveWithChange } from './exclusive.js';
import { createWarningHistory, currentBudget, managedStopReason, renderPortalBudgets } from './budgets.js';
import {
  esc, fmtDateTime, portalAccountModeMeta, grantStatusMeta, renderQuotaMini,
  createToaster, setBusy, portalHealthMeta, swapStatusMeta, fmtBytes, fmtDate,
  copyText, USAGE_TZ, usageRange, usageTotals, fmtExactInt, fmtRatio, fmtDurationCompact,
  renderUsageTrendChart, usageStateMeta, fmtPlan, toEpochMs,
} from './format.js';

const $ = (sel, root = document) => root.querySelector(sel);
const state = { epoch: 0, snap: null, selectedTenantId: '', context: null, scope: null };
const seenBudgetWarnings = createWarningHistory();
const timeText = ms => new Date(ms).toLocaleTimeString('zh-CN', { hour12: false });
let clock = createServerClock();
let modal, toast, cli, tenantSelect, poller, shop, view = 'service';

export function usageScope(epoch, source, tenant) {
  if (!tenant?.id || !source || (source.role !== 'platform' && source.tenantId !== tenant.id)) return null;
  return { key: JSON.stringify([epoch, source.role, tenant.id, tenant.userKind, tenant.accessMode]),
    tenantId: tenant.id, view: 'customer' };
}

export function createReportLoader(request = api.getUsageReport) {
  const stream = createLatestRequest();
  return {
    abort: stream.abort,
    async load(scope, days, by, now, commit, fail) {
      const { from, buckets } = usageRange(days, now);
      const params = { tenantId: scope.tenantId, view: scope.view, by, from, to: Math.floor(now) + 1,
        granularity: 'day', tz: USAGE_TZ, includeEstimated: true };
      const token = stream.next(JSON.stringify([scope.key, days, params]));
      try {
        const data = await request(params, { signal: token.signal });
        if (!stream.isCurrent(token)) return;
        if (!data?.summary || !Array.isArray(data.daily) || !Array.isArray(data.breakdown) || data.by !== by) {
          throw new Error('报表数据不完整，请重试');
        }
        commit(data, buckets);
      } catch (err) {
        if (stream.isCurrent(token)) fail(err);
      }
    },
  };
}

export function batchResult({ checked = 0, failed = 0, skipped = 0, ok }) {
  const warning = failed > 0 || ok === false;
  const label = warning ? (checked ? '部分失败' : '全部失败') : checked ? '完成' : '无新结果';
  return { warning, message: `查额${label} · 成功 ${checked} · 失败 ${failed} · 跳过 ${skipped}` };
}

export function checkTenantUsage(tenantId, signal) {
  if (!tenantId) throw new Error('请先选择用户');
  return api.postPortalCheckUsage({ tenantId, force: true }, { signal });
}

export function submitGrant(controller, draft) {
  if (!draft.ok || !draft.payload) return;
  return controller.runPending((payload, task) => api.createGrant(payload, { signal: task.signal }),
    { payload: draft.payload });
}

function startPortal() {
  toast = createToaster($('#toast-region'));
  tenantSelect = $('#portal-tenant-select');
  modal = createModalController({
    dialog: $('#portal-modal'), title: $('#pm-title'), body: $('#pm-body'),
    foot: $('#pm-foot'), close: $('#pm-close'),
  }, { fallbackFocus: () => $('#btn-portal-refresh') });
  cli = createCliEnrollHelper({ root: $('#cli-root'), clock: {
    now: () => clock.now(), inBand: t => clock.inBand(t), uncertaintyMs: () => clock.uncertaintyMs(),
  }, onChange() {
    const generate = $('#cli-root [data-generate]');
    if (!generate || generate.previousElementSibling?.classList.contains('field__hint')) return;
    const instruction = document.createElement('p');
    instruction.className = 'field__hint';
    instruction.textContent = '注册码 10 分钟有效，仅在此处临时显示。收起后清空，请在目标设备单独输入。';
    generate.before(instruction);
  } });
  shop = createShop({ root: $('#portal-shop'), open: openModal, modal, toast, now: () => clock.now(), go: setPage, refresh: () => poller?.refresh(true) });
  $('#portal-nav').onclick = e => {
    const page = e.target.closest('[data-view]')?.dataset.view;
    if (page) setPage(page);
  };
  $('#shop-notice').onclick = e => { if (e.target.closest('button')) setPage('orders'); };
  $('#auth-mode').onclick = e => {
    const mode = e.target.closest('[data-auth-mode]')?.dataset.authMode;
    if (mode) setAuthMode(mode);
  };
  $('#register-form').onsubmit = register;
  watchSessionChanges(returnToLogin);
  setUnauthorizedHandler(() => {
    const expired = !!state.snap || state.authenticated;
    returnToLogin();
    if (expired) toast('会话已过期，请重新登录', 'error');
  });
  const notice = consumeSessionChangeNotice();
  if (notice) $('#session-notice').textContent = notice;
  $('#btn-portal-retry').onclick = boot;
  $('#btn-portal-toggle-key').onclick = () => maskPassword($('#portal-key').type === 'text');
  $('#portal-login-form').onsubmit = login;
  $('#portal-login-form').oninput = e => {
    if (e.target.value.trim() || (e.target.id === 'portal-key' && e.target.value)) clearInvalid(e.target);
    if (!$('#portal-login-form [aria-invalid]')) $('#portal-login-error').hidden = true;
  };
  $('#btn-portal-logout').onclick = $('#boot-logout').onclick = logout;
  $('#btn-portal-refresh').onclick = manualRefresh;
  tenantSelect.onchange = () => {
    if (state.snap?.role !== 'platform' || modal.pending) return;
    state.invalidTarget = false;
    state.selectedTenantId = tenantSelect.value;
    render();
  };
  $('#portal-content').onclick = onAction;
  $('#portal-content').onchange = e => {
    if (e.target.matches('[data-exclusive-auto-switch], [data-exclusive-device]')) saveExclusive(e.target);
  };
  $('#portal-usage').onclick = usageClick;
  $('#portal-history').onclick = e => {
    const btn = e.target.closest('[data-offset]');
    if (btn) loadHistory(state.scope, Number(btn.dataset.offset));
  };
  document.addEventListener('click', e => {
    const trigger = e.target.closest('[data-open-download]');
    if (trigger) openDownloadModal(trigger);
  });
  document.addEventListener('visibilitychange', () => {
    maskPassword();
    if (!document.hidden && state.snap) {
      render();
      poller.refresh(true);
      const s = state.scope;
      if (s && clock.now() - s.reportAt >= 60000) loadUsage(s);
      if (s) loadDevices(s);
    }
  });
  boot();
}

// The shop and the account pages belong to customers. An administrator who
// looks at a customer sees only their services.
function setPage(page) {
  view = page;
  const nav = $('#portal-nav');
  for (const btn of document.querySelectorAll('#portal-nav [data-view]')) {
    const on = btn.dataset.view === page;
    btn.classList.toggle('is-active', on);
    if (on) btn.setAttribute('aria-current', 'page'); else btn.removeAttribute('aria-current');
    // The row scrolls sideways on a phone.
    if (on) nav.scrollLeft = btn.offsetLeft - nav.offsetLeft - 80;
  }
  $('#portal-service').hidden = page !== 'service';
  $('#portal-shop').hidden = page === 'service';
  if (page === 'service') shop.hide(); else shop.show(page);
  window.scrollTo?.(0, 0);
}
function setAuthMode(mode) {
  for (const btn of document.querySelectorAll('#auth-mode [data-auth-mode]')) {
    const on = btn.dataset.authMode === mode;
    btn.classList.toggle('is-active', on);
    btn.setAttribute('aria-pressed', String(on));
  }
  $('#auth-mode').hidden = mode === 'step';
  $('#auth-step').hidden = mode !== 'step';
  $('#portal-login-form').hidden = mode !== 'login';
  $('#register-form').hidden = mode !== 'register';
  if (mode !== 'step') $('#auth-step').replaceChildren();
  $(mode === 'register' ? '#reg-invite' : '#portal-user').focus();
}
async function register(e) {
  e.preventDefault();
  const epoch = state.epoch, form = e.currentTarget, error = $('#register-error'), btn = $('[type="submit"]', form);
  if (btn.disabled) return;
  const invite = $('#reg-invite').value.trim(), username = $('#reg-user').value.trim(), password = $('#reg-pass').value;
  error.textContent = !invite || !username ? '请填写邀请码和登录账号' : passwordProblem(password, $('#reg-again').value).replace('新密码', '密码');
  error.hidden = !error.textContent;
  if (error.textContent) return;
  setBusy(btn, true, '注册中…');
  try {
    await api.register({ invite, username, password });
    if (epoch !== state.epoch) return;
    form.reset();
    state.authenticated = true;
    state.firstPage = 'shop';
    boot();
  } catch (err) {
    if (epoch !== state.epoch) return;
    error.textContent = err.message;
    error.hidden = false;
  } finally {
    setBusy(btn, false);
  }
}
/** What a session has to do before it can be used: a new password, two-step codes. */
function finishSteps(restricted) {
  showView('login');
  setAuthMode('step');
  const epoch = state.epoch;
  showSteps($('#auth-step'), restricted, { leave: logout, done() {
    if (epoch !== state.epoch) return;
    setAuthMode('login');
    state.authenticated = true;
    boot();
  } }).catch(err => {
    if (epoch !== state.epoch || err.status === 401) return;
    setAuthMode('login');
    $('#portal-login-error').textContent = err.message;
    $('#portal-login-error').hidden = false;
  });
}
function showView(view) {
  for (const id of ['boot', 'login', 'app']) $('#portal-' + id).hidden = id !== view;
  maskPassword();
}

function maskPassword(mask = true) {
  $('#portal-key').type = mask ? 'password' : 'text';
  $('#btn-portal-toggle-key').setAttribute('aria-pressed', String(!mask));
}

function clearInvalid(input) {
  input.removeAttribute('aria-invalid');
  input.removeAttribute('aria-describedby');
}

function resetLogin() {
  $('#portal-login-form').reset();
  $('#register-form').reset();
  $('#portal-code-field').hidden = true;
  $('#register-error').hidden = true;
  for (const input of [$('#portal-user'), $('#portal-key')]) {
    input.value = '';
    clearInvalid(input);
    input.disabled = false;
  }
  $('#portal-login-error').hidden = true;
  $('#portal-login-error').textContent = '';
  setBusy($('#portal-login-submit'), false);
  $('#btn-portal-toggle-key').disabled = false;
}

function returnToLogin() {
  state.epoch++;
  state.authenticated = false;
  state.invalidTarget = false;
  poller?.stop();
  resetScope();
  seenBudgetWarnings.clear();
  clock = createServerClock();
  state.snap = state.context = null;
  state.selectedTenantId = '';
  for (const id of ['toast-region', 'portal-tenant-select', 'portal-tenant-name', 'portal-tenant-meta',
    'preview-target', 'sync-at', 'sync-warning', 'portal-boot-err-msg']) $('#' + id).replaceChildren();
  shop?.reset();
  view = 'service';
  delete state.firstPage;
  resetLogin();
  showView('login');
  setAuthMode('login');
}

async function boot() {
  const epoch = state.epoch;
  showView('boot');
  $('#portal-boot-err').hidden = true;
  $('#portal-boot').setAttribute('aria-busy', 'true');
  $('#boot-title').textContent = state.authenticated ? '已登录，正在载入数据…' : '连接中…';
  poller?.stop();
  poller = createStatePoller({
    clock, canPoll: () => !document.hidden && !modal.pending,
    onSnapshot(snap) {
      if (epoch !== state.epoch) return false;
      if (state.snap && (snap.role !== state.snap.role || snap.tenantId !== state.snap.tenantId ||
          snap.loginInstance !== state.snap.loginInstance)) {
        returnToLogin();
        boot();
        return false;
      }
      const first = !state.snap;
      if (first) state.selectedTenantId = snap.tenantId || '';
      state.syncedAt = clock.now();
      state.snap = snap;
      showView('app');
      render(true);
      if (first) startCustomer(snap);
    },
    onStatusChange(status) {
      const health = snapshotFreshness(status);
      $('#sync-at').textContent = `${health.badge} · 最近更新 ${health.lastSyncedAt ? timeText(state.syncedAt) : '—'}`;
      $('#sync-warning').hidden = !health.banner;
      $('#sync-warning').textContent = health.banner;
    },
  });
  poller.start();
  const result = await poller.refresh();
  if (epoch !== state.epoch) return;
  $('#portal-boot').setAttribute('aria-busy', 'false');
  if (result.adopted) return;
  poller.stop();
  if (needsStep(result.error)) {
    // Administrators finish in the console, where their work is.
    if (result.error.code === 'totp_setup_required') window.location.href = '/admin/';
    else finishSteps('password');
    return;
  }
  showView('boot');
  $('#boot-title').textContent = state.authenticated ? '已登录，数据未载入' : '连接失败';
  $('#portal-boot-err-msg').textContent = result.error?.message || '无法核对服务端时间，请重试';
  $('#portal-boot-err').hidden = false;
  $('#btn-portal-retry').focus();
}

async function login(e) {
  e.preventDefault();
  const epoch = state.epoch;
  const user = $('#portal-user'), key = $('#portal-key'), btn = $('#portal-login-submit');
  if (btn.disabled) return;
  const username = user.value.trim(), password = key.value;
  const error = $('#portal-login-error');
  maskPassword();
  error.hidden = true;
  if (!username || !password) {
    for (const field of [user, key]) {
      if (field === user ? username : password) continue;
      field.setAttribute('aria-invalid', 'true');
      field.setAttribute('aria-describedby', error.id);
    }
    error.textContent = !username && !password ? '请输入账号和密码' : !username ? '请输入账号' : '请输入密码';
    error.hidden = false;
    (!username ? user : key).focus();
    return;
  }
  setBusy(btn, true, '登录中…');
  user.disabled = key.disabled = $('#btn-portal-toggle-key').disabled = true;
  try {
    const code = $('#portal-code').value.trim();
    const result = await signIn({ username, password, ...(code && { code }) });
    if (epoch === state.epoch && result.role === 'platform') {
      resetLogin();
      window.location.href = '/admin/';
      return;
    }
    if (epoch === state.epoch && result.restricted) {
      resetLogin();
      finishSteps(result.restricted);
      return;
    }
  } catch (err) {
    if (epoch !== state.epoch) return;
    if (err.code === 'totp_required') {
      $('#portal-code-field').hidden = false;
      setTimeout(() => $('#portal-code').focus());
    }
    $('#portal-code').value = '';
    error.textContent = err.message;
    error.hidden = false;
    return;
  } finally {
    if (epoch === state.epoch) {
      setBusy(btn, false);
      user.disabled = key.disabled = $('#btn-portal-toggle-key').disabled = false;
      maskPassword();
    }
  }
  if (epoch !== state.epoch) return;
  resetLogin();
  state.authenticated = true;
  boot();
}

async function logout(e) {
  const btn = e.currentTarget, epoch = state.epoch;
  if (modal.pending) return;
  cli.close();
  poller.stop();
  openModal('退出登录', '', '', btn);
  const outcome = await modal.runPending((_, task) => api.logout({ signal: task.signal }),
    { message: '正在退出登录…' });
  if (epoch !== state.epoch || !outcome) return;
  if (outcome.ok || outcome.error?.status === 401) returnToLogin();
  else {
    modal.announce('退出结果待核对，会话可能仍有效，请重新加载或稍后重试。');
    if (state.snap) poller.start();
  }
}

function resetScope() {
  const s = state.scope;
  panels.delete($('#portal-content'));
  panels.delete($('#portal-history'));
  s?.controller.abort();
  s?.report.abort();
  s?.devices.abort();
  s?.history.abort();
  clearTimeout(s?.timer);
  state.scope = null;
  if (s) $('#toast-region').replaceChildren();
  modal.forceClose();
  cli.reset();
  for (const id of ['portal-content', 'portal-budgets', 'portal-history', 'pu-summary', 'pu-trend',
    'pu-breakdown', 'pu-devices', 'pu-sub', 'check-result', 'snapshot-result']) $('#' + id).replaceChildren();
  for (const id of ['portal-usage', 'portal-budgets', 'portal-history', 'cli-root']) $('#' + id).hidden = true;
  $('#btn-portal-refresh').disabled = false;
}

async function manualRefresh() {
  if (view !== 'service') shop.show(view);
  const s = state.scope;
  if (!s) { await poller.refresh(); return; }
  if (s.refreshing) return;
  s.refreshing = true;
  $('#btn-portal-refresh').disabled = true;
  loadUsage(s);
  loadDevices(s);
  if (state.context.mode === 'pool_managed') loadHistory(s, s.offset);
  const check = $('#check-result');
  check.className = '';
  $('#snapshot-result').textContent = '';
  try {
    if (state.context.tenant.userKind === 'exclusive') {
      check.textContent = '独享账号仅同步服务端已有读数';
    } else {
      check.textContent = '正在核对此用户的账号额度…';
      const response = await checkTenantUsage(s.tenantId, s.controller.signal);
      if (s !== state.scope) return;
      const result = batchResult(response);
      check.textContent = result.message;
      if (result.warning) check.className = 'form-error';
    }
  } catch (err) {
    if (s !== state.scope) return;
    check.className = 'form-error';
    check.textContent = '查额失败 · ' + err.message;
  } finally {
    if (s === state.scope) {
      s.refreshing = false;
      $('#snapshot-result').textContent = '正在读取快照…';
      const result = await poller.refresh();
      if (s === state.scope) {
        $('#snapshot-result').textContent = result.adopted ? '快照已更新' : '快照未更新，请重试';
        $('#btn-portal-refresh').disabled = false;
      }
    }
  }
}

// Latest-ending binding first; permanent bindings ('' expiry) win.
function widestBinding(bindings) {
  let best = null;
  for (const b of bindings) {
    if (!best || !b.expiresAt || (best.expiresAt && Date.parse(b.expiresAt) > Date.parse(best.expiresAt))) best = b;
    if (!best.expiresAt) break;
  }
  return best;
}

// Builds the tenant's view for both a tenant login and a platform preview.
// Only accounts covered by an unexpired pool are usable; each carries the
// covering pool's name and real availability (never the internal AT clock).
function tenantContext(source, tenant) {
  const mode = tenant.accessMode || 'pool_free';
  const target = mode === 'single' ? tenant.singleAccountId : tenant.currentAccountId;
  const poolNames = new Map((source.pools || []).map((p) => [p.id, p.name]));
  const pools = mode === 'single'
    ? []
    : (tenant.pools || []).map((b) => ({ ...b, poolName: b.poolName || poolNames.get(b.poolId) || '号池' }));
  for (const b of pools) b.pending = !b.expired && windowFreshness(b.expiresAt, clock).stale;
  const activePools = pools.filter(b => !b.expired && !b.pending);
  const shownPools = new Set((source.pools || []).filter((p) => p.showActiveUsers).map((p) => p.id));
  const accounts = [];
  if (mode === 'single') {
    const a = (source.accounts || []).find((x) => x.id === target);
    if (a) {
      accounts.push({ ...a, poolIds: [], poolName: '', availableUntil: '', showActiveUsers: false });
    }
  } else {
    for (const a of source.accounts || []) {
      if (mode === 'pool_managed' && a.id !== target) continue;
      const covering = activePools.filter((b) => a.poolIds?.includes(b.poolId));
      if (!covering.length && (source.role === 'platform' || mode === 'pool_free' || pools.some(p => p.pending))) continue;
      const best = widestBinding(covering);
      accounts.push({
        ...a,
        poolIds: covering.map((b) => b.poolId),
        poolName: best?.poolName || '',
        // The server computes this for tenant sessions; derive it for platform previews.
        availableUntil: source.role === 'tenant' ? (a.availableUntil || '') : (best?.expiresAt || ''),
        showActiveUsers: source.role === 'tenant' ? Boolean(a.showActiveUsers) : covering.some((b) => shownPools.has(b.poolId)),
      });
    }
  }
  const swapRequests = (source.swapRequests || []).filter((r) => r.tenantId === tenant.id);
  return {
    tenant, clock,
    mode,
    pools,
    activePools,
    swapRequests,
    pendingSwap: swapRequests.some((r) => r.status === 'pending'),
    accounts,
    devices: source.devices.filter((d) => d.tenantId === tenant.id),
    grants: source.grants.filter((g) => g.tenantId === tenant.id).map(g => portalGrant(g, clock)),
  };
}

function portalGrant(g, clock) {
  const pending = windowFreshness(g.endsAt, clock).stale;
  return { ...g, pending, canRotate: !pending && g.kind === 'share' && ['active', 'standby'].includes(g.status) };
}

// A selector for the focused control inside root, or '' when focus is elsewhere.
const FOCUS_KEYS = ['data-exclusive-auto-switch', 'data-exclusive-device', 'data-p-action', 'data-p-assign', 'data-p-rotate', 'data-p-revoke', 'data-p-release', 'data-offset', 'data-open-download'];
function focusKey(root) {
  const el = document.activeElement;
  if (!el || !root.contains(el)) return '';
  const attr = FOCUS_KEYS.find((name) => el.hasAttribute(name));
  return attr ? `[${attr}="${CSS.escape(el.getAttribute(attr))}"]` : '';
}

const panels = new WeakMap();
function replacePanel(root, html) {
  if (root.firstChild && panels.get(root) === html) return;
  panels.set(root, html);
  const key = focusKey(root);
  const scroll = [...root.querySelectorAll('.table-wrap')].map(el => el.scrollLeft);
  root.innerHTML = html;
  for (const table of root.querySelectorAll('.portal-rows')) {
    const labels = [...table.tHead.rows[0].cells].map(cell => cell.textContent);
    for (const row of table.tBodies[0].rows) {
      for (const cell of row.cells) {
        const label = document.createElement('span');
        label.className = 'card-label';
        label.setAttribute('aria-hidden', 'true');
        label.textContent = labels[cell.cellIndex];
        cell.prepend(label);
      }
    }
  }
  root.querySelectorAll('.table-wrap').forEach((el, i) => { el.scrollLeft = scroll[i] || 0; });
  if (!key || $('#portal-modal').open) return;
  const target = $(key, root);
  if (target && !target.disabled) target.focus({ preventScroll: true });
  else {
    const title = $('h2', root);
    if (title) {
      title.tabIndex = -1;
      title.focus({ preventScroll: true });
    }
    toast('原操作已不可用，请核对最新状态');
  }
}

async function startCustomer(snap) {
  const customer = snap.role !== 'platform';
  $('#portal-nav').hidden = !customer;
  $('#shop-notice').hidden = true;
  setPage(customer && state.firstPage || 'service');
  delete state.firstPage;
  if (!customer) return;
  const epoch = state.epoch, soon = await shop.reminders();
  if (epoch !== state.epoch || !soon.length) return;
  $('#shop-notice').innerHTML = `<div class="banner__body">${soon.length === 1 ? `${esc(soon[0].name)} 将于 ${esc(fmtDateTime(soon[0].endsAt))} 到期` : `${soon.length} 个独享服务将在 3 天内到期`}，续期会保留剩余时间。
    <button type="button" class="btn btn--sm">去续期</button></div>`;
  $('#shop-notice').hidden = false;
}
function render(snapshot = false) {
  const source = state.snap;
  if (!source) return;
  const isPlatform = source.role === 'platform';
  const id = isPlatform ? state.selectedTenantId : source.tenantId;
  const tenant = source.tenants.find(t => t.id === id);
  const scope = usageScope(state.epoch, source, tenant);
  const changed = scope?.key !== state.scope?.key;
  if (changed) {
    const interrupted = state.scope?.change && state.scope.tenantId === scope?.tenantId;
    resetScope();
    if (interrupted) openModal('独享配置已变化', '<p>用户模式已变化，原操作结果待核对。请刷新或联系管理员。</p>',
      '<button type="button" class="btn" data-modal-cancel>关闭</button>', $('#btn-portal-refresh'));
  }
  state.context = tenant ? tenantContext(source, tenant) : null;
  $('#btn-back-admin').hidden = !isPlatform;
  $('#portal-context').hidden = !isPlatform;
  $('#portal-brand-tenant').hidden = !tenant;
  const preview = isPlatform && tenant && tenant.id !== source.tenantId;
  $('#portal-tenant-name').textContent = tenant ? (preview ? '代看 · ' : '') + tenant.name : '';
  const plan = tenant?.userKind !== 'exclusive' && tenant?.planName;
  $('#portal-tenant-meta').textContent = plan || '';
  $('#portal-tenant-meta').hidden = !plan;
  if (isPlatform) {
    if (id && !tenant) {
      state.invalidTarget = true;
      state.selectedTenantId = '';
    }
    const options = [['', '请选择用户'], ...source.tenants.map(t => [t.id, t.name + ' · ' + t.id])];
    if (options.length !== tenantSelect.options.length || options.some(([id, label], i) =>
      tenantSelect.options[i].value !== id || tenantSelect.options[i].text !== label)) {
      tenantSelect.replaceChildren(...options.map(([id, label]) => new Option(label, id)));
    }
    tenantSelect.value = tenant?.id || '';
    $('#preview-target').textContent = tenant ? (preview ? '正在代看 · ' : '本人 · ') + tenant.name :
      state.invalidTarget ? '原代看目标已失效，请重新选择' : '请选择要代看的用户';
  }
  if (!scope) {
    $('#portal-content').innerHTML = '<section class="panel empty">暂无可用用户，请重新选择或联系管理员。</section>';
    return;
  }
  if (changed) {
    state.scope = { ...scope, controller: new AbortController(), report: createReportLoader(),
      devices: createLatestRequest(), history: createLatestRequest(), offset: 0, days: 30, by: 'device',
      reportAt: 0, switches: new Map() };
    cli.setTenant(tenant.id);
    $('#cli-root').hidden = $('#portal-usage').hidden = false;
    loadUsage(state.scope);
    loadDevices(state.scope);
  }
  const s = state.scope;
  if (snapshot || changed) {
    s.savedChoice = null;
    s.issued = [];
    if (tenant.userKind !== 'exclusive' && !s.loadingBudget) {
      s.budgetBatch = syncBudgets(s, clock, (res) => {
        if (state.scope !== s) return;
        if (res && state.snap.role === 'tenant' && res.enabled !== false) {
          for (const msg of seenBudgetWarnings.warnings(state.snap.loginInstance, res, state.context)) toast(msg);
        }
        render();
      });
    }
    if (state.context.mode === 'pool_managed') {
      const signature = JSON.stringify(state.context.swapRequests);
      if (signature !== s.swapSignature) {
        s.pendingSwap = state.context.pendingSwap;
        loadHistory(s, changed ? 0 : s.offset);
      }
      s.swapSignature = signature;
    }
    if (s.by === 'account' && s.visible !== visibleAccounts()) loadUsage(s);
    if (s.data && s.by === 'device') drawBreakdown(s);
    if (s.collection) drawDevices(s);
  }
  drawContent(s);
  drawBudgets(s);
  scheduleDeadline(s);
}

function visibleAccounts() {
  const { tenant, accounts } = state.context;
  const list = tenant.userKind === 'exclusive' ? exclusiveForUser(state.snap, tenant.id, clock) : accounts;
  return JSON.stringify(list.map(a => [a.id, a.email]));
}

const beijingDay = ms => usageRange(2, ms).buckets.at(-1);

function scheduleDeadline(s) {
  clearTimeout(s.timer);
  const ctx = state.context;
  const deadlines = [
    ...ctx.pools.map(p => p.expiresAt), ...ctx.grants.map(g => g.endsAt),
    ...ctx.accounts.flatMap(a => [a.rateLimitResetAt, a.quota?.primaryResetAt, a.quota?.secondaryResetAt]),
    ...(state.snap.exclusiveAccounts || []).filter(a => a.tenantId === s.tenantId)
      .flatMap(a => [a.endsAt, a.quotaValidUntil]),
    ...(s.budget?.budgets || []).flatMap(b => [b.resetAt, b.nextCheckAt, b.checkedAt && b.checkedAt + 60]),
    s.eligibleUntil,
  ];
  const now = clock.now();
  const error = clock.uncertaintyMs();
  // Midnight rolls the reporting range forward. Other deadlines invalidate
  // displayed claims as soon as the server could have reached them.
  const midnight = Date.parse(beijingDay(now) + 'T00:00:00+08:00') + 86400000;
  const next = deadlines.map(toEpochMs).filter(t => t > now + error)
    .reduce((a, b) => Math.min(a, b - error), midnight);
  s.timer = setTimeout(() => {
    if (state.scope !== s) return;
    render();
    if (s.day !== beijingDay(clock.now()) ||
      (s.by === 'account' && s.visible !== visibleAccounts())) loadUsage(s);
    if (!document.hidden && !modal.pending) poller.refresh(true);
  }, Math.max(1, Math.min(2147483647, Math.ceil(next - now))));
}

function drawBudgets(s) {
  const panel = $('#portal-budgets');
  const html = s.budget ? renderPortalBudgets(s.budget, state.context) : '';
  const error = s.budgetError || s.eligibilityError;
  const content = (error ? '<p class="budget-notice" role="alert">个人额度或操作资格核对失败，请刷新。下方如有数据为上次结果。</p>' : '') + html;
  if (content !== s.budgetHTML) panel.innerHTML = s.budgetHTML = content;
  panel.hidden = !error && !html;
}

// Publish denials immediately. Only a complete pair of responses can grant access.
export async function syncBudgets(s, clock, redraw) {
  const opts = { signal: s.controller.signal };
  const started = clock.now();
  s.loadingBudget = true;
  const [budget, rules] = await Promise.allSettled([
    api.budgets(s.tenantId, opts).then(res => {
      if (!Array.isArray(res.budgets)) throw new Error('额度数据不完整');
      if (opts.signal.aborted) return;
      s.budget = res;
      s.budgetError = false;
      redraw(res);
    }),
    api.getBudgetEligibility(s.tenantId, opts).then(res => {
      if (res.tenantId !== s.tenantId || !res.eligibility) throw new Error('资格不匹配');
      if (!opts.signal.aborted && s.eligibility) {
        s.eligibility = withoutRevoked(s.eligibility, res.eligibility);
        redraw();
      }
      return res.eligibility;
    }),
  ]);
  if (opts.signal.aborted) return;
  s.loadingBudget = false;
  s.budgetError = budget.status === 'rejected';
  s.eligibilityError = rules.status === 'rejected';
  if (!s.budgetError && !s.eligibilityError) {
    s.eligibility = rules.value;
    s.eligibleUntil = started + 60000;
  }
  redraw();
}

// Keep only the permissions that both answers give.
function withoutRevoked(old, latest) {
  return Object.fromEntries(Object.entries(old).filter(([id]) => latest[id]).map(([id, rule]) => {
    const next = latest[id];
    const lost = rule.canGrant && !next.canGrant || rule.canSwapOut && !next.canSwapOut;
    return [id, lost ? { ...next, canGrant: rule.canGrant && next.canGrant, canSwapOut: rule.canSwapOut && next.canSwapOut } : rule];
  }));
}

export function eligibleAccounts(ctx, rules, budgets) {
  const blocked = (budgets || []).filter(b => b.tenantId === ctx.tenant.id && b.state === 'enforce')
    .map(b => currentBudget(b, ctx.clock))
    .filter(b => ['exhausted', 'pending', 'stale', 'frozen', 'waiting'].includes(b.status));
  if (!blocked.length) return rules;
  const result = { ...rules };
  for (const account of ctx.accounts) {
    if (account.dispatchMode !== 'share') continue;
    for (const b of blocked) {
      const single = b.scope === 'account';
      if (single ? (b.visibleAccountId || b.targetId) !== account.id :
        !b.managed && !ctx.pools.some(p => account.poolIds.includes(p.poolId) &&
          (b.targetId ? p.poolId === b.targetId : p.poolName === b.name))) continue;
      const exhausted = b.status === 'exhausted';
      result[account.id] = { canGrant: false,
        canSwapOut: single && exhausted && result[account.id]?.canSwapOut === true,
        reason: exhausted ? (b.limit === 0 ? '个人额度已暂停' : '个人额度已用尽') : '额度待核对' };
    }
  }
  return result;
}

export function eligibility(s = state.scope, ctx = state.context) {
  // While a poll is loading, the previous pair stays valid for its minute so
  // that controls do not flicker. Known stops still apply at once.
  const allowed = !s.budgetError && !s.eligibilityError &&
    s.eligibleUntil && !windowFreshness(s.eligibleUntil, ctx.clock).stale;
  return eligibleAccounts(ctx, allowed ? s.eligibility : {}, s.budget?.budgets);
}

function grantDraft(fields = {}) {
  const ctx = state.context;
  return validateGrantDraft({ ...ctx, tenantId: ctx.tenant.id, tenants: [ctx.tenant],
    grants: [...ctx.grants, ...state.scope.issued], eligibility: eligibility(), ...fields });
}

function swapBlock(account) {
  if (state.context.pendingSwap || state.scope.pendingSwap) return '换号审批中';
  const rule = eligibility()[account.id];
  return rule?.canSwapOut ? '' : rule?.reason || '换号资格待核对';
}

function poolExpiry(pool) {
  if (pool.expired) return { label: '已过期', cls: 'badge--danger' };
  return { label: countdownText(pool.expiresAt, clock), cls: pool.pending ? 'badge--warn' : 'badge--neutral' };
}

function deviceName(id, fallback) {
  const { devices } = state.context;
  return formatDeviceLabel(devices.find(d => d.id === id) || { id, name: fallback }, devices);
}

function drawContent(s) {
  const snap = state.context;
  const { tenant } = snap;
  const showExclusive = tenant.userKind === 'exclusive';
  const exclusive = showExclusive ? exclusiveForUser(state.snap, tenant.id, clock) : [];
  const uncertain = showExclusive && state.snap.exclusiveAccounts?.some(a =>
    a.tenantId === tenant.id && clock.inBand(Date.parse(a.endsAt)));
  const quotaHTML = renderQuotaCards(snap, showExclusive || snap.mode !== 'pool_free') +
    (uncertain ? '<div class="sync-banner" role="status">独享账号临近到期，正在核验有效期。</div>' : '');
  const shown = exclusiveWithChange(tenant, snap.devices, s.change || s.savedChoice);
  const active = snap.devices.some(d => d.status === 'active');
  const choices = new Map();
  const rules = eligibility();
  if (!showExclusive && snap.mode === 'pool_free') {
    for (const a of grantDraft({ eligibility: rules }).accountOptions) {
      if (a.disabled) {
        choices.set(a.id, a.reason);
        continue;
      }
      const devices = grantDraft({ accountId: a.id, accounts: [a], eligibility: rules }).deviceOptions;
      choices.set(a.id, a.reason || (devices.some(d => !d.disabled) ? '' :
        devices.find(d => d.status === 'active')?.reason || '请先接入设备'));
    }
  }
  s.choices = choices;
  const grantsByDev = new Map();
  for (const g of snap.grants) {
    if (g.pending) continue;
    if (!grantsByDev.has(g.deviceId)) grantsByDev.set(g.deviceId, []);
    grantsByDev.get(g.deviceId).push(g);
  }
  const accountsHTML = showExclusive ? exclusivePortal(exclusive, clock, shown.tenant, !!s.change, shown.devices) : snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">我的号池</h2>
        <span class="field__hint">${snap.activePools.length} 个有效</span>
      </div>
      ${snap.pools.length === 0
        ? `<div class="empty"><div class="empty__title">暂未开通号池</div><div class="empty__desc">请联系管理员开通账号池。</div></div>`
        : `<div class="portal-pool-grid">
            ${snap.pools.map((b) => {
              const { label, cls } = poolExpiry(b);
              const members = snap.accounts.filter(a => a.poolIds.includes(b.poolId));
              return `<div class="pool-card ${b.expired ? 'is-expired' : ''}">
                <div class="pool-card__head">
                  <span class="pool-card__name">${esc(b.poolName)}</span>
                  <span class="badge ${cls}">${esc(label)}</span>
                </div>
                <div class="pool-card__meta">
                  <span>${b.expired ? '续期后恢复可用' : `可见 ${members.length} 个 · 可选 ${members.filter(a => !choices.get(a.id)).length} 个`}</span>
                  <span class="num">${b.expiresAt ? `${b.expired ? '已于' : '至'} ${esc(fmtDateTime(b.expiresAt))}` : '长期有效'}</span>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">账号 · 可见 ${choices.size} 个</h2>
        <button type="button" class="btn btn--primary btn--sm" ${active ? 'data-p-action="grant"' : 'data-open-download'} ${active && ![...choices.values()].includes('') ? 'disabled' : ''}>${active ? '分配授权' : '接入设备'}</button>
      </div>
      ${snap.accounts.length === 0
        ? snap.activePools.length === 0
          ? `<div class="empty"><div class="empty__title">当前暂无有效账号池</div><div class="empty__desc">请联系管理员开通或续期，已登记设备不受影响。</div></div>`
          : `<div class="empty"><div class="empty__title">暂无可用账号</div></div>`
        : `<div class="portal-account-grid">
            ${snap.accounts.map((a) => {
              const mm = ['leased', 'shared'].includes(a.mode) ? { label: '已分配', cls: 'badge--brand' } : portalAccountModeMeta(a.mode);
              const hm = portalHealthMeta(accountFreshness(a, clock).healthStatus);
              const reason = choices.get(a.id);
              return `<div class="acc-tile">
                <div class="acc-tile__head">
                  <div>
                    <div class="cell-main">${esc(a.email || a.label)}</div>
                    <div class="cell-sub">${esc(fmtPlan(a.planType) || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · 已分配 ${a.activeUsers} 人` : ''}</div>
                  </div>
                  <div class="cell-badges">
                    ${a.mode !== 'idle' ? `<span class="badge ${mm.cls}">${esc(mm.label)}</span>` : ''}
                    ${hm ? `<span class="badge ${hm.cls}">${esc(hm.label)}</span>` : ''}
                  </div>
                </div>
                ${renderQuotaMini(a.quota, s.refreshing, clock, a.rateLimitResetAt)}
                ${a.quotaUpdatedAt ? `<div class="cell-sub">上次查额 ${fmtDateTime(a.quotaUpdatedAt)}</div>` : ''}
                <div class="cell-sub">${a.dispatchMode === 'lease' ? '仅此设备使用，停用后账号会空出来' : '可共享'}${reason ? ' · ' + esc(reason) : ''}</div>
                <div class="acc-tile__foot">
                  <span class="acc-tile__pool" title="所属号池有效期">${esc(a.poolName)} · ${esc(countdownText(a.availableUntil, clock))}</span>
                  <button type="button" class="btn btn--sm" data-p-assign="${esc(a.id)}" ${reason ? 'disabled' : ''}>分配</button>
                </div>
              </div>`;
            }).join('')}
          </div>`}
    </section>

` : renderMyAccount(snap);
  const grantsHTML = !showExclusive && snap.mode === 'pool_free' ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">已分配授权</h2>
      </div>
      ${snap.grants.length === 0
        ? `<div class="empty"><div class="empty__title">暂无授权</div></div>`
        : `<div class="table-wrap"><table class="portal-rows">
            <thead><tr><th>设备</th><th>账号</th><th>状态</th><th>剩余</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${snap.grants.map((g) => `<tr>
                <td>
                  <div class="cell-main cell-status">
                    <span class="dot ${g.deviceOnline ? 'dot--online' : 'dot--offline'}"></span>
                    <span>${esc(deviceName(g.deviceId, g.deviceName))}</span>
                  </div>
                </td>
                <td><div class="cell-main">${esc(g.accountEmail || g.accountLabel)}</div></td>
                <td>
                  ${g.pending ? '<span class="badge badge--warn">待核对</span>' :
                    `<span class="badge ${grantStatusMeta(g.status).cls}">${esc(grantStatusMeta(g.status).label)}</span>`}
                </td>
                <td class="num">
                  <div>${g.endsAt ? esc(countdownText(g.endsAt, clock)) : '永久'}</div>
                  ${g.followPoolExpiry ? '<div class="cell-sub">跟随号池</div>' : ''}
                </td>
                <td>
                  <div class="row-actions">
                    ${!rented(g) ? `<button type="button" class="btn btn--sm" data-p-rotate="${esc(g.id)}" ${g.canRotate && rules[g.accountId]?.canSwapOut ? '' : 'disabled'}>换号</button>` : ''}
                    <button type="button" class="btn btn--ghost-danger btn--sm" data-p-release="${esc(g.id)}">${g.status === 'returning' ? '再次通知归还' : rented(g) ? '归还' : '收回'}</button>
                  </div>
                </td>
              </tr>`).join('')}
            </tbody>
          </table></div>`}
    </section>

` : '';
  const devicesHTML = `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">设备</h2>
      </div>
      ${showExclusive ? '<div class="empty__desc exclusive-notice">每台电脑可以使用不同的账号。已上号的电脑会自动更换，离线时等联网后更换。未上号的电脑请在客户端点击「一键上号」。</div>' : ''}
      ${snap.devices.length === 0
        ? `<div class="empty">
            <div class="empty__title">暂无设备</div>
            <div class="empty__desc">在客户端使用账号密码登录。</div>
            <button type="button" class="btn btn--primary btn--sm" data-open-download>
              <svg class="icon"><use href="#i-download"></use></svg><span>下载客户端</span>
            </button>
          </div>`
        : `<div class="table-wrap"><table class="device-table">
            <thead><tr><th>设备</th><th>状态</th><th>环境</th><th>${showExclusive ? '选择的账号' : '授权'}</th><th class="actions-heading">操作</th></tr></thead>
            <tbody>
              ${shown.devices.map((d) => {
                const devGrants = grantsByDev.get(d.id) || [];
                const activeG = devGrants.find((x) => x.status !== 'standby') || null;
                const standbyCount = devGrants.filter((x) => x.status === 'standby').length;
                const ai = d.appInfo || {};
                const envStr = [ai.desktopAppName && `${ai.desktopAppName} ${ai.desktopAppVersion || ''}`.trim(), ai.codexCliVersion && `CLI ${ai.codexCliVersion}`].filter(Boolean).join(' · ');
                const dotCls = d.status === 'revoked' ? 'dot--revoked' : d.hosting ? 'dot--online' : 'dot--offline';
                return `<tr>
                  <td><div class="cell-main">${esc(formatDeviceLabel(d, snap.devices))}</div><div class="cell-sub">${esc(d.os || '?')}/${esc(d.arch || '?')}</div></td>
                  <td><span class="dot ${dotCls}"></span> ${esc(describeDeviceStatus(d).label)}${showExclusive ? exclusiveDetail(d, s) : ''}</td>
                  <td data-label="环境">${envStr ? esc(envStr) : '<span class="muted">—</span>'}</td>
                  ${showExclusive ? `<td data-label="选择的账号">${d.status === 'active' ? exclusiveSelect(d, exclusive, clock, !!s.change, snap.devices) : '<span class="muted">—</span>'}</td>` : `<td data-label="授权">${activeG ? `${esc(activeG.accountEmail || activeG.accountLabel)}${standbyCount > 0 ? ` · +${standbyCount}` : ''}` : standbyCount > 0 ? `<span class="muted">待命 ${standbyCount}</span>` : '<span class="muted">—</span>'}</td>`}
                  <td>
                    <div class="row-actions">
                      ${d.status === 'active'
                        ? `<button type="button" class="btn btn--ghost-danger btn--sm" data-p-revoke="${esc(d.id)}">吊销</button>`
                        : '<span class="muted">已失效</span>'}
                    </div>
                  </td>
                </tr>`;
              }).join('')}
            </tbody>
          </table></div>`}
    </section>

`;

  replacePanel($('#portal-content'), quotaHTML + accountsHTML + grantsHTML + devicesHTML);
  $('#portal-content').setAttribute('aria-busy', String(!!s.change));
  $('#pg-form')?.updateOptions?.();
  if (!modal.pending) $('#confirm-action')?.updateEligibility?.();
  const submit = $('#ps-ok');
  if (submit && !modal.pending) submit.disabled = submit.dataset.conflict === 'true' || !snap.accounts[0] || !!swapBlock(snap.accounts[0]);
}

function exclusiveDetail(d, s) {
  if (d.status === 'revoked') return '';
  const change = s.switches.get(d.id);
  if (change && change.id !== d.exclusiveCurrentId) s.switches.delete(d.id);
  const reason = d.exclusiveLastSwitchReason
    ? d.exclusiveLastSwitchReason + (d.exclusiveLastSwitchAt ? ' · ' + fmtDateTime(d.exclusiveLastSwitchAt) : '')
    : s.switches.has(d.id) ? '手动选择 · ' + change.at : '暂无切换记录';
  return `<div class="cell-sub">${d.exclusiveConfirmedAt ? '上次确认 ' + fmtDateTime(d.exclusiveConfirmedAt) + ' · ' : ''}最近切换原因 · ${esc(reason)}</div>`;
}

function renderQuotaCards({ tenant, devices, grants }, compact) {
  const active = devices.filter(d => d.status === 'active');
  const hosting = active.filter(d => d.hosting).length;
  const recent = active.filter(d => d.online && !d.hosting).length;
  const counts = grantCounts(grants.filter(g => !g.pending));
  const pending = grants.filter(g => g.pending).length;
  const revoked = devices.filter(d => d.status === 'revoked').length;
  const top = (label, value) => `<div class="quota-card__top"><span class="quota-card__label">${label}</span>
      <span class="quota-card__num">${value}</span></div>`;
  const rest = [counts.standby && `待命 ${counts.standby}`, counts.returning && `归还中 ${counts.returning}`, pending && `待核对 ${pending}`].filter(Boolean);
  return `<section class="quota-cards">
    <div class="quota-card">${renderDeviceCapacity(active.length, tenant.maxDevices)}
      ${revoked ? `<div class="quota-card__hint">已吊销 ${revoked} 台</div>` : ''}</div>
    <div class="quota-card">${top('托管已连接', hosting)}
      <div class="quota-card__hint"><span class="dot ${hosting ? 'dot--online' : 'dot--offline'}"></span>${recent ? `另有 ${recent} 台最近 45 秒有联系，未托管` : hosting ? '设备在线' : '暂无在线设备'}</div></div>
    ${compact ? '' : `<div class="quota-card">${top('生效授权', counts.active)}
      <div class="quota-card__hint">${rest.join(' · ') || `未结束 ${counts.total}`}</div></div>`}
  </section>`;
}

function renderMyAccount(snap) {
  const a = snap.accounts[0];
  const managed = snap.mode === 'pool_managed';
  const poolsHTML = managed && snap.pools.length > 0 ? `
    <section class="panel">
      <div class="panel__head">
        <h2 class="panel__title">我的号池</h2>
        <span class="field__hint">${snap.activePools.length} 个有效</span>
      </div>
      <div class="portal-pool-grid">
        ${snap.pools.map((b) => {
          const { label, cls } = poolExpiry(b);
          return `<div class="pool-card ${b.expired ? 'is-expired' : ''}">
            <div class="pool-card__head">
              <span class="pool-card__name">${esc(b.poolName)}</span>
              <span class="badge ${cls}">${esc(label)}</span>
            </div>
            <div class="pool-card__meta">
              <span>${b.expired ? '续期后恢复可用' : b.pending ? '待复核' : '生效中'}</span>
              <span class="num">${b.expiresAt ? `${b.expired ? '已于' : '至'} ${esc(fmtDateTime(b.expiresAt))}` : '长期有效'}</span>
            </div>
          </div>`;
        }).join('')}
      </div>
    </section>` : '';
  const reason = managed && a ? swapBlock(a) : '';
  const swapBtn = managed && a ? `<button type="button" class="btn btn--primary btn--sm" data-p-action="swap"
    ${reason ? 'disabled' : ''}>${esc(reason || '申请换号')}</button>` : '';
  if (!a) {
    const emptyTitle = managed && snap.activePools.length === 0 ? '当前暂无有效账号池' : (managed && state.scope.budget && managedStopReason(state.scope.budget, snap)) || '暂未分配账号';
    const emptyDesc = managed && snap.activePools.length === 0
      ? '<div class="empty__desc">请联系管理员开通或续期，已登记设备不受影响。</div>'
      : '';
    return `${poolsHTML}<section class="panel">
      <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
      <div class="empty"><div class="empty__title" ${managed && snap.activePools.length ? 'id="managed-empty"' : ''}>${emptyTitle}</div>${emptyDesc}</div>
    </section>`;
  }
  const hm = portalHealthMeta(accountFreshness(a, clock).healthStatus);
  const footParts = a.quotaUpdatedAt ? ['上次查额 ' + fmtDateTime(a.quotaUpdatedAt)] : [];
  if (managed && a.poolName) footParts.push(`${a.poolName} · ${countdownText(a.availableUntil, clock)}`);
  if (a.healthStatus === 'rate_limited' && a.rateLimitResetAt) footParts.push(`限流恢复：${countdownText(a.rateLimitResetAt, clock)}`);
  return `${poolsHTML}<section class="panel">
    <div class="panel__head"><h2 class="panel__title">我的账号</h2>${swapBtn}</div>
    <div class="account-hero">
      <div class="account-hero__id">
        <span class="account-hero__avatar" aria-hidden="true">${esc(([...(a.email || a.label || '').trim()][0] || '?').toUpperCase())}</span>
        <div class="account-hero__text">
          <div class="account-hero__name">${esc(a.email || a.label)}</div>
          <div class="cell-sub">${esc(fmtPlan(a.planType) || 'ChatGPT')}${a.showActiveUsers && a.dispatchMode === 'share' ? ` · 已分配 ${a.activeUsers} 人` : ''}</div>
          ${hm ? `<div class="cell-badges account-hero__badges"><span class="badge ${hm.cls}">${esc(hm.label)}</span></div>` : ''}
        </div>
      </div>
      <div class="account-hero__quota">
        <div class="account-hero__label">账号窗口已用</div>
        ${renderQuotaMini(a.quota, state.scope.refreshing, clock, a.rateLimitResetAt)}
      </div>
    </div>
    ${footParts.length ? `<div class="account-hero__foot">${esc(footParts.join(' · '))}</div>` : ''}
  </section>`;
}

async function loadHistory(s, offset) {
  const section = $('#portal-history');
  const token = s.history.next(offset);
  section.hidden = false;
  section.setAttribute('aria-busy', 'true');
  const limit = 20;
  const page = (n, label) => `<button type="button" class="btn btn--sm" data-offset="${n}">${label}</button>`;
  try {
    const { items, total } = await api.listSwapRequests({ tenantId: s.tenantId, offset, limit }, { signal: token.signal });
    if (!s.history.isCurrent(token)) return;
    const rows = (items || []).filter(r => r.tenantId === s.tenantId);
    s.offset = offset;
    if (!offset) s.pendingSwap = rows.some(r => r.status === 'pending');
    replacePanel(section, `<div class="panel__head"><h2 class="panel__title">换号记录 · 共 ${fmtExactInt(total)} 条</h2>
      <span>待处理优先，其余按时间倒序 · 第 ${1 + offset / limit} 页</span>
      ${offset ? page(offset - limit, '上一页') : ''}${offset + limit < total ? page(offset + limit, '下一页') : ''}</div>
      <div class="table-wrap"><table class="portal-rows">
      <thead><tr><th>申请时间</th><th>原账号 → 新账号</th><th>申请原因</th><th>状态</th><th>管理员处理意见</th></tr></thead>
      <tbody>${rows.map(r => {
        const status = swapStatusMeta(r.status);
        return `<tr class="${r.status === 'pending' ? 'pending-swap' : ''}">
          <td>${fmtDateTime(r.createdAt)}</td>
          <td>${esc(r.oldAccountLabel || '—')} → ${esc(r.newAccountLabel || '—')}</td>
          <td>${esc(r.reason || '未填写')}</td><td><span class="badge ${status.cls}">${esc(status.label)}</span></td>
          <td>${esc(r.resolutionNote || (r.status === 'pending' ? '待处理' : '未填写'))}
            <div class="cell-sub">${r.resolvedAt ? fmtDateTime(r.resolvedAt) : ''}</div></td></tr>`;
      }).join('')}</tbody></table></div>`);
    drawContent(s);
  } catch (err) {
    if (s.history.isCurrent(token)) {
      panels.delete(section);
      section.innerHTML = `<div class="panel__head">换号记录读取失败 ${page(offset, '重试')}</div>`;
    }
  } finally {
    if (s.history.isCurrent(token)) section.setAttribute('aria-busy', 'false');
  }
}

function openModal(title, bodyHTML, footHTML = '', trigger = document.activeElement, options = {}) {
  if (modal.pending) return;
  const key = focusKey($('#portal-content'));
  $('#portal-modal').classList.toggle('modal--compact', !!options.compact);
  return modal.open({ title, bodyHTML, footHTML, trigger: () =>
    trigger?.isConnected ? trigger : key ? $(key, $('#portal-content')) : null, ...options });
}

function formFoot(form, id) {
  return `<button class="btn" type="button" data-modal-cancel>取消</button>
    <button class="btn btn--primary" type="submit" form="${form}" id="${id}">确认</button>`;
}

function openSwapModal(trigger) {
  const s = state.scope, account = state.context.accounts[0];
  if (!account || swapBlock(account)) return;
  openModal('申请换号', `<form id="ps-form" class="form-stack">
    <p>${esc(state.context.tenant.name)} · ${esc(account.email || account.label)}</p>
    <label for="ps-reason">申请原因（可选）</label><input id="ps-reason" autofocus class="input" maxlength="200">
    <p id="ps-existing" role="status"></p></form>`, formFoot('ps-form', 'ps-ok'), trigger);
  $('#ps-form').onsubmit = async e => {
    e.preventDefault();
    if (modal.pending || s !== state.scope || $('#ps-ok').disabled) return;
    if (state.context.accounts[0]?.id !== account.id || swapBlock(account)) {
      modal.announce('账号或换号资格已变更，请核对后重新申请。');
      return;
    }
    const outcome = await modal.runPending(async (reason, task) => {
      const result = await api.requestSwap(reason, s.tenantId, { signal: task.signal });
      if (result.duplicate) throw Object.assign(new Error('已有待处理申请，新理由未写入，可复制当前草稿。'), { status: 409 });
      return result;
    }, { payload: $('#ps-reason').value.trim(), message: '正在检测并提交换号申请…' });
    if (s !== state.scope || !outcome) return;
    if (outcome.error?.status === 409) {
      const token = modal.taskToken;
      $('#ps-ok').disabled = true;
      $('#ps-ok').dataset.conflict = 'true';
      loadHistory(s, 0);
      try {
        const result = await api.listSwapRequests({ tenantId: s.tenantId, status: 'pending', limit: 1 }, { signal: token.signal });
        modal.update(token, () => {
          const pending = result.items?.find(r => r.tenantId === s.tenantId && r.status === 'pending');
          $('#ps-existing').textContent = pending ? `待处理申请 · ${fmtDateTime(pending.createdAt)} · ${pending.reason || '未填写原因'}。新理由未写入。` : '请保留草稿，关闭后核对换号记录。';
        });
      } catch { modal.announce('无法读取现有申请，请保留草稿并刷新核对。', token); }
    } else if (outcome.ok) {
      toast(outcome.result.message || (outcome.result.autoSwapped ? '已自动换号' : '已提交换号申请'), 'success');
      loadHistory(s, 0);
      poller.refresh(true);
    }
  };
}

function openGrantModal(trigger, preselect = '') {
  const s = state.scope;
  openModal('分配授权', `<form id="pg-form" class="form-stack" novalidate>
    <label for="pg-acc">账号 · ${esc(state.context.tenant.name)}</label>
    <select id="pg-acc" autofocus class="select"></select>
    <label for="pg-dev">设备</label><select id="pg-dev" class="select"></select>
    <div id="pg-hint" class="field__hint"></div>
    ${renderGrantTerm({ followPoolExpiry: true })}
    <input id="pg-min" class="input num" type="number" step="1" min="1" max="43200" value="1440"
      aria-label="自定义时长（分钟）" aria-describedby="pg-err" required hidden disabled>
    <div id="pg-until" class="field__hint"></div>
    <div id="pg-err" role="alert" class="form-error"></div></form>`, formFoot('pg-form', 'pg-submit'), trigger);
  const form = $('#pg-form'), acc = $('#pg-acc'), dev = $('#pg-dev'), minutes = $('#pg-min');
  const follow = $('input[value="follow"]', form);
  const read = () => grantDraft({ accountId: acc.value, deviceId: dev.value,
    minutes: minutes.value, followPoolExpiry: follow.checked,
    covered: state.context.accounts.some(a => a.id === acc.value && a.poolIds.length) });
  function options(select, list, label, id, initial) {
    const html = '<option value="">请选择</option>' + list.map(item =>
      `<option value="${esc(item.id)}" ${item.disabled ? 'disabled' : ''}>${esc(label(item))}${item.reason ? ' · ' + esc(item.reason) : ''}</option>`).join('');
    if (select.dataset.options !== html) {
      select.innerHTML = html;
      select.dataset.options = html;
    }
    select.value = id || (initial && list.find(item => !item.disabled)?.id) || '';
  }
  function update(initial = false) {
    if (modal.pending || s !== state.scope || !form.isConnected) return;
    const accountOptions = read().accountOptions.map(a => {
      const reason = a.reason || s.choices.get(a.id);
      return { ...a, reason, disabled: !!reason };
    });
    options(acc, accountOptions, a => a.email || a.label, initial ? preselect : acc.value, initial);
    const account = state.context.accounts.find(a => a.id === acc.value);
    options(dev, read().deviceOptions, d => formatDeviceLabel(d, state.context.devices) + ' · ' +
      describeDeviceStatus(d).connection, dev.value, initial);
    follow.disabled = !account?.poolIds.length;
    minutes.hidden = minutes.disabled = follow.checked;
    const draft = read();
    $('#pg-hint').textContent = draft.hint;
    $('#pg-until').textContent = (follow.checked ? '跟随号池 · ' : '1 至 43200 分钟，最长不超过号池期限 · ') +
      (!account ? '请选择账号' : account.availableUntil ? fmtDateTime(account.availableUntil) + ' 到期' : '号池长期有效');
    $('#pg-err').textContent = Object.values(draft.errors).join(' · ');
    minutes.setAttribute('aria-invalid', String(!!draft.errors.minutes));
    $('#pg-submit').disabled = !draft.ok;
    return draft;
  }
  form.updateOptions = () => update();
  form.onchange = form.oninput = () => update();
  update(true);
  form.onsubmit = async e => {
    e.preventDefault();
    const draft = update();
    if (!draft?.ok) {
      if (draft?.errors.minutes) minutes.focus();
      return;
    }
    const account = state.context.accounts.find(a => a.id === acc.value);
    const label = `${account.email || account.label} · ${deviceName(dev.value)}`;
    const outcome = await submitGrant(modal, draft);
    if (!outcome || s !== state.scope) return;
    if (outcome.ok) {
      s.issued.push({ ...draft.payload, status: outcome.result.status || 'active' });
      drawContent(s);
      const result = interpretDeliveryOutcome(outcome.result);
      toast(`${label} · ${result.message} ${outcome.result.endsAt ? fmtDateTime(outcome.result.endsAt) + ' 到期' : '长期有效'}`,
        result.needsReview ? 'info' : 'success');
    }
    if (!outcome.uncertain) poller.refresh(true);
  };
}

function actionDetails(kind, id) {
  const ctx = state.context;
  const revoke = kind === 'revoke';
  const target = (revoke ? ctx.devices : ctx.grants).find(item => item.id === id);
  if (!target || (revoke && target.status !== 'active')) return null;
  const detail = buildActionConfirm(kind, target, ctx);
  if (kind === 'rotate' && (!portalGrant(target, clock).canRotate || !eligibility()[target.accountId]?.canSwapOut)) return null;
  return detail;
}

function confirmAction(kind, id, trigger) {
  const s = state.scope;
  const detail = actionDetails(kind, id);
  if (!detail) return;
  const { title, summary, cloud, local, warning, expectedStatus } = detail;
  openModal(title, `<p><strong>${esc(summary)}</strong></p><p>${esc(cloud)}</p>
    ${local ? `<p>${esc(local)}</p>` : ''}${warning ? `<p class="form-error">${esc(warning)}</p>` : ''}`,
    `<button type="button" autofocus class="btn" data-modal-cancel>取消</button>
     <button type="button" class="btn btn--danger" id="confirm-action">确认${esc(title)}</button>`, trigger);
  const confirm = $('#confirm-action');
  if (kind === 'rotate') confirm.updateEligibility = () => {
    const latest = state.context.grants.find(g => g.id === id);
    if (!latest || latest.pending || latest.status !== expectedStatus) {
      confirm.disabled = true;
      confirm.updateEligibility = null;
      $('#pm-body').textContent = '授权状态待核对，请关闭后刷新确认。';
      return;
    }
    confirm.disabled = !actionDetails(kind, id);
  };
  confirm.onclick = async () => {
    if (confirm.disabled || modal.pending || s !== state.scope) return;
    if (JSON.stringify(actionDetails(kind, id)) !== JSON.stringify(detail)) {
      modal.announce('操作对象或状态已变更，请关闭并重新确认。');
      return;
    }
    const outcome = await modal.runPending((payload, { signal }) => {
      if (kind === 'revoke') return api.revokeDevice(payload.id, '门户吊销', { signal });
      if (kind === 'rotate') return api.rotateGrant(payload.id, '', { expectedStatus: payload.expectedStatus, signal });
      return api.releaseGrant(payload.id, { expectedStatus: payload.expectedStatus, signal });
    }, { payload: { id, expectedStatus } });
    if (!outcome || state.scope !== s) return;
    if (kind === 'rotate' && outcome.error?.status === 409 && outcome.error.code === 'grant_status_changed') {
      const token = modal.taskToken;
      confirm.updateEligibility = null;
      confirm.disabled = true;
      const fresh = await poller.refresh(true);
      if (fresh.adopted) await s.budgetBatch;
      if (!modal.isCurrent(token) || state.scope !== s) return;
      if (fresh.adopted && actionDetails(kind, id)) {
        confirmAction(kind, id, trigger);
        modal.announce('授权状态已变化，请重新确认。');
      } else modal.announce('授权状态已变化，请关闭后刷新核对。');
      return;
    }
    if (outcome.ok) {
      if (kind === 'revoke') toast('云端已吊销，本机清理尚未确认。请核对客户端，设备遗失请联系管理员。');
      else if (kind === 'rotate') toast(outcome.result.status === 'standby'
        ? '已替换待命授权，切换后才能使用。' : '已换号，请在设备上核对登录状态。');
      else {
        const delivery = interpretDeliveryOutcome(outcome.result, 'release');
        toast(delivery.message, delivery.needsReview ? 'info' : 'success');
      }
    }
    if (!outcome.uncertain) poller.refresh(true);
  };
}

function onAction(e) {
  const button = e.target.closest('button');
  if (!button || button.disabled || !state.scope || modal.pending) return;
  const d = button.dataset;
  if (d.pAction === 'grant' || d.pAssign) openGrantModal(button, d.pAssign);
  if (d.pAction === 'swap') openSwapModal(button);
  if (d.pRelease) confirmAction('release', d.pRelease, button);
  if (d.pRotate) confirmAction('rotate', d.pRotate, button);
  if (d.pRevoke) confirmAction('revoke', d.pRevoke, button);
}

async function saveExclusive(control) {
  const s = state.scope;
  if (state.context.tenant.userKind !== 'exclusive' || s.change || modal.pending) return;
  const tenantId = state.snap.role === 'platform' ? s.tenantId : undefined;
  const deviceId = control.dataset.exclusiveDevice;
  const change = deviceId ? { deviceId, cardId: control.value } : { enabled: control.checked };
  const key = focusKey($('#portal-content'));
  const label = deviceId ? deviceName(deviceId) : '自动切换设置';
  openModal('保存独享设置', `<p>${esc(label)} · 保存期间其他选择暂时锁定。</p>`,
    '<button type="button" class="btn" data-modal-cancel>关闭</button>', control, {
      trigger: () => key && s === state.scope ? $(key) : $('#btn-portal-refresh'),
    });
  s.change = change;
  drawContent(s);
  const outcome = await modal.runPending(async (payload, { signal }) => {
    try {
      if (deviceId) await api.setExclusiveCurrent(payload.cardId, deviceId, tenantId, { signal });
      else await api.setExclusiveAutoSwitch(payload.enabled, tenantId, { signal });
      if (s !== state.scope) return;
      if (deviceId) s.switches.set(deviceId, { id: payload.cardId, at: timeText(clock.now()) });
      const result = await poller.refresh(true);
      if (!result.adopted) s.savedChoice = change;
      return result;
    } finally {
      if (s === state.scope) {
        s.change = null;
        drawContent(s);
      }
    }
  }, { payload: change, message: '正在保存…' });
  if (!outcome || s !== state.scope) return;
  if (outcome.ok) toast(outcome.result?.adopted ? '设置已保存，请按设备确认同步状态。' : '已保存，快照待刷新核对。');
  else if (!outcome.uncertain) modal.announce('保存失败，已恢复原选择。' + outcome.error.message);
}

export function downloadHTML(rel, hint, origin) {
  const targets = resolveDownloadTargets(rel, hint);
  const mac = t => t.platform === 'macos';
  const name = t => mac(t) ? 'macOS' : t.arch === 'arm64' ? 'Windows ARM64' : 'Windows x64';
  const site = `<div class="dl-site">登录站点 <code tabindex="0" id="dl-origin">${esc(origin)}</code>
      <button type="button" class="btn btn--quiet btn--sm" data-copy-id="dl-origin" aria-label="复制站点地址">复制</button></div>`;
  if (!targets.length) {
    return `<div class="dl"><div class="empty dl-empty">
      <span class="dl-empty__icon" aria-hidden="true"><svg class="icon"><use href="#i-laptop"></use></svg></span>
      <div class="empty__title">暂无可验证的安装包，请联系管理员</div></div>${site}</div>`;
  }
  const published = rel.publishedAt ? ` · ${esc(fmtDate(rel.publishedAt))} 发布` : '';
  const cards = targets.map((target, i) => {
    const ext = target.filename.split('.').pop().toLowerCase();
    return `<section class="dl-target" data-dl-target="${i}" aria-label="${name(target)}" ${i ? 'hidden' : ''}>
      <div class="dl-hero">
        <span class="brand-mark brand-mark--lg" aria-hidden="true"><svg class="brand-mark__glyph"><use href="#i-brand"></use></svg></span>
        <div class="dl-hero__text">
          <div class="dl-hero__title">Oliver ACCTS for ${name(target)}</div>
          <div class="dl-hero__badges"><span class="badge badge--brand num">v${esc(target.version)}</span>
            <span class="badge badge--neutral">${mac(target) ? 'Apple Silicon / Intel 通用版' : target.arch === 'arm64' ? 'ARM64' : 'Intel / AMD'}</span></div>
          <div class="dl-hero__meta num">${fmtBytes(target.size)}${published}</div>
        </div>
      </div>
      <a class="btn btn--primary btn--lg btn--block" href="${esc(target.href)}" download>
        <svg class="icon" aria-hidden="true"><use href="#i-download"></use></svg><span>下载 ${name(target)} (.${esc(ext)})</span></a>
      ${rel.notes ? `<div class="dl-section"><div class="dl-label">更新说明</div><p class="dl-notes">${esc(rel.notes)}</p></div>` : ''}
      <ol class="dl-steps">
        <li>${mac(target) ? '打开安装包，将应用拖入「应用程序」' : ext === 'zip' ? '解压下载的文件，运行 OliverACCTS.exe' : '双击下载的文件，按提示安装'}</li>
        <li>打开后使用当前账号密码登录</li>
      </ol>
      <p class="field__hint">${esc(target.updateHint)}</p>
      <div class="dl-sha"><span class="dl-label">SHA-256</span>
        <code tabindex="0" id="digest-${i}" class="dl-sha__value mono" title="${target.sha256}">${target.sha256}</code>
        <button type="button" class="btn btn--sm" data-copy-id="digest-${i}" aria-label="复制 ${name(target)} SHA-256">复制</button>
      </div></section>`;
  });
  return `<div class="dl">
    ${targets.length > 1 ? `<div class="segmented dl-options" role="group" aria-label="选择系统与架构">${targets.map((t, i) =>
      `<button type="button" class="segmented__item${i ? '' : ' is-active'}" data-dl-index="${i}" aria-pressed="${!i}">${name(t)}</button>`).join('')}</div>` : ''}
    ${cards.join('')}
    ${site}
  </div>`;
}

async function openDownloadModal(trigger) {
  const task = openModal('客户端下载', '<div class="dl-loading muted">正在获取版本信息…</div>', '', trigger, { compact: true });
  if (!task) return;
  const ua = navigator.userAgentData;
  const hint = { platform: ua?.platform || navigator.platform, userAgent: navigator.userAgent };
  let rel;
  try {
    [rel] = await Promise.all([
      api.latestRelease({ signal: task.signal }),
      ua?.getHighEntropyValues?.(['architecture', 'bitness']).then(info => Object.assign(hint, info)).catch(() => {}),
    ]);
  } catch (err) {
    if (err.status !== 404) modal.announce(err.message, task);
  }
  modal.update(task, () => {
    const body = $('#pm-body');
    body.innerHTML = downloadHTML(rel, hint, window.location.origin);
    const options = [...body.querySelectorAll('[data-dl-index]')];
    for (const option of options) {
      option.onclick = () => {
        for (const el of options) {
          el.classList.toggle('is-active', el === option);
          el.setAttribute('aria-pressed', String(el === option));
        }
        for (const el of body.querySelectorAll('[data-dl-target]')) el.hidden = el.dataset.dlTarget !== option.dataset.dlIndex;
      };
    }
    for (const button of body.querySelectorAll('[data-copy-id]')) {
      button.onclick = async () => {
        const copy = modal.nextTask();
        if (!copy) return;
        const el = $('#' + button.dataset.copyId, body);
        const ok = await copyText(el.textContent).catch(() => false);
        modal.update(copy, () => {
          modal.announce(ok ? '已复制' : '复制失败，请手动复制所选内容。', copy);
          if (!ok) {
            el.focus();
            window.getSelection()?.selectAllChildren(el);
          }
        });
      };
    }
  });
}

function usageClick(e) {
  const s = state.scope;
  const btn = e.target.closest('button');
  if (!btn || !s) return;
  const { puRange, puBy, retry } = btn.dataset;
  if (retry === 'devices') return loadDevices(s);
  if (!puRange && !puBy && retry !== 'report') return;
  const days = Number(puRange) || s.days, by = puBy || s.by;
  if (days === s.days && by === s.by && (s.loadingReport || s.data)) return;
  s.days = days;
  s.by = by;
  loadUsage(s);
}

function retryHTML(resource, err) {
  return `<div class="form-error" role="alert">${esc(err.message)}
    <button type="button" class="btn btn--sm" data-retry="${resource}">重试</button></div>`;
}

function loadUsage(s) {
  for (const btn of document.querySelectorAll('[data-pu-range], [data-pu-by]')) {
    const active = Number(btn.dataset.puRange) === s.days || btn.dataset.puBy === s.by;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-pressed', String(active));
  }
  s.day = beijingDay(clock.now());
  s.visible = visibleAccounts();
  s.data = null;
  s.loadingReport = true;
  const trend = $('#pu-trend');
  const open = $('details', trend)?.open;
  $('#pu-sub').textContent = `近 ${s.days} 个自然日 · 北京时间 · 正在读取…`;
  for (const el of [$('#pu-summary'), trend, $('#pu-breakdown')]) el.replaceChildren();
  s.report.load(s, s.days, s.by, clock.now(), (data, buckets) => {
    s.reportAt = clock.now();
    s.loadingReport = false;
    if (data.available === false) {
      s.data = null;
      $('#pu-sub').textContent = `近 ${s.days} 天 · 统计暂不可用`;
      $('#pu-summary').innerHTML = usageSummaryHTML(data);
      trend.replaceChildren();
      $('#pu-breakdown').replaceChildren();
      return;
    }
    s.data = data;
    $('#pu-sub').textContent = `${buckets[0]} 至 ${buckets.at(-1)} · 北京时间 · 更新于 ${timeText(s.reportAt)}（本地）`;
    $('#pu-summary').innerHTML = usageSummaryHTML(data);
    const daily = data.daily.length ? data.daily : [{ bucket: buckets[0] }];
    trend.innerHTML = renderUsageTrendChart(daily, { buckets, granularity: 'day', showEstimated: true });
    if (open && $('details', trend)) $('details', trend).open = true;
    drawBreakdown(s);
  }, err => {
    s.loadingReport = false;
    s.data = null;
    $('#pu-sub').textContent = `近 ${s.days} 天 · 报表读取失败`;
    $('#pu-summary').innerHTML = retryHTML('report', err);
    trend.replaceChildren();
    $('#pu-breakdown').replaceChildren();
  });
}

export function usageSummaryHTML({ summary, enabled, available }) {
  // Zeros would read as a real measurement.
  if (available === false) return retryHTML('report', new Error('用量统计暂不可用，已记录的数据不受影响，请稍后重试。'));
  const f = usageTotals(summary.formal);
  const e = usageTotals(summary.estimated);
  const cell = (label, value, hint) => `<div class="quota-card">
    <div class="quota-card__top"><span class="quota-card__label">${label}</span>
      <span class="quota-card__num">${fmtExactInt(value)}</span></div>
    <span class="quota-card__hint">${hint}</span></div>`;
  return `<section class="quota-cards usage-portal__cards">
      ${cell('正式总 Token', f.observedTotal, '输入 + 输出')}
      ${cell('输入', f.input, `非缓存 ${fmtExactInt(f.nonCachedInput)} · 缓存读取 ${fmtExactInt(f.cachedInput)} · 缓存写入 ${fmtExactInt(f.cacheWriteInput)}`)}
      ${cell('输出', f.output, `含推理 ${fmtExactInt(f.reasoningOutput)}`)}
      ${cell('请求次数', f.eventCount, enabled === false ? '平台已暂停统计' : '已验证归属的请求')}
    </section><p class="field__hint">旧版估算另列 · ${fmtExactInt(e.observedTotal)} Token · ${fmtExactInt(e.eventCount)} 次请求，不计入正式总数。</p>`;
}

function drawBreakdown(s) {
  const root = $('#pu-breakdown');
  const dim = { device: '设备', account: '账号', model: '模型' }[s.by];
  const rows = s.data.breakdown;
  const total = usageTotals(s.data.summary.formal).observedTotal;
  const html = rows.length ? `<div class="table-scroll" tabindex="0" role="region" aria-label="按${dim}分布，可横向滚动">
    <table><thead><tr><th>${dim}</th><th>正式总量 / 占比</th><th>输入 / 非缓存 / 缓存读 / 缓存写</th>
    <th>输出 / 其中推理</th><th>请求次数</th><th>另列估算</th></tr></thead><tbody>
    ${rows.map(row => {
      const f = usageTotals(row.formal);
      const name = s.by === 'device' ? deviceName(row.key, row.label) : row.label || '—';
      return `<tr><th scope="row">${esc(name)}${row.subLabel && !row.deleted ? '<div class="cell-sub">' + esc(row.subLabel) + '</div>' : ''}</th>
        <td>${fmtExactInt(f.observedTotal)} · ${esc(fmtRatio(f.observedTotal, total))}</td>
        <td>${[f.input, f.nonCachedInput, f.cachedInput, f.cacheWriteInput].map(fmtExactInt).join(' / ')}</td>
        <td>${fmtExactInt(f.output)} / ${fmtExactInt(f.reasoningOutput)}</td>
        <td>${fmtExactInt(f.eventCount)}</td><td>${fmtExactInt(usageTotals(row.estimated).observedTotal)}</td></tr>`;
    }).join('')}</tbody></table></div>` : '<div class="empty">所选范围内暂无记录</div>';
  if (s.breakdownHTML === html && root.firstChild) return;
  s.breakdownHTML = html;
  const old = $('.table-scroll', root);
  const scroll = old?.scrollLeft || 0;
  const focused = old === document.activeElement;
  root.innerHTML = html;
  const table = $('.table-scroll', root);
  if (table) {
    table.scrollLeft = scroll;
    if (focused) table.focus({ preventScroll: true });
  }
}

async function loadDevices(s) {
  const token = s.devices.next(s.key);
  const root = $('#pu-devices');
  root.setAttribute('aria-busy', 'true');
  if (!s.collection) root.textContent = '正在读取采集状态…';
  try {
    const result = await api.usageDevices({ tenantId: s.tenantId }, { signal: token.signal });
    if (!s.devices.isCurrent(token)) return;
    s.collection = new Map(result.devices.filter(d => d.tenantId === s.tenantId).map(d => [d.deviceId, d]));
    drawDevices(s);
  } catch (err) {
    if (!s.devices.isCurrent(token)) return;
    s.collection = null;
    root.innerHTML = retryHTML('devices', err);
  } finally {
    if (s.devices.isCurrent(token)) root.setAttribute('aria-busy', 'false');
  }
}

export function deviceChip(device, devices, row) {
  const revoked = device.status === 'revoked' || row?.collectionState === 'revoked';
  const meta = usageStateMeta(revoked ? '已吊销' : row?.collectionState || (row?.lastSyncAt ? '已同步，未报状态' : '暂无记录'));
  const reported = row?.statusReportedAt;
  const number = value => value == null ? '—' : fmtExactInt(value);
  return `<article class="usage-device-chip">
    <div class="usage-device-chip__head"><span class="cell-main">${esc(formatDeviceLabel(device, devices))}</span>
      <span class="badge ${meta.cls}">${esc(meta.label)}</span></div>
    ${row ? `<div class="cell-sub">最后同步 ${fmtDateTime(row.lastSyncAt)} · 状态上报 ${reported ? fmtDateTime(reported) : '时间未知'}</div>
      <details data-device="${esc(device.id)}"><summary>上次报告覆盖的 24 小时 · ${reported ? fmtDurationCompact(row.coveredSeconds24h) : '未知'}</summary>
      <p>采集器 ${esc(row.collectorVersion || '—')} · 未托管 ${number(row.gapNotManagedMin)} 分钟 · 客户端离线 ${number(row.gapAgentDownMin)} 分钟</p>
      <p>超长行 ${number(row.oversizeLines)} · 未知格式 ${number(row.unknownFormat)} · 队列丢弃 ${number(row.droppedOutbox)}（诊断计数，不能直接换算为请求数）</p></details>` : ''}
    </article>`;
}

function drawDevices(s) {
  const root = $('#pu-devices');
  const devices = state.context.devices;
  const html = devices.length ? `<div class="usage-device-list">${devices.map(d =>
    deviceChip(d, devices, s.collection.get(d.id))).join('')}</div>` : '<p class="field__hint">暂无登记设备</p>';
  if (s.devicesHTML === html && root.firstElementChild?.classList.contains('usage-device-list')) return;
  s.devicesHTML = html;
  const open = new Set([...root.querySelectorAll('details[open]')].map(el => el.dataset.device));
  const focus = document.activeElement.closest?.('details[data-device]')?.dataset.device;
  root.innerHTML = html;
  for (const el of root.querySelectorAll('details')) {
    el.open = open.has(el.dataset.device);
    if (el.dataset.device === focus) $('summary', el).focus({ preventScroll: true });
  }
}

if (typeof document !== 'undefined') startPortal();
