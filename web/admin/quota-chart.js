// How the quota of one account went: a panel for each limit over one time axis.
// The first half is numbers and HTML, createQuotaChart owns what is loaded and
// where somebody points. A row is [from, to, left, reset] in seconds: that much
// was left at every reading in between.
import { esc } from '../format.js';
import { fmtDay, forecastHTML, whole } from '../home.js';

const DAY = 86400;
const GAP = 45 * 60; // without a reading for longer than this nothing is known, as on the server
const SAME = 5 * 60; // the reset times of one window differ a little
const RANGES = { day: '24 小时', week: '7 天', month: '30 天' };
const pct = n => Number(n.toFixed(2));
const pad = n => String(n).padStart(2, '0');
const date = t => { const d = new Date(t * 1000); return `${d.getMonth() + 1} 月 ${d.getDate()} 日`; };
const hour = d => `${pad(d.getHours())}:${pad(d.getMinutes())}`;
const daily = (w, range) => range === 'month' && w.seconds < DAY;

/** A month is made of whole days, today included. */
export function bounds(range, now) {
  if (range !== 'month') return [now - (range === 'week' ? 7 : 1) * DAY, now];
  const d = new Date(now * 1000);
  d.setHours(24, 0, 0, 0);
  const to = d / 1000;
  d.setDate(d.getDate() - 30);
  return [d / 1000, to];
}

/** Two rows of one window. Nobody has begun an untouched one, so its reset moves on. */
const same = (a, b) => !a[3] || !b[3] ? b[2] <= a[2]
  : Math.abs(b[3] - a[3]) <= SAME || a[2] === 100 && b[3] >= a[3] && b[3] - a[3] <= b[1] - a[1] + SAME;

/** Readings that follow each other. A reset or a gap ends a run. */
export function runs(rows) {
  const out = [];
  let last;
  for (const row of rows) {
    if (last && row[0] - last[1] <= GAP && same(last, row)) out.at(-1).push(row); else out.push([row]);
    last = row;
  }
  return out;
}

/** The moments when a window began anew, as far as readings tell. */
export const resets = (rows, now) => rows.filter((r, i) => r[2] < 100 && r[3] && r[3] <= now && !(rows[i + 1] && same(r, rows[i + 1]))).map(r => r[3]);

/** [from, to, the lowest that was left] of each day, null without a reading. */
export function lows(rows, from, to) {
  const out = [], d = new Date(from * 1000);
  for (d.setHours(0, 0, 0, 0); d / 1000 < to;) {
    const a = d / 1000, b = d.setDate(d.getDate() + 1) / 1000;
    const low = rows.reduce((n, r) => r[1] >= a && r[0] < b ? Math.min(n, r[2]) : n, Infinity);
    out.push([a, b, low === Infinity ? null : low]);
  }
  return out;
}

/** [what was left, when that was read] closest to a moment, or null if nobody read around then. */
export function valueAt(w, t, range) {
  if (daily(w, range)) {
    const [[, , low]] = lows(w.rows, t, t + 1);
    return low === null ? null : [low, t];
  }
  let best = null;
  for (const [from, to, left] of w.rows) {
    const at = Math.min(to, Math.max(from, t));
    if (!best || Math.abs(at - t) < Math.abs(best[1] - t)) best = [left, at];
    if (from > t) break;
  }
  return best && Math.abs(best[1] - t) <= GAP / 2 ? best : null;
}

function ticks(range, from, to) {
  const out = [], d = new Date(from * 1000);
  if (range === 'day') d.setHours(Math.floor(d.getHours() / 6) * 6 + 6, 0, 0, 0); else if (range === 'week') d.setHours(24, 0, 0, 0); else d.setDate(d.getDate() + 2);
  while (d / 1000 < to) {
    out.push([d / 1000, range === 'day' ? hour(d) : `${d.getMonth() + 1}/${d.getDate()}`]);
    if (range === 'day') d.setHours(d.getHours() + 6); else d.setDate(d.getDate() + (range === 'week' ? 1 : 7));
  }
  return out;
}

