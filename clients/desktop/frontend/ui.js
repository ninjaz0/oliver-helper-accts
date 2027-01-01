// ui.js — shared runtime bridge, DOM helpers and Graphite Tonal components.
// Every user-visible business string comes from Go (view.go / update_state); this
// module only maps fields to components (docs/desktop-ui-design.md §0.1).
import { Call, Clipboard, Events } from '/wails/runtime.js';
import { carry, enter, pop, pressGuard, refresh, still } from './motion.js';

export { carry, enter, pop, refresh, still };

const BRIDGE = 'main.Bridge.Call';
const SVGNS = 'http://www.w3.org/2000/svg';

export const root = document.documentElement;
export const WINDOW = root.dataset.window;
export const isMac = () => root.dataset.platform !== 'windows';

// No expand/slide transitions until the first frame has been reported (§7.2).
root.classList.add('is-booting');
export function finishBoot() {
  requestAnimationFrame(() => requestAnimationFrame(() => root.classList.remove('is-booting')));
}

// ---------- runtime ----------

export async function call(method, params) {
  try {
    return await Call.ByName(BRIDGE, method, params ?? {});
  } catch (e) {
    throw new Error(errorText(e));
  }
}

/** Copies text through the shell: a WebView refuses clipboard writes after an await. */
export async function copyText(text) {
  try { await Clipboard.SetText(text); } catch { throw new Error('复制失败，请重试'); }
}

/** Copies a password or a code: kept off clipboard history and cleared after ttlMs. */
export const copySecret = (text, ttlMs) => call('copy_secret', { text, ttlMs: Math.floor(ttlMs) });

window.attachErrorLog(item => call('record_ui_error', item).catch(() => {}));

export function errorText(e) {
  if (!e) return '操作失败';
  if (typeof e === 'string') return e;
  return e.message || String(e);
}

/** Subscribes to a Wails event and passes its data payload. */
export function on(name, fn) {
  return Events.On(name, (ev) => fn(ev ? ev.data : undefined));
}

export function onWindow(name, fn) {
  return on(name, payload => {
    if (payload?.window === WINDOW && WINDOW) fn(payload);
  });
}

export function setTheme(theme) {
  if (theme === 'light' || theme === 'dark') root.dataset.theme = theme;
  else delete root.dataset.theme;
}

/** Applies a ui:env / get_desktop_state payload to the root attributes (§1, §7.3). */
export function applyEnv(env) {
  if (!env) return;
  if (env.platform) root.dataset.platform = env.platform === 'windows' ? 'windows' : 'mac';
  const bd = (env.backdrops && env.backdrops[WINDOW]) || env.backdrop;
  if (bd) root.dataset.backdrop = bd === 'solid' ? 'solid' : 'translucent';
  if ('theme' in env) setTheme(env.theme);
}

// ---------- DOM ----------

const PROPS = new Set(['disabled', 'hidden', 'value', 'checked', 'tabIndex', 'id', 'type', 'title', 'placeholder']);

/** h(tag, props, ...children). Never uses innerHTML. */
export function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = v;
      else if (k === 'on') for (const [ev, fn] of Object.entries(v)) el.addEventListener(ev, fn);
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'css') for (const [p, val] of Object.entries(v)) el.style.setProperty(p, val);
      else if (PROPS.has(k)) el[k] = v;
      else el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  append(el, kids);
  return el;
}

