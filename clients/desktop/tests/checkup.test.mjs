import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFileSync } from 'node:fs';

const source = readFileSync(new URL('../frontend/checkup-model.js', import.meta.url));
const { diagnose, conclusions, reportParams, selected, hasError } = await import('data:text/javascript;base64,' + source.toString('base64'));
const now = '2026-12-25T12:00:00Z', future = '2026-12-26T12:00:00Z';
const incident = { scope: 'codex', components: ['desktop'], source: 'official', expiresAt: future, level: 'outage' };
function setup() {
  const card = { id: 'a', email: 'PRIVATE', login: 'device', status: 'assigned', quotaUpdatedAt: now, planType: 'plus',
    quota: [18000,604800].map(seconds => ({ seconds, remaining: 25, resetAt: future })) };
  const view = { exclusiveCurrentId: 'a', installedEmail: card.email, exclusiveAccounts: [card], lifecycle: {}, userKind: 'exclusive' };
  const cloud = { result: 'ok', userKind: 'exclusive', exclusiveCurrentId: 'a', exclusiveAccounts: [card], ip: { score: 85 }, serverTime: now };
  const snap = { enrolled: true, view, config: { username: 'PRIVATE' } };
  return { id: 'a', snap, site: 'ok', cloud, component: { state: 'ok' }, card, view, life: view.lifecycle };
}
function pool(x, status) {
  x.snap.grant = { grantId: 'g' };
  x.cloud.grants = [{ id: 'g', status: 'active', endsAt: future }];
  delete x.view.userKind;
  delete x.cloud.userKind;
  x.cloud.budgets = [{ state: 'enforce', status, resetAt: Date.parse(future) / 1000 }];
}
const windowState = values => x => { x.signin = { id: 'a', phase: 'window', ...values }; };
const cases = {
  busy: x => x.life.conflicts = [{ text: '登录可能仍在使用，请退出相关应用后重试' }],
  changed: x => x.snap.personalSwitch = true,
  damaged: x => x.life.readOnlyText = '本机状态损坏或版本不受支持，已禁止自动写入',
  returning: x => x.life.pendingReturn = { canRetry: true },
  held: x => x.life.pendingReturn = { contactAdmin: true },
  approval: x => x.desktop = { background: { needsApprovalAction: true } },
  incompatible: x => x.life.state = 'incompatible', upgrade: x => x.life.state = 'server_upgrade',
  update: x => { x.desktop = { runtime: { build: 75 } }; x.cloud.clientUpdate = { required: true, build: 76 }; }, stale: x => x.snap.stale = true,
  offline: x => { x.site = x.cloud.result = 'failed'; x.offline = true; },
  network: x => x.site = x.cloud.result = 'failed',
  unavailable: x => x.cloud.result = 'unavailable', server: x => x.cloud.result = 'failed',
  site: x => x.site = 'failed', proxyOff: x => x.site = 'proxyOff', proxyRefused: x => x.site = 'proxyRefused',
  outage: x => { x.site = 'failed'; x.cloud.openaiStatus = incident; },
  outageUnconfirmed: x => { x.cloud.openaiStatus = incident; x.card.quota = []; },
  degraded: x => x.cloud.openaiStatus = { ...incident, level: 'degraded' },
  signedOut: x => x.snap.enrolled = false, revoked: x => x.cloud.result = 'revoked',
  wiped: x => x.snap.offlineWiped = true, switching: x => x.view.exclusiveSwitching = true,
  verify: windowState({ show: 'hole' }), sync: x => x.view.signinWaits = ['a'],
  page: windowState({ note: '打不开 OpenAI 的登录页，请检查网络或代理。' }),
  mail: windowState({ step: '正在等邮箱验证码' }), region: x => x.cloud.ipPause = { rule: 'region' },
  score: x => x.cloud.ipPause = { rule: 'score' }, restricted: x => x.cloud.ipSignin = { cardId: 'a' },
  resume: x => x.view.pauseOver = true, broken: x => x.card.login = 'broken',
  required: x => x.card.login = 'required', fault: x => x.card.status = 'fault',
  empty: x => { x.cloud.exclusiveAccounts = []; x.id = ''; }, expired: x => x.card.endsAt = now,
  inactive: x => { x.view.installedEmail = x.cloud.exclusiveCurrentId = ''; },
  short: x => x.card.quota[0].remaining = 0, week: x => x.card.quota[1].remaining = 0,
  exhausted: x => pool(x, 'exhausted'), frozen: x => pool(x, 'frozen'), pending: x => pool(x, 'pending'), waiting: x => pool(x, 'waiting'),
  usage: x => x.view.notices = [{ id: 'usage_check', tone: 'warn' }], history: x => x.view.notices = [{ id: 'usage_identity_gap' }],
  missing: x => x.component.state = 'missing', install: x => x.install = { phase: 'failed' },
  waitingExit: x => x.life.desktopPhase = 'waiting_install',
  cleanup: x => { x.life.desktopPhase = 'waiting_cleanup'; x.snap.lifecycle = { hostMode: 'none' }; },
  reopen: x => x.life.desktopPhase = 'open_failed',
  unread: x => x.card.quota = [], partial: x => x.site = 'timeout', unknown: x => x.error = true, ok: () => {},
};
test('每条结论都有独立样例', () => assert.deepEqual(Object.keys(cases).sort(), conclusions.sort()));
for (const [code, apply] of Object.entries(cases)) test('体检 · ' + code, () => {
  const x = setup();
  apply(x);
  const result = diagnose(x);
  assert.equal(result.code, code);
  assert.ok(result.action && result.title);
  const params = reportParams(result);
  assert.deepEqual([params.includeLogs, params.contact, params.crashIds], [false, '', []]);
  assert.ok(!JSON.stringify(params).includes('PRIVATE'));
});

