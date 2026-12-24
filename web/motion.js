// Motion shared by the portal, the console and the desktop client. Durations and
// curves live in tokens.css only, see docs/motion.md. Everything here explains a
// change that has already happened: no caller waits for an animation, and one
// that is interrupted goes on from where it is.
const page = globalThis.document?.documentElement;
const reduced = globalThis.matchMedia?.('(prefers-reduced-motion: reduce)');

/** Nothing moves: no browser, reduced motion, or the first frame of a window. */
export const still = () => !page?.animate || !!reduced?.matches || page.classList.contains('is-booting');

let tokens;
/** WAAPI timing from the tokens. step 1: colour, 2: selection and entrance, 3: size. */
export function timing(step = 2, curve = 'decel') {
  tokens ??= getComputedStyle(page);
  return { duration: parseFloat(tokens.getPropertyValue('--dur-' + step)) || 0, easing: tokens.getPropertyValue('--ease-' + curve).trim() || 'ease' };
}

const animate = (el, frames, step, curve, extra) => still() || !el?.animate ? null : el.animate(frames, { ...timing(step, curve), ...extra });

/** Something new, coming from x, y pixels away. */
export const enter = (el, { x = 0, y = 0 } = {}, step = 2) =>
  // A page of hundreds of rows is too large a picture to move without a stutter.
  still() || el.offsetHeight > 6000 ? null : animate(el, [{ opacity: 0, transform: `translate(${x}px, ${y}px)` }, { opacity: 1, transform: 'none' }], step);

/** The same place says something else now. */
export const refresh = (el) => animate(el, [{ opacity: 0 }, { opacity: 1 }], 1, 'standard');

/** An icon that turned into another one. */
export const pop = (el) => animate(el, [{ opacity: 0, transform: 'scale(.6)' }, { opacity: 1, transform: 'none' }], 2);

/** A number that went up comes from below, one that went down from above. */
export function tick(el, was, now) {
  const number = text => parseFloat(String(text).replace(/[^\d.-]/g, ''));
  const up = number(now) >= number(was);
  return animate(el, [{ opacity: 0, transform: `translateY(${up ? 6 : -6}px)` }, { opacity: 1, transform: 'none' }], 2);
}

/**
 * A meter moves to its new value. The value itself is moved, since engines
 * disagree about transitions inside a progress element, and so a meter that is
 * drawn anew on the way can go on from there.
 */
export function slide(bar, from, to) {
  slidesOf.get(bar)?.run.cancel();
  slidesOf.delete(bar);
  // Let the browser evaluate the same easing as every other size change.
  const run = from === to ? null : animate(bar, [], 3, 'standard');
  if (!run?.effect?.getComputedTiming) { bar.value = to; return; }
  slidesOf.set(bar, { run, to });
  bar.value = from;
  requestAnimationFrame(function step() {
    if (slidesOf.get(bar)?.run !== run) return;
    if (still() || !bar.isConnected || run.playState === 'finished' || run.playState === 'idle') {
      bar.value = to;
      slidesOf.delete(bar);
      run.cancel();
      return;
    }
    const progress = run.effect.getComputedTiming().progress ?? 0;
    bar.value = from + (to - from) * progress;
    requestAnimationFrame(step);
  });
}
const slidesOf = new WeakMap();

/** Runs change, then lets everything that kept its key slide to its new place. */
export function flip(root, change, selector = '[data-key]') {
  const items = () => still() ? [] : [...root.querySelectorAll(selector)].slice(0, 80);
  const seen = r => r.bottom > 0 && r.top < innerHeight;
  const old = new Map(items().map(el => [el, el.getBoundingClientRect()]));
  change();
  const moved = new Map();
  for (const el of items()) {
    const from = old.get(el);
    if (!from) continue;
    for (const a of el.getAnimations()) if (a.id === 'flip') a.cancel();
    const to = el.getBoundingClientRect(), outer = moved.get(el.parentElement?.closest(selector)) || [0, 0];
    const d = [from.left - to.left, from.top - to.top], x = d[0] - outer[0], y = d[1] - outer[1];
    moved.set(el, d);
    if ((Math.abs(x) > 1 || Math.abs(y) > 1) && (seen(from) || seen(to))) {
      animate(el, [{ transform: `translate(${x}px, ${y}px)` }, { transform: 'none' }], 3, 'standard', { id: 'flip' });
    }
  }
}

