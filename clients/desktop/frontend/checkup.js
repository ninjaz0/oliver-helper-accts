import { h, fill, icon, spinner, btn, call, identityKey, isMac, modalOpen, openModal, viewNow } from './ui.js';
import { diagnose, groups, hasError, reportParams, selected } from './checkup-model.js';

const labels = {
  done: '完成', again: '再查一次', report: '发给管理员', choose: '换一个账号', official: '看官方页面',
  settings: '打开系统设置', update: '查看更新', login: '重新登录', signin: '登录', relogin: '重新登录',
  use: '一键上号', accounts: '查看账号', conflicts: '查看冲突', recheck: '重新核对', return: '重试归还',
  continue: '查看确认', window: '显示登录窗口', renew: '续费', environment: '打开安装页', install: '重试安装',
  open: '打开 ChatGPT', desktop: '重试',
};

export function trayCheckup(session, notices) {
  if (!hasError(session, notices, '', viewNow(session.view))) return null;
  return btn({ label: '体检', title: '一键体检', icon: 'pulse', size: 'sm', variant: 'ghost', fkey: 'foot:checkup',
    onClick: () => call('open_window', { window: 'settings', tab: 'env', section: 'checkup-error' }).catch(e => notices.error(e.message)) });
}

function row(i, result) {
  const [name, glyph] = groups[i], state = result?.state || 'busy';
  const mark = { ok: 'check-circle', warn: 'alert-triangle', unknown: 'info' }[state];
  return h('div', { class: 'exam-row is-' + state }, icon(glyph), h('strong', null, name),
    h('span', null, result?.text || '正在检查'), mark ? icon(mark) : spinner());
}

function symbol(code) {
  if (code === 'ok') return ['success', 'check-circle'];
  if (['unknown','unread','partial'].includes(code)) return ['info','info'];
  if (['week','short','exhausted'].includes(code)) return ['warn','gauge'];
  if (['proxyOff','proxyRefused','offline','network','outageUnconfirmed','site','server','unavailable','outage','degraded'].includes(code)) return ['warn','globe'];
  if (['broken','required','revoked','signedOut'].includes(code)) return ['warn','user'];
  return ['warn','alert-triangle'];
}

