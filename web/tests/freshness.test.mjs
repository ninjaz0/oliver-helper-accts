import assert from 'node:assert/strict';
import { test } from 'node:test';
import { accountFreshness, countdownText, probeFreshness, quotaFreshness, snapshotFreshness, windowFreshness } from '../freshness.js';
import { renderQuotaMini } from '../format.js';

const now = Date.parse('2026-12-20T15:59:59Z');
const quota = { hasPrimaryWindow: true, hasSecondaryWindow: true, primaryUsedPercent: 91, secondaryUsedPercent: 0,
  primaryResetAt: new Date(now).toISOString(), secondaryResetAt: new Date(now + 60000).toISOString(), limitReached: true };

test('independent windows expire exactly at reset, retaining an explicit zero in the other window', () => {
  const states = quotaFreshness(quota, now);
  assert.ok(states.primary.stale && !states.secondary.stale && states.limitStale && !states.limitReached);
  const html = renderQuotaMini(quota, false, now);
  assert.match(html, /待复核.*value="0".*限流状态待复核/s);
  assert.doesNotMatch(html, /91|限流中/);
  assert.equal(windowFreshness(null, now).state, 'unknown');
  assert.equal(windowFreshness(now / 1000, now).state, 'expired');
  assert.equal(quotaFreshness(quota, now - 1).limitReached, true);
});

test('countdown uses calibrated time, never rounds down to zero and marks uncertain deadlines', () => {
  const clock = { now: () => now, inBand: t => t - now <= 1600 };
  assert.match(countdownText(now + 1, now), /1 秒/);
  assert.match(countdownText(now, now), /待复核/);
  assert.match(countdownText(now + 1000, clock), /待核对/);
  assert.equal(windowFreshness(now + 1200, clock).state, 'uncertain');
  assert.equal(countdownText(now + 9000, clock), '剩 9 秒');
});

test('stale, disconnected, uninitialized and recovered snapshots have distinct feedback', () => {
  assert.match(snapshotFreshness({}, now).badge, /尚未同步/);
  assert.match(snapshotFreshness({ lastSyncedAt: now - 24000 }, now).badge, /过期/);
  assert.match(snapshotFreshness({ lastSyncedAt: now, offline: true, consecutiveFailures: 2 }, now).banner, /网络已断开，正在自动重试/);
  assert.match(snapshotFreshness({ lastSyncedAt: now, consecutiveFailures: 2 }, now).banner, /连不上服务器，正在自动重试.*的内容/);
  assert.equal(snapshotFreshness({ lastSyncedAt: now, stale: true, consecutiveFailures: 1 }, now).banner, '', 'one failed read is retried quietly');
  assert.equal(snapshotFreshness({ lastSyncedAt: now, stale: true, offline: true, consecutiveFailures: 1 }, now).banner, '');
  assert.equal(snapshotFreshness({ lastSyncedAt: now }, now).banner, '');
  assert.equal(snapshotFreshness({ lastSyncedAt: now - 300000, stale: true }, now).banner, '', 'age alone is no failure');
  assert.match(snapshotFreshness({ lastSyncedAt: now, slow: true }, now).banner, /暂时连不上服务器/);
  assert.match(probeFreshness({ level: 'l3_responses', cached: true, checkedAt: '12:20' }), /L3.*缓存.*12:20/);
});

test('account-level rate limit reset invalidates old health independently of window readings', () => {
  const account = { healthStatus: 'rate_limited', rateLimitResetAt: new Date(now).toISOString(),
    quota: { ...quota, primaryResetAt: quota.secondaryResetAt } };
  const fresh = accountFreshness(account, now - 1);
  assert.equal(fresh.healthStatus, 'rate_limited');
  const stale = accountFreshness(account, now);
  assert.equal(stale.healthStatus, 'pending');
  assert.ok(stale.quota.limitStale && !stale.quota.primary.stale);
  assert.match(stale.label, /待复核/);
});
