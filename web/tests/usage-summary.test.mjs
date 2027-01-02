import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { esc, fmtExactInt, fmtTokens, usageTotals } from '../format.js';

const source = readFileSync(new URL('../admin/app.js', import.meta.url), 'utf8');
const body = source.slice(source.indexOf('function renderUsageSummary('), source.indexOf('async function loadUsageBreakdown('));

test('admin summary shows the automatic review count separately when present', () => {
  const slot = {};
  const render = new Function('$', 'state', 'morph', 'esc', 'fmtExactInt', 'fmtTokens', 'usageTotals',
    `${body}; return renderUsageSummary;`)(
    id => id === '#usage-kpis' ? slot : {}, { usage: {} }, (el, html) => { el.html = html; },
    esc, fmtExactInt, fmtTokens, usageTotals);
  const formal = { eventCount: 7, observedTotal: 123 };
  for (const eventCount of [1234, 0, undefined]) {
    const autoReview = eventCount == null ? undefined : { eventCount, observedTotal: 500 };
    render({ status: 'fulfilled', value: { formal, autoReview } });
    assert.match(slot.html, />7 次请求</);
    assert.match(slot.html, />123</);
    if (eventCount) assert.match(slot.html, />自动审查 1,234 次</);
    else assert.doesNotMatch(slot.html, /自动审查/);
  }
});
