// Loaded only when a customer opens the card. No portal state or raw API
// responses cross the boundary into the renderer.
import { api } from './api.js';
import { bjDate, USAGE_TZ } from './format.js';
import { inviteLink } from './shop.js';
import { qrMatrix } from './qr.js';
import { drawCard } from './usage-art.js';

const dayMs = 86400000;
const periods = { week: '本周', month: '本月' };

export function cardRange(period, now) {
  const today = bjDate(now);
  const date = new Date(today);
  const daysBack = period === 'week' ? (date.getUTCDay() + 6) % 7 : date.getUTCDate() - 1;
  return {
    from: Date.parse(today + 'T00:00:00+08:00') - daysBack * dayMs,
    to: Math.floor(now) + 1, tz: USAGE_TZ, granularity: 'day', includeEstimated: false,
  };
}

export function displayTokens(total) {
  if (total < 10000) return { number: total.toLocaleString('en-US'), unit: 'Token' };
  // Carry rounding at the unit boundary instead of displaying 10000 万.
  const yi = total >= 99999500;
  return { number: String(Math.round(total / (yi ? 10000000 : 1000)) / 10), unit: yi ? '亿 Token' : '万 Token' };
}

export function cardStats(report, period, range) {
  const total = report?.summary?.formal?.observedTotal;
  if (!report?.available || !Number.isSafeInteger(total) || !Array.isArray(report.daily)) throw new Error('Invalid report');
  const days = new Map();
  for (const { bucket, formal } of report.daily) {
    const count = formal?.observedTotal;
    if (!Number.isSafeInteger(count) || count < 0 || days.has(bucket)) throw new Error('Invalid daily total');
    days.set(bucket, count);
  }
  let first, last, peak, max = 0, run = 0, longest = 0, sum = 0;
  for (let ms = range.from; ms < range.to; ms += dayMs) {
    const date = bjDate(ms), count = days.get(date) || 0;
    if (!count) { run = 0; continue; }
    first ??= date;
    last = date;
    if (count > max) { max = count; peak = date; }
    longest = Math.max(longest, ++run);
    sum += count;
  }
  if (sum !== total) throw new Error('Inconsistent report');
  if (!total) return null;
  const single = first === last;
  const end = last.slice(first.slice(0, 4) === last.slice(0, 4) ? 5 : 0);
  return {
    ...displayTokens(total),
    dates: (single ? first : first + ' – ' + end).replaceAll('-', '.'),
    single: single ? periods[period] + '已记录 1 天' : '',
    busiest: Number(peak.slice(5, 7)) + ' 月 ' + Number(peak.slice(8)) + ' 日',
    streak: longest > 1 ? longest + ' 天' : '',
  };
}

export function cardInvite(code, { hostname, origin }) {
  if (typeof code !== 'string' || !/^[A-HJKMNP-Z2-9]{10}$/.test(code) ||
      hostname.startsWith('[') || /^[\d.]+$/.test(hostname)) return null;
  const matrix = qrMatrix(inviteLink(code, origin));
  return matrix ? { code, matrix } : null;
}

export function pickStyle(previous) {
  if (previous == null) return Math.floor(Math.random() * 3);
  return (previous + 1 + Math.floor(Math.random() * 2)) % 3;
}

const body = `<div class="usage-card">
  <div class="usage-card__settings">
    <div class="segmented" role="group" aria-label="战报时间">
      ${Object.entries(periods).map(([key, name]) => `<button type="button" class="segmented__item" data-period="${key}">${name}</button>`).join('')}
    </div>
    <label class="checkbox-row" hidden><input type="checkbox" checked>附上邀请码</label>
  </div>
  <div class="usage-card__preview" role="status" data-sensitive></div>
</div>`;

const foot = `<div class="usage-card__actions">
  <button type="button" class="link-btn" data-change>换一款</button>
  <button type="button" class="btn" data-copy-card><svg class="icon" aria-hidden="true"><use href="#i-copy"></use></svg>复制图片</button>
  <button type="button" class="btn btn--primary" data-save><svg class="icon" aria-hidden="true"><use href="#i-download"></use></svg>保存 PNG</button>
</div>`;