function plot(w, { range, from, to, now, grid }) {
  const x = t => pct(Math.min(100, Math.max(0, (t - from) / (to - from) * 100))), y = v => pct(100 - v);
  const rows = w.rows.filter(r => r[1] >= from && r[0] <= to), lines = grid.map(([t]) => `<i class="trace__tick" style="left:${x(t)}%"></i>`).join('');
  if (daily(w, range)) {
    return `<div class="trace__plot">${lines}${lows(rows, from, to).map(([a, b, v]) => v === null ? '' : `<i class="trace__bar" style="left:${x(a)}%;width:${pct(x(b) - x(a))}%"><i style="height:${Math.max(3, v)}%"></i></i>`).join('')}</div>`;
  }
  const parts = runs(rows), last = rows.at(-1);
  const path = run => run.flatMap(r => [[r[0], r[2]], [r[1], r[2]]]).map(([t, v]) => `${x(t)} ${y(v)}`).join('L');
  // A lone reading would be too small to see.
  const lone = parts.filter((run, i) => run.at(-1)[1] - run[0][0] < 600 && run[0][0] >= from && run.at(-1) !== last
    && !(parts[i - 1] && run[0][0] - parts[i - 1].at(-1)[1] <= GAP) && parts[i + 1][0][0] - run.at(-1)[1] > GAP);
  const marks = w.seconds < DAY && range !== 'day' ? [] : resets(rows, now).filter(t => t > from);
  return `<div class="trace__plot">${lines}${marks.map(t => `<i class="trace__reset" style="left:${x(t)}%"></i>`).join('')}
    <svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true">${parts.map(run =>
      `<path class="trace__wash" d="M${x(run[0][0])} 100L${path(run)}L${x(run.at(-1)[1])} 100Z"/><path class="trace__line" d="M${path(run)}"/>`).join('')}</svg>
    ${lone.map(([r]) => `<i class="trace__spot" style="left:${x(r[0])}%;top:${y(r[2])}%"></i>`).join('')}
    ${last ? `<i class="trace__dot${now - last[1] > GAP ? ' is-old' : ''}" style="left:${x(last[1])}%;top:${y(last[2])}%"></i>` : ''}<i class="trace__here" hidden></i></div>`;
}

function currentText(windows) {
  return windows.map(w => {
    const left = w.remaining ?? w.old?.remaining ?? null;
    return w.name + (left === null ? '没有读数' : `还剩 ${left > 0 && left < 1 ? '<1' : Math.floor(left)}%`);
  }).join('，');
}

const strong = n => `<strong class="num">${whole(n)}%</strong>`;
function head(w, now) {
  // Past midnight, too, the hour is what counts for the short window.
  const at = Date.parse(w.resetAt), day = !w.resetAt ? '' : esc(w.seconds < DAY && Math.abs(at / 1000 - now) < DAY ? hour(new Date(at)) : fmtDay(w.resetAt, now * 1000)) + ' ';
  if (w.old) return w.old.remaining === null ? `${day}已重置` : esc(w.old.age) + strong(w.old.remaining);
  return w.remaining === null ? '—' : (day && day + '重置') + strong(w.remaining);
}

/** windows: as cardWindows and poolWindows give them, with rows. */
export function quotaChart({ windows, now, range = 'day', failed = false }) {
  const [from, to] = bounds(range, now), grid = ticks(range, from, to), place = t => (t - from) / (to - from) * 100;
  return `<div class="trace" data-key="remaining"><div class="segmented segmented--fill" role="group" aria-label="时间范围">${Object.entries(RANGES).map(([key, name]) =>
    `<button type="button" class="segmented__item${key === range ? ' is-active' : ''}" aria-pressed="${key === range}" data-quota-range="${key}">${name}</button>`).join('')}</div>
    <div class="trace__area" tabindex="0" role="slider" aria-label="额度变化" aria-valuemin="0" aria-valuemax="100" aria-valuenow="100" aria-valuetext="${esc(currentText(windows))}">${windows.map(w => `<section class="trace__panel" data-key="${esc(w.name)}">
      <header class="trace__head"><span>${esc(w.name)}${daily(w, range) ? '<small>每天最低</small>' : ''}</span><span class="trace__now${w.old ? ' is-old' : ''}">${head(w, now)}</span><span class="trace__then" hidden></span></header>
      ${plot(w, { range, from, to, now, grid })}${forecastHTML(w)}</section>`).join('')}
      <div class="trace__axis" aria-hidden="true">${grid.filter(([t]) => place(t) >= 3 && place(t) <= 95).map(([t, text]) => `<span style="left:${pct(place(t))}%">${text}</span>`).join('')}<b class="trace__time" hidden></b></div>
      <i class="trace__cross" hidden></i></div>
    ${failed ? '<p class="trace__failed">图表读取失败<button type="button" class="link-btn" data-quota-retry>重试</button></p>' : ''}</div>`;
}

/**
 * The chart in the pane of the chosen account. load(id, from) answers with
 * {available, windows: [{seconds, rows}]}, changed() has the pane drawn again.
 */
