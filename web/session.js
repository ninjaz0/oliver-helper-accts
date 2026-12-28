// Sign-in steps shared by the portal and the console: extra puzzle, two-step
// setup, replacing a temporary password, and proving the person again.
import { useKey, canEnroll, supportsKeys, cancelled } from './passkeys.js';
import { api } from './api.js';
import { copyFrom, esc, setBusy } from './format.js';
import { clearExit, fadeAway, fluid, refresh } from './motion.js';
import { qrSVG } from './qr.js';

const K = [];
for (let n = 2; K.length < 64; n++) {
  let prime = true;
  for (let i = 2; i * i <= n; i++) if (n % i === 0) { prime = false; break; }
  if (prime) K.push((Math.cbrt(n) % 1 * 2 ** 32) | 0);
}

/** The first word of SHA-256 over an ASCII string. */
export function hashHead(text) {
  const length = text.length, blocks = (length + 8 >> 6) + 1;
  const words = new Int32Array(blocks * 16);
  for (let i = 0; i < length; i++) words[i >> 2] |= text.charCodeAt(i) << (24 - i % 4 * 8);
  words[length >> 2] |= 0x80 << (24 - length % 4 * 8);
  words[blocks * 16 - 1] = length * 8;
  let h = [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19];
  const w = new Int32Array(64);
  const rot = (x, n) => x >>> n | x << 32 - n;
  for (let b = 0; b < blocks; b++) {
    let [a, c, d, e, f, g, i, j] = h;
    for (let t = 0; t < 64; t++) {
      if (t < 16) w[t] = words[b * 16 + t];
      else {
        const x = w[t - 15], y = w[t - 2];
        w[t] = w[t - 16] + (rot(x, 7) ^ rot(x, 18) ^ x >>> 3) + w[t - 7] + (rot(y, 17) ^ rot(y, 19) ^ y >>> 10);
      }
      const one = j + (rot(f, 6) ^ rot(f, 11) ^ rot(f, 25)) + (f & g ^ ~f & i) + K[t] + w[t] | 0;
      const two = (rot(a, 2) ^ rot(a, 13) ^ rot(a, 22)) + (a & c ^ a & d ^ c & d) | 0;
      j = i; i = g; g = f; f = e + one | 0; e = d; d = c; c = a; a = one + two | 0;
    }
    h = [a, c, d, e, f, g, i, j].map((v, n) => v + h[n] | 0);
  }
  return h[0] >>> 0;
}

export async function solvePuzzle(challenge, bits, signal) {
  for (let n = 0; ; n++) {
    if (Math.clz32(hashHead(challenge + ':' + n)) >= bits) return String(n);
    if (n % 4096 === 4095) {
      await new Promise(resolve => setTimeout(resolve)); // keep the page alive
      signal?.throwIfAborted();
    }
  }
}

/** Signs in, solving the puzzle by itself when the server asks for one. */
export async function signIn(credentials, opts) {
  try {
    return await api.signIn(credentials, opts);
  } catch (err) {
    if (err.code !== 'challenge_required' || !err.challenge) throw err;
    const answer = await solvePuzzle(err.challenge, err.bits, opts?.signal);
    return api.signIn({ ...credentials, challenge: err.challenge, answer }, opts);
  }
}

export const needsStep = err => ['totp_setup_required', 'password_change_required'].includes(err?.code);

const field = (id, label, attrs) => `<div class="field"><label class="field__label" for="${id}">${label}</label>
  <input class="input" id="${id}" ${attrs} required></div>`;
const codeAttrs = 'inputmode="numeric" autocomplete="one-time-code" maxlength="6" pattern="[0-9]{6}" placeholder="6 位数字"';
const failure = '<div class="form-error" role="alert" data-error hidden></div>';

function submitter(form, run) {
  const error = form.querySelector('[data-error]'), button = form.querySelector('[type="submit"]');
  form.onsubmit = async (event) => {
    event.preventDefault();
    if (button.disabled) return;
    error.hidden = true;
    setBusy(button, true, '提交中…');
    try {
      await run();
    } catch (err) {
      if (!form.isConnected) return;
      error.textContent = err.message;
      error.hidden = false;
    } finally {
      if (form.isConnected) setBusy(button, false);
    }
  };
}