let discardExit;
export function clearExit() {
  discardExit?.();
}

/**
 * A dialog that is about to close leaves a picture of itself, which fades out.
 * The dialog itself is over at once: nothing waits, and no code can take the
 * picture for the real thing. (WebKit cannot transition a closing dialog.)
 */
export function fadeAway(dialog) {
  clearExit();
  if (still() || !dialog.open || document.hidden) return;
  const box = dialog.getBoundingClientRect(), look = dialog.cloneNode(true), shade = document.createElement('div');
  const fields = 'input:not([type="password"]), textarea, select', values = dialog.querySelectorAll(fields);
  look.querySelectorAll(fields).forEach((el, i) => {
    if (el.type === 'checkbox' || el.type === 'radio') el.checked = values[i].checked;
    else if (el.type !== 'file') el.value = values[i].value;
  });
  for (const el of [look, ...look.querySelectorAll('*')]) {
    if (el.matches('input[type="password"], [data-sensitive]')) {
      el.removeAttribute('value');
      el.textContent = '';
      if (el.matches('input, textarea')) el.value = '';
    }
    if (el.matches('a')) el.removeAttribute('href');
    if (el.id) el.classList.add('was-' + el.id);
    for (const name of el.getAttributeNames()) {
      if (/^(data-.*|id|name|form|for|autofocus|aria-live)$/.test(name)) el.removeAttribute(name);
    }
    if (/^(alert|status)$/.test(el.getAttribute('role'))) el.removeAttribute('role');
  }
  for (const name of ['open', 'aria-modal', 'aria-labelledby']) look.removeAttribute(name);
  // Without its form nothing in the picture can be sent.
  for (const form of look.querySelectorAll('form')) {
    const box = document.createElement('div');
    box.className = form.className;
    box.append(...form.childNodes);
    form.replaceWith(box);
  }
  look.classList.add('is-leaving');
  shade.className = 'modal-shade';
  for (const el of [look, shade]) { el.inert = true; el.setAttribute('aria-hidden', 'true'); }
  Object.assign(look.style, { left: box.left + 'px', top: box.top + 'px', width: box.width + 'px', height: box.height + 'px' });
  document.body.append(shade, look);
  look.querySelectorAll('.modal__body').forEach((el) => { el.scrollTop = dialog.querySelector('.modal__body').scrollTop; });
  const x = dialog.matches('.error-detail') ? 'translateX(32px)' : 'scale(.98)';
  // The picture and backdrop belong to one exit. A hidden page may stop
  // advancing its animation timeline, and a cancelled run never finishes.
  const clear = () => {
    if (discardExit !== clear) return;
    discardExit = undefined;
    clearTimeout(timer);
    document.removeEventListener('visibilitychange', clear);
    reduced?.removeEventListener('change', clear);
    shade.remove();
    look.remove();
  };
  discardExit = clear;
  const timer = setTimeout(clear, timing(1).duration * 2);
  document.addEventListener('visibilitychange', clear);
  reduced?.addEventListener('change', clear);
  const backdrop = animate(shade, [{ opacity: 1 }, { opacity: 0 }], 1, 'exit');
  const picture = animate(look, [{ opacity: 1, transform: 'none' }, { opacity: 0, transform: x }], 1, 'exit');
  if (!backdrop || !picture) return clear();
  backdrop.oncancel = picture.oncancel = picture.onfinish = clear;
}

// ---------- drawing HTML into what is there already ----------

const ticking = '.quota-card__num, .kpi-card__value, .nav__count, .nav__alert, .shop-balance .num';
// In a row, permissions and status can insert actions ahead of a focused
// or busy button. Its identity is the action, never its column position.
const transient = new Set(['busy', 'done', 'copyText', 'sure']);
function keyOf(node) {
  if (node.nodeType !== 1) return '';
  const key = node.dataset?.key || node.id;
  if (key || node.nodeName !== 'BUTTON') return key || '';
  const action = Object.entries(node.dataset).filter(([name]) => !transient.has(name));
  return action.length ? 'button:' + JSON.stringify(action) : '';
}
const alike = (a, b) => a.nodeType === b.nodeType && (a.nodeType !== 1 ||
  a.nodeName === b.nodeName && keyOf(a) === keyOf(b) && a.classList[0] === b.classList[0] && a.type === b.type);

