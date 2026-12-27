// All report text comes from this vocabulary. Never interpolate device names,
// exception strings, account labels, addresses or arbitrary server text.
export const groups = [
  ['网络连接', 'globe'], ['IP 评分', 'pulse'], ['账号登录', 'user'],
  ['剩余额度', 'hourglass'], ['ChatGPT 桌面端', 'app-window'],
];

const titles = {
  busy: '登录仍在使用', changed: '本机登录已变化', damaged: '本机状态异常',
  returning: '上次归还未完成', held: '归还需管理员处理', approval: '后台需要批准',
  incompatible: '后台版本不兼容', upgrade: '服务器需要升级', update: '请更新 ACCTS',
  stale: '后台状态待核对', offline: '电脑没联网', unavailable: 'ACCTS 暂时不可用',
  server: '连不上 ACCTS', network: '网络连不上', site: '连不上 ChatGPT', proxyOff: 'ChatGPT 连不上，系统代理没开',
  proxyRefused: '连不上本机代理，ChatGPT 无法连接', outage: 'OpenAI 官方故障，和你的账号无关',
  outageUnconfirmed: 'OpenAI 官方故障', degraded: 'OpenAI 部分服务异常', signedOut: 'ACCTS 未登录', revoked: 'ACCTS 登录已失效',
  wiped: '等待联网核验', switching: '正在切换账号', verify: '需要完成验证', sync: '正在同步登录',
  page: '登录页没打开', mail: '正在等邮箱验证码', region: '当前地区不支持', score: 'IP 评分低，账号已暂停',
  restricted: '暂时不能登录', resume: 'IP 已合格，等待重启 ChatGPT', broken: 'ChatGPT 登录已失效',
  required: 'ChatGPT 未登录', fault: '账号需管理员处理', empty: '暂无可用账号',
  expired: '账号已到期', inactive: '本机尚未上号', short: '5 小时额度已用完', week: '本周额度已用完',
  exhausted: '个人额度已用完', frozen: '个人额度被冻结', pending: '个人额度待核对',
  waiting: '正在等待可用账号', usage: '用量核验失败', history: '旧对话无法计量',
  missing: '没找到 ChatGPT', install: '安装未完成', waitingExit: 'ChatGPT 未退出',
  cleanup: '上次清理未完成', reopen: '未能打开 ChatGPT', unread: '没发现问题，额度暂时读不到',
  partial: '部分项目未能确认', unknown: '没找到原因', ok: '一切正常',
};

export const conclusions = Object.keys(titles);
const negative = new Set(['failed', 'proxyRefused', 'proxyOff']);
const activeError = n => n.tone === 'danger' || n.id === 'last_error' || n.id === 'usage_check' && n.tone === 'warn';
// Required is a property of the published release, even on an up-to-date client.
const updateNeeded = (policy, desktop) => policy?.required && policy.build > 0 &&
  policy.build > (desktop?.runtime?.build ?? desktop?.update?.currentBuild);
const relevant = (p, id) => p && (!p.cardId || p.cardId === id);

const signinBlock = (p, id) => p?.cardId ? p.cardId === id : !!p?.rule;

export function selected(view, id) {
  const cards = view?.exclusiveAccounts || [];
  return id || cards.find(c => c.email && c.email === view?.installedEmail)?.id ||
    view?.exclusiveCurrentId || cards.find(c => c.isCurrent)?.id || (cards.length === 1 ? cards[0].id : '');
}

function reading(card, now) {
  if (!card || card.status !== 'assigned' || card.quotaError || card.quotaFailed) return;
  const age = now - Date.parse(card.quotaUpdatedAt);
  if (!(age >= 0 && age < 45 * 60000)) return;
  const times = { plus: [18000, 604800], pro: [604800] }[card.planType];
  if (!Array.isArray(times)) return;
  const empty = [];
  for (const seconds of times) {
    const matches = (card.quota || []).filter(w => w.seconds === seconds);
    const w = matches[0];
    if (matches.length !== 1 || !Number.isFinite(w.remaining) || w.remaining < 0 || w.remaining > 100 ||
        w.resetAt && !(Date.parse(w.resetAt) > now)) return;
    if (!w.remaining) empty.push(w);
  }
  return empty;
}

