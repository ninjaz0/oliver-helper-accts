// Render server-selected notices. Only actions known here can navigate.
import { esc } from './format.js';
import { morph } from './motion.js';

export const officialURL = 'https://status.openai.com/';
const icon = paths => `<svg class="icon" viewBox="0 0 24 24" aria-hidden="true">${paths}</svg>`;
const symbols = {
  outage: icon('<circle cx="12" cy="12" r="9"/><path d="M12 7.5v5.4m0 3.5v.1"/>'),
  degraded: icon('<path d="M10.1 4.8a2.2 2.2 0 0 1 3.8 0l8 13.4a1.9 1.9 0 0 1-1.7 2.8H3.8a1.9 1.9 0 0 1-1.7-2.8zM12 9v4.5m0 3.4v.1"/>'),
  arrow: icon('<path d="M5.5 18.5 18 6M6.5 6H18v11.5"/>'),
  announcement: icon('<path d="M3 10v4a1 1 0 0 0 1 1h4l10 4V5L8 9H4a1 1 0 0 0-1 1ZM8 9v6m-3 0 1.2 5h3l-1-5M21 10v4"/>'),
};

export function bannerHTML(b, preview = false) {
  const label = `<span class="bulletin__text">${esc(b.text)}</span><span class="bulletin__short">${esc(b.compactText || b.text)}</span>`;
  if (b.kind === 'incident' && b.action === 'openai_status' && ['degraded', 'outage'].includes(b.level)) {
    const content = `${symbols[b.level]}${label}${symbols.arrow}`;
    const attrs = `class="bulletin bulletin--${b.level}" data-key="incident"`;
    return preview ? `<div ${attrs}>${content}</div>` :
      `<a ${attrs} href="${officialURL}" target="_blank" rel="noopener noreferrer" aria-label="${esc(b.text)}，查看 OpenAI 官方状态">${content}</a>`;
  }
  if (b.kind !== 'announcement' || b.action !== 'detail' || !['normal', 'important'].includes(b.level)) return '';
  return `<div class="bulletin bulletin--${b.level}" data-key="announcement">
    <button type="button" data-bulletin="detail">${symbols.announcement}${label}${icon('<path d="m9 6 6 6-6 6"/>')}</button>
    ${b.more > 0 ? `<button type="button" data-bulletin="more">还有 ${esc(b.more)} 条</button>` : ''}
    ${b.dismissible ? `<button type="button" data-bulletin="dismiss" aria-label="关闭公告">${icon('<path d="m6 6 12 12M6 18 18 6"/>')}</button>` : ''}</div>`;
}

// The server orders items of the same priority. The announcement controller
// owns opening details and acknowledging (id, revision), never the incident.
export function visibleBanners(rows, now) {
  const valid = (Array.isArray(rows) ? rows : []).filter(b => b?.id && typeof b.text === 'string' &&
    b.text.trim() && Date.parse(b.expiresAt) > now && bannerHTML(b));
  const find = level => valid.find(b => b.level === level);
  return [find('outage') || find('degraded'), find('important') || find('normal')].filter(Boolean);
}

export function createBanners(root, onAnnouncement) {
  let timer, current, checkExpiry;
  root.addEventListener('click', e => {
    const action = e.target.closest('[data-bulletin]')?.dataset.bulletin;
    if (action && current) onAnnouncement?.(action, current);
  });
  function show(rows, clock) {
    clearTimeout(timer);
    checkExpiry = undefined;
    const now = clock ? clock.now() + clock.uncertaintyMs() : Infinity;
    const active = visibleBanners(rows, now).filter(b => b.kind === 'incident' || onAnnouncement);
    current = active.find(b => b.kind === 'announcement');
    morph(root, active.map(b => bannerHTML(b)).join(''));
    if (active.length) {
      const left = Math.min(...active.map(b => Date.parse(b.expiresAt))) - now;
      checkExpiry = () => show(active, clock);
      timer = setTimeout(checkExpiry, Math.min(Math.ceil(left), 2147483647));
    }
  }
  return { show, clear: () => show([]), recheck: () => checkExpiry?.() };
}
