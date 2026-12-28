// Uses a loopback-only Go fixture with a mock upstream and a controllable clock.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { execFileSync, spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { createHmac } from 'node:crypto';

const { chromium } = createRequire(import.meta.url)('playwright-core');
function totp(seed, time) {
  const bits = [...seed.replaceAll(' ', '')].map(ch => 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(ch).toString(2).padStart(5, '0')).join('');
  const key = Buffer.from(bits.match(/.{8}/g).map(b => parseInt(b, 2)));
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(time / 30)));
  const hash = createHmac('sha1', key).update(counter).digest();
  return String((hash.readUInt32BE(hash[19] & 15) & 0x7fffffff) % 1000000).padStart(6, '0');
}

test('console enrollment, discoverable login, step-up and a second administrator', { timeout: 120000 }, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'console-test-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const binary = process.env.CONSOLE_TEST_BINARY || join(dir, process.platform === 'win32' ? 'console.test.exe' : 'console.test');
  if (!process.env.CONSOLE_TEST_BINARY) execFileSync('go', ['test', '-c', '-o', binary, './internal/server'], { env: { ...process.env, GOPROXY: 'off' } });
  const fixture = spawn(binary, ['-test.run=^TestConsoleBrowserFixture$'], {
    env: { ...process.env, ACCTS_CONSOLE_FIXTURE: '1' }, stdio: ['pipe', 'pipe', 'inherit'],
  });
  const exit = once(fixture, 'exit');
  const lines = createInterface({ input: fixture.stdout })[Symbol.asyncIterator]();
  async function read(prefix) {
    for (;;) {
      const { value, done } = await lines.next();
      if (done) throw new Error('fixture stopped');
      if (value.startsWith(prefix + ' ')) return value.split(' ')[1];
    }
  }
  const advance = () => { fixture.stdin.write('advance\n'); return read('CLOCK'); };
  let browser;
  try {
    const base = (await read('LISTEN')).replace('127.0.0.1', 'localhost');
    browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH, headless: true });
    const page = await browser.newPage({ viewport: { width: 1280, height: 820 }, reducedMotion: 'reduce', locale: 'zh-CN', colorScheme: 'light' });
    page.setDefaultTimeout(10000);
    const errors = [];
    page.on('pageerror', err => errors.push(err.message));
    await page.route('**/*', r => new URL(r.request().url()).origin === base ? r.continue() : r.abort());
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('WebAuthn.enable');
    const addDevice = () => cdp.send('WebAuthn.addVirtualAuthenticator', { options: { protocol: 'ctap2', transport: 'internal',
      hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });
    let device = await addDevice();
    const $ = selector => page.locator(selector);
    const click = selector => $(selector).click();
    const fill = (selector, value) => $(selector).fill(value);
    const wait = (selector, options) => $(selector).waitFor(options);
    const go = () => page.goto(base + '/admin/');
    const shot = async name => {
      if (!process.env.CONSOLE_SHOTS) return;
      await page.waitForTimeout(350);
      await page.screenshot({ path: join(process.env.CONSOLE_SHOTS, name + '.png') });
    };
    async function variants(name) {
      await shot(name);
      await page.emulateMedia({ colorScheme: 'dark' });
      await shot(name + '-dark');
      await page.emulateMedia({ colorScheme: 'light' });
      await page.setViewportSize({ width: 390, height: 844 });
      await shot(name + '-mobile');
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
      await page.setViewportSize({ width: 1280, height: 820 });
    }
    const list = async () => {
      await click('#sidebar-nav [data-tab=tenants]');
      await click('[data-tab=administrators]');
      await wait('[data-own-keys]');
    };
    const password = 'Example-private-42';
    const login = async (user, pass) => {
      await fill('#login-user', user);
      await fill('#login-pass', pass);
      await click('#login-submit');
    };
    const replace = async () => {
      await fill('#step-new', password);
      await fill('#step-again', password);
      await click('#auth-step [type=submit]');
      await wait('[data-enroll-key]');
    };
    try {
      let configRequests = 0;
      await page.route('**/api/auth/console', route => {
        if (++configRequests === 1) return route.abort();
        return route.continue();
      });
      await go();
      await click('#login-recovery');
      assert.ok(configRequests >= 2);
      await fill('#login-key', 'test-admin');
      await click('#login-submit');
      await fill('#manager-name', '林舟');
      await fill('#manager-user', 'linzhou');
      await click('[form=manager-form]');
      await wait('#step-new');
      await page.reload();
      await wait('#step-old');
      await wait('#auth-step a[href*=recover]');
      assert.equal(await $('#auth-step [data-leave]').evaluate(el => getComputedStyle(el).backgroundColor), 'rgba(0, 0, 0, 0)');
      await shot('resume-login');
      await click('#auth-step a[href*=recover]');
      await fill('#login-key', 'test-admin');
      await click('#login-submit');
      await wait('#resume-person');
      assert.match(await $('#resume-person').innerText(), /linzhou/);
      await shot('resume-setup');
      await click('[form=manager-form]');
      await wait('#step-new');
      assert.equal(await $('#step-old').count(), 0);
      await replace();
      assert.equal(await $('#auth-step [data-leave]').evaluate(el => getComputedStyle(el).backgroundColor), 'rgba(0, 0, 0, 0)');
      await shot('setup');
      await click('[data-enroll-key]');
      await wait('#btn-logout');
      await checkDelayedConfig(browser, base, password);
      await go();
      await list();
      await click('#btn-primary-cta');
      await fill('#manager-name', '陈雨');
      await fill('#manager-user', 'chenyu');
      assert.ok(await $('#manager-form .segmented__item').evaluateAll(labels => labels.length === 2 && labels.every(label => {
        const box = label.getBoundingClientRect(), text = label.querySelector('span').getBoundingClientRect();
        return Math.abs(box.left + box.width / 2 - text.left - text.width / 2) < 1;
      })));
      await shot('add');
      await click('[form=manager-form]');
      const temporary = await $('#temp-password').innerText();
      await click('dialog[open] [data-modal-cancel]');
      // Chromium's virtual authenticator accepts a conditional prompt immediately,
      // so the login page may be gone before anybody sees it.
      const again = page.waitForResponse(r => r.url().endsWith('/api/auth/passkey/login') && r.ok());
      await click('#btn-logout');
      await again;
      await wait('#btn-logout');
      await page.evaluate(() => { PublicKeyCredential.isConditionalMediationAvailable = async () => false; });
      await click('#btn-logout');
      await wait('#login-passkey');
      assert.equal(await $('#login-recovery').isVisible(), false);
      if (process.env.CONSOLE_SHOTS) await wait('#toast-region > *', { state: 'detached', timeout: 10000 });
      await variants('login');
      await page.evaluate(() => {
        const get = navigator.credentials.get.bind(navigator.credentials);
        navigator.credentials.get = (...args) => {
          navigator.credentials.get = get;
          return Promise.reject(new DOMException('', 'NotAllowedError'));
        };
      });
      await click('#login-passkey');
      await wait('#login-passkey:enabled');
      assert.equal(await $('#login-error').isVisible(), false);
      await click('#login-passkey');
      await list();
      const clock = await advance();
      await click('[data-own-keys]');
      await click('[data-rename-key="0"]');
      await fill('#key-label', '随身电脑');
      await page.evaluate(() => {
        const get = navigator.credentials.get.bind(navigator.credentials);
        navigator.credentials.get = (...args) => {
          navigator.credentials.get = get;
          return Promise.reject(new DOMException('', 'NotAllowedError'));
        };
      });
      await click('[form=manager-form]');
      await wait('dialog[aria-label="验证身份"]');
      await shot('verify');
      await click('dialog[aria-label="验证身份"] form button.btn--primary:enabled');
      await wait('dialog[aria-label="验证身份"]', { state: 'hidden' });
      await wait('li:has-text("随身电脑")');
      await click('#modal-close');
      await cdp.send('WebAuthn.removeVirtualAuthenticator', device);
      device = await addDevice();
      await click('[data-own-keys]');
      await click('#add-passkey');
      await fill('#key-label', '备用电脑');
      await page.evaluate(() => {
        const create = navigator.credentials.create.bind(navigator.credentials);
        navigator.credentials.create = (...args) => {
          navigator.credentials.create = create;
          return Promise.reject(new DOMException('Already registered', 'InvalidStateError'));
        };
      });
      await click('[form=manager-form]');
      await wait('dialog[open] :text("这台设备已添加通行密钥")');
      await click('[form=manager-form]');
      await click('[data-rename-key="1"]');
      await fill('#key-label', '办公室电脑');
      await click('[form=manager-form]');
      await wait('li:has-text("办公室电脑")');
      await shot('keys');
      await click('[data-remove-key="0"]');
      await click('#cfm-ok');
      await wait('#add-passkey');
      assert.equal(await $('[data-rename-key]').count(), 1);
      await click('#add-phone');
      const seed = await $('#step-secret').innerText();
      await fill('#step-code', totp(seed, clock));
      await click('#phone-setup [type=submit]');
      await wait('#add-passkey');
      await click('#modal-close');
      await click('#btn-logout');
      await login('linzhou', password);
      await wait('#login-alternate');
      if (process.env.CONSOLE_SHOTS) await wait('#toast-region > *', { state: 'detached', timeout: 10000 });
      assert.equal(await $('#login-return').evaluate(el => getComputedStyle(el).backgroundColor), 'rgba(0, 0, 0, 0)');
      await shot('second');
      await click('#login-submit');
      await click('#btn-logout');
      await login('linzhou', password);
      await click('#login-alternate');
      await fill('#login-code', totp(seed, await advance()));
      await click('#login-submit');
      await click('#btn-logout');
      await login('chenyu', temporary);
      await fill('#step-old', temporary);
      await replace();
      await click('[data-use-phone]');
      const otherSeed = await $('#step-secret').innerText();
      await fill('#step-code', totp(otherSeed, await advance()));
      await click('#auth-step [type=submit]');
      await list();
      await wait('.manager-list th:has-text("名下账号")');
      await click('#btn-primary-cta');
      await click('[name=source][value=existing]');
      await $('#manager-existing').selectOption({ index: 1 });
      await click('[form=manager-form]');
      await wait('.manager-list tr:has-text("江月")');
      await variants('administrators');
      await click('.manager-list [data-manager-info]:has-text("江月")');
      await wait('[data-person-detail]:has-text("设计组")');
      const detail = await $('[data-person-detail]').innerText();
      assert.match(detail, /办公室电脑/);
      await click('#person-pool');
      await wait('#tenant-form [name=poolIds]:checked');
      assert.equal(await $('#tf-name').inputValue(), '江月');
      await click('#modal-close');
      await click('.manager-list [data-manager-info]:has-text("陈雨")');
      assert.doesNotMatch(await $('[data-person-detail]').innerText(), /设计组|办公室电脑/);
      // An account of one's own, used on a computer and seen in the portal.
      await click('#person-assign');
      await shot('choose-account');
      await click('.login-row:has-text("studio@example.test") [data-choose-card]');
      assert.equal(await $('#exclusive-owner option:checked').innerText(), '陈雨（管理员） · chenyu');
      assert.equal(await $('#exclusive-assign [name=sale]').isVisible(), false);
      await shot('assign');
      await $('#exclusive-agree').check();
      await click('#exclusive-confirm');
      await wait('.manager-list tr:has-text("陈雨") td.num:text-is("1")');
      const reply = await fetch(base + '/agent/v1/login', { method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Accts-Build': '705' },
        body: JSON.stringify({ username: 'chenyu', password, name: '陈雨的 MacBook', os: 'darwin', arch: 'arm64' }) });
      assert.equal(reply.status, 200, await reply.clone().text());
      await page.reload();
      await list();
      await click('.manager-list [data-manager-info]:has-text("陈雨")');
      await wait('[data-person-detail]:has-text("陈雨的 MacBook")');
      assert.match(await $('[data-person-detail]').innerText(), /studio@example\.test/);
      assert.equal(await $('#person-pool').count(), 0);
      await variants('administrator-detail');
      await click('#person-edit');
      await fill('#tf-name', '陈小雨');
      await click('#tf-save');
      await wait('.manager-list tr:has-text("陈小雨")');
      await click('#sidebar-nav [data-tab=accounts]');
      await wait('#account-list:has-text("陈小雨")');
      await click('#sidebar-nav [data-tab=devices]');
      await wait('.device-table tr:has-text("陈雨的 MacBook"):has-text("陈小雨")');
      await click('#sidebar-nav [data-tab=tenants]');
      await wait('[data-customer-info]:has-text("江月")');
      assert.equal(await $('[data-customer-info]:has-text("陈小雨")').count(), 0);
      await page.goto(base + '/');
      await wait('#preview-target:has-text("本人 · 陈小雨")');
      await wait('#portal-content:has-text("studio@example.test")');
      assert.match(await $('#portal-content').innerText(), /陈雨的 MacBook/);
      await shot('portal');
      await go();
      await wait('#btn-logout');
      await list();
      async function change(action) {
        await click('.manager-list tr:has-text("江月") [popovertarget]');
        await click(`.manager-list tr:has-text("江月") [data-manager-action="${action}"]`);
        if (action === 'password') {
          assert.equal(await $('#reset-devices').isChecked(), true);
          await shot('reset-password');
          await $('#reset-devices').uncheck();
        }
        if (action === 'revoke') assert.doesNotMatch(await $('dialog[open] .review-copy').innerText(), /停用/);
        if (action === 'restore') assert.equal(await $('dialog[open] .review-copy').count(), 0);
        await click('#cfm-ok');
        await wait('#cfm-ok', { state: 'detached' });
      }
      await change('suspend');
      await wait('.manager-list tr:has-text("已停用")');
      await change('restore');
      await wait('.manager-list tr:has-text("已停用")', { state: 'detached' });
      await change('password');
      await wait('#temp-password');
      await click('#modal-close');
      await change('reset');
      await change('revoke');
      await wait('.manager-list tr:has-text("江月")', { state: 'detached' });
      await click('#sidebar-nav [data-tab=tenants]');
      await click('[data-customer-info]:has-text("江月")');
      assert.equal(await $('[data-person-detail]').innerText(), detail);
      await click('#modal-close');
      await page.evaluate(() => { PublicKeyCredential.isConditionalMediationAvailable = async () => false; });
      await click('#btn-logout');
      await wait('#login-user');
      await page.goto(base + '/');
      await fill('#portal-user', 'linzhou');
      await fill('#portal-key', password);
      await click('#portal-login-submit');
      await click('#portal-passkey');
      await page.waitForURL(base + '/admin/');
      await wait('#btn-logout');
      await page.goto(base + '/');
      await wait('#preview-target:has-text("本人")');
      assert.match(await $('#preview-target').innerText(), /林舟/);
      await go();
      await wait('#btn-logout');
      await page.evaluate(() => { PublicKeyCredential.isConditionalMediationAvailable = async () => false; });
      await click('#btn-logout');
      await wait('#login-user');
      await page.addInitScript(() => Object.defineProperty(window, 'PublicKeyCredential', { value: undefined }));
      await go();
      await wait('#login-user');
      assert.equal(await $('#login-passkey').isVisible(), false);
      await login('chenyu', password);
      await fill('#login-code', totp(otherSeed, await advance()));
      await click('#login-submit');
      await click('#btn-logout');
      await wait('#login-user');
      await page.goto(base + '/admin/?recover');
      await wait('#login-key');
      await fill('#login-key', 'test-admin');
      await click('#login-submit');
      await wait('#sidebar-nav');
      await click('#sidebar-nav [data-tab=tenants]');
      await click('[data-tab=administrators]');
      await wait('.manager-list tr:has-text("林舟")');
      await click('.manager-list tr:has-text("林舟") [popovertarget]');
      await click('.manager-list tr:has-text("林舟") [data-manager-action="revoke"]');
      assert.match(await $('dialog[open] .review-copy').innerText(), /停用/);
      await click('#cfm-ok');
      await wait('.manager-list tr:has-text("林舟")', { state: 'detached' });
      await click('#btn-primary-cta');
      await click('[name=source][value=existing]');
      await $('#manager-existing').selectOption({ label: '林舟 · linzhou' });
      await click('[form=manager-form]');
      await wait('.manager-list tr:has-text("林舟")');
      await page.goto(base + '/admin/');
      await wait('#btn-logout');
      // End a pending verification from a different request's 401.
      await advance();
      await click('#sidebar-nav [data-tab=tenants]');
      await click('[data-tab=administrators]');
      await wait('.manager-list tr:has-text("林舟")');
      await click('.manager-list tr:has-text("林舟") [popovertarget]');
      await click('.manager-list tr:has-text("林舟") [data-manager-action="reset"]');
      await click('#cfm-ok');
      await wait('dialog[aria-label="验证身份"]');
      await page.route('**/api/state', route => route.fulfill({ status: 401, json: {} }));
      await page.evaluate(async () => {
        const {api} = await import('/api.js');
        await api.state().catch(() => {});
      });
      await wait('#login-user');
      await wait('dialog[aria-label="验证身份"]', { state: 'detached' });
      assert.deepEqual(errors, []);
      await checkSuggestions(browser, base);
    } catch (err) {
      console.error(errors, await page.locator('.form-error:visible,.modal__live:visible').allTextContents());
      throw err;
    }
  } finally {
    await browser?.close();
    fixture.stdin.end();
    assert.equal((await exit)[0], 0);
  }
});

