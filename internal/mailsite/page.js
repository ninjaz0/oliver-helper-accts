// Looks at the website that has an account's mail, or does one thing there. Like
// the script for OpenAI's pages it leaves nothing behind. It never touches a check
// for people: it only says where that is, and whether it has passed.
(function (cmd) {
  'use strict';
  const shown = (e) => {
    const r = e.getBoundingClientRect(), s = getComputedStyle(e);
    return r.width >= 1 && r.height >= 1 && s.visibility !== 'hidden' && s.display !== 'none' && Number(s.opacity) > 0;
  };
  const frame = (q) => Array.from(document.querySelectorAll('iframe')).find((e) => q.test(e.src) && shown(e));
  const kinds = [
    { name: 'turnstile', answer: '[name="cf-turnstile-response"]', box: (a) => a.parentElement },
    { name: 'recaptcha', answer: '[name="g-recaptcha-response"]', box: () => frame(/\/recaptcha\/.*\/anchor/), more: () => frame(/\/recaptcha\/.*\/bframe/) },
    { name: 'hcaptcha', answer: '[name="h-captcha-response"]', box: () => frame(/hcaptcha\..*frame=checkbox/), more: () => frame(/hcaptcha\..*frame=challenge/) },
  ];
  // The first check without an answer, or else the first of all.
  const find = () => {
    const all = kinds.flatMap((k) => Array.from(document.querySelectorAll(k.answer)).map((a) => ({ k, a })));
    return all.find((c) => !c.a.value) || all[0];
  };
  const c = find(), puzzle = c && c.k.more && c.k.more(), box = c && (puzzle || c.k.box(c.a));

  if (cmd.do === 'look') {
    const r = box && shown(box) ? box.getBoundingClientRect() : null, seen = r && r.height >= 40 && r.width >= 120;
    return JSON.stringify({
      url: location.origin + location.pathname, state: document.readyState, born: performance.timeOrigin,
      check: c ? {
        kind: c.k.name, passed: !!c.a.value, puzzle: !!puzzle,
        hole: seen ? { x: Math.floor(r.x), y: Math.floor(r.y), w: Math.ceil(r.width), h: Math.ceil(r.height) } : undefined,
        whole: !!seen && r.x >= 0 && r.y >= 0 && r.right <= innerWidth && r.bottom <= innerHeight,
      } : undefined,
      visible: document.visibilityState,
    });
  }
  if (cmd.do === 'centre') {
    if (box) box.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
    return JSON.stringify({ ok: !!box });
  }
})
