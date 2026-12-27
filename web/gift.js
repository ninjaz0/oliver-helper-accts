// Only the explicit handoff goes to registration or redemption. Fetching a
// preview or opening a letter never reserves the code.
import { api } from './api.js';
import { giftFrom } from './gifts.js';
import { art, cardInside, coverOf, greeting, segments } from './gift-card.js';
import { pressGuard, still, timing } from './motion.js';

const code = giftFrom(location.hash)?.code;
history.replaceState(null, '', '/gift/');
const main = document.querySelector('main');
const receive = () => location.replace('/#redeem=' + encodeURIComponent(code));
const brand = '<header class="parcel-brand"><img src="/favicon.svg" alt="">Oliver ACCTS</header>';
const primary = text => `<button class="btn btn--primary btn--block btn--lg">${text}</button>`;

function unavailable(taken) {
  main.innerHTML = brand + `<section class="parcel-end"><svg viewBox="0 0 168 132" width="164" aria-hidden="true">
    <g transform="rotate(-7 80 68)"><rect x="17" y="30" width="132" height="85" rx="7" fill="#c0cbde"/><path d="M18 108L73 66Q84 60 95 67L148 108Q148 115 140 115H24Q17 115 18 108" fill="#d2dcea"/><path d="M17 38Q17 30 24 30H142Q149 30 149 38L91 80Q83 86 75 80Z" fill="#f1f5fb"/></g>
    <circle cx="127" cy="91" r="24" fill="${taken ? '#5074b4' : '#838b99'}"/><path stroke="white" fill="none" stroke-width="3" d="${taken ? 'M116 91l7 7 15 -15' : 'M118 91h18'}"/></svg>
    <h1>${taken ? '这份礼物已兑换' : '这份礼物已失效'}</h1><p>${taken ? '如果是你收下的，可在账单里查看。' : '请联系送礼的人。'}</p></section>`;
}

function failed(err, retry) {
  if (err.code === 'gift_redeemed') return unavailable(true);
  if (['gift_returned', 'gift_disabled', 'gift_paused', 'gift_invalid'].includes(err.code)) return unavailable(false);
  main.innerHTML = brand + `<section class="parcel-end"><h1>没能打开贺卡</h1><p role="alert"></p>${primary('重试')}<button class="link-btn">直接去兑换</button></section>`;
  main.querySelector('p').textContent = err.status === 429 ? err.message : '请检查网络后重试。';
  main.querySelector('.btn').onclick = retry;
  main.querySelector('.link-btn').onclick = receive;
}

async function present() {
  main.innerHTML = brand + '<div class="is-late" role="status">载入中…</div>';
  try {
    const { status, cover } = await api.coverGift(code);
    if (status === 'taken' || status === 'gone') return unavailable(status === 'taken');
    if (!cover) return receive();
    main.innerHTML = brand + `<button class="wrapped" aria-label="拆开贺卡"><img src="${art(cover)}" alt="${coverOf(cover)[2]}"></button>${primary('拆开礼物')}`;
    const face = main.querySelector('.wrapped'), button = main.querySelector('.btn');
    face.onclick = button.onclick = async () => {
      face.disabled = button.disabled = true;
      button.dataset.busy = '';
      const timer = setTimeout(() => { button.textContent = '正在拆开…'; }, 300);
      try {
        const product = await api.lookGift(code);
        if (!product.card) return receive();
        openLetter(product);
      } catch (err) { failed(err, present); }
      finally { clearTimeout(timer); }
    };
  } catch (err) { failed(err, present); }
}

function openLetter(product) {
  const c = product.card;
  main.innerHTML = brand + `<div class="unwrap">${cardInside(c, product)}<img class="fold" src="${art(c.cover)}" alt="">
    <div class="glints" aria-hidden="true">${'<i>✦</i>'.repeat(8)}</div></div>${primary('收下')}
    <div class="parcel-tools"><button class="link-btn" id="save-card">保存贺卡</button>
    ${c.to || c.from || c.text ? '<button class="link-btn" id="report-card">投诉</button>' : ''}</div>`;
  const button = main.querySelector('.btn'), book = main.querySelector('.unwrap');
  const presses = pressGuard(button);
  button.focus({ preventScroll: true });
  main.querySelector('#save-card').onclick = () => saveCard(c);
  const report = main.querySelector('#report-card');
  if (report) report.onclick = () => reportCard(c, report);
  const animations = [];
  let finished = false;
  function finish() {
    if (finished) return;
    finished = true;
    for (const a of animations) a.cancel();
    book.onclick = null;
    button.textContent = '收下';
    presses.opened();
    button.onclick = e => { if (presses.deliberate(e)) receive(); };
  }
  if (still()) return finish();
  const fold = book.querySelector('.fold'), glints = book.querySelector('.glints');
  const run = timing(3, 'standard'), duration = run.duration;
  try {
    button.textContent = '跳过';
    button.onclick = book.onclick = finish;
    animations.push(book.animate([{ transform: 'rotate(-3deg)' }, { transform: 'rotate(0)' }], run));
    animations.push(fold.animate([{ transform: 'rotateY(0)', opacity: 1 }, { transform: 'rotateY(-94deg)', opacity: 1 }], {
      ...timing(3, 'exit'), delay: duration, duration: duration * 2, fill: 'backwards',
    }));
    for (const [i, star] of [...glints.children].entries()) {
      const angle = 2 * Math.PI * i / glints.children.length;
      const pos = scale => `translate(${Math.cos(angle) * 166 * scale}px,${Math.sin(angle) * 202 * scale}px) scale(${scale})`;
      animations.push(star.animate([{ transform: pos(.62), opacity: 0 }, { transform: pos(.92), opacity: 1 }, { transform: pos(1.08), opacity: 0 }],
        { ...run, delay: duration * 2.6, duration: duration * 2 }));
    }
    Promise.allSettled(animations.map(a => a.finished)).then(finish);
  } catch { finish(); }
}