function append(el, kids) {
  for (const k of kids) {
    if (k == null || k === false) continue;
    if (Array.isArray(k)) append(el, k);
    else el.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
}

/** Null-safe replaceChildren (the DOM API would insert the text "null"). */
export function fill(parent, ...kids) {
  parent.replaceChildren(...kids.flat(Infinity).filter((k) => k != null && k !== false));
  return parent;
}

export function icon(name, cls) {
  const svg = document.createElementNS(SVGNS, 'svg');
  svg.setAttribute('class', 'icon' + (cls ? ' ' + cls : ''));
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('focusable', 'false');
  const use = document.createElementNS(SVGNS, 'use');
  use.setAttribute('href', 'icons.svg#i-' + name);
  svg.append(use);
  return svg;
}

export function spinner(cls) {
  return icon('spinner', 'spinner' + (cls ? ' ' + cls : ''));
}

export function brand(size) {
  const svg = document.createElementNS(SVGNS, 'svg');
  svg.setAttribute('class', `brand-mark brand-mark--${size}`);
  svg.setAttribute('viewBox', '0 0 64 64');
  svg.setAttribute('aria-hidden', 'true');
  const use = document.createElementNS(SVGNS, 'use');
  use.setAttribute('href', 'icons.svg#i-brand');
  svg.append(use);
  return svg;
}

/**
 * Makes parent's children exactly `nodes` without detaching nodes that are kept,
 * so persistent elements (drawers, inputs) keep focus, values and transitions.
 */
export function reconcile(parent, nodes) {
  nodes = nodes.filter(Boolean);
  const keep = new Set(nodes);
  for (const c of [...parent.childNodes]) if (!keep.has(c)) c.remove();
  nodes.forEach((n, i) => {
    const cur = parent.childNodes[i];
    if (cur !== n) parent.insertBefore(n, cur || null);
  });
}

// A press takes a moment. A redraw in the middle of it would take the button
// away and the click with it, so it waits until the finger is up.
let pressed = false;
const afterPress = new Set();
function released() {
  if (!pressed) return;
  pressed = false;
  setTimeout(() => {
    const list = [...afterPress];
    afterPress.clear();
    for (const fn of list) fn();
  });
}
// Windows that open by themselves set the focus. Some webviews draw its ring then
// even if the user has only used the mouse, so app.css goes by this.
document.addEventListener('keydown', () => { delete root.dataset.pointer; }, true);
document.addEventListener('pointerdown', e => {
  root.dataset.pointer = '';
  if (e.isPrimary === false) return;
  released();
  const button = e.target.closest?.('button');
  pressed = e.button === 0 && !!button && !button.disabled;
}, true);
// Releasing outside a webview can lose pointerup. Resume as soon as the
// pointer leaves, comes back with no button down, or the window is hidden.
document.addEventListener('pointermove', e => { if (!e.buttons) released(); }, true);
document.addEventListener('pointerleave', released);
for (const name of ['pointerup', 'pointercancel', 'lostpointercapture', 'visibilitychange']) {
  document.addEventListener(name, released, true);
}
globalThis.window?.addEventListener?.('blur', released);

/** Whether draw has to wait for the end of a press. It is then called by itself. */
export function pressing(draw) {
  if (pressed) afterPress.add(draw);
  return pressed;
}

/** The first press of a button that destroys something only asks, and forgets the question soon. */
export function sure(b, question) {
  if (b.dataset.sure) return true;
  const text = b.textContent;
  const forget = () => {
    clearTimeout(timer);
    delete b.dataset.sure;
    if (b.isConnected && !b.disabled) b.textContent = text;
  };
  const timer = setTimeout(forget, 4000);
  b.addEventListener('blur', forget, { once: true });
  b.dataset.sure = 'yes';
  b.textContent = question;
  return false;
}

/** Rebuilds a region, restores focus to the element with the same data-fkey and
 * lets what is still there go on from how it looked. */
export function preserveFocus(container, fn) {
  const a = document.activeElement;
  const key = a && container.contains(a) ? a.dataset.fkey : undefined;
  carry(container, fn);
  if (key && !container.contains(document.activeElement)) {
    const next = container.querySelector(`[data-fkey="${CSS.escape(key)}"]`);
    if (next && !next.disabled) next.focus({ preventScroll: true });
  }
}

export function setDrawer(el, open) {
  el.classList.toggle('is-open', !!open);
  el.inert = !open;
}

// ---------- buttons ----------

const busyWidths = new Map();

/**
 * btn({label, icon, variant, size, block, iconOnly, title, disabled, busy, busyLabel, ext, fkey, onClick})
 * variant: primary | secondary | tonal | ghost | danger | danger-ghost
 */
export function btn(o) {
  const cls = ['btn'];
  if (o.variant) cls.push('btn--' + o.variant);
  if (o.size) cls.push('btn--' + o.size);
  if (o.block) cls.push('btn--block');
  if (o.iconOnly) cls.push('btn--icon');
  if (o.busy) cls.push('is-busy');
  if (o.cls) cls.push(o.cls);
  const b = h('button', {
    type: 'button', class: cls.join(' '), title: o.title, 'aria-label': o.iconOnly ? (o.ariaLabel || o.title) : o.ariaLabel,
    disabled: !!(o.disabled || o.busy), 'aria-busy': o.busy ? 'true' : null, dataset: o.fkey ? { fkey: o.fkey } : null,
    'aria-haspopup': o.haspopup, 'aria-expanded': o.haspopup ? 'false' : null,
  });
  if (o.busy) {
    b.append(spinner(), o.busyLabel || o.label || '');
    const w = o.fkey && busyWidths.get(o.fkey);
    if (w) b.style.minWidth = w + 'px';
  } else {
    if (o.icon) b.append(icon(o.icon));
    if (!o.iconOnly && o.label) b.append(o.label);
    if (o.ext) b.append(icon('external', 'btn__ext'));
  }
  if (o.onClick) {
    b.addEventListener('click', (e) => {
      if (o.fkey) busyWidths.set(o.fkey, b.offsetWidth);
      o.onClick(e, b);
    });
  }
  return b;
}

/** Icon + busy label for a view.primaryActions entry. */
export function actionIcon(a) {
  switch (a.id) {
    case 'pull_now': return a.label === '刷新' ? 'refresh' : 'sync';
    case 'voluntary_return': return a.label === '重试归还' ? 'refresh' : 'return';
    case 'restore_personal': return 'log-out';
    case 'login': return 'log-in';
    default: return null;
  }
}

export function actionBusyLabel(a) {
  switch (a.id) {
    case 'voluntary_return': return '归还中…';
    case 'restore_personal': return '退出中…';
    default: return a.label + '中…';
  }
}

// ---------- status pill (§5.4) ----------

export function statusPill(view) {
  const tone = (view && view.pillTone) || 'idle';
  return h('span', { class: `pill pill--${tone}`, role: 'status', dataset: { part: 'pill' } },
    h('span', { class: 'pill__dot', 'aria-hidden': 'true' }),
    (view && view.statusText) || '未登录');
}

export function budgetRows(view) {
  return (view?.budgets || []).map((b) => h('div', { class: 'row personal-budget num personal-budget--' + b.tone },
    h('div', { class: 'personal-budget__head' },
      h('span', { class: 'ellipsis', title: b.name }, b.name),
      h('span', { class: 'personal-budget__balance' }, b.balance)),
    b.percent >= 0 ? h('progress', { max: 100, value: b.percent, 'aria-label': b.detail, dataset: { bar: b.name } }) : null,
    h('div', {}, b.detail),
    b.footnote ? h('div', { class: 'personal-budget__time' }, b.footnote) : null,
  ));
}

// ---------- account rows (§5.2) ----------

/**
 * accountRow(item, {mode: 'popover'|'settings', switching, onClick, actions})
 * actions: extra nodes for the settings variant (switch button, ⋯ menu).
 */
export function accountRow(item, o) {
  const cloud = item.source === 'cloud';
  const quietMeta = !cloud;
  const sub = cloud ? item.subtitle : '';
  const meta = cloud ? item.remaining : item.subtitle;
  const cls = ['acct-row'];
  if (item.isActive) cls.push('is-active');
  if (o.switching) cls.push('is-switching');
  if (o.disabled) cls.push('is-disabled');
  if (sub) cls.push('has-sub');
  const clickable = o.mode === 'popover' && !item.isActive && !o.disabled;
  if (clickable) cls.push('is-clickable');

  const lead = h('span', { class: 'acct-row__lead', 'aria-hidden': 'true' },
    o.switching ? spinner() : icon(cloud ? 'cloud' : 'laptop', 'icon--15'));
  const text = h('span', { class: 'acct-row__text' },
    h('span', { class: 'acct-row__title', title: item.title }, item.title),
    sub ? h('span', { class: 'acct-row__sub', title: sub }, sub) : null);
  const metaEl = meta ? h('span', { class: 'acct-row__meta num' + (quietMeta ? ' is-quiet' : '') }, meta) : null;
  const check = h('span', { class: 'acct-row__check', 'aria-hidden': 'true' },
    item.isActive ? icon('check-circle-solid', 'check-solid') : null);

  const tag = o.mode === 'popover' ? 'button' : 'div';
  const row = h(tag, {
    class: cls.join(' '),
    type: tag === 'button' ? 'button' : null,
    // The account in use cannot be chosen again, but it is not greyed out.
    disabled: tag === 'button' && (o.disabled || item.isActive),
    role: tag === 'button' ? null : 'listitem',
    'aria-current': item.isActive ? 'true' : null,
    'aria-label': [item.title, sub, meta, item.isActive ? '当前使用' : ''].filter(Boolean).join('，'),
    dataset: { fkey: 'row:' + item.id, rowId: item.id },
  }, lead, text, metaEl);
  if (o.actions && o.actions.length) row.append(h('span', { class: 'acct-row__act' }, o.actions));
  row.append(check);
  if (clickable && o.onClick) row.addEventListener('click', () => o.onClick(item, row));
  return row;
}

export function groupHeader(label, trailing) {
  return h('div', { class: 'group-h' }, h('span', null, label), trailing || null);
}

/** Swap chip (§5.3). state: available | pending. */
export function swapChip(swap, { disabled, onClick, fkey } = {}) {
  if (!swap || swap.state === 'hidden') return null;
  const pending = swap.state === 'pending';
  const b = h('button', {
    type: 'button', class: 'chip' + (pending ? ' is-pending' : ''),
    'aria-disabled': pending ? 'true' : null, disabled: !pending && !!disabled,
    dataset: { fkey: fkey || 'swap-chip' },
  }, icon(pending ? 'hourglass' : 'swap'), pending ? '审核中' : swap.label || '申请换号');
  if (!pending && onClick) b.addEventListener('click', onClick);
  return b;
}

// ---------- drawers (§5.5) ----------

/** Persistent confirm drawer: {text, confirmLabel, onConfirm, onCancel}. */
export function confirmDrawer(o) {
  const textEl = h('div', { class: 'drawer__text' }, o.text || '');
  const btns = h('div', { class: 'drawer__btns' });
  const panel = h('div', { class: 'drawer__panel' }, textEl, btns);
  const el = h('div', { class: 'drawer' + (o.gapless ? ' drawer--gapless' : '') }, h('div', { class: 'drawer__inner' }, panel));
  el.inert = true;
  const api = {
    el,
    busy: false,
    render(p = {}) {
      if (p.text != null) textEl.textContent = p.text;
      const label = p.confirmLabel || o.confirmLabel;
      reconcileButtons(btns, [
        btn({ label: '取消', variant: 'ghost', size: 'sm', fkey: o.key + ':cancel', disabled: api.busy, onClick: () => o.onCancel() }),
        btn({ label, variant: 'primary', size: 'sm', fkey: o.key + ':ok', busy: api.busy, busyLabel: o.busyLabel, onClick: () => o.onConfirm() }),
      ]);
    },
  };
  api.render();
  return api;
}

function reconcileButtons(parent, nodes) {
  preserveFocus(parent, () => fill(parent, nodes));
}

/** Swap request drawer with an optional reason field. */
export function swapDrawer({ onSubmit, onCancel }) {
  const input = h('input', {
    class: 'input input--sm', type: 'text', placeholder: '原因（可选）', maxlength: '200',
    autocomplete: 'off', spellcheck: 'false', autocapitalize: 'off', 'aria-label': '换号原因（可选）',
  });
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.isComposing) { e.preventDefault(); onSubmit(input.value); }
  });
  const btns = h('div', { class: 'drawer__btns' });
  const panel = h('div', { class: 'drawer__panel' }, input, btns);
  const el = h('div', { class: 'drawer' }, h('div', { class: 'drawer__inner' }, panel));
  el.inert = true;
  const api = {
    el, input, busy: false,
    render() {
      input.disabled = api.busy;
      reconcileButtons(btns, [
        btn({ label: '取消', variant: 'ghost', size: 'sm', fkey: 'swap:cancel', disabled: api.busy, onClick: () => onCancel() }),
        btn({ label: '提交', variant: 'primary', size: 'sm', fkey: 'swap:ok', busy: api.busy, busyLabel: '提交中…', onClick: () => onSubmit(input.value) }),
      ]);
    },
  };
  api.render();
  return api;
}

// ---------- notice queue (§5.5 system channel) ----------

export { NoticeQueue } from './notices.js';

let modalSeq = 0;

function stepperEl(st) {
  const nodes = h('div', { class: 'stepper__nodes', 'aria-hidden': 'true' });
  const labels = h('div', { class: 'stepper__labels' });
  st.steps.forEach((s, i) => {
    if (i > 0) {
      const prev = st.steps[i - 1].state;
      let line = '';
      if (s.state === 'failed') line = 'is-failed';
      else if (prev === 'done' && s.state === 'active') line = 'is-flow';
      else if (prev === 'done') line = 'is-done';
      nodes.append(h('span', { class: 'stepper__line ' + line }));
    }
    const node = h('span', { class: 'stepper__node is-' + s.state });
    if (s.state === 'done') node.append(icon('check'));
    if (s.state === 'failed') node.append('!');
    nodes.append(node);
    const state = { done: '完成', active: '进行中', pending: '等待', failed: '失败' }[s.state];
    labels.append(h('span', { class: 'stepper__label is-' + s.state }, s.label, h('small', null, state)));
  });
  return h('div', { class: 'stepper', role: 'group', 'aria-label': st.title },
    h('div', { class: 'stepper__title' }, st.title), nodes, labels);
}