// Keep the spinner until the request ends, then use the newest server state.
const deferredButtons = new WeakMap();
export function restoreButton(button) {
  const next = deferredButtons.get(button);
  if (!next) return;
  deferredButtons.delete(button);
  patchElement(button, next);
}

// What the page shows by itself is updated. What somebody has typed, ticked,
// chosen or unfolded stays theirs until the page changes the same thing.
function patchElement(el, next, added) {
  if (el.dataset?.busy) { deferredButtons.set(el, next); return; }
  const field = el.nodeName === 'INPUT' || el.nodeName === 'TEXTAREA';
  const level = el.nodeName === 'PROGRESS' ? el.value : null;
  const was = field ? el.defaultChecked : el.nodeName === 'SELECT' ? chosen(el) : null;
  // patchChildren moves new options out of the template.
  const choice = el.nodeName === 'SELECT' ? chosen(next) : null;
  for (const { name } of [...el.attributes]) {
    if (!next.hasAttribute(name) && !(name === 'open' && el.nodeName === 'DETAILS')) el.removeAttribute(name);
  }
  for (const { name, value } of [...next.attributes]) {
    if (el.getAttribute(name) !== value && !(name === 'open' && el.nodeName === 'DETAILS')) el.setAttribute(name, value);
  }
  if (level !== null) {
    // Setting the attribute has set the value. The same goal keeps moving.
    if (!still() && slidesOf.get(el)?.to === next.value) el.value = level;
    else slide(el, level, next.value);
    return;
  }
  if (el.nodeName === 'TEXTAREA') {
    if (el.defaultValue !== next.defaultValue) el.defaultValue = next.defaultValue;
    return;
  }
  if (field && was !== next.defaultChecked) el.checked = next.defaultChecked;
  patchChildren(el, next, added);
  if (el.nodeName === 'SELECT' && was !== choice) el.value = choice;
}
const chosen = select => ([...select.options].find(o => o.defaultSelected) || select.options[0])?.value;

function patchChildren(parent, next, added) {
  const wanted = [...next.childNodes], keys = new Set(wanted.map(keyOf).filter(Boolean));
  const keyed = new Map([...parent.childNodes].filter(keyOf).map(node => [keyOf(node), node]));
  const filled = !!parent.firstChild;
  let at = parent.firstChild;
  for (const node of wanted) {
    while (at && keyOf(at) && !keys.has(keyOf(at))) { const gone = at; at = at.nextSibling; gone.remove(); }
    const key = keyOf(node), found = key ? keyed.get(key) : at;
    if (found && alike(found, node)) {
      if (found === at) at = at.nextSibling;
      else parent.insertBefore(found, at);
      if (node.nodeType === 1) patchElement(found, node, added);
      else if (found.nodeValue !== node.nodeValue) {
        const old = found.nodeValue, holder = found.parentElement;
        found.nodeValue = node.nodeValue;
        if (old.trim() && holder?.matches(ticking)) tick(holder, old, node.nodeValue);
      }
    } else {
      parent.insertBefore(node, at);
      if (filled && node.nodeType === 1) added?.push(node);
    }
  }
  while (at) { const gone = at; at = at.nextSibling; gone.remove(); }
}

/**
 * Draws html into root and touches only what differs, so that focus, selection,
 * an open list, a half filled field and a running transition survive a redraw.
 * Repeated blocks need a data-key. prepare completes the new content first.
 */
export function morph(root, html, prepare) {
  if (!globalThis.HTMLTemplateElement || !(root instanceof Element) || !root.firstChild) {
    root.innerHTML = html;
    prepare?.(root);
    return;
  }
  const next = document.createElement('template');
  next.innerHTML = html;
  prepare?.(next.content);
  const added = still() ? null : [];
  patchChildren(root, next.content, added);
  // Complete all DOM writes before measuring. A large batch appears at once.
  if (!added || added.length > 80) return;
  const visible = added.filter(el => {
    const r = el.getBoundingClientRect();
    return r.bottom > 0 && r.top < innerHeight && r.height <= 6000;
  });
  for (const el of visible) animate(el, [{ opacity: 0 }, { opacity: 1 }], 2);
}