function dialog(title, markup, action) {
  const el = document.createElement('dialog');
  el.className = 'modal parcel-modal';
  el.setAttribute('aria-label', title);
  el.innerHTML = `<div class="modal__head"><h2 class="modal__title">${title}</h2></div><div class="modal__body">${markup}<div class="form-error" role="alert"></div></div>
    <div class="modal__foot"><button class="btn">取消</button><button class="btn btn--primary">${action}</button></div>`;
  main.append(el);
  el.querySelector('.btn').onclick = () => el.close();
  el.onclose = () => el.remove();
  el.showModal();
  return el;
}

function reportCard(card, trigger) {
  const el = dialog('投诉贺卡', '<p>提交后，管理员可以查看这张贺卡。</p>', '提交投诉');
  const submit = el.querySelector('.btn--primary');
  submit.onclick = async () => {
    submit.disabled = true;
    try {
      await api.reportGiftCard(code, card);
      trigger.disabled = true;
      trigger.textContent = '已投诉';
      el.close();
    } catch (err) {
      el.querySelector('[role=alert]').textContent = err.message;
      submit.disabled = false;
    }
  };
}

// Draw only the selected text and local artwork. No page screenshot, link,
// account information or gift code is used to produce the file.
function paint(canvas, image, cover, lines) {
  const ctx = canvas.getContext('2d'), width = 1080;
  canvas.width = width;
  const rows = [];
  for (const [text, size] of lines) {
    ctx.font = `600 ${size}px "Songti SC", serif`;
    for (const paragraph of text.split('\n')) {
      let row = '';
      for (const ch of segments(paragraph)) {
        if (row && ctx.measureText(row + ch).width > 948) { rows.push([row, size]); row = ''; }
        row += ch;
      }
      rows.push([row, size]);
    }
  }
  canvas.height = Math.max(1440, 1180 + rows.length * 96);
  ctx.fillStyle = '#fff5de';
  ctx.fillRect(0, 0, width, canvas.height);
  // The covers share a 300 × 400 layout. Leave out the printed title and border.
  const x = image.naturalWidth / 300, top = image.naturalHeight / 400;
  ctx.drawImage(image, 17 * x, 104 * top, 266 * x, 226 * top, 0, 0, width, 918);
  ctx.fillRect(0, 917, width, 210);
  for (let i = 36; i < width; i += 72) {
    ctx.beginPath(); ctx.ellipse(i, 917, 36, 21, 0, 0, 2 * Math.PI); ctx.fill();
  }
  ctx.textAlign = 'center';
  ctx.fillStyle = '#702f27';
  let y = 952 + (canvas.height - 1100 - rows.length * 96) / 2;
  for (const [text, size] of rows) {
    ctx.font = `600 ${size}px "Songti SC", serif`;
    ctx.fillText(text, width / 2, y += 96, 960);
  }
  ctx.font = 'italic 52px Baskerville, serif';
  ctx.fillText(coverOf(cover)[3], width / 2, y + 116);
}

function saveCard(card) {
  const options = [['to', '称呼', card.to], ['text', '想说的话', card.text || greeting], ['from', '落款', card.from]].filter(x => x[2]);
  const el = dialog('保存贺卡', `<img data-sensitive class="parcel-image" alt="贺卡图片"><p class="save-hint" hidden role="status">也可以长按图片保存</p><div class="parcel-tools">${options.map(([key, label]) =>
    `<label class="checkbox-row"><input type="checkbox" name="${key}" ${key === 'text' ? 'checked' : ''}>${label}</label>`).join('')}</div>`, '保存图片');
  const canvas = document.createElement('canvas'), image = new Image();
  const preview = el.querySelector('.parcel-image'), save = el.querySelector('.btn--primary');
  const alert = el.querySelector('[role=alert]'), hint = el.querySelector('.save-hint');
  el.querySelector('.btn').textContent = '关闭';
  save.disabled = true;
  const draw = () => {
    const lines = options.filter(([key]) => el.querySelector('[name=' + key + ']').checked).map(([key, , text]) => [text, key === 'text' ? 60 : 48]);
    // Do not leave the previous image available if hiding a name fails.
    preview.removeAttribute('src');
    save.disabled = true;
    alert.textContent = '';
    try {
      paint(canvas, image, card.cover, lines);
      const png = canvas.toDataURL('image/png');
      if (!png.startsWith('data:image/png;base64,')) throw new Error();
      preview.src = png;
      save.disabled = false;
    } catch {
      alert.textContent = '图片生成失败，请重试。';
    }
  };
  image.onload = () => { draw(); el.onchange = draw; };
  image.onerror = () => { alert.textContent = '封面加载失败，请稍后重试。'; };
  image.src = art(card.cover);
  save.onclick = () => {
    // In-app browsers may ignore download. Keep the actual image available.
    if (navigator.maxTouchPoints > 0) hint.hidden = false;
    const a = document.createElement('a');
    a.href = preview.src;
    a.download = '贺卡.png';
    a.click();
  };
}

// Opening a second gift in the same tab only changes the fragment. Start
// a new document so a late response for the first gift cannot replace it.
window.addEventListener('hashchange', () => {
  if (location.hash) { main.replaceChildren(); location.reload(); }
});
if (code) present(); else location.replace('/');
window.addEventListener('pagehide', () => main.replaceChildren());
window.addEventListener('pageshow', e => { if (e.persisted && code) present(); });