export function hasError(session, notices, id, now) {
  const s = session.snap, v = session.view, l = v?.lifecycle || {};
  const card = v?.exclusiveAccounts?.find(c => c.id === selected(v, id));
  const sign = session.signin;
  return !!(session.coreError || notices.local.some(activeError) || v?.notices?.some(activeError) ||
    s?.stale || s?.offlineWiped || s?.personalSwitch || updateNeeded(s?.clientUpdate, session.desktop) || l.readOnly ||
    l.conflicts?.length || l.pendingReturn || l.desktopPhase?.startsWith('waiting_') || l.desktopPhase === 'open_failed' ||
    session.desktop?.background?.needsApprovalAction || session.install?.phase === 'failed' ||
    ['revoked', 'cert_expired', 'login_required'].includes(s?.connectionState) ||
    relevant(v?.pause, card?.id) || signinBlock(s?.signinPause ?? v?.signinPause, card?.id) || v?.pauseOver ||
    sign?.phase === 'failed' && (!sign.kept || v?.signinWaits?.includes(sign.id)) || sign?.ask ||
    card?.login === 'broken' || card?.signinLost || ['fault', 'needs_relogin', 'expired'].includes(card?.status) ||
    reading(card, now)?.length || s?.budgets?.some(b => b.state === 'enforce' && ['frozen','exhausted','waiting'].includes(b.status)));
}

function official(event, now, signing) {
  if (event?.source !== 'official' || !Array.isArray(event.components) || !(Date.parse(event.expiresAt) > now)) return;
  const matches = event.scope === 'codex' && event.components.includes('desktop') ||
    signing && event.scope === 'chatgpt_login' && event.components.includes('chatgpt_login');
  if (matches && ['outage', 'degraded'].includes(event.level)) return event.level;
}

function resetText(at, now) {
  if (!(at > now)) return '等额度恢复后再试。';
  const date = new Date(at);
  const day = date.toDateString() === new Date(now).toDateString() ? '今天' : (date.getMonth() + 1) + ' 月 ' + date.getDate() + ' 日';
  return day + ' ' + [date.getHours(), date.getMinutes()].map(x => String(x).padStart(2, '0')).join(':') + ' 恢复';
}

