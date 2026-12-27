// The only values that may select an image are keys in this catalogue.
import { esc, fmtPlan } from './format.js';

export const covers = [
  ['moon', '通用', '送给你', 'Just for you'],
  ['birthday', '生日', '生日快乐', 'Happy Birthday'],
  ['newyear', '新年', '新年快乐', 'Happy New Year'],
  ['thanks', '感谢', '谢谢有你', 'Thank you'],
  ['climb', '加油', '一路向前', 'You got this'],
  ['simple', '极简', '万事胜意', 'Best wishes'],
];
export const coverOf = id => covers.find(c => c[0] === id) || covers[0];
export const art = id => '/card-' + coverOf(id)[0] + '.jpg';
export const thumbnail = id => '/card-' + coverOf(id)[0] + '-small.jpg';
export const greeting = '送你一份小小的惊喜。';
export const segments = s => typeof Intl.Segmenter === 'function'
  ? Array.from(new Intl.Segmenter('zh').segment(s), p => p.segment) : Array.from(s);

// Keep in sync with internal/store/gift_cards.go.
const link = /(:\/\/|www[.。．]|(?:mailto|https?|tel|javascript|data):|[\p{L}0-9-]+[.。．](?:(?:com|cn|net|org|edu|gov|io|me|co|app|dev|xyz|top|info|cc|vip|tv|ai|uk|hk|tw|jp)(?:[^a-z0-9-]|$)|中国|公司|网络)|(?:[0-9]{1,3}\.){3}[0-9]{1,3})/iu;
const hasCode = s => /(?:[a-hjkmnp-z2-9]{4}-){3}[a-hjkmnp-z2-9]{4}/i.test(s) ||
  (s.match(/\b[a-hjkmnp-z2-9]{16}\b/gi) || []).some(code => /[a-z]/i.test(code) && /\d/.test(code));
function validText(s, multiline) {
  if (!s) return true;
  const text = s.replace(/🏴[\u{e0061}-\u{e007a}]{2,6}\u{e007f}/gu, '🏴');
  if (text.split('\n').length > 3 || (!multiline && text.includes('\n')) ||
    /[\p{Cc}\p{Cf}\u2028\u2029]/u.test(text.replace(/[\n\u200d]/g, ''))) return false;
  if (!/[^\s\p{M}\u0e33\u0eb3\u200d\u115f\u1160\u2800\u3164\uffa0]/u.test(text)) return false;
  return !/[\p{M}\u0e33\u0eb3]{5}/u.test(text) &&
    segments(text).every(ch => (ch.match(/[\p{M}\u0e33\u0eb3]/gu) || []).length <= 4);
}
const fields = [['to', '送给', 12], ['from', '落款', 12], ['text', '想说的话', 60]];
export function cardIssue(card) {
  for (const [key, label, max] of fields) {
    const s = (card[key] || '').trim();
    if (segments(s).length > max || new TextEncoder().encode(s).length > max * 32) return label + '最多 ' + max + ' 字';
    if (link.test(s) || hasCode(s)) return '贺卡里不能放链接或礼品码';
    if (!validText(s, key === 'text')) return '请检查空白和叠加符号，祝福最多换行两次';
  }
  return '';
}

export function cardInside(c, product) {
  return `<article class="letter" data-sensitive>
    <header><strong>${c.to ? esc(c.to) + '，' : '致你'}</strong><span class="letter-stamp"><img src="${thumbnail(c.cover)}" alt=""></span>
      <svg aria-hidden="true" viewBox="0 0 116 56" fill="none" stroke="currentColor" stroke-width="1.25"><circle cx="86" cy="28" r="26"/><circle cx="86" cy="28" r="21" stroke-dasharray="2 3"/><path d="M2 17q9 -6 18 0t18 0t18 0M2 26q9 -6 18 0t18 0t18 0M2 35q9 -6 18 0t18 0t18 0M86 36C62 20 82 15 86 24C91 15 109 21 86 36Z"/></svg>
    </header><p>${esc(c.text || greeting)}</p>${c.from ? `<div>— ${esc(c.from)}</div>` : ''}
    <footer><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-linejoin="round" stroke-width="1.8" aria-hidden="true"><path d="M4 12v9h16v-9M2.5 7.5h19v4h-19zM12 8v13M12 7.5C2 8 4 1 8 2.5C10 3 11 5 12 7.5C22 8 20 1 16 2.5C14 3 13 5 12 7.5Z"/></svg>${esc(fmtPlan(product.plan))} · ${esc(product.days)} 天</footer></article>`;
}

export function writeCard(open, product, initial, save, cancel, remember) {
  const card = { ...initial, cover: coverOf(initial?.cover)[0] };
  const picks = covers.map(([id, label]) => `<button type="button" data-cover="${id}" aria-pressed="${id === card.cover}"><img src="${thumbnail(id)}" alt="">${label}</button>`).join('');
  const controls = fields.map(([key, label, max]) => {
    const tag = key === 'text' ? 'textarea' : 'input';
    return `<label class="field"><span class="field__label">${label}<small id="count-${key}"></small></span>
      <${tag} data-sensitive class="${tag}" name="${key}" maxlength="${max * 32}" placeholder="${key === 'text' ? greeting : '选填'}">${tag === 'textarea' ? '</textarea>' : ''}</label>`;
  }).join('');
  open('写贺卡', `<form id="write-card" autocomplete="off"><div class="form-stack"><div class="field"><span class="field__label">封面</span><div class="covers">${picks}</div></div>
    <div class="card-fields">${controls}</div><div class="form-error" hidden role="alert"></div></div><div class="letter-preview"></div></form>`,
  `<button type="button" class="link-btn" id="preview-card">预览</button><button type="button" class="btn" id="cancel-card" ${cancel ? '' : 'data-modal-cancel'}>取消</button>
    <button type="submit" class="btn btn--primary" form="write-card">${cancel ? '写好了' : '保存'}</button>`);
  const form = document.querySelector('#write-card');
  if (!form) return;
  const error = form.querySelector('.form-error'), preview = document.querySelector('#preview-card');
  const render = (changed = false) => {
    for (const [key, , max] of fields) {
      const value = form.elements.namedItem(key).value.trim();
      if (value) card[key] = value; else delete card[key];
      form.querySelector('#count-' + key).textContent = segments(value).length + '/' + max;
    }
    error.textContent = cardIssue(card);
    error.hidden = !error.textContent;
    document.querySelector('[form="write-card"]').disabled = !error.hidden;
    preview.disabled = !error.hidden;
    if (changed) remember?.({ ...card });
    form.querySelector('.letter-preview').innerHTML = error.hidden ? cardInside(card, product) : '';
  };
  for (const [key] of fields) form.elements.namedItem(key).value = card[key] || '';
  for (const pick of form.querySelectorAll('[data-cover]')) pick.onclick = () => {
    form.querySelector('[aria-pressed=true]').setAttribute('aria-pressed', 'false');
    pick.setAttribute('aria-pressed', 'true');
    card.cover = pick.dataset.cover;
    render(true);
  };
  form.oninput = () => render(true);
  preview.onclick = () => {
    const show = form.classList.toggle('previewing');
    preview.textContent = show ? '继续写' : '预览';
    form.parentElement.scrollTop = 0;
  };
  if (cancel) document.querySelector('#cancel-card').onclick = cancel;
  form.onsubmit = e => { e.preventDefault(); render(); if (error.hidden) save({ ...card }); };
  render();
}
