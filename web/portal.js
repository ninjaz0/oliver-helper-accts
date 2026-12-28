import { useKey, supportsKeys, cancelled } from './passkeys.js';
import {
  api, consumeSessionChangeNotice, createLatestRequest, createServerClock,
  createStatePoller, setUnauthorizedHandler, watchSessionChanges,
} from './api.js';
import { createAnnouncements } from './announcements.js';
import { couponNews, untold } from './coupons.js';
import { giftCode, giftFrom, giftWhat } from './gifts.js';
import { ended, guestPage, joinCard, teamFrom, teamLink, tickTeams } from './teams.js';
import { inviteNews } from './invites.js';
import { needsStep, passwordProblem, showSteps, signIn } from './session.js';
import { levelTable, levelUp, moon, newsOf } from './levels.js';
import { createShop, inviteFrom, yuan } from './shop.js';
import { createModalController } from './modal.js';
import { resolveDownloadTargets } from './download.js';
import { describeDeviceStatus, formatDeviceLabel } from './devices.js';
import { buildActionConfirm, interpretDeliveryOutcome, rented, renderGrantTerm, validateGrantDraft } from './grants.js';
import { accountFreshness, countdownText, snapshotFreshness, windowFreshness } from './freshness.js';
import { exclusiveForUser, exclusiveWithChange } from './exclusive.js';
import { accountAbout, chosenDevice, computers, exclusiveHome, hero, poolAccounts, poolsCard, pauseAnswer, pausedCard, poolWindows, remains, tabs, weekHTML } from './home.js';
import { menuTrigger, startMenus } from './menu.js';
import { createWarningHistory, currentBudget, managedStopReason, renderPortalBudgets } from './budgets.js';
import {
  copyFrom, esc, fmtDateTime, grantStatusMeta,
  createToaster, reveal, setBusy, portalHealthMeta, swapStatusMeta, fmtBytes, fmtDate, fmtTime, ticked,
  USAGE_TZ, usageRange, usageTotals, fmtExactInt, fmtRatio,
  renderUsageTrendChart, toEpochMs,
} from './format.js';
import { enter, morph, refresh, startMotion, still } from './motion.js';

const $ = (sel, root = document) => root.querySelector(sel);
const state = { epoch: 0, snap: null, selectedTenantId: '', context: null, scope: null };
const seenBudgetWarnings = createWarningHistory();
let clock = createServerClock();
let modal, toast, tenantSelect, poller, shop, banners, view = 'service';
let bannersSince = -Infinity;

function invalidateBanners() {
  // A request sent before disconnecting or hiding the page can still finish.
  bannersSince = performance.now();
  banners.clearBanners();
}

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

/** What a refresh could not read, or nothing. The page itself shows what it did read. */
export function batchResult({ checked = 0, failed = 0, ok }) {
  if (!failed && ok !== false) return '';
  return `${checked ? '部分' : ''}额度暂时没有更新，显示的是上次的读数`;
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
  startMotion();
  startMenus();

  window.addEventListener?.('offline', invalidateBanners);
  window.addEventListener?.('pagehide', invalidateBanners);
  toast = createToaster($('#toast-region'));
  tenantSelect = $('#portal-tenant-select');
  modal = createModalController({
    dialog: $('#portal-modal'), title: $('#pm-title'), body: $('#pm-body'),
    foot: $('#pm-foot'), close: $('#pm-close'),
  }, { fallbackFocus: () => $('#btn-portal-refresh') });
  banners = createAnnouncements({ root: $('#portal-banners'), menu: $('#menu-announcements'), fallbackFocus: $('#btn-account'), openModal, modal, toast,
    refresh: () => poller?.refresh(true), epoch: () => state.epoch });
  shop = createShop({ root: $('#portal-shop'), open: openModal, modal, toast, now: () => clock.now(), go: setPage, refresh: () => { poller?.refresh(true); loadMarket(); }, onMoney: showBalance, moneyMark: () => balanceVersion, onInvite: () => { invited = null; } });
  $('#site-level').onclick = showLevels;
  $('#level-up').onclick = (e) => {
    if (e.target.closest('[data-levels]')) showLevels();
    else if (e.target.closest('[data-level-close]')) { reached = null; drawReached(); }
    else if (e.target.closest('[data-coupon-use]')) setPage('shop'); // which tells the server
    else if (e.target.closest('[data-coupon-close]')) {
      api.couponsSeen(untold(coupons).map(c => c.id)).catch(() => {});
      for (const c of coupons) delete c.tell;
      drawReached();
    } else if (invited && e.target.closest('[data-invite-go], [data-invite-close]')) {
      const { kind, steps } = invited, go = !!e.target.closest('[data-invite-go]');
      // The page says itself that a step was reached, and then tells the server.
      if (!go || kind === 'near') { api.inviteSeen(kind, steps).catch(() => {}); invited = null; }
      if (go) setPage('invite'); else drawReached();
    }
  };
  $('#site-topup').onclick = () => setPage('wallet', { topup: true });
  takeInvite();
  takeGift();
  takeTeam();
  $('#guest-body').onclick = guestClick;
  window.addEventListener?.('hashchange', () => {
    if (takeInvite() && !$('#portal-login').hidden) useInvite();
    if (takeTeam()) { if (!$('#portal-login').hidden || !$('#portal-guest').hidden) useTeam(); else if (state.snap) openTeam(); }
    if (takeGift()) { if (!$('#portal-login').hidden) useGift(); else if (state.snap) openGift(); }
  });
  $('#reg-invite').addEventListener('input', () => { state.giftSeen = ''; aboutCode(); });
  $('#reg-invite').addEventListener('paste', () => setTimeout(lookGift));
  window.addEventListener?.('focus', () => shop.back());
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
  $('#btn-reg-toggle').onclick = () => reveal($('#btn-reg-toggle'), $('#reg-pass'), $('#reg-pass').type === 'password');
  $('#portal-login-form').onsubmit = login;
  $('#portal-login-form').oninput = e => {
    if (['portal-key', 'portal-user'].includes(e.target.id)) clearAdminPrompt();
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
    const page = e.target.closest('button[data-view]')?.dataset.view;
    if (page) setPage(page);
  });
  window.addEventListener?.('online', () => poller?.wake());
  document.addEventListener('visibilitychange', () => {
    maskPassword();
    // Keep the current layout on a tab switch. Check the server clock
    // immediately in case background timers were suspended.
    if (!document.hidden) banners.recheck();
    if (!document.hidden) { shop.back(); if (state.snap) loadMarket(); }
    if (!document.hidden && state.snap) {
      render();
      state.reportDue = true; // once the server answers again
    }
    if (!document.hidden) poller?.wake();
  });
  boot();
}

