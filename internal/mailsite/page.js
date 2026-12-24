// Looks at the website that has an account's mail, or does one thing there. Like
// the script for OpenAI's pages it leaves nothing behind. It never touches a check
// for people: it only says where that is, and whether it has passed.
(function (cmd) {
  'use strict';
  const shown = (e) => {
    const r = e.getBoundingClientRect(), s = getComputedStyle(e);
    return r.width >= 1 && r.height >= 1 && s.visibility !== 'hidden' && s.display !== 'none' && Number(s.opacity) > 0;
  };
  const off = (e) => e.matches(':disabled') || e.getAttribute('aria-disabled') === 'true' || !!e.closest('[inert]');
  const at = (name) => { const q = (cmd.site || {})[name]; return q ? Array.from(document.querySelectorAll(q)).find(shown) : null; };
  // Cloudflare's box answers into a hidden field beside it. The first one without
  // an answer counts, or else the first of all.
  const answers = Array.from(document.querySelectorAll('[name="cf-turnstile-response"]'));
  const answer = answers.find((e) => !e.value) || answers[0], box = answer && answer.parentElement;
  const names = ['email', 'password', 'secret', 'line', 'otp'];

  if (cmd.do === 'look') {
    const r = box && shown(box) ? box.getBoundingClientRect() : null, seen = r && r.height >= 40 && r.width >= 120;
    const code = at('code'), submit = at('submit'), time = at('time');
    return JSON.stringify({
      url: location.origin + location.pathname, state: document.readyState, born: performance.timeOrigin, visible: document.visibilityState,
      check: answer ? {
        passed: !!answer.value,
        hole: seen ? { x: Math.floor(r.x), y: Math.floor(r.y), w: Math.ceil(r.width), h: Math.ceil(r.height) } : undefined,
        whole: !!seen && r.x >= 0 && r.y >= 0 && r.right <= innerWidth && r.bottom <= innerHeight,
      } : undefined,
      // Others want more than a click on a small box.
      other: Array.from(document.querySelectorAll('iframe')).some((e) => /\/recaptcha\/|hcaptcha\./.test(e.src) && shown(e)),
      fields: names.filter((n) => { const e = at(n); return e && !off(e); }), empty: names.filter((n) => { const e = at(n); return e && !off(e) && !e.value; }),
      submit: !!submit && !off(submit), refresh: !!at('refresh'),
      text: code ? String(code.innerText || code.value || '').slice(0, 2000) : '', time: time ? String(time.innerText || '').slice(0, 60) : '',
    });
  }
  const done = (ok) => JSON.stringify({ ok: !!ok });
  if (cmd.do === 'centre') {
    if (box) box.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
    return done(box);
  }
  if (location.origin !== cmd.origin) return done(false);
  const e = at(cmd.name);
  if (!e || off(e)) return done(false);
  if (cmd.do === 'click' && (cmd.name === 'submit' || cmd.name === 'refresh')) { e.click(); return done(true); }
  if (cmd.do === 'fill' && names.includes(cmd.name)) {
    const kind = e instanceof HTMLTextAreaElement ? HTMLTextAreaElement : HTMLInputElement;
    e.focus();
    Object.getOwnPropertyDescriptor(kind.prototype, 'value').set.call(e, cmd.value); // React only notices the prototype's setter
    e.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: cmd.value }));
    e.dispatchEvent(new Event('change', { bubbles: true }));
    return done(e.value.length > 0);
  }
  return done(false);
})
