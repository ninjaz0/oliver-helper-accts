import { api } from '../api.js';
import { esc, setBusy } from '../format.js';
import { newIdem } from '../shop.js';
import { action, bindTrend, dashboard, dayAt, metricKey, money, period, segments } from './finance-view.js';
import {
  amountOf,
  batchFields,
  batchValues,
  bindBatch,
  costField,
  invalidMoney,
  moneyField,
  saleField,
} from './finance-input.js';

const input = (label, name, value = '', type = 'text', optional = false) =>
  `<label class="field"><span class="field__label">${label}</span><input class="input" name="${name}" value="${esc(value)}" type="${type}" maxlength="200" ${optional ? 'placeholder="选填"' : 'required'}></label>`;
const select = (label, name, items, value) =>
  `<label class="field"><span class="field__label">${label}</span><select class="select" name="${name}">${items.map(([id, t]) => `<option value="${esc(id)}" ${id === value ? 'selected' : ''}>${esc(t)}</option>`).join('')}</select></label>`;
const pair = (a, b) => '<div class="fin-fields">' + a + b + '</div>';
const dateInput = (name, d) => input(name, 'day', d, 'date');
const defaults = () => ({
  range: '本月',
  metric: 'profit',
  monthly: false,
  entries: 'expense',
  filter: '全部',
  limit: 30,
});
const totals = ['本月', '上月', '近 30 天', '今年', '自定义'];
const confirmDelete =
  '<label class="checkbox-row"><input type="checkbox" required>删除后将从报表移除，无法撤销。</label>';