export function passwordProblem(next, again) {
  if ([...next].length < 10) return '新密码至少 10 位';
  if (next !== again) return '两次输入的新密码不一致';
  return '';
}

/** Walks through what a restricted session has to do, then calls done. */
export async function showSteps(root, restricted, { done, leave, temporary, authenticator = false, allowKey = true, inDialog = false }) {
  if (!restricted) { root.replaceChildren(); done(); return; }
  const again = async () => showSteps(root, (await api.me()).restricted, { done, leave, allowKey });
  const foot = `<button type="button" class="${restricted === 'totp' && !inDialog ? 'link-btn' : 'btn'}" data-leave>${inDialog ? '取消' : '退出登录'}</button>`;
  if (restricted === 'password') {
    root.innerHTML = `<form class="form-stack"><h2 class="auth-title">修改临时密码</h2>
      ${temporary ? '' : field('step-old', '临时密码', 'type="password" autocomplete="current-password"')}
      ${field('step-new', '新密码', 'type="password" autocomplete="new-password" placeholder="至少 10 位"')}
      ${field('step-again', '再次输入新密码', 'type="password" autocomplete="new-password"')}
      ${failure}<button type="submit" class="btn btn--primary btn--lg btn--block">保存并继续</button>${foot}</form>`;
    const form = root.querySelector('form'), value = id => form.querySelector('#' + id).value;
    submitter(form, async () => {
      const problem = passwordProblem(value('step-new'), value('step-again'));
      if (problem) throw new Error(problem);
      await api.changePassword({ old: temporary || value('step-old'), new: value('step-new'), logoutDevices: false });
      await again();
    });
  } else if (!authenticator && allowKey && canEnroll()) {
    root.innerHTML = `<div class="form-stack"><h2 class="auth-title">设置登录方式</h2>
      <button class="btn btn--primary btn--lg btn--block" data-enroll-key>设置通行密钥</button>
      <button class="btn btn--lg btn--block" data-use-phone>用手机验证器</button>${failure}${foot}</div>`;
    const button = root.querySelector('[data-enroll-key]'), phone = root.querySelector('[data-use-phone]');
    phone.onclick = () => showSteps(root, restricted, { done, leave, authenticator: true });
    button.onclick = async () => {
      const error = root.querySelector('[data-error]');
      error.hidden = true;
      phone.disabled = true;
      setBusy(button, true, '等待验证…');
      try {
        await useKey({ purpose: 'create' });
        if (button.isConnected) await again();
      } catch (err) {
        if (!cancelled(err)) { error.textContent = err.message; error.hidden = false; }
      } finally {
        phone.disabled = false;
        setBusy(button, false);
      }
    };
    button.focus();
  } else {
    root.innerHTML = '<p role="status" class="is-late">正在准备两步验证…</p>';
    let setup;
    try {
      setup = await api.startTOTP();
    } catch (err) {
      root.innerHTML = `<p class="form-error" role="alert">${esc(err.message)}</p>${foot}`;
      root.querySelector('[data-leave]').onclick = leave;
      return;
    }
    root.innerHTML = `<form class="form-stack">${inDialog ? '' : '<h2 class="auth-title">设置两步验证</h2>'}
      <p class="field__hint">用手机验证器扫码，或手动输入密钥。</p>
      ${qrSVG(setup.uri, '两步验证二维码')}
      <div class="field"><span class="field__label">密钥</span><div class="highlight-code highlight-code--wrap">
        <span class="mono" id="step-secret">${esc(setup.secret.replace(/(.{4})(?=.)/g, '$1 '))}</span>
        <button type="button" class="btn btn--sm" id="step-copy">复制</button></div>
        </div>
      ${field('step-code', '验证器显示的 6 位数字', codeAttrs)}
      ${failure}<button type="submit" class="btn btn--primary btn--lg btn--block">确认绑定</button>${foot}</form>`;
    root.querySelector('#step-copy').onclick = (event) => copyFrom(event.currentTarget, setup.secret);
    const form = root.querySelector('form');
    submitter(form, async () => {
      await api.confirmTOTP(form.querySelector('#step-code').value.trim());
      await again();
    });
  }
  root.querySelector('[data-leave]').onclick = leave;
  refresh(root);
  root.querySelector('input')?.focus();
}