export function createCheckup({ session, notices, navigate, inventory, exclusive, busy, actions }) {
  let current, pending, serial = 0;
  const component = () => {
    const local = inventory(), at = session.snap?.inventoryAt;
    const list = local && (!at || Date.parse(local.inventoryAt) >= Date.parse(at)) ? local.components : session.view?.components;
    return list?.find(c => c.id === 'desktop_app');
  };
  function binding() {
    const s = session.snap, v = session.view, active = s?.activeAccount;
    // A cloud grant may be reissued for the same account. During installation
    // the active reference can disappear while the underlying account stays.
    const account = active?.source === 'personal' ? ['personal', active.id] :
      ['cloud', s?.grant?.accountId || v?.installedEmail || (active?.source === 'cloud' ? active.id : '')];
    return JSON.stringify([identityKey(s), account, v?.exclusiveCurrentId]);
  }
  function cancel(job) {
    clearTimeout(job.timer);
    if (!job.result) call('cancel_checkup', { id: job.key }).catch(() => {});
  }
  function close() {
    clearTimeout(pending);
    pending = null;
    const job = current;
    if (!job) return false;
    current = null;
    cancel(job);
    job.modal?.close();
    job.root.remove();
    document.querySelector('.content').inert = false;
    document.querySelector('[data-fkey="checkup"]')?.focus({ preventScroll: true });
    return true;
  }
  function valid(job) {
    if (job !== current) return false;
    if (job.binding !== binding()) {
      close();
      queueMicrotask(() => notices.info('账号已变化，请重新体检。'));
      return false;
    }
    const place = session.snap?.address?.place;
    if (!job.result && place) {
      if (job.place && job.place !== place) { changed(); return false; }
      job.place = place;
    }
    return true;
  }
  function changed() {
    if (current && !current.result) { close(); notices.info('网络已变化，请重新体检。'); }
  }
  window.addEventListener('online', changed);
  window.addEventListener('offline', changed);
  globalThis.navigator?.connection?.addEventListener('change', changed);

  function start(id, error = false) {
    if (current || busy() || modalOpen()) return;
    const snap = session.snap, v = session.view, cfg = snap?.config || {};
    id = selected(v, id);
    const root = h('section', { class: 'exam', 'aria-label': '一键体检' });
    const back = btn({ title: '返回', variant: 'ghost', size: 'sm', icon: 'chevron-right', iconOnly: true, cls: 'exam-back', onClick: close });
    const end = h('div', { class: 'page-head__actions' });
    const body = h('div', { class: 'card exam-body' });
    const job = current = { id, key: Date.now() + '-' + ++serial, root, body, end, binding: binding(), place: snap?.address?.place,
      error: error || hasError(session, notices, id, viewNow(v)) };
    root.append(h('header', { class: 'page-head' }, back, h('h1', { class: 'page-head__title' }, '一键体检'), end), body);
    document.querySelector('.content').inert = true;
    document.querySelector('.settings').append(root);
    const app = component(), known = app?.state === 'ok' && !session.install?.phase && !v?.lifecycle?.desktopPhase;
    fill(body, h('div', { class: 'exam-count', role: 'status' }, h('strong', null, '正在检查…'), known ? '1 / 5' : '0 / 5'),
      h('progress', { 'aria-label': '体检进度', max: 5, value: known ? 1 : 0 }), groups.map((_, i) => row(i, i === 4 && known ? { text: '已安装', state: 'ok' } : null)));
    back.focus();
    function finish(response) {
      if (!valid(job) || job.result) return;
      clearTimeout(job.timer);
      job.officialURL = response?.officialURL;
      job.result = diagnose({ snap: session.snap, desktop: session.desktop, signin: session.signin, install: session.install,
        component: component(), offline: globalThis.navigator?.onLine === false, mac: isMac(), id, error: job.error, ...response });
      render(job);
    }
    job.timer = setTimeout(() => { cancel(job); finish({}); }, 4500);
    call('checkup', { id: job.key, ...(snap?.enrolled ? { deviceId: cfg.deviceId, bindingId: cfg.bindingId,
      tenantId: cfg.tenantId, serverUrl: cfg.serverUrl } : {}) }).then(finish, () => finish({}));
  }

  function render(job) {
    const { result: r, expanded, body, end } = job;
    const [tone, glyph] = symbol(r.code);
    const again = () => { if (valid(job)) { close(); start(job.id); } };
    fill(end, r.action === 'again' ? null : btn({ label: '再查一次', icon: 'refresh', variant: 'ghost', size: 'sm', onClick: again }));
    const normal = r.rows.filter(x => x.state === 'ok').length;
    const details = btn({ label: expanded ? '收起检查结果' : normal === 4 && r.code !== 'ok' ? '其余 4 项正常' : '查看检查结果',
      icon: expanded ? 'chevron-down' : 'chevron-right', size: 'sm', variant: 'ghost', cls: 'exam-details',
      onClick: () => { job.expanded = !expanded; render(job); body.querySelector('.exam-details')?.focus(); } });
    details.setAttribute('aria-expanded', String(!!expanded));
    const report = () => preview(job);
    const sent = job.receipt && h('span', { role: 'status' }, job.receipt);
    const label = r.code === 'inactive' ? '选择账号' :
      r.action === 'desktop' && !isMac() && r.code !== 'cleanup' ? '重启 ChatGPT' : labels[r.action];
    const button = r.action === 'report' && sent ? sent : btn({ label, variant: 'primary', cls: 'exam-primary',
      onClick: () => r.action === 'again' ? again() : r.action === 'report' ? report() : act(job) });
    body.classList.toggle('is-expanded', !!expanded);
    fill(body, h('div', { class: 'exam-answer' }, h('div', { class: 'exam-symbol is-' + tone }, icon(glyph)),
      h('div', { role: 'status' }, h('h2', null, r.title), r.hint ? h('p', null, r.hint) : null, job.previewError ? h('p', null, job.previewError) : null), button),
      expanded ? r.rows.map((item, i) => row(i, item)) : null,
      h('div', { class: 'exam-foot' }, details, r.action === 'report' ? null : sent ||
        btn({ label: '发给管理员', variant: 'ghost', size: 'sm', cls: 'exam-report', onClick: report })));
  }

  function act(job) {
    if (!valid(job) || busy()) return;
    const { action } = job.result, id = job.id, v = session.view;
    close();
    if (action === 'done') return;
    if (action === 'official') return call('open_external', { url: job.officialURL }).catch(e => notices.error(e.message));
    if (action === 'settings') return actions.settings();
    if (action === 'update') return navigate('general', 'update');
    if (action === 'login' || action === 'signin') return actions.login();
    const click = key => document.querySelector('[data-fkey="' + key + '"]')?.click();
    if (action === 'environment' || action === 'install') {
      navigate('env');
      if (action === 'install' && session.install?.phase === 'failed') click('install:start');
      else document.querySelector('[data-fkey="install:start"]')?.focus();
      return;
    }
    if (action === 'renew' && v?.shop && v.renewOrders?.[id]) return navigate('shop', 'renew:' + v.renewOrders[id]);
    navigate('accounts');
    if (action === 'return' && v?.lifecycle?.pendingReturn?.canRetry) return actions.retryReturn();
    if (action === 'recheck' && v?.lifecycle?.conflicts?.length) return actions.recheck();
    if (action === 'open' || action === 'desktop') {
      const notice = v?.notices?.find(n => n.action === 'retry_desktop');
      if (notice && (action === 'open') === (v.lifecycle.desktopPhase === 'open_failed')) actions.notice(notice);
      return;
    }
    const card = v?.exclusiveAccounts?.find(c => c.id === id);
    if (!card) return;
    exclusive.look(card.email);
    if (exclusive.viewed !== id) return;
    if (action === 'choose') click('xc:pick');
    if (action === 'window' && session.signin?.id === id) click('xc:signin-show');
    if (action === 'continue') document.querySelector('[data-fkey="xc:go-on"],[data-fkey="xc:signin-go-on"]')?.focus();
    // A card button can also mean sign out or stop a pending login. Only
    // delegate to a button explicitly rendered for a new sign-in.
    if (['use','relogin'].includes(action) && ['required','broken'].includes(card.login)) {
      const target = document.querySelector('[data-fkey="xc:login"]');
      if (['一键上号', '切换到此账号'].includes(target?.textContent)) target.click();
    }
  }

  async function preview(job) {
    if (!valid(job) || job.reviewing || modalOpen() || job.receipt) return;
    const params = reportParams(job.result);
    const identity = () => JSON.stringify([binding(), session.snap?.connectionState, session.desktop?.background?.connected]);
    const key = identity();
    job.reviewing = true;
    if (job.previewError) { job.previewError = ''; render(job); }
    try {
      const { anonymous, destination, ...body } = await call('preview_report', params);
      if (!valid(job) || modalOpen()) return;
      if (key !== identity()) throw new Error();
      if (!body.clientReportId || typeof anonymous !== 'boolean' || !destination || body.logs || body.diagnostics || body.crash || body.uiErrors?.length) throw new Error();
      let sending = false;
      const m = job.modal = openModal({ role: 'dialog', labelledby: 'exam-preview-title', onCancel: () => { if (!sending) m.close(); } });
      const confirm = h('input', { type: 'checkbox' });
      const status = h('div', { role: 'status' });
      const cancelButton = btn({ label: '取消', variant: 'secondary', onClick: m.cancel });
      const send = btn({ label: '发送', variant: 'primary', disabled: anonymous, onClick: async () => {
        if (!valid(job) || sending || anonymous && !confirm.checked) return;
        if (key !== identity()) { status.textContent = '身份已变化，请重新预览。'; send.disabled = true; return; }
        sending = send.disabled = cancelButton.disabled = confirm.disabled = true;
        try {
          const result = await call('submit_report', { ...params, previewId: body.clientReportId });
          if (!valid(job)) return;
          job.receipt = result.status === 'sent' ? '已发送' : result.status === 'queued' ? '已排队，等待发送' : '';
          if (!job.receipt) throw new Error();
          m.close();
          render(job);
        } catch {
          sending = cancelButton.disabled = false;
          status.textContent = '未能确认送达，请查看通用里的反馈记录。';
        }
      } });
      confirm.addEventListener('change', () => { send.disabled = !confirm.checked; });
      m.dialog.classList.add('exam-preview');
      const summary = h('div', { class: 'exam-summary' }, h('strong', null, body.title),
        h('div', { class: 'exam-description' }, body.description),
        h('div', null, ['Oliver ACCTS ' + body.appVersion, body.os === 'darwin' ? 'macOS' : body.os, body.arch].join(' · ')));
      const raw = h('pre', { hidden: true, tabIndex: 0 }, JSON.stringify(body, null, 2));
      const toggle = btn({ label: '查看全部发送内容', size: 'sm', variant: 'ghost', cls: 'exam-report',
        onClick: () => {
          summary.hidden = raw.hidden;
          raw.hidden = !raw.hidden;
          toggle.textContent = raw.hidden ? '查看全部发送内容' : '返回摘要';
          toggle.setAttribute('aria-expanded', String(!raw.hidden));
        } });
      toggle.setAttribute('aria-expanded', 'false');
      fill(m.dialog, h('h2', { class: 'modal__title', id: 'exam-preview-title' }, '发给管理员'),
        summary, raw, toggle,
        anonymous ? h('label', null, confirm, ' 确认匿名发送至 ', h('bdi', { dir: 'ltr' }, destination)) : null,
        status, h('div', { class: 'modal__btns' }, cancelButton, send));
      cancelButton.focus();
    } catch {
      if (valid(job)) {
        job.previewError = '无法预览，请再试一次。';
        render(job);
      }
    } finally { job.reviewing = false; }
  }

  return {
    close,
    fromTray() {
      if (session.snap) return start('', true);
      // Navigation can beat the first snapshot in a newly created window.
      pending = setTimeout(() => { pending = null; start('', true); }, 250);
    },
    validate() {
      if (current) valid(current);
      else if (pending && session.snap) { clearTimeout(pending); pending = null; start('', true); }
    },
    entry(account = false) {
      const id = account ? exclusive.viewed : '';
      if (account && !hasError(session, notices, id, viewNow(session.view))) return null;
      return btn({ label: '一键体检', size: 'sm', icon: 'pulse', variant: account ? 'ghost' : 'secondary', fkey: 'checkup',
        disabled: busy(), onClick: () => start(id, account) });
    },
  };
}
