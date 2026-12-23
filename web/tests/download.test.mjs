import { test } from 'node:test';
import assert from 'node:assert/strict';
import { resolveDownloadTargets } from '../download.js';

const sha256 = 'f'.repeat(64);
const artifact = filename => ({ filename, size: 20, sha256, url: '/downloads/' + filename });
const manifest = { version: '1.2.0', dmg: artifact('Mac-v1.dmg'),
  windows: { amd64: artifact('v1-x64.msi'), arm64: artifact('v1-arm.zip') } };

test('fixed targets bind digest, version and filename even after manifest replacement', () => {
  const input = structuredClone(manifest);
  const targets = resolveDownloadTargets(input, 'MacIntel');
  input.dmg.filename = 'Mac-v2.dmg';
  input.dmg.sha256 = 'a'.repeat(64);
  assert.equal(targets.length, 3);
  assert.equal(targets[0].href, '/downloads/Mac-v1.dmg');
  assert.equal(targets[0].sha256, sha256);
  assert.equal(targets[0].version, manifest.version);
  for (const target of targets) assert.equal(target.href, '/downloads/' + encodeURIComponent(target.filename));
});

test('rejects paths, aliases, unsupported extensions, malformed digests and mismatched platforms', () => {
  for (const name of ['../a.dmg', 'a\\b.dmg', 'a%2fb.dmg', 'a.dmg?x', '.a.dmg', 'latest.dmg', 'Latest.dmg',
    'latest-windows-amd64', 'a.exe', 'a.dmg\n', 'x..y.dmg', 'a'.repeat(256) + '.dmg']) {
    assert.deepEqual(resolveDownloadTargets({ version: '1', dmg: artifact(name) }), [], name);
  }
  assert.deepEqual(resolveDownloadTargets({ version: '1', windows: { amd64: artifact('x.dmg') },
    dmg: { ...manifest.dmg, sha256: 'short' } }), []);
});

test('Windows ARM64 hints only reorder, unknown arch retains both versions', () => {
  const resolve = hint => resolveDownloadTargets(manifest, hint).map(t => t.arch);
  assert.deepEqual(resolve({ platform: 'Windows', architecture: 'arm', bitness: '64' }), ['arm64', 'amd64', 'universal']);
  assert.deepEqual(resolve('Mozilla Windows NT 10.0'), ['amd64', 'arm64', 'universal']);
  assert.equal(resolve('Darwin').length, 3);
  assert.deepEqual(resolve({ platform: 'macOS', architecture: 'arm' }), ['universal', 'amd64', 'arm64']);
});
