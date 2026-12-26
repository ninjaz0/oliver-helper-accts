import { api } from './api.js';
import { bindPNG } from './png.js';

// IDs are stable. Only local artwork and strings may enter a shared image.
export const collection = [
  ['sail', '初次扬帆', '第一次上号', '第一阵风，刚好够出港。'],
  ['sprout', '灵感破土', '首次使用 Codex', '第一颗点子发芽了。'],
  ['balloons', '三日升空', '连续使用 3 天', '第三天，热气球离地了。'],
  ['flight', '七日航线', '连续使用 7 天', '一周七天，正好飞个来回。'],
  ['dawn', '晨光捕手', '清晨使用 1 次', '今天的第一缕光，签收了。'],
  ['moon', '月亮值班', '深夜使用 1 次', '剩下的交给月亮，早点休息。'],
  ['camp', '周末野营', '周末使用 1 次', '给灵感放个风。'],
  ['rabbit', '一轮圆满', '相伴满 28 天', '月亮绕了一圈，又见面啦。'],
  ['book', '下回分解', '首次续费生效', '书签在这儿，接着上回说。'],
  ['summit', '亿点高度', '累计 1 亿 Token', '回头一看，山脚只剩亿点点。'],
  ['planet', '十亿星河', '累计 10 亿 Token', '一颗颗点子，攒成了银河。'],
  ['pine', '百日常青', '累计使用 100 天', '数数看，一天一颗星。'],
].map(([id, name, goal, quote], index) => ({ id, name, goal, quote, index, src: 'medals/' + id + '.svg' }));

function earned(album) {
  return new Map((album?.enabled && album.ready && album.awards || []).map(a => [a.id, a.date]));
}

export function progress(pin, album) {
  const { streak, days, tokens, remaining } = album;
  const left = n => n > 0 ? `还差 ${n} 天` : '核对中';
  if (pin.id === 'rabbit') return left(remaining);
  if (pin.id === 'pine' && days) return left(100 - days);
  if (pin.id === 'flight' && streak) return `已连续 ${streak} / 7 天`;
  if (pin.id === 'balloons' && streak) return `已连续 ${streak} / 3 天`;
  if (pin.id === 'summit' || pin.id === 'planet') {
    const n = (pin.id === 'summit' ? 1e8 : 1e9) - tokens;
    if (n <= 0) return '核对中';
    const label = n >= 1e8 ? Math.ceil(n / 1e7) / 10 + ' 亿' : n >= 1e4 ? Math.ceil(n / 1000) / 10 + ' 万' : n;
    return `还差 ${label} Token`;
  }
  return pin.goal;
}

const lock = '<svg class="icon" aria-hidden="true" viewBox="0 0 20 20"><rect x="4" y="8.5" width="12" height="9.5" rx="2.5"/><path d="M6.5 8V6a3.5 3.5 0 0 1 7 0v2M10 12.5V14"/></svg>';
const validDate = date => /^\d{4}-\d{2}-\d{2}$/.test(date || '');
const dateLabel = date => validDate(date) ? `${Number(date.slice(5, 7))} 月 ${Number(date.slice(8))} 日` : '已点亮';

export function showAlbum(root, album, { modal, openModal, signal, toast }) {
  const shelf = root.querySelector('#badge-shelf');
  const toggle = root.querySelector('#badge-notify');
  const awards = earned(album);
  const all = collection.filter(p => p.id !== 'book' || album.renewable || awards.has(p.id));
  root.querySelector('#badge-count').textContent = all.filter(p => awards.has(p.id)).length + ' / ' + all.length;
  toggle.parentElement.hidden = false;
  toggle.checked = album.notify;
  toggle.disabled = false;
  toggle.onchange = async () => {
    toggle.disabled = true;
    try { await api.badgeNotifications(toggle.checked, { signal }); }
    catch {
      if (!signal.aborted) {
        toggle.checked = !toggle.checked;
        toast('提醒设置没能保存，请重试', 'error');
      }
    } finally { if (!signal.aborted) toggle.disabled = false; }
  };
  shelf.innerHTML = '<div class="medals">' + all.map(pin => {
    const unlocked = awards.has(pin.id);
    const detail = unlocked ? dateLabel(awards.get(pin.id)) : lock + progress(pin, album);
    const tag = unlocked ? 'button' : 'div';
    return `<${tag} class="medal${unlocked ? '' : ' medal--locked'}" data-medal="${pin.id}">
      <img alt="" src="${pin.src}"><strong>${pin.name}</strong><small>${detail}</small></${tag}>`;
  }).join('') + '</div>';
  for (const btn of shelf.querySelectorAll('button')) {
    const pin = all.find(p => p.id === btn.dataset.medal);
    btn.onclick = () => showPin(pin, awards.get(pin.id), btn, modal, openModal);
  }
}