/**
 * Renders the visible notice of `list` into slot (a persistent .notice-slot).
 * handlers: { action(notice), dismiss(notice), next() }
 */
export function renderNoticeSlot(slot, list, page, handlers) {
  const inner = slot.firstElementChild;
  const open = list.length > 0;
  if (!open) {
    slot.classList.remove('is-open');
    slot.inert = true;
    return;
  }
  slot.inert = false;
  const n = list[Math.min(page, list.length - 1)];
  handlers.shown?.(n);
  const content = JSON.stringify([page, n.id, n.text, n.tone, n.action, n.stepper]);
  const end = h('div', { class: 'notice__end' });
  if (n.defer) {
    end.append(btn({ label: '稍后', variant: 'ghost', size: 'sm', fkey: 'notice:defer', onClick: () => handlers.dismiss(n) }));
  }
  if (n.actionLabel) {
    end.append(btn({ label: n.actionLabel, variant: 'ghost', size: 'sm', disabled: !!handlers.busy && !n.onAction, fkey: 'notice:act:' + n.id, onClick: () => handlers.action(n) }));
  }
  if ((n.priority === 2 || n.tone === 'danger' || n.id === 'last_error' || n.id === 'offline' || n.stepper?.failed) && n.text) {
    end.append(reportButton(n.text));
  }
  if (n.dismissible) {
    end.append(btn({ icon: 'x', iconOnly: true, variant: 'ghost', size: 'sm', title: '关闭', cls: 'notice__x', fkey: 'notice:x', onClick: () => handlers.dismiss(n) }));
  }
  if (list.length > 1) {
    end.append(h('span', { class: 'notice__pager' },
      h('span', { 'aria-hidden': 'true' }, `${page + 1}/${list.length}`),
      btn({ icon: 'chevron-right', iconOnly: true, variant: 'ghost', title: `下一条（${page + 1}/${list.length}）`, fkey: 'notice:next', onClick: () => handlers.next() })));
  }
  const tone = n.tone || 'info';
  const body = n.stepper
    ? stepperEl(n.stepper)
    : h('div', { class: 'notice__body' }, n.text);
  const el = h('div', {
    class: `notice notice--${tone}` + (n.stepper ? ' notice--stepper' : ''),
    role: tone === 'danger' || tone === 'warn' ? 'alert' : 'status',
  }, n.stepper ? null : icon(n.icon || 'info', 'notice__icon'), body, end.childNodes.length ? end : null);
  preserveFocus(inner, () => fill(inner, el));
  if (inner.noticeContent !== content) {
    inner.scrollTop = 0;
    if (slot.classList.contains('is-open')) refresh(el);
  }
  inner.noticeContent = content;
  if (!slot.classList.contains('is-open')) {
    void slot.offsetHeight; // start the expand transition from 0fr
    slot.classList.add('is-open');
  }
}

export function noticeSlot() {
  const slot = h('div', { class: 'notice-slot' }, h('div', { class: 'notice-slot__inner', tabIndex: 0 }));
  slot.inert = true;
  return slot;
}

// ---------- update bar (§5.7) ----------

export const UPDATING = new Set(['preparing', 'downloading', 'verifying', 'installing', 'relaunching']);

export function updateVisible(u) {
  return !!u && (u.available || u.locked || UPDATING.has(u.phase) || (u.phase === 'failed' && !!u.latestVersion));
}

/**
 * What the panel says about an update. It goes on by itself, so there is nothing
 * to say before it begins. An outcome is told once: told is true afterwards.
 */
export function updateLine(u, told) {
  if (!u) return null;
  if (UPDATING.has(u.phase)) return { icon: 'download', text: u.stageText || '准备中…', progress: true };
  const act = u.canSelfUpdate ? 'retry' : 'details';
  if (u.locked) return { icon: 'alert-circle', bad: true, text: u.lockText, act };
  if (u.phase === 'failed') return { icon: 'alert-circle', bad: true, text: '更新失败', title: u.error, act };
  if (u.available && !u.canSelfUpdate && u.phase !== 'undone') return { icon: 'download', text: u.title || '新版本', act };
  if (u.outcome && !told) return { icon: u.outcomeTone === 'success' ? 'check-circle' : 'alert-circle', bad: u.outcomeTone !== 'success', text: u.outcome };
  return null;
}

/** Fills a persistent .update-bar element. handlers: {apply(), details(), disabled, told} */
export function renderUpdateBar(bar, u, handlers) {
  const line = updateLine(u, handlers.told);
  bar.hidden = !line;
  if (!line) {
    bar.replaceChildren();
    return;
  }
  bar.classList.toggle('is-failed', !!line.bad);
  const text = h('div', { class: 'update-bar__text num' }, line.text);
  text.title = line.title || line.text;
  const end = line.act === 'retry'
    ? btn({ label: '重试', variant: u.locked ? 'primary' : 'secondary', size: 'sm', fkey: 'upd:retry', disabled: !!handlers.disabled, onClick: handlers.apply })
    : line.act && btn({ label: '详情', variant: 'secondary', size: 'sm', fkey: 'upd:details', onClick: handlers.details });
  preserveFocus(bar, () => fill(bar, icon(line.icon), text,
    end ? h('div', { class: 'update-bar__end' }, end) : null, line.progress ? progressLine(u) : null));
}

export function progressLine(u) {
  const p = h('div', { class: 'update-bar__progress', role: 'progressbar', 'aria-label': u.stageText || '更新进度', dataset: { part: 'progress', bar: 'update' } });
  if (u.determinate) {
    const pct = Math.max(0, Math.min(100, Number(u.percent) || 0));
    p.style.setProperty('--p', pct + '%');
    p.setAttribute('aria-valuenow', String(Math.round(pct)));
    p.setAttribute('aria-valuemin', '0');
    p.setAttribute('aria-valuemax', '100');
  } else {
    p.classList.add('is-indeterminate');
  }
  return p;
}

// ---------- toggle / segmented (§5.9, §5.10) ----------

export function toggle({ checked, disabled, labelledby, fkey, onChange }) {
  const t = h('button', {
    type: 'button', class: 'toggle', role: 'switch', 'aria-checked': checked ? 'true' : 'false',
    'aria-labelledby': labelledby, disabled: !!disabled, dataset: { fkey },
  }, h('span', { class: 'toggle__thumb' }));
  t.addEventListener('click', (e) => {
    e.stopPropagation();
    if (t.getAttribute('aria-disabled') === 'true') return; // write in flight (toggleBusy)
    const next = t.getAttribute('aria-checked') !== 'true';
    t.setAttribute('aria-checked', next ? 'true' : 'false');
    onChange(next, () => t.setAttribute('aria-checked', next ? 'false' : 'true'));
  });
  return t;
}

/**
 * Marks a switch whose write is in flight: it ignores clicks, Space and row clicks
 * but stays focusable (aria-disabled), so keyboard focus is not dropped to <body>
 * and a confirm dialog can hand focus back. `disabled` stays for "cannot change".
 */
export function toggleBusy(t, busy) {
  if (busy) t.setAttribute('aria-disabled', 'true');
  else t.removeAttribute('aria-disabled');
}

export function segmented({ value, options, label, onChange }) {
  const idx = Math.max(0, options.findIndex((o) => o.value === value));
  const seg = h('div', { class: 'seg', role: 'radiogroup', 'aria-label': label });
  const thumb = h('span', { class: 'seg__thumb', 'aria-hidden': 'true' });
  thumb.style.setProperty('--i', String(idx));
  seg.append(thumb);
  const btns = options.map((o, i) => {
    const b = h('button', {
      type: 'button', class: 'seg__opt', role: 'radio', 'aria-checked': i === idx ? 'true' : 'false',
      tabIndex: i === idx ? 0 : -1, dataset: { fkey: 'seg:' + o.value },
    }, o.label);
    b.addEventListener('click', () => select(i));
    return b;
  });
  function paint(i) {
    thumb.style.setProperty('--i', String(i));
    btns.forEach((b, j) => {
      b.setAttribute('aria-checked', j === i ? 'true' : 'false');
      b.tabIndex = j === i ? 0 : -1;
    });
  }
  function select(i, focus) {
    paint(i);
    if (focus) btns[i].focus();
    if (options[i].value !== seg.dataset.value) {
      seg.dataset.value = options[i].value;
      onChange(options[i].value);
    }
  }
  /** Updates the selection without firing onChange. */
  seg.setValue = (value) => {
    const i = options.findIndex((o) => o.value === value);
    if (i < 0 || seg.dataset.value === value) return;
    seg.dataset.value = value;
    paint(i);
  };
  seg.dataset.value = options[idx].value;
  seg.addEventListener('keydown', (e) => {
    const cur = btns.findIndex((b) => b.getAttribute('aria-checked') === 'true');
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') { e.preventDefault(); select((cur + 1) % btns.length, true); }
    if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') { e.preventDefault(); select((cur + btns.length - 1) % btns.length, true); }
  });
  seg.append(...btns);
  return seg;
}

