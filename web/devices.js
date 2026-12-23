import { esc } from './format.js';

const nameOf = d => d.name || d.deviceName || '设备';
const idOf = d => d.id || d.deviceId || d.key || '';

export function formatDeviceLabel(dev, allDevices = [], { dangerous = false } = {}) {
  const id = idOf(dev);
  const name = nameOf(dev);
  if (!dangerous && !allDevices.some(d => idOf(d) !== id && nameOf(d) === name)) return name;
  let length = 8;
  while (length < id.length && allDevices.some(d =>
    idOf(d) !== id && idOf(d).startsWith(id.slice(0, length)))) length++;
  const host = dev.hostname && dev.hostname !== name ? ` · ${dev.hostname}` : '';
  return `${name}${host} (${id.slice(0, length) || 'ID 未知'})`;
}

export function describeDeviceStatus(dev) {
  const revoked = dev.status === 'revoked' || dev.exclusiveDeliveryState === 'revoked';
  const connection = revoked ? '已吊销' : dev.hosting ? '托管已连接' :
    dev.online ? '最近 45 秒有联系，未托管' : '离线';
  const local = ({
    stopped_cleanup: '云端已停用，本机待清理', cleanup: '本机待清理',
    switching: '等待切换', conflict: '本机登录待核对', unconfirmed: '本机状态未确认',
    installed: dev.hosting ? '' : '托管连接中断',
  })[dev.localState] || '';
  const delivery = revoked ? '已吊销' : ({
    selected: '已选定，待同步', pending_sync: '已下发，待客户端确认',
    confirmed: dev.hosting ? '托管已确认' : '上次托管已确认，当前状态待核对',
  })[dev.exclusiveDeliveryState] || '';
  const label = revoked ? connection : [connection, local, delivery].filter(Boolean).join(' · ');
  return { label, connection, local, delivery, revoked, hosting: !revoked && !!dev.hosting };
}

export function renderDeviceCapacity(count, limit) {
  const text = `已登记 ${count} 台，上限 ${limit} 台${count > limit ? '，已超限' : ''}`;
  const meter = limit > 0 ? `<progress class="meter" aria-label="设备额度" aria-valuetext="${esc(text)}"
    max="${esc(limit)}" value="${Math.min(count, limit)}"></progress>` : '';
  return `<div class="quota-card__top"><span class="quota-card__label">设备${count > limit ? ' <span class="badge badge--warn">已超限</span>' : ''}</span>
    <span class="quota-card__num">${count}<span class="quota-card__of"> / ${esc(limit)}</span></span></div>${meter}`;
}
