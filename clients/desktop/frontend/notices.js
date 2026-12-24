let noticeSeq = 0;

// Notice actions still usable in readOnly. Every Go notice action is a Core write
// which the bridge rejects while readOnly (contract §4).
const READONLY_SAFE_ACTIONS = new Set();

export class NoticeQueue {
  constructor(onChange) {
    this.onChange = onChange;
    this.local = [];
    this.page = 0;
    this.prevKeys = new Set();
    this.shownPriority = Infinity;
    this.doneSince = new Map();
    this.waits = new Map();
  }

  /** The page shows this one now, or none. What waits has to stay for its time. */
  shown(id) {
    if (id === this.onScreen) return;
    clearTimeout(this.dwell);
    this.onScreen = id;
    const wait = this.waits.get(id);
    if (wait) this.dwell = setTimeout(() => { this.waits.delete(id); wait.done(); }, wait.ms);
  }

  /**
   * Priority 2: dismissible operation error. opts.until(view) drops it by itself
   * once the state it describes is gone (e.g. the local conflict was resolved).
   * opts.first: it answers what the user has just done, so it goes before others.
   */
  error(text, { until, first } = {}) {
    const id = 'err:' + ++noticeSeq;
    this.local = this.local.filter((n) => !(n.priority === 2 && n.text === text));
    this.local[first ? 'unshift' : 'push']({ id, priority: 2, tone: 'danger', icon: 'alert-circle', text, dismissible: true, until });
    if (first) this.page = 0;
    this.onChange();
  }

  /**
   * Priority 7: transient info / success that disappears after ttl.
   * opts.wait: the time counts from when it is on screen, see shown(). For what
   * is said only once, and may stand behind something else at first. onShown
   * is called when that time is over. opts.id: it is in the queue once only.
   */
  info(text, { tone = 'success', action, actionLabel, onAction, ttl, wait, onShown, id = 'info:' + ++noticeSeq } = {}) {
    if (this.local.some((n) => n.id === id)) return;
    if (action) this.local = this.local.filter(n => n.localAction !== action);
    const ic = tone === 'success' ? 'check-circle' : 'info';
    this.local.push({ id, priority: 7, tone, icon: ic, text, actionLabel, onAction, localAction: action });
    const ms = ttl || (onAction ? 8000 : 4000);
    if (wait) this.waits.set(id, { ms, done: () => { onShown?.(); this.dismiss(id); } });
    else setTimeout(() => this.dismiss(id), ms);
    this.onChange();
  }

  dismiss(id) {
    if (id === 'desktop_transition') {
      this.deferred = this.waiting;
      this.onChange();
      return;
    }
    if (id === 'last_error') {
      this.lastErrorDismissed = this.lastErrorShown;
      this.onChange();
      return;
    }
    const dismissed = this.local.find(n => n.id === id);
    if (dismissed && dismissed.text === this.lastErrorShown) this.lastErrorDismissed = dismissed.text;
    const before = this.local.length;
    this.local = this.local.filter((n) => n.id !== id);
    if (this.local.length !== before) this.onChange();
  }

  clearTransient() {
    this.deferred = null;
    this.local = this.local.filter((n) => n.priority !== 2);
  }

  /**
   * Merged, priority-sorted queue for the current view.
   * opts.exclude: texts already shown by the lifecycle panel (not repeated here).
   * opts.readOnly: Go notices keep their text but lose write actions (contract §5).
   */
  items(view, coreError, opts = {}) {
    if (this.identity !== opts.identity) {
      if (this.identity !== undefined) { this.local = []; this.waits.clear(); this.shown(''); }
      this.identity = opts.identity;
      this.lastErrorDismissed = this.deferred = null;
      this.doneSince.clear();
      this.prevKeys.clear();
      this.page = 0;
    }
    const done = new Set();
    const pending = view?.lifecycle?.pendingReturn;
    this.local = this.local.filter(n => !n.until?.(view) && !opts.exclude?.has(n.text) &&
      n.text !== coreError && !(pending && (pending.text === n.text || /归还.*待核实/.test(n.text))));
    const list = [];
    if (opts.readError) list.push({ id: 'retry', priority: 0, text: opts.readError, tone: 'warn', actionLabel: '重试', onAction: opts.retry });
    if (coreError) list.push({ id: 'core_error', priority: 3, tone: 'danger', icon: 'alert-circle', text: coreError });
    // Only the Go view knows when a failure is relevant and safe to show.
    const notices = view?.notices || [];
    if (view?.lifecycle?.desktopPhase) {
      this.local = this.local.filter(n => !/ChatGPT 尚未退出|本机文件尚未清理/.test(n.text));
    }
    this.waiting = view?.lifecycle?.desktopPhase;
    if (this.deferred !== this.waiting) this.deferred = null;
    const failure = notices.find(n => n.id === 'last_error');
    const errorVersion = JSON.stringify([failure?.text, failure?.action, failure?.tone, this.waiting, opts.batch]);
    if (errorVersion !== this.errorVersion) this.lastErrorDismissed = '';
    this.errorVersion = errorVersion;
    this.lastErrorShown = failure?.text;
    for (let n of notices) {
      if (n.id === 'last_error') continue;
      if (n.id === 'desktop_transition' && ['waiting_install', 'waiting_personal'].includes(this.waiting)) {
        if (this.deferred) continue;
        n = { ...n, text: (n.text || '') + (n.actionLabel === '恢复' ? '' : '退出 ChatGPT 后自动重试。'), defer: true };
      }
      if (opts.exclude && !n.stepper && (opts.exclude.has('id:' + n.id) || opts.exclude.has(n.text))) continue;
      if (opts.readOnly && n.action && !READONLY_SAFE_ACTIONS.has(n.action)) n = { ...n, action: '', actionLabel: '' };
      if (n.stepper && n.stepper.done) {
        const key = JSON.stringify([opts.batch, n.id, n.action, n.stepper.title]);
        done.add(key);
        if (!this.doneSince.has(key)) {
          this.doneSince.set(key, Date.now());
          setTimeout(() => this.onChange(), 1800)?.unref?.();
        }
        if (Date.now() - this.doneSince.get(key) >= 1800) continue;
      }
      list.push(n);
    }
    for (const key of this.doneSince.keys()) if (!done.has(key)) this.doneSince.delete(key);
    this.local = this.local.filter(local => !list.some(n => n.text === local.text));
    list.push(...this.local);
    if (failure?.text && failure.text !== this.lastErrorDismissed
      && !opts.exclude?.has('id:last_error') && !opts.exclude?.has(failure.text)
      && !notices.some(n => n.id !== 'last_error' && n.text === failure.text)
      && !list.some(n => n.text === failure.text)) {
      list.push({ ...failure, dismissible: true });
    }
    list.sort((a, b) => a.priority - b.priority);

    // A newly arrived item that outranks the one on screen jumps back to page 1.
    const key = n => JSON.stringify([n.id, opts.batch, this.waiting, n.action, n.priority, n.tone,
      n.stepper?.steps?.map(step => step.state), n.stepper?.failed, n.priority <= 2 || n.tone === 'danger' ? n.text : '']);
    const keys = new Set(list.map(key));
    if (list.some((n) => !this.prevKeys.has(key(n)) && n.priority < this.shownPriority)) this.page = 0;
    this.prevKeys = keys;
    if (this.page >= list.length) this.page = 0;
    this.shownPriority = list.length ? list[this.page].priority : Infinity;
    return list;
  }

  next() {
    this.page += 1;
    this.onChange();
  }
}
