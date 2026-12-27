// Render locally from the same icon as the shelf. No screenshot, profile,
// project, invitation or usage response is passed to this renderer.
export function poster(pin, icon, date) {
  const canvas = document.createElement('canvas');
  canvas.width = 1080;
  canvas.height = 1440;
  const g = canvas.getContext('2d');
  const gold = '#fff4cc', ink = '#fff', pine = pin.id === 'pine';
  const colors = pine ? ['#669977', '#20544c', '#0d3034', '#0a2226']
    : ['moon', 'planet', 'rabbit', 'balloons'].includes(pin.id) ? ['#7466b6', '#373570', '#161938', '#10162e']
    : ['dawn', 'camp', 'summit', 'flight'].includes(pin.id) ? ['#679cdf', '#214779', '#10244c', '#0b152e']
    : ['#76b698', '#206066', '#11343e', '#0c232f'];
  const bg = g.createRadialGradient(540, 548, 0, 540, 548, 1020);
  colors.forEach((color, i) => bg.addColorStop([0, .37, .72, 1][i], color));
  g.fillStyle = bg;
  g.fillRect(0, 0, 1080, 1440);
  function circle(x, y, r, color) {
    g.fillStyle = color;
    g.beginPath();
    g.arc(x, y, r, 0, 2 * Math.PI);
    g.fill();
  }
  function star(x, y, r) {
    g.beginPath();
    g.moveTo(x, y - r);
    for (const [a, b] of [[1, 0], [0, 1], [-1, 0], [0, -1]]) {
      g.quadraticCurveTo(x + (a + b) * r * .12, y + (b - a) * r * .12, x + a * r, y + b * r);
    }
    g.fillStyle = gold;
    g.fill();
  }
  function text(value, x, y, size, weight, align, color, width) {
    g.font = `${weight} ${size}px -apple-system, BlinkMacSystemFont, "PingFang SC", "Microsoft YaHei", sans-serif`;
    g.textAlign = align;
    g.fillStyle = color;
    g.fillText(value, x, y, width);
  }
  for (let i = 0; i < 202; i++) {
    circle(i * 667.49 % 1080, 153 + (i * i * 71.727 + i * 83.52) % 777, i % 4 * .55 + 1, '#ffefc592');
  }
  g.lineWidth = 2;
  g.strokeStyle = '#ffe0a777';
  g.beginPath();
  g.arc(540, 548, 366, 0, 2 * Math.PI);
  g.stroke();
  if (pine) {
    for (let i = 0; i < 100; i++) {
      const angle = i * Math.PI / 50;
      star(540 + 382 * Math.cos(angle), 548 + 382 * Math.sin(angle), 10);
    }
  } else {
    g.beginPath();
    g.ellipse(540, 548, 545, 175, -.47, 0, 2 * Math.PI);
    g.stroke();
    g.beginPath();
    g.setLineDash([3, 16]);
    g.arc(540, 548, 382, 0, 2 * Math.PI);
    g.stroke();
    g.setLineDash([]);
    for (const point of [[194,421,40],[901,635,32],[155,763,24],[835,273,18],[326,862,14],[949,324,16],[928,786,13],[126,554,12],[414,195,10],[774,863,12]]) star(...point);
  }
  g.save();
  g.shadowColor = '#06092188';
  g.shadowBlur = 20;
  g.shadowOffsetY = 20;
  circle(540, 548, 302, '#060921');
  g.restore();
  g.drawImage(icon, 212, 220, 656, 656);
  circle(93, 95, 17, ink);
  circle(93, 95, 10, colors[2]);
  circle(123, 95, 7, '#ffad64');
  text('Oliver ACCTS', 148, 109, 40, 600, 'left', ink, 414);
  text('成就徽章　' + String(pin.index + 1).padStart(2, '0') + ' / 12', 1006, 107, 35, 500, 'right', ink, 398);
  text(pin.name, 540, 1045, 114, 600, 'center', gold, 932);
  text(pin.quote, 540, 1150, 46, 500, 'center', ink, 932);
  g.fillStyle = '#ffffff50';
  g.fillRect(74, 1276, 932, 2);
  text(pin.goal, 74, 1359, 35, 500, 'left', ink, 480);
  text(date ? date.replaceAll('-', '.') + ' 点亮' : '已点亮', 1006, 1359, 35, 500, 'right', ink, 420);
  try { return canvas.toDataURL('image/png'); } finally { canvas.width = 0; }
}
