// login.js — login window (docs/desktop-ui-design.md §6.3).
import { reportButton, icon, brand, spinner, call, on, applyEnv, installGuards, finishBoot } from './ui.js';

const $ = (id) => document.getElementById(id);
const form = $('form');
const user = $('username');
const pass = $('password');
const eye = $('eye');
const errorEl = $('error');
const submit = $('submit');
const skip = $('skip');

$('brand').append(brand(48));
eye.append(icon('eye'));

let busy = false;

function setError(text, field) {
  errorEl.replaceChildren();
  user.classList.remove('is-invalid');
  pass.classList.remove('is-invalid');
  user.removeAttribute('aria-invalid');
  pass.removeAttribute('aria-invalid');
  if (!text) return;
  errorEl.append(icon('alert-circle'), Object.assign(document.createElement('span'), { textContent: text, title: text }), reportButton(text, 'login'));
  if (field) {
    field.classList.add('is-invalid');
    field.setAttribute('aria-invalid', 'true');
  }
}

function setBusy(on) {
  busy = on;
  user.disabled = on;
  pass.disabled = on;
  eye.disabled = on;
  skip.disabled = on;
  submit.disabled = on;
  submit.classList.toggle('is-busy', on);
  submit.setAttribute('aria-busy', on ? 'true' : 'false');
  if (on) {
    submit.style.minWidth = submit.offsetWidth + 'px';
    submit.replaceChildren(spinner(), '登录中…');
  } else {
    submit.replaceChildren('登录');
  }
}

function setReveal(show) {
  pass.type = show ? 'text' : 'password';
  const label = show ? '隐藏密码' : '显示密码';
  eye.setAttribute('aria-label', label);
  eye.title = label;
  eye.replaceChildren(icon(show ? 'eye-off' : 'eye'));
}

function close() {
  call('close_window', { window: 'login' }).catch(() => {});
}

function reset() {
  if (busy) return;
  setError('');
  pass.value = '';
  setReveal(false);
  call('get_snapshot').then((snap) => {
    const name = snap && snap.config && snap.config.username;
    if (name && !user.value) user.value = name;
  }).catch(() => {}).finally(focusFirst);
}

function focusFirst() {
  if (busy) return;
  if (user.value) pass.focus();
  else user.focus();
}

async function doLogin() {
  if (busy) return;
  const username = user.value.trim();
  const password = pass.value;
  if (!username) {
    setError('请输入账号', user);
    user.focus();
    return;
  }
  if (!password) {
    setError('请输入密码', pass);
    pass.focus();
    return;
  }
  setError('');
  setBusy(true);
  try {
    await call('login', { username, password });
    pass.value = '';
    setBusy(false);
    close();
  } catch (e) {
    setBusy(false);
    const msg = e.message || '登录失败，请稍后重试。';
    const bad = msg.includes('账号或密码');
    setError(msg, bad ? pass : null);
    if (bad) {
      pass.select();
      pass.focus();
    }
  }
}

form.addEventListener('submit', (e) => {
  e.preventDefault();
  doLogin();
});
user.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.isComposing) {
    e.preventDefault();
    if (!user.value.trim()) doLogin();
    else pass.focus();
  }
});
pass.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.isComposing) {
    e.preventDefault();
    doLogin();
  }
});
for (const field of [user, pass]) {
  field.addEventListener('input', () => {
    if (errorEl.childNodes.length) setError('');
  });
}
eye.addEventListener('click', () => {
  setReveal(pass.type === 'password');
  pass.focus();
});
skip.addEventListener('click', close);

installGuards({
  onEscape() { if (!busy) close(); },
  onCloseShortcut() { if (!busy) close(); },
});

on('ui:env', (env) => applyEnv(env));
on('ui:reset', reset);
on('ui:shown', focusFirst);

(async () => {
  try {
    applyEnv(await call('get_desktop_state'));
  } catch { /* boot.js already applied the URL parameters */ }
  reset();
  call('ui_ready', { window: 'login', width: window.innerWidth, height: window.innerHeight }).catch(() => {});
  finishBoot();
})();