export function diagnose({ snap: s, desktop, install, signin, component, id, error, offline, mac, site, cloud = {} }) {
  const v = s?.view || {}, l = v.lifecycle || {}, phase = l.desktopPhase || '';
  const now = Date.parse(cloud.serverTime), online = cloud.result === 'ok' && Number.isFinite(now);
  const r = online ? cloud : {}, cards = r.exclusiveAccounts, card = cards?.find(c => c.id === id);
  const exclusive = v.userKind === 'exclusive' || r.userKind === 'exclusive';
  const signing = signin?.id === id && signin?.phase === 'window';
  const findings = [];
  const rows = groups.map(() => ({ text: '未确认', state: 'unknown' }));
  const pass = (i, text) => { rows[i] = { text, state: 'ok' }; };
  function issue(i, code, action = 'report', hint = '') {
    if (rows[i].state !== 'warn') rows[i] = { text: titles[code], state: 'warn' };
    findings.push({ code, action, hint });
  }
  const retry = (code, hint) => issue(0, code, 'again', hint);
  if (component?.state === 'ok' && (!install?.phase || install.phase === 'done')) pass(4, '已安装');
  if (online && site === 'ok') pass(0, '已连接');
  if (online && r.ip && !r.ip.asking && Number.isFinite(r.ip.score)) pass(1, r.ip.low ? '低于建议分数，未暂停' : '符合要求');
  if (l.readOnlyText === '本机状态损坏或版本不受支持，已禁止自动写入') issue(2, 'damaged');
  else if (l.state === 'incompatible') issue(2, 'incompatible', 'done', '请重新安装 Oliver ACCTS。');
  else if (l.state === 'server_upgrade') issue(2, 'upgrade');
  else if (s?.stale) issue(2, 'stale', 'again');
  else if (l.conflicts?.length) {
    if (l.conflicts[0].text === '登录可能仍在使用，请退出相关应用后重试') issue(2, 'busy', 'recheck', '先退出正在使用登录的应用。');
    else issue(2, 'changed', 'conflicts');
  } else if (l.pendingReturn?.contactAdmin) issue(2, 'held');
  else if (l.pendingReturn?.canRetry) issue(2, 'returning', 'return');
  else if (desktop?.background?.needsApprovalAction) issue(2, 'approval', 'settings');
  else if (updateNeeded(online ? r.clientUpdate : s?.clientUpdate, desktop)) issue(2, 'update', 'update');
  else if (cloud.result === 'revoked' || !online && ['cert_expired','revoked'].includes(s?.connectionState)) issue(2, 'revoked', 'login');
  else if (s?.enrolled === false) issue(2, 'signedOut', 'signin');
  else if (s?.personalSwitch) issue(2, 'changed', 'accounts');
  else if (s?.offlineWiped || v.notices?.some(n => n.id === 'offline_wiped')) issue(2, 'wiped', 'again', '联网后再查。');
  else if (v.exclusiveSwitching || ['install','personal'].includes(phase)) issue(2, 'switching', 'accounts');
  else if (s?.enrolled && online && !l.pendingReturn && !l.readOnly) {
    if (!exclusive) pass(2, '已登录');
    else if (cards?.length === 0 && r.userKind === 'exclusive') {
      // Expired cards disappear from the owner's list. A missing ID alone is
      // not proof of expiry. Check the last known end against server time.
      const last = v.exclusiveAccounts?.find(c => c.id === id);
      if (Date.parse(last?.endsAt) <= now) issue(2, 'expired', v.shop && v.renewOrders?.[id] ? 'renew' : 'accounts');
      else issue(2, 'empty');
    } else if (card && r.userKind === 'exclusive') {
      if (['fault','needs_relogin','unverified'].includes(card.status)) issue(2, 'fault');
      else if (card.status === 'expired' || Date.parse(card.endsAt) <= now) issue(2, 'expired', v.shop && v.renewOrders?.[id] ? 'renew' : 'accounts');
      else if (v.signinWaits?.includes(id)) issue(2, 'sync', 'accounts', '保持联网，等同步完成。');
      else if (signing && signin.note === '打不开 OpenAI 的登录页，请检查网络或代理。') issue(2, 'page', 'window', '在登录窗口重试。');
      else if (signing && signin.step === '正在等邮箱验证码') issue(2, 'mail', 'window');
      else if (signing && ['hole','check'].includes(signin.show)) issue(2, 'verify', 'window');
      else if (!signing && card.status === 'assigned') {
        if (card.login === 'broken' || card.signinLost) issue(2, 'broken', 'relogin');
        else if (card.login === 'required') issue(2, 'required', 'use');
        else if (['device','server'].includes(card.login)) {
          const local = v.exclusiveAccounts?.find(c => c.id === id);
          if (!v.installedEmail && !r.exclusiveCurrentId && !v.pause && !v.pauseOver) issue(2, 'inactive', 'choose');
          else if (v.installedEmail && local?.email === v.installedEmail && r.exclusiveCurrentId === id && !v.pause && !v.pauseOver) pass(2, '已登录');
        }
      }
    }
  }
  if (relevant(r.ipPause, id)) {
    const { rule, canContinue } = r.ipPause;
    if (rule === 'region') issue(1, 'region', 'again', '请换一个网络后再查。');
    else if (rule === 'score') issue(1, 'score', canContinue && relevant(v.pause, id) && v.pause.canContinue ? 'continue' : 'again', '换一个网络后再试。');
    else rows[1] = { text: '已暂停', state: 'warn' };
  } else if (signinBlock(r.ipSignin, id)) {
    const region = r.ipSignin.rule === 'region';
    const canContinue = !region && r.ipSignin.canContinue && signinBlock(v.signinPause, id) && v.signinPause.canContinue;
    issue(1, region ? 'region' : 'restricted', canContinue ? 'continue' : 'again', '换一个网络后再试。');
  } else if (online && v.pauseOver && !r.ipPause) issue(1, 'resume', 'desktop', mac ? '请先处理 ChatGPT 的退出提示。' : '重启会中断正在运行的任务。');

  if (v.notices?.some(n => n.id === 'usage_identity_gap')) issue(3, 'history', 'done', '请在当前账号下新建对话。');
  else if (v.notices?.some(n => n.id === 'usage_check' && n.tone === 'warn')) issue(3, 'usage');
  else if (exclusive) {
    const zero = reading(card, now);
    if (zero?.length) {
      const alt = cards.some(a => a.id !== id && v.exclusiveAccounts?.some(c => c.id === a.id) && ['device','server'].includes(a.login) && !a.signinLost &&
        (!a.endsAt || Date.parse(a.endsAt) > now) && reading(a, now)?.length === 0 && !relevant(r.ipPause, a.id) && !signinBlock(r.ipSignin, a.id));
      issue(3, zero.some(w => w.seconds === 604800) ? 'week' : 'short', alt ? 'choose' : 'done',
        resetText(Math.max(...zero.map(w => Date.parse(w.resetAt))), now));
    } else if (zero) pass(3, '有剩余');
  } else if (online) {
    const limits = (r.budgets || []).filter(b => b.state === 'enforce' && b.status !== 'off');
    const blocked = ['frozen','pending','exhausted','waiting'].map(status => limits.find(b => b.status === status)).find(Boolean);
    if (blocked?.status === 'exhausted') {
      if (!blocked.resetAt || blocked.resetAt * 1000 > now) issue(3, 'exhausted', 'done', resetText(blocked.resetAt * 1000, now));
    } else if (blocked) issue(3, blocked.status, blocked.status === 'waiting' ? 'accounts' : 'report');
    else if (limits.every(b => b.status === 'ok')) pass(3, limits.length ? '有剩余' : '未设个人限额');
    if (rows[2].state === 'ok') {
      const grant = r.grants?.find(g => g.id === s.grant?.grantId);
      if (r.pendingSwap) issue(2, 'waiting', 'accounts');
      else if (!r.grants?.length) issue(2, 'empty');
      else if (grant && Date.parse(grant.endsAt) <= now) issue(2, 'expired', 'accounts');
      else if (!s.grant?.grantId) issue(2, 'inactive', 'choose');
      else if (grant?.status !== 'active') rows[2] = { text: '未确认', state: 'unknown' };
    }
  }
  if (phase === 'open_failed') issue(4, 'reopen', 'open');
  else if (phase === 'waiting_cleanup' && s.lifecycle?.hostMode === 'none') issue(4, 'cleanup', 'desktop');
  else if (phase.startsWith('waiting_')) issue(4, 'waitingExit', 'desktop', mac ? '请先处理 ChatGPT 的退出提示。' : '重启会中断正在运行的任务。');
  else if (install?.phase === 'failed') issue(4, 'install', 'install');
  else if (component?.state === 'missing' && !install?.phase) issue(4, 'missing', 'environment');

  const event = official(r.openaiStatus, now, signing);
  const blocked = relevant(r.ipPause, id) || signinBlock(r.ipSignin, id);
  if (offline && negative.has(site) && cloud.result === 'failed') retry('offline', '请先连接网络。');
  else if (cloud.result === 'failed' && site === 'failed') retry('network');
  else if (cloud.result === 'unavailable') retry('unavailable', '稍后再查。');
  else if (cloud.result === 'failed' && site === 'ok') retry('server', '请检查网络连接。');
  else if (event && rows[2].state !== 'warn' && rows[3].state !== 'warn' && !blocked) {
    const verified = rows[2].state === 'ok' && rows[3].state === 'ok';
    issue(0, event === 'outage' && !verified ? 'outageUnconfirmed' : event, 'official');
  } else if (event && r.openaiStatus.scope === 'chatgpt_login' && findings[0]?.code === 'page' && !blocked) {
    // We can confirm a login incident, but the account itself is unverified.
    findings[0].action = 'official';
    findings[0].hint = 'OpenAI 登录服务异常。';
  } else if (site === 'proxyOff') retry('proxyOff', '平时用代理的话，打开后再查。');
  else if (site === 'proxyRefused') retry('proxyRefused', '请打开代理或检查代理设置。');
  else if (online && site === 'failed') retry('site', '请检查网络或代理设置。');

  // A confirmed restriction takes precedence over any downstream login symptom.
  const block = findings.find(f => ['region','score','restricted','resume'].includes(f.code));
  let first = findings[0];
  if (first?.code === 'inactive' && rows[3].state === 'warn') {
    first = findings.find(f => ['short','week','waiting','exhausted','pending','frozen'].includes(f.code)) || first;
  }
  if (block && ['broken','required','inactive','page'].includes(first.code)) first = block;
  if (!first) {
    const failed = error || s?.connectionState === 'login_required' || cloud.result === 'rejected' || negative.has(site) || cloud.result === 'failed' || rows.some(row => row.state === 'warn');
    const missing = rows.filter((row, i) => i !== 1 && row.state !== 'ok');
    const code = failed ? 'unknown' : !missing.length ? 'ok' : missing.length === 1 && missing[0] === rows[3] ? 'unread' : 'partial';
    first = { code, action: failed ? 'report' : code === 'partial' ? 'again' : 'done' };
  }
  return { ...first, title: titles[first.code], rows };
}

export function reportParams(result) {
  return { checkup: true, kind: 'manual', category: 'other', title: '一键体检 · ' + titles[result.code],
    description: result.rows.map((row, i) => groups[i][0] + ' · ' + row.text).join('\n'),
    includeLogs: false, contact: '', crashIds: [] };
}
