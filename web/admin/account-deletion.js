import { api } from '../api.js';
import { esc, fmtDateTime, fmtPlan, fmtRemaining, setBusy } from '../format.js';
import { refresh } from '../motion.js';

const $ = (selector, root = document) => root.querySelector(selector);
const kinds = { share: '共享', lease: '单设备租用', exclusive: '独享' };
const grants = { active: '使用中', standby: '待命', returning: '归还中', revoked: '已收回', expired: '已到期' };
const cleanup = {
  not_sent: '未记录下发', unconfirmed: '未确认清理', awaiting_return: '等待归还',
  returned: '已收到清理回执', revoked: '设备已撤销，无法确认清理',
};
const revocation = {
  pending: ['等待撤销', 'neutral'], skipped: ['未请求撤销', 'neutral'], unavailable: ['无可撤销的登录', 'neutral'],
  retry: ['撤销重试中', 'warn'], failed: ['撤销未成功', 'danger'], accepted: ['撤销请求已被接受', 'success'],
};

function identity(p) {
  const note = p.label && p.email && p.label !== p.email ? ` · ${esc(p.label)}` : '';
  return `<div class="cell-main">${esc(p.email || p.label || p.id)}${note}</div>
    <span class="cell-sub">${esc([kinds[p.kind] || '号池账号', fmtPlan(p.planType), 'ID 尾号 ' + p.id.slice(-8)].filter(Boolean).join(' · '))}</span>`;
}

function consequence(user, kind) {
  const stops = user.devices.some(d => d.status === 'active' || d.status === 'returning');
  const effects = [];
  if (user.bound) {
    if (kind === 'exclusive') effects.push('移除独享卡');
    else if (user.accessMode === 'single') effects.push('固定账号将变为未指定');
    else effects.push('解除当前账号绑定');
  }
  if (stops) effects.push('停止此账号的托管');
  if (user.devices.some(d => d.status === 'standby')) effects.push('移除待命授权');
  return effects.join('，') || '等待原设备清理';
}

function deviceDetail(d, historical) {
  const seen = d.lastSeenAt ? `最近在线 ${fmtDateTime(d.lastSeenAt)}` : '无在线记录';
  const evidence = cleanup[d.cleanup] || '清理状态未知';
  return `<li><span>${esc(d.name || d.id)} · ${esc(grants[d.status] || '未知')}</span>
    <span class="cell-sub">${seen}${historical ? ` · ${esc(evidence)}` : ''}
    ${d.returnedAt ? fmtDateTime(d.returnedAt) : ''}</span></li>`;
}

function impact(p, historical = false) {
  const devices = p.users.flatMap(u => u.devices);
  const total = new Set(devices.map(d => d.id)).size;
  const standby = devices.filter(d => d.status === 'standby').length;
  const affected = `${p.users.length} 位用户 · ${total} 台设备${standby ? ` · ${standby} 条待命授权` : ''}`;
  return `<div class="deletion-impact">
    <h3>${historical ? '删除时的影响' : '影响范围'} · ${affected}</h3>
    ${p.users.map(u => `<div class="deletion-user">
      <strong>${esc(u.name || u.tenantId)}</strong>
      ${historical ? '' : `<span>${consequence(u, p.kind)}</span>`}
      ${u.devices.length ? `<ul>${u.devices.map(d => deviceDetail(d, historical)).join('')}</ul>` : ''}
    </div>`).join('')}
    ${p.pools.length ? `<p>移出账号池 · ${p.pools.map(pool => esc(pool.name)).join('、')}</p>` : ''}
    ${p.pools.filter(pool => pool.noAvailable).map(pool => `<p class="deletion-warning">${esc(pool.name)} 删除后暂无可用账号</p>`).join('')}
    ${p.pendingRequests.length ? `<p>结束换号申请 · ${p.pendingRequests.length} 条</p>` : ''}
    ${p.budgets.length ? `<p>单账号额度规则转为只读 · ${p.budgets.length} 条</p>` : ''}
  </div>`;
}

