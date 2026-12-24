// Menus of the website: account, one row's rarer actions. A menu is a native
// popover, so Escape, a click elsewhere and the top layer come from the browser,
// and a redraw (morph) does not close it. A browser without popovers shows the
// actions in place.
import { esc } from './format.js';
import { enter } from './motion.js';

/** The button and its menu. items is HTML made of buttons and links. */
export function menu(key, label, items, { icon = 'i-more', cls = 'icon-btn', head = '' } = {}) {
  const id = 'menu-' + String(key).replace(/[^\w-]/g, '_');
  return `<span class="menu-anchor" data-key="${esc(id)}-at"><button type="button" class="${cls}" popovertarget="${esc(id)}" aria-haspopup="menu" aria-label="${esc(label)}">
      <svg class="icon" aria-hidden="true"><use href="#${icon}"></use></svg></button>
    <span class="menu" id="${esc(id)}" popover role="menu" aria-label="${esc(label)}">${head ? `<span class="menu__head">${head}</span>` : ''}${items}</span></span>`;
}
/** One entry. attrs is written by the page, never taken from data unescaped. */
export const menuItem = (attrs, text, { icon = '', danger = false } = {}) =>
  `<button type="button" role="menuitem" class="menu__item${danger ? ' menu__item--danger' : ''}" ${attrs}>${icon ? `<svg class="icon" aria-hidden="true"><use href="#${icon}"></use></svg>` : ''}<span>${text}</span></button>`;

// A dialog closes after the popover. Return focus to a visible button.
export function menuTrigger(control) {
  const id = control?.closest?.('.menu[popover]')?.id;
  return id ? document.querySelector(`[popovertarget="${CSS.escape(id)}"]`) : control;
}

const items = el => [...el.querySelectorAll('.menu__item')].filter(item => !item.disabled && !item.hidden);
const openMenu = () => document.querySelector('.menu:popover-open');

// Only one menu is open. Its place is in a sheet and not on the element, where a
// redraw would take it away.
let sheet;
function place(el) {
  const at = document.querySelector(`[popovertarget="${CSS.escape(el.id)}"]`)?.getBoundingClientRect();
  if (!at) return;
  const { offsetWidth: w, offsetHeight: h } = el, gap = 6, edge = 12;
  const below = at.bottom + gap + h <= innerHeight - edge || at.top < h + gap + edge;
  const x = Math.max(edge, Math.min(at.right - w, innerWidth - w - edge)), y = Math.max(edge, below ? at.bottom + gap : at.top - gap - h);
  if (!sheet) document.adoptedStyleSheets = [...document.adoptedStyleSheets, sheet = new CSSStyleSheet()];
  sheet.replaceSync(`.menu:popover-open { left: ${x}px; top: ${y}px; }`);
}

/** Once per page. */
export function startMenus() {
  if (!globalThis.HTMLElement?.prototype.showPopover) return;
  document.addEventListener('toggle', (e) => {
    const el = e.target;
    if (!el.matches?.('.menu')) return;
    document.querySelector(`[popovertarget="${CSS.escape(el.id)}"]`)?.setAttribute('aria-expanded', String(e.newState === 'open'));
    if (e.newState !== 'open') return;
    place(el);
    enter(el, { y: -4 });
    // The menu has been opened to be used. A pointer shows no ring for this.
    items(el)[0]?.focus({ preventScroll: true });
  }, true);
  document.addEventListener('click', (e) => { e.target.closest?.('.menu__item')?.closest('.menu')?.hidePopover(); });
  document.addEventListener('keydown', (e) => {
    const el = e.target.closest?.('.menu');
    if (!el || !['ArrowDown', 'ArrowUp', 'Home', 'End', 'Tab'].includes(e.key)) return;
    if (e.key === 'Tab') { el.hidePopover(); return; }
    e.preventDefault();
    const list = items(el), n = list.indexOf(document.activeElement);
    list[{ ArrowDown: (n + 1) % list.length, ArrowUp: (n - 1 + list.length) % list.length, Home: 0, End: list.length - 1 }[e.key]]?.focus();
  });
  for (const type of ['scroll', 'resize']) window.addEventListener(type, () => { const el = openMenu(); if (el) place(el); }, { passive: true, capture: true });
}