test('过期、缺窗、重置、异常和不同套餐不混用', () => {
  for (const mutate of [
    card => card.quotaUpdatedAt = '2026-12-25T11:15:00Z', card => card.quotaUpdatedAt = future,
    card => card.quota.pop(), card => card.quota[1].resetAt = now, card => card.quota[1].remaining = null,
    card => card.quota.push(card.quota[1]), card => card.quotaFailed = true, card => card.quotaError = 'PRIVATE',
    card => card.planType = 'unknown',
  ]) {
    const x = setup();
    cases.short(x);
    mutate(x.card);
    assert.equal(diagnose(x).code, 'unread');
    x.error = true;
    assert.equal(diagnose(x).code, 'unknown');
  }
  const x = setup();
  cases.short(x);
  assert.equal(diagnose(x).action, 'done');
  x.cloud.exclusiveAccounts.push({ ...setup().card, id: 'b' });
  assert.equal(diagnose(x).action, 'done', 'cannot offer a new card until the picker contains it');
  x.view.exclusiveAccounts.push({ ...setup().card, id: 'b' });
  assert.equal(diagnose(x).action, 'choose');
  x.card.planType = 'pro';
  assert.equal(diagnose(x).code, 'ok');
  cases.week(x);
  assert.equal(diagnose(x).code, 'week');
});

test('官方事件必须匹配组件、来源、等级、有效期和正常账号', () => {
  const x = setup();
  for (const change of [{ scope: 'other' }, { components: ['web'] }, { expiresAt: now }, { source: 'manual' }, { level: 'minor' }]) {
    x.cloud.openaiStatus = { ...incident, ...change };
    assert.equal(diagnose(x).code, 'ok');
  }
  cases.outage(x);
  cases.broken(x);
  assert.equal(diagnose(x).code, 'broken');
  cases.score(x);
  assert.equal(diagnose(x).code, 'score');
});

