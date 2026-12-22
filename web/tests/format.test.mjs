import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fmtMicroUSD, fmtRatio, renderUsageDeviceChip, renderUsageTrendChart, usageTotals } from '../format.js';

test('portal shows device status before and after the first sync', () => {
  const device = { collectionState: 'active', deviceName: '<work>', coveredSeconds24h: 3600 };
  assert.match(renderUsageDeviceChip(device), /尚未同步/);
  const html = renderUsageDeviceChip({ ...device, lastSyncAt: new Date().toISOString() });
  assert.match(html, /同步于 .+ · 近 24h 覆盖 1 小时/);
  assert.match(html, /采集中/);
  assert.match(html, /&lt;work&gt;/);
});

test('exact input has three terms, reasoning is part of output', () => {
  const totals = usageTotals({ nonCachedInput: 499970, cachedInput: 249990, cacheWrite: 249990, output: 10, reasoningOutput: 5 });
  assert.equal(totals.input, 999950);
  assert.equal(totals.observedTotal, 999960);
  assert.equal(usageTotals({ input: 999950, cacheWriteInput: 249990, cachedInput: 249990 }).nonCachedInput, 499970);
});

test('micro-dollar amounts and near-edge shares stay distinct from exact equality', () => {
  assert.equal(fmtMicroUSD(1004900), 'US$1.0049');
  assert.equal(fmtMicroUSD(1004910), 'US$1.00491');
  assert.equal(fmtMicroUSD(1), 'US$0.000001');
  assert.equal(fmtMicroUSD(1000000), 'US$1.00');
  assert.equal(fmtRatio(0, 0), '—');
  assert.equal(fmtRatio(0, 1), '0%');
  assert.equal(fmtRatio(3, 10000), '0.03%');
  assert.equal(fmtRatio(9996, 10000), '99.96%');
  assert.equal(fmtRatio(100, 100), '100%');
  assert.equal(fmtRatio(100, 1007060), '0.01%');
  assert.equal(fmtRatio(1, 1000000), '<0.01%');
  assert.equal(fmtRatio(999999, 1000000), '>99.99%');
});

test('trend includes a native keyboard/touch details table with zero gaps and neutral tiny markers', () => {
  const buckets = Array.from({ length: 90 }, (_, i) => new Date(Date.UTC(2026, 0, i + 1)).toISOString().slice(0, 10));
  const html = renderUsageTrendChart([
    { bucket: buckets[0], formal: { output: 1000000000 } },
    { bucket: buckets[89], formal: { input: 22, cachedInput: 4, cacheWriteInput: 6, output: 10, reasoningOutput: 3 },
      estimated: { observedTotal: 500 } },
  ], { buckets, showEstimated: true });
  assert.equal(html.match(/class="uc-col"/g).length, 90);
  assert.equal(html.match(/scope="row"/g).length, 90);
  assert.ok(html.match(/text-anchor="middle"/g).length <= 4);
  assert.match(html, /class="uc-tiny"/);
  assert.doesNotMatch(html, /class="uc-seg uc-seg--(input|write|cached)"/);
  assert.match(html, /<details.*<summary>逐日明细.*tabindex="0".*<table>/s);
  assert.match(html, /<td>32<\/td><td>0<\/td><td>22<\/td><td>12<\/td><td>4<\/td><td>6<\/td><td>10<\/td><td>3<\/td><td>500<\/td>/);
});

test('hourly details use Beijing dates and escape malformed buckets', () => {
  const html = renderUsageTrendChart([
    { bucket: '2026-12-20T16:00:00Z', formal: { input: 2 } }, { bucket: '<img src=x>' },
  ], { granularity: 'hour' });
  assert.match(html, /逐小时明细.*2026-12-21 00:00.*&lt;img/s);
  assert.doesNotMatch(html, /<img/);
});
