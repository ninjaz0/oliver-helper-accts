import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFile } from 'node:fs/promises';
import { carry, enter, flip, morph, still } from '../motion.js';

const read = file => readFile(new URL(file, import.meta.url), 'utf8');

// docs/motion.md: durations and curves come from tokens.css. What goes on for as
// long as something is awaited has a rhythm of its own.
test('no page invents a duration or a curve', async () => {
  for (const file of ['../theme.css', '../styles.css', '../portal.css', '../pay.css', '../admin/index.html', '../admin/admin.css', '../../clients/desktop/frontend/app.css']) {
    const css = (await read(file)).replace(/\/\*[^]*?\*\//g, '');
    for (const [rule] of css.matchAll(/\b(?:transition|animation)(?:-duration|-timing-function)?\s*:[^;}]+/g)) {
      if (/\binfinite\b|\bnone\b/.test(rule)) continue;
      const own = rule.replace(/300ms backwards/, '').replace('stroke-dashoffset 250ms linear', '');
      assert.doesNotMatch(own, /\d+m?s\b|cubic-bezier|(?<!-)\bease\b/, `${file}: ${rule}`);
    }
  }
});

test('lists that are drawn again name their rows, so that a redraw keeps them', async () => {
  for (const [file, rows] of [['../portal.js', 2], ['../admin/app.js', 9], ['../admin/shop.js', 7]]) {
    assert.ok(((await read(file)).match(/<tr [^>]*data-key=/g) || []).length >= rows, file);
  }
  for (const [file, rows] of [['../home.js', 6], ['../shop.js', 4]]) {
    assert.ok(((await read(file)).match(/<(?:article|div|section|button)\b[^>]*data-key=/g) || []).length >= rows, file);
  }
});

test('without a browser every change is made at once', () => {
  assert.ok(still());
  const root = { innerHTML: '' };
  morph(root, '<b>1</b>');
  assert.equal(root.innerHTML, '<b>1</b>');
  assert.equal(enter(root), null);
  let ran = 0;
  flip(root, () => ran++);
  carry(root, () => ran++);
  assert.equal(ran, 2);
});
