import { api } from '../api.js';

// One visit to the inbox. Keep the "new" highlight through polling, but never
// carry it across a manual edit or a later occurrence of the same error.
export function reportReads(slot, modal, changed) {
  const fresh = new Map(), pending = new Map();
  const key = r => r.id || r.fingerprint;
  const unread = r => r.id ? r.status === 'new' : !r.resolvedAt && r.seen === false;
  const acknowledged = r => r.id ? fresh.get(r.id) === r.version + 1 : fresh.get(r.fingerprint) === r.version;
  function observe(rows, signal) {
    const targets = new Map();
    for (const el of slot.querySelectorAll('[data-error]')) {
      const r = rows.get(el.dataset.error);
      if (r && unread(r)) targets.set(el.querySelector('.error-title'), r);
    }
    if (!targets.size) return;
    const visible = () => !signal.aborted && slot.isConnected && !slot.inert && !document.hidden && !modal.open;
    const observer = new IntersectionObserver(entries => {
      if (!visible()) return;
      const batch = [];
      for (const { target, intersectionRatio } of entries) {
        const r = targets.get(target);
        if (!r || intersectionRatio < 1 || !target.isConnected) continue;
        observer.unobserve(target);
        targets.delete(target);
        if (!unread(r) || acknowledged(r) || pending.has(key(r))) continue;
        batch.push(r);
      }
      for (let i = 0; i < batch.length; i += 200) mark(batch.slice(i, i + 200));
    }, { threshold: 1 });
    function watch() {
      observer.disconnect();
      if (visible()) for (const el of targets.keys()) observer.observe(el);
    }
    document.addEventListener('visibilitychange', watch, { signal });
    modal.addEventListener('close', watch, { signal });
    signal.addEventListener('abort', () => observer.disconnect(), { once: true });
    watch();
  }

  function mark(batch) {
    const body = batch[0].id
      ? { reports: batch.map(({ id, version }) => ({ id, version })) }
      : { errors: batch.map(({ fingerprint, version }) => ({ fingerprint, version })) };
    const request = api.errorLogs('error-logs/seen', 'POST', body).then(({ versions }) => {
      for (const r of batch) {
        if (!r.id) fresh.set(r.fingerprint, r.version);
        else if (versions[r.id]) fresh.set(r.id, versions[r.id]);
      }
      changed();
    }).catch(() => {
      // Automatic reads are best effort. The next snapshot retries unread rows.
    }).finally(() => {
      for (const r of batch) pending.delete(key(r));
    });
    for (const r of batch) pending.set(key(r), request);
  }

  return {
    observe,
    isNew: r => unread(r) || (fresh.has(key(r)) && fresh.get(key(r)) === r.version),
    async beforeEdit(r) {
      // The click may arrive before the intersection callback.
      if (unread(r) && !acknowledged(r) && !pending.has(key(r)) && !document.hidden) mark([r]);
      // Wait only for this row. Adopt only a version our own read produced.
      await pending.get(key(r));
      if (r.status === 'new' && acknowledged(r)) {
        r.version++;
        r.status = 'triaged';
      }
    },
  };
}
