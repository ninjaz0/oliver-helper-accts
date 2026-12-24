// login.js — login window (docs/desktop-ui-design.md §6.3).
import { pop, reportButton, icon, brand, spinner, call, onWindow, createSession, installGuards, finishBoot } from './ui.js';

const $ = (id) => document.getElementById(id);
const form = $('form');
const user = $('username');
const pass = $('password');
const eye = $('eye');
const errorEl = $('error');
const submit = $('submit');

$('brand').append(brand(48));
eye.append(icon('eye'));

const server = $('server');
const invite = $('invite'), mode = $('mode');
let registering = false, canRegister = false, asked = 0;
let busy = false, touched = false, active = true, round = 0, timer, targetKey;
const session = createSession(render);
function clearPassword() {
  clearTimeout(timer);
  setReveal(false);
  pass.value = '';
}
function render() {
  if (!active) return;
  const snap = session.snap;
  $('retry').hidden = !session.readError;
  mode.hidden = !registering && !canRegister;
  if (session.readError || !snap) {
    submit.disabled = true;
    $('source').textContent = session.readError || session.coreError || '';
    return;
  }
  const key = JSON.stringify([snap.serverUrl, snap.serverEditable, snap.serverSource, snap.enrolled,
    snap.config?.bindingId, snap.config?.username, snap.view.lifecycle?.readOnly]);
  if (key !== targetKey) {
    if (targetKey) {
      clearPassword();
      setError('');
    }
    targetKey = key;
    server.value = snap.serverUrl || '';
    // The address stays out of sight unless the login cannot do without it.
    $('address').hidden = !snap.serverEditable || !!server.value && snap.serverSource !== 'unconfirmed';
    if (!touched) user.value = snap.config?.username || '';
  }
  // An ordinary site is not worth a line. One that is missing or in doubt and
  // cannot be changed here is.
  $('source').textContent = snap.serverEditable ? '' : !snap.serverUrl ? '未配置站点，请联系管理员' :
    snap.serverSource === 'unconfirmed' ? `请核对站点后登录 · ${snap.serverUrl}` : '';
  if (snap.view.lifecycle?.readOnly) $('source').textContent = snap.view.lifecycle.readOnlyText || '只读模式，暂时无法登录';
  submit.disabled = busy || !!snap.view.lifecycle?.readOnly || (!snap.serverEditable && !snap.serverUrl);
}

function setError(text, field) {
  errorEl.replaceChildren();
  user.classList.remove('is-invalid');
  pass.classList.remove('is-invalid');
  invite.classList.remove('is-invalid');
  invite.removeAttribute('aria-invalid');
  server.classList.remove('is-invalid');
  server.removeAttribute('aria-invalid');
  user.removeAttribute('aria-invalid');
  pass.removeAttribute('aria-invalid');
  if (!text) return;
  const url = server.value.trim();
  const site = session.snap?.serverEditable ? (validAddress(url) ? url : '') : undefined;
  errorEl.append(icon('alert-circle'), Object.assign(document.createElement('span'), { textContent: text, title: text }),
    reportButton(text, 'login', site));
  errorEl.scrollIntoView({ block: 'nearest' });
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
  server.disabled = on;
  invite.disabled = on;
  mode.disabled = on;
  submit.disabled = on;
  submit.classList.toggle('is-busy', on);
  submit.setAttribute('aria-busy', on ? 'true' : 'false');
  if (on) {
    submit.style.minWidth = submit.offsetWidth + 'px';
    submit.replaceChildren(spinner(), registering ? '注册中…' : '登录中…');
  } else {
    submit.replaceChildren(registering ? '注册' : '登录');
  }
}

function setReveal(show) {
  clearTimeout(timer);
  if (show) timer = setTimeout(() => setReveal(false), 15000);
  const changed = (pass.type === 'text') !== show;
  pass.type = show ? 'text' : 'password';
  const label = show ? '隐藏密码' : '显示密码';
  eye.setAttribute('aria-label', label);
  eye.title = label;
  eye.replaceChildren(icon(show ? 'eye-off' : 'eye'));
  if (changed) pop(eye.firstElementChild);
}

/** The window signs in, or signs up with an invitation. */
function setMode(on) {
  registering = on;
  clearPassword();
  setError('');
  document.querySelector('.login')?.classList.toggle('is-register', on);
  $('invite-field').hidden = !on;
  $('title').textContent = document.title = (on ? '注册' : '登录') + ' Oliver ACCTS';
  submit.replaceChildren(on ? '注册' : '登录');
  mode.textContent = on ? '已有账号，去登录' : '注册新账号';
  pass.placeholder = on ? '至少 10 位' : '';
  pass.autocomplete = on ? 'new-password' : 'current-password';
}

