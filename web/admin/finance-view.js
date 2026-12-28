import { esc, labelled } from '../format.js';

export const dayAt = (ms) => new Date(ms + 8 * 3600000).toISOString().slice(0, 10);
const date = (ms) => new Date(ms).toISOString().slice(0, 10);
const DAY = 86400000;
export function period(key, today, from, to) {
  const [y, m, d] = today.split('-').map(Number);
  const first = (n) => Date.UTC(y, m - 1 + n, 1);
  if (key === '本月')
    return {
      from: date(first(0)),
      to: today,
      prev: date(first(-1)),
      prevTo: date(Math.min(first(-1) + (d - 1) * DAY, first(0) - DAY)),
    };
  if (key === '上月') return { from: date(first(-1)), to: date(first(0) - DAY), prev: date(first(-2)) };
  if (key === '今年')
    return {
      from: y + '-01-01',
      to: today,
      prev: y - 1 + '-01-01',
      prevTo: date(Math.min(Date.UTC(y - 1, m - 1, d), Date.UTC(y - 1, m, 0))),
    };
  if (key === '近 30 天') return { from: date(Date.parse(today) - 29 * DAY), to: today };
  return { from, to };
}
const amounts = new Intl.NumberFormat('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
export const money = (n) => (n == null ? '未填' : amounts.format(n / 100));
export const action = (name, text, id = '', cls = 'link-btn') =>
  `<button type="button" class="${cls}" data-fin="${name}" data-id="${esc(id)}">${text}</button>`;
export const segments = (name, names, current) =>
  `<div class="segmented">${names.map((t) => action(name, t, t, 'segmented__item' + (t === current ? ' is-active' : '')).replace('<button ', '<button aria-pressed="' + (t === current) + '" ')).join('')}</div>`;
const head = (name, controls = '') => `<div class="fin-head"><h2>${name}</h2>${controls}</div>`;
const table = (titles, rows, left = 1) =>
  rows.length
    ? labelled(
        `<table class="fin-table"><thead><tr>${titles.map((t, i) => `<th class="${i < left ? 'fin-start' : ''}">${t}</th>`).join('')}</tr></thead><tbody>${rows.map((row) => '<tr>' + row.map((v, i) => `<td class="${i < left ? 'fin-start' : ''}">${v}</td>`).join('') + '</tr>').join('')}</tbody></table>`,
      )
    : '<div class="fin-empty">暂无记录</div>';
const keys = { profit: '利润', income: '收入', cost: '成本', loss: '货损' };
const delta = (v, p) => (v > p ? '+' : '') + (p > 0 ? (((v - p) / p) * 100).toFixed(1) + '%' : money(v - p));
const metric = (name, n, p, extra = '') =>
  `<div><span>${name}</span><strong>¥${money(n)}</strong>${p == null ? '' : `<div class="fin-delta">较上期 <b>${delta(n, p)}</b></div>`}${extra}</div>`;

export function series(p, key, monthly) {
  const points = new Map();
  for (let ms = Date.parse(p.from); ms <= Date.parse(p.to); ms += DAY) {
    const day = date(ms),
      label = monthly ? day.slice(0, 7) : day;
    points.set(label, (points.get(label) || 0) + (p.days[day]?.[key] || 0));
  }
  return [...points];
}

// Work in fen. A whole-yuan step keeps labels readable even when the
// recorded amounts have fractional yuan. Include zero as an exact tick.
export function financeScale(values) {
  const high = Math.max(0, ...values),
    low = Math.min(0, ...values);
  if (high === low) return [200, 100, 0];
  const target = Math.ceil((high - low) / 200);
  const unit = 10 ** Math.floor(Math.log10(target));
  const step =
    100 *
    [1, 1.25, 1.5, 2, 2.5, 3, 4, 5, 6, 7.5, 8, 10]
      .map((n) => n * unit)
      .find((n) => Number.isInteger(n) && n >= target);
  const up = Math.ceil(high / step),
    down = Math.ceil(-low / step);
  return Array.from({ length: up + down + 1 }, (_, i) => (up - i) * step);
}
function axisAmount(fen) {
  const n = fen / 100;
  for (const [factor, unit] of [
    [1e8, '亿'],
    [1e4, '万'],
  ]) {
    if (n && n % factor === 0) return n / factor + unit;
  }
  return String(n);
}
export function trend(r, key, monthly) {
  const curr = series(r, key, monthly),
    prior = series(r.previous, key, monthly);
  const scale = financeScale([...curr, ...prior].map(([, value]) => value));
  const top = scale[0],
    lo = scale.at(-1);
  const x = (i, n) => (n === 1 ? 50 : (i * 100) / (n - 1)),
    y = (n) => ((top - n) * 100) / (top - lo);
  const path = (a) =>
    a.length === 1
      ? '0 ' + y(a[0][1]) + 'L100 ' + y(a[0][1])
      : a.map(([, v], i) => x(i, a.length).toFixed(3) + ' ' + y(v).toFixed(3)).join('L');
  const ticks = curr
    .map(([day], i) => [
      x(i, curr.length),
      monthly ? day.slice(2).replace('-', '/') : day.slice(5).replace('-', '/'),
    ])
    .filter(
      (_, i) =>
        curr.length <= 4 ||
        i === curr.length - 1 ||
        (i % Math.ceil(curr.length / 4) === 0 && i <= (curr.length - 1) * 0.8),
    );
  return (
    head(keys[key] + '走势', segments('metric', Object.values(keys), keys[key])) +
    `<div class="trace"><div class="fin-legend"><span>本期 <b>¥${money(r.total[key])}</b></span><span>上期 <b>¥${money(r.previous.total[key])}</b></span>
      <select class="select" aria-label="统计粒度" data-grain><option>按天</option><option ${monthly ? 'selected' : ''}>按月</option></select></div>
      <div class="trace__plot" tabindex="0" role="slider" aria-label="${keys[key]}走势" aria-valuemin="1" aria-valuemax="${curr.length}" aria-valuenow="${curr.length}">
        ${scale.map((n) => `<div class="fin-grid${n === 0 ? ' fin-zero' : ''}" style="top:${y(n)}%"><span class="fin-scale">${axisAmount(n)}</span></div>`).join('')}
        ${ticks.map(([v]) => `<i class="trace__tick" style="left:${v}%"></i>`).join('')}
        <svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true"><path class="trace__wash" d="M0 ${y(0)}L${path(curr)}L100 ${y(0)}Z"/><path class="trace__line fin-prior" d="M${path(prior)}"/><path class="trace__line" d="M${path(curr)}"/></svg>
        <i class="trace__dot" style="left:100%;top:${y(curr.at(-1)[1])}%"></i><i class="trace__tick fin-point" hidden></i>
      </div><div class="trace__axis">${ticks.map(([v, t]) => `<span style="left:${v}%;transform:translateX(-${v === 100 ? 100 : v === 0 ? 0 : 50}%)">${t}</span>`).join('')}</div></div>`
  );
}
export function bindTrend(el, r, key, monthly) {
  const plot = el.querySelector('.trace__plot');
  if (!plot) return;
  const line = plot.querySelector('.fin-point'),
    labels = el.querySelectorAll('.fin-legend span');
  const sets = [r, r.previous].map((p) => series(p, key, monthly));
  const n = sets[0].length;
  let index = n - 1;
  function show(i) {
    const reset = i == null;
    index = reset ? n - 1 : Math.max(0, Math.min(n - 1, i));
    const x = n === 1 ? 0.5 : index / (n - 1);
    line.hidden = reset;
    line.style.left = x * 100 + '%';
    labels.forEach((label, j) => {
      const [d, v] = sets[j][Math.round(x * (sets[j].length - 1))];
      label.innerHTML = reset
        ? (j ? '上期' : '本期') + ' <b>¥' + money((j ? r.previous : r).total[key]) + '</b>'
        : `${d} <b>¥${money(v)}</b>`;
    });
    plot.setAttribute('aria-valuenow', index + 1);
    plot.setAttribute('aria-valuetext', [...labels].map((l) => l.textContent).join('，'));
  }
  plot.onpointermove = plot.onpointerdown = (e) =>
    show(Math.round(((e.clientX - plot.getBoundingClientRect().left) / plot.clientWidth) * (n - 1)));
  plot.onpointerleave = plot.onblur = () => show(null);
  plot.onkeydown = (e) => {
    const next = { ArrowLeft: index - 1, ArrowRight: index + 1, Home: 0, End: n - 1, Escape: null }[e.key];
    if (next !== undefined) {
      e.preventDefault();
      show(next);
    }
  };
}
function composition(t) {
  const items = [
    ['账号成本', t.account, 'accent-ink'],
    ['号池成本', t.pool, 'meter-quiet'],
    ['其他成本', t.other, 'ink-secondary'],
    ['货损', t.loss, 'meter-warn'],
    ['手续费', t.fees, 'chart'],
  ];
  const share = t.cost > 0 && items.every(([, v]) => v >= 0);
  return (
    head('成本构成', action('fee', '手续费率')) +
    (share
      ? '<div class="fin-bar">' +
        items
          .filter(([, v]) => v)
          .map(([, n, c]) => `<span style="flex:${n};background:var(--${c})"></span>`)
          .join('') +
        '</div>'
      : '') +
    items
      .map(
        ([name, n, c]) =>
          `<div class="fin-share"><i style="background:var(--${c})"></i>${name}<b>${money(n)}</b>${share ? '<small>' + ((n / t.cost) * 100).toFixed(1) + '%</small>' : ''}</div>`,
      )
      .join('')
  );
}
function losses(r, state, label) {
  const list = r.losses || [];
  const rows = list.filter(
    (c) =>
      !state.lossPage ||
      state.filter === '全部' ||
      (state.filter === '库存' ? !c.order : (c.reissue || c.reason).includes(state.filter)),
  );
  const more = state.lossPage
    ? segments('filter', ['全部', '自动补发', '手动补发', '库存'], state.filter)
    : action('loss', '查看全部');
  const show = state.lossPage ? rows.slice(0, state.limit) : rows.slice(0, 5);
  return (
    head(state.lossPage ? rows.length + ' 个账号' : '货损明细', more) +
    (r.issues || [])
      .map(
        (i) =>
          `<div class="fin-head is-warn">待核对 · ${i.day} · ${esc(i.order)} ${i.choices?.length ? action('match', '核对补发', i.ref) : '暂无可选账号'}</div>`,
      )
      .join('') +
    table(
      ['损失日', '账号', '订单', '原因', '本期原损失', '上家赔回', '净货损'],
      show.map((c) => [
        c.lost,
        action('account', esc(label(c.id)), c.id),
        esc(c.order || '—'),
        c.noCharge
          ? c.match
            ? action('rematch', esc(c.reason), c.match.ref, 'link-btn link-btn--ink')
            : esc(c.reason)
          : action('reason', esc(c.reason), c.id, 'link-btn link-btn--ink'),
        c.noCharge ? '0.00' : c.cost.amount == null ? '未填' : money(c.gross),
        c.noCharge ? '—' : action('recover', c.recovered ? money(c.recovered) : '添加', c.id),
        c.noCharge ? '0.00' : c.cost.amount == null ? '暂估' : money(c.gross - c.recovered),
      ]),
      4,
    ) +
    (state.lossPage && rows.length > show.length ? action('more', '显示更多') : '')
  );
}
export function dashboard(r, state, label) {
  const t = r.total,
    p = r.previous.total;
  if (state.lossPage)
    return `<div class="fin-metrics">${metric('净货损', t.loss, p.loss)}${metric('原损失', t.loss + t.recovered)}${metric('上家赔回', t.recovered)}</div><section>${losses(r, state, label)}</section>`;
  const pending = r.missing ? action('missing', r.missing + ' 个账号未填成本 ›', '', 'link-btn fin-warn') : '';
  const provisional = pending || r.issues?.length ? '（暂估）' : '';
  const metrics = Object.entries(keys)
    .map(([k, name]) =>
      metric(
        name + (['profit', 'cost'].includes(k) ? provisional : ''),
        t[k],
        p[k],
        k === 'profit' ? pending : '',
      ),
    )
    .join('');
  const products = Object.values(r.products).sort((x, y) => y.income - x.income);
  const entries = (r.entries || []).filter((e) => e.kind === state.entries);
  return `<div class="fin-metrics">${metrics}</div>
    <section class="fin-duo"><div>${trend(r, state.metric, state.monthly)}</div><div>${composition(t)}</div></section>
    <section>${head('商品毛利', '<span class="muted">金额（元）</span>')}
      ${table(
        ['商品', '销量', '收入', '账号成本', '货损', '毛利'],
        products.map((v) => [
          esc(v.name),
          v.sold,
          money(v.income),
          money(v.account),
          money(v.loss),
          money(v.profit) + (v.missing ? '（暂估）' : ''),
        ]),
      )}
      <div class="fin-facts"><span>返利抵扣 <b>¥${money(t.bonus)}</b></span><span>其他收入 <b>¥${money(t.otherIncome)}</b></span>${action('stock', '库存占用 ¥' + money(r.inventory) + (r.unpriced ? ' · ' + r.unpriced + ' 个未填' : ''))}</div></section>
    <section>${losses(r, state, label)}</section>
    <section>${head('其他收支', segments('entries', ['其他成本', '其他收入'], state.entries === 'expense' ? '其他成本' : '其他收入'))}
    ${table(
      ['名称', '分类', '日期', '重复', '金额（元）', '操作'],
      entries
        .slice(0, state.limit)
        .map((e) => [
          esc(e.name),
          esc(e.category),
          e.date,
          ({ month: '每月', year: '每年' }[e.repeat] || '一次性') +
            (e.period && !e.date.startsWith(e.period) ? ' · ' + e.period : '') +
            (e.until ? ' · 已设截止日' : ''),
          money(e.amount),
          action('edit', '编辑', e.id + '|' + (e.period || e.date)),
        ]),
      4,
    )}
    ${entries.length > state.limit ? action('more', '显示更多') : ''}</section>`;
}
export function metricKey(name) {
  return Object.keys(keys).find((k) => keys[k] === name);
}
