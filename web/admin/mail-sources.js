// Where the codes come from that OpenAI sends to an account's address. The names
// are those of internal/inbox/channel.go.
import { esc } from '../format.js';

const mailSources = [
  { id: 'link', name: '取信链接', address: '取信链接', secret: true }, // it shows every mail
  { id: 'site', name: '取件网站', address: '网站地址' },
  { id: 'manual', name: '管理员填写' },
];
const known = id => mailSources.find(s => s.id === id);

/** sites is what the snapshot has as mailWebsites. gone: the account had one that is not there anymore. */
export const sourceOptions = (chosen, sites = [], gone = false) => [...(gone ? [{ id: '', name: '已停用的网站' }] : []), mailSources[0], ...sites, ...mailSources.slice(1)]
  .map(s => `<option value="${esc(s.id)}" ${s.id === chosen ? 'selected' : ''}>${esc(s.name)}</option>`).join('');

/** The website of a channel, if that asks for proof and so can say whether it has an account. */
export const proofSite = (id, sites = []) => sites.find(s => s.id === id && s.method === 'proof');

/** Whether a channel needs an address with each account. */
export const takesAddress = id => !!known(id)?.address;

// Accounts from one seller come one after the other, so the next one starts with
// the channel of the last. A link is another one for each, and comes with it.
const lastKey = 'accts-mail-source';
export function lastSource(sites = []) {
  let id;
  try { id = localStorage.getItem(lastKey); } catch { /* storage disabled */ }
  return id !== 'link' && (known(id) || sites.some(s => s.id === id)) ? id : 'manual';
}
export function keepSource(id) {
  if (id === 'link') return;
  try { localStorage.setItem(lastKey, id); } catch { /* storage disabled */ }
}

/**
 * Asks the website about an account that was just saved. Empty if all is well, or
 * if nobody may hear of it anymore: signal ends with the session that saved it.
 */
export async function mailTrouble(check, id, email, name, signal) {
  if (signal?.aborted) return '';
  let matched = null;
  try { ({ matched } = await check(id, { signal })); } catch { /* the account is saved all the same */ }
  if (matched || signal?.aborted) return '';
  return matched === false ? `${email} 在「${name}」没有取件记录，请核对邮箱和 2FA 密钥。` : `连不上「${name}」，没查到 ${email} 有没有取件记录。`;
}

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
