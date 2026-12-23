import { api, createLatestRequest } from './api.js';
import { copyText, esc } from './format.js';

const nameOf = d => d.name || d.deviceName || '设备';
const idOf = d => d.id || d.deviceId || d.key || '';

export function formatDeviceLabel(dev, allDevices = [], { dangerous = false } = {}) {
  const id = idOf(dev);
  const name = nameOf(dev);
  if (!dangerous && !allDevices.some(d => idOf(d) !== id && nameOf(d) === name)) return name;
  let length = 8;
  while (length < id.length && allDevices.some(d =>
    idOf(d) !== id && idOf(d).startsWith(id.slice(0, length)))) length++;
  const host = dev.hostname && dev.hostname !== name ? ` · ${dev.hostname}` : '';
  return `${name}${host} (${id.slice(0, length) || 'ID 未知'})`;
}

export function describeDeviceStatus(dev) {
  const revoked = dev.status === 'revoked' || dev.exclusiveDeliveryState === 'revoked';
  const connection = revoked ? '已吊销' : dev.hosting ? '托管已连接' :
    dev.online ? '最近 45 秒有联系，未托管' : '离线';
  const local = ({
    stopped_cleanup: '云端已停用，本机待清理', cleanup: '本机待清理',
    switching: '等待切换', conflict: '本机登录待核对', unconfirmed: '本机状态未确认',
    installed: dev.hosting ? '' : '托管连接中断',
  })[dev.localState] || '';
  const delivery = revoked ? '已吊销' : ({
    selected: '已选定，待同步', pending_sync: '已下发，待客户端确认',
    confirmed: dev.hosting ? '托管已确认' : '上次托管已确认，当前状态待核对',
  })[dev.exclusiveDeliveryState] || '';
  const label = revoked ? connection : [connection, local, delivery].filter(Boolean).join(' · ');
  return { label, connection, local, delivery, revoked, hosting: !revoked && !!dev.hosting };
}

export function renderDeviceCapacity(count, limit) {
  const text = `已登记 ${count} 台，上限 ${limit} 台${count > limit ? '，已超限' : ''}`;
  const meter = limit > 0 ? `<progress class="meter" aria-label="设备额度" aria-valuetext="${esc(text)}"
    max="${esc(limit)}" value="${Math.min(count, limit)}"></progress>` : '';
  return `<div class="quota-card__top"><span class="quota-card__label">设备${count > limit ? ' <span class="badge badge--warn">已超限</span>' : ''}</span>
    <span class="quota-card__num">${count}<span class="quota-card__of"> / ${esc(limit)}</span></span></div>${meter}`;
}

// Only copy the enrollment command shape produced by POST /api/codes.
// The code is entered separately, never interpolated into shell history.
function safeCommand(raw) {
  if (typeof raw !== 'string') return '';
  const match = raw.match(/^\.\/accts-agent -server '([^'\r\n]+)' -name '[^'\r\n]+' enroll$/);
  if (!match) return '';
  try {
    const url = new URL(match[1]);
    const host = url.hostname.replace(/\.$/, '');
    if (url.protocol !== 'https:' || url.username || url.password || url.search || url.hash ||
        /(^|\.)localhost$|^127\.|^0\.0\.0\.0$|^\[::(?:1|ffff:7f[\da-f]{2}:[\da-f]+)?\]$/i.test(host)) return '';
    return raw;
  } catch { return ''; }
}

