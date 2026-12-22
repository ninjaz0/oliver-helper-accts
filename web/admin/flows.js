// Pure rules shared by the pool and exclusive onboarding dialogs.
import { countdownText } from '../freshness.js';

// The server decides whether a cancellation won the race against completion.
export function cancelOutcome(res) {
  if (res?.cancelled) return { cancelled: true, message: '服务端已确认取消授权。' };
  const message = {
    completing: '授权已进入保存阶段，无法取消。请等待结果或刷新列表核对。',
    completed: '授权已经完成，未能取消。请刷新列表核对。',
    failed: '授权流程此前已结束，无需取消。',
  }[res?.phase] || '服务端未确认取消，请刷新列表核对。';
  return { cancelled: false, ended: res?.phase === 'failed', message };
}

export function deviceFlowText(result) {
  if (result.phase === 'completing') return '已收到授权，正在保存，此时无法取消…';
  return '等待授权…';
}

// Keep one element's countdown current. Returns a function that stops it.
export function startCountdown(el, deadline, clock, onExpire) {
  const at = Date.parse(deadline);
  if (!Number.isFinite(at)) {
    el.textContent = '到期时间未知';
    return () => {};
  }
  let timer;
  function tick() {
    const left = at - clock.now();
    el.textContent = countdownText(deadline, clock);
    if (left <= 0) onExpire?.();
    else timer = setTimeout(tick, Math.min(1000, left));
  }
  tick();
  return () => clearTimeout(timer);
}

// A lost, truncated or failed reply does not say whether the write happened.
export function isUncertain(err) {
  return err.status === 0 || err.status === 408 || err.status >= 500 || (err.status >= 200 && err.status < 300);
}

// Only a malformed callback leaves the link usable. Every later step has
// already claimed it on the server, so resubmitting can never succeed.
export function pkceFailure(err) {
  if (err.code === 'pkce_callback_invalid') return { retry: true, message: err.message };
  if (isUncertain(err) && !err.code) {
    return { retry: false, uncertain: true, message: '提交结果待核对，请先刷新账号列表，确认未接入后再重新生成链接。' };
  }
  const reason = {
    pkce_state_mismatch: '回调地址来自另一次授权，当前链接已作废。',
    pkce_flow_ended: '当前链接已使用或已过期。',
    pkce_exchange_failed: `上游未接受本次授权，当前链接已作废。${err.message}`,
  }[err.code] || `${err.message}。当前链接已作废。`;
  return { retry: false, message: `${reason} 请重新生成授权链接。` };
}

// randomUUID needs a secure context, and pool import also works over plain HTTP.
export function newBatchId() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');
}

// One list for the direct response, a rejected batch and a stored receipt.
// Direct responses number items from 1, receipts from 0.
export function importOutcome(source) {
  const items = Array.isArray(source?.items)
    ? source.items.map(it => ({ index: it.index + 1, status: it.status, accountId: it.accountId, detail: it.detail }))
    : [
      ...(source?.imported || []).map(it => ({ index: it.index, status: 'committed', accountId: it.accountId, detail: it.email })),
      ...(source?.failed || []).map(it => ({ index: it.index, status: 'failed', detail: it.error })),
    ];
  if (!items.length) return null;
  items.sort((a, b) => a.index - b.index);
  const count = status => items.filter(it => it.status === status).length;
  // The server marks entries unknown when the connection ended before their turn.
  const totals = { committed: count('committed'), failed: count('failed'), skipped: count('unknown'), interrupted: count('interrupted') };
  totals.pending = items.length - totals.committed - totals.failed - totals.skipped - totals.interrupted;
  return { items, ...totals, settled: totals.pending === 0 };
}

export function importSummary(outcome) {
  const parts = [`成功 ${outcome.committed} 条`, `失败 ${outcome.failed} 条`];
  if (outcome.pending) parts.push(`处理中 ${outcome.pending} 条`);
  if (outcome.interrupted) parts.push(`待核对 ${outcome.interrupted} 条`);
  if (outcome.skipped) parts.push(`未处理 ${outcome.skipped} 条`);
  return parts.join('，');
}

// Drop everything except the given 1-based entries, so that a retry never
// submits an account that was already imported. The server matches the key
// without regard to case. Throw when the entries it saw cannot be identified.
export function keepEntries(payload, indexes, total) {
  const data = JSON.parse(payload);
  const keys = Array.isArray(data) ? [] : Object.keys(data).filter(key => /^accounts$/iu.test(key));
  if (keys.length > 1) throw new Error('ambiguous account list');
  const list = Array.isArray(data) ? data : data[keys[0]] ?? [data];
  if (!Array.isArray(list) || list.length !== total) throw new Error('entries do not match the result');
  const kept = list.filter((_, i) => indexes.includes(i + 1));
  if (Array.isArray(data)) return JSON.stringify(kept, null, 2);
  return Array.isArray(data[keys[0]]) ? JSON.stringify({ ...data, [keys[0]]: kept }, null, 2) : payload;
}

export function usageBatchOutcome(res) {
  const scope = res.scope === 'tenant' ? '当前用户的账号' : '全部号池账号';
  const text = `${scope}：成功 ${res.checked} 个，失败 ${res.failed} 个，跳过 ${res.skipped} 个`;
  if (res.failed > 0) return { tone: 'error', message: `${text}。失败账号仍显示上次读数。` };
  if (!res.checked) return { tone: '', message: `${text}。没有产生新的读数。` };
  return { tone: 'success', message: text };
}

// Mirror the server's canonical Base32 rule: 10 to 128 bytes, valid length
// and zero trailing bits, with padding either absent or complete.
export function validTOTPSeed(raw) {
  const seed = raw.trim().replaceAll(' ', '').toUpperCase();
  const match = seed.match(/^([A-Z2-7]+)(=*)$/);
  if (!match) return false;
  const [, body, padding] = match;
  const bits = body.length * 5;
  const bytes = Math.floor(bits / 8);
  if (bytes < 10 || bytes > 128 || ![0, 2, 4, 5, 7].includes(body.length % 8)) return false;
  if (padding && (padding.length > 6 || seed.length % 8)) return false;
  const last = 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(body.at(-1));
  return (last & ((1 << (bits % 8)) - 1)) === 0;
}