/** Whether the server takes registrations can change, so it is asked each time. */
async function askRegister() {
  const turn = ++asked;
  let open = false;
  try { open = (await call('can_register'))?.open === true; } catch { /* then it is not offered */ }
  if (turn !== asked) return;
  canRegister = open;
  render();
}

function clearRound() {
  round++;
  active = false;
  clearPassword();
  setError('');
  user.value = server.value = invite.value = '';
  asked++;
  canRegister = false;
  setMode(false);
  targetKey = null;
  touched = false;
  $('source').textContent = '';
  $('address').hidden = true;
  submit.disabled = true;
}

function close() {
  clearRound();
  const closing = round;
  call('close_window', { window: 'login' }).catch(() => {
    if (round === closing && !active) reset();
  });
}

function reset() {
  clearRound();
  active = true;
  session.snap = null;
  session.refresh();
  askRegister();
}

function validAddress(value) {
  try {
    const u = new URL(value);
    return /^https:\/\/[^/]+/i.test(value) && !/[\s\\?#]|^https:\/\/[^/]*@|^https:\/\/[^/]*:(?:\/|$)/i.test(value) &&
      !!u.hostname && u.port !== '0' && !u.username && !u.password;
  } catch { return false; }
}

function fail(message, field) {
  clearPassword();
  if (field === server) $('address').hidden = false;
  setError(message, field);
  if (active && document.hasFocus()) (field || pass).focus();
}

async function doLogin() {
  setReveal(false);
  if (busy || !active) { clearPassword(); return; }
  const username = user.value.trim(), password = pass.value, serverUrl = server.value.trim();
  const snap = session.snap;
  if (submit.disabled || !snap) return fail('请先核实登录站点');
  if (snap.serverEditable && !validAddress(serverUrl)) {
    return fail('请输入有效的 HTTPS 地址，不含用户信息、查询参数和片段。', server);
  }
  const code = invite.value.trim();
  if (registering && !code) return fail('请输入邀请码', invite);
  if (!username) return fail('请输入账号', user);
  if (!password) return fail('请输入密码', pass);
  if (registering && [...password].length < 10) return fail('密码至少 10 位', pass);
  const turn = round, target = targetKey;
  setError('');
  setBusy(true);
  clearPassword();
  try {
    const who = { username, password, ...(registering ? { invite: code } : {}) };
    const method = registering ? 'register' : 'login';
    if (snap.serverEditable) await call(method + '_at_server', { ...who, serverUrl });
    else await call(method, who);
    if (turn === round) close();
  } catch (e) {
    if (turn === round && target === targetKey) {
      setBusy(false);
      const message = e.message || (registering ? '注册失败，请稍后重试。' : '登录失败，请稍后重试。');
      const offline = /网络|连接|超时|断网/.test(message);
      // A wrong address looks like a server that does not answer.
      if (offline && snap.serverEditable) $('address').hidden = false;
      const field = offline ? null :
        /地址|端口|站点/.test(message) && snap.serverEditable ? server :
        /邀请码/.test(message) && registering ? invite :
        /密码/.test(message) ? pass : /账号|用户名/.test(message) ? user : null;
      fail(message + (field ? '' : ' 请重新输入密码。'), field);
    }
  } finally {
    setBusy(false);
    submit.disabled = true;
    if (active) render();
  }
}

form.addEventListener('submit', (e) => {
  e.preventDefault();
  doLogin();
});
mode.addEventListener('click', () => {
  setMode(!registering);
  render();
  (registering ? invite : user.value ? pass : user).focus();
});
invite.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.isComposing) {
    e.preventDefault();
    user.focus();
  }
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
form.addEventListener('focusin', e => { if (e.target !== user) touched = true; });
user.addEventListener('compositionstart', () => { touched = true; });
server.addEventListener('input', () => {
  clearPassword();
});
for (const field of [user, pass, server, invite]) {
  field.addEventListener('input', () => {
    touched = true;
    if (errorEl.childNodes.length) setError('');
  });
}
eye.addEventListener('click', () => {
  setReveal(pass.type === 'password');
  pass.focus();
});

installGuards({ onEscape: close, onCloseShortcut: close });
window.addEventListener('blur', () => setReveal(false));
document.addEventListener('visibilitychange', () => { if (document.hidden) clearPassword(); });
$('retry').addEventListener('click', () => session.refresh());
onWindow('ui:hidden', clearRound);
onWindow('ui:reset', reset);
onWindow('ui:shown', () => {
  if (!active) reset();
  if (!busy && !touched) (!$('address').hidden && !server.value ? server : user.value ? pass : user).focus();
  if (!session.snap && session.readError) session.refresh();
});
reset();
session.refreshDesktop();
call('ui_ready', { window: 'login', width: window.innerWidth, height: window.innerHeight }).catch(() => {});
finishBoot();