export function deletionPreview(p, { reason = '', revokeUpstream = true, orderAction = '', changed = false, now = Date.now() } = {}) {
  const stops = p.users.some(u => u.devices.some(d => ['active', 'returning'].includes(d.status)));
  return `<div class="form-stack deletion-preview">
    ${changed ? '<p class="form-error" role="alert">影响范围已变化。请查看最新预览，再次确认。</p>' : ''}
    <div>${identity(p)}</div>
    <p>此操作不可恢复。将从平台移除账号并清除登录资料，保留历史用量、授权和审计记录。不会注销 OpenAI 账号。重新添加将生成新记录，不继承原来的绑定和规则。</p>
    ${p.serviceEndsAt ? `<div class="deletion-warning">
      <p>独享服务期至 ${fmtDateTime(p.serviceEndsAt)} · ${fmtRemaining(p.serviceEndsAt, now)}</p>
      ${Date.parse(p.serviceEndsAt) > now ? '<p>服务尚未到期，删除会提前终止这张卡的服务。</p>' : ''}
      ${p.passwordViewedAt ? `<p>上次查看密码于 ${fmtDateTime(p.passwordViewedAt)}。已查看的密码无法收回，请更改密码并检查登录设备。</p>` : ''}
    </div>` : ''}
    ${impact(p)}
    ${p.order ? `<fieldset class="fieldset-plain field"><legend class="field__label">未到期的订单 · ${esc(p.order.name)}</legend>
      ${[['reissue', '补发新卡，保留剩余时间'], ['refund', p.order.renewalId ? '按剩余时间退款到用户余额，续费一起取消并全额退回' : '按剩余时间退款到用户余额'], ['none', p.order.renewalId ? '订单直接结束，马上换上续费的新账号' : '不处理，订单直接结束']].map(([id, text]) =>
        `<label class="checkbox-row"><input type="radio" name="deletion-order" value="${id}" ${id === orderAction ? 'checked' : ''}><span>${text}</span></label>`).join('')}</fieldset>` : ''}
    ${stops ? `<p class="deletion-warning">正在使用此账号的设备会停止托管，${p.order ? '换上新账号后自动继续' : '不会自动换号'}。离线设备需重新上线才能处理清理。</p>` : ''}
    ${p.logins ? `<p>${p.logins} 台电脑上有这个账号的登录。勾选下方的撤销选项后会一并撤销，不勾选时可能继续有效。</p>` : ''}
    ${p.mode === 'leased' ? '<p>租约立即关闭，无需等待电脑归还。设备上的新登录可能仍然有效。</p>' : ''}
    <div class="field">
      <label class="field__label" for="deletion-reason">删除原因（可选，仅管理员可见）</label>
      <input id="deletion-reason" type="text" class="input" maxlength="200" autocomplete="off"
        placeholder="最多 200 字，请勿填入凭据" value="${esc(reason)}">
    </div>
    ${p.revokeAvailable === false ? '<p class="muted">平台当前没有可撤销的登录。</p>' : `<div class="field">
      <label class="deletion-consent"><input id="deletion-revoke" type="checkbox" ${revokeUpstream ? 'checked' : ''}>同时请求 OpenAI 撤销平台保存的登录</label>
      <p class="field__hint">勾选后，撤销所需资料会单独加密保留，最长重试 24 小时。已有会话可能继续有效。
        ${p.accessExpiresAt ? `当前访问令牌到期时间为 ${fmtDateTime(p.accessExpiresAt)}。` : ''}</p>
    </div>`}
    <p class="form-error" id="deletion-error" role="alert" hidden></p>
  </div>`;
}

const day = (iso) => { const d = new Date(iso), y = d.getFullYear(); return `${y === new Date().getFullYear() ? '' : y + ' 年 '}${d.getMonth() + 1} 月 ${d.getDate()} 日`; };