// The shop and the account pages belong to customers. An administrator who
// looks at a customer sees only their services.
const steps = ['service', 'shop', 'wallet', 'invite'];
function setPage(page, purchase) {
  // Orders and money are one page now. What comes after a purchase asks for orders.
  const name = page === 'orders' ? 'wallet' : page, place = p => steps.includes(p) ? steps.indexOf(p) : steps.length;
  const side = Math.sign(place(name) - place(view));
  const other = view !== name;
  view = name;
  const tab = name === 'team' || name === 'teams' ? 'shop' : name;
  const nav = $('#portal-nav');
  for (const btn of document.querySelectorAll('#portal-nav [data-view]')) {
    const on = btn.dataset.view === tab;
    btn.classList.toggle('is-active', on);
    if (on) btn.setAttribute('aria-current', 'page'); else btn.removeAttribute('aria-current');
    // The row scrolls sideways on a phone.
    if (on) nav.scrollTo?.({ left: btn.offsetLeft - 80, behavior: side && !still() ? 'smooth' : 'auto' });
  }
  const shown = { service: '#portal-service', usage: '#portal-usage', badges: '#portal-badges' }[name] || '#portal-shop';
  for (const id of ['#portal-service', '#portal-usage', '#portal-badges', '#portal-shop']) $(id).hidden = id !== shown;
  $('#site-money').classList.toggle('is-here', name === 'wallet');
  if (shown !== '#portal-shop') shop.hide(); else shop.show(page, purchase);
  drawReached();
  if (!other) return;
  visitBadges(name);
  window.scrollTo?.(0, 0);
  // The page comes from the side its tab is on.
  enter($(shown), { x: side * 16 });
}
// An invitation fills in its code and then leaves the address bar.
function takeInvite() {
  const code = inviteFrom(globalThis.location?.hash || '');
  if (!code) return false;
  history.replaceState(null, '', location.pathname + location.search);
  if (state.snap || state.authenticated || !$('#auth-step').hidden) return false;
  state.invite = code;
  return true;
}
// A gift stays until it is redeemed, also while somebody signs in first.
function takeGift() {
  const gift = giftFrom(globalThis.location?.hash || '');
  if (!gift) return false;
  if (gift.kind === 'gift') { location.replace('/gift/' + location.hash); return false; }
  history.replaceState(null, '', location.pathname + location.search);
  state.gift = gift.code;
  return true;
}
function useGift() {
  if (!state.gift || !$('#auth-step').hidden) return;
  $('#reg-invite').value = state.gift;
  setAuthMode('register');
  lookGift();
}
function openGift() {
  const code = state.gift;
  if (!code || state.snap?.role === 'platform') return;
  delete state.gift;
  if (view !== 'team') setPage('shop'); // the team stays behind the window
  shop.redeem(code);
}
// A team stays in the address bar until somebody has signed in: chat programs open
// that address in another browser, and nobody is hurt by whoever reads it.
function takeTeam() {
  const code = teamFrom(globalThis.location?.hash || '');
  if (!code || code === state.team) return false;
  state.team = code;
  state.cover = null;
  return true;
}
function openTeam() {
  const code = state.team;
  if (!code || state.snap?.role === 'platform') return;
  dropTeam();
  setPage('team', { code });
}
function dropTeam() {
  if (state.team && teamFrom(globalThis.location?.hash || '')) history.replaceState(null, '', location.pathname + location.search);
  covers.abort();
  clearInterval(state.guestClock);
  delete state.team;
  delete state.cover;
  aboutTeam();
}
/** Shows a friend what they were invited to. Signing in or up comes after that. */
const covers = createLatestRequest();
async function useTeam() {
  const code = state.team, epoch = state.epoch, task = covers.next(code);
  const mine = () => covers.isCurrent(task) && epoch === state.epoch && code === state.team && !$('#portal-guest').hidden;
  if (!code || !$('#auth-step').hidden) return;
  const body = $('#guest-body');
  body.innerHTML = '<div class="guest__card is-late" role="status">载入中…</div>';
  showView('guest');
  let cover;
  try { cover = await api.teamCover(code, task); } catch (err) {
    if (!mine()) return;
    body.innerHTML = `<div class="guest__card" role="alert"><p>${esc(err.message)}</p><div class="guest__do"><button type="button" class="btn btn--lg btn--block" data-guest="${err.status === 400 ? 'login' : 'again'}">${err.status === 400 ? '去登录' : '重试'}</button></div></div>`;
    return;
  }
  if (!mine()) return;
  state.cover = cover;
  const time = () => Date.now() + skew;
  const draw = () => {
    skew = Date.parse(state.cover.now) - Date.now() || 0; // their clock may be wrong
    body.innerHTML = guestPage(state.cover, { now: time(), inWeChat: /MicroMessenger/i.test(navigator.userAgent) });
  };
  let skew = 0, turns = 0;
  draw();
  // Once the time is up, the server is asked until it knows what became of the team.
  clearInterval(state.guestClock);
  state.guestClock = setInterval(async () => {
    if ($('#portal-guest').hidden || code !== state.team || state.cover?.status !== 'waiting') { clearInterval(state.guestClock); return; }
    const over = tickTeams(body, time());
    if (over) body.innerHTML = guestPage(state.cover, { now: time() });
    if (!over && !(ended(state.cover, time()) && ++turns % 8 === 0)) return;
    const again = covers.next(code);
    try {
      const latest = await api.teamCover(code, again);
      if (covers.isCurrent(again) && epoch === state.epoch && code === state.team && !$('#portal-guest').hidden) { state.cover = latest; draw(); }
    } catch { /* next time then */ }
  }, 1000);
}
function guestClick(e) {
  const btn = e.target.closest('[data-guest]'), act = btn?.dataset.guest;
  if (act === 'again') useTeam();
  else if (act === 'copy') copyFrom(btn, teamLink(state.team));
  else if (act) {
    if (!state.cover) dropTeam();
    showView('login');
    setAuthMode(act);
  }
}
/** Who comes for a team needs no code. */
const joining = () => state.cover?.status === 'waiting' ? state.team : '';
function aboutTeam() {
  const on = !!joining(), slot = $('#auth-team');
  slot.hidden = !on;
  slot.innerHTML = on ? joinCard(state.cover) : '';
  $('#reg-invite-field').hidden = on;
}
/** The field takes a gift code as well as soon as there is one, or somebody brings it. */
const asGift = () => state.giftsOpen || state.gift ? giftCode($('#reg-invite').value) : '';
function aboutCode() {
  const either = !!(state.giftsOpen || state.gift);
  $('label[for="reg-invite"]').textContent = either ? '邀请码或礼品码' : '邀请码';
  $('#register-form [type="submit"]').textContent = joining() ? '注册并参团' : asGift() ? '注册并兑换' : '注册并登录';
  if (!state.giftSeen) forgetLook();
}
function forgetLook() {
  state.giftSeen = '';
  $('#reg-gift').hidden = true;
  $('#reg-gift').replaceChildren();
}
async function askGifts() {
  if (state.giftsAsked) return;
  state.giftsAsked = true;
  try { state.giftsOpen = (await api.giftsOpen()).open; } catch { state.giftsAsked = false; return; }
  aboutCode();
}
/** Not while typing: every wrong code counts. */
async function lookGift() {
  const code = asGift(), epoch = state.epoch, slot = $('#reg-gift');
  if (!code || state.giftSeen === code) return;
  state.giftSeen = code;
  let html;
  try { html = giftWhat(await api.lookGift(code)); } catch (err) { html = `<div class="form-error" role="alert">${esc(err.message)}</div>`; }
  if (epoch !== state.epoch || state.giftSeen !== code) return;
  slot.innerHTML = html;
  slot.hidden = false;
}
function useInvite() {
  if (!state.invite) return;
  $('#reg-invite').value = state.invite;
  delete state.invite;
  setAuthMode('register');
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
  if (!$('#portal-login').hidden) refresh($({ login: '#portal-login-form', register: '#register-form', step: '#auth-step' }[mode]));
  aboutTeam();
  if (mode === 'register') { askGifts(); aboutCode(); $($('#reg-invite').value || joining() ? '#reg-user' : '#reg-invite').focus(); }
  if (mode === 'login') $('#portal-user').focus();
}
async function register(e) {
  e.preventDefault();
  const epoch = state.epoch, error = $('#register-error'), btn = $('[type="submit"]', e.currentTarget);
  if (btn.disabled) return;
  const team = joining(), gift = team ? '' : asGift(), invite = $('#reg-invite').value.trim(), username = $('#reg-user').value.trim(), password = $('#reg-pass').value;
  const wrong = passwordProblem(password, $('#reg-again').value).replace('新密码', '密码');
  const [text, field] = !invite && !team ? [`请填写${state.giftsOpen ? '邀请码或礼品码' : '邀请码'}`, '#reg-invite'] : !username ? ['请填写登录账号', '#reg-user'] :
    [wrong, /不一致/.test(wrong) ? '#reg-again' : '#reg-pass'];
  error.textContent = text;
  error.hidden = !text;
  if (text) { $(field).focus(); return; }
  setBusy(btn, true, '注册中…');
  try {
    await api.register(team ? { team, username, password } : gift ? { gift, username, password } : { invite, username, password });
    if (epoch !== state.epoch) return;
    delete state.invite;
    if (gift) delete state.gift;
    clearRegister();
    state.authenticated = true;
    state.firstPage = gift ? 'orders' : 'shop';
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
  delete state.invite;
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
  for (const id of ['boot', 'login', 'app', 'guest']) {
    const el = $('#portal-' + id), shown = id === view && el.hidden;
    el.hidden = id !== view;
    if (shown && id !== 'boot') refresh(el);
  }
  maskPassword();
}

function maskPassword(mask = true) {
  reveal($('#btn-portal-toggle-key'), $('#portal-key'), !mask);
  if (mask) reveal($('#btn-reg-toggle'), $('#reg-pass'), false);
}

function clearInvalid(input) {
  input.removeAttribute('aria-invalid');
  input.removeAttribute('aria-describedby');
}

function clearRegister() {
  $('#register-form').reset();
  forgetLook();
}

let adminPrompt;
function clearAdminPrompt() {
  adminPrompt?.remove();
  adminPrompt = null;
}

function resetLogin() {
  $('#portal-login-form').reset();
  clearAdminPrompt();
  clearRegister();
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
  banners.clear();
  clearLogout();
  state.authenticated = false;
  state.invalidTarget = false;
  poller?.stop();
  resetScope();
  seenBudgetWarnings.clear();
  clock = createServerClock();
  state.snap = state.context = null;
  state.selectedTenantId = '';
  for (const id of ['toast-region', 'portal-tenant-select', 'portal-tenant-name', 'portal-tenant-meta',
    'preview-target', 'sync-warning', 'portal-boot-err-msg']) $('#' + id).replaceChildren();
  marketReads.abort();
  state.market = null;
  showBalance();
  shop?.reset();
  view = 'service';
  delete state.firstPage;
  resetLogin();
  showView('login');
  if (state.team) useTeam(); else if (state.gift) useGift(); else if (state.invite) useInvite(); else setAuthMode('login');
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
    // A score comes within seconds.
    interval: () => Object.values(state.snap?.ipQuality || {}).some(q => q.soon) ? 2500 : 8000,
    onSnapshot(snap, { sentMs }) {
      if (epoch !== state.epoch) return false;
      if (state.snap && (snap.role !== state.snap.role || snap.tenantId !== state.snap.tenantId ||
          snap.loginInstance !== state.snap.loginInstance)) {
        returnToLogin();
        boot();
        return false;
      }
      const first = !state.snap;
      if (snap.role === 'platform' && snap.selfTenant?.id && snap.selfTenant.id === snap.tenantId &&
          !snap.tenants.some(t => t.id === snap.tenantId)) {
        snap = { ...snap, tenants: [snap.selfTenant, ...snap.tenants] };
      }
      if (first) state.selectedTenantId = snap.tenantId || '';
      state.snap = snap;
      if (sentMs >= bannersSince && !document.hidden && navigator.onLine !== false) banners.show(snap, clock);
      if (state.samePause && !state.samePause()) modal.close();
      showView('app');
      render(true);
      if (first) startCustomer(snap);
      const s = state.scope;
      if (state.reportDue && s && clock.now() - s.reportAt >= 60000) loadUsage(s);
      state.reportDue = false;
    },
    onStatusChange(status) {
      // A background tab may simply have skipped a poll. Each banner has its own deadline.
      if (status.offline || status.slow || status.consecutiveFailures) banners.clearBanners();
      const health = snapshotFreshness(status);
      $('#portal-content').classList.toggle('is-stale-snapshot', health.stale);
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
  $('#portal-boot-err-msg').textContent = result.error?.message || '数据没有载入，请重试';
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
      const canUseCode = err.totp !== false;
      $('#portal-code-field').hidden = !canUseCode;
      clearAdminPrompt();
      if (err.passkey && supportsKeys()) {
        const use = document.createElement('button');
        use.type = 'button';
        adminPrompt = use;
        use.id = 'portal-passkey';
        use.className = 'btn btn--block btn--lg';
        use.textContent = '用通行密钥验证';
        btn.before(use);
        use.onclick = async () => {
          error.hidden = true;
          setBusy(use, true, '等待验证…');
          btn.disabled = true;
          try {
            await useKey({ options: err.passkey });
            if (epoch === state.epoch) { resetLogin(); window.location.href = '/admin/'; }
          } catch (problem) {
            if (!cancelled(problem)) {
              clearAdminPrompt();
              error.textContent = problem.message;
              error.hidden = false;
            }
          } finally { setBusy(use, false); btn.disabled = false; }
        };
        use.focus();
        return;
      }
      if (canUseCode) setTimeout(() => $('#portal-code').focus());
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

function clearLogout() {
  if (!state.logout) return;
  state.logout.controller.abort();
  setBusy(state.logout.btn, false);
  delete state.logout;
}

async function logout(e) {
  const btn = e.currentTarget;
  if (state.logout || btn.disabled || modal.pending) return;
  const task = state.logout = { btn, controller: new AbortController() };
  poller?.stop();
  setBusy(btn, true, btn.textContent.trim());
  let error;
  try { await api.logout({ signal: task.controller.signal }); } catch (err) { error = err; }
  if (state.logout !== task) return;
  clearLogout();
  if (!error || error.status === 401) { returnToLogin(); return; }
  toast('还没有退出，登录可能仍有效，请重试', 'error');
  if (state.snap) poller.start();
}

function resetScope() {
  const s = state.scope;
  panels.delete($('#portal-content'));
  panels.delete($('#portal-history'));
  stopBadges();
  s?.controller.abort();
  s?.report.abort();
  s?.history.abort();
  clearTimeout(s?.timer);
  state.scope = null;
  if (s) $('#toast-region').replaceChildren();
  modal.forceClose();
  for (const id of ['portal-content', 'portal-budgets', 'portal-history', 'pu-summary', 'pu-trend',
    'pu-breakdown', 'pu-sub']) $('#' + id).replaceChildren();
  for (const id of ['portal-budgets', 'portal-history']) $('#' + id).hidden = true;
  setBusy($('#btn-portal-refresh'), false);
}

// The button itself says that it works and that it is done. Words are for what
// could not be read.
async function manualRefresh() {
  loadMarket();
  if (!$('#portal-shop').hidden) shop.show(view);
  const s = state.scope;
  if (!s) { await poller.refresh(); return; }
  if (s.refreshing) return;
  s.refreshing = true;
  const btn = $('#btn-portal-refresh');
  setBusy(btn, true);
  loadUsage(s);
  if (view === 'badges' || view === 'usage') visitBadges(view, true);
  if (state.context.mode === 'pool_managed') loadHistory(s, s.offset);
  let problem = '';
  if (state.context.tenant.userKind !== 'exclusive') {
    try {
      problem = batchResult(await checkTenantUsage(s.tenantId, s.controller.signal));
    } catch (err) {
      problem = '额度没有更新：' + err.message;
    }
    if (s !== state.scope) return;
  }
  s.refreshing = false;
  const result = await poller.refresh();
  if (s !== state.scope) return;
  setBusy(btn, false);
  if (!result.adopted) toast('刷新失败，请稍后重试', 'error');
  else if (problem) toast(problem, 'error');
  else ticked(btn);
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
const FOCUS_KEYS = ['data-exclusive-auto-switch', 'data-card', 'data-exclusive-device', 'data-home-device', 'data-home-renew', 'data-home-help', 'data-ip-continue', 'data-home-go', 'data-p-action', 'data-p-assign', 'data-p-rotate', 'data-p-revoke', 'data-p-release', 'data-offset', 'data-open-download'];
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
  const key = focusKey(root), focused = document.activeElement;
  morph(root, html, labelCells);
  if (!key || $('#portal-modal').open || document.activeElement === focused) return;
  const target = $(key, root);
  if (target && !target.disabled) { target.focus({ preventScroll: true }); return; }
  const title = $('h2', root);
  if (!title) return;
  title.tabIndex = -1;
  title.focus({ preventScroll: true });
}
function labelCells(root) {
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
}

async function startCustomer(snap) {
  const customer = snap.role !== 'platform';
  for (const id of ['#portal-nav', '#menu-security', '#foot-security']) $(id).hidden = !customer;
  setPage(customer && state.firstPage || 'service');
  if (customer) openTeam();
  if (customer) openGift();
  delete state.firstPage;
  delete state.invite; // somebody who is signed in needs none
  if (customer) await loadMarket();
}

// What the first page needs from the shop: the balance, and which account can
// be renewed or has an order to complain about.
const marketReads = createLatestRequest();
let balanceVersion = 0;
async function loadMarket() {
  if (!state.snap || state.snap.role === 'platform') return;
  const task = marketReads.next('market'), previousBalance = balanceVersion;
  const market = await shop.market(task);
  if (!marketReads.isCurrent(task) || !market) return;
  state.market = market;
  if (balanceVersion === previousBalance) showBalance(market.shop.wallet, market.shop);
  if (state.scope) drawContent(state.scope);
}
// shop has the level, if there is one.
function showBalance(wallet, shop) {
  balanceVersion++;
  showLevel(shop);
  $('#site-money').hidden = !wallet;
  $('#site-balance').textContent = wallet ? yuan(wallet.cash + wallet.bonus) : '';
}
// The level beside the balance, and the news about it. That stays where it is
// until it is closed or its page is left, and the server is told that it was seen.
// News about a coupon take the same place, after those about a level, and those
// about an invitation come last.
let levelled = null, reached = null, coupons = [], invited = null;
const showLevels = () => { if (levelled) openModal('会员等级', levelTable(levelled)); };
function showLevel(shop) {
  levelled = shop?.level ? shop : null;
  coupons = shop?.coupons || [];
  invited = shop?.invite || null;
  const level = levelled?.level, button = $('#site-level');
  button.hidden = !level?.rank;
  if (level?.rank) {
    button.innerHTML = `${moon(level.rank)}<span></span>`;
    button.lastElementChild.textContent = level.name;
    button.setAttribute('aria-label', `会员等级：${level.name}`);
  }
  reached = newsOf(reached, levelled);
  drawReached();
}
function drawReached() {
  const slot = $('#level-up');
  if (reached?.seen && view !== 'service') reached = null;
  const html = reached ? levelUp(reached.shop) : view === 'service' ? couponNews(coupons, clock.now()) || inviteNews(invited) : '';
  slot.hidden = !html;
  if (!html) { slot.innerHTML = ''; return; }
  if (!reached) { if (slot.innerHTML !== html) slot.innerHTML = html; return; }
  if (reached.seen || view !== 'service') return;
  slot.innerHTML = html;
  reached.seen = true;
  // If this gets lost, it is said once more next time.
  api.levelSeen(reached.shop.level.rank).catch(() => {});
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
  $('#pu-card').hidden = source.role !== 'tenant' || !scope;
  $('#btn-back-admin').hidden = !isPlatform;
  $('#portal-context').hidden = !isPlatform;
  $('#portal-brand-tenant').hidden = !tenant;
  const preview = isPlatform && tenant && tenant.id !== source.tenantId;
  $('#portal-tenant-name').textContent = tenant ? (preview ? '代看 · ' : '') + tenant.name : '';
  const plan = tenant?.userKind !== 'exclusive' && tenant?.planName;
  $('#portal-tenant-meta').textContent = plan || '';
  $('#portal-tenant-meta').hidden = !plan;
  $('#portal-initial').textContent = [...(tenant?.name || '').trim()][0] || '·';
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
    $('#portal-content').innerHTML = '<section class="wrap panel empty">暂无可用用户，请重新选择或联系管理员。</section>';
    return;
  }
  if (changed) {
    state.scope = { ...scope, controller: new AbortController(), report: createReportLoader(),
      history: createLatestRequest(), offset: 0, days: 7, by: 'device',
      reportAt: 0, switches: new Map() };
    loadUsage(state.scope);
    if (view === 'usage' || view === 'badges') visitBadges(view);
  }
  const s = state.scope;
  if (snapshot || changed) {
    s.savedExclusive = null;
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
    if (s.data && !s.loadingReport && s.by === 'device') drawBreakdown(s);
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
      .flatMap(a => [a.endsAt, a.quotaValidUntil, a.quotaForecast?.validUntil]),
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
  if (content !== s.budgetHTML) morph(panel, s.budgetHTML = content);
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

function deviceName(id, fallback) {
  const { devices } = state.context;
  return formatDeviceLabel(devices.find(d => d.id === id) || { id, name: fallback }, devices);
}

function drawContent(s) {
  const ctx = state.context, { tenant } = ctx;
  let html;
  if (tenant.userKind === 'exclusive') {
    const cards = exclusiveForUser(state.snap, tenant.id, clock);
    const uncertain = state.snap.exclusiveAccounts?.some(a => a.tenantId === tenant.id && clock.inBand(Date.parse(a.endsAt)));
    const saved = s.savedExclusive || ctx;
    const shown = exclusiveWithChange(saved.tenant, saved.devices, s.change);
    html = (uncertain ? '<div class="notice-line" role="status">账号临近到期，正在核对有效期。</div>' : '') +
      exclusiveHome({ cards, clock, tenant: shown.tenant, busy: !!s.change, devices: shown.devices, deviceId: s.deviceId, market: state.market, customer: state.snap.role !== 'platform', week: week(s), extra: d => lastSwitch(d, s), paused: state.snap.ipPaused, quality: state.snap.ipQuality });
  } else html = poolHome(ctx, s);
  replacePanel($('#portal-content'), html);
  $('#portal-content').setAttribute('aria-busy', String(!!s.change));
  $('#pg-form')?.updateOptions?.();
  if (!modal.pending) $('#confirm-action')?.updateEligibility?.();
  const submit = $('#ps-ok');
  if (submit && !modal.pending) submit.disabled = submit.dataset.conflict === 'true' || !ctx.accounts[0] || !!swapBlock(ctx.accounts[0]);
}

const week = s => `<section class="panel" data-key="week">${weekHTML(s.data, s.buckets || [], s.days, beijingDay(clock.now()))}</section>`;

function lastSwitch(d, s) {
  const change = s.switches.get(d.id);
  if (change && change.id !== d.exclusiveCurrentId) s.switches.delete(d.id);
  const why = d.exclusiveLastSwitchReason || (s.switches.has(d.id) ? '手动选择' : ''), at = d.exclusiveLastSwitchReason ? d.exclusiveLastSwitchAt && fmtDateTime(d.exclusiveLastSwitchAt) : change?.at;
  return why && `上次切换：${[why, at].filter(Boolean).join('，')}`;
}

const accountHealth = (a) => {
  const meta = portalHealthMeta(accountFreshness(a, clock).healthStatus);
  const until = a.healthStatus === 'rate_limited' && a.rateLimitResetAt ? `，${countdownText(a.rateLimitResetAt, clock)}后恢复`.replace('剩 ', '') : '';
  return meta && meta.cls !== 'badge--success' ? meta.label + until : '';
};

// Somebody who uses accounts of a pool: chosen by themselves, by the
// administrator, or one that never changes.
function poolHome(ctx, s) {
  const { tenant, devices, mode } = ctx, now = clock.now(), rules = eligibility();
  const paused = state.snap.ipPaused, here = devices.filter(d => d.status === 'active');
  let side = poolsCard(ctx.pools, clock);
  if (mode !== 'pool_free') {
    const held = here.find(d => paused?.[d.id]);
    if (held) side = pausedCard(held.id, paused[held.id], here.length > 1 ? deviceName(held.id) : '');
    const a = ctx.accounts[0], managed = mode === 'pool_managed', reason = managed && a ? swapBlock(a) : '';
    const none = managed && !ctx.activePools.length ? '号池还没有开通' : managed && s.budget && managedStopReason(s.budget, ctx) || '还没有分配账号';
    return (a ? hero({ title: a.email || a.label, plan: accountAbout(a), note: accountHealth(a) && `<span class="is-wrong">${esc(accountHealth(a))}</span>`, windows: poolWindows(a, clock), now, side,
      actions: managed ? `<button type="button" class="btn btn--primary btn--lg" data-p-action="swap" ${reason ? 'disabled' : ''}>${esc(reason || '申请换号')}</button>` : '' })
      : hero({ title: none, note: managed && !ctx.activePools.length ? '请联系管理员' : '', now, side })) +
      `<div class="wrap home"><div class="home__pair" data-key="pair">${computers({ devices, all: devices, max: tenant.maxDevices, clock, paused, quality: state.snap.ipQuality, detail: d => esc(grantOf(ctx, d)?.accountEmail || '') })}${week(s)}</div></div>`;
  }
  const choices = s.choices = new Map();
  for (const a of grantDraft({ eligibility: rules }).accountOptions) {
    if (a.disabled) { choices.set(a.id, a.reason); continue; }
    const options = grantDraft({ accountId: a.id, accounts: [a], eligibility: rules }).deviceOptions;
    choices.set(a.id, a.reason || (options.some(d => !d.disabled) ? '' : options.find(d => d.status === 'active')?.reason || '请先接入电脑'));
  }
  const active = devices.filter(d => d.status === 'active');
  const device = chosenDevice(devices.map(d => ({ ...d, exclusiveCurrentId: grantOf(ctx, d)?.id })), s.deviceId);
  const grant = device && grantOf(ctx, device), account = grant && ctx.accounts.find(a => a.id === grant.accountId);
  if (device && paused?.[device.id]) side = pausedCard(device.id, paused[device.id]);
  const above = tabs(active, devices, device?.id, paused), sick = account && accountHealth(account);
  const top = grant ? hero({ above, now, side, title: grant.accountEmail || grant.accountLabel, plan: account ? accountAbout(account) : '',
    note: [sick && `<span class="is-wrong">${esc(sick)}</span>`, grant.endsAt ? remains(grant.endsAt, clock, '还能用 ') : ''].filter(Boolean).join('，'), windows: account ? poolWindows(account, clock) : [], actions: grantActions(grant, rules, 'btn') })
    : hero({ above, now, side, title: device ? '选一个账号' : '还没有电脑', note: device ? `给${esc(deviceName(device.id))}用` : '', actions: device ? '' : '<button type="button" class="btn btn--primary btn--lg" data-open-download>下载客户端</button>' });
  const usable = [...choices.values()].includes('');
  // What the top of the page shows, and can be done there, is not listed again.
  const list = poolAccounts(ctx.accounts.filter(a => a !== account), choices, clock, { health: accountHealth, empty: account ? '没有其他账号' : ctx.activePools.length ? '暂无可用账号' : '号池还没有开通，请联系管理员',
    add: active.length ? `<button type="button" class="btn btn--primary" data-p-action="grant" ${usable ? '' : 'disabled'}>分配账号</button>` : '' });
  // Every grant that is not over: the one in use and those that wait.
  const below = d => ctx.grants.filter(g => g.deviceId === d.id && g.id !== grant?.id).map(g => `<div class="computer__grant" data-key="${esc(g.id)}"><div class="row-title">${esc(g.accountEmail || g.accountLabel)}</div>
    <div class="row-note">${g.pending ? '<span class="badge badge--warn">待核对</span>' : esc({ active: '使用中', standby: '备用', returning: '归还中' }[g.status] || grantStatusMeta(g.status).label)}，${g.pending || !g.endsAt ? g.endsAt ? '有效期待核对' : '长期有效' : remains(g.endsAt, clock)}${g.followPoolExpiry ? '，跟随号池' : ''}</div>
    <div class="row-actions">${grantActions(g, rules, 'btn btn--sm')}</div></div>`).join('');
  return top + `<div class="wrap home">${list}<div class="home__pair" data-key="pair">${computers({ devices, all: devices, max: tenant.maxDevices, clock, below, paused, quality: state.snap.ipQuality })}${week(s)}</div></div>`;
}

const grantOf = (ctx, d) => { const open = ctx.grants.filter(g => g.deviceId === d.id && !g.pending && ['active', 'returning', 'standby'].includes(g.status)); return open.find(g => g.status !== 'standby') || open[0]; };

function grantActions(g, rules, cls) {
  return `${rented(g) ? '' : `<button type="button" class="${cls}" data-p-rotate="${esc(g.id)}" ${g.canRotate && rules[g.accountId]?.canSwapOut ? '' : 'disabled'}>换号</button>`}
    <button type="button" class="${cls} btn--ghost-danger" data-p-release="${esc(g.id)}">${g.status === 'returning' ? '再次归还' : rented(g) ? '归还' : '收回'}</button>`;
}

async function loadHistory(s, offset) {
  const section = $('#portal-history');
  const token = s.history.next(offset);
  section.setAttribute('aria-busy', 'true');
  const limit = 20;
  const page = (n, label) => `<button type="button" class="btn btn--sm" data-offset="${n}">${label}</button>`;
  try {
    const { items, total } = await api.listSwapRequests({ tenantId: s.tenantId, offset, limit }, { signal: token.signal });
    if (!s.history.isCurrent(token)) return;
    const rows = (items || []).filter(r => r.tenantId === s.tenantId);
    s.offset = offset;
    if (!offset) s.pendingSwap = rows.some(r => r.status === 'pending');
    section.hidden = !total;
    replacePanel(section, `<div class="panel__head"><h2 class="panel__title">换号记录</h2>
      <span class="row-actions">${offset ? page(offset - limit, '上一页') : ''}${offset + limit < total ? page(offset + limit, '下一页') : ''}</span></div>
      <div class="table-wrap"><table class="portal-rows">
      <thead><tr><th>申请时间</th><th>账号</th><th>原因</th><th>状态</th><th>管理员回复</th></tr></thead>
      <tbody>${rows.map(r => {
        const status = swapStatusMeta(r.status);
        return `<tr data-key="${esc(r.id)}" class="${r.status === 'pending' ? 'pending-swap' : ''}">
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
      section.hidden = false;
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
    menuTrigger(trigger?.isConnected ? trigger : key ? $(key, $('#portal-content')) : null), ...options });
}

function formFoot(form, id) {
  return `<button class="btn" type="button" data-modal-cancel>取消</button>
    <button class="btn btn--primary" type="submit" form="${form}" id="${id}">确认</button>`;
}

function openSwapModal(trigger) {
  const s = state.scope, account = state.context.accounts[0];
  if (!account || swapBlock(account)) return;
  openModal('申请换号', `<form id="ps-form" class="form-stack">
    <p>${esc(account.email || account.label)}</p>
    <div class="field"><label class="field__label" for="ps-reason">原因（可选）</label><input id="ps-reason" autofocus class="input" maxlength="200"></div>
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
  openModal('分配账号', `<form id="pg-form" class="form-stack" novalidate>
    <div class="field"><label class="field__label" for="pg-acc">账号</label><select id="pg-acc" autofocus class="select"></select></div>
    <div class="field"><label class="field__label" for="pg-dev">电脑</label><select id="pg-dev" class="select"></select></div>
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
    for (const el of form.querySelectorAll('.grant-term input')) el.parentElement.classList.toggle('is-active', el.checked);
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
  const { expectedStatus } = detail, { title, summary, cloud, local, warning } = kind === 'revoke' ? { title: '移除电脑', warning: detail.warning,
    summary: deviceName(id), cloud: '这台电脑会退出登录，再用时需要重新登录客户端。', local: '' } : detail;
  openModal(title, `<p><strong>${esc(summary)}</strong></p><p>${esc(cloud)}</p>
    ${local ? `<p>${esc(local)}</p>` : ''}${warning ? `<p class="form-error">${esc(warning)}</p>` : ''}`,
    `<button type="button" autofocus class="btn" data-modal-cancel>取消</button>
     <button type="button" class="btn btn--danger" id="confirm-action">${kind === 'revoke' ? '移除' : `确认${esc(title)}`}</button>`, trigger);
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
      if (kind === 'revoke') toast('电脑已移除', 'success');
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
  if (d.homeDevice) { state.scope.deviceId = d.homeDevice; drawContent(state.scope); }
  if (d.card) saveExclusive(button);
  if (d.homeGo) setPage(d.homeGo);
  if (d.homeRenew) shop.renew(state.market?.orders.find(o => o.id === d.homeRenew));
  if (d.homeHelp) shop.help(state.market?.orders.find(o => o.id === d.homeHelp));
  if (d.ipContinue) goOn(d.ipContinue, button);
  if (d.pAction === 'grant' || d.pAssign) openGrantModal(button, d.pAssign);
  if (d.pAction === 'swap') openSwapModal(button);
  if (d.pRelease) confirmAction('release', d.pRelease, button);
  if (d.pRotate) confirmAction('rotate', d.pRotate, button);
  if (d.pRevoke) confirmAction('revoke', d.pRevoke, button);
}

// The user goes on with an address of a low score, and has read what that means.
function goOn(deviceId, control) {
  const p = state.snap.ipPaused?.[deviceId];
  const samePause = () => {
    const now = state.snap?.ipPaused?.[deviceId];
    return now?.canContinue && now.cardId === p.cardId && now.heldAt === p.heldAt &&
      now.title === p.title && now.notice === p.notice &&
      state.snap.devices.some(d => d.id === deviceId && d.status === 'active' && (p.signin || d.exclusiveCurrentId === p.cardId));
  };
  if (!p?.canContinue || !samePause()) return;
  const task = openModal(p.title, `<p>${esc(p.notice)}</p>`, '<button type="button" class="btn" id="ip-go-on">仍要继续</button><button type="button" autofocus class="btn btn--primary" data-modal-cancel>换 IP</button>', control,
    { onClose: () => { delete state.samePause; } });
  if (!task) return;
  state.samePause = samePause;
  const ok = $('#ip-go-on');
  if (ok) ok.onclick = async () => {
    if (!samePause()) { modal.close(task); return; }
    const result = await modal.runPending(() => api.ipContinue(pauseAnswer(deviceId, p)), { verify: async () => {
      const { adopted } = await poller.refresh(true);
      // Only the same pause can be retried. Retire a superseded prompt silently.
      return { adopted, committed: !samePause() };
    } });
    if (result?.ok) toast(p.signin ? '请在电脑上再点一次「一键上号」' : '正在恢复', 'success');
    if (result) poller.refresh(true);
  };
}

// No page can know whether ChatGPT is open on that computer now, so changing
// its account always asks first.
function confirmSwitch(control, deviceId, cardId) {
  const card = state.snap.exclusiveAccounts?.find(a => a.id === cardId);
  return new Promise(resolve => {
    let yes = false;
    const task = openModal('切换账号', `<p>${esc(deviceName(deviceId))} 切换到 ${esc(card?.email || cardId)}。那台电脑上的 ChatGPT 可能会重启，运行中的任务会中断。</p>`,
      `<button type="button" autofocus class="btn" data-modal-cancel>取消</button>
       <button type="button" class="btn btn--primary" id="switch-ok">切换</button>`, control, { onClose: () => resolve(yes) });
    if (!task) { resolve(false); return; }
    $('#switch-ok').onclick = () => { yes = true; modal.close(); };
  });
}

// Saved where it was changed: the choice shows at once, locked until the server
// has answered, and goes back when it was not saved.
async function saveExclusive(control) {
  const s = state.scope;
  const deviceId = control.dataset.exclusiveDevice;
  const saved = () => s.savedExclusive || state.context;
  const current = () => deviceId ? saved().devices.find(d => d.id === deviceId)?.exclusiveCurrentId || '' : !!saved().tenant.exclusiveAutoSwitch;
  const undo = () => {
    if (!control.isConnected || s !== state.scope) return;
    if (control.dataset.card) return;
    if (deviceId) control.value = current(); else control.checked = current();
  };
  if (state.context.tenant.userKind !== 'exclusive' || s.change || modal.pending) { undo(); return; }
  const tenantId = state.snap.role === 'platform' ? s.tenantId : undefined;
  const change = deviceId ? { deviceId, cardId: control.dataset.card || control.value } : { enabled: control.checked };
  const key = focusKey($('#portal-content')), before = current();
  if (deviceId) {
    const yes = await confirmSwitch(control, deviceId, change.cardId);
    if (s !== state.scope) return;
    const target = control.options && [...control.options].find(option => option.value === change.cardId);
    if (!yes || s.change || current() !== before || !control.isConnected ||
        control.dataset.exclusiveDevice !== deviceId || (control.options && (!target || target.disabled))) {
      undo();
      if (yes) toast('账号已变化，请重新选择', 'error');
      return;
    }
  }
  s.change = change;
  drawContent(s);
  const { signal } = s.controller;
  let problem = '';
  try {
    if (deviceId) await api.setExclusiveCurrent(change.cardId, deviceId, tenantId, { signal });
    else await api.setExclusiveAutoSwitch(change.enabled, tenantId, { signal });
    if (s !== state.scope) return;
    if (deviceId) s.switches.set(deviceId, { id: change.cardId, at: fmtTime(clock.now()) });
    // Keep accepted choices until the next snapshot. A concurrent refresh
    // may adopt it even when our own caller is marked as superseded.
    s.savedExclusive = exclusiveWithChange(saved().tenant, saved().devices, change);
    await poller.refresh(true);
  } catch (err) {
    if (s !== state.scope || err.status === 401) return;
    // Without an answer the write may have happened. The snapshot tells.
    const previous = state.snap;
    await poller.refresh(true);
    if (s !== state.scope) return;
    if (previous === state.snap) problem = '保存结果待核对，请刷新';
    else if (current() !== (deviceId ? change.cardId : change.enabled)) problem = err.status >= 400 && err.status < 500 ? err.message : '没有保存，请重试';
  }
  if (s !== state.scope) return;
  s.change = null;
  drawContent(s);
  if (key && document.activeElement === document.body) $(key)?.focus({ preventScroll: true });
  if (problem) toast(problem, 'error');
}

export function downloadHTML(rel, hint) {
  const targets = resolveDownloadTargets(rel, hint);
  const mac = t => t.platform === 'macos';
  const name = t => mac(t) ? 'macOS' : t.arch === 'arm64' ? 'Windows ARM64' : 'Windows x64';
  if (!targets.length) {
    return `<div class="dl"><div class="empty dl-empty">
      <span class="dl-empty__icon" aria-hidden="true"><svg class="icon"><use href="#i-laptop"></use></svg></span>
      <div class="empty__title">暂无可验证的安装包，请联系管理员</div></div></div>`;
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
    </section>`;
  });
  return `<div class="dl">
    ${targets.length > 1 ? `<div class="segmented dl-options" role="group" aria-label="选择系统与架构">${targets.map((t, i) =>
      `<button type="button" class="segmented__item${i ? '' : ' is-active'}" data-dl-index="${i}" aria-pressed="${!i}">${name(t)}</button>`).join('')}</div>` : ''}
    ${cards.join('')}
  </div>`;
}

async function openDownloadModal(trigger) {
  const task = openModal('客户端下载', '<div class="dl-loading muted is-late">正在获取版本信息…</div>', '', trigger, { compact: true });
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
    body.innerHTML = downloadHTML(rel, hint);
    refresh(body);
    const options = [...body.querySelectorAll('[data-dl-index]')];
    for (const option of options) {
      option.onclick = () => {
        for (const el of options) {
          el.classList.toggle('is-active', el === option);
          el.setAttribute('aria-pressed', String(el === option));
        }
        for (const el of body.querySelectorAll('[data-dl-target]')) {
          el.hidden = el.dataset.dlTarget !== option.dataset.dlIndex;
          if (!el.hidden) refresh(el);
        }
      };
    }
  });
}

// No badge request or artwork on the homepage. Each visit owns its requests,
// retry timer and one-shot notice, including while the lazy module loads.
let badgeVisit;
function stopBadges(keepEntry = false) {
  if (!badgeVisit) return;
  badgeVisit.abort();
  badgeVisit = null;
  $('#badge-notice').replaceChildren();
  $('#badge-shelf').replaceChildren();
  $('#badge-count').textContent = '';
  $('#badge-notify').onchange = null;
  $('#badge-notify').parentElement.hidden = true;
  if (!keepEntry) $('#pu-badges').hidden = true;
}

function visitBadges(name, refreshing = false) {
  stopBadges(refreshing && name === 'usage' && state.snap?.role === 'tenant');
  if (state.snap?.role !== 'tenant' || !['usage', 'badges'].includes(name)) return;
  badgeVisit = new AbortController();
  const { signal } = badgeVisit;
  const shelf = $('#badge-shelf'), entry = $('#pu-badges');
  const browsing = name === 'badges';
  let timer;
  signal.addEventListener('abort', () => clearTimeout(timer), { once: true });
  async function refreshAlbum(attempt = 0) {
    if (browsing && !attempt) {
      shelf.setAttribute('aria-busy', 'true');
      shelf.innerHTML = '<div class="medals" aria-label="正在加载">' + '<div class="medal-placeholder"></div>'.repeat(12) + '</div>';
    }
    try {
      const data = await api.badges({ signal });
      if (signal.aborted) return;
      if (!data?.enabled) {
        entry.hidden = true;
        if (browsing) setPage('usage');
        return;
      }
      if (browsing) {
        if (!data.ready) {
          if (attempt >= 6) throw new Error('not ready');
          timer = setTimeout(() => refreshAlbum(attempt + 1), 2000);
          return;
        }
        const { showAlbum } = await import('./badges.js');
        if (signal.aborted) return;
        showAlbum($('#portal-badges'), data, { modal, openModal, signal, toast });
        shelf.removeAttribute('aria-busy');
      } else {
        entry.hidden = false;
        if (data.pending && !document.hidden && !$('#portal-modal').open) await badgeNotice(signal);
        if (!signal.aborted) timer = setTimeout(refreshAlbum, data.ready ? 60000 : 5000);
      }
    } catch {
      if (signal.aborted) return;
      if (!browsing) {
        timer = setTimeout(refreshAlbum, 30000);
        return;
      }
      shelf.removeAttribute('aria-busy');
      shelf.innerHTML = '<div class="empty" role="alert">没能加载徽章<button type="button" class="btn">重试</button></div>';
      shelf.querySelector('button').onclick = () => refreshAlbum();
    }
  }
  refreshAlbum();
}

async function badgeNotice(signal) {
  const { collection } = await import('./badges.js');
  if (signal.aborted || document.hidden || $('#portal-modal').open) return;
  const { ids } = await api.claimBadges({ signal });
  if (signal.aborted || !ids?.length) return;
  const pins = collection.filter(p => ids.includes(p.id));
  if (!pins.length) return;
  const region = $('#badge-notice');
  const label = pins.length === 1 ? `「${pins[0].name}」` : ` ${pins.length} 枚徽章`;
  region.innerHTML = `<div class="toast medal-toast">
    <button type="button" class="link-btn" data-view="badges"><svg class="icon" aria-hidden="true"><use href="#i-check"></use></svg>新点亮${label}
      <svg class="icon" aria-hidden="true"><use href="#i-chevron"></use></svg></button>
    <button type="button" class="icon-btn" aria-label="关闭"><svg class="icon"><use href="#i-close"></use></svg></button></div>`;
  const close = () => region.replaceChildren();
  region.querySelector('.icon-btn').onclick = close;
  const timer = setTimeout(close, 5500);
  signal.addEventListener('abort', () => clearTimeout(timer), { once: true });
}

async function openUsageCard(trigger, scope) {
  if (state.snap?.role !== 'tenant' || modal.pending) return;
  const task = openModal('Codex 战报', '<div class="empty">正在生成…</div>', '', trigger);
  try {
    const { showUsageCard } = await import('./usage-card.js');
    if (state.scope === scope && modal.isCurrent(task)) {
      showUsageCard({ modal, openModal, trigger, now: () => clock.now() });
    }
  } catch {
    modal.update(task, () => {
      $('#pm-body').textContent = '战报加载失败，请关闭后重试';
    });
  }
}

function usageClick(e) {
  const s = state.scope;
  const btn = e.target.closest('button');
  if (!btn || !s) return;
  if (btn.id === 'pu-badges') return setPage('badges');
  if (btn.id === 'pu-card') return openUsageCard(btn, s);
  const { puRange, puBy, retry } = btn.dataset;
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
  s.loadingReport = true;
  const trend = $('#pu-trend');
  const open = $('details', trend)?.open;
  // The old numbers stay in place, dimmed, until the new ones are here.
  const parts = [$('#pu-summary'), trend, $('#pu-breakdown')];
  const stale = on => { for (const el of parts) el.classList.toggle('is-stale', on); };
  stale(!!trend.firstChild);
  s.report.load(s, s.days, s.by, clock.now(), (data, buckets) => {
    s.reportAt = clock.now();
    s.loadingReport = false;
    s.buckets = buckets;
    stale(false);
    if (data.available === false) {
      s.data = null;
      $('#pu-sub').textContent = '';
      $('#pu-summary').innerHTML = usageSummaryHTML(data);
      trend.replaceChildren();
      $('#pu-breakdown').replaceChildren();
      drawContent(s);
      return;
    }
    s.data = data;
    drawContent(s);
    $('#pu-sub').textContent = `${fmtSpan(buckets[0])}至 ${fmtSpan(buckets.at(-1))}`;
    // Nothing was used: one line says it, not four zeros and two empty tables.
    const none = !usageTotals(data.summary.formal).eventCount && !usageTotals(data.summary.estimated).eventCount;
    for (const el of document.querySelectorAll('.usage-portal__bar, #pu-breakdown')) el.hidden = none;
    if (none) {
      $('#pu-summary').innerHTML = '<div class="empty">这段时间还没有用量</div>';
      trend.replaceChildren();
      return;
    }
    morph($('#pu-summary'), usageSummaryHTML(data));
    const daily = data.daily.length ? data.daily : [{ bucket: buckets[0] }];
    trend.innerHTML = renderUsageTrendChart(daily, { buckets, granularity: 'day', showEstimated: true });
    if (open && $('details', trend)) $('details', trend).open = true;
    drawBreakdown(s);
  }, err => {
    s.loadingReport = false;
    stale(false);
    s.data = null;
    drawContent(s);
    $('#pu-sub').textContent = '';
    $('#pu-summary').innerHTML = retryHTML('report', err);
    trend.replaceChildren();
    $('#pu-breakdown').replaceChildren();
  });
}

export function usageSummaryHTML({ summary, enabled, available }) {
  // Zeros would read as a real measurement.
  if (available === false) return retryHTML('report', new Error('用量统计暂不可用，已记录的数据不受影响，请稍后重试。'));
  const f = usageTotals(summary.formal);
  const cell = (label, value, hint) => `<div class="stat"><span class="stat__label">${label}</span>
    <span class="stat__value quota-card__num num">${fmtExactInt(value)}</span><span class="stat__hint">${hint}</span></div>`;
  return `<section class="stats">
      ${cell('总量', f.observedTotal, '')}
      ${cell('输入', f.input, `非缓存 ${fmtExactInt(f.nonCachedInput)} · 缓存读取 ${fmtExactInt(f.cachedInput)} · 缓存写入 ${fmtExactInt(f.cacheWriteInput)}`)}
      ${cell('输出', f.output, `含推理 ${fmtExactInt(f.reasoningOutput)}`)}
      ${cell('请求次数', f.eventCount, enabled === false ? '平台已暂停统计' : '')}
    </section>`;
}

const fmtSpan = day => `${Number(day.slice(5, 7))} 月 ${Number(day.slice(8))} 日`;

function drawBreakdown(s) {
  const root = $('#pu-breakdown');
  const dim = { device: '电脑', account: '账号', model: '模型' }[s.by];
  const rows = s.data.breakdown;
  const total = usageTotals(s.data.summary.formal).observedTotal;
  const old = rows.some(row => usageTotals(row.estimated).observedTotal > 0);
  const html = rows.length ? `<div class="table-scroll" data-key="${s.by}" tabindex="0" role="region" aria-label="按${dim}分布，可横向滚动">
    <table><thead><tr><th>${dim}</th><th>总量</th><th>占比</th><th>非缓存输入</th><th>缓存读取</th><th>缓存写入</th>
    <th>输出</th><th>其中推理</th><th>次数</th>${old ? '<th>旧版估算</th>' : ''}</tr></thead><tbody>
    ${rows.map(row => {
      const f = usageTotals(row.formal);
      const name = s.by === 'device' ? deviceName(row.key, row.label) : row.label || '—';
      return `<tr data-key="${esc(row.key)}"><th scope="row">${esc(name)}${row.subLabel && !row.deleted ? '<div class="cell-sub">' + esc(row.subLabel) + '</div>' : ''}</th>
        <td><strong>${fmtExactInt(f.observedTotal)}</strong></td><td>${esc(fmtRatio(f.observedTotal, total))}</td>
        ${[f.nonCachedInput, f.cachedInput, f.cacheWriteInput, f.output, f.reasoningOutput, f.eventCount, ...(old ? [usageTotals(row.estimated).observedTotal] : [])].map(n => `<td>${fmtExactInt(n)}</td>`).join('')}</tr>`;
    }).join('')}</tbody></table></div>` : '<div class="empty">所选范围内暂无记录</div>';
  if (s.breakdownHTML === html && root.firstChild) return;
  s.breakdownHTML = html;
  morph(root, html);
}

if (typeof document !== 'undefined') startPortal();