// ---------- selection ----------

const choices = '.segmented__item, .nav__item';
const groups = '.segmented, .nav';
const slides = new WeakMap(); // group: { el, box, from, run }
const boxOf = el => [el.offsetLeft, el.offsetTop, el.offsetWidth, el.offsetHeight];

function current(slide) {
  const p = slide.run?.playState === 'running' ? slide.run.effect.getComputedTiming().progress ?? 1 : 1;
  return slide.box.map((v, i) => slide.from ? slide.from[i] + (v - slide.from[i]) * p : v);
}

function glide(group, el, before) {
  // Engines that ignore pseudoElement would move the whole button.
  if (!globalThis.KeyframeEffect || !('pseudoElement' in KeyframeEffect.prototype) || still()) return;
  if (!el.offsetParent) { slides.delete(group); return; }
  const old = before || slides.get(group), box = boxOf(el);
  const slide = { el, box };
  slides.set(group, slide);
  if (!old || old.el === el) return;
  const from = current(old), [x, y, w, h] = from;
  old.run?.cancel();
  slide.from = from;
  slide.run = animate(el, [{ transform: `translate(${x - box[0]}px, ${y - box[1]}px)`, width: w + 'px', height: h + 'px' },
    { transform: 'none', width: box[2] + 'px', height: box[3] + 'px' }], 2, 'standard', { pseudoElement: '::before' });
}

// The highlight belongs to the group: it slides from one choice to the next,
// also when the group itself was drawn again.
function watchChoices() {
  new MutationObserver((records) => {
    const gone = new Map();
    for (const r of records) {
      for (const node of r.removedNodes) {
        if (node.nodeType !== 1) continue;
        for (const group of [node, ...node.querySelectorAll(groups)]) if (group.id && slides.has(group)) gone.set(group.id, slides.get(group));
      }
    }
    for (const r of records) {
      if (r.type === 'attributes') {
        const el = r.target;
        if (!el.isConnected || !el.matches(choices)) continue;
        const group = el.closest(groups), had = / is-active /.test(` ${r.oldValue} `), has = el.classList.contains('is-active');
        if (!group || had === has) continue;
        if (had && !slides.has(group)) slides.set(group, { el, box: boxOf(el) });
        if (has) glide(group, el);
      }
      for (const node of r.addedNodes) {
        if (node.nodeType !== 1 || !node.isConnected) continue;
        for (const group of [node, ...node.querySelectorAll(groups)]) {
          const el = group.matches(groups) && group.querySelector('.is-active');
          if (el) glide(group, el, gone.get(group.id));
        }
      }
    }
  }).observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ['class'], attributeOldValue: true });
}

// ---------- size ----------

/** A box whose height follows its content. Resizing the window stays direct. */
export function fluid(el) {
  if (!globalThis.ResizeObserver || !globalThis.MutationObserver || !el?.animate) return;
  let height = 0, goal = 0, run = null;
  const closed = () => el.nodeName === 'DIALOG' && !el.open;
  new ResizeObserver(() => { if (!run) height = closed() ? 0 : el.offsetHeight; }).observe(el);
  new MutationObserver(() => {
    if (closed()) { run?.cancel(); run = null; height = 0; delete el.dataset.fluid; return; }
    const from = run ? el.offsetHeight : height, time = run?.currentTime;
    run?.cancel();
    const to = el.offsetHeight;
    if (run && to === goal && !still()) { run.play(); run.currentTime = time; return; }
    run = null;
    delete el.dataset.fluid;
    height = goal = to;
    if (!from || !to || Math.abs(to - from) < 2) return;
    const mine = run = animate(el, [{ height: from + 'px' }, { height: to + 'px' }], 3, 'standard');
    if (!mine) return;
    el.dataset.fluid = '';
    mine.onfinish = () => {
      if (run !== mine) return;
      run = null;
      height = el.offsetHeight;
      delete el.dataset.fluid;
    };
  }).observe(el, { subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ['hidden', 'open'] });
}