// ---------- modal (§5.11, settings only) ----------

let activeModal = null;
export const modalOpen = () => !!activeModal;

/**
 * Low-level modal: scrim, focus trap over the dialog's enabled buttons, Esc / scrim
 * click = onCancel. Returns {dialog, close}. `onEnter` runs for Enter unless focus
 * is on a button (a focused button activates itself).
 */
export function openModal({ role, labelledby, onCancel, onEnter }) {
  if (activeModal) activeModal.cancel();
  const prevFocus = document.activeElement;
  const dialog = h('div', { class: 'modal', role, 'aria-modal': 'true', 'aria-labelledby': labelledby });
  const scrim = h('div', { class: 'scrim' }, dialog);
  scrim.addEventListener('mousedown', (e) => { if (e.target === scrim) onCancel(); });
  scrim.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); onCancel(); }
    else if (e.key === 'Enter' && onEnter && !(document.activeElement && document.activeElement.tagName === 'BUTTON')) { e.preventDefault(); onEnter(); }
    else if (e.key === 'Tab') {
      e.preventDefault();
      const focusables = [...dialog.querySelectorAll('button:enabled,input:enabled,textarea:enabled,select:enabled')].filter(el => !el.hidden);
      if (!focusables.length) return;
      const i = focusables.indexOf(document.activeElement);
      focusables[(i + (e.shiftKey ? focusables.length - 1 : 1) + focusables.length) % focusables.length].focus();
    }
  });
  let done = false;
  const api = {
    dialog,
    presses: pressGuard(dialog),
    // A newer modal replaces this one: treat it as cancelled.
    cancel() { if (!done) onCancel(); },
    close() {
      if (done) return;
      done = true;
      if (activeModal === api) activeModal = null;
      scrim.inert = true;
      scrim.classList.remove('is-open');
      setTimeout(() => scrim.remove(), 140);
      const trigger = prevFocus?.isConnected ? prevFocus : prevFocus?.dataset.fkey &&
        document.querySelector(`[data-fkey="${CSS.escape(prevFocus.dataset.fkey)}"]`);
      trigger?.focus();
    },
  };
  activeModal = api;
  document.body.append(scrim);
  void scrim.offsetHeight;
  scrim.classList.add('is-open');
  return api;
}

/** confirmDialog({title, body, confirmLabel, danger}) → Promise<boolean> */
export function confirmDialog({ title, body, confirmLabel, danger, register }) {
  return new Promise((resolve) => {
    const titleId = 'modal-title-' + ++modalSeq;
    const m = openModal({
      role: danger ? 'alertdialog' : 'dialog', labelledby: titleId,
      onCancel: () => close(false),
    });
    register?.(m.cancel);
    const cancel = btn({ label: '取消', variant: 'secondary', onClick: () => close(false) });
    const ok = btn({ label: confirmLabel, variant: danger ? 'danger' : 'primary', onClick: () => close(true) });
    fill(m.dialog,
      h('h2', { class: 'modal__title', id: titleId }, title),
      h('p', { class: 'modal__body' }, body),
      h('div', { class: 'modal__btns' }, cancel, ok));
    function close(result) {
      m.close();
      resolve(result);
    }
    cancel.focus();
  });
}

// ---------- lifecycle (docs/lifecycle-ui-contract.md §1, §5) ----------

const NO_LIFECYCLE = Object.freeze({ conflicts: [] });

/** view.lifecycle, or an inert placeholder while the backend does not send one. */
export function lifecycleOf(view) {
  return (view && view.lifecycle) || NO_LIFECYCLE;
}

export const isReadOnly = (view) => !!lifecycleOf(view).readOnly;

/**
 * NoticeQueue.error `until` for a StopResult with localCleaned:false: Go only reports
 * that while a local conflict is open, so the notice goes once the conflict card does.
 */
export const conflictsResolved = (view) => !(lifecycleOf(view).conflicts || []).length;

export const accountsLocked = (view) => isReadOnly(view) || !!lifecycleOf(view).desktopPhase || !conflictsResolved(view) || !!view?.isReturnInFlight;

/** Texts shown by renderLifecycle(), so the notice slot next to it does not repeat them. */
export function lifecycleTexts(lc) {
  const s = new Set();
  // Stable notice ids (contract §1); texts stay as a fallback for older backends.
  if ((lc.conflicts || []).length) s.add('id:lifecycle_conflict');
  if (lc.pendingReturn) s.add('id:lifecycle_pending_return');
  if (lc.readOnly) s.add('id:lifecycle_readonly');
  for (const c of lc.conflicts || []) if (c && c.text) s.add(c.text);
  if (lc.pendingReturn && lc.pendingReturn.text) s.add(lc.pendingReturn.text);
  if (lc.readOnly && lc.readOnlyText) s.add(lc.readOnlyText);
  if (lc.stopProgress && lc.stopProgressText) s.add(lc.stopProgressText);
  if (lc.statusLine) s.add(lc.statusLine);
  if (lc.longOfflineHint) s.add(lc.longOfflineHint);
  return s;
}

/** How clean the address of this computer is, where and of what kind. */
export function addressRow(a) {
  if (!a || (a.score == null && !a.place && !a.asking)) return null;
  return h('div', { class: 'xc-term xc-ip' + (a.low ? ' is-low' : '') }, icon('globe'),
    h('div', { class: 'xc-term__text' }, h('strong', null, 'IP 纯净度'), h('small', null, [a.place, a.type].filter(Boolean).join(' · '))),
    a.score == null ? a.asking ? h('span', { class: 'xc-ip__waits', role: 'img', 'aria-label': '查询中' }) : null : h('span', { class: 'xc-ip__score num' }, h('b', null, String(a.score)), a.grade ? h('span', null, a.grade) : null));
}

/** The long-offline hint placed under the account that needs returning (§5.2 row). */
export function acctHint(text) {
  return h('div', { class: 'acct-hint', role: 'note' }, icon('alert-triangle', 'icon--12'), h('span', null, text));
}

function lifeCard({ key, tone, ic, items, sub, btns }) {
  return h('div', { class: `life-card notice notice--${tone}`, dataset: { life: key } },
    icon(ic, 'notice__icon'),
    h('div', { class: 'life-card__main' },
      ...items.map((it) => h('div', { class: 'life-card__item' },
        it.head ? h('div', { class: 'life-card__head mono', title: it.head }, it.head) : null,
        it.text ? h('div', { class: 'life-card__text' }, it.text) : null)),
      sub ? h('div', { class: 'life-card__sub' }, icon('alert-triangle', 'icon--12'), h('span', null, sub)) : null,
      btns && btns.length ? h('div', { class: 'life-card__btns' }, btns) : null));
}

/**
 * Fills the persistent lifecycle panel (read-only banner, stop progress, conflict
 * and pending-return cards, status line). All texts come from view.lifecycle; only
 * button labels are written here. Hidden when there is nothing to show.
 * o: { busy, hintPlaced, exportLabel, exportBusy, handlers: {recheck, keepLocal, retryReturn, retryStop, exportDiagnostics} }
 */
