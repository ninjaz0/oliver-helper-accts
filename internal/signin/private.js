// Only for a protected login. Remove the previous mask while measuring and
// put it back synchronously before the browser paints the next frame.
function privateLook(read, cmd) {
  'use strict';
  const mask = 'data-accts-check';
  const old = document.querySelector('[' + mask + ']');
  if (old) old.removeAttribute(mask);
  if (document.adoptedStyleSheets?.some(s => s.acctsCheck)) {
    document.adoptedStyleSheets = document.adoptedStyleSheets.filter(s => !s.acctsCheck);
  }
  const result = read(cmd);
  const page = JSON.parse(result);

  // Include read-only and disabled fields, and text beyond the short preview.
  const inputs = Array.from(document.querySelectorAll('input:not([type=hidden]),textarea,[contenteditable=true]')).filter(e => {
    const r = e.getBoundingClientRect();
    return e.type !== 'checkbox' && e.type !== 'radio' && r.width && r.height && getComputedStyle(e).visibility !== 'hidden';
  });
  page.sensitive = inputs.length > 0 || (document.body?.innerText || '').includes('@') || document.title.includes('@');
  if (!cmd.centreCheck || !page.sensitive || !document.adoptedStyleSheets) return JSON.stringify(page);

  for (const answer of document.querySelectorAll('input[name="cf-turnstile-response"]')) {
    const box = answer.parentElement;
    if (answer.value || answer.type !== 'hidden' || !box || box.innerText.includes('@')) continue;
    let r = box.getBoundingClientRect();
    if (r.height < 40 || r.height > 160 || r.width < 120) continue;
    if (r.y < 0 || r.bottom > innerHeight || r.x < 0 || r.right > innerWidth) {
      box.scrollIntoView({block:'center', inline:'center', behavior:'instant'});
      r = box.getBoundingClientRect();
    }
    const overlaps = inputs.some(e => {
      const f = e.getBoundingClientRect();
      return f.left < r.right && f.right > r.left && f.top < r.bottom && f.bottom > r.top;
    });
    if (overlaps || r.x < 0 || r.y < 0 || r.right > innerWidth || r.bottom > innerHeight ||
        !box.contains(document.elementFromPoint(r.x+r.width/2, r.y+r.height/2))) continue;

    // Scrolling and Select All must not reveal anything behind the opening.
    const sheet = new CSSStyleSheet();
    sheet.acctsCheck = true;
    sheet.replaceSync('body, body * {visibility:hidden!important; -webkit-user-select:none!important; user-select:none!important}' +
      'body [' + mask + '], body [' + mask + '] * {visibility:visible!important}');
    box.setAttribute(mask, '');
    document.adoptedStyleSheets = [...document.adoptedStyleSheets, sheet];
    if (!box.contains(document.activeElement)) document.activeElement?.blur();
    window.getSelection()?.removeAllRanges();
    if (getComputedStyle(box).visibility === 'visible' && inputs.every(e => getComputedStyle(e).visibility === 'hidden')) {
      page.hole = {x:Math.ceil(r.x), y:Math.ceil(r.y), w:Math.floor(r.right)-Math.ceil(r.x), h:Math.floor(r.bottom)-Math.ceil(r.y)};
    }
    break;
  }
  return JSON.stringify(page);
}