export function createQuotaChart({ clock, load, changed }) {
  let range = 'day', have = null, controller, view = null, at = null;
  const minute = () => Math.ceil(clock.now() / 60000) * 60;

  // What the page knows already is there before the history, and after it.
  function withReading(w, rows, readAt) {
    const left = w.remaining ?? w.old?.remaining ?? null, t = Math.floor(Date.parse(readAt) / 1000);
    return left === null || !(t > (rows.at(-1)?.[1] || 0)) ? rows : [...rows, [t, t, left, Math.floor(Date.parse(w.resetAt) / 1000) || 0]];
  }

  async function fetchFor(item, from) {
    controller?.abort();
    const mine = controller = new AbortController(), stamp = item.raw.quotaUpdatedAt;
    const next = { id: item.id, from, stamp, windows: have?.id === item.id ? have.windows : [] };
    have = next;
    try {
      const answer = await load(item.id, from, { signal: mine.signal });
      if (answer.chartFailed) next.failed = true; else Object.assign(next, { windows: answer.windows ?? [], none: !answer.available });
    } catch {
      if (mine.signal.aborted) return;
      next.failed = true;
    }
    if (have === next) changed();
  }

  /** The HTML for an account, or nothing if there is no chart for it. Asks for what is missing. */
  function html(item) {
    if (have?.id !== item?.id) at = null;
    view = null;
    if (!item?.windows.some(w => w.remaining !== null || w.old)) return '';
    const now = minute(), [from, to] = bounds(range, now);
    if (have?.id !== item.id || have.stamp !== item.raw.quotaUpdatedAt || have.from > from) fetchFor(item, from);
    if (have.none) return '';
    const windows = item.windows.map(w => ({ ...w, rows: withReading(w, have.windows.find(h => h.seconds === w.seconds)?.rows || [], item.raw.quotaUpdatedAt) }));
    view = { windows, from, to, range };
    return quotaChart({ windows, now, range, failed: have.failed });
  }

  /** Shows the numbers of the moment that somebody points at. */
  function draw() {
    const root = document.querySelector('.trace');
    if (!root || !view) return;
    const { windows, from, to } = view, on = at !== null, place = on ? (at - from) / (to - from) * 100 : 0;
    const find = (sel, el = root) => el.querySelector(sel), cross = find('.trace__cross'), time = find('.trace__time'), area = find('.trace__area');
    if (!on && cross.hidden) return;
    root.classList.toggle('is-pointed', on);
    cross.hidden = time.hidden = !on;
    cross.style.left = place + '%';
    time.style.left = `clamp(46px, ${place}%, 100% - 46px)`;
    time.textContent = on ? date(at) + (range === 'month' ? '' : ' ' + hour(new Date(at * 1000))) : '';
    const said = [time.textContent];
    root.querySelectorAll('.trace__panel').forEach((panel, i) => {
      const w = windows[i], near = on && valueAt(w, at, range), here = find('.trace__here', panel), then = find('.trace__then', panel);
      find('.trace__now', panel).hidden = on;
      then.hidden = !on;
      then.innerHTML = near ? strong(near[0]) : on ? '没有读数' : '';
      said.push(w.name + (near ? `还剩 ${then.textContent}` : '没有读数'));
      if (!here) return;
      here.hidden = !near;
      if (near) { here.style.left = (near[1] - from) / (to - from) * 100 + '%'; here.style.top = 100 - near[0] + '%'; }
    });
    area.setAttribute('aria-valuenow', on ? Math.round(place) : 100);
    area.setAttribute('aria-valuetext', on ? said.join('，') : currentText(windows));
  }
  function point(t) {
    at = t === null || !view ? null : Math.min(view.to, Math.max(view.from, t));
    draw();
  }

  // The pane is drawn again and again, so nothing hangs on its elements.
  function listen(root = document) {
    const area = e => e.target.closest?.('.trace__area');
    const move = e => {
      const el = area(e);
      if (!el || !view) return;
      const box = el.getBoundingClientRect();
      point(view.from + (e.clientX - box.left) / box.width * (view.to - view.from));
    };
    root.addEventListener('pointermove', move);
    root.addEventListener('pointerdown', move);
    root.addEventListener('pointerout', e => { if (area(e) && !area(e).contains(e.relatedTarget)) point(null); });
    root.addEventListener('pointercancel', () => { if (at !== null) point(null); });
    root.addEventListener('focusout', e => { if (area(e)) point(null); });
    // Before the page takes Escape for closing the pane.
    root.addEventListener('keydown', e => {
      if (!area(e) || !view || e.ctrlKey || e.metaKey || e.altKey) return;
      const step = range === 'month' ? DAY : (view.to - view.from) / 96, now = minute(), last = Math.min(now, view.to);
      const to = { ArrowLeft: (at ?? last + step) - step, ArrowRight: Math.min(last, (at ?? last) + step), Home: view.from, End: last }[e.key];
      if (to === undefined && !(e.key === 'Escape' && at !== null)) return;
      e.preventDefault();
      point(to ?? null);
    }, true);
  }

  return {
    html, draw, listen,
    choose(next) { range = next; at = null; },
    retry() { have = null; },
  };
}
