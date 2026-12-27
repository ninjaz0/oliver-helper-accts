// All three backgrounds are local drawings. Coordinates are export pixels.
export function drawCard(stats, style, invite, badges = []) {
  const { dates, number, unit, single, busiest, streak } = stats;
  const pins = badges.slice(0, 3);
  const withPins = pins.length > 0;
  const dividerY = withPins && !invite ? 1258 : 1131;
  const columns = [76, [634, 614, 635][style]];
  const canvas = document.createElement('canvas');
  canvas.width = 1080;
  canvas.height = 1440;
  const g = canvas.getContext('2d', { willReadFrequently: true });
  const tau = Math.PI * 2;

  // Stable grain and ridges even when the period or invite changes.
  let seed = 1421;
  const rnd = () => (seed = (Math.imul(1664525, seed) + 1013904223) >>> 0) / 4294967296;
  const grad = (y, h, ...cols) => {
    let f = g.createLinearGradient(0, y, 0, h);
    cols.forEach((col, i) => f.addColorStop(i / (cols.length - 1), col));
    return f;
  };
  function rect(x, y, w, h, color) {
    g.fillStyle = color;
    g.fillRect(x, y, w, h);
  }
  function circle(x, y, r, color) {
    g.fillStyle = color;
    g.beginPath();
    g.arc(x, y, r, 0, tau);
    g.fill();
  }
  function poly(a, color) {
    g.beginPath();
    for (let i = 0; i < a.length; i += 2) g.lineTo(a[i], a[i + 1]);
    g.closePath();
    g.fillStyle = color;
    g.fill();
  }
  function line(x, y, u, v, w, color) {
    g.strokeStyle = color;
    g.lineWidth = w;
    g.beginPath();
    g.moveTo(x, y);
    g.lineTo(u, v);
    g.stroke();
  }

  function font(size, weight, family = 'Helvetica Neue', spacing = 0) {
    g.font = weight + ' ' + size + 'px "' + family + '","PingFang SC","Microsoft YaHei",sans-serif';
    g.letterSpacing = spacing + 'px';
  }
  function text(s, x, y, z, color, weight = 600, align = 'left', family, spacing = 0, maxWidth = 1000) {
    font(z, weight, family, spacing);
    g.textAlign = align;
    g.fillStyle = color;
    g.fillText(s, x, y, maxWidth);
  }
  function header(ink, title, date) {
    const name = 'Codex 战报';
    text(name, title.x, title.y, title.size, ink, title.weight, 'left', title.family, title.spacing);
    // Use the actual font selected by the browser, including the Chinese
    // fallback. A week spanning New Year prints the year at both ends.
    const measured = g.measureText(name);
    const titleWidth = Math.max(measured.width, measured.actualBoundingBoxRight || 0);
    const available = Math.max(1, date.x - title.x - titleWidth - 32);
    let size = date.size;
    font(size, 500, undefined, date.spacing);
    while (size > 1 && g.measureText(dates).width > available) {
      font(--size, 500, undefined, date.spacing);
    }
    text(dates, date.x, date.y, size, ink, 500, 'right', undefined, date.spacing, available);
  }

  function noise(amp) {
    const d = g.getImageData(0, 0, 1080, 1440);
    for (let i = 0; i < d.data.length; i += 4) {
      const r = (rnd() + rnd() - 1) * amp;
      for (let j = 0; j < 3; j++) d.data[i + j] += r;
    }
    g.putImageData(d, 0, 0);
  }
  function spark(x, y, r, col) {
    poly(
      [
        x,
        y - r,
        x + r * 0.18,
        y - r * 0.18,
        x + r * 0.86,
        y,
        x + r * 0.18,
        y + r * 0.18,
        x,
        y + r,
        x - r * 0.18,
        y + r * 0.18,
        x - r * 0.86,
        y,
        x - r * 0.18,
        y - r * 0.18,
      ],
      col,
    );
  }

  function qr(matrix) {
    const side = matrix.length + 8; // Keep four white modules on every side.
    const scale = Math.floor(264 / side);
    const size = scale * side;
    const x = 875 - Math.floor(size / 2),
      y = 1276 - Math.floor(size / 2);
    rect(x, y, size, size, 'white');
    matrix.forEach((row, j) =>
      row.forEach((v, i) => {
        if (v) rect(x + (4 + i) * scale, y + (4 + j) * scale, scale, scale, 'black');
      }),
    );
  }
  function footer(ink, dim, dot, background) {
    const y = invite ? 1220 : 1352;
    circle(95, y - 15, 19, ink);
    circle(95, y - 15, 11, background);
    circle(133, y - 15, 8, dot);
    text('Oliver ACCTS', 160, y, 43, ink, 600, 'left', undefined, 0, 300);
    if (!invite) return;
    text('邀请码', 76, 1342, 39, dim, 500);
    text(invite.code, 221, 1343, 53, ink, 700, 'left', 'Menlo', 1, 480);
    qr(invite.matrix);
  }
  // One or two pins use the data columns. Three span the whole row.
  // Only the local collection supplies labels and images, in selection order.
  function drawBadges(ink) {
    if (!withPins) return;
    const size = pins.length === 3 ? 112 : 124;
    const labelSize = pins.length === 3 ? 36 : 40;
    const y = dividerY - 76;
    font(labelSize, 600);
    const widths = pins.map(({ name }) => Math.min(166, Math.ceil(g.measureText(name).width)));
    const gap = pins.length === 3 ? 14 : 20;
    const total = widths.reduce((sum, width) => sum + size + gap + width, 0);
    const space = (936 - total) / 2;
    let x = 72;
    g.save();
    g.textBaseline = 'middle';
    pins.forEach(({ image, name }, i) => {
      if (pins.length < 3) x = columns[i] - 4; // transparent edge around the gold rim
      g.drawImage(image, Math.round(x), y - size / 2, size, size);
      x += size + gap;
      text(name, Math.round(x), y, labelSize, ink, 600, 'left', undefined, 0, widths[i]);
      x += widths[i] + space;
    });
    g.restore();
  }

  function details(labelY, valueY, labelColor, ink, size, labelSize) {
    if (withPins) {
      labelY = dividerY - 246;
      valueY = dividerY - 172;
      labelSize = 36;
      size = 62;
    }
    if (single) {
      text(single, 540, (labelY + valueY) / 2 + 15, 48, ink, 500, 'center');
      return;
    }
    const x = streak ? columns[0] : 540,
      align = streak ? 'left' : 'center';
    text('最忙的一天', x, labelY, labelSize, labelColor, 500, align);
    text(busiest, x, valueY, size, ink, 600, align, undefined, 0, 510);
    if (streak) {
      text('最长连续使用', columns[1], labelY, labelSize, labelColor, 500);
      text(streak, columns[1], valueY, size, ink);
    }
  }
  function mountain() {
    const milk = '#fff6dc',
      white = '#fffdf5';
    rect(0, 0, 1080, 1440, grad(0, 850, '#10275d', '#2353a2', '#659adb', '#f3b5aa', '#ffaf61'));
    for (let i = 0; i < 155; i++) {
      let x = 1080 * rnd(),
        y = 470 * rnd();
      circle(x, y, rnd() * 1.9 + 0.4, '#fff8d7aa');
    }
    for (let [x, y, r] of [
      [946, 332, 14],
      [798, 203, 7],
      [155, 186, 10],
      [78, 400, 6],
      [920, 423, 5],
      [471, 135, 6],
    ])
      spark(x, y, r, milk);
    const tall = single && !withPins;
    const sx = tall ? 627 : 738,
      sy = tall ? 740 : 619;
    const halo = g.createRadialGradient(sx, sy, 110, sx, sy, 440);
    halo.addColorStop(0, '#ffda76cb');
    halo.addColorStop(1, '#ffb65b00');
    circle(sx, sy, 440, halo);
    circle(sx, sy, 151, grad(sy - 150, sy + 150, '#fffde2', '#ffdd89'));
    for (let i = 0; i < 45; i++) {
      let x = rnd() * 1400 - 180,
        y = rnd() * 182 + 490,
        w = rnd() * 315 + 24;
      poly([x, y, x + w, y - 4, x + w * 0.3, y + 1 + rnd() * 5], '#ffecb94d');
    }
    function jagged(coords, r = 8) {
      let row = [];
      function subdiv(x, y, u, v, m) {
        if (u - x <= 3) {
          row.push(x, y);
          return;
        }
        let t = (x + u) * 0.5,
          b = (y + v) * 0.5 + (rnd() - 0.5) * m;
        subdiv(x, y, t, b, m * 0.66);
        subdiv(t, b, u, v, m * 0.66);
      }
      for (let i = 0; i < coords.length - 2; i += 2) subdiv(...coords.slice(i, i + 4), r);
      return row.concat(coords.slice(-2));
    }
    function ridge(coords, fill, r) {
      const row = jagged(coords, r);
      poly([...row, 1080, 1440, 0, 1440], fill);
      return row;
    }
    if (tall) g.translate(0, 117);
    ridge(
      [0, 542, 122, 616, 220, 589, 364, 664, 522, 636, 676, 713, 874, 618, 931, 640, 1080, 557],
      grad(550, 755, '#be7987', '#ffd397'),
      39,
    );
    ridge(
      [0, 586, 113, 658, 159, 644, 260, 695, 420, 660, 609, 745, 796, 671, 834, 687, 1011, 603, 1080, 646],
      grad(581, 812, '#815d99', '#e79d8e'),
      36,
    );
    ridge(
      [0, 675, 254, 730, 345, 710, 480, 775, 638, 736, 712, 768, 901, 684, 1080, 635],
      grad(628, 882, '#575d99', '#c48296'),
      56,
    );
    const points = [
      0, 771, 151, 706, 211, 730, 304, 651, 368, 628, 454, 539, 488, 569, 510, 565, 568, 641, 607, 655, 642, 711, 741,
      758, 804, 818, 1080, 871,
    ];
    const rock = ridge(points, grad(539, 909, '#2c4389', '#24488f', '#6887bd'), 25);
    const top = rock.filter((v, i) => rock[i - (i % 2)] >= 454 && rock[i - (i % 2)] <= 756);
    poly([...top, 618, 740, 493, 671, 558, 756, 432, 671, 453, 608, 417, 630], '#ffb26e');
    poly([454, 539, ...top, 687, 742, 566, 670, 605, 719, 473, 597, 464, 642, 439, 606], '#ffe3b2');
    for (let i = 0; i < rock.length - 2; i += 2) {
      let x = rock[i],
        y = rock[i + 1];
      if (x < 160 || x > 770) continue;
      const k = x > 452 ? 1 : -1,
        d = rnd() * 106 + 32;
      poly(
        [x, y, x + k * d, y + d * 1.25, x + k * d * 0.42, y + d * 0.45, x + k * d * 0.8, y + d * 1.42],
        k < 0 ? ['#a9bdd970', '#567ab890', '#19346a99'][i % 3] : ['#d55e6270', '#ffe4b7bb', '#344a8738'][i % 3],
      );
    }
    for (let i = 0; i < 7; i++) {
      const x = 166 + rnd() * 172,
        y = 455 + rnd() * 58,
        w = 5 + rnd() * 8;
      line(x - w, y - 5, x, y, 2.5, '#273c70');
      line(x, y, x + w, y - 4, 2.5, '#273c70');
    }
    line(454, 541, 454, 448, 5, '#192d61');
    poly([456, 450, 485, 446, 516, 454, 546, 450, 529, 472, 548, 492, 514, 496, 486, 487, 456, 490], '#f83929');
    poly([485, 446, 486, 487, 514, 496, 506, 483], '#c62231');
    ridge(
      [0, 723, 87, 747, 200, 779, 389, 849, 523, 793, 658, 816, 860, 740, 1028, 710, 1080, 728],
      grad(712, 952, '#293c79', '#434e8d'),
      19,
    );
    function forest(coords, col, scale) {
      let a = ridge(coords, col, 16);
      for (let i = 0; i < a.length - 2; i += 2) {
        let x = a[i],
          y = a[i + 1] + 4,
          h = (rnd() * 0.9 + 0.12) * scale * (0.35 + Math.abs(x - 540) / 565);
        poly([x - h * 0.14, y, x, y - h, x + h * 0.14, y], col);
        for (let j = 1; j < 6; j++) {
          let v = y - h + (j * h) / 6;
          poly(
            [x, v - h * 0.18, x + h * 0.042 * j, v + h * 0.18, x, v + h * 0.092, x - h * 0.042 * j, v + h * 0.18],
            col,
          );
        }
      }
    }
    forest([0, 790, 190, 838, 427, 876, 661, 857, 841, 811, 1080, 784], '#1c316b', 65);
    forest([0, 847, 219, 885, 534, 925, 827, 897, 1080, 839], '#0c1c48', 114);
    if (tall) g.translate(0, -117);
    // Fade the forest into the footer before applying one continuous grain.
    if (withPins) rect(0, 725, 1080, 715, grad(725, dividerY - 278, '#0c1c4800', '#0c1c48'));
    noise(17);
    header(white, { x: 72, y: 115, size: 56, weight: 700 }, { x: 1008, y: 111, size: 39 });
    const z = single ? 200 : 256;
    font(78, 600);
    const unitWidth = g.measureText(unit).width;
    font(z, 700, undefined, -6);
    const width = Math.min(g.measureText(number).width, 932 - unitWidth - 32);
    const start = (1080 - width - unitWidth - 32) / 2;
    text(number, start, 373, z, white, 700, 'left', undefined, -6, width);
    text(unit, start + width + 30, 365, 78, white);
    if (tall) text(single, 540, invite ? 1090 : 1194, 48, white, 500, 'center');
    else details(987, 1091, '#b7d2ff', white, 73, 40);
    drawBadges(milk);
    const divider = tall && !invite ? 1264 : dividerY;
    line(76, divider, 1004, divider, 2, '#ffffff48');
    footer(white, '#b7d2ff', '#ff9962', '#0c1c48');
  }
  function poster() {
    const bg = '#f7f2e7',
      k = '#191918',
      red = '#ec3b1c';
    rect(0, 0, 1080, 1440, bg);
    header(k, { x: 68, y: 138, size: 85, weight: 800, spacing: -2 },
      { x: 1008, y: 132, size: 40, spacing: -0.6 });
    rect(72, 184, 936, 8, k);
    rect(72, 201, 936, 2, k);
    for (let j = 0; j < 48; j++) {
      let x = 54 + j * 21;
      for (let i = 0; i < 24; i++) {
        let y = 289 + i * 22,
          dist = Math.hypot(822 - x, 602 - y);
        if (x > 510) circle(x, y, Math.max(0, 4 * (1 - dist / 440)), red);
      }
    }

    // Long totals need the full spacing between digits and a little
    // clearance from the cursor. Only tighten the large display figures.
    const compact = number.length > 3;
    const width = compact ? 536 : 580;
    const spacing = compact ? 0 : -24;
    font(463, 900, undefined, spacing);
    const size = Math.min(463, (463 * width) / g.measureText(number).width);
    const y = 638 - (463 - size) * 0.35;
    text(number, compact ? 64 : 43, y, size, k, 900, 'left', undefined, spacing, width);
    text(unit, 78, 801, 120, k, 800, 'left', undefined, -4, 520);
    g.save();
    g.translate(834, 559);
    g.scale(0.9, 0.9);
    g.rotate(-0.25);
    let shape = [];
    for (let j = 0; j < 56; j++) {
      let a = (tau * j) / 56,
        r = j % 2 ? 169 : 240;
      shape.push(Math.cos(a) * r, Math.sin(a) * r);
    }
    poly(shape, red);
    g.rotate(0.25);
    let v = [-86, -124, 105, 14, 30, 25, 77, 118, 15, 148, -32, 54, -88, 106];
    poly(
      v.map((n) => n + 10),
      k,
    );
    poly(v, bg);
    g.strokeStyle = k;
    g.lineWidth = 9;
    g.stroke();
    g.restore();
    rect(72, withPins && invite ? 828 : 884, 936, 4, k);
    rect(72, withPins ? dividerY : 1110, 936, 4, k);

    details(961, 1060, k, red, 80, 42);
    noise(16);
    drawBadges(k);
    footer(k, k, red, bg);
  }

  // Five columns per digit. Punctuation is narrower to keep the number together.
  function pixelTotal(x, y, color) {
    const glyphs = {
      0: ['01110', '10001', '10011', '10101', '11001', '10001', '01110'],
      1: ['01100', '11100', '01100', '01100', '01100', '01100', '11111'],
      2: ['11110', '00001', '00001', '01110', '10000', '10000', '11111'],
      3: ['11110', '00001', '00001', '01110', '00001', '00001', '11110'],
      4: ['00010', '00110', '01010', '10010', '11111', '00010', '00010'],
      5: ['11111', '10000', '10000', '11110', '00001', '00001', '11110'],
      6: ['01110', '10000', '10000', '11110', '10001', '10001', '01110'],
      7: ['11111', '00001', '00010', '00100', '01000', '01000', '01000'],
      8: ['01110', '10001', '10001', '01110', '10001', '10001', '01110'],
      9: ['01110', '10001', '10001', '01111', '00001', '00001', '01110'],
      '.': ['0', '0', '0', '0', '0', '0', '1'],
      ',': ['00', '00', '00', '00', '00', '01', '10'],
    };
    const rows = Array.from({ length: 7 }, (_, row) => [...number].map((d) => glyphs[d][row]).join('0'));
    const scale = Math.min(22, Math.floor(545 / rows[0].length));
    const width = rows[0].length * scale;
    const unitSize = Math.min(113, (880 - width - 49) / 4.5);
    font(unitSize, 700, 'Menlo', -4);
    const unitWidth = Math.min(g.measureText(unit).width, 880 - width - 49);
    const left = Math.round((1080 - width - 49 - unitWidth) / 2);
    rows.forEach((row, j) => {
      [...row].forEach((bit, i) => {
        if (bit === '1') rect(x + left + i * scale, y + 852 + (j - 7) * scale, scale, scale, color);
      });
    });
    text(unit, x + left + width + 49, y + 852, unitSize, color, 700, 'left', 'Menlo', -4, unitWidth);
  }
  function arcade() {
    const k = '#17112d',
      w = '#fff9f0',
      green = '#c6fc68',
      pink = '#fc87ce',
      yellow = '#ffce50';
    rect(0, 0, 1080, 1440, k);
    rect(0, 0, 1080, 778, grad(0, 820, k, '#28175a', '#5839a7', '#c467c0'));
    for (let i = 0; i < 111; i++) {
      let x = 10 * Math.round(rnd() * 108),
        y = 192 + Math.floor(rnd() * 55) * 10;
      rect(x, y, 6, 6, '#ffffff55');
    }
    function cross(x, y, u, col) {
      rect(x - u, y - 3 * u, 2 * u, 6 * u, col);
      rect(x - 3 * u, y - u, 6 * u, 2 * u, col);
      rect(x - u, y - u, 2 * u, 2 * u, w);
    }
    function icon(x, y, sz, rows, map) {
      rows.forEach((row, j) => {
        [...row].forEach((n, i) => {
          if (map[n]) rect(x + i * sz, y + j * sz, sz, sz, map[n]);
        });
      });
    }
    let tiles = [
      '....kkkkkkkkkkkkk....',
      '....kwwwwwwwwwwyk....',
      'kkkkkyyyyyyyyyyokkkkk',
      'kwwwkwwyyyyyyyookyyyk',
      'kykkkwyyyyyyyyookkkok',
      'kyk.kwyyaayaayook.kok',
      'kyk.kwyyaayaayook.kok',
      'kyykkyyyyyyyyyookkook',
      '.kyykoyyyyyyyoookook.',
      '..kkkkyyyyyyyoookkk..',
      '......kooyyyooak.....',
      '.......kkoyookk......',
      '.........kyok........',
      '.........kwok........',
      '........kyyyok.......',
      '......kkkkkkkkk......',
      '......kpppppppk......',
      '.....kkpwwwwwpkk.....',
      '.....kaaaaaaaaak.....',
      '.....kkkkkkkkkkk.....',
    ];
    let palette = { k: '#211032', w: '#fff8c5', y: '#ffcf45', o: '#ff8d36', a: '#ab452e', p: '#ce67c2' };
    for (let i = 0; i < 3; i++) {
      let y = 561 + i * 75;
      for (let x = 0; x <= 1080; x += 16) {
        let h =
          16 *
          Math.round(
            (Math.sin(x * 0.017 + i * 1.32) * 41 +
              Math.sin(x * 0.039 + i * 3) * 19 +
              rnd() * 21 -
              Math.abs(x - 540) * 0.18) /
              16,
          );
        rect(x, y + h, 16, 802 - y - h, ['#743ba5', '#492782', '#2a1955'][i]);
      }
    }
    const shift = withPins && invite ? -62 : 0;
    g.save();
    g.translate(0, shift);
    for (let i = 0; i < 19; i++) {
      let u = i / 18;
      line(540 + (u - 0.5) * 1080, 682, 540 + (u - 0.5) * 2240, 874, 3, '#995bd8');
    }
    for (let y of [682, 698, 722, 757, 809, 878]) rect(0, y, 1080, 3, '#995bd8');
    if (withPins) rect(0, 682, 1080, 202, grad(682, 830, '#17112d70', k, k));
    else rect(0, 700, 1080, 180, grad(700, 872, '#17112d00', k, k));
    g.restore();
    if (withPins && invite) icon(340, 230, 19, tiles, palette);
    else icon(330, 230, 20, tiles, palette);
    for (let [x, y, z, col] of [
      [272, 297, 10, green],
      [836, 396, 11, yellow],
      [308, 524, 7, pink],
      [926, 266, 6, pink],
      [159, 437, 5, w],
      [784, 557, 7, green],
      [467, 198, 5, yellow],
    ])
      cross(x, y, z, col);
    for (let [x, y] of [
      [98, 282],
      [848, 515],
    ])
      icon(x, y, 9, ['..wwww..', '.wyyypk.', 'wyyyyypk', 'kyyyyypk', '.kyyypk.', '..kypk..', '...kk...'], {
        w,
        y: '#86f8ec',
        p: '#32a5d5',
        k: '#28215b',
      });
    header(w, { x: 68, y: 119, size: 62, weight: 700, family: 'Menlo', spacing: -2 },
      { x: 1010, y: 115, size: 39 });
    rect(73, 160, 934, 4, '#8461bb');

    pixelTotal(9, shift + 13, '#61339a');
    pixelTotal(0, shift, green);
    details(976, 1078, '#c4b5ef', w, 76, 43);
    drawBadges('#fff1bc');
    for (let x = 78; x < 1000; x += 32) rect(x, dividerY, 18, 4, '#8461bb');
    footer(w, '#c4b5ef', green, k);
  }
  [mountain, poster, arcade][style]();
  return canvas;
}
