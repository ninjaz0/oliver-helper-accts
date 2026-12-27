// What the log stores, in the words of the console. The stored text itself is
// kept, a row can be opened to see it.
import { esc, healthMeta, shortID } from '../format.js';

const yuan = v => `¥${(Number(v) / 100).toFixed(2)}`, yes = v => v === 'true' ? '是' : '否', percent = v => `${Number(v) / 100}%`;
const fields = {
  Paused: ['暂停商店', yes], RebateBP: ['返利比例', percent], RebateDays: ['返利到账天数', String], TopupMin: ['最低充值', yuan], TopupMax: ['最高充值', yuan],
  AutoReissue: ['自动补发', yes], AutoReissueDaily: ['每天最多补发', String],
};
export const names = snap => new Map([
  ...(snap?.tenants || []).map(t => [t.id, t.name]), ...(snap?.devices || []).map(d => [d.id, d.name]), ...(snap?.pools || []).map(p => [p.id, p.name]),
  ...(snap?.accounts || []).map(a => [a.id, a.email || a.label]), ...(snap?.exclusiveAccounts || []).map(a => [a.id, a.email]),
]);
const kinds = { announcement: '公告', tenant: '用户', device: '电脑', account: '账号', pool: '号池', grant: '授权', exclusive: '独享账号', card: '独享账号', order: '订单', product: '商品', wallet: '余额', invite: '邀请码', topup: '充值单', price_group: '价格组', swap_request: '换号申请', shop: '商店', budget: '个人额度', client_update: '客户端更新', session: '登录', ip_rules: 'IP 规则' };

/** The words for a stored detail. */
export function plainDetail(text, snap) {
  const raw = String(text ?? '').trim();
  if (!raw) return '';
  const struct = /^\{([A-Z]\w*:[^{}]*)\}$/.exec(raw);
  if (struct) {
    const pairs = [...struct[1].matchAll(/(\w+):(\S*)/g)].map(([, k, v]) => fields[k] ? `${fields[k][0]} ${fields[k][1](v)}` : '').filter(Boolean);
    return pairs.length ? pairs.join('，') : raw;
  }
  const known = names(snap);
  return raw
    .replace(/\b(device|card|tenant|account|pool|order|grant)=(\S+)/g, (_, kind, id) => `${kinds[kind] || ''} ${known.get(id) || shortID(id, 10)}`)
    .replace(/\b[a-z]{3}_[0-9a-f]{8,}\b/g, id => known.get(id) || shortID(id, 10))
    .replace(/健康状态 (\w+)(?: \((\w+)\))?/g, (_, status) => `检测结果 ${healthMeta(status).label}`)
    .replace(/\((\d+)分钟\)/g, (_, n) => n % 1440 ? n % 60 ? `，${n} 分钟` : `，${n / 60} 小时` : `，${n / 1440} 天`)
    .replace(/\(darwin\/\w+\)/g, '（macOS）').replace(/\(windows\/\w+\)/g, '（Windows）').replace(/ -> /g, ' 给 ').replace(/ ，/g, '，')
    .replace(/\(跟随号池到期\)/g, '，跟随号池').replace(/\s·\s/g, '，');
}

/** Who or what a log entry is about. */
export function targetName(entry, snap) {
  const name = names(snap).get(entry.targetId), kind = kinds[entry.targetType] || '';
  return name ? name : kind;
}

/** A row that can be opened to see what is stored. */
export function withRaw(text, raw) {
  if (!text && !raw) return '—';
  const same = String(raw).replace(/\s+/g, '') === String(text).replace(/\s+/g, '');
  return same || !raw ? esc(text) : `<details class="raw"><summary>${esc(text)}</summary><code>${esc(raw)}</code></details>`;
}

/** Entries that say the same thing at the same moment about several accounts. */
export function gather(events) {
  const out = [];
  for (const e of events) {
    const last = out.at(-1);
    if (last && last.kind === e.kind && last.detail === e.detail && Math.abs(Date.parse(last.at) - Date.parse(e.at)) < 120000) last.who.push(e.accountLabel || e.accountId);
    else out.push({ ...e, who: [e.accountLabel || e.accountId] });
  }
  return out;
}
export const sourceName = s => ({ health: '定期检测', platform: '系统', admin: '管理员', scheduler: '系统', device: '电脑', tenant: '用户' })[s] || s || '';
