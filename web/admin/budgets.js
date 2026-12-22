import { api } from '../api.js';
import { esc, fmtExactInt, setBusy } from '../format.js';
import { apiEquivalent, budgetTime, currentBudget, plans, periods, renderBudget, ruleLabel } from '../budgets.js';

const $ = (sel, root = document) => root.querySelector(sel);
const option = (id, label) => `<option value="${esc(id)}">${esc(label)}</option>`;
const tenantLabel = t => t.username ? `${t.name} · ${t.username}` : t.name;
const accountLabel = a => a.email && a.label && a.label !== a.email ? `${a.email} · ${a.label}` : a.email || a.label;

// Keep the value exact at one basis point. An empty field must never become a
// zero allocation, since an enforced zero stops delivery.
export function basisPoints(value) {
  const raw = String(value).trim();
  if (!/^\d+(?:\.\d{1,2})?$/.test(raw)) throw new Error('分配比例最多保留两位小数');
  const [whole, decimal = ''] = raw.split('.');
  const n = Number(whole) * 100 + Number(decimal.padEnd(2, '0'));
  if (n > 1000000) throw new Error('分配比例不能超过 10,000%');
  return n;
}

function amount(value, label) {
  const raw = String(value).trim();
  if (!/^\d+$/.test(raw) || Number(raw) > 1e15) throw new Error(`${label}请填写 0 到 10¹⁵ 之间的整数`);
  return Number(raw);
}

// Strict allow-list, never echo response-only identity or accounting fields.
export function budgetPayload(values, current) {
  if (!values.tenantId || !values.targetId) throw new Error('请选择用户和适用范围');
  const plan = values.mode === 'plan';
  let extra;
  if (current?.source === 'codexradar') {
    const raw = String(values.extra).trim();
    if (!/^\d+(?:\.\d{1,6})?$/.test(raw)) throw new Error('API 等价美元最多保留六位小数');
    const [usd, fraction = ''] = raw.split('.');
    extra = amount(usd + fraction.padEnd(6, '0'), '本期补额');
  } else {
    extra = amount(values.extra, '本期补额');
  }
  const reason = values.reason.trim();
  if (current?.status === 'frozen' && values.state === 'enforce' && !reason) throw new Error('请填写重新核准本期剩余额度的原因');
  if (extra !== (current?.extra || 0) && !reason) throw new Error('调整本期补额时，请填写变更原因');
  if ([...reason].length > 200) throw new Error('变更原因最多 200 字');
  return {
    tenantId: values.tenantId, scope: values.scope, targetId: values.targetId,
    state: values.state, version: current?.version || 0, mode: values.mode,
    period: plan ? 'week' : values.period, tokens: plan ? 0 : amount(values.tokens, 'Token 上限'),
    plan: plan ? values.plan : '', basisPoints: plan ? basisPoints(values.percent) : 0,
    extra, reason,
  };
}

export function sourceSummary(sources = []) {
  if (!sources?.length) return '<p class="budget-notice">未提供套餐基准，请刷新核对。</p>';
  const rows = sources.map(s => {
    const q = s.radar;
    const diff = s.localMicroUsd && q?.microUsd ? Math.abs(s.localMicroUsd - q.microUsd) * 100 / q.microUsd : null;
    const why = { insufficient: '本地样本不足', deviation: '偏差超过 15%', unpriced: '缺少可比价表',
      expired: '公开读数已过期', validated: '本地测算通过' }[s.reason] || '暂无有效读数';
    const source = s.source === 'codexradar' ? 'CodexRadar' : s.source === 'local' ? '本地测算' : '暂不可用';
    return `<div class="budget-source">
      <div class="budget-line"><strong>${esc(plans[s.plan]?.label || '')}</strong>
        <span class="badge badge--${s.source === 'pending' ? 'warn' : 'brand'}">${source}</span></div>
      <div class="budget-balance">${s.source === 'codexradar' && q ? apiEquivalent(q.microUsd) :
        s.source === 'local' ? fmtExactInt(s.capacity) + ' 加权单位' : '—'}</div>
      <div class="cell-sub">${s.version ? '基准版本 ' + esc(s.version) : '无版本信息'} · ${hasBaseline(sources, s.plan) ? '可用' : '无可用基准'}</div>
      <div class="cell-sub">${why}${diff === null ? '' : ' · 相差 ' + diff.toFixed(2) + '%'}</div>
      <div class="cell-sub">本地折算 ${s.localMicroUsd ? apiEquivalent(s.localMicroUsd) : '—'}</div>
      <div class="cell-sub">公开估算 ${q ? apiEquivalent(q.microUsd) : '—'}</div>
      ${q ? `<div class="cell-sub">${fmtExactInt(q.samples)} 台设备 · 价表 v${esc(String(q.priceVersion))}</div>
      <div class="cell-sub">${budgetTime(q.updatedAt)}</div>` : ''}
    </div>`;
  });
  return `<div class="budget-sources num">${rows.join('')}</div>
    <p class="field__hint">适用于新周期。<a href="https://codexradar.com/#overview-quota" target="_blank" rel="noopener noreferrer">CodexRadar 周额度估算 ↗</a> 按 API 等价美元展示，仅用于计量。已有周期保持原基准。</p>`;
}

