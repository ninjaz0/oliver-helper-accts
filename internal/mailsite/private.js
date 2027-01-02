// The ordinary visit script and its commands stay unchanged. On a protected
// visit the document must remain covered once it has received any input.
function privateVisit(run, cmd) {
  'use strict';
  if (cmd.do === 'fill') {
    if (location.origin !== cmd.origin || document.readyState !== 'complete') return '{"ok":false}';
    const root = document.documentElement;
    root.style.setProperty('opacity', '0', 'important');
    if (getComputedStyle(root).opacity !== '0') return '{"ok":false}';
  }
  const result = run(cmd);
  if (cmd.do !== 'look') return result;
  const check = JSON.parse(result).check;
  if (!check?.hole || check.passed) return result;

  // Don't show a changed form through the opening for the check.
  const answer = Array.from(document.querySelectorAll('[name="cf-turnstile-response"]')).find(e => !e.value);
  const r = answer?.parentElement?.getBoundingClientRect();
  if (!r || answer.type !== 'hidden') return '{"other":true}';
  for (const name of ['email', 'password', 'secret', 'line', 'otp']) {
    if (!cmd.site[name]) continue;
    for (const field of document.querySelectorAll(cmd.site[name])) {
      const f = field.getBoundingClientRect();
      if (f.width && f.height && (field.value ||
          (f.left < r.right && f.right > r.left && f.top < r.bottom && f.bottom > r.top))) return '{"other":true}';
    }
  }
  return result;
}