// No system prompt is needed to check tab lifetime or error recovery.
async function checkSuggestions(browser, base) {
  const page = await browser.newPage();
  page.setDefaultTimeout(10000);
  await page.route('**/*', route => new URL(route.request().url()).origin === base ? route.continue() : route.abort());
  await page.addInitScript(() => {
    window.promptCount = 0;
    window.stopped = 0;
    const later = window.setTimeout;
    window.setTimeout = (fn, ms, ...args) => {
      if (ms === 270000) window.renewPrompt = fn;
      return later(fn, ms, ...args);
    };
    PublicKeyCredential.isConditionalMediationAvailable = async () => true;
    navigator.credentials.get = async ({ signal, mediation }) => {
      if (mediation !== 'conditional') throw new Error('unexpected prompt');
      window.promptCount++;
      if (window.promptCount === 3) {
        const bytes = new Uint8Array([1]);
        return { type: 'public-key', rawId: bytes, response: { clientDataJSON: bytes, authenticatorData: bytes, signature: bytes } };
      }
      return new Promise((_, reject) => signal.addEventListener('abort', () => {
        window.stopped++;
        reject(new DOMException('', 'AbortError'));
      }));
    };
  });
  try {
    await page.goto(base + '/admin/');
    await page.waitForFunction(() => window.promptCount === 1);
    await page.fill('#login-user', 'someone');
    await page.evaluate(() => window.renewPrompt());
    await page.waitForFunction(() => window.promptCount === 2 && window.stopped === 1);
    await page.evaluate(() => {
      const now = Date.now;
      Date.now = () => now() + 301000;
      document.dispatchEvent(new Event('visibilitychange'));
      Date.now = now;
    });
    await page.waitForSelector('#login-error:not([hidden])');
    await page.waitForFunction(() => window.promptCount === 4 && window.stopped === 2);
    assert.equal(await page.inputValue('#login-user'), 'someone');
  } finally { await page.close(); }
}

async function checkDelayedConfig(browser, base, password) {
  const page = await browser.newPage();
  page.setDefaultTimeout(10000);
  let calls = 0;
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin !== base) return route.abort();
    if (url.pathname === '/api/auth/console' && ++calls === 1) return;
    return route.continue();
  });
  try {
    await page.goto(base + '/admin/');
    await page.fill('#login-user', 'linzhou');
    await page.fill('#login-pass', password);
    await page.click('#login-submit');
    await page.waitForSelector('#login-submit:text("用通行密钥验证")');
    assert.equal(calls, 2);
  } finally { await page.close(); }
}