// Supply the clock calibrated by /api/state. Mount in a stable, dedicated
// root, and call reset() on logout or when leaving the view.
export function createCliEnrollHelper({
  root, clock, admin = false, tenants = [], tenantId = '', request = api.createRegistrationCode,
  copy = copyText, onChange,
}) {
  const requests = createLatestRequest();
  let expanded = false, pending = false, receipt, timer, message = '';
  if (admin) tenantId = '';
  const remaining = () => receipt ? Math.ceil((receipt.deadline - clock.now()) / 1000) : 0;

  function clear() {
    requests.abort();
    clearTimeout(timer);
    pending = false;
    receipt = undefined;
    message = '';
  }
  function expired() {
    return receipt && (remaining() <= 0 || clock.inBand?.(receipt.deadline));
  }
  function expire() {
    clear();
    message = '注册码已到期或临近到期，请重新生成。';
  }
  function render() {
    if (expired()) expire();
    const selector = admin ? `<label>用户 <select data-tenant>
      <option value="">请选择用户</option>
      ${tenants.map(t => `<option value="${esc(t.id)}" ${t.id === tenantId ? 'selected' : ''}>${esc(t.name || t.id)}</option>`).join('')}
    </select></label>` : '';
    const result = receipt ? `<div class="cli-enroll__result">
      <p>注册码剩余 <span data-seconds>${remaining()}</span> 秒有效，请在登记时单独输入。</p>
      <code>${esc(receipt.code)}</code><button type="button" data-copy="code">复制注册码</button>
      ${receipt.command ? `<code>${esc(receipt.command)}</code>` : `<p>${esc(receipt.reason)}</p>`}
      <button type="button" data-copy="command" ${receipt.command ? '' : 'disabled'}>复制命令</button>
    </div>` : '';
    return `<section class="cli-enroll">
      <button type="button" data-toggle aria-expanded="${expanded}">命令行设备登记（高级）</button>
      ${expanded ? `<div>${selector}
        <button type="button" data-generate ${pending || (admin && !tenantId) ? 'disabled' : ''}>生成注册码</button>
        ${result}<p role="status">${esc(message)}</p></div>` : ''}
    </section>`;
  }
  function draw() {
    if (root) {
      const focus = root.ownerDocument.activeElement;
      const key = root.contains(focus) && ['toggle', 'generate', 'tenant'].find(k => k in focus.dataset);
      root.innerHTML = render();
      if (key) root.querySelector(`[data-${key}]`)?.focus();
    }
    onChange?.();
  }
  function tick() {
    if (!receipt) return;
    if (expired()) {
      expire();
      draw();
      return;
    }
    const label = root?.querySelector('[data-seconds]');
    if (label) label.textContent = remaining();
    timer = setTimeout(tick, Math.min(1000, receipt.deadline - clock.now()));
  }
  function setTenant(id) {
    clear();
    tenantId = admin && !tenants.some(t => t.id === id) ? '' : id;
    draw();
  }
  function toggle(open = !expanded) {
    if (!open) {
      clear();
      if (admin) tenantId = '';
    }
    expanded = open;
    draw();
  }
  function reset() {
    tenantId = '';
    toggle(false);
  }
  async function generate() {
    if (!expanded || pending || (admin && !tenantId)) return;
    clear();
    if (!clock || clock.uncertaintyMs?.() === Infinity) {
      message = '请先刷新状态，校准服务器时间。';
      draw();
      return;
    }
    const token = requests.next(tenantId);
    pending = true;
    message = '正在生成注册码…';
    draw();
    try {
      const data = await request(tenantId ? { tenantId } : {}, { signal: token.signal });
      if (!requests.isCurrent(token)) return;
      const deadline = Date.parse(data.expiresAt);
      if (!data.code || !Number.isFinite(deadline)) throw new Error('注册码或到期时间无效');
      receipt = { deadline, code: data.code, command: safeCommand(data.agentCommand),
        reason: data.agentCommandReason || '缺少外部 HTTPS 入口或地址指向本机，无法复制命令，请联系管理员。' };
      message = '';
      tick();
    } catch (error) {
      if (requests.isCurrent(token)) message = error.message || '生成失败';
    } finally {
      if (requests.isCurrent(token)) {
        pending = false;
        draw();
      }
    }
  }
  async function copyPart(key) {
    if (expired()) { tick(); return false; }
    if (!['code', 'command'].includes(key) || !receipt?.[key]) return false;
    const source = receipt;
    let ok = false;
    try { ok = await copy(source[key]); } catch { /* manual selection remains possible */ }
    if (receipt !== source) return false;
    if (expired()) { tick(); return false; }
    message = ok ? '已复制' : '复制失败，请手动选择并复制。';
    const live = root?.querySelector('[role="status"]');
    if (live) live.textContent = message;
    onChange?.();
    return ok;
  }
  root?.addEventListener('click', event => {
    const button = event.target.closest('button');
    if (!button) return;
    if (button.hasAttribute('data-toggle')) toggle();
    if (button.hasAttribute('data-generate')) generate();
    if (button.dataset.copy) copyPart(button.dataset.copy);
  });
  root?.addEventListener('change', event => {
    if (event.target.hasAttribute('data-tenant')) setTenant(event.target.value);
  });
  if (root) draw();
  return { toggle, close: () => toggle(false), reset, setTenant, generate, copyPart, render,
    get expanded() { return expanded; }, get pending() { return pending; } };
}
