// The portal allows data: images but not blob: URLs or data: fetches.
// Encode once for long-press and download. Decode those same bytes only on copy.
function pngBlob(src) {
  const raw = atob(src.slice(src.indexOf(',') + 1));
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i);
  return new Blob([bytes], { type: 'image/png' });
}

export function bindPNG(modal, save, copy, current, filename) {
  save.onclick = () => {
    try {
      const a = document.createElement('a');
      a.href = current().src;
      a.download = filename();
      a.click();
    } catch { modal.announce('保存失败，请复制图片'); }
  };
  copy.onclick = async () => {
    const image = current(), task = modal.taskToken;
    try {
      if (!navigator.clipboard?.write || !globalThis.ClipboardItem) throw new Error('Unsupported clipboard');
      const blob = pngBlob(image.src);
      await navigator.clipboard.write([new ClipboardItem({ 'image/png': blob })]);
      if (current() === image) modal.announce('图片已复制', task);
    } catch {
      if (current() === image) modal.announce('复制失败，请保存 PNG', task);
    }
  };
}