/**
 * A second click meant for the button that opened a window must not pay in it.
 * opened() starts anew. deliberate(event) tells whether the press behind a click
 * or a submit came at least wait ms after the window could be seen. What counts
 * is when the finger went down: a page that is busy handles the press later.
 */
export function pressGuard(el, wait = 500) {
  const frame = globalThis.requestAnimationFrame ?? ((fn) => fn());
  // When the pointer and the key that counts went down. A key that was already
  // down when the window came only repeats itself here, and never counts.
  let seen = Infinity, turn = 0, pointer, key, pressed;
  const acts = (e) => e.key === 'Enter' || e.key === ' ';
  const on = (type, run) => el.addEventListener(type, run, true);
  on('pointerdown', (e) => { pointer = e.timeStamp; });
  on('keydown', (e) => { if (acts(e)) key = e.repeat ? key ?? -Infinity : e.timeStamp; });
  on('keyup', (e) => { if (acts(e)) setTimeout(() => { key = undefined; }); }); // the space bar clicks now
  // A click without a pointer comes from a key, or from a tool that reads the
  // screen. A submit follows in the same turn and does not say what it was.
  on('click', (e) => {
    pressed = e.detail ? pointer : key;
    if (e.detail) pointer = undefined;
    setTimeout(() => { pressed = undefined; });
  });
  return {
    opened() {
      const mine = ++turn;
      seen = Infinity;
      pointer = key = pressed = undefined; // of the window before
      // The second frame begins when the first has been drawn.
      frame(() => frame(() => { if (mine === turn) seen = performance.now(); }));
    },
    deliberate: (e) => !wait || ((e.type === 'keydown' ? key : pressed) ?? e.timeStamp) >= seen + wait,
  };
}

/** Once for a page of the portal or the console. */
export function startMotion() {
  if (!globalThis.MutationObserver || !page?.animate) return;
  for (const group of document.querySelectorAll(groups)) {
    const el = group.querySelector('.is-active');
    if (el?.offsetParent) glide(group, el);
  }
  watchChoices();
  for (const el of document.querySelectorAll('dialog.modal, .auth-card')) fluid(el);
}

// ---------- elements that are built anew (desktop client) ----------

const look = (el) => {
  const s = getComputedStyle(el), bar = 'bar' in el.dataset; // a progress line made of a box
  return { el, bg: s.backgroundColor, ink: s.color, text: el.textContent, state: el.className + !!el.disabled,
    width: bar && s.width, icon: el.querySelector('use')?.getAttribute('href') };
};

/**
 * Runs a redraw that replaces its elements. What kept its data-fkey goes on
 * from how it looked, and what was not there before appears.
 */
export function carry(root, draw) {
  if (still() || !root.isConnected) return draw();
  const parts = () => root.querySelectorAll('[data-fkey], [data-part]');
  const name = el => el.dataset.fkey || el.dataset.part;
  const old = new Map([...parts()].map(el => [name(el), look(el)])), bars = new Map([...root.querySelectorAll('progress[data-bar]')].map(el => [el.dataset.bar, el.value]));
  const filled = !!root.firstElementChild;
  const result = draw();
  for (const el of parts()) {
    const was = old.get(name(el));
    if (!was) { if (filled && 'enter' in el.dataset) enter(el); continue; }
    if (was.el === el) continue;
    const now = look(el);
    // The same state in another colour is only the pointer, which comes back.
    if (was.state !== now.state && (was.bg !== now.bg || was.ink !== now.ink)) {
      animate(el, [{ backgroundColor: was.bg, color: was.ink }, { backgroundColor: now.bg, color: now.ink }], 2, 'standard');
    }
    if (now.width && was.width !== now.width) animate(el, [{ width: was.width }, { width: now.width }], 3, 'standard');
    const icon = was.icon !== now.icon && el.querySelector('svg');
    if (icon) (icon.classList.contains('spinner') ? refresh : pop)(icon);
    else if (was.text !== now.text && 'part' in el.dataset) refresh(el);
  }
  for (const bar of root.querySelectorAll('progress[data-bar]')) {
    const from = bars.get(bar.dataset.bar);
    if (from !== undefined) slide(bar, from, bar.value);
  }
  return result;
}