export function radarFailure(err, sources = []) {
  const cached = sources.filter(s => s.radar);
  const message = err.code === 'price_version_conflict' && err.details
    ? `周额度要求价表 v${err.details.required}，公开价表为 v${err.details.public}。`
    : err.message;
  return message + (cached.length ? ' 已保留原读数，请核对版本和时间。' : ' 暂无缓存读数。');
}

export function reviewBasis(rule) {
  const reasons = { missing_price: '缺少价格', missing_weight: '缺少权重', missing_baseline: '缺少基准',
    overflow: '金额超出范围', erased: '历史用量已清除', incomplete_window: '核算窗口不完整', incomplete_usage: '用量记录不完整', unknown: '原因未记录' };
  const reason = rule.unknownReason || rule.reviewReason;
  const used = rule.source === 'codexradar' ? apiEquivalent(rule.used) : fmtExactInt(rule.used) + ' 加权单位';
  const lines = (rule.unmetered || []).map(m => `<li>${esc(m.model || '未知模型')} · ${esc(m.serviceTier || '未知档位')} · ${fmtExactInt(m.tokens)} Token · ${esc(reasons[m.reason] || m.reason)}</li>`);
  return `<p>版本 ${esc(rule.version)} · ${esc(reasons[reason] || reason || '待核对')} · 已计量 ${used}</p>` +
    (lines.length ? `<ul aria-label="未计量明细">${lines.join('')}</ul>` : '<p>暂无可核对的逐项明细。</p>');
}

export function calibrationSummary(c, published = false, contributions = [], accounts = []) {
  if (!c) return '<span class="muted">尚未发布本地测算。已有有效公开读数的档位可直接使用。</span>';
  const valid = c.ready && c.capacity > 0;
  const title = c.capacity > 0 ? `1 份 Plus ≈ ${fmtExactInt(c.capacity)} 加权单位 / 周` : '基准待测';
  const weight = n => n > 0 ? (n / 1e6).toLocaleString('zh-CN', { maximumFractionDigits: 6 }) : '待测';
  const rows = [
    `${fmtExactInt(c.samples)} 个合格样本`,
    c.accounts ? `${fmtExactInt(c.accounts)} 个账号` : '',
    c.validationSamples ? `${fmtExactInt(c.validationSamples)} 个验证样本` : '',
    valid || c.validationSamples ? `验证误差 ${(Number(c.error) * 100).toFixed(1)}%` : '',
  ];
  return `<div class="budget-line"><strong>${title}</strong>
    <span class="badge badge--${valid ? 'success' : 'warn'}">${valid ? published ? '已发布' : '可发布' : '样本待验证'}</span></div>
    <div class="cell-sub">${rows.filter(Boolean).join(' · ')}</div>
    ${contributions.length ? `<ul aria-label="账号样本贡献">${contributions.map(d => {
      const account = accounts.find(a => a.id === d.accountId);
      return `<li>${account ? esc(accountLabel(account)) + ' · ' : ''}${esc(d.accountId)} · ${fmtExactInt(d.samples)} 个合格周样本${d.reason ? ' · ' + esc(d.reason) : ''}</li>`;
    }).join('')}</ul>` : ''}
    ${c.fromAt && c.toAt ? `<div class="cell-sub">采样时间 ${budgetTime(c.fromAt)} 至 ${budgetTime(c.toAt)}（北京时间）</div>` : ''}
    ${c.minCapacity && c.maxCapacity ? `<div class="cell-sub">训练样本每周估计范围 ${fmtExactInt(c.minCapacity)} 至 ${fmtExactInt(c.maxCapacity)} 加权单位</div>` : ''}
    ${c.reason ? `<p>${esc(c.reason)}</p>` : ''}
    ${c.version ? `<div class="cell-sub">版本 ${esc(c.version)}</div>` : ''}
    ${c.weights?.length ? `<details><summary>适用模型和计量权重</summary>
      <p>每个 Token 对应的加权单位。缺少权重的用量需要复核。</p>
      ${c.weights.map(w => `<div class="cell-main">${esc(w.model)} · ${w.serviceTier === 'standard' ? '标准' : esc(w.serviceTier)}</div>
        <div class="cell-sub num">净输入 ${weight(w.input)} · 缓存读 ${weight(w.cached)} · 缓存写 ${weight(w.cacheWrite)} · 输出 ${weight(w.output)}</div>`).join('')}</details>` : ''}`;
}

