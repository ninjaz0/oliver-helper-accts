import assert from 'node:assert/strict';
import { test } from 'node:test';
import { renderUsageDeviceChip } from '../format.js';

test('portal shows device status before and after the first sync', () => {
  const device = { collectionState: 'active', deviceName: '<work>', coveredSeconds24h: 3600 };
  assert.match(renderUsageDeviceChip(device), /尚未同步/);
  const html = renderUsageDeviceChip({ ...device, lastSyncAt: new Date().toISOString() });
  assert.match(html, /同步于 .+ · 近 24h 覆盖 1 小时/);
  assert.match(html, /采集中/);
  assert.match(html, /&lt;work&gt;/);
});
