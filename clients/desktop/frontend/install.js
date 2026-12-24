// install.js — installing ChatGPT (docs/install-apps). The texts come from Go, see
// internal/appinstall/job.go.
import { h, btn, icon, spinner, call } from './ui.js';

/**
 * What stands above the main button of a window. leads says that it asks for the
 * first click, so that the button below steps back.
 */
export function createInstaller({ session, redraw, onError }) {
  // Apart from the other operations of a window: none of them has to wait.
  let working = false;
  async function run(action) {
    if (working) return;
    working = true;
    redraw();
    try { await call('install_chatgpt', { action }); }
    catch (e) { onError(e.message); }
    finally { working = false; redraw(); }
  }
  const act = (label, action, opt) => btn({ label, fkey: 'install:' + action, disabled: working, onClick: () => run(action), ...opt });
  const small = { size: 'sm', variant: 'ghost' };
  const first = (label, action, name) => act(label, action, { icon: name, block: true, variant: 'primary', cls: 'in-first' });

  function box(s) {
    const bad = s.phase === 'failed', loading = s.phase === 'downloading';
    const acts = bad ? [act(s.retry, 'start', { size: 'sm', variant: 'primary' }), s.other ? act(s.other, 'elsewhere', small) : null]
      : s.phase === 'waiting' ? [act('取消', 'cancel', small), act(s.other, 'elsewhere', small)]
      : [];
    return h('div', { class: 'in-box' + (bad ? ' is-bad' : s.phase === 'done' ? ' is-ok' : ''), role: bad ? 'alert' : 'status', dataset: { part: 'install' } },
      h('div', { class: 'in-box__head' }, s.phase === 'done' ? icon('check-circle') : bad ? icon('alert-triangle') : spinner(),
        h('strong', null, s.title), loading ? h('span', { class: 'num' }, s.percent + '%') : null),
      loading ? h('progress', { max: 100, value: s.percent, 'aria-label': s.title }) : null,
      s.text || loading ? h('div', { class: 'in-box__text num' }, h('span', null, s.text || ''), loading ? act('取消', 'cancel', small) : null) : null,
      acts.length ? h('div', { class: 'in-box__acts' }, ...acts) : null);
  }

  return {
    /**
     * @param active whether this computer already uses an account
     * @param begun  only what somebody has begun, nothing new
     */
    render(active, begun = false) {
      const s = session.install;
      if (begun && (!s?.phase || s.phase === 'done')) return { leads: false, nodes: [] };
      if (!s?.phase) return s?.wanted ? { leads: true, nodes: [first('安装 ChatGPT', 'start', 'download')] } : { leads: false, nodes: [] };
      if (s.phase === 'done') return active ? { leads: true, nodes: [first('打开 ChatGPT', 'open')] } : { leads: false, nodes: [box(s)] };
      return { leads: true, nodes: [box(s)] };
    },
    /** For the row of ChatGPT on the environment page: its button, and what goes below it. */
    row(missing) {
      const s = session.install;
      if (s?.phase && s.phase !== 'done') return { below: box(s) };
      return s && missing ? { button: act('安装', 'start', { size: 'sm', variant: 'tonal' }) } : {};
    },
  };
}
