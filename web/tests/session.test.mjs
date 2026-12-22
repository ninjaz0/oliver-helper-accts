import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { test } from 'node:test';
import { api, setVerifyHandler } from '../api.js';
import { hashHead, passwordProblem, signIn, solvePuzzle } from '../session.js';
import { qrMatrix, qrSVG } from '../qr.js';

const reference = text => createHash('sha256').update(text).digest().readUInt32BE(0);

test('the page hashes like everybody else, at every block boundary', () => {
  for (const n of [0, 1, 54, 55, 56, 63, 64, 65, 119, 120, 200]) {
    const text = 'a7.-_'.repeat(50).slice(0, n);
    assert.equal(hashHead(text), reference(text), String(n));
  }
});

test('a puzzle is solved once and sent with the same credentials', async (t) => {
  const answer = await solvePuzzle('token', 12);
  assert.equal(reference('token:' + answer) >>> 20, 0);
  const sent = [];
  t.mock.method(globalThis, 'fetch', async (_, opts) => {
    sent.push(JSON.parse(opts.body));
    return sent.length === 1 ? Response.json({ error: '需要额外验证', code: 'challenge_required', challenge: 'token', bits: 12 }, { status: 403 })
      : Response.json({ ok: true, role: 'tenant' });
  });
  assert.equal((await signIn({ username: 'u', password: 'p' })).role, 'tenant');
  assert.deepEqual(sent, [{ username: 'u', password: 'p' }, { username: 'u', password: 'p', challenge: 'token', answer }]);
});

test('other refusals are not retried', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => Response.json({ error: '请输入两步验证码', code: 'totp_required' }, { status: 401 }));
  await assert.rejects(signIn({ username: 'u', password: 'p' }), e => e.code === 'totp_required' && e.status === 401);
  assert.equal(fetch.mock.callCount(), 1);
});

test('a protected change asks once and is then repeated, or not sent again', async (t) => {
  t.after(() => setVerifyHandler(null));
  let verified = false, asked = 0;
  const fetch = t.mock.method(globalThis, 'fetch', async () => verified ? Response.json({ ok: true })
    : Response.json({ error: '需要重新验证', code: 'verify_required' }, { status: 403 }));
  setVerifyHandler(async () => { asked++; return false; });
  await assert.rejects(api.shopChange('PUT', '/settings', {}), e => e.code === 'verify_cancelled' && e.status === 403);
  assert.equal(fetch.mock.callCount(), 1);
  setVerifyHandler(async () => { asked++; verified = true; return true; });
  assert.deepEqual(await api.shopChange('PUT', '/settings', {}), { ok: true });
  assert.equal(asked, 2);
  assert.equal(fetch.mock.callCount(), 3);
});

test('new passwords are checked before they are sent', () => {
  assert.match(passwordProblem('short', 'short'), /10 位/);
  assert.match(passwordProblem('long enough 1', 'long enough 2'), /不一致/);
  assert.equal(passwordProblem('long enough 1', 'long enough 1'), '');
});

test('the QR code grows with the text and gives up when it does not fit', () => {
  assert.equal(qrMatrix('x').length, 21);
  assert.equal(qrMatrix('x'.repeat(271)).length, 57);
  assert.equal(qrMatrix('x'.repeat(272)), null);
  assert.equal(qrSVG('x'.repeat(272), 'code'), '');
  const m = qrMatrix('otpauth://totp/demo');
  for (const [x, y] of [[0, 0], [m.length - 7, 0], [0, m.length - 7]]) assert.ok(m[y][x] && m[y + 6][x + 6] && !m[y + 1][x + 1] && m[y + 3][x + 3]);
  assert.ok(m[m.length - 8][8]);
});