export function createFinance({
  workspace,
  snapshot,
  clock,
  openModal,
  closeModal,
  setModalLocked,
  toast,
  pageHead,
}) {
  let state = defaults(),
    report,
    active = false,
    request,
    accountRequest;
  const today = () => dayAt(clock.now());
  const range = () =>
    report
      ? { from: report.from, to: report.to, prev: report.previous.from, prevTo: report.previous.to }
      : period(state.range, today(), state.from, state.to);
  const button = (id) => document.querySelector('#' + id);
  function labels() {
    const s = snapshot() || {};
    const map = new Map(
      [...(s.accounts || []), ...(s.exclusiveAccounts || [])].map((c) => [c.id, c.email || c.label]),
    );
    return (id) => map.get(id) || id;
  }
  function header() {
    if (!active) return;
    pageHead(state.lossPage ? '货损明细' : '财务', state.lossPage ? '财务' : '', {
      actions: report
        ? `<a class="btn" download href="/api/admin/finance?${new URLSearchParams({ ...range(), view: 'csv' }).toString()}">导出 CSV</a>`
        : '',
    });
    button('page-back').hidden = !state.lossPage;
    button('btn-primary-cta').hidden = !!state.lossPage || !report;
    button('btn-refresh').hidden = false;
  }
  function draw(status = '') {
    header();
    const { from, to } = range();
    const empty =
      report &&
      !Object.keys(report.days).length &&
      !report.inventory &&
      !report.unpriced &&
      !report.issues?.length;
    workspace.innerHTML = `<div class="finance"><div class="fin-range">${segments('range', totals, state.range)}<span class="muted">${from} — ${to}</span></div>
      ${status || (empty ? '<div class="fin-empty">这段时间没有收支</div>' + action('fee', '手续费率') : dashboard(report, state, labels()))}</div>`;
    if (report) bindTrend(workspace, report, state.metric, state.monthly);
    const grain = workspace.querySelector('[data-grain]');
    if (grain)
      grain.onchange = () => {
        state.monthly = !!grain.selectedIndex;
        draw();
        workspace.querySelector('[data-grain]').focus({ preventScroll: true });
      };
  }
  async function load() {
    if (!active) return;
    request?.abort();
    const own = (request = new AbortController());
    report = null;
    draw('<div class="fin-empty" role="status">正在汇总…</div>');
    try {
      const data = await api.finance(range(), { signal: own.signal });
      if (own.signal.aborted) return;
      report = data;
      draw();
    } catch (e) {
      if (!own.signal.aborted)
        draw(
          `<div class="banner banner--danger" role="alert">${esc(e.message)} ${action('retry', '重试', '', 'btn btn--sm')}</div>`,
        );
    }
  }
  function form(title, html, submit, cta = '保存', extra = '') {
    openModal(
      title,
      `<form class="form-stack" id="fin-form">${html}<div class="form-error" role="alert" hidden></div></form>`,
      extra +
        action('cancel', '取消', '', 'btn') +
        `<button class="btn btn--primary" type="submit" form="fin-form">${cta}</button>`,
    );
    const f = button('fin-form'),
      save = document.querySelector('[form="fin-form"]');
    if (!f) return;
    const err = f.querySelector('.form-error');
    button('modal-foot').querySelector('[data-fin="cancel"]').onclick = closeModal;
    f.onsubmit = async (e) => {
      e.preventDefault();
      if (save.disabled) return;
      err.hidden = true;
      try {
        const items = submit(Object.fromEntries(new FormData(f)), f);
        if (!items) return;
        if (!items.length) {
          closeModal();
          return;
        }
        setModalLocked(true);
        setBusy(save, true);
        f.inert = button('modal-foot').inert = true;
        await api.saveFinance(items);
        if (!f.isConnected) return;
        setModalLocked(false);
        closeModal();
        toast('已保存', 'success');
        if (active) load();
      } catch (e) {
        if (f.isConnected) {
          err.textContent = e.message;
          err.hidden = false;
        }
      } finally {
        if (f.isConnected) {
          setModalLocked(false);
          f.inert = false;
          setBusy(save, false);
        }
        if (button('fin-form') === f || !button('fin-form')) button('modal-foot').inert = false;
      }
    };
    return f;
  }
  function amount(f, field = 'amount') {
    const n = amountOf(f.elements.namedItem(field));
    if (Number.isNaN(n)) throw new Error(invalidMoney);
    return n;
  }
  function editEntry(source, kind = source?.kind || state.entries) {
    const { date, ...old } = source || { id: 'fin_' + newIdem(), version: 0 };
    const recurring = !!old.repeat;
    const target = { id: old.id, version: old.version, kind, repeat: old.repeat, period: old.period };
    const opts = report.categories.map((t) => [t, t]);
    const f = form(
      source ? '编辑收支' : '记一笔',
      (source ? '' : segments('type', ['其他成本', '其他收入'], kind === 'income' ? '其他收入' : '其他成本')) +
        input('名称', 'name', old.name) +
        pair(
          select(
            '分类',
            'category',
            [...opts, ['', '新建分类…']],
            old.category || (kind === 'income' ? '其他' : opts[0][0]),
          ),
          moneyField('金额（元）', 'amount', old.amount),
        ) +
        '<div hidden data-custom>' +
        input('新分类', 'custom', '', 'text', true) +
        '</div>' +
        pair(
          '<div data-entry-date>' + dateInput('日期', date || today()) + '</div>',
          select(
            '重复',
            'repeat',
            [
              ['', '一次性'],
              ['month', '每月'],
              ['year', '每年'],
            ],
            old.repeat || '',
          ),
        ) +
        input('备注', 'note', old.note, 'text', true) +
        (recurring
          ? select(
              '修改范围',
              'scope',
              [
                ['single', '仅本次'],
                ['future', '从本次起'],
                ['series', '全部'],
              ],
              'single',
            )
          : ''),
      (v, form) => {
        const entry = {
          ...target,
          kind,
          scope: v.scope,
          name: v.name,
          category: v.category || v.custom.trim(),
          amount: amount(form),
          day: v.month ? v.month + '-' + v.day : v.day,
          note: v.note,
          repeat: source ? old.repeat : v.repeat,
        };
        if ((!recurring || v.scope === 'single') && entry.day > today()) throw new Error('收支日期不能晚于今天');
        if (!entry.category) throw new Error('请填写分类');
        return [entry];
      },
      '保存',
      source
        ? action('delete', '删除', '', 'btn btn--ghost-danger') +
            (recurring && !old.until ? action('stop', '停止重复', '', 'btn') : '')
        : '',
    );
    if (!f) return;
    const fields = f.elements;
    fields.category.onchange = () => {
      f.querySelector('[data-custom]').hidden = !!fields.category.value;
    };
    f.querySelectorAll('[data-fin="type"]').forEach(
      (b) =>
        (b.onclick = () => {
          kind = b.dataset.id === '其他收入' ? 'income' : 'expense';
          f.querySelectorAll('[data-fin="type"]').forEach((el) => {
            el.classList.toggle('is-active', el === b);
            el.setAttribute('aria-pressed', el === b);
          });
        }),
    );
    if (!source) return;
    fields.repeat.disabled = true;
    const options = (n, suffix, first = 1) =>
      Array.from({ length: n }, (_, i) => [String(i + first).padStart(2, '0'), i + first + suffix]);
    if (recurring) {
      const dateSlot = f.querySelector('[data-entry-date]');
      fields.scope.onchange = () => {
        if (fields.scope.value === 'single') {
          dateSlot.innerHTML = dateInput('日期', date);
          return;
        }
        if (fields.day.tagName === 'SELECT') return;
        const daySelect = (n, value) => select('每月几号', 'day', options(n, '日'), value);
        if (old.repeat === 'month') {
          dateSlot.innerHTML = daySelect(31, old.day);
          return;
        }
        const [month, day] = old.day.split('-');
        const daysIn = (m) => new Date(Date.UTC(2000, Number(m), 0)).getUTCDate();
        dateSlot.innerHTML =
          '<div class="fin-year-date">' +
          select('月份', 'month', options(12, '月'), month) +
          select('日期', 'day', options(daysIn(month), '日'), day) +
          '</div>';
        fields.month.onchange = () => {
          const count = daysIn(fields.month.value);
          const value = String(Math.min(count, Number(fields.day.value))).padStart(2, '0');
          fields.day.closest('label').outerHTML = select('日期', 'day', options(count, '日'), value);
        };
      };
    }
    const remove = button('modal-foot').querySelector('[data-fin="delete"]');
    remove.onclick = () => {
      const scope = fields.scope?.value;
      const single = scope === 'single';
      const future = scope === 'future';
      form(
        single ? '删除本次收支' : future ? '删除本次及以后收支' : recurring ? '删除整个系列' : '删除收支',
        confirmDelete,
        () => [{ ...target, scope, deleted: true }],
        '删除',
      );
    };
    const stop = button('modal-foot').querySelector('[data-fin="stop"]');
    if (stop)
      stop.onclick = () => {
        const annual = old.repeat === 'year';
        const [year, month] = old.period.split('-').map(Number);
        const nextYear = String(annual || month === 12 ? year + 1 : year);
        const years = select('停止年份', 'year', options(2200 - 1970 + 1, '年', 1970), nextYear);
        form(
          '停止重复',
          annual
            ? years
            : pair(
                years,
                select('停止月份', 'month', options(12, '月'), String((month % 12) + 1).padStart(2, '0')),
              ),
          (v) => [{ ...target, scope: 'stop', period: annual ? v.year : v.year + '-' + v.month }],
          '停止重复',
        );
      };
  }
  function editRate() {
    const rates = report.rates || [],
      last = rates.findLast((e) => e.day <= today());
    const f = form(
      '支付手续费率',
      pair(moneyField('费率（%）', 'amount', last?.amount || 0), dateInput('生效日期', today())) +
        rates
          .map(
            (e) => `<div class="fin-head">${action('rate', e.day, e.day)}<span>${money(e.amount)}%</span></div>`,
          )
          .join(''),
      (v, f) => [
        { kind: 'rate', amount: amount(f), day: v.day, version: rates.find((e) => e.day === v.day)?.version || 0 },
      ],
    );
    f?.querySelectorAll('[data-fin="rate"]').forEach(
      (b) =>
        (b.onclick = () => {
          f.elements.day.value = b.dataset.id;
          f.elements.amount.value = (rates.find((e) => e.day === b.dataset.id).amount / 100).toFixed(2);
        }),
    );
  }
  function lossForm(title, fields, current, submit, extra = '') {
    const reasons = ['封号', '登录失效', '客户要求', '其他'];
    const selected = reasons.includes(current) || !current ? current : '其他';
    const options = [['', '请选择'], ...reasons.map((name) => [name, name])];
    const f = form(
      title,
      fields +
        select('原因', 'reason', options, selected) +
        '<div data-other hidden>' +
        input('其他原因', 'other', selected === '其他' ? current : '') +
        '</div>',
      (v) => {
        const name = v.reason === '其他' ? v.other.trim() : v.reason;
        if (!name) throw new Error('请填写原因');
        return [submit(v, name)];
      },
      '保存',
      extra,
    );
    if (!f) return;
    const { reason, other } = f.elements;
    reason.onchange = () => {
      other.disabled = f.querySelector('[data-other]').hidden = reason.value !== '其他';
    };
    reason.onchange();
  }
  function editLoss(c, manual = false) {
    const old = c.link || {};
    if (c.match) return confirmReissue(c.match, old);
    const match = old.kind === 'match';
    const reason = old.version ? old.name : (c.reason || '').replace(/(?: · )?(自动补发|手动补发)$/, '');
    lossForm(
      manual ? '登记货损' : '货损原因',
      match ? '' : dateInput('损失日期', c.lost || today()),
      reason,
      (v, name) => ({
        ...old,
        kind: match ? 'match' : 'loss',
        account: c.id,
        name,
        day: v.day,
        version: old.version || 0,
      }),
    );
  }
  function confirmReissue(issue, old) {
    const label = labels();
    const choices = (issue.choices || []).map(({ id, assigned, deleted }) => {
      const tail = '尾号 ' + id.slice(-6);
      const name = deleted ? '已删除 · ' + tail : label(id) === id ? tail : label(id);
      return [id, assigned ? name + ' · ' + assigned : name];
    });
    const selected = old?.account || (choices.length === 1 ? choices[0][0] : '');
    if (!selected) choices.unshift(['', '请选择']);
    lossForm(
      '核对补发',
      `<b>${esc(issue.order)}</b>` + select('被换掉的账号', 'account', choices, selected),
      old?.name || '',
      (v, name) => ({ kind: 'match', ref: issue.ref, account: v.account, name, version: issue.version || 0 }),
      old ? action('undo', '撤销核对', '', 'btn btn--ghost-danger') : '',
    );
    if (old)
      button('modal-foot').querySelector('[data-fin="undo"]').onclick = () =>
        form('撤销核对', '', () => [{ ...old, deleted: true }], '撤销核对');
  }
  function recovery(c, old) {
    if (c.cost.amount == null) {
      account(c);
      return;
    }
    const existing = c.recoveries || [];
    const id = old?.id || 'fin_' + newIdem();
    const f = form(
      '上家赔回',
      `<div class="fin-head"><b>${esc(labels()(c.id))}</b>原成本 ¥${money(c.cost.amount)}</div>` +
        pair(moneyField('金额（元）', 'amount', old?.amount), dateInput('到账日期', old?.day || today())) +
        input('备注', 'note', old?.note, 'text', true) +
        (old
          ? ''
          : existing
              .map((e) => `<div class="fin-head">${e.day}${action('payment', money(e.amount), e.id)}</div>`)
              .join('')),
      (v, f) => [
        {
          id,
          kind: 'recovery',
          account: c.id,
          version: old?.version || 0,
          day: v.day,
          amount: amount(f),
          note: v.note,
        },
      ],
      '保存',
      old ? action('delete', '删除', '', 'btn btn--ghost-danger') : '',
    );
    f?.querySelectorAll('[data-fin="payment"]').forEach(
      (b) =>
        (b.onclick = () =>
          recovery(
            c,
            existing.find((e) => e.id === b.dataset.id),
          )),
    );
    if (old)
      button('modal-foot').querySelector('[data-fin="delete"]').onclick = () =>
        form('删除赔回记录', confirmDelete, () => [{ ...old, deleted: true }], '删除');
  }
  function account(c) {
    const edit = (kind, old, value) => ({
      kind,
      account: c.id,
      ref: old?.ref,
      amount: value,
      version: old?.version || 0,
    });
    const sales = c.sales || (c.direct ? [c.sale] : []);
    const field = (i) => (i === 0 ? 'sale' : 'sale' + i);
    const canRecover = c.cost.amount != null;
    form(
      '账号收支',
      '<b>' +
        esc(labels()(c.id)) +
        '</b>' +
        costField(c.cost.amount) +
        sales
          .map((sale, i) =>
            sales.length === 1
              ? saleField(sale?.amount)
              : moneyField(sale.day + ' · 售价（元）', field(i), sale.amount, true),
          )
          .join(''),
      (_, f) => {
        const items = [],
          cost = amount(f, 'cost');
        if (cost !== c.cost.amount) items.push(edit('cost', c.cost, cost));
        sales.forEach((sale, i) => {
          const value = amount(f, field(i));
          if (value !== (sale?.amount ?? null)) items.push(edit('sale', sale, value));
        });
        return items;
      },
      '保存',
      (c.stock ? action('loss', '登记货损', '', 'btn') : '') +
        (canRecover ? action('payment', '上家赔回', '', 'btn') : ''),
    );
    if (canRecover) button('modal-foot').querySelector('[data-fin="payment"]').onclick = () => recovery(c);
    if (c.stock) button('modal-foot').querySelector('[data-fin="loss"]').onclick = () => editLoss(c, true);
  }
  async function accounts(filter = '', id = '', offset = 0) {
    accountRequest?.abort();
    const own = (accountRequest = new AbortController());
    const interval = active && !id ? range() : period('本月', today());
    try {
      const { cards, total } = await api.finance(
        { ...interval, view: 'accounts', filter, id, offset },
        { signal: own.signal },
      );
      if (own.signal.aborted) return;
      if (!cards?.length) {
        toast('没有符合条件的账号');
        return;
      }
      if (id) {
        account(cards[0]);
        return;
      }
      const label = labels();
      const rows = cards.map((c) => ({ ...c, label: label(c.id) + (c.deleted ? ' · 已删除' : '') }));
      const f = form(
        '批量补填成本',
        batchFields(rows) +
          (total > 50
            ? `<div class="fin-head">${offset ? action('prev', '上一页') : ''}${offset + 1} – ${offset + cards.length} / ${total} ${offset + cards.length < total ? action('next', '下一页') : ''}</div>`
            : ''),
        (_, f) => batchValues(f, rows),
      );
      if (!f) return;
      bindBatch(f);
      f.querySelectorAll('[data-fin]').forEach(
        (b) => (b.onclick = () => accounts(filter, id, offset + (b.dataset.fin === 'next' ? 50 : -50))),
      );
    } catch (e) {
      if (!own.signal.aborted) toast(e.message, 'error');
    }
  }
  workspace.addEventListener('click', (e) => {
    const target = e.target.closest('[data-fin]');
    if (!target || snapshot()?.role !== 'platform') return;
    const { fin, id } = target.dataset;
    if (fin === 'batch') return accounts('blank');
    if (fin === 'account') return accounts('', id);
    if (!active) return;
    const row = report?.losses?.find((c) => c.id === id && !c.noCharge);
    switch (fin) {
      case 'range':
        if (id === '自定义') {
          const { from, to } = range();
          return form(
            '自定义时间',
            pair(input('开始日期', 'from', from, 'date'), input('结束日期', 'to', to, 'date')),
            (v) => {
              if (v.from > v.to || v.to > today()) throw new Error('请检查起止日期');
              Object.assign(state, v, {
                range: id,
                monthly: Date.parse(v.to) - Date.parse(v.from) > 90 * 86400000,
              });
              closeModal();
              load();
            },
            '查看',
          );
        }
        state.range = id;
        state.monthly = id === '今年';
        return load();
      case 'retry':
        return load();
      case 'metric':
        state.metric = metricKey(id);
        break;
      case 'filter':
        state.filter = id;
        break;
      case 'more':
        state.limit += 30;
        break;
      case 'entries':
        state.entries = id === '其他成本' ? 'expense' : 'income';
        break;
      case 'loss':
        state.lossPage = true;
        window.scrollTo(0, 0);
        break;
      case 'edit':
        return editEntry(report.entries.find((v) => v.id + '|' + (v.period || v.date) === id));
      case 'missing':
      case 'stock':
        return accounts(fin);
      case 'recover':
        return recovery(row);
      case 'rematch':
        return editLoss(report.losses.find((c) => c.match?.ref === id));
      case 'reason':
        return editLoss(row);
      case 'match':
        return confirmReissue(report.issues.find((v) => v.ref === id));
      case 'fee':
        return editRate();
      default:
        return;
    }
    draw();
    workspace.querySelector(`[data-fin="${fin}"].is-active`)?.focus({ preventScroll: true });
  });
  return {
    show() {
      if (!active) {
        active = true;
        load();
      } else header();
    },
    close() {
      request?.abort();
      accountRequest?.abort();
      if (button('fin-form')) button('modal-foot').inert = false;
      report = null;
      active = false;
      state = defaults();
    },
    back() {
      state.lossPage = false;
      if (report) draw();
      else load();
    },
    reload: load,
    write() {
      if (report) editEntry();
    },
  };
}