export function renderLifecycle(container, view, o) {
  const lc = lifecycleOf(view);
  const ro = !!lc.readOnly;
  const busy = o.busy || '';
  const lock = (key) => ro || (!!busy && busy !== key);
  const nodes = [];
  const shown = new Set();

  if (ro) {
    nodes.push(lifeCard({
      key: 'readonly', tone: 'danger', ic: 'alert-circle',
      items: [{ text: lc.readOnlyText }],
      btns: [btn({ label: o.exportLabel || '导出诊断…', icon: 'upload', variant: 'secondary', size: 'sm', fkey: 'life:export',
        busy: !!o.exportBusy, busyLabel: '导出中…', onClick: o.handlers.exportDiagnostics })],
    }));
    shown.add(lc.readOnlyText);
  }

  if (lc.desktopPhase || ro) {
    preserveFocus(container, () => fill(container, nodes));
    container.hidden = !nodes.length;
    return;
  }
  const showStop = !(lc.conflicts || []).length && !lc.pendingReturn;
  if (showStop && lc.stopProgress && lc.stopProgress !== 'done' && lc.stopProgressText) {
    const unconfirmed = lc.stopProgress === 'unconfirmed';
    nodes.push(lifeCard({
      key: 'stop', tone: unconfirmed ? 'warn' : 'info', ic: unconfirmed ? 'alert-triangle' : 'hourglass',
      items: [{ text: lc.stopProgressText }],
      btns: unconfirmed ? [btn({ label: '重试', icon: 'refresh', variant: 'secondary', size: 'sm', fkey: 'life:stop',
        busy: busy === 'life:stop', busyLabel: '重试中…', disabled: lock('life:stop'), onClick: o.handlers.retryStop })] : null,
    }));
    shown.add(lc.stopProgressText);
  } else if (showStop && lc.stopProgress === 'done' && lc.stopProgressText) {
    nodes.push(lifeCard({ key: 'stop', tone: 'success', ic: 'check-circle', items: [{ text: lc.stopProgressText }] }));
    shown.add(lc.stopProgressText);
  }

  const conflicts = (lc.conflicts || []).filter((c) => c && (c.home || c.text));
  if (conflicts.length) {
    nodes.push(lifeCard({
      key: 'conflict', tone: 'warn', ic: 'alert-triangle',
      items: conflicts.map((c) => ({ head: c.home, text: c.text })),
      btns: [
        btn({ label: '保留当前登录', variant: 'ghost', size: 'sm', fkey: 'life:keep',
          busy: busy === 'life:keep', busyLabel: '处理中…', disabled: lock('life:keep'), onClick: o.handlers.keepLocal }),
        btn({ label: '重新检查', icon: 'refresh', variant: 'secondary', size: 'sm', fkey: 'life:recheck',
          busy: busy === 'life:recheck', busyLabel: '检查中…', disabled: lock('life:recheck'), onClick: o.handlers.recheck }),
      ],
    }));
    for (const c of conflicts) shown.add(c.text);
  }

  const pr = lc.pendingReturn;
  if (!conflicts.length && pr && pr.text) {
    const danger = pr.tone === 'danger' || !!pr.contactAdmin;
    const canRetry = !!pr.canRetry && !pr.contactAdmin;
    nodes.push(lifeCard({
      key: 'pending', tone: danger ? 'danger' : 'warn', ic: danger ? 'alert-circle' : 'alert-triangle',
      items: [{ text: pr.text }],
      sub: lc.longOfflineHint && lc.longOfflineHint !== pr.text ? lc.longOfflineHint : '',
      btns: canRetry ? [btn({ label: '重试归还', icon: 'refresh', variant: 'secondary', size: 'sm', fkey: 'life:retry',
        busy: busy === 'life:retry', busyLabel: '归还中…', disabled: lock('life:retry'), onClick: o.handlers.retryReturn })] : null,
    }));
    shown.add(pr.text);
  } else if (!conflicts.length && lc.longOfflineHint && !o.hintPlaced) {
    nodes.push(lifeCard({ key: 'offline', tone: 'warn', ic: 'alert-triangle', items: [{ text: lc.longOfflineHint }] }));
  }

  // The stop-progress card already states the hosting state (「已停止托管」 vs the
  // statusLine 「托管已停止」), so the status line is only for the other states.
  if (lc.state !== 'hosting' && lc.statusLine && !shown.has(lc.statusLine) && !(lc.stopProgress && lc.stopProgressText)) {
    nodes.push(lifeCard({ key: 'status', tone: 'info', ic: 'info', items: [{ text: lc.statusLine }] }));
  }

  preserveFocus(container, () => fill(container, nodes));
  container.hidden = nodes.length === 0;
}

// ---------- quit flow (contract §3 get_quit_options / quit_app, §4 quit_requested) ----------

const QUIT_VARIANTS = new Set(['primary', 'secondary', 'tonal', 'ghost', 'danger', 'danger-ghost']);
const QUIT_BUSY = { stop_and_quit: '停止中…', return_first: '归还中…' };

/**
 * Shared quit state machine. The popover shows it in a drawer, the settings window
 * in a modal; both call render(reason) and read the fields below. It never
 * pretends to have quit: a pending quit_app result stays on screen with a retry.
 */
export function createQuitFlow(render, session, blocked) {
  const q = {
    open: false,       // confirmation visible
    loading: false,    // waiting for get_quit_options
    opts: null,        // get_quit_options result
    busy: '',          // choice whose quit_app call is in flight
    quitting: false,   // quit_app accepted; the process is exiting
    pending: false,    // quit_app returned pending
    pendingText: '',
    error: '',
    optionsFailed: false,
    lastChoice: '',
    seq: 0,
    prompt: '',        // the name of this question once it was answered with an end
    validate() {
      if (!q.open || q.busy || q.optionsFailed) return;
      if (q.binding !== confirmationKey(session.snap)) {
        q.cancel();
        session.onWarning?.('账号状态已变化，请重新确认退出方式');
      }
    },
    async start() {
      if (blocked()) return;
      if (q.open || q.loading || q.busy || q.quitting) { render('focus'); return; }
      return q.loadOptions();
    },
    async loadOptions() {
      const seq = ++q.seq;
      q.loading = true;
      render(q.open ? 'busy' : 'loading');
      let o;
      try {
        o = await call('get_quit_options');
      } catch (e) {
        if (seq !== q.seq) return;
        q.loading = false;
        q.optionsFailed = true;
        q.error = e.message;
        q.open = true;
        render('open');
        return;
      }
      if (seq !== q.seq) return;
      Object.assign(q, { loading: false, error: '', pending: false, pendingText: '', optionsFailed: false, lastChoice: '' });
      if (o?.confirm === false) {
        q.binding = confirmationKey(session.snap);
        q.opts = o;
        q.choose('quit');
        return;
      }
      if (o?.options && !o.expectedVersion) {
        const safe = o.options.filter(x => !['return_first', 'stop_and_quit'].includes(x.choice));
        if (safe.length !== o.options.length) {
          o.options = safe;
          o.body = [o.body, '停止托管或归还前请先升级后台组件。'].filter(Boolean).join('');
        }
      }
      const destructive = o?.options?.some(x => ['return_first', 'stop_and_quit'].includes(x.choice));
      if (!o || (destructive && (!o.expectedVersion || !confirmationKey(session.snap) || session.snap?.stale)) ||
          (o.expectedVersion && o.expectedVersion !== session.snap?.version)) {
        q.reset();
        render('close');
        session.refresh();
        session.onWarning?.('账号状态已变化，请重新确认退出方式');
        return;
      }
      q.binding = confirmationKey(session.snap);
      q.identity = identityKey(session.snap);
      q.opts = o;
      q.open = true;
      render('open');
    },
    async choose(choice, acceptPending = false) {
      if (blocked() || q.busy || q.quitting || q.loading) return;
      if (q.open && q.binding !== confirmationKey(session.snap)) {
        q.cancel();
        session.onWarning?.('账号状态已变化，请重新确认退出方式');
        return;
      }
      const epoch = session.epoch;
      q.prompt ||= Date.now().toString(36) + Math.random().toString(36).slice(2, 10);
      q.busy = choice;
      q.lastChoice = choice;
      q.error = '';
      q.pending = false;
      q.pendingText = '';
      render('busy');
      let res;
      try {
        if (acceptPending) {
          // Stopping may already have unregistered the service. Ask the host
          // which exit is still valid, never replay the old stop blindly.
          const latest = await call('get_quit_options');
          if (epoch !== session.epoch || q.binding !== confirmationKey(session.snap) || latest.expectedVersion !== session.snap?.version) {
            throw new Error('账号状态已变化，请重新确认退出方式');
          }
          if (!latest.confirm || latest.options?.some(x => x.choice === 'quit')) choice = 'quit';
          else if (latest.options?.some(x => x.choice === 'ui_only')) choice = 'ui_only';
          else throw new Error('请重新确认退出方式');
          q.opts = latest;
        }
        res = await call('quit_app', { choice, expectedVersion: q.opts?.expectedVersion, acceptPending, prompt: q.prompt });
      } catch (e) {
        q.busy = '';
        if (epoch !== session.epoch) return q.cancel();
        if (/重新确认|操作冲突/.test(e.message)) {
          q.cancel();
          session.onWarning?.(e.message);
          await session.refresh();
          return;
        }
        q.error = e.message;
        // Go rejects a choice that no longer matches get_quit_options (「请重新确认退出方式」)
        // and the options may have changed meanwhile, so 重试 asks for them again
        // instead of repeating a choice that keeps failing.
        q.optionsFailed = true;
        q.open = true;
        render('open');
        return;
      }
      if (res && res.quitting) {
        q.quitting = true; // keep the busy button until the process exits
        render('busy');
        return;
      }
      q.busy = '';
      if (epoch !== session.epoch) return q.cancel();
      q.pending = true;
      if (q.binding !== confirmationKey(session.snap) && (!res?.exit?.localCleaned ||
          q.identity !== identityKey(session.snap))) {
        q.cancel();
        session.onWarning?.('账号状态已变化，请重新确认退出方式');
        return;
      }
      q.binding = confirmationKey(session.snap);
      q.acceptPending = choice === 'stop_and_quit' && res?.exit?.localCleaned &&
        res.exit.cloudStatus === 'unconfirmed' && res.exit.systemStatus !== 'unconfirmed';
      q.pendingText = q.acceptPending ? exitText(res.exit) : [...new Set([res?.text, exitText(res?.exit)].filter(Boolean))].join('。');
      q.open = true;
      render('open');
    },
    async retry() {
      if (q.busy || q.quitting || q.loading) return;
      if (!q.optionsFailed) {
        q.choose(q.lastChoice || 'quit');
        return;
      }
      return q.loadOptions();
    },
    cancel() {
      if (q.busy || q.quitting) return;
      q.reset();
      render('close');
    },
    /** Somebody closes the question: they stay, and what they had begun to end goes on. */
    stay() {
      if (q.busy || q.quitting) return;
      if (q.prompt) call('stay', { prompt: q.prompt }).catch(() => {});
      q.prompt = '';
      q.cancel();
    },
    reset() {
      q.seq++;
      Object.assign(q, { open: false, loading: false, opts: null, busy: '', pending: false, pendingText: '',
        error: '', acceptPending: false, optionsFailed: false, lastChoice: '' });
    },
    /** Choice key that should receive focus when the confirmation opens. */
    focusKey: () => 'cancel',
  };
  q.summary = () => accountSummary(session.snap);
  return q;
}

