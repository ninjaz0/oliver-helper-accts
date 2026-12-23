// Pass a native dialog, title, body, foot, close and optionally live, confirm,
// cancel. HTML is caller-rendered. Async reads should use task.signal and
// commit through update(task, fn) (including catch/finally and copy feedback).
import { refresh, still, timing } from './motion.js';

let titleSequence = 0;
const controls = 'button, input, select, textarea, fieldset';
const focusable = 'button, input, select, textarea, a[href], summary, [tabindex]';

/** Copies of what an element shows. No code can take them for the real thing. */
export function picture(root) {
  const copy = root.cloneNode(true), fields = 'input:not([type="password"]), textarea, select';
  const values = root.querySelectorAll(fields);
  copy.querySelectorAll(fields).forEach((el, i) => {
    if (el.type === 'checkbox' || el.type === 'radio') el.checked = values[i].checked;
    else if (el.type !== 'file') el.value = values[i].value;
  });
  for (const el of copy.querySelectorAll('*')) {
    if (el.type === 'password') { el.removeAttribute('value'); el.value = ''; }
    if (el.id) el.classList.add('was-' + el.id);
    for (const name of el.getAttributeNames()) if (name.startsWith('data-')) el.removeAttribute(name);
    for (const name of ['id', 'name', 'form', 'for', 'autofocus', 'aria-live']) el.removeAttribute(name);
    if (/^(alert|status)$/.test(el.getAttribute('role'))) el.removeAttribute('role');
  }
  for (const form of copy.querySelectorAll('form')) {
    const box = root.ownerDocument.createElement('div');
    box.className = form.className;
    box.append(...form.childNodes);
    form.replaceWith(box);
  }
  for (const el of copy.children) el.inert = true;
  return [...copy.childNodes];
}