/**
 * Asks for the two-step code (or the key, for a session opened with it) before
 * a change to money, prices or passwords. It has a dialog of its own, because
 * the change usually comes from an open one. Resolves to whether it succeeded.
 */
export function createVerifier(byKey) {
  let open;
  const verify = () => open ??= new Promise((resolve) => {
    const key = byKey(), dialog = document.createElement('dialog');
    dialog.className = 'modal modal--compact';
    dialog.setAttribute('aria-label', '验证身份');
    dialog.innerHTML = `<div class="modal__head"><h2 class="modal__title">验证身份</h2></div>
      <div class="modal__body"><form class="form-stack" id="verify-form">
        ${key ? field('verify-value', '管理密钥', 'type="password" autocomplete="off"') : field('verify-value', '两步验证码', codeAttrs)}
        ${failure}</form></div>
      <div class="toast-live" aria-live="polite"></div>
      <div class="modal__foot"><button type="button" class="btn" data-cancel>取消</button>
        <button type="submit" form="verify-form" class="btn btn--primary">验证并继续</button></div>`;
    let finished = false;
    const life = new AbortController();
    let prompt;
    const finish = (ok) => {
      if (finished) return;
      finished = true;
      life.abort();
      prompt?.abort();
      open = undefined;
      verify.cancel = undefined;
      input.value = '';
      dialog.querySelector('.toast-live').replaceChildren();
      fadeAway(dialog);
      dialog.close();
      dialog.remove();
      resolve(ok);
    };
    verify.cancel = () => finish(false);
    document.body.append(dialog);
    fluid(dialog);
    const form = dialog.querySelector('form'), error = form.querySelector('[data-error]');
    const button = dialog.querySelector('[type="submit"]'), input = dialog.querySelector('#verify-value');
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (button.disabled || input.disabled) return;
      error.hidden = true;
      setBusy(button, true, '验证中…');
      try {
        await api.verifySession(key ? { key: input.value.trim() } : { code: input.value.trim() });
        finish(true);
      } catch (err) {
        if (finished) return;
        if (err.status === 401) { finish(false); return; }
        setBusy(button, false);
        error.textContent = err.message;
        error.hidden = false;
        input.select();
      }
    };
    dialog.querySelector('[data-cancel]').onclick = () => finish(false);
    dialog.addEventListener('cancel', (event) => { event.preventDefault(); finish(false); });
    clearExit();
    dialog.showModal();
    input.focus();
    if (key) return;
    Promise.all([api.methods({ signal: life.signal }), api.consoleOptions({ signal: life.signal })]).then(([methods, config]) => {
      if (finished || !methods.keys.length || input.value || button.disabled) return;
      const field = input.closest('.field');
      if (!supportsKeys() || config.origin !== location.origin) {
        if (!methods.totp) {
          field.hidden = button.hidden = input.disabled = true;
          error.textContent = '请用支持通行密钥的浏览器打开管理后台。';
          error.hidden = false;
        }
        return;
      }
      const use = document.createElement('button');
      use.type = 'button';
      use.className = 'btn btn--primary btn--lg btn--block';
      use.textContent = '用通行密钥验证';
      form.prepend(use);
      const change = document.createElement('button');
      change.type = 'button';
      change.className = 'btn btn--block';
      if (methods.totp) form.append(change);
      let byCode = false;
      const choose = code => {
        prompt?.abort();
        byCode = code;
        error.hidden = true;
        use.hidden = code;
        field.hidden = button.hidden = input.disabled = !code;
        change.textContent = code ? '改用通行密钥' : '改用验证码';
        (code ? input : use).focus();
      };
      change.onclick = () => choose(!byCode);
      use.onclick = async () => {
        error.hidden = true;
        prompt = new AbortController();
        setBusy(use, true, '等待验证…');
        try {
          await useKey({ purpose: 'verify', signal: prompt.signal });
          if (!byCode) finish(true);
        } catch (err) {
          if (err.status === 401) { finish(false); return; }
          if (!finished && !byCode && !cancelled(err)) { error.textContent = err.message; error.hidden = false; }
        } finally { setBusy(use, false); }
      };
      choose(false);
      use.click();
    }).catch(err => { if (err.status === 401) finish(false); });
  });
  return verify;
}
