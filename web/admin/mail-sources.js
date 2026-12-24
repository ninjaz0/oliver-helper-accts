// Where the codes come from that OpenAI sends to an account's address. The names
// are those of internal/inbox/channel.go.
import { esc } from '../format.js';

export const mailSources = [
  { id: 'link', name: '取信链接', address: '取信链接', secret: true }, // it shows every mail
  { id: 'site', name: '取件网站', address: '网站地址' },
  { id: 'visit', name: '取件网站，客户点验证' }, // which one is a setting for all accounts
  { id: 'manual', name: '管理员填写' },
];
const known = id => mailSources.find(s => s.id === id);

export const sourceOptions = chosen => mailSources.map(s => `<option value="${s.id}" ${s.id === chosen ? 'selected' : ''}>${esc(s.name)}</option>`).join('');

/** Why an address does not do for a channel. had: it has one already. */
export function sourceError(id, address, had = false) {
  const s = known(id);
  if (!s?.address) return '';
  if (!address) return had ? '' : `请填写${s.address}。`;
  return /^https:\/\/\S+$/.test(address) ? '' : `${s.address}应该是 https:// 开头的完整地址。`;
}

/** Shows the field for the address that belongs to the chosen channel. */
export function bindSource(select, field) {
  const label = field.querySelector('label'), input = field.querySelector('input');
  const sync = () => {
    const s = known(select.value);
    field.hidden = !s?.address;
    if (!s?.address) return;
    label.textContent = s.address;
    input.type = s.secret ? 'password' : 'url';
  };
  select.addEventListener('change', sync);
  sync();
  return sync;
}

/**
 * What the address field holds while accounts are added one after the other. The
 * same website serves many of them, so one that was typed is offered again. What
 * came with a pasted line belongs to that account alone.
 */
export function createAddresses() {
  let site = '', pasted = '';
  return {
    forget() { site = pasted = ''; },
    open() { pasted = ''; },
    pasted(address, shown, source) {
      const next = address || (shown !== pasted ? shown : source === 'site' ? site : '');
      pasted = address;
      return next;
    },
    chosen(source, shown) {
      if (source === 'site' && !shown) return site;
      return source === 'link' && shown === site ? '' : shown;
    },
    saved(source, address) {
      if (source === 'site' && address !== pasted) site = address;
      pasted = '';
      return source === 'site' ? site : '';
    },
  };
}
