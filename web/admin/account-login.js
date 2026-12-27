import { amountOf, costField, invalidMoney, recordAmount, batchFields, bindBatch, batchValues } from './finance-input.js';
import { api } from '../api.js';
import { copyFrom, esc, fmtDateTime, safeOAuthURL } from '../format.js';
import { importOutcome, importSummary, keepEntries, newBatchId } from './flows.js';

const names = { pkce: '授权链接', device: '设备码', import: '导入 JSON' };
const actions = { pkce: '生成授权链接', device: '获取设备码', import: '导入' };
const hint = {
  pkce: '生成后手动打开或复制链接。登录后，回到这里粘贴浏览器最后跳转的完整地址。',
  device: '打开设备验证页，输入一次性设备码并确认登录。完成后这里会自动更新。',
  import: '可粘贴凭据或选择本机文件。重登只接受一条凭据。',
};
const button = (id, text, primary = false) =>
  `<button type="button" class="btn${primary ? ' btn--primary' : ''}" id="${id}">${text}</button>`;

export function methodPicker(pool = false) {
  const methods = pool ? ['pkce', 'device', 'import'] : ['pkce', 'device'];
  return `<div class="field">
    <span class="field__label">授权方式</span>
    <div class="segmented" role="group" aria-label="授权方式">
      ${methods.map((m) => `<button type="button" data-login-method="${m}"
        class="segmented__item${m === 'pkce' ? ' is-active' : ''}" aria-pressed="${m === 'pkce'}">${names[m]}</button>`).join('')}
    </div>
    <div class="field__hint" data-login-hint>${hint.pkce}</div>
  </div>`;
}

// Both the profile form and returning accounts use the same passive selector.
export function bindMethods(root, change) {
  const buttons = root.querySelectorAll('[data-login-method]');
  function select(method) {
    for (const el of buttons) {
      const chosen = method === el.dataset.loginMethod;
      el.classList.toggle('is-active', chosen);
      el.setAttribute('aria-pressed', String(chosen));
    }
    root.querySelector('[data-login-hint]').textContent = hint[method];
    change(method, actions[method]);
  }
  for (const el of buttons) el.onclick = () => select(el.dataset.loginMethod);
  select('pkce');
  return select;
}

function dispatchField(lease = false) {
  return `<div class="field"><span class="field__label">分发模式</span>
    <div class="segmented" role="group" aria-label="分发模式">
      ${[['share', '共享'], ['lease', '单设备租用']].map(([mode, label]) => {
        const active = (mode === 'lease') === lease;
        return `<button type="button" class="segmented__item${active ? ' is-active' : ''}" aria-pressed="${active}" data-dm="${mode}">${label}</button>`;
      }).join('')}
    </div></div>`;
}

const poolOptions = (pools = [], chosen = '') => pools.map((p) =>
  `<option value="${esc(p.id)}"${p.id === chosen ? ' selected' : ''}>${esc(p.name)}</option>`).join('');

function moveFields(pools) {
  return `<div class="field"><label class="field__label" for="move-pool">号池</label>
    <select class="select" id="move-pool">${poolOptions(pools)}</select></div>
    ${dispatchField()}`;
}

const mailLine = (email) => `<div class="move-mail"><strong>${esc(email)}</strong>
  <button type="button" class="btn btn--sm" id="move-copy">复制邮箱</button></div>`;
const bindMail = (email) => { document.querySelector('#move-copy').onclick = (e) => copyFrom(e.currentTarget, email); };

