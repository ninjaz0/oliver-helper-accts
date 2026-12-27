import { api } from '../api.js';
import { parseYuan } from '../shop.js';
import { esc } from '../format.js';

export const amountValue = (n) => (n == null ? '' : (n / 100).toFixed(2));
export const moneyField = (
  label,
  name,
  n,
  optional = false,
) => `<label class="field"><span class="field__label">${label}</span>
  <input class="input num" inputmode="decimal" name="${name}" value="${amountValue(n)}" autocomplete="off" ${optional ? 'placeholder="选填"' : 'required'}></label>`;
export const saleField = (amount) => moneyField('售价（元）', 'sale', amount, true);
export const costField = (amount) => moneyField('成本（元）', 'cost', amount, true);
export const amountOf = (input) => (input?.value?.trim() ? parseYuan(input.value) : null);
export const invalidMoney = '金额请填非负数，最多 7 位整数、2 位小数';

// The primary action has already succeeded. Never offer to redo it when
// only the separate financial write failed.
export async function recordAmount(kind, account, amount, toast) {
  if (amount == null || !account) return;
  try {
    await api.saveFinance([{ kind, account, amount, version: 0 }]);
  } catch {
    toast(`账号已保存，请在「账号收支」核对${kind === 'sale' ? '售价' : '成本'}。`, 'error');
  }
}

export function batchFields(rows, amount) {
  return `<div class="fin-fill"><div class="fin-uniform">${moneyField('统一成本（元 / 个）', 'uniform', amount, true)}
    <button type="button" class="btn" data-uniform>应用到全部</button></div>
    <div class="fin-labels"><span>账号</span><span>成本（元）</span></div>
    ${rows
      .map(
        ({
          id,
          label,
          cost,
        }) => `<label class="fin-pair"><span>${esc(label || id)}</span><input class="input num" inputmode="decimal"
      data-cost="${esc(id)}" autocomplete="off" value="${amountValue(cost?.amount ?? amount)}" placeholder="选填"></label>`,
      )
      .join('')}</div>`;
}
export function bindBatch(form) {
  form.querySelector('[data-uniform]').onclick = () => {
    const value = form.querySelector('[name="uniform"]').value;
    if (value.trim()) for (const el of form.querySelectorAll('[data-cost]')) if (!el.disabled) el.value = value;
  };
}
export function batchValues(form, rows) {
  const before = new Map(rows.map((r) => [r.id, r.cost]));
  const items = [];
  for (const input of form.querySelectorAll('[data-cost]')) {
    if (input.disabled) continue;
    const account = input.dataset.cost,
      old = before.get(account),
      amount = amountOf(input);
    if (Number.isNaN(amount)) {
      input.focus();
      throw new Error(invalidMoney);
    }
    if ((old?.amount ?? null) !== amount)
      items.push({ kind: 'cost', account, amount, version: old?.version || 0 });
  }
  return items;
}
