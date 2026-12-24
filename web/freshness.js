// Accept RFC3339 (snapshot) and epoch seconds (budgets). A clock can also
// be an explicit epoch-ms value for an entire synchronous render pass.
function millis(value) {
  if (typeof value === 'number') return value > 0 && value < 1e12 ? value * 1000 : value;
  return Date.parse(value);
}
const time = clock => typeof clock === 'number' ? clock : clock.now();

export function windowFreshness(resetAt, clock = Date) {
  const deadline = millis(resetAt);
  if (!resetAt || !Number.isFinite(deadline)) {
    return { state: 'unknown', stale: false, label: '重置时间未知' };
  }
  const remaining = deadline - time(clock);
  if (remaining <= 0) return { state: 'expired', stale: true, label: '已过重置时间，待复核' };
  if (clock.inBand?.(deadline)) return { state: 'uncertain', stale: true, label: '重置时间待核对' };
  return { state: 'current', stale: false, label: '本期读数' };
}

// rateLimitResetAt is on AccountSnapshot, alongside (not inside) quota.
export function quotaFreshness(quota, clock = Date, rateLimitResetAt = quota?.rateLimitResetAt) {
  const primary = windowFreshness(quota?.primaryResetAt, clock);
  const secondary = windowFreshness(quota?.secondaryResetAt, clock);
  // The aggregate flag has no window identity. Never promote a previous
  // period's limit to a current one, even if the other window is fresh.
  const limitStale = !!quota?.limitReached && (primary.stale || secondary.stale ||
    windowFreshness(rateLimitResetAt, clock).stale);
  return { primary, secondary, limitStale, limitReached: !!quota?.limitReached && !limitStale };
}

export function accountFreshness(account, clock = Date) {
  const quota = quotaFreshness(account.quota, clock, account.rateLimitResetAt);
  const stale = account.healthStatus === 'rate_limited' && (quota.limitStale ||
    windowFreshness(account.rateLimitResetAt, clock).stale || quota.primary.stale || quota.secondary.stale);
  return { quota, healthStatus: stale ? 'pending' : account.healthStatus,
    label: stale ? '限流状态待复核' : account.healthReason, sampledAt: account.quotaUpdatedAt };
}

export function countdownText(until, clock = Date) {
  if (!until) return '永久';
  const deadline = millis(until);
  if (!Number.isFinite(deadline)) return '—';
  if (clock.inBand?.(deadline)) return '到期时间待核对';
  const seconds = Math.ceil((deadline - time(clock)) / 1000);
  if (seconds <= 0) return '已到期，待复核';
  if (seconds < 60) return `剩 ${seconds} 秒`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `剩 ${minutes} 分钟`;
  const hours = Math.floor(minutes / 60);
  return hours < 48 ? `剩 ${hours} 小时 ${minutes % 60} 分` : `剩 ${Math.floor(hours / 24)} 天 ${hours % 24} 小时`;
}

const fmtClock = at => new Date(at).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });

export function snapshotFreshness(status, now = Date.now(), staleMs = 24000) {
  const { lastSyncedAt, consecutiveFailures = 0, offline = false } = status;
  const age = lastSyncedAt == null ? Infinity : now - lastSyncedAt;
  const stale = !!status.stale || offline || consecutiveFailures > 0 || age >= staleMs || age < 0;
  const badge = lastSyncedAt == null ? '尚未同步' : stale ? '快照已过期' : '已同步';
  // The page tries again by itself. One failed read is not worth a word, and
  // neither is age: a page that was out of sight is old, not cut off.
  const told = consecutiveFailures > 1 || !!status.slow;
  const banner = !told ? '' : `${offline ? '网络已断开' : '暂时连不上服务器'}，正在自动重试。${lastSyncedAt == null ? '' : `下面是 ${fmtClock(lastSyncedAt)} 的内容。`}`;
  return { badge, banner, stale, offline, lastSyncedAt };
}

export function probeFreshness({ level, cached, checkedAt }) {
  const label = { l1_refresh: 'L1 刷新', l2_usage: 'L2 查额', l3_responses: 'L3 深测' }[level] || '层级未知';
  return `${label} · ${cached ? '缓存结果' : '检测结果'} · ${checkedAt || '检测时间未知'}`;
}