const page = `<section class="panel" id="budget-list">
  <div class="panel__head">
    <div><h2 class="panel__title">A 模式额度规则</h2><p class="panel__sub">同一用户的设备共用余额，换号不重置。时间均为北京时间。</p></div>
    <div class="row-actions">
      <select class="select select--sm" id="budget-filter" aria-label="按用户筛选"></select>
      <button type="button" class="btn btn--sm" id="budget-log">操作记录</button>
    </div>
  </div>
  <div id="budget-disabled" class="budget-notice" hidden>用量采集已暂停，执行前请先恢复采集。</div>
  <div id="budget-startup"></div>
  <div id="budget-rows"><div class="usage-loading">读取额度中…</div></div>
</section>
<section class="panel">
  <div class="panel__head">
    <div><h2 class="panel__title">套餐周额度基准</h2>
      <p class="panel__sub">本地按 Plus 的 1、10、20、50 倍估算。样本不足或偏差超过 15% 时，采用该档 CodexRadar 周额度。</p></div>
    <div class="row-actions">
      <button type="button" class="btn btn--sm" id="budget-radar">刷新公开数据</button>
      <button type="button" class="btn btn--sm" id="budget-calibrate">测算本地 Plus</button>
    </div>
  </div>
  <div class="panel__body budget-summary" id="budget-baseline"></div>
</section>`;