async function showPin(pin, date, btn, modal, openModal) {
  const task = openModal('我的徽章', '<div class="medal-preview" data-sensitive>正在生成…</div>', '', btn);
  if (!task) return;
  const preview = document.querySelector('#portal-modal .medal-preview');
  try {
    const icon = btn.querySelector('img');
    const [{ poster }] = await Promise.all([import('./badge-art.js'), icon.decode()]);
    if (!modal.isCurrent(task)) return;
    const image = new Image();
    image.alt = [pin.name, pin.goal, pin.quote, dateLabel(date)].join('，');
    image.src = poster(pin, icon, validDate(date) ? date : '');
    await image.decode();
    if (!modal.isCurrent(task)) return;
    preview.replaceChildren(image);
    const foot = document.querySelector('#pm-foot');
    foot.hidden = false;
    foot.innerHTML = `<div class="usage-card__actions">
      <button class="btn" data-copy-pin><svg class="icon"><use href="#i-copy"></use></svg>复制图片</button>
      <button class="btn btn--primary" data-save-pin><svg class="icon"><use href="#i-download"></use></svg>保存 PNG</button></div>`;
    bindPNG(modal, foot.querySelector('[data-save-pin]'), foot.querySelector('[data-copy-pin]'),
      () => modal.isCurrent(task) ? image : null, () => pin.name + '.png');
  } catch {
    modal.update(task, () => {
      preview.innerHTML = '<div class="empty">图片生成失败<button class="btn">重试</button></div>';
      preview.querySelector('button').onclick = () => {
        btn.querySelector('img').src = pin.src;
        showPin(pin, date, btn, modal, openModal);
      };
    });
  }
}

// Selection belongs to this dialog. Source images may be decoded only after
// the report is ready. A missing illustration must not block the report.
export function badgePicker(root, draw) {
  const selected = new Map();
  const hide = () => { root.hidden = true; };
  function load(album) {
    const awards = earned(album);
    const pins = collection.filter(p => awards.has(p.id));
    for (const key of selected.keys()) if (!awards.has(key)) selected.delete(key);
    root.hidden = !pins.length;
    if (!pins.length) { root.replaceChildren(); return; }
    root.innerHTML = `<div class="medal-picker__title">我的徽章<span role="status"></span></div>
      <div class="medal-picker">${pins.map(pin => `<label><input type="checkbox" disabled>
        <img src="${pin.src}" alt="">${pin.name}</label>`).join('')}</div>`;
    const labels = [...root.querySelectorAll('label')];
    function update() {
      root.querySelector('span').textContent = `已选 ${selected.size} / 3`;
      labels.forEach((label, i) => {
        const box = label.querySelector('input');
        box.checked = selected.has(pins[i].id);
        box.disabled = !box.checked && (selected.size >= 3 || !label.querySelector('img').naturalWidth);
      });
    }
    labels.forEach((label, i) => {
      const box = label.querySelector('input'), image = label.querySelector('img'), pin = pins[i];
      image.onload = () => { if (label.isConnected) update(); };
      box.onchange = () => {
        if (!box.checked) selected.delete(pin.id);
        else if (selected.size < 3 && image.naturalWidth) selected.set(pin.id, { image, name: pin.name });
        update();
        draw();
      };
    });
    update();
  }
  return { load, hide, names: () => [...selected.values()].map(p => p.name), images: () => [...selected.values()].map(p => p.image) };
}