// An account that went on in a pool. What was left of its service matters here,
// not what the removal did.
function moved(p) {
  const user = p.users.find(u => u.tenantId === p.ownerId);
  return `<p>转入 · ${esc(p.movedTo.poolName)}</p>
    ${user ? `<p>用户 · ${esc(user.name || user.tenantId)}</p>` : ''}
    ${p.serviceEndsAt ? `<p>服务期 · ${p.serviceStartedAt ? day(p.serviceStartedAt) + ' 至 ' : '到 '}${day(p.serviceEndsAt)}</p>` : ''}
    ${['retry', 'failed'].includes(p.revokeStatus) ? '<p class="deletion-warning">以前的登录还没有撤销。在 ChatGPT 设置里退出所有设备后，要在号池里重新登录这个账号。</p>' : ''}`;
}

function actorName(actor, tenants) {
  if (actor === 'platform' || actor === 'platform_key') return '管理密钥';
  // 0.5.2 recorded platform:, later versions record admin:.
  if (/^(admin|platform):/.test(actor)) {
    const id = actor.slice(actor.indexOf(':') + 1);
    return tenants.find(t => t.id === id)?.name || `管理员 · ${id}`;
  }
  return actor || '管理员';
}

const pageSize = 25;

export function deletionHistory(page, offset, tenants, attentionOnly = false) {
  const next = offset + page.records.length;
  return `<section class="panel deletion-history">
    <div class="panel__head">
      <h2 class="panel__title">${attentionOnly ? '撤销未成功' : '已删除账号'} · ${page.total}</h2>
      <div class="toolbar">
        ${attentionOnly || page.attention ? `<button type="button" class="btn btn--sm" data-deletion-filter="${attentionOnly ? 'all' : 'attention'}">${attentionOnly ? '查看全部' : `撤销未成功 (${page.attention})`}</button>` : ''}
        <button type="button" class="btn btn--sm" data-deletion-offset="${offset}">刷新记录</button>
      </div>
    </div>
    ${page.records.length ? page.records.map(p => {
      const [label, tone] = p.movedTo && !['retry', 'failed'].includes(p.revokeStatus) ? ['已转入号池', 'neutral'] : revocation[p.revokeStatus] || ['状态未知', 'neutral'];
      return `<details data-deletion-id="${esc(p.id)}">
        <summary><span>${identity(p)}</span>
          <span>${fmtDateTime(p.deletedAt)}<span class="cell-sub">${esc(actorName(p.actor, tenants))}</span></span>
          <span class="badge badge--${tone}">${label}</span></summary>
        <div class="deletion-detail">${p.movedTo ? moved(p) : `
          <p>原因 · ${esc(p.reason || '未填写')}</p>
          ${['retry','failed'].includes(p.revokeStatus) ? '<p class="deletion-warning">请在 ChatGPT 设置中检查会话并退出所有设备。</p>' : ''}
          ${impact(p, true)}
          <p class="muted">设备回执仅表示客户端报告了清理，无法确认已打开的会话失效。</p>`}
        </div>
      </details>`;
    }).join('') : `<div class="empty">${attentionOnly ? '没有需要处理的撤销记录' : '暂无已删除账号'}</div>`}
    ${page.total > pageSize ? `<div class="deletion-pages">
      <button type="button" class="btn btn--sm" data-deletion-offset="${Math.max(0, offset - pageSize)}" ${offset ? '' : 'disabled'}>上一页</button>
      <span>${offset + 1}–${next} / ${page.total}</span>
      <button type="button" class="btn btn--sm" data-deletion-offset="${next}" ${next >= page.total ? 'disabled' : ''}>下一页</button>
    </div>` : ''}
  </section>`;
}