export function createBudgetAdmin(ui) {
  const { workspace, openModal, setModalLocked, toast, refreshState, openAudit } = ui;
  let request, result, snap, expiry;

  function reset() {
    clearTimeout(expiry);
    request?.abort();
    request = result = snap = null;
  }

  function draw() {
    const filter = $('#budget-filter');
    const selected = filter.value;
    const tenants = new Map(snap.tenants.map(t => [t.id, tenantLabel(t)]));
    // Exclusive users have no pool budgets; list one only for its old rules.
    const choices = snap.tenants.filter(t => t.userKind !== 'exclusive' || (result.budgets || []).some(b => b.tenantId === t.id));
    const opts = [option('', '全部用户'), ...choices.map(t => option(t.id, tenantLabel(t)))].join('');
    if (filter.innerHTML !== opts) {
      filter.innerHTML = opts;
      filter.value = choices.some(t => t.id === selected) ? selected : '';
    }
    const rows = (result.budgets || []).filter(b => !filter.value || b.tenantId === filter.value);
    clearTimeout(expiry);
    const now = ui.clock.now();
    let next = Infinity;
    for (const b of rows) {
      for (const deadline of [b.resetAt, b.checkedAt && b.checkedAt + 60, b.nextCheckAt]) {
        if (deadline * 1000 > now) next = Math.min(next, deadline * 1000 - now);
      }
    }
    if (Number.isFinite(next)) expiry = setTimeout(() => {
      if (result && $('#budget-list')) ui.preserveView(draw);
    }, Math.min(Math.ceil(next), 2147483647));
    $('#budget-startup').innerHTML = (result.failedStarts || []).filter(f => !filter.value || f.tenantId === filter.value)
      .map(f => `<div class="budget-notice">${esc(tenants.get(f.tenantId) || '')} · ${esc(f.name)} · ${budgetTime(f.firstAt)} 首次采集超时
        <button type="button" class="btn btn--sm" data-retry-start="${esc(f.deviceId)}">允许重试</button></div>`).join('');
    $('#budget-disabled').hidden = result.enabled !== false;
    $('#budget-disabled').textContent = result.available === false
      ? '用量库打开失败，暂时无法核对或执行额度。请查看服务端日志。' : '用量采集已停用，执行前请先恢复采集。';
    $('#budget-rows').innerHTML = rows.length
      ? rows.map(b => {
        if (b.resetAt && b.resetAt * 1000 <= now && b.state !== 'off') {
          return `<div class="budget-notice">${esc(tenants.get(b.tenantId))} · ${esc(b.name)} 本期已结束，请刷新核对新周期。</div>`;
        }
        return renderBudget(currentBudget(b, ui.clock), { tenant: tenants.get(b.tenantId), edit: true, clock: ui.clock }) +
          (b.state === 'enforce' && b.next?.mode === 'plan' && !hasBaseline(result.planSources, b.next.plan)
            ? '<p class="budget-notice">下期预约当前缺少可用基准，结转时将重新检查。</p>' : '');
      }).join('')
      : `<div class="empty"><h3 class="empty__title">还没有个人额度规则</h3>
        <p class="empty__desc">可为一个用户设置整个号池或单个共享账号的上限。</p>
        <button type="button" class="btn btn--sm" data-budget-new>设置额度</button></div>`;
    const baseline = $('#budget-baseline');
    const expanded = $('details', baseline)?.open;
    baseline.innerHTML = sourceSummary(result.planSources) + calibrationSummary(result.calibration, true);
    if (expanded && $('details', baseline)) $('details', baseline).open = true;
  }

  async function render(snapshot) {
    if (snapshot.role !== 'platform') return;
    snap = snapshot;
    if (!$('#budget-list')) {
      workspace.innerHTML = page;
      $('#budget-filter').addEventListener('change', () => result && draw());
      $('#budget-log').addEventListener('click', openAudit);
      $('#budget-startup').addEventListener('click', e => {
        const id = e.target.closest('[data-retry-start]')?.dataset.retryStart;
        const failed = result?.failedStarts?.find(f => f.deviceId === id);
        if (!failed) return;
        ui.openConfirmDialog({
          title: '允许重新启动采集', confirmLabel: '允许重试', danger: false, lockPending: true,
          message: `请确认设备「${failed.name}」已恢复网络和用量采集。下次启用托管时允许重新验证 3 分钟，个人余额保持不变。`,
          async onConfirm() {
            await api.retryBudgetStartup(id, failed.firstAt);
            return '已允许重试，请在该设备重新开启托管';
          },
        });
      });
      $('#budget-radar').addEventListener('click', async e => {
        const button = e.currentTarget;
        setBusy(button, true, '刷新中…');
        try {
          await api.refreshBudgetRadar();
          if (button.isConnected) {
            request?.abort();
            request = null;
            await render(snap);
            toast('已刷新 CodexRadar 周额度', 'success');
          }
        } catch (err) {
          if (!button.isConnected) return;
          toast(radarFailure(err, result?.planSources), 'error');
        } finally {
          setBusy(button, false);
        }
      });
      $('#budget-calibrate').addEventListener('click', () => calibrate(snap, result?.accountIds || []));
      $('#budget-rows').addEventListener('click', e => {
        if (e.target.closest('[data-budget-new]')) edit(snap);
        const review = e.target.closest('[data-review-remaining]');
        if (review) reviewRemaining(result.budgets.find(b => b.id === review.dataset.reviewRemaining));
        const btn = e.target.closest('[data-budget-edit]');
        if (btn) edit(snap, result.budgets.find(b => b.id === btn.dataset.budgetEdit));
      });
    }
    if (request) return;
    const controller = request = new AbortController();
    try {
      const data = await api.budgets('', { signal: controller.signal });
      if (controller.signal.aborted) return;
      result = data;
      ui.preserveView(draw);
    } catch (err) {
      if (controller.signal.aborted || err.status === 401) return;
      result = null;
      $('#budget-startup').replaceChildren();
      $('#budget-rows').innerHTML = `<div class="usage-section-error">${esc(err.message)}，请刷新重试。</div>`;
      $('#budget-baseline').replaceChildren();
    } finally {
      if (request === controller) request = null;
    }
  }

  function saved(message) {
    request?.abort();
    request = null;
    setModalLocked(false);
    toast(message, 'success');
    refreshState();
  }

  async function edit(snapshot, initial = {}) {
    if (snapshot.role !== 'platform') return;
    const tenantId = initial.tenantId || $('#budget-filter')?.value || '';
    openModal('A 模式个人额度', '<div class="usage-loading" id="budget-loading">读取当前规则…</div>');
    const slot = $('#budget-loading');
    try {
      // Also used from a tenant, pool or account row, without opening the tab.
      const data = await api.budgets('');
      if (!slot.isConnected) return;
      openEditor(ui, snapshot, data, { ...initial, tenantId }, saved);
    } catch (err) {
      if (slot.isConnected) slot.textContent = err.message;
    }
  }

  async function reviewRemaining(initial) {
    if (!initial || snap.role !== 'platform') return;
    const tenant = snap.tenants.find(t => t.id === initial.tenantId);
    const name = tenant ? tenantLabel(tenant) : initial.tenantId;
    const latest = async () => {
      const data = await api.budgetReview(initial.tenantId, initial.id);
      return data.budgets.find(b => b.id === initial.id && b.tenantId === initial.tenantId && b.scope === initial.scope &&
        b.targetId === initial.targetId && b.state === 'enforce' && b.mode === 'plan' && b.status === 'pending' &&
        b.resetAt === initial.resetAt && (!b.resetAt || b.resetAt * 1000 > ui.clock.now()));
    };
    openModal('核准本周剩余 Token', '<div id="review-loading">读取核准依据…</div>');
    const loading = $('#review-loading');
    let rule;
    try {
      rule = await latest();
    } catch (err) {
      if (loading.isConnected) loading.textContent = err.message;
      return;
    }
    if (!loading.isConnected) return;
    if (!rule) {
      loading.textContent = '规则或周期已变化，请刷新后核对。';
      return;
    }
    const form = modalSteps(ui, {
      title: '核准本周剩余 Token', previewLabel: '预览影响', saveLabel: '确认核准',
      body: `<strong>${esc(name)} · ${esc(rule.name)}</strong>
        <div id="review-basis">${reviewBasis(rule)}</div>
        <p>本周套餐用量无法完整核对。请先复核历史用量，再填写从现在到周一零点允许使用的 Token 总量。原补额不再另计，下周按原计划执行。</p>
        <label class="field">本周剩余 Token<input class="input" name="tokens" inputmode="numeric"></label>
        <label class="field">复核原因<input class="input" name="reason" maxlength="200"></label>`,
      async conflict() {
        const updated = await latest();
        if (!form.isConnected) return '';
        rule = updated;
        $('#review-basis', form).innerHTML = rule ? reviewBasis(rule) : '规则已变化，不能继续核准。';
        return rule ? '已更新核准依据，草稿已保留，请重新预览。' : '请关闭后刷新列表。';
      },
      read(form) {
        if (!rule || rule.resetAt && rule.resetAt * 1000 <= ui.clock.now()) throw new Error('核准依据已失效，请刷新。');
        const reason = form.elements.reason.value.trim();
        if (!reason) throw new Error('请填写复核原因');
        const { tenantId, scope, targetId, version } = rule;
        return { tenantId, scope, targetId, version, reason, state: 'enforce', mode: 'tokens', period: 'week',
          tokens: amount(form.elements.tokens.value, '本周剩余 Token'), reviewRemaining: true };
      },
      async preview(input) {
        const res = await api.saveBudget({ ...input, preview: true });
        return { html: renderBudget(res.budget, { tenant: name, name: rule.name, preview: true }) +
          `<p>影响 ${fmtExactInt(res.affectedDevices)} 台设备。${esc(res.message)}</p>`, confirmed: true };
      },
      async commit(input, _, token) {
        await api.saveBudget(input);
        if (ui.dialogs.isCurrent(token)) saved('已核准本周剩余 Token');
      },
    });
  }

  function calibrate(snapshot, selected) {
    if (snapshot.role !== 'platform') return;
    const accounts = snapshot.accounts.filter(a => a.planType?.trim().toLowerCase() === 'plus');
    if (!accounts.length) {
      openModal('测算 Plus 周额度', '<p>尚未识别到 Plus 账号。请先检查账号的订阅信息。</p>');
      return;
    }
    const list = accounts.map(a => `<label class="checkbox-row">
      <input type="checkbox" name="account" value="${esc(a.id)}" ${selected.includes(a.id) ? 'checked' : ''}>
      <span>${esc(accountLabel(a))}</span></label>`).join('');
    const body = `<p class="panel__sub">请选择仅在本平台使用、采集记录完整的 Plus 账号。试算复用已有数据，不会发起模型请求。</p>
      <div class="check-list" role="group" aria-label="用于测算的 Plus 账号">${list}</div>
      <p class="field__hint">发布本地测算后会逐档核对偏差，已生效的规则在下个周期更新。</p>`;
    modalSteps(ui, {
      title: '测算 Plus 周额度', body, previewLabel: '试算', saveLabel: '确认发布',
      read(form) {
        const accountIds = new FormData(form).getAll('account');
        if (!accountIds.length || accountIds.length > 128) throw new Error('请选择 1 到 128 个 Plus 账号');
        return { accountIds };
      },
      async preview(input) {
        const { calibration, planSources, contributions } = await api.calibrateBudget({ ...input, publish: false, version: '' });
        return { html: sourceSummary(planSources) + calibrationSummary(calibration, false, contributions, accounts), confirmed: calibration?.ready && calibration.version };
      },
      async commit(input, version, token) {
        await api.calibrateBudget({ ...input, publish: true, version });
        if (ui.dialogs.isCurrent(token)) saved('已发布 Plus 周额度基准');
      },
    });
  }

  return { render, edit, reset };
}