test('断联、普通拒绝、未知评分和低分都不猜原因', () => {
  const x = setup();
  x.cloud.ip.low = true;
  x.cloud.ipSignin = { cardId: 'b' };
  assert.equal(diagnose(x).code, 'ok');
  x.cloud.ip.asking = true;
  assert.equal(diagnose(x).code, 'ok');
  assert.equal(diagnose(x).rows[1].text, '未确认');
  x.cloud.result = 'rejected';
  assert.equal(diagnose(x).code, 'unknown');
  x.cloud.result = 'failed'; x.site = 'failed';
  assert.equal(diagnose(x).code, 'network');
  assert.equal(diagnose(x).action, 'again');
  x.site = 'timeout'; x.offline = true;
  assert.notEqual(diagnose(x).code, 'offline');
});

for (const site of ['proxyOff', 'proxyRefused']) {
  test('两端都连不上时，只有系统报告离线才优先提示电脑没联网 · ' + site, () => {
    const x = setup();
    x.cloud.result = 'failed';
    x.site = site;
    assert.equal(diagnose({ ...x, offline: false }).code, site);
    assert.equal(diagnose({ ...x, offline: true }).code, 'offline');
  });
}

test('账号与托盘只给出错的目标显示入口，试算与正常不显示', () => {
  const x = setup();
  const notices = { local: [] }, session = { snap: x.snap, view: x.view };
  const check = id => hasError(session, notices, id, Date.parse(now));
  assert.equal(check(), false);
  x.view.exclusiveAccounts.push({ ...x.card, id: 'b', login: 'broken' });
  assert.equal(selected(x.view), 'a');
  assert.equal(check(), false);
  assert.equal(check('b'), true);
  // A non-overridable regional refusal is only in the raw snapshot.
  x.snap.signinPause = { rule: 'region', canContinue: false };
  assert.equal(check('a'), true);
  delete x.snap.signinPause;
  pool(x, 'exhausted');
  x.cloud.budgets[0].state = 'observe';
  assert.equal(diagnose(x).code, 'ok');
  notices.local.push({ tone: 'danger', text: 'PRIVATE' });
  assert.equal(check(), true);
});

test('已是目标版本、已经超过目标版本都无需更新', () => {
  const x = setup();
  cases.update(x);
  for (const build of [76,77]) {
    x.desktop.runtime.build = build;
    assert.equal(diagnose(x).code, 'ok');
  }
});

test('列表变空且有可靠的到期时间才说已到期', () => {
  const x = setup();
  x.cloud.exclusiveAccounts = [];
  assert.equal(diagnose(x).code, 'empty');
  x.card.endsAt = now;
  assert.equal(diagnose(x).code, 'expired');
});
test('登录页打不开可指出官方登录事件，不把验证要求归为官方故障', () => {
  const x = setup();
  x.cloud.openaiStatus = { ...incident, scope:'chatgpt_login', components:['chatgpt_login'] };
  x.cloud.ipSignin = {};
  cases.page(x);
  assert.equal(diagnose(x).action, 'official');
  cases.verify(x);
  assert.equal(diagnose(x).action, 'window');
});

test('登录或额度未确认时保留官方故障，不排除账号问题', () => {
  for (const key of ['login','quota','both']) {
    const x = setup();
    cases.outage(x);
    if (key !== 'quota') delete x.card.login;
    if (key !== 'login') x.card.quotaFailed = true;
    const result = diagnose(x);
    assert.equal(result.title, 'OpenAI 官方故障');
    assert.equal(result.action, 'official');
    assert.doesNotMatch(reportParams(result).description, /无关/);
  }
  const x = setup();
  cases.outage(x);
  cases.short(x);
  assert.equal(diagnose(x).code, 'short');
});

test('地区拒绝整机生效，空规则和其他卡不误报，缺评分不阻塞', () => {
  const x = setup();
  delete x.cloud.ip;
  for (const ipSignin of [{}, { rule: 'region', cardId: 'b' }]) {
    x.cloud.ipSignin = ipSignin;
    assert.equal(diagnose(x).code, 'ok');
  }
  x.cloud.ipSignin = { rule: 'region', canContinue: true };
  cases.broken(x);
  assert.equal(diagnose(x).code, 'region');
  assert.equal(diagnose(x).action, 'again');
  x.cloud.ipSignin = { rule: 'score' };
  assert.equal(diagnose(x).code, 'restricted');
});