function poolFields(account) {
  return `${dispatchField(account?.dispatchMode === 'lease')}
    <div class="field"><label class="field__label" for="ob-label">备注</label>
      <input id="ob-label" class="input" ${account ? '' : 'maxlength="64"'} value="${esc(account?.label || '')}" placeholder="留空使用邮箱"></div>
    ${account ? '' : costField()}
    <div class="field"><label class="field__label" for="ob-proxy">出口代理（可选）</label>
      <input id="ob-proxy" data-sensitive class="input mono" autocomplete="off" spellcheck="false" value="${esc(account?.proxyUrl || '')}" placeholder="http://… 或 socks5://…"></div>
    <div id="login-import" class="form-stack" hidden>
      <div class="field"><div class="toolbar"><label class="field__label" for="imp-payload">凭据 JSON</label>
        <label class="btn btn--sm">选择文件<input type="file" id="imp-file" accept=".json,application/json" hidden></label></div>
        <textarea id="imp-payload" data-sensitive class="textarea" autocomplete="off" spellcheck="false" placeholder="粘贴凭据 JSON 对象或数组"></textarea></div>
      <label class="checkbox-row"><input type="checkbox" id="imp-force" checked>导入后立即刷新（使旧端失效）</label>
      <span class="field__hint">仅含 access token 的凭据没有可轮换的 refresh token，会跳过刷新，其他端不受影响。</span>
    </div>`;
}

function instructions(card, account, move) {
  if (move) return mailLine(card.email);
  if (card) {
    const reauth = card.status === 'needs_relogin';
    return `<div class="banner banner--info"><div class="banner__body cell-note">
      <strong>${esc(card.email)}</strong><br>
      ${reauth ? '请确认原工作区。重新授权保留归属和有效期。' : '资料已保存并开始计时。请本人在授权页选对 Plus 或 Pro 工作区，确认后将直接绑定并查额。'}
      取消授权会保留原资料和截止时间。</div></div>`;
  }
  return account ? '<div class="banner banner--info"><div class="banner__body">重登成功后会作废原凭据和设备授权，请核对原账号和工作区。</div></div>' : '';
}

export function challengeHTML(flow) {
  const device = flow.method === 'device';
  const url = safeOAuthURL(device ? flow.verificationUrl : flow.authorizeUrl, flow.method);
  if (!url || (device && !flow.userCode) || (!device && flow.method !== 'pkce')) return '';
  return `${device ? `<div class="highlight-code highlight-code--wrap">
    <div><div class="field__hint">一次性设备码 · 与两步验证码不同</div>
      <div class="highlight-code__val highlight-code__val--code" data-sensitive>${esc(flow.userCode)}</div></div>
    ${button('login-copy', '复制设备码')}</div>` : ''}
    <div class="toolbar__group">
      <a class="btn btn--primary" id="login-open" target="_blank" rel="noopener noreferrer" href="${esc(url)}">${device ? '打开设备验证页' : '打开授权页'}</a>
      ${device ? '' : button('login-copy', '复制链接')}
    </div>
    <input type="text" class="input mono" aria-label="手动复制授权内容" id="login-manual" data-sensitive readonly hidden>
    ${device ? '<div class="field__hint">请本人输入上方设备码并确认登录，完成后这里会自动更新。</div>' :
      `<form class="field" id="account-login-submit" autocomplete="off">
        <label class="field__label" for="login-callback">登录后，粘贴最后跳转的完整地址</label>
        <input class="input mono" id="login-callback" data-sensitive autocomplete="off" autocapitalize="off" spellcheck="false"
          placeholder="http://localhost:1455/auth/callback?…" required aria-describedby="login-callback-hint">
        <div class="field__hint" id="login-callback-hint">本机页面可能无法打开。请从地址栏复制含 code 和 state 的完整地址，只在此处提交，切勿发给他人。</div>
        <div><button type="submit" class="btn btn--primary">提交完整地址</button></div>
      </form>`}`;
}

function requestID() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (v) => v.toString(16).padStart(2, '0')).join('');
}

const waiting = (flow) => flow?.status === 'pending' || flow?.status === 'starting';

