// Describes the page that is showing, or performs one action on it, and returns
// the outcome as text. It leaves nothing behind on the page, and the page gets
// no way to call the program. Go decides what to do, see flow.go.
(function (cmd) {
  'use strict';
  const clean = (s, n) => String(s || '').replace(/\s+/g, ' ').trim().slice(0, n);
  const shown = (e) => {
    const r = e.getBoundingClientRect();
    if (r.width < 1 || r.height < 1) return false;
    const s = getComputedStyle(e);
    return s.visibility !== 'hidden' && s.display !== 'none';
  };
  // A form that is being sent disables its fields, often through a fieldset,
  // which the property of the element itself does not show.
  const off = (e) => e.matches(':disabled') || e.getAttribute('aria-disabled') === 'true' || !!e.closest('[inert]');
  const forms = Array.from(document.forms);
  const labelOf = (e) => clean(e.getAttribute('aria-label') || (e.labels && e.labels[0] && e.labels[0].innerText) || e.placeholder, 60);
  const fields = Array.from(document.querySelectorAll('input'))
    .filter((e) => !/^(hidden|checkbox|radio|submit|button|image|file|range|color)$/.test(e.type) && !e.readOnly && shown(e))
    .slice(0, 20);
  const buttons = Array.from(document.querySelectorAll('button,a[href],[role=button],[role=link],[role=option],[role=radio],input[type=submit]'))
    .filter(shown).slice(0, 60);
  const field = (e, i) => ({
    i, type: e.type, name: clean(e.name, 40), id: clean(e.id, 40), ac: clean(e.autocomplete, 40), mode: clean(e.inputMode, 20),
    label: labelOf(e), max: e.maxLength, filled: e.value.length > 0, disabled: off(e), form: forms.indexOf(e.form),
  });
  const button = (e, i) => ({
    i, tag: e.tagName.toLowerCase(), type: e.tagName === 'A' ? '' : clean(e.type, 12), name: clean(e.name, 40), value: clean(e.value, 60),
    path: e.tagName === 'A' && e.origin === location.origin ? clean(e.pathname, 80) : '',
    text: clean(e.innerText || e.value || e.getAttribute('aria-label'), 80),
    disabled: off(e), form: forms.indexOf(e.form || e.closest('form')),
  });

  if (cmd.do === 'look') {
    const parts = fields.length ? fields : buttons.filter((e) => e.tagName !== 'A');
    const count = (q) => document.querySelectorAll(q).length;
    return JSON.stringify({
      busy: parts.length > 0 && parts.every(off) || Array.from(document.querySelectorAll('[aria-busy=true]')).some(shown),
      marks: `disabled ${count(':disabled')}, fieldset ${count('fieldset:disabled')}, aria-disabled ${count('[aria-disabled=true]')}, aria-busy ${count('[aria-busy=true]')}, inert ${count('[inert]')}`,
      url: location.origin + location.pathname, title: clean(document.title, 120), lang: document.documentElement.lang,
      state: document.readyState, born: performance.timeOrigin, agent: navigator.userAgent,
      text: clean(document.body && document.body.innerText, 1500),
      heads: Array.from(document.querySelectorAll('h1,h2')).filter(shown).slice(0, 6).map((e) => clean(e.innerText, 120)),
      alerts: Array.from(document.querySelectorAll('[role=alert],[aria-live=assertive],[aria-live=polite],[id$=error],[id$=error-message],[class*=error i]'))
        .filter(shown).slice(0, 6).map((e) => clean(e.innerText, 200)).filter(Boolean),
      check: !!document.querySelector('input[name="cf-turnstile-response"],iframe[src*="challenges.cloudflare.com"],#challenge-running,#challenge-stage'),
      // Beside a form the check has its own answer, empty until it has passed.
      open: Array.from(document.querySelectorAll('input[name="cf-turnstile-response"]')).some((e) => !e.value),
      // The check itself is out of reach, but not the room that it takes.
      box: Array.from(document.querySelectorAll('input[name="cf-turnstile-response"]')).some((e) => {
        if (e.value) return false;
        const r = (e.parentElement || e).getBoundingClientRect();
        return r.height >= 40 && r.width >= 120;
      }),
      fields: fields.map(field), buttons: buttons.map(button),
    });
  }

  // The page may have changed since it was described: compare before acting.
  const done = (ok, why) => JSON.stringify({ ok, why: ok ? '' : why });
  if (location.origin !== cmd.origin) return done(false, 'origin');
  // Codes can have a box for each digit.
  const boxes = (i) => fields[i].maxLength === 1 ? fields.slice(i).filter((e) => e.maxLength === 1) : [fields[i]];
  if (cmd.do === 'click') {
    // A key that somebody has pressed can have changed what was filled in.
    if (cmd.holds) {
      const { i, type, name, value } = cmd.holds;
      if (!fields[i] || fields[i].type !== type || clean(fields[i].name, 40) !== name) return done(false, 'changed');
      const plain = (s) => type === 'password' ? s : s.replace(/[\s-]/g, '').toLowerCase();
      if (plain(boxes(i).map((e) => e.value).join('')) !== plain(value)) return done(false, 'typed');
    }
    const e = buttons[cmd.i];
    if (!e || button(e, cmd.i).text !== cmd.text) return done(false, 'changed');
    if (button(e, cmd.i).disabled) return done(false, 'disabled');
    e.click();
    return done(true);
  }
  if (cmd.do === 'fill') {
    const at = fields[cmd.i];
    if (!at || at.type !== cmd.type || clean(at.name, 40) !== cmd.name) return done(false, 'changed');
    if (off(at)) return done(false, 'disabled');
    const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
    const put = (e, v) => {
      e.focus();
      setter.call(e, v); // React only notices the prototype's setter
      e.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: v }));
      e.dispatchEvent(new Event('change', { bubbles: true }));
    };
    const parts = boxes(cmd.i);
    if (at.maxLength === 1 && parts.length >= cmd.value.length) Array.from(cmd.value).forEach((c, n) => put(parts[n], c));
    else put(at, cmd.value);
    return done(at.value.length > 0, 'empty');
  }
})