/**
 * Content of the quit confirmation. size: 'sm' (popover drawer) or '' (modal).
 * hint: fallback second line (view.lifecycle.longOfflineHint) when Go sends none.
 */
export function quitContent(q, { size, prefix, hint, titleId }) {
  const o = q.opts || {};
  const sm = size === 'sm';
  const busyNow = !!q.busy || q.quitting;
  const kids = [];
  if (o.title) kids.push(h(sm ? 'div' : 'h2', { class: sm ? 'drawer__title' : 'modal__title', id: titleId }, o.title));
  else if (!sm) kids.push(h('h2', { class: 'modal__title', id: titleId }, '退出 Oliver ACCTS'));
  if (q.summary) kids.push(h('div', { class: 'drawer__text' }, q.summary()));
  if (!q.pending && o.body) kids.push(h(sm ? 'div' : 'p', { class: sm ? 'drawer__text' : 'modal__body' }, o.body));
  const second = o.hint || hint;
  if (second && second !== o.body) {
    kids.push(h('div', { class: 'quit-line quit-line--warn' }, icon('alert-triangle', 'icon--12'), h('span', null, second)));
  }
  if (q.pending && q.pendingText) {
    kids.push(h('div', { class: 'quit-line quit-line--warn', role: 'status' }, icon('alert-triangle', 'icon--12'), h('span', null, q.pendingText)));
  }
  if (q.error) {
    kids.push(h('div', { class: 'quit-line quit-line--danger', role: 'alert' }, icon('alert-circle', 'icon--12'), h('span', null, q.error)));
  }
  const s = sm ? 'sm' : undefined;
  const btns = [btn({ label: q.acceptPending && q.pending ? '留在界面' : '取消', variant: sm ? 'ghost' : 'secondary', size: s, fkey: prefix + 'cancel',
    disabled: busyNow, onClick: () => q.stay() })];
  // Whatever could not be finished is no reason to keep somebody in the program.
  if (q.pending) {
    btns.push(btn({ label: '仍然退出', variant: q.acceptPending ? 'danger' : 'danger-ghost', size: s, fkey: prefix + 'anyway', disabled: busyNow,
      onClick: () => q.choose(q.lastChoice, true) }));
  }
  if (q.pending && !q.acceptPending || q.error) {
    const choice = q.optionsFailed ? '' : q.lastChoice;
    btns.push(btn({ label: '重试', icon: 'refresh', variant: 'primary', size: s, fkey: prefix + 'retry',
      busy: busyNow || q.loading, busyLabel: q.loading ? '' : QUIT_BUSY[choice] || '退出中…', onClick: () => q.retry() }));
  } else if (!q.pending) {
    for (const opt of o.options || []) {
      if (!opt || !opt.choice) continue;
      const variant = QUIT_VARIANTS.has(opt.variant) ? opt.variant : (opt.default ? 'primary' : 'secondary');
      btns.push(btn({ label: opt.label, variant, size: s, fkey: prefix + 'opt:' + opt.choice,
        busy: q.busy === opt.choice || (q.quitting && q.lastChoice === opt.choice), busyLabel: QUIT_BUSY[opt.choice] || '退出中…',
        disabled: busyNow, onClick: () => q.choose(opt.choice) }));
    }
  }
  kids.push(h('div', { class: sm ? 'drawer__btns' : 'modal__btns' }, btns));
  return kids;
}

/** Settings-window presenter: a modal driven by the shared quit flow (§5.11). */
export function quitDialog(q, { hint } = {}) {
  const titleId = 'modal-title-' + ++modalSeq;
  const m = openModal({ role: 'alertdialog', labelledby: titleId, onCancel: () => q.stay() });
  const api = {
    render() {
      preserveFocus(m.dialog, () => fill(m.dialog, quitContent(q, { size: '', prefix: 'quitm:', hint: hint(), titleId })));
    },
    focus() {
      const el = m.dialog.querySelector(`[data-fkey="quitm:${CSS.escape(q.focusKey())}"]`) || m.dialog.querySelector('button:not(:disabled)');
      if (el) el.focus();
    },
    close: () => m.close(),
  };
  api.render();
  api.focus();
  return api;
}

// ---------- overflow menu (§5.12) ----------

let activeMenu = null;
export const menuOpen = () => !!activeMenu;
export function closeMenu() { if (activeMenu) activeMenu.close(true); }

/** moreButton(items, {fkey, label}) — items: [{label, icon, danger, disabled, onSelect} | 'sep'] */
export function moreButton(getItems, { fkey, label = '更多操作' } = {}) {
  const b = btn({ icon: 'more', iconOnly: true, variant: 'ghost', size: 'sm', title: label, fkey, haspopup: 'menu' });
  b.addEventListener('click', (e) => {
    e.stopPropagation();
    if (activeMenu && activeMenu.trigger === b) { closeMenu(); return; }
    openMenu(b, getItems());
  });
  b.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') { e.preventDefault(); openMenu(b, getItems(), true); }
  });
  return b;
}

/** width: the menu spans this element, e.g. for an account picker. */
export function openMenu(trigger, items, focusFirst, width, onClose) {
  closeMenu();
  const menu = h('div', { class: 'menu', role: 'menu' });
  const entries = [];
  let keyed = false;
  for (const it of items) {
    if (it === 'sep') { menu.append(h('div', { class: 'menu__sep', role: 'separator' })); continue; }
    const el = h('button', {
      type: 'button', role: 'menuitem', class: 'menu__item' + (it.danger ? ' is-danger' : ''),
      disabled: !!it.disabled, tabIndex: -1,
    }, it.icon ? icon(it.icon) : null, it.detail ? h('span', { class: 'menu__text' },
      h('span', { class: 'ellipsis' }, it.label), h('span', { class: 'menu__detail' }, it.detail)) : it.label,
    it.checked ? icon('check') : null);
    if ('checked' in it) { el.setAttribute('role', 'menuitemradio'); el.setAttribute('aria-checked', it.checked ? 'true' : 'false'); }
    el.addEventListener('click', () => { close(true); it.onSelect(); });
    // Scrolling to a key's choice also sends mousemove under a still pointer.
    el.addEventListener('mousemove', (e) => {
      if (e.movementX || e.movementY) keyed = false;
      if (!keyed) highlight(entries.indexOf(el));
    });
    menu.append(el);
    if (!it.disabled) entries.push(el);
  }
  document.body.append(menu);
  const r = (width || trigger).getBoundingClientRect();
  if (width) menu.style.width = r.width + 'px';
  const mh = menu.offsetHeight, mw = menu.offsetWidth;
  // Below the trigger if it fits, else above, else scrolling on the larger side.
  const below = window.innerHeight - r.bottom - 8, above = r.top - 8;
  const up = mh > below && (mh <= above || above > below);
  const height = Math.min(mh, Math.max(0, up ? above : below));
  if (height < mh) menu.style.maxHeight = height + 'px';
  if (up) menu.classList.add('is-up');
  menu.style.top = (up ? r.top - 4 - height : r.bottom + 4) + 'px';
  menu.style.left = Math.max(4, Math.min(window.innerWidth - mw - 4, r.right - mw)) + 'px';
  trigger.setAttribute('aria-expanded', 'true');
  void menu.offsetHeight;
  menu.classList.add('is-open');

  let hl = -1;
  function highlight(i, reveal) {
    entries.forEach((e, j) => e.classList.toggle('is-hl', j === i));
    hl = i;
    if (entries[i]) entries[i].focus({ preventScroll: true });
    keyed = !!reveal;
    if (reveal && entries[i]) entries[i].scrollIntoView({ block: 'nearest' });
  }
  function onKey(e) {
    if (e.key === 'ArrowDown') { e.preventDefault(); highlight((hl + 1) % entries.length, true); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); highlight((hl <= 0 ? entries.length : hl) - 1, true); }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(true); }
    else if (e.key === 'Tab') { e.preventDefault(); close(true); }
  }
  function onDown(e) { if (!menu.contains(e.target) && e.target !== trigger && !trigger.contains(e.target)) close(false); }
  function onBlur() { close(false); }
  document.addEventListener('keydown', onKey, true);
  document.addEventListener('mousedown', onDown, true);
  window.addEventListener('blur', onBlur);
  const onScroll = e => { if (!menu.contains(e.target)) close(false); };
  document.addEventListener('scroll', onScroll, true);
  window.addEventListener('resize', onBlur);
  function close(refocus) {
    if (activeMenu !== api) return;
    activeMenu = null;
    document.removeEventListener('keydown', onKey, true);
    document.removeEventListener('mousedown', onDown, true);
    window.removeEventListener('blur', onBlur);
    document.removeEventListener('scroll', onScroll, true);
    window.removeEventListener('resize', onBlur);
    trigger.setAttribute('aria-expanded', 'false');
    menu.inert = true;
    menu.classList.remove('is-open');
    onClose?.();
    setTimeout(() => menu.remove(), 130);
    if (refocus && trigger.isConnected) trigger.focus({ preventScroll: true });
  }
  const api = { trigger, close };
  activeMenu = api;
  if (focusFirst && entries.length) highlight(0);
  else menu.focus?.();
}

