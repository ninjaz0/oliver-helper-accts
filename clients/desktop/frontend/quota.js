import { toggle, toggleBusy } from './ui.js';

// Local to this computer. Turning off all notifications keeps the preference.
export function quotaPreference(toggleRow, session, notices, redraw) {
  const control = toggle({ checked: true, labelledby: 'pref-quota', fkey: 'pref:quota', onChange: change });
  const row = toggleRow('额度提醒', 'pref-quota', null, control);

  async function change(enabled, revert) {
    toggleBusy(control, true);
    try {
      await session.preference('update_preferences', { quotaRemindersOff: !enabled });
    } catch (e) {
      revert();
      notices.error(e.message);
    } finally {
      toggleBusy(control, false);
      redraw();
    }
  }

  return { row, render(snap, locked) {
    row.hidden = !snap?.enrolled || snap.view?.userKind !== 'exclusive';
    if (!control.hasAttribute('aria-disabled')) control.setAttribute('aria-checked', String(!snap?.config?.quotaRemindersOff));
    control.disabled = locked || !snap?.config?.notifyExpiry;
  } };
}