// The second action is a separate button. Enter previews, it never saves.
// Changing any field invalidates both the preview and its exact payload.
function modalSteps(ui, { title, body, previewLabel, saveLabel, read, preview, commit, conflict }) {
  ui.openModal(title, `<form id="budget-editor" class="form-stack" novalidate>
    <fieldset class="form-stack">${body}</fieldset>
    <div class="form-error" role="alert" hidden></div>
    <div class="budget-preview budget-summary" aria-live="polite" hidden></div>
  </form>`, `
    <button type="button" class="btn" id="budget-cancel">取消</button>
    <button type="submit" class="btn btn--primary" form="budget-editor" id="budget-preview">${previewLabel}</button>
    <button type="button" class="btn btn--primary" id="budget-save" hidden>${saveLabel}</button>`);
  const form = $('#budget-editor');
  const fields = $('fieldset', form);
  const error = $('.form-error', form);
  const review = $('.budget-preview', form);
  const show = $('#budget-preview');
  const save = $('#budget-save');
  const cancel = $('#budget-cancel');
  let prepared;
  function invalidate() {
    prepared = null;
    error.hidden = review.hidden = save.hidden = true;
    show.hidden = false;
  }

  async function submit(write) {
    if (fields.disabled || write && !prepared) return;
    const button = write ? save : show;
    try {
      const input = read(form);
      if (write && JSON.stringify(input) !== prepared.key) {
        invalidate();
        throw new Error('内容已变更，请重新预览');
      }
      if (write) {
        const result = await ui.dialogs.runPending((_, token) => commit(input, prepared.confirmed, token));
        if (result && !result.ok && !result.uncertain) throw result.error;
        return;
      }
      fields.disabled = cancel.disabled = true;
      ui.setModalLocked(true);
      error.hidden = true;
      setBusy(button, true, '正在核对…');
      invalidate();
      const { html, confirmed } = await preview(input);
      if (!form.isConnected) return;
      review.innerHTML = html;
      review.hidden = false;
      review.scrollIntoView({ block: 'nearest' });
      if (confirmed) {
        prepared = { key: JSON.stringify(input), confirmed };
        show.hidden = true;
        save.hidden = false;
      }
    } catch (err) {
      if (!form.isConnected) return;
      invalidate();
      let message = err.message;
      if (err.status === 409 && conflict) {
        fields.disabled = cancel.disabled = true;
        ui.setModalLocked(true);
        try { message += ' ' + await conflict(); }
        catch { message += ' 无法读取最新版本，请保留草稿，稍后重新预览。'; }
        if (!form.isConnected) return;
      }
      error.textContent = message;
      error.hidden = false;
      error.scrollIntoView({ block: 'nearest' });
    } finally {
      if (form.isConnected && !ui.dialogs.pending) {
        ui.setModalLocked(false);
        fields.disabled = cancel.disabled = false;
        setBusy(button, false);
      }
    }
  }
  form.addEventListener('input', invalidate);
  form.addEventListener('change', invalidate);
  form.addEventListener('submit', e => { e.preventDefault(); submit(false); });
  save.addEventListener('click', () => submit(true));
  cancel.addEventListener('click', ui.closeModal);
  return form;
}

