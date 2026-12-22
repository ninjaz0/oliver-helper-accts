import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createCliEnrollHelper, describeDeviceStatus, formatDeviceLabel, renderDeviceCapacity } from '../devices.js';

const device = { id: 'dev_ab12xyz', name: 'MacBook Pro', hostname: 'studio-mac' };
const agentCommand = "./accts-agent -server 'https://agent.example.org:443' -name '我的工作站' enroll";
const start = Date.parse('2026-12-20T15:59:59Z');
const receipt = { code: 'demo-code', agentCommand, expiresAt: new Date(start + 1500).toISOString() };
const clock = { now: () => start };

test('duplicate devices extend colliding IDs, dangerous actions always identify their target', () => {
  assert.equal(formatDeviceLabel(device, [device]), device.name);
  assert.equal(formatDeviceLabel(device, [], { dangerous: true }), 'MacBook Pro · studio-mac (dev_ab12)');
  const other = { ...device, id: 'dev_ab12y' };
  assert.match(formatDeviceLabel(device, [device, other]), /dev_ab12x\)/);
  assert.match(formatDeviceLabel(other, [device, other]), /dev_ab12y\)/);
});

test('recent contact, hosting, local cleanup, exclusive ACK and revocation remain distinct', () => {
  const status = d => describeDeviceStatus(d).label;
  assert.match(status({ online: true, localState: 'cleanup' }), /45 秒.*未托管.*待清理/);
  assert.match(status({ exclusiveDeliveryState: 'selected' }), /离线.*已选定，待同步/);
  assert.match(status({ hosting: true, exclusiveDeliveryState: 'pending_sync' }), /托管已连接.*待客户端确认/);
  assert.match(status({ hosting: true, exclusiveDeliveryState: 'confirmed' }), /托管已确认/);
  assert.match(status({ exclusiveDeliveryState: 'confirmed' }), /上次托管已确认/);
  assert.equal(status({ status: 'revoked', hosting: true, exclusiveDeliveryState: 'confirmed' }), '已吊销');
});

test('device progress uses real units and avoids invalid zero limits', () => {
  assert.match(renderDeviceCapacity(3, 2), /aria-valuetext="已登记 3 台，上限 2 台，已超限"/);
  assert.doesNotMatch(renderDeviceCapacity(0, 0), /progress/);
});

test('expansion is passive, admin requires a choice, switching, close and logout invalidate slow responses', async () => {
  for (const action of ['setTenant', 'close', 'reset']) {
    const gate = Promise.withResolvers();
    const calls = [];
    const helper = createCliEnrollHelper({ admin: true, tenants: [{ id: 'a' }, { id: 'b' }], clock,
      request: (...args) => { calls.push(args); return gate.promise; } });
    assert.doesNotMatch(helper.render(), /生成注册码/);
    helper.toggle();
    await helper.generate();
    assert.equal(calls.length, 0);
    helper.setTenant('a');
    const pending = helper.generate();
    await helper.generate();
    assert.equal(calls.length, 1);
    assert.deepEqual(calls[0][0], { tenantId: 'a' });
    helper[action]('b');
    assert.ok(calls[0][1].signal.aborted);
    gate.resolve(receipt);
    await pending;
    helper.toggle(true);
    assert.doesNotMatch(helper.render(), /demo-code/);
  }
});

test('server-time countdown expires in memory, code and command copy separately', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  let now = start;
  const copied = [];
  const helper = createCliEnrollHelper({ clock: { now: () => now }, request: async () => receipt,
    copy: async value => !!copied.push(value) });
  helper.toggle();
  await helper.generate();
  assert.match(helper.render(), /data-seconds>2</);
  await helper.copyPart('code');
  await helper.copyPart('command');
  assert.deepEqual(copied, ['demo-code', agentCommand]);
  now += 1500;
  t.mock.timers.tick(1500);
  assert.doesNotMatch(helper.render(), /demo-code|agent.example/);
  assert.equal(await helper.copyPart('code'), false);
});

test('absent and local command destinations disable command copy and escape the server reason', async () => {
  for (const endpoint of ['', 'localhost', '127.0.0.1', '[::1]', '127.1', 'dev.localhost']) {
    const helper = createCliEnrollHelper({ clock, request: async () => ({ ...receipt,
      agentCommand: endpoint && agentCommand.replace('agent.example.org', endpoint), agentCommandReason: '<入口不可用>' }) });
    helper.toggle();
    await helper.generate();
    assert.match(helper.render(), /&lt;入口不可用&gt;/);
    assert.match(helper.render(), /data-copy="command" disabled/);
    assert.equal(await helper.copyPart('command'), false);
    helper.close();
  }
});