// ---------- global native-feel guards (§2.2, §7.4) ----------

export function installGuards({ onEscape, onCloseShortcut } = {}) {
  document.addEventListener('contextmenu', (e) => {
    if (!e.target.closest('input,textarea')) e.preventDefault();
  });
  document.addEventListener('keydown', (e) => {
    if (e.isComposing || e.defaultPrevented) return;
    if (e.target.closest?.('input,textarea,select,[contenteditable]') && e.key.startsWith('Arrow')) return;
    const mod = e.metaKey || e.ctrlKey;
    if (mod && ['=', '+', '-', '_', '0'].includes(e.key)) { e.preventDefault(); return; }
    if (mod && ['r', 'R', 'p', 'P', 'f', 'F', 'g', 'G', 'u', 'U', 's', 'S', 'o', 'O', 'n', 'N'].includes(e.key)) { e.preventDefault(); return; }
    if (e.key === 'F5' || (e.key === 'F7') || (e.altKey && (e.key === 'ArrowLeft' || e.key === 'ArrowRight'))) { e.preventDefault(); return; }
    if (mod && (e.key === 'w' || e.key === 'W') && onCloseShortcut) { e.preventDefault(); onCloseShortcut(); return; }
    if (e.key === 'Escape' && !e.defaultPrevented && onEscape && !modalOpen() && !menuOpen()) {
      e.preventDefault();
      onEscape();
    }
  });
  document.addEventListener('wheel', (e) => { if (e.ctrlKey || e.metaKey) e.preventDefault(); }, { passive: false });
  for (const t of ['gesturestart', 'gesturechange', 'gestureend']) document.addEventListener(t, (e) => e.preventDefault());
  // Never let a dropped file or a link navigate the WebView away from the app.
  document.addEventListener('dragover', (e) => e.preventDefault());
  document.addEventListener('drop', (e) => e.preventDefault());
  document.addEventListener('click', (e) => {
    const a = e.target.closest && e.target.closest('a[href]');
    if (a) e.preventDefault();
  });
  document.addEventListener('auxclick', (e) => e.preventDefault());
}

// ---------- session ----------

/**
 * Shared page state: snapshot, desktop state, update state, core error. `render`
 * runs after every change. Returns the session object.
 */
export function identityKey(snap) {
  const c = snap?.config || {};
  return JSON.stringify([snap?.enrolled, c.serverUrl, c.tenantId, c.deviceId, c.bindingId, c.username]);
}

export function createSession(render) {
  let requestSeq = 0, sessionEpoch = 0, hostRevision = 0, desktopSeq = 0;
  let healthSeq = 0, updateSeq = 0, bgSeq = 0, signinSeq = 0, installSeq = 0, codexSeq = 0, retry, failures = 0;
  // An unchanged reading need not cause a push. Ask the local helper again
  // before expiry, but never let a failed read or cached copy extend it.
  let addressTimer, addressCheck;
  function expireAddress() {
    const v = s.view;
    if (!s.snap?.addressUntil) return;
    const view = { ...v, address: undefined, pause: undefined, pauseOver: false,
      notices: v.notices?.filter(n => n.id !== 'ip_pause' && !(v.pauseOver && n.id === 'desktop_transition')) };
    if (v.pause && v.statusText === '已暂停' && conflictsResolved(v)) {
      view.statusText = '连接中';
      view.pillTone = 'busy';
    }
    if (viewClock.has(v)) viewClock.set(view, viewClock.get(v));
    s.snap = { ...s.snap, addressUntil: 0, address: undefined, pause: undefined, pauseOver: false, view };
  }
  function watchAddress() {
    clearTimeout(addressTimer);
    clearTimeout(addressCheck);
    if (!s.snap?.addressUntil) return;
    const left = s.snap.addressUntil - Date.now();
    if (left <= 0) return expireAddress();
    if (left > 5000) addressCheck = setTimeout(() => { if (s.visible) s.refresh(); }, left - 5000);
    addressTimer = setTimeout(() => { expireAddress(); render(); }, left);
  }
  function retryLater() {
    clearTimeout(retry);
    if (s.visible && failures < 3) retry = setTimeout(() => s.refresh(), 1000 * 2 ** failures++);
  }
  function receive(snap, health = healthSeq) {
    if (!snap?.view || !Number.isSafeInteger(snap.hostRevision) || snap.hostRevision <= hostRevision) return false;
    hostRevision = snap.hostRevision;
    clearTimeout(retry);
    if (snap.stale || snap.busy) {
      s.readError = '后台忙，显示上次状态，等待重新核实';
      retryLater();
      // A cache may predate a newer live push. Keep that push and freeze writes.
      const base = s.snap || snap;
      s.snap = stampSnapshot({ ...base, stale: true, view: { ...base.view,
        lifecycle: { ...base.view.lifecycle, readOnly: true, readOnlyText: s.readError } } });
    } else {
      if (s.snap && identityKey(s.snap) !== identityKey(snap)) sessionEpoch++;
      s.snap = stampSnapshot(snap);
      if (!snap.cached && health === healthSeq) s.coreError = '';
      s.readError = '';
      failures = 0;
    }
    watchAddress();
    render();
    if (snap.exit && !snap.stale && !snap.busy && !snap.enrolled) s.onLogout?.(snap.exit);
    return true;
  }
  const s = {
    snap: null, desktop: null, update: null, coreError: '', readError: '', visible: true,
    /** The sign-in to an exclusive card, see signin.go. */
    signin: null,
    /** Installing ChatGPT, see install.js. */
    install: null,
    /** The Codex command line. */
    codex: null,
    get epoch() { return sessionEpoch; },
    get view() { return s.snap?.view; },
    async refresh() {
      const seq = ++requestSeq, epoch = sessionEpoch, rev = hostRevision, health = healthSeq;
      try {
        const snap = await call('get_snapshot');
        if (seq !== requestSeq || epoch !== sessionEpoch) return;
        if (rev !== hostRevision && (!snap?.view || identityKey(snap) !== identityKey(s.snap))) return;
        if (!snap?.view || !snap.hostRevision) throw new Error('请更新后台组件并重试');
        if (receive(snap, health)) return s.snap;
      } catch (e) {
        if (seq !== requestSeq || epoch !== sessionEpoch || rev !== hostRevision) return;
        markOffline(s.view);
        s.readError = (s.snap ? '刷新失败，显示上次状态。' : '加载失败。') + e.message;
        retryLater();
        render();
      }
    },
    async refreshDesktop() {
      const seq = ++desktopSeq, health = healthSeq, update = updateSeq, bg = bgSeq, signin = signinSeq, install = installSeq, codex = codexSeq;
      try {
        const d = await call('get_desktop_state');
        if (seq !== desktopSeq) return;
        if (bg !== bgSeq) d.background = s.desktop?.background;
        takeTrayMood(d.trayMood);
        s.desktop = d;
        applyEnv(d);
        if (d.update && update === updateSeq) s.update = d.update;
        if (d.signin && signin === signinSeq) s.signin = d.signin;
        if (d.install && install === installSeq) s.install = d.install;
        if (d.codex && codex === codexSeq) s.codex = d.codex;
        if (health === healthSeq && d.coreError && (!s.snap || s.snap.stale || s.snap.cached)) s.coreError = d.coreError;
      } catch {
        return; // Retain the last known shell capabilities.
      }
      render();
    },
    async updateNow(method) {
      const seq = ++updateSeq;
      const result = await call(method);
      if (seq === updateSeq && result) s.update = result;
      render();
    },
    takeBackground(bg) {
      if (!bg || typeof bg !== 'object') return;
      bgSeq++;
      s.desktop = { ...s.desktop, background: bg };
      render();
    },
    async preference(method, params) {
      const epoch = sessionEpoch;
      const result = await call(method, params);
      return s.take(result, epoch);
    },
    take(res, epoch = sessionEpoch) {
      const snap = res?.snapshot || res;
      if (epoch !== sessionEpoch) return false;
      if (snap?.view) receive(snap);
      if (snap?.stale || snap?.busy) throw new Error('后台忙，操作结果待核实');
      if (res?.localCleaned === false && !snap?.view?.lifecycle?.desktopPhase) {
        const err = new Error(snap?.view?.lifecycle?.conflicts?.[0]?.text ||
          '本机文件尚未清理完成，请先处理冲突或退出相关应用后重试');
        if (snap?.view?.lifecycle?.conflicts?.length) err.until = conflictsResolved;
        throw err;
      }
      return true;
    },
  };
  function invalidate() {
    sessionEpoch++;
    desktopSeq++;
    clearTimeout(retry);
    failures = 0;
  }
  onWindow('ui:hidden', () => { s.visible = false; invalidate(); });
  onWindow('ui:reset', invalidate);
  onWindow('ui:shown', () => { s.visible = true; watchAddress(); });
  // A desktop read can arrive after a newer reading, timeout or switch.
  function takeTrayMood(next) {
    if (!Number.isSafeInteger(next?.serial) || next.serial <= (s.trayMood?.serial || 0)) return;
    s.trayMood = next;
    s.onTrayMood?.(next);
  }
  if (WINDOW !== 'login') on('ui:tray-mood', takeTrayMood);
  const clipboardWarning = () => s.onWarning?.('剪贴板被占用，请稍后手动清空');
  on('core:push', msg => {
    switch (msg?.event) {
      case 'snapshot': receive(msg.data); break;
      case 'update_state': updateSeq++; s.update = msg.data; render(); break;
      case 'card_signin': signinSeq++; s.signin = msg.data; render(); break;
      case 'install_state': installSeq++; s.install = msg.data; render(); break;
      case 'codex_state': codexSeq++; s.codex = msg.data; render(); break;
      case 'core_error': markOffline(s.view); healthSeq++; s.coreError = msg.data?.message || '本地服务启动失败'; render(); break;
      case 'background_state': s.takeBackground(msg.data); break;
      case 'quit_requested': s.onQuitRequested?.(msg.data || {}); break;
      case 'report_sent': case 'report_failed': s.onReport?.(); break;
      case 'clipboard_warning': clipboardWarning(); break;
      case 'notification_status': s.refreshDesktop(); break;
    }
  });
  on('secretclip:warning', clipboardWarning);
  on('secretclip:failed', clipboardWarning);
  on('background_state', data => s.takeBackground(data));
  on('quit_requested', data => s.onQuitRequested?.(data || {}));
  on('ui:env', env => {
    applyEnv(env);
    if (s.desktop && env?.theme) s.desktop.theme = env.theme;
  });
  return s;
}