export function hasBaseline(sources, plan) {
  return !!sources?.some(s => s.plan === plan && ['local', 'codexradar'].includes(s.source) && s.capacity > 0);
}

function openEditor(ui, snap, data, initial, saved) {
  const tenants = snap.tenants.filter(t => t.userKind !== 'exclusive' || (initial.id && t.id === initial.tenantId))
    .map(t => option(t.id, tenantLabel(t))).join('');
  const periodOptions = Object.entries(periods).map(([id, label]) => option(id, label)).join('');
  const tiers = Object.entries(plans).map(([id, p]) => option(id, p.label)).join('');
  const body = `
    <label class="field"><span class="field__label">用户</span>
      <select name="tenantId" class="select">${option('', '选择用户')}${tenants}</select></label>
    <div class="form-grid">
      <label class="field"><span class="field__label">适用范围</span>
        <select class="select" name="scope"><option value="pool">整个号池</option><option value="account">单个共享账号</option></select></label>
      <label class="field"><span class="field__label" id="budget-target-label">号池</span>
        <select class="select" name="targetId"></select></label>
    </div>
    <div class="usage-note" id="budget-current" hidden></div>
    <div class="form-grid">
      <label class="field"><span class="field__label">计量方式</span>
        <select class="select" name="mode"><option value="tokens">固定 Token</option><option value="plan">套餐比例</option></select></label>
      <label class="field"><span class="field__label">执行方式</span>
        <select class="select" name="state"><option value="observe">仅观察</option><option value="enforce">执行限制</option><option value="off">停用规则</option></select></label>
    </div>
    <div class="form-grid" data-fields="tokens">
      <label class="field"><span class="field__label">Token 上限</span>
        <input class="input num" name="tokens" inputmode="numeric" placeholder="例如 1000000"></label>
      <label class="field"><span class="field__label">额度周期</span>
        <select class="select" name="period">${periodOptions}</select></label>
    </div>
    <div class="form-grid" data-fields="plan">
      <label class="field"><span class="field__label">参考套餐</span>
        <select class="select" name="plan">${tiers}</select></label>
      <label class="field"><span class="field__label">每周分配比例（%）</span>
        <input class="input num" name="percent" inputmode="decimal" placeholder="例如 25 或 125.50"></label>
    </div>
    <p id="budget-estimate" class="budget-help"></p>
    <label class="field" id="budget-extra"><span class="field__label">本期补额总数</span>
      <input class="input num" name="extra" inputmode="numeric" value="0">
      <span class="field__hint" id="budget-extra-hint"></span></label>
    <label class="field"><span class="field__label">变更原因</span>
      <input class="input" name="reason" maxlength="200" placeholder="调整补额时必填，会写入操作记录"></label>
    <p class="field__hint" id="budget-action-note"></p>`;

  let current;
  const form = modalSteps(ui, {
    title: 'A 模式个人额度', body, previewLabel: '预览影响', saveLabel: '确认保存',
    read() {
      const values = Object.fromEntries(Array.from(form.elements).filter(e => e.name).map(e => [e.name, e.value]));
      const input = budgetPayload(values, current);
      if (input.mode === 'plan' && input.state === 'enforce' &&
          (!current || current.plan !== input.plan || current.state !== 'enforce' || current.status === 'frozen') &&
          !hasBaseline(data.planSources, input.plan)) {
        throw new Error('当前档位缺少可用基准，无法执行或预约。请刷新基准后重新打开，或选择观察。');
      }
      return input;
    },
    async conflict() {
      const latest = await api.budgets('');
      if (!form.isConnected) return '';
      data = latest;
      current = data.budgets?.find(b => b.tenantId === field('tenantId').value &&
        b.scope === field('scope').value && b.targetId === field('targetId').value);
      const note = $('#budget-current');
      note.hidden = false;
      note.textContent = current ? '远端版本 ' + current.version + ' · ' + ruleLabel(current) +
        (current.next ? ' · 下期 ' + ruleLabel(current.next) : '') : '远端无此规则';
      updateHints();
      return '本地草稿已保留，请对照新版本后重新预览。';
    },
    async preview(input) {
      const res = await api.saveBudget({ ...input, preview: true });
      const b = res.budget;
      const impact = b.state === 'enforce' && b.status === 'exhausted';
      const active = input.state === 'enforce' && input.scope === 'pool' && tenant()?.accessMode === 'pool_managed';
      const html = `<strong>生效预览</strong>
        ${renderBudget(b, { tenant: tenantLabel(tenant()), name: field('targetId').selectedOptions[0].textContent, preview: true })}
        <p>影响 ${fmtExactInt(res.affectedDevices)} 台设备 · ${fmtExactInt(res.standby)} 份备用授权</p>
        ${active && !impact ? '<p>该用户只在此号池内自动换号，当前账号用尽或被封时优先选择可用的 Plus 账号。</p>' : ''}
        ${res.message || impact ? `<p class="${impact ? 'form-error' : ''}">${esc(res.message || '保存后将停止该范围内的 A 模式授权。')}</p>` : ''}`;
      return { html, confirmed: { version: b.calibrationVersion } };
    },
    async commit(input, confirmed, token) {
      const res = await api.saveBudget({ ...input, preview: false, expectedCalibration: confirmed.version });
      if (ui.dialogs.isCurrent(token)) saved(`已保存个人额度规则。${res.message || ''}`);
    },
  });
  const field = name => form.elements.namedItem(name);
  const tenant = () => snap.tenants.find(t => t.id === field('tenantId').value);

  function updateHints() {
    if (tenant()?.userKind !== 'exclusive') {
      const fixed = current?.period === 'once' && current.status !== 'frozen' &&
        field('state').value !== 'off' && (current.state === 'enforce' || field('state').value !== 'enforce');
      if (fixed) {
        field('period').value = 'once';
        field('mode').value = 'tokens';
      }
      field('period').disabled = field('mode').disabled = fixed;
    }
    const plan = field('mode').value === 'plan';
    $('[data-fields="plan"]', form).hidden = !plan;
    $('[data-fields="tokens"]', form).hidden = plan;
    const tip = $('#budget-estimate');
    if (plan) {
      try {
        const id = field('plan').value;
        const points = basisPoints(field('percent').value);
        const next = data.planSources?.find(s => s.plan === id);
        const pinned = current?.mode === 'plan' && current.plan === id && current.status !== 'frozen' &&
          (current.state === 'enforce' || field('state').value !== 'enforce') && current.calibrationVersion;
        if (pinned && current.calibrationVersion !== next?.version) {
          tip.textContent = '本期沿用已锁定的' + (current.source === 'codexradar' ? ' CodexRadar ' : '本地') + '基准，具体额度见预览。';
        } else if (next?.source === 'codexradar') {
          const amount = Number(BigInt(next.capacity) * BigInt(points) / 10000n);
          tip.textContent = `每周 ${apiEquivalent(amount)} API 等值 · 采用 CodexRadar 的 ${plans[id].label} 公布值。`;
        } else if (next?.source === 'local') {
          tip.textContent = `每周 ${points * plans[id].multiple / 10000} 份 Plus · 使用本地测算。`;
        } else {
          tip.textContent = '该档周额度暂不可用，请刷新公开数据或先选固定 Token。';
        }
      } catch (err) {
        tip.textContent = err.message;
      }
    } else {
      tip.textContent = '按输入加输出计量，缓存和推理各计一次。';
    }
    const period = plan ? 'week' : field('period').value;
    const reset = { once: '总包不自动重置。', day: '北京时间每天零点重置。', week: '北京时间周一零点重置。', month: '北京时间每月 1 日零点重置。' };
    const action = { observe: '仅统计，不会停止授权。', enforce: '额度用完或总额度为 0 时停止派发，已发出的请求可能继续消耗。', off: '停用后不再限制，保留已有用量。' };
    $('#budget-action-note').textContent = reset[period] + action[field('state').value];
    const unit = current?.source === 'codexradar' ? 'API 等价美元' : (current?.mode || field('mode').value) === 'plan' ? '加权单位' : 'Token';
    $('#budget-extra-hint').textContent = `在本期上限外另加的 ${unit} 总数。填 0 可撤销补额。`;
  }

  function fillRule() {
    current = (data.budgets || []).find(b => b.tenantId === field('tenantId').value &&
      b.scope === field('scope').value && b.targetId === field('targetId').value);
    const policy = current?.next || current;
    const note = $('#budget-current');
    note.hidden = !current;
    if (current) {
      note.textContent = current.status === 'frozen'
        ? '原用量已擦除或用量库发生变更。请明确填写本期剩余额度及重新核准原因，避免重复发放。'
        : `当前规则 · ${ruleLabel(current)}，已用 ${current.source === "codexradar" ? apiEquivalent(current.used) : fmtExactInt(current.used)}。` +
          (current.next ? '表单显示已预约的下期规则，改回当前配置可取消预约。'
            : current.period === 'once' ? '一次性总包可调整上限或补额。' : '计量方式、周期或套餐档位的变更通常在下期生效。');
    }
    field('mode').value = policy?.mode || 'tokens';
    field('tokens').value = policy?.mode === 'tokens' ? policy.tokens : '';
    field('period').value = policy?.period || 'week';
    for (const name of ['mode', 'tokens', 'period', 'plan', 'percent', 'extra', 'state', 'reason']) field(name).disabled = false;
    for (const value of ['observe', 'enforce']) field('state').querySelector(`[value="${value}"]`).disabled = false;
    $('#budget-preview').hidden = false;
    $('#budget-cancel').textContent = '取消';
    field('percent').value = policy?.mode === 'plan' ? policy.basisPoints / 100 : 100;
    field('plan').value = policy?.plan || 'plus';
    field('state').value = current?.state || 'observe';
    field('extra').inputMode = current?.source === 'codexradar' ? 'decimal' : 'numeric';
    field('extra').value = current?.source === 'codexradar' ? (current.extra || 0) / 1e6 : current?.extra || 0;
    field('reason').value = '';
    $('#budget-extra').hidden = !current;
    field('state').querySelector('[value="off"]').disabled = !current;
    if (current?.deleted) {
      for (const name of ['mode', 'tokens', 'period', 'plan', 'percent', 'extra', 'state', 'reason']) field(name).disabled = true;
      $('#budget-preview').hidden = true;
      $('#budget-cancel').textContent = '关闭';
      note.hidden = false;
      note.textContent = '该账号已删除，历史额度规则仅供只读查看。';
    } else if (current && tenant()?.userKind === 'exclusive') {
      const off = current.state === 'off';
      for (const name of ['mode', 'tokens', 'period', 'plan', 'percent', 'extra']) field(name).disabled = true;
      for (const value of ['observe', 'enforce']) field('state').querySelector(`[value="${value}"]`).disabled = true;
      field('state').value = 'off';
      field('state').disabled = field('reason').disabled = off;
      $('#budget-preview').hidden = off;
      $('#budget-cancel').textContent = off ? '关闭' : '取消';
      note.hidden = false;
      note.textContent = '该用户已改为个人独享，个人额度不再适用。' + (off ? '此规则已停用，仅供查看。' : '只能停用此规则。');
    }
    updateHints();
  }

  function fillTargets(preselect) {
    const target = field('targetId');
    const pool = field('scope').value === 'pool';
    const t = tenant();
    const candidates = pool
      ? snap.pools.filter(p => !t || t.poolIds?.includes(p.id))
      : snap.accounts.filter(a => a.dispatchMode === 'share');
    const options = new Map(candidates.map(x => [x.id, pool ? x.name : accountLabel(x)]));
    for (const b of data.budgets || []) {
      if (b.deleted && initial.id !== b.id) continue;
      if (b.tenantId === t?.id && b.scope === field('scope').value && !options.has(b.targetId)) {
        options.set(b.targetId, `${b.name}（已失效）`);
      }
    }
    $('#budget-target-label').textContent = pool ? '号池' : '共享账号';
    const prompt = options.size ? '选择范围' : pool ? '暂无有效号池' : '暂无共享账号';
    target.innerHTML = option('', prompt) + Array.from(options, ([id, label]) => option(id, label)).join('');
    if (options.has(preselect)) target.value = preselect;
    fillRule();
  }

  field('tenantId').value = initial.tenantId;
  field('scope').value = initial.scope || (tenant()?.accessMode === 'single' ? 'account' : 'pool');
  fillTargets(initial.targetId || (tenant()?.accessMode === 'single' ? tenant().singleAccountId : ''));
  if (initial.id) {
    for (const name of ['tenantId', 'scope', 'targetId']) field(name).disabled = true;
  }
  field('tenantId').addEventListener('change', () => {
    if (!initial.scope && tenant()?.accessMode === 'single') {
      field('scope').value = 'account';
      fillTargets(tenant().singleAccountId);
    } else {
      fillTargets(field('targetId').value);
    }
  });
  field('scope').addEventListener('change', () => fillTargets(''));
  field('targetId').addEventListener('change', fillRule);
  form.addEventListener('input', updateHints);
}
