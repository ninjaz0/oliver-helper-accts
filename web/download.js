// Match the release host's single-component artifact names. Never use a
// manifest URL (it may point to a rolling alias or an unrelated origin).
const digest = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);

function installer(artifact, mac) {
  const name = artifact?.filename;
  if (typeof name !== 'string' || !/^[a-zA-Z0-9_-][a-zA-Z0-9._-]{0,254}$/.test(name) ||
      name.includes('..') || /^latest[._-]/i.test(name) || !digest(artifact.sha256) ||
      !Number.isSafeInteger(artifact.size) || artifact.size <= 0) return false;
  return mac ? name.endsWith('.dmg') : /\.(zip|exe|msi)$/i.test(name);
}

// Ordered for display only. Retain every valid installer including both
// Windows architectures. A missing artifact must never fall back to latest.
export function resolveDownloadTargets(manifest, uaOrPlatform = '') {
  const version = manifest?.version;
  if (typeof version !== 'string' || !version.trim()) return [];
  const hint = typeof uaOrPlatform === 'string' ? uaOrPlatform :
    [uaOrPlatform?.platform, uaOrPlatform?.architecture, uaOrPlatform?.bitness, uaOrPlatform?.userAgent].join(' ');
  const windows = /\bwin(?:dows|32|64)?\b/i.test(hint);
  const arm = /\b(?:arm\s*64|aarch64|arm)\b/i.test(hint);
  const targets = [];
  for (const [platform, arch, artifact] of [
    ['macos', 'universal', manifest.dmg],
    ['windows', 'amd64', manifest.windows?.amd64],
    ['windows', 'arm64', manifest.windows?.arm64],
  ]) {
    const mac = platform === 'macos';
    if (!installer(artifact, mac)) continue;
    const { filename, size, sha256 } = artifact;
    targets.push({
      platform, arch, version, build: manifest.build, filename, sha256, size,
      href: '/downloads/' + encodeURIComponent(filename),
    });
  }
  const rank = t => t.platform === 'macos' ? (windows ? 2 : 0) :
    (windows ? 0 : 1) + Number(t.arch !== (windows && arm ? 'arm64' : 'amd64'));
  return targets.sort((a, b) => rank(a) - rank(b));
}