export function exitText(exit, logout = false) {
  if (!exit) return '';
  const cloud = { confirmed: '云端已确认', unconfirmed: '云端尚未确认', not_applicable: '' };
  const system = { unknown: '系统后台状态未知', unconfirmed: '系统后台状态待核实', disabled: '系统后台已关闭', unchanged: '系统后台未变更' };
  if (logout) {
    return [exit.localCleaned ? '本机已退出登录' : '本机退出尚未确认',
      exit.cloudStatus === 'unconfirmed' ? '设备名额可能仍被占用，请联系管理员核实' : cloud[exit.cloudStatus],
      system[exit.systemStatus]].filter(Boolean).join('，');
  }
  return [exit.localCleaned ? '本机已停止' : '本机清理尚未确认',
    exit.localCleaned && exit.cloudStatus === 'unconfirmed' ? '账号仍待归还，联网后请重新打开处理' : cloud[exit.cloudStatus],
    system[exit.systemStatus]].filter(Boolean).join('，');
}

export function createOperation(state, session, notices, render, blocked) {
  let owner;
  return async (key, fn, current = () => true) => {
    if (owner || blocked(key) || isReadOnly(session.view)) return false;
    const token = owner = Symbol(key), epoch = session.epoch;
    state.busy = key;
    try {
      render();
      const result = await fn();
      if (!session.take(result, epoch) || !current()) return false;
      if (result?.exit && key !== 'logout') notices.info(exitText(result.exit), { tone: 'info', ttl: 12000 });
      return result ?? true;
    } catch (e) {
      if (epoch === session.epoch && current()) notices.error(e.message, { until: e.until });
      if (key.startsWith('home') || /冲突|重新确认/.test(e.message)) session.refresh();
      return false;
    } finally {
      if (owner === token) {
        owner = state.busy = null;
        render();
      }
    }
  };
}

export function confirmationKey(snap, item, includeWarning = true) {
  const v = snap?.view, g = snap?.grant;
  const target = item && v?.switcherItems?.find(i => i.id === item.id && i.source === item.source &&
    i.targetId === item.targetId && i.title === item.title && !i.isActive);
  if (item && (!target || !item.targetId)) return null;
  if (v?.hasActiveLease && (!g?.grantId || !Number.isSafeInteger(g.generation))) return null;
  return JSON.stringify([identityKey(snap), snap?.version, snap?.homesVersion, g?.grantId, g?.generation,
    v?.hasActiveLease, snap?.activeAccount, isReadOnly(v), accountsLocked(v),
    v?.installedEmail, v?.exclusiveSwitching, v?.exclusiveAccounts?.map(a => [a.id, a.status, a.isCurrent]), v?.accountCard?.canLogout, v?.lifecycle?.state,
    v?.primaryActions?.map(a => [a.id, a.disabled, a.confirm]), target?.source, target?.targetId,
    item && includeWarning ? switchNote(v, snap) : null]);
}

/** Which account a question is about, by the names the list shows. */
export function accountSummary(snap, item) {
  const current = snap?.view?.switcherItems?.find(i => i.isActive)?.title || snap?.view?.installedEmail || snap?.config?.username;
  if (item) return (current ? '从 ' + current + ' ' : '') + '切换到 ' + item.title;
  return current ? '当前账号 ' + current : '当前没有使用账号';
}

/** What leaving the account in use means for it, for a confirmation. */
export const leaveNote = v => v?.hasActiveLease ? '将先归还当前账号。' :
  v?.hasActiveRental ? '当前账号会空出来，之后可能被别人租用。' : '';

/** What switching the account costs, or nothing. Only a cost is worth a question. */
export function switchNote(v, snap) {
  const leave = leaveNote(v);
  // The hosting flags can be absent on a personal switch. An idle Mac
  // without a resident helper only has a cached snapshot until the switch.
  if (snap?.cached) return leave + '切换可能会重启 ChatGPT，运行中的任务可能中断。';
  if (v?.restartsDesktop || v?.restoreRestartsDesktop || snap?.desktopRunning) {
    return leave + '会重启 ChatGPT，运行中的任务会中断。';
  }
  return leave;
}

// One choice per window. A skipped read or changed account
// cannot authorize a switch. Decide the warning from the new view only.
export function createSwitchCheck(session, notices) {
  let checking = false;
  return async item => {
    if (checking || !session.visible || item.isActive || accountsLocked(session.view)) return;
    const epoch = session.epoch, key = confirmationKey(session.snap, item, false);
    checking = true;
    let snap;
    try { snap = await session.refresh(); } finally { checking = false; }
    if (epoch !== session.epoch || !session.visible) return;
    if (!key || !snap?.version || snap !== session.snap || snap.stale ||
        accountsLocked(snap.view) || key !== confirmationKey(snap, item, false)) {
      if (!session.readError) notices.error('状态已变化，请重新选择账号');
      return;
    }
    return snap;
  };
}

export function reportButton(title, category, loginSite) {
  category ||= /更新|下载|版本/.test(title) ? 'update' : /登录|绑定/.test(title) ? 'login' :
    /切换|换号/.test(title) ? 'switch' : /连接|网络|服务/.test(title) ? 'connect' : 'other';
  const b = btn({ label: '上报问题', size: 'sm', variant: 'ghost', onClick: () =>
    call('open_window', { window:'settings', tab:'general', section:'feedback',
      prefill:{ kind:'error', category, title, loginSite } }).catch(() => {
        b.textContent = '打开失败，重试';
      }) });
  return b;
}

// ---------- server clock ----------

// Snapshot arrival times: view.serverTime plus the time since arrival is the
// server clock, whatever the local clock says. As in the portal, the larger
// of the monotonic and wall-clock intervals covers a monotonic clock that
// pauses while the computer sleeps, and never runs a deadline backwards.
const viewClock = new WeakMap();
export function stampSnapshot(snap) {
  if (snap && typeof snap.view === 'object' && snap.view) viewClock.set(snap.view, [performance.now(), Date.now(),
    snap.connectionState === 'online' && !snap.stale && !snap.busy && !snap.cached]);
  return snap;
}

export const liveSnapshot = view => viewClock.get(view)?.[2] === true;
function markOffline(view) {
  const clock = viewClock.get(view);
  if (clock) clock[2] = false;
}

/** The server clock for a view, or the local clock for an older agent. */
export function viewNow(view) {
  const base = Date.parse(view?.serverTime || '');
  const at = viewClock.get(view);
  if (!Number.isFinite(base) || !at) return Date.now();
  return base + Math.max(performance.now() - at[0], Date.now() - at[1]);
}