export function createModalController(els, opts = {}) {
  const { dialog, title, body, foot } = els;
  const doc = dialog.ownerDocument;
  const live = els.live ?? doc.createElement('div');
  live.classList.add('modal__live');
  live.setAttribute('role', 'status');
  live.setAttribute('aria-live', 'polite');
  live.tabIndex = -1;
  const check = doc.createElement('button');
  check.type = 'button';
  check.className = 'btn modal__check';
  check.hidden = true;
  if (!els.live) dialog.insertBefore(live, foot);
  dialog.insertBefore(check, foot);
  title.id ||= `dialog-title-${++titleSequence}`;
  title.tabIndex = -1;
  dialog.setAttribute('aria-labelledby', title.id);
  dialog.setAttribute('aria-modal', 'true');
  let current;
  let instanceId = 0;
  let taskToken = 0;
  const locked = () => !!current && current.phase !== 'ready';
  const isCurrent = token => !!current && (token === current.instance || token === current.task);
  function update(token, fn) {
    if (!isCurrent(token)) return false;
    fn();
    return true;
  }
  function nextTask() {
    if (!current || locked()) return null;
    const previous = current.taskController;
    current.taskController = new AbortController();
    current.task = Object.freeze({ instanceId, taskToken: ++taskToken, signal: current.taskController.signal });
    previous?.abort();
    return current.task;
  }
  function announce(message, token = current?.task) {
    return update(token, () => { live.textContent = message; });
  }
  function lock() {
    const nodes = new Set([...dialog.querySelectorAll(controls), els.confirm, els.cancel, els.close]);
    for (const el of nodes) {
      if (!el || el === check || el.disabled) continue;
      current.disabled.push(el);
      el.disabled = true;
    }
    for (const el of [body, foot]) {
      if (!el.inert) {
        current.inert.push(el);
        el.inert = true;
      }
    }
  }
  function phase(value, message) {
    current.phase = value;
    dialog.dataset.phase = value;
    const busy = value === 'pending' || value === 'checking';
    body.setAttribute('aria-busy', String(busy));
    check.hidden = value !== 'uncertain';
    check.textContent = current.verify ? '刷新核对' : '重新加载页面核对（将清除草稿）';
    if (value === 'ready') {
      for (const el of current.disabled.splice(0)) el.disabled = false;
      for (const el of current.inert.splice(0)) el.inert = false;
      current.verify = null;
    }
    live.textContent = message;
    if (message) (check.hidden ? live : check).focus();
  }
  // The dialog is over at once: its fields are gone and its reads stopped. A
  // picture of it stays while the browser fades it out.
  function fadeOut() {
    if (still() || !globalThis.CSS?.supports?.('transition-behavior', 'allow-discrete')) return null;
    const leaving = instanceId, heading = title.textContent, looks = [body, foot].map(picture);
    return () => {
      title.textContent = heading;
      body.replaceChildren(...looks[0]);
      foot.replaceChildren(...looks[1]);
      setTimeout(() => {
        if (current || instanceId !== leaving) return;
        title.textContent = '';
        body.replaceChildren();
        foot.replaceChildren();
      }, timing(1).duration + 60);
    };
  }
  function finish(restore, keepOpen = false) {
    if (!current) return;
    const previous = current;
    phase('ready', '');
    current = null;
    previous.taskController?.abort();
    const leave = restore && dialog.open && !keepOpen ? fadeOut() : null;
    if (dialog.open && !keepOpen) dialog.close();
    title.textContent = '';
    body.replaceChildren();
    foot.replaceChildren();
    leave?.();
    previous.onClose?.();
    if (restore && !current) {
      const trigger = typeof previous.trigger === 'function' ? previous.trigger() : previous.trigger;
      const target = trigger?.isConnected && !trigger.disabled ? trigger : opts.fallbackFocus?.();
      target?.focus({ preventScroll: true });
    }
  }
  function close(token = current?.instance) {
    if (locked() || !isCurrent(token)) return false;
    finish(true);
    return true;
  }
  function open({ title: heading, bodyHTML = '', footHTML = '', trigger, initialFocus, onClose }) {
    if (locked()) return null;
    trigger ??= current?.trigger ?? doc.activeElement;
    // The next step of an open dialog takes its place without closing it.
    const again = !!current && dialog.open, same = again && title.textContent === heading;
    const held = same && (body.contains?.(doc.activeElement) || foot.contains?.(doc.activeElement)) && doc.activeElement.id;
    finish(false, again);
    current = { instance: ++instanceId, trigger, onClose, phase: 'ready', disabled: [], inert: [] };
    const task = nextTask();
    title.textContent = heading;
    body.innerHTML = bodyHTML;
    body.scrollTop = 0;
    foot.innerHTML = footHTML;
    foot.hidden = !footHTML;
    phase('ready', '');
    if (!dialog.open) dialog.showModal();
    else if (!same) for (const el of [title, body, foot]) refresh(el);
    const focus = (held && dialog.querySelector('#' + CSS.escape(held))) ||
      (typeof initialFocus === 'function' ? initialFocus() : initialFocus);
    (focus ?? dialog.querySelector('[autofocus]') ?? title).focus();
    return task;
  }

  // verify refreshes the affected resource and returns { adopted, committed }.
  // An adopted snapshot with committed === false explicitly permits a retry.
  async function reconcile(verify = current?.verify) {
    if (current?.phase !== 'uncertain' || !verify) return false;
    const token = current.task;
    phase('checking', '正在核对操作结果…');
    let result;
    try { result = await verify(token); } catch { /* remain locked */ }
    if (!isCurrent(token)) return false;
    if (result?.adopted !== true || typeof result.committed !== 'boolean') {
      phase('uncertain', '操作结果待核对，请再次刷新核对。');
      return false;
    }
    phase('ready', result.committed ? '' : '已核对，操作未生效，可重新提交。');
    if (result.committed) close(token);
    return true;
  }

  async function runPending(fn, { payload, verify = opts.verify, message = '正在处理，请稍候…', token } = {}) {
    if (!current || locked() || (token != null && !isCurrent(token))) return;
    const captured = structuredClone(typeof payload === 'function' ? payload() : payload);
    const task = nextTask();
    current.verify = verify;
    lock();
    phase('pending', message);
    try {
      const result = await fn(captured, task);
      if (!isCurrent(task)) return;
      phase('ready', '');
      close(task);
      return { ok: true, result };
    } catch (error) {
      if (!isCurrent(task)) return;
      const uncertain = error.status === 0 || error.status === 408 || error.status >= 500 ||
        (error.status >= 200 && error.status < 300) ||
        ['AbortError', 'TimeoutError', 'TypeError'].includes(error.name);
      if (uncertain) {
        phase('uncertain', '操作结果待核对，请刷新核对后再试。');
      } else {
        phase('ready', error.message || '提交失败，请检查输入。');
      }
      return { ok: false, error, uncertain };
    }
  }

  check.addEventListener('click', () => {
    if (current?.phase !== 'uncertain') return;
    if (current.verify) reconcile();
    else doc.defaultView.location.reload();
  });
  els.close?.addEventListener('click', () => close());
  els.cancel?.addEventListener('click', () => close());
  dialog.addEventListener('cancel', event => { event.preventDefault(); close(); });
  dialog.addEventListener('close', () => { if (!dialog.open) finish(true); });
  dialog.addEventListener('click', event => {
    if (event.target === dialog || event.target.closest?.('[data-modal-cancel]')) {
      event.preventDefault();
      close();
    }
  });
  dialog.addEventListener('submit', event => {
    if (locked()) {
      event.preventDefault();
      event.stopImmediatePropagation();
    }
  }, true);
  dialog.addEventListener('keydown', event => {
    if (event.key === 'Escape') {
      event.preventDefault();
      close();
    }
    if (event.key !== 'Tab') return;
    const items = [...dialog.querySelectorAll(focusable)].filter(el =>
      el.tabIndex >= 0 && !el.matches(':disabled') && !el.closest('[hidden], [inert]') && el.getClientRects().length);
    const index = items.indexOf(doc.activeElement);
    if (index < 0 || (event.shiftKey ? index === 0 : index === items.length - 1)) {
      event.preventDefault();
      (items.at(event.shiftKey ? -1 : 0) ?? live).focus();
    }
  });
  return {
    open, close, forceClose: () => finish(false), nextTask, isCurrent, update, announce, runPending, reconcile,
    get instanceId() { return current?.instance; },
    get taskToken() { return current?.task; },
    get pending() { return locked(); },
    get phase() { return current?.phase ?? 'closed'; },
  };
}
