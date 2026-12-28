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
      await go();
      await click('#login-recovery');
      await fill('#login-key', 'test-admin');
      await click('#login-submit');
      await fill('#manager-name', '林舟');
      await fill('#manager-user', 'linzhou');
      await click('[form=manager-form]');
      await replace();
      assert.equal(await $('#auth-step [data-leave]').evaluate(el => getComputedStyle(el).backgroundColor), 'rgba(0, 0, 0, 0)');
      await shot('setup');
      await click('[data-enroll-key]');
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
      await click('#btn-logout');
      // Chromium's virtual authenticator accepts a conditional prompt immediately.
      await wait('#view-login');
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
      await wait('[data-person-inventory]:has-text("设计组")');
      assert.match(await $('[data-person-inventory]').innerText(), /名下账号 · 1/);
      assert.match(await $('[data-person-inventory]').innerText(), /办公室电脑/);
      const inventory = await $('[data-person-inventory]').innerText();
      await shot('administrator-detail');
      await click('#modal-close');
      await click('.manager-list [data-manager-info]:has-text("陈雨")');
      assert.doesNotMatch(await $('[data-person-inventory]').innerText(), /设计组|办公室电脑/);
      await click('#modal-close');
      async function change(action) {
        await click('.manager-list tr:has-text("江月") [popovertarget]');
        await click(`.manager-list tr:has-text("江月") [data-manager-action="${action}"]`);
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
      assert.equal(await $('[data-person-inventory]').innerText(), inventory);
      await click('#modal-close');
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
      assert.deepEqual(errors, []);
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
