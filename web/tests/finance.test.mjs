import test from 'node:test';
import assert from 'node:assert/strict';
import { amountOf, amountValue, batchValues } from '../admin/finance-input.js';
import { dayAt, period, series } from '../admin/finance-view.js';

test('财务按北京时间分日，月底和闰日截齐上期', () => {
  assert.equal(dayAt(Date.parse('2026-01-31T16:00:00Z')), '2026-02-01');
  assert.deepEqual(period('本月', '2024-03-31'), {
    from: '2024-03-01',
    to: '2024-03-31',
    prev: '2024-02-01',
    prevTo: '2024-02-29',
  });
  assert.equal(period('今年', '2024-02-29').prevTo, '2023-02-28');
  assert.deepEqual(period('近 30 天', '2026-01-01'), { from: '2025-12-03', to: '2026-01-01' });
  assert.deepEqual(
    series(
      {
        from: '2026-01-30',
        to: '2026-02-01',
        days: {
          '2026-01-30': { profit: 70 },
          '2026-01-31': { profit: -10 },
        },
      },
      'profit',
      true,
    ),
    [
      ['2026-01', 60],
      ['2026-02', 0],
    ],
  );
});

test('成本留空、免费、金额无效分开处理，重试跳过已保存行', () => {
  assert.equal(amountValue(null), '');
  assert.equal(amountValue(0), '0.00');
  assert.equal(amountOf({ value: '  ' }), null);
  assert.equal(amountOf({ value: '0' }), 0);
  for (const value of ['1.555', '-1', 'abc']) assert.ok(Number.isNaN(amountOf({ value })));
  const fields = ['0', '', '12.35', '99'].map((value, i) => ({
    value,
    dataset: { cost: String(i) },
    disabled: i === 3,
  }));
  const records = batchValues({ querySelectorAll: () => fields }, [{ id: '1', cost: { amount: 60, version: 2 } }]);
  assert.deepEqual(
    records.map((r) => [r.account, r.amount, r.version]),
    [
      ['0', 0, 0],
      ['1', null, 2],
      ['2', 1235, 0],
    ],
  );
});