// One controller per modal. Progress reads may be discarded, starts and
// submissions are reconciled by ID and never automatically replayed.
export function createAccountLogin({ openModal, closeModal, snapshot, refreshState, toast, onSaved }) {
  return function openLogin({ card, account, startMethod, move = false } = {}) {
    if (!snapshot()?.accountLoginFlows) {
      toast('服务端尚未支持新版授权，请升级并刷新页面。', 'error');
      return;
    }
    if (card && (!window.isSecureContext || window.location.protocol !== 'https:')) {
      toast('请通过 HTTPS 打开管理后台授权。', 'error');
      return;
    }
    if (move && !snapshot().pools?.length) {
      toast('还没有号池，请先在「号池」里新建一个。', 'error');
      return;
    }
    const title = move ? '转入号池' : card ? (card.status === 'needs_relogin' ? '重新授权独享账号' : '授权独享账号')
      : account ? `重新登录 · ${account.label}` : '添加号池账号';
    let flow, params, method, timer, controller, lookup, previous;
    let revision = 0, failures = 0, fileSeq = 0, fileReading = false;
    let busy = false, owned = false, disposed = false, paused = false, saved = false;
    let initialLabel = account?.label || '';
    let initialProxy = account?.proxyUrl || '';
    let initialProxyRev = account?.proxyRev || '';
    let initialDispatch = account?.dispatchMode === 'lease' ? 'lease' : account?.dispatchMode === 'share' ? 'share' : '';
    const snap = snapshot();
    const targetId = card?.id || account?.id || '';
    const trackedAccountId = card
      ? (snap?.exclusiveAccounts?.some((a) => a.id === card.id) ? card.id : '')
      : account
        ? (snap?.accounts?.some((a) => a.id === account.id) ? account.id : '')
        : '';
    openModal(title, `<div class="form-stack" id="account-login">
      ${instructions(card, account, move)}
      <div id="login-config" class="form-stack">
        ${move ? moveFields(snap.pools) : ''}${methodPicker(!card)}${card ? '' : poolFields(account)}
      </div>
      <div id="login-status" class="field__hint" role="status" hidden></div>
      <div id="login-stage" class="form-stack" hidden></div>
      <div id="account-login-error" class="form-error" role="alert" hidden></div>
    </div>`, button('login-close', '关闭') + button('login-start', actions.pkce, true), { accountId: trackedAccountId, onClose: dispose, onRemoved: move ? removed : undefined });
    if (move) bindMail(card.email);
    const root = document.querySelector('#account-login');
    const $ = (sel) => root.querySelector(sel);
    const config = $('#login-config'), stage = $('#login-stage'), status = $('#login-status'), error = $('#account-login-error');
    const startButton = document.querySelector('#login-start'), close = document.querySelector('#login-close');
    const active = () => !disposed && root.isConnected;
    const showError = (message = '') => { error.textContent = message; error.hidden = !message; };
    const announce = (message = '') => { status.textContent = message; status.hidden = !message; };
    const costInput = !account && !card ? $('input[name="cost"]') : null;
    const syncStartDisabled = () => { startButton.disabled = method === 'import' && fileReading; };
    close.onclick = closeModal;
    const select = bindMethods(root, (value, action) => {
      method = value;
      startButton.textContent = action;
      showError();
      if (!card) $('#login-import').hidden = method !== 'import';
      syncStartDisabled();
    });
    const modes = root.querySelectorAll('[data-dm]');
    for (const el of modes) el.onclick = () => {
      for (const other of modes) {
        other.classList.toggle('is-active', el === other);
        other.setAttribute('aria-pressed', String(el === other));
      }
    };
    const payloadInput = $('#imp-payload');
    if (payloadInput) payloadInput.oninput = () => {
      fileSeq++;
      fileReading = false;
      syncStartDisabled();
      showError();
    };
    const file = $('#imp-file');
    if (file) file.onchange = async () => {
      const seq = ++fileSeq;
      const selected = file.files[0];
      payloadInput.value = '';
      showError();
      if (!selected) {
        fileReading = false;
        syncStartDisabled();
        announce();
        return;
      }
      fileReading = true;
      syncStartDisabled();
      announce('正在读取凭据文件…');
      try {
        const text = await selected.text();
        if (!active() || seq !== fileSeq) return;
        fileReading = false;
        syncStartDisabled();
        announce();
        if (!busy) payloadInput.value = text;
      } catch {
        if (!active() || seq !== fileSeq) return;
        fileReading = false;
        syncStartDisabled();
        announce();
        showError('读取文件失败，请重新选择或粘贴 JSON。');
      }
    };
    // Take over only what someone else changed. Anything the operator has
    // typed into the other fields stays, whatever the refresh was for.
    function reloadAccountForm(latest) {
      if (move) {
        const pool = $('#move-pool');
        pool.innerHTML = poolOptions(latest?.pools, pool.value);
        params = null;
        return;
      }
      if (!account || !latest) return;
      const fresh = latest.accounts?.find((a) => a.id === targetId);
      if (!fresh) return;
      const label = fresh.label || '';
      const proxy = fresh.proxyUrl || '';
      const proxyRev = fresh.proxyRev || '';
      const dispatch = fresh.dispatchMode === 'lease' ? 'lease' : fresh.dispatchMode === 'share' ? 'share' : '';
      if (label !== initialLabel) $('#ob-label').value = initialLabel = label;
      // The address shown leaves out the proxy's own login.
      if (proxy !== initialProxy || proxyRev !== initialProxyRev) {
        $('#ob-proxy').value = initialProxy = proxy;
        initialProxyRev = proxyRev;
      }
      if (dispatch !== initialDispatch) {
        initialDispatch = dispatch;
        for (const el of modes) {
          const active = el.dataset.dm === (dispatch || 'share');
          el.classList.toggle('is-active', active);
          el.setAttribute('aria-pressed', String(active));
        }
      }
      params = null;
    }
    // The card goes when the move is done, and the list can know before the
    // progress is read. Whether it was this move decides what to say.
    function removed() {
      if (!busy && !flow && !lookup) return false;
      if (!busy && !controller) read(); // an answer that is on its way will do
      return true;
    }
    async function closeIfTargetDeleted() {
      if (!targetId) return false;
      try {
        await refreshState(false);
      } catch {
        return false;
      }
      if (!active()) return true;
      const latest = snapshot();
      const exists = card
        ? latest?.exclusiveAccounts?.some((a) => a.id === targetId)
        : latest?.accounts?.some((a) => a.id === targetId);
      if (latest && !exists) {
        closeModal();
        toast('账号已移除，已关闭相关窗口。');
        return true;
      }
      reloadAccountForm(latest);
      return false;
    }
    function options() {
      if (move) return { poolId: $('#move-pool').value, dispatchMode: $('[data-dm][aria-pressed="true"]').dataset.dm };
      if (card) return {};
      const label = $('#ob-label').value.trim();
      const proxyUrl = $('#ob-proxy').value.trim();
      const dispatchMode = $('[data-dm][aria-pressed="true"]').dataset.dm;
      if (account) {
        // Send only metadata the operator explicitly changed so concurrent
        // edits to unchanged fields are preserved by the server.
        return {
          label: label !== initialLabel ? label : '',
          proxyUrl: proxyUrl !== initialProxy ? proxyUrl : '',
          dispatchMode: !initialDispatch || dispatchMode !== initialDispatch ? dispatchMode : '',
          reauthAccountId: account.id,
        };
      }
      return { label, proxyUrl, dispatchMode, reauthAccountId: '' };
    }
    function stopReads() {
      revision++;
      clearTimeout(timer);
      controller?.abort();
      controller = null;
    }
    function lock(message) {
      stopReads();
      busy = true;
      paused = false;
      close.textContent = '返回列表';
      config.hidden = startButton.hidden = stage.hidden = true;
      stage.replaceChildren();
      showError();
      announce(message);
    }
    function ready(message = '') {
      stopReads();
      busy = owned = paused = false;
      failures = 0;
      flow = lookup = previous = params = null;
      stage.replaceChildren();
      config.hidden = startButton.hidden = false;
      stage.hidden = true;
      close.textContent = '关闭';
      announce();
      select(method);
      showError(message);
    }
    function schedule() {
      clearTimeout(timer);
      if (active() && !paused && !busy && (flow || lookup)) {
        timer = setTimeout(read, flow?.method === 'pkce' && flow.status === 'pending' ? 6000 : 2500);
      }
    }
    function pause(message, retry = true) {
      stopReads();
      paused = true;
      busy = false;
      close.textContent = '返回列表';
      announce('请先核对授权进度，勿重复提交。');
      stage.innerHTML = retry ? `<div>${button('login-read', '重新查询')}</div>` : '';
      stage.hidden = !retry;
      if (retry) $('#login-read').onclick = () => read();
      showError(message);
    }
    async function read(note = '') {
      if (!active() || busy || (!flow && !lookup)) return;
      stopReads();
      const seq = revision;
      const own = controller = new AbortController();
      const opts = { signal: own.signal, timeoutMs: 10000 };
      try {
        const result = lookup ? await api.lookupLogin(lookup, opts) : await api.loginProgress(flow.flowId, opts);
        if (!active() || seq !== revision) return;
        failures = 0;
        // Leave a callback the operator is typing untouched on ordinary polls.
        const visible = result.status !== 'pending' || !stage.hidden;
        if (!paused && !lookup && !note && visible && result.status === flow.status) { schedule(); return; }
        paused = false;
        // After target_changed the previous flow is over as well.
        if (previous && result.reason !== 'target_changed' && ['failed', 'cancelled', 'expired'].includes(result.status)) {
          ({ flow, owned } = previous);
          lookup = previous = null;
          return read('切换未完成，已重新查询原授权。');
        }
        if (lookup) owned = true;
        lookup = null;
        if (result.status !== 'starting') previous = null;
        update(result, note);
      } catch (err) {
        if (!active() || seq !== revision) return;
        if ([401, 403, 404].includes(err.status)) {
          pause('无法确认授权进度，请返回列表核对账号状态。', false);
        } else if (++failures >= 3 || paused || note) {
          pause('暂时无法查询进度，授权可能仍在继续。');
        } else schedule();
      } finally {
        if (controller === own) controller = null;
      }
    }
    function update(result, note = '') {
      busy = paused = false;
      if (result.status === 'completed') {
        flow = null;
        saved = true;
        const finish = () => onSaved(move ? { accountId: result.accountId, moved: true } : { card, accountId: result.accountId });
        const amount = amountOf(costInput);
        if (amount == null) finish();
        else recordAmount('cost', result.accountId, amount, toast).then(() => { if (active()) finish(); });
        return;
      }
      if (result.reason === 'not_moved') {
        flow = lookup = previous = null;
        closeModal();
        openModal('没有转入号池', `<div class="form-stack">${mailLine(card.email)}
          <div class="banner banner--warn" role="alert"><div class="banner__body">${esc(result.error)}</div></div></div>`,
        button('move-done', '关闭', true), { accountId: card.id });
        bindMail(card.email);
        document.querySelector('#move-done').onclick = closeModal;
        return;
      }
      if (!waiting(result) && result.status !== 'completing') {
        if (result.reason === 'check_result') { pause('保存结果待确认，请返回列表核对。', false); return; }
        if (result.reason === 'target_changed' && targetId) {
          flow = lookup = previous = null;
          lock('正在核对账号状态…');
          closeIfTargetDeleted().then((closed) => {
            if (!closed && active()) ready(result.error || '目标账号状态已变化，请核对后重试。');
          });
          return;
        }
        ready(result.error || (result.reason === 'replaced' ? '本次授权已被替换，请使用新页面。' : '本次授权已结束。'));
        return;
      }
      const same = result.flowId === flow?.flowId;
      flow = same ? { ...flow, ...result } : result;
      method = flow.method;
      showError(note);
      stage.hidden = true;
      stage.replaceChildren();
      close.textContent = '返回列表';
      if (flow.status === 'completing') {
        flow = result;
        announce('正在处理授权，可返回列表。完成后请核对账号状态。');
      } else if (flow.status === 'starting') {
        announce('正在准备授权…');
      } else {
        renderPending();
      }
      schedule();
    }
    function renderPending() {
      const other = method === 'device' ? 'pkce' : 'device';
      const html = challengeHTML(flow);
      const hasMaterial = Boolean(flow.userCode || flow.authorizeUrl || flow.verificationUrl);
      if (hasMaterial && !html) {
        // If cancellation is inconclusive, a subsequent progress read must
        // never merge the rejected material back into the dialog.
        flow = { flowId: flow.flowId, method, status: 'pending' };
        cancel('授权地址或设备码异常，已停止使用。');
        return;
      }
      const prefix = html ? '等待完成' : owned ? '未收到授权材料，可重新生成' : '当前会话已有授权，替换会使原页面失效';
      announce(`${prefix} · ${names[method]} · 最晚 ${fmtDateTime(flow.expiresAt)}`);
      close.textContent = owned ? '关闭并请求取消' : '返回列表';
      stage.hidden = false;
      stage.innerHTML = `${html}<div class="toolbar__group">
        ${button('login-switch', '改用' + names[other])}
        ${button('login-restart', html ? '重新生成' : '替换原授权')}
        ${button('login-cancel', card ? '取消授权' : '取消并修改设置')}</div>`;
      $('#login-switch').onclick = () => start(other);
      $('#login-restart').onclick = () => start(method);
      $('#login-cancel').onclick = () => cancel();
      if (!html) return;
      $('#login-copy').onclick = async (event) => {
        const btn = event.currentTarget;
        const value = method === 'device' ? flow.userCode : $('#login-open').href;
        const ok = await copyFrom(btn, value);
        if (!active() || !btn.isConnected || ok) return;
        const manual = $('#login-manual');
        manual.hidden = false;
        manual.value = value;
        manual.select();
        showError('无法自动复制，请手动复制选中的内容。');
      };
      const form = $('#account-login-submit');
      if (form) form.onsubmit = (event) => {
        event.preventDefault();
        const input = $('#login-callback');
        const url = input.value.trim();
        input.value = '';
        if (url) submit(url);
        else showError('请粘贴完整的本机回调地址。');
      };
    }
    async function start(next) {
      if (busy) return;
      params ??= options();
      const id = requestID();
      const body = { ...params, requestId: id, replaceFlowId: flow?.flowId || '' };
      lock(next === 'device' ? '正在获取设备码…' : '正在生成授权链接…');
      try {
        const result = move ? await api.startMoveToPool(card.id, { ...body, method: next }) : card
          ? await (next === 'device' ? api.authorizeExclusive : api.startExclusivePKCE)(card.id, body)
          : await (next === 'device' ? api.startDeviceLogin : api.startPKCE)(body);
        if (!active()) { if (waiting(result)) cancelOnClose(result.flowId); return; }
        if (!result.flowId || !result.status || result.method !== next) {
          if (result.flowId) cancelOnClose(result.flowId);
          pause('服务端版本不匹配，请刷新后核对列表。', false);
          return;
        }
        owned = true;
        update(result);
      } catch (err) {
        if (!active()) {
          if (!err.status) api.lookupLogin(id).then((r) => { if (waiting(r)) cancelOnClose(r.flowId); }).catch(() => {});
          return;
        }
        busy = false;
        if (err.flow && !flow) { owned = false; update(err.flow, err.message); return; }
        if (!err.status || (err.status >= 500 && !err.reason) || err.status < 400) {
          previous = flow && { flow, owned };
          lookup = id;
          return read('启动响应未确认，请核对进度。');
        }
        if ((err.status === 404 || (err.status === 409 && err.reason === 'target_changed')) && targetId) {
          flow = previous = null;
          if (await closeIfTargetDeleted()) return;
          // A flow being replaced was started before that change, so it cannot
          // finish either. Go back to the current settings.
          return ready(err.message);
        }
        if (flow) return read(err.message);
        ready(err.message);
      }
    }
    async function cancel(note = '') {
      if (busy || !flow) return;
      lock('正在取消授权…');
      try {
        const result = await api.cancelLogin(flow.flowId);
        if (!active()) return;
        if (result.status === 'cancelled') {
          if (result.reason === 'target_changed' && targetId) {
            flow = lookup = previous = null;
            if (await closeIfTargetDeleted()) return;
            ready(result.error || '目标账号状态已变化，请核对后重试。');
            return;
          }
          ready(note);
          announce('已取消本次授权，请关闭原授权页面。');
          return;
        }
      } catch { if (!active()) return; }
      busy = false;
      read('请核对授权进度，取消可能未生效。');
    }
    async function submit(callbackUrl) {
      if (busy || !flow) return;
      const body = { flowId: flow.flowId, callbackUrl };
      lock('正在提交授权，请勿重复操作…');
      try {
        const result = card ? await api.completeExclusivePKCE(card.id, body) : await api.completePKCE(body);
        if (!active()) return;
        if (card && result?.flowId === flow.flowId && ['completing', 'completed'].includes(result.status)) update(result);
        else if (result.ok && result.accountId) update({ status: 'completed', accountId: result.accountId });
        else { busy = false; read('请确认保存结果。'); }
      } catch (err) {
        if (!active()) return;
        busy = false;
        if (['invalid_callback', 'callback_mismatch'].includes(err.reason)) {
          update(flow, err.message);
          $('#login-callback')?.focus();
        } else read('已提交地址，正在核对处理结果。');
      }
    }
    async function importJSON() {
      if (fileReading) return;
      const payload = $('#imp-payload').value.trim();
      if (!payload) { showError('请填写或选择凭据 JSON。'); return; }
      await sendImport({ ...options(), clientBatchId: newBatchId(), forceRefresh: $('#imp-force').checked, payload });
    }
    // The server runs each batch ID once and answers a repeat with the stored
    // result, so the same request can be sent again after a lost reply.
    async function sendImport(request) {
      lock('正在导入，请勿重复操作…');
      let outcome, failure;
      try {
        outcome = importOutcome(await api.importAccounts(request, { timeoutMs: 120000 }));
      } catch (err) {
        failure = err;
        outcome = importOutcome(err);
      }
      if (!active() || failure?.status === 401) return;
      if (failure && failure.status >= 400 && failure.status < 500 && failure.status !== 408 && !(outcome?.items.length > 1)) {
        if ((failure.status === 404 || failure.status === 409) && targetId) {
          if (await closeIfTargetDeleted()) return;
        }
        ready(outcome?.items[0].detail || failure.message);
        return;
      }
      if (outcome) await showImport(outcome, request);
      else verifyImport(request);
    }
    // The connection was lost. Entries may already be saved, so the form stays
    // closed until the server's receipt is known.
    function verifyImport(request, now = false) {
      busy = false;
      paused = true;
      announce('导入结果待核对。部分凭据可能已经写入，请先查询结果，不要重复导入。');
      stage.hidden = false;
      stage.innerHTML = `<div class="field__hint">批次号 <span class="mono">${esc(request.clientBatchId)}</span></div>
        <div class="toolbar">${button('imp-verify', '查询导入结果', true)}${button('imp-resend', '重新提交同一批次')}</div>`;
      const verify = $('#imp-verify'), resend = $('#imp-resend');
      resend.hidden = true;
      verify.onclick = async () => {
        verify.disabled = resend.disabled = true;
        showError();
        try {
          const outcome = importOutcome(await api.getImportReceipt(request.clientBatchId));
          if (active()) await showImport(outcome, request);
        } catch (err) {
          if (!active()) return;
          verify.disabled = resend.disabled = false;
          if (err.status !== 404) { showError(err.message); return; }
          resend.hidden = false;
          showError('暂未查到这个批次，原请求可能仍在途中。可以稍后再查，或用同一批次号重新提交，服务端不会重复导入。');
        }
      };
      resend.onclick = () => sendImport(request);
      if (now) return verify.onclick();
      verify.focus();
    }
    const priced = new Set();
    let pricingImport = false;
    async function showImport(outcome, request) {
      const committed = outcome.items.filter((it) => it.status === 'committed');
      const priceRows = [];
      const pendingCosts = new Set();
      for (const it of committed) {
        if (!it.accountId || priced.has(it.accountId) || pendingCosts.has(it.accountId)) continue;
        pendingCosts.add(it.accountId);
        priceRows.push({ id: it.accountId, label: '第 ' + it.index + ' 行' });
      }
      if (costInput && outcome.settled && priceRows.length && outcome.items.length > 1) {
        busy = false;
        pricingImport = true;
        stage.hidden = false;
        close.hidden = true;
        announce(importSummary(outcome));
        stage.innerHTML = batchFields(priceRows, amountOf(costInput)) + '<div class="toolbar"><button class="btn" id="imp-skip-cost">跳过</button><button class="btn btn--primary" id="imp-save-cost">保存成本</button></div>';
        bindBatch(stage);
        const finish = async save => {
          if (busy) return;
          busy = true;
          showError();
          try {
            const items = save ? batchValues(stage, priceRows) : [];
            for (let i = 0; i < items.length; i += 200) {
              const batch = items.slice(i, i + 200);
              await api.saveFinance(batch);
              if (!active()) return;
              batch.forEach(it => priced.add(it.account));
            }
          } catch (err) {
            if (!active()) return;
            busy = false;
            showError(err.message);
            for (const el of stage.querySelectorAll('[data-cost]')) if (priced.has(el.dataset.cost)) { el.value = ''; el.disabled = true; }
            return;
          }
          pricingImport = false;
          close.hidden = false;
          priceRows.forEach(it => priced.add(it.id));
          if (active()) await showImport(outcome, request);
        };
        $('#imp-skip-cost').onclick = () => finish(false);
        $('#imp-save-cost').onclick = () => finish(true);
        return;
      }
      if (costInput && outcome.items.length === 1 && priceRows.length && amountOf(costInput) != null) {
        await recordAmount('cost', priceRows[0].id, amountOf(costInput), toast);
        if (!active()) return;
      }
      if (committed.length === outcome.items.length) {
        saved = true;
        await onSaved({ imported: committed });
        return;
      }
      await refreshState(true);
      if (!active()) return;
      busy = false;
      paused = true;
      const accounts = new Map((snapshot()?.accounts || []).map((a) => [a.id, a]));
      const labels = { committed: '已导入', failed: '失败', unknown: '未处理', interrupted: '待核对' };
      const tones = { committed: 'success', failed: 'danger' };
      const rows = outcome.items.map((it) => {
        const saved = accounts.get(it.accountId);
        return `<tr><td class="num">${it.index}</td>
          <td><span class="badge badge--${tones[it.status] || 'warn'}">${labels[it.status] || '处理中'}</span></td>
          <td>${esc(saved?.email || saved?.label || it.detail || it.accountId || '—')}</td></tr>`;
      });
      let left = '';
      if (outcome.settled) {
        // Offer a retry only if the remaining entries are certain.
        const indexes = outcome.items.filter((it) => ['failed', 'unknown'].includes(it.status)).map((it) => it.index);
        try { left = indexes.length ? keepEntries(request.payload, indexes, outcome.items.length) : ''; } catch { /* no retry */ }
      }
      announce(importSummary(outcome));
      stage.hidden = false;
      stage.innerHTML = `<div class="table-wrap import-results"><table>
          <thead><tr><th>序号</th><th>结果</th><th>账号 / 原因</th></tr></thead><tbody>${rows.join('')}</tbody></table></div>
        <div class="toolbar">${outcome.settled ? '' : button('imp-refresh', '刷新结果', true)}${left ? button('imp-retry', '仅保留未导入项并返回') : ''}</div>`;
      if (!outcome.settled) $('#imp-refresh').onclick = () => verifyImport(request, true);
      if (left) $('#imp-retry').onclick = () => {
        ready();
        payloadInput.value = left;
        payloadInput.focus();
      };
    }
    function cancelOnClose(id) {
      api.cancelLogin(id).catch((err) => {
        if (snapshot() && err.status !== 401) toast('取消未确认，请核对账号列表。', 'error');
      });
    }
    function dispose() {
      disposed = true;
      stopReads();
      document.removeEventListener('visibilitychange', foreground);
      if (owned && waiting(flow)) cancelOnClose(flow.flowId);
      if (lookup) api.lookupLogin(lookup).then((r) => { if (waiting(r)) cancelOnClose(r.flowId); }).catch(() => {});
      if (previous?.owned && waiting(previous.flow) && previous.flow !== flow) cancelOnClose(previous.flow.flowId);
      if (!saved && (card || flow || busy || pricingImport)) refreshState(true);
    }
    function foreground() {
      if (!document.hidden && !paused && !busy && (flow || lookup)) read();
    }
    document.addEventListener('visibilitychange', foreground);
    startButton.onclick = () => {
      if (Number.isNaN(amountOf(costInput))) { showError(invalidMoney); return; }
      if (!busy && !startButton.hidden) return method === 'import' ? importJSON() : start(method);
    };
    if (startMethod) { select(startMethod); start(startMethod); }
  };
}