export function createDeletionAdmin({ snapshot, openModal, closeModal, setModalLocked, toast, refreshState }) {
  const cancel = '<button type="button" class="btn" id="deletion-cancel">取消</button>';
  async function open(id, options = {}) {
    openModal('删除账号', '<p id="deletion-loading" role="status">正在核对影响范围…</p>', cancel, { accountId: id });
    const loading = $('#deletion-loading');
    $('#deletion-cancel').onclick = closeModal;
    let preview;
    try {
      preview = await api.previewAccountDeletion(id);
    } catch (error) {
      if (!loading.isConnected) return;
      loading.textContent = error.message || '读取失败，请重试';
      return;
    }
    if (!loading.isConnected) return;
    if (preview.deletedAt) {
      closeModal();
      toast('该账号已删除，可在「已删除」中查看记录。');
      await refreshState(true);
      return;
    }
    openModal('删除账号', deletionPreview(preview, { ...options, now: Date.parse(snapshot()?.serverTime) || Date.now() }),
      cancel + '<button type="button" class="btn btn--danger" id="deletion-confirm">确认删除</button>', { accountId: id });
    const submit = $('#deletion-confirm');
    const back = $('#deletion-cancel');
    const reason = $('#deletion-reason');
    const revoke = $('#deletion-revoke');
    const errorBox = $('#deletion-error');
    back.onclick = closeModal;
    back.focus();
    function busy(value) {
      setModalLocked(value);
      back.disabled = reason.disabled = value;
      if (revoke) revoke.disabled = value;
      setBusy(submit, value, '正在删除…');
    }
    submit.onclick = async () => {
      if (submit.disabled || !submit.isConnected) return;
      const data = { reason: reason.value.trim(), revokeUpstream: revoke?.checked ?? options.revokeUpstream ?? true };
      errorBox.hidden = true;
      if (preview.order) {
        data.orderAction = document.querySelector('[name="deletion-order"]:checked')?.value;
        if (!data.orderAction) {
          errorBox.textContent = '请选择如何处理未到期的订单';
          errorBox.hidden = false;
          return;
        }
      }
      busy(true);
      let result;
      try {
        result = await api.confirmAccountDeletion(id, { ...data, impactVersion: preview.impactVersion });
      } catch (error) {
        if (!submit.isConnected) return;
        busy(false);
        if (error.status === 409) return open(id, { ...data, changed: true });
        errorBox.textContent = error.message || '未能确认删除结果，请刷新后核对';
        errorBox.hidden = false;
        return;
      }
      if (!submit.isConnected) return;
      busy(false);
      closeModal();
      toast(`账号已删除 · ${revocation[result.revokeStatus]?.[0] || '请查看删除记录'}`, 'success');
      await refreshState(true);
    };
  }

  async function history(slot, attentionOnly, offset) {
    const attentionChanged = slot.lastAttention !== undefined && slot.lastAttention !== attentionOnly;
    if (offset === undefined) {
      offset = attentionChanged ? 0 : (slot.targetOffset ?? Number(slot.dataset.offset || 0));
    }
    slot.lastAttention = attentionOnly;
    slot.targetOffset = offset;
    const key = `${attentionOnly}:${offset}`;
    if (slot.pending?.key === key) return;
    const request = { key };
    slot.pending = request;
    slot.ariaBusy = 'true';
    if (!slot.firstElementChild) slot.innerHTML = '<p class="muted is-late" role="status">正在读取删除记录…</p>';
    try {
      const page = await api.accountDeletions({ offset, limit: pageSize, attention: attentionOnly });
      if (!slot.isConnected || slot.hidden || slot.pending !== request) return;
      if (offset && !page.records.length) return history(slot, attentionOnly, 0);
      const html = deletionHistory(page, offset, snapshot().tenants, attentionOnly);
      slot.dataset.offset = offset;
      if (slot.lastRender === html) return;
      const expanded = new Set(Array.from(slot.querySelectorAll('details[open]'), el => el.dataset.deletionId));
      slot.innerHTML = html;
      slot.lastRender = html;
      refresh(slot);
      for (const el of slot.querySelectorAll('details')) el.open = expanded.has(el.dataset.deletionId);
    } catch (error) {
      if (!slot.isConnected || slot.hidden || slot.pending !== request) return;
      slot.lastRender = null;
      slot.innerHTML = `<div class="banner" role="alert">${esc(error.message || '无法加载删除记录')}
        <button type="button" class="btn btn--sm" data-deletion-offset="${offset}">重试</button></div>`;
    } finally {
      if (slot.pending === request) {
        slot.pending = null;
        slot.ariaBusy = 'false';
      }
    }
  }
  function reset(slot) {
    if (!slot) return;
    slot.dataset.offset = '0';
    slot.targetOffset = 0;
  }
  return { open, history, reset };
}