// The portal allows data: images but not blob: URLs or data: fetches.
// Encode once for long-press and download. Decode those same bytes only on copy.
function pngBlob(src) {
  const raw = atob(src.slice(src.indexOf(',') + 1));
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i);
  return new Blob([bytes], { type: 'image/png' });
}

export function showUsageCard({ modal, openModal, trigger, now }) {
  let period, style = pickStyle(), stats, invite, frame;
  openModal('Codex 战报', body, foot, trigger, { onClose: release });
  const dialog = document.querySelector('#portal-modal');
  const preview = dialog.querySelector('.usage-card__preview');
  const checkbox = dialog.querySelector('input');
  const actions = dialog.querySelector('.usage-card__actions');
  const change = dialog.querySelector('[data-change]');
  const copy = dialog.querySelector('[data-copy-card]');
  const save = dialog.querySelector('[data-save]');
  const tabs = dialog.querySelectorAll('[data-period]');

  function release() {
    if (!frame) return;
    frame.onerror = null;
    frame.removeAttribute('src');
    frame.removeAttribute('alt');
    frame.remove();
    frame = null;
  }

  function clear(message) {
    release();
    actions.hidden = true;
    copy.disabled = save.disabled = change.disabled = true;
    preview.textContent = message;
    modal.announce('');
  }

  function fail() {
    clear('');
    checkbox.parentElement.hidden = true;
    preview.innerHTML = '<div class="empty">战报生成失败<button type="button" class="btn">重试</button></div>';
    preview.querySelector('button').onclick = () => load(period);
  }

  function draw() {
    release();
    modal.announce('');
    try {
      const attached = checkbox.checked && invite;
      const canvas = drawCard(stats, style, attached);
      const image = new Image();
      try {
        image.src = canvas.toDataURL('image/png');
      } finally {
        // Drop the full backing store promptly on memory-constrained phones.
        canvas.width = 0;
      }
      image.alt = [stats.dates, stats.number + ' ' + stats.unit,
        stats.single || '最忙的一天 ' + stats.busiest, stats.streak && '最长连续使用 ' + stats.streak,
        attached && '邀请码 ' + attached.code].filter(Boolean).join('，');
      image.onerror = () => { if (frame === image) fail(); };
      preview.replaceChildren(image);
      frame = image;
      actions.hidden = false;
      change.disabled = copy.disabled = save.disabled = false;
    } catch { fail(); }
  }

  async function load(next) {
    const task = modal.nextTask();
    if (!task) return;
    period = next;
    clear('正在生成…');
    checkbox.parentElement.hidden = true;
    for (const tab of tabs) {
      const active = tab.dataset.period === period;
      tab.classList.toggle('is-active', active);
      tab.setAttribute('aria-pressed', String(active));
    }
    try {
      const range = cardRange(period, now());
      const [report, code] = await Promise.all([
        api.getUsageReport({ ...range, view: 'customer' }, task),
        api.invite({ signal: task.signal, timeoutMs: 5000 }).then(v => v.shareCode).catch(() => null),
      ]);
      if (!modal.isCurrent(task)) return;
      stats = cardStats(report, period, range);
      if (!stats) return clear(periods[period] + '还没有用量');
      invite = cardInvite(code, location);
      checkbox.parentElement.hidden = !invite;
      draw();
    } catch { modal.update(task, fail); }
  }

  for (const tab of tabs) tab.onclick = () => {
    if (tab.dataset.period !== period) load(tab.dataset.period);
  };
  change.onclick = () => { style = pickStyle(style); draw(); };
  checkbox.onchange = draw;
  save.onclick = () => {
    try {
      const a = document.createElement('a');
      a.href = frame.src;
      a.download = 'Codex-' + stats.dates.slice(0, 10).replaceAll('.', '-') + '.png';
      a.click();
    } catch { modal.announce('保存失败，请复制图片'); }
  };
  copy.onclick = async () => {
    const image = frame, task = modal.taskToken;
    try {
      if (!navigator.clipboard?.write || !globalThis.ClipboardItem) throw new Error('Unsupported clipboard');
      const blob = pngBlob(image.src);
      await navigator.clipboard.write([new ClipboardItem({ 'image/png': blob })]);
      if (frame === image) modal.announce('图片已复制', task);
    } catch {
      if (frame === image) modal.announce('复制失败，请保存 PNG', task);
    }
  };
  load('week');
}
