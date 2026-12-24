import { validTOTPSeed } from './flows.js';

/**
 * Takes a pasted line apart, or returns null instead of guessing. The server
 * does the same, see internal/store/exclusive_line.go for the rules.
 */
export function parseLine(line) {
  line = line.replace(/\r?\n$/, '');
  if (/[\r\n]/.test(line)) return null;
  const parts = line.includes('----') ? line.split('----') : splitThree(line);
  if (parts?.length !== 3 && parts?.length !== 4) return null;
  const [email, password, totpSecret, inboxUrl = ''] = parts;
  return { email: email.trim(), password, totpSecret, inboxUrl: inboxUrl.trim() };
}

function splitThree(line) {
  const first = line.indexOf('---');
  if (first < 0 || !/^[^@\s]+@[^@\s]+\.[^@\s.]+$/.test(line.slice(0, first).trim())) return null;
  let rest = line.slice(first + 3);
  const links = [...rest.matchAll(/---https?:\/\//g)];
  if (links.length > 1) return null;
  const link = links.length ? rest.slice(links[0].index + 3) : '';
  if (links.length) rest = rest.slice(0, links[0].index);
  const last = rest.lastIndexOf('---');
  if (last < 0 || !validTOTPSeed(rest.slice(last + 3))) return null;
  return [line.slice(0, first), rest.slice(0, last), rest.slice(last + 3), link];
}
