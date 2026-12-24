import { test } from 'node:test';
import assert from 'node:assert/strict';
import { describeDeviceStatus, formatDeviceLabel, renderDeviceCapacity } from '../devices.js';

const device = { id: 'dev_ab12xyz', name: 'MacBook Pro', hostname: 'studio-mac' };

test('duplicate devices extend colliding IDs, dangerous actions always identify their target', () => {
  assert.equal(formatDeviceLabel(device, [device]), device.name);
  assert.equal(formatDeviceLabel(device, [], { dangerous: true }), 'MacBook Pro · studio-mac (dev_ab12)');
  const other = { ...device, id: 'dev_ab12y' };
  assert.match(formatDeviceLabel(device, [device, other]), /dev_ab12x\)/);
  assert.match(formatDeviceLabel(other, [device, other]), /dev_ab12y\)/);
});

test('recent contact, hosting, local cleanup, exclusive ACK and revocation remain distinct', () => {
  const status = d => describeDeviceStatus(d).label;
  assert.match(status({ online: true, localState: 'cleanup' }), /在线 · 未托管.*待清理/);
  assert.match(status({ exclusiveDeliveryState: 'selected' }), /离线.*已选定，待同步/);
  assert.match(status({ hosting: true, exclusiveDeliveryState: 'pending_sync' }), /在线 · 托管中.*待客户端确认/);
  assert.match(status({ hosting: true, exclusiveDeliveryState: 'confirmed' }), /托管已确认/);
  assert.match(status({ exclusiveDeliveryState: 'confirmed' }), /上次托管已确认/);
  assert.equal(status({ status: 'revoked', hosting: true, exclusiveDeliveryState: 'confirmed' }), '已吊销');
});

test('device progress uses real units and avoids invalid zero limits', () => {
  assert.match(renderDeviceCapacity(3, 2), /aria-valuetext="已登记 3 台，上限 2 台，已超限"/);
  assert.doesNotMatch(renderDeviceCapacity(0, 0), /progress/);
});
