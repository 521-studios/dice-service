'use strict';
// The public fairness page: reads /api/dice/fairness and its history and
// draws them. No dependencies. Every value from the API goes into the page as
// text (textContent or a text node), never as HTML.

const SOURCES = {
  quantum: ['Quantum', "Numbers from the Australian National University's quantum source, each used once."],
  csprng: ['CSPRNG', "The server's cryptographic generator, used when the quantum pool runs dry."],
  'pixels-521': ['Physical dice, 521 apps', "Bluetooth dice read by a 521 app. Self-reported: we can't check them."],
  'pixels-api': ['Physical dice, other apps', "Bluetooth dice reported by another app. Self-reported: we can't check them."],
};
const ALARM = 1e-6; // the job's alarm line
const LOG_FLOOR = 1e-12; // p-values below this sit on the chart's floor
const COLOR = { a: '#338ced', b: '#e76624', bad: '#dc3c3d', surface: '#191919' };
const SVG_TAGS = new Set(['svg', 'g', 'line', 'rect', 'circle', 'path', 'text']);
const SUP = { '-': '⁻', 0: '⁰', 1: '¹', 2: '²', 3: '³', 4: '⁴', 5: '⁵', 6: '⁶', 7: '⁷', 8: '⁸', 9: '⁹' };

const $ = (id) => document.getElementById(id);
const num = (n) => n.toLocaleString('en-US');
const pow10 = (e) => (e === 0 ? '1' : '10' + [...String(e)].map((c) => SUP[c]).join(''));
const pct = (x) => '±' + (x < 10 ? x.toFixed(1) : num(Math.round(x))) + '%';
const day = (d) => new Date(d + 'T00:00:00Z').toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' });

function fmtP(p) {
  if (p == null) return '—';
  if (p === 0) return '< 10⁻³⁰⁸'; // underflowed: smaller than a double holds
  if (p >= 0.001) return p.toFixed(3);
  const [m, e] = p.toExponential(1).split('e');
  return m + ' × ' + pow10(Number(e));
}

function el(tag, attrs = {}, ...kids) {
  const e = SVG_TAGS.has(tag) ? document.createElementNS('http://www.w3.org/2000/svg', tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v == null) continue;
    if (k === 'text') e.textContent = v;
    else if (k === 'bg') e.style.background = v; // CSSOM: the CSP allows no style attributes
    else e.setAttribute(k, v);
  }
  for (const k of kids) if (k != null) e.append(k);
  return e;
}

// niceTicks returns round values from lo to hi, about count of them.
function niceTicks(lo, hi, count) {
  const raw = (hi - lo) / count;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((s) => s >= raw);
  const out = [];
  for (let v = Math.ceil(lo / step) * step; v <= hi + step / 1e6; v += step) out.push(Math.round(v / step) * step);
  return out;
}

let snap, hist, die, lastWidth;

async function get(url) {
  const failed = new Error("We couldn't load the results. Try again in a few minutes.");
  const r = await fetch(url).catch(() => { throw failed; });
  if (r.status === 404) throw new Error('No results are published yet. The tests run each night at 00:30 UTC.');
  if (!r.ok) throw failed;
  return r.json().catch(() => { throw failed; });
}

async function load() {
  try {
    [snap, hist] = await Promise.all([get('/api/dice/fairness'), get('/api/dice/fairness/history')]);
  } catch (e) {
    $('status').textContent = e.message;
    return;
  }
  hist = hist.days;
  $('asof').textContent = `Results through ${day(snap.date)} (UTC). Updated every night at 00:30 UTC.`;
  const sizes = [...new Set(snap.dice.map((d) => d.sides))].sort((a, b) => a - b);
  if (!sizes.length) {
    $('status').textContent = 'No dice have been rolled yet.';
    return;
  }
  const want = Number(location.hash.slice(2));
  die = sizes.includes(want) ? want : sizes.includes(20) ? 20 : sizes[0];
  for (const s of sizes) {
    const input = el('input', { type: 'radio', name: 'die', value: s, id: 'die' + s });
    input.checked = s === die;
    input.addEventListener('change', () => {
      die = s;
      history.replaceState(null, '', '#d' + s);
      render();
    });
    $('dice').append(el('label', { for: 'die' + s }, input, el('span', { text: 'd' + s })));
  }
  downloads();
  render();
  let t;
  addEventListener('resize', () => {
    clearTimeout(t);
    t = setTimeout(() => innerWidth !== lastWidth && render(), 150);
  });
}

function render() {
  lastWidth = innerWidth;
  hideTip();
  const order = Object.keys(SOURCES);
  const rank = (s) => (order.includes(s) ? order.indexOf(s) : order.length);
  const rows = snap.dice.filter((d) => d.sides === die).sort((a, b) => rank(a.source) - rank(b.source) || a.source.localeCompare(b.source));
  const draws = [];
  $('panels').replaceChildren(...rows.map((d) => panel(d, draws)));
  for (const f of draws) f(); // charts measure their width, so they draw once in the page
}

function panel(d, draws) {
  const [name, about] = SOURCES[d.source] || [d.source, ''];
  const c = d.cumulative;
  const t = c.tests;
  const seq = d.sequences;
  const st = seq && seq.tests;
  const physical = d.source.startsWith('pixels');
  // The job's alarm rule (alarms in daily.go), applied to every source.
  const failed =
    (t && (t.chi_squared.p < ALARM || t.ks.p < ALARM)) ||
    (st && (st.runs_p < ALARM || Math.min(...st.autocorrelation_p) < ALARM));
  const [cls, icon, verdict] = failed
    ? ['bad', '✕', 'Fails the fairness tests']
    : !t
      ? ['wait', '…', 'Not enough rolls to test yet']
      : ['ok', '✓', 'Consistent with a fair die'];

  const p = el('article', { class: 'panel', 'aria-labelledby': `h-${d.source}` },
    el('header', {},
      el('h2', { id: `h-${d.source}`, text: name }),
      el('span', { class: `badge ${cls}` }, el('i', { 'aria-hidden': 'true', text: icon }), verdict),
      el('p', { class: 'sub', text: about })));

  p.append(el('div', { class: 'tiles' },
    tile('Rolls counted', num(c.n), `${num(d.day.n)} on ${day(snap.date)}`),
    t && failedCounts(t)
      ? tile('Fair to within', '—', "doesn't apply: it fails the tests")
      : tile('Fair to within', t ? pct(t.fair_within_pct) : '—', `of 1 in ${num(d.sides)} per face, at 5σ`),
    pTile('Chi-squared p', t && t.chi_squared.p),
    pTile('KS p', t && t.ks.p)));

  if (!t) {
    p.append(el('p', { class: 'note', text: `Testing starts at ${num(5 * d.sides)} rolls, five per face. So far: ${num(c.n)}.` }));
  } else {
    if (failed && physical) {
      p.append(el('p', { class: 'note', text: "A physical die can really be biased, and this one may be. Physical dice are self-reported, so they don't count toward our alarm." }));
    }
    p.append(facesFigure(d, draws));
    const rows = hist.filter((h) => h.die === d.die && h.source === d.source);
    const prec = rows.filter((h) => h.fair_within_pct != null);
    if (prec.length > 1 && !failedCounts(t)) p.append(precisionFigure(prec, draws)); // a precision of fairness, moot once it fails
    const tested = rows.filter((h) => h.chi_squared_p != null);
    if (tested.length > 1) p.append(pFigure(tested, draws));
  }
  if (seq) p.append(orderTests(seq));
  p.append(countsTable(d));
  return p;
}

function tile(label, value, note, title) {
  return el('div', { class: 'tile' }, el('div', { class: 'label', text: label }), el('div', { class: 'value', text: value, title }), el('div', { class: 'note', text: note }));
}

// pTile shows a p-value; below the alarm it reads "< 10⁻⁶", exact on hover.
function pTile(label, p) {
  if (p == null || p === false) return tile(label, '—', 'alarm below 10⁻⁶');
  return p < ALARM ? tile(label, '< 10⁻⁶', 'below the alarm', `p = ${fmtP(p)}`) : tile(label, fmtP(p), 'alarm below 10⁻⁶');
}

function figure(title, about, draws, opts, legend) {
  const box = el('div', { class: 'chart' });
  draws.push(() => chart(box, opts));
  return el('figure', {}, el('figcaption', {}, el('h3', { text: title }), el('p', { text: about })), legend || null, box);
}

function facesFigure(d, draws) {
  const c = d.cumulative;
  const q = 1 / d.sides;
  const dev = c.faces.map((f) => ((f / c.n - q) / q) * 100);
  // The job's exact 5σ count band (older snapshots: the normal ±fair_within_pct).
  const w = c.tests.fair_within_pct;
  const b = c.tests.band_5sigma;
  const band = b ? b.map((k) => ((k / c.n - q) / q) * 100) : [-w, w];
  const m = Math.max(-band[0], band[1], ...dev.map(Math.abs)) * 1.15;
  const flagged = new Set(c.tests.outside_5sigma || []);
  const ticks = niceTicks(-m, m, 4);
  const faces = [...flagged];
  const said = faces.slice(0, 3).map((f) => `Face ${f} came up ${(c.faces[f - 1] / (c.n * q)).toFixed(1)}× as often as a fair die would.`);
  if (faces.length > 3) said.push(`${faces.length - 3} more faces are outside the band.`);
  if (faces.length && !failedCounts(c.tests)) {
    said.push('A fair die very rarely puts a face out there, so watch this face. The verdict rests on the tests above.');
  }
  return figure('How far each face is from fair',
    `Each face's share of the rolls, against an exactly fair 1 in ${num(d.sides)}. A face inside the shaded band passes the 5σ test.`,
    draws, {
      n: d.sides, dots: true, h: 220,
      min: -m, max: m, ticks, fmtY: (v) => (v > 0 ? '+' : '') + num(Math.round(v * 10) / 10) + '%',
      band, zero: true,
      xLabel: (i) => String(i + 1),
      series: [{ name: 'Faces', color: COLOR.a, v: dev, flag: (i) => flagged.has(i + 1) }],
      title: `Deviation from fair for each face of the ${d.die}, with the 5σ band.` +
        (flagged.size ? ` Outside the band: face ${[...flagged].join(', ')}.` : ' Every face is inside the band.'),
      tip: (i) => ({
        head: `Face ${i + 1}${flagged.has(i + 1) ? ' · outside 5σ' : ''}`,
        rows: [
          [null, num(c.faces[i]) + ' rolls', `fair: ${num(Math.round(c.n * q))}`],
          [null, (dev[i] > 0 ? '+' : '') + dev[i].toFixed(1) + '%', 'from fair'],
        ],
      }),
    }, said.length ? el('p', { class: 'finding', text: said.join(' ') }) : null);
}

const failedCounts = (t) => t.chi_squared.p < ALARM || t.ks.p < ALARM;

function precisionFigure(rows, draws) {
  const v = rows.map((r) => r.fair_within_pct);
  const max = Math.max(...v) * 1.1;
  return figure('Fair to within, over time',
    'How precisely each face is shown to be fair (5σ). It narrows as rolls add up.',
    draws, {
      n: rows.length, min: 0, max, ticks: niceTicks(0, max, 4), fmtY: (y) => (y ? '±' : '') + num(y) + '%',
      xLabel: (i) => day(rows[i].date), endLabel: (s, i) => pct(s.v[i]),
      series: [{ name: 'Fair to within', color: COLOR.a, v }],
      title: `Precision over ${rows.length} days, from ${pct(v[0])} to ${pct(v[v.length - 1])}.`,
      tip: (i) => ({ head: day(rows[i].date), rows: [[null, pct(v[i]), `after ${num(rows[i].n)} rolls`]] }),
    });
}

function pFigure(rows, draws) {
  const chi = rows.map((r) => r.chi_squared_p);
  const ks = rows.map((r) => r.ks_p);
  const low = Math.max(LOG_FLOOR, Math.min(ALARM / 10, ...chi, ...ks));
  const bottom = Math.floor(Math.log10(low));
  const every = bottom < -8 ? 3 : 2;
  const ticks = [];
  for (let e = 0; e >= bottom; e -= every) ticks.push(10 ** e);
  const series = [{ name: 'Chi-squared', color: COLOR.a, v: chi }, { name: 'Kolmogorov–Smirnov', color: COLOR.b, v: ks }];
  const legend = el('div', { class: 'legend' }, ...series.map((s) => el('span', {}, el('span', { class: 'key', bg: s.color }), s.name)));
  const floored = [...chi, ...ks].some((p) => p != null && p < LOG_FLOOR);
  return figure('Test p-values, over time',
    'Both tests on all rolls up to each day. A fair die wanders anywhere above the alarm line.' +
      (floored ? ` Values below ${pow10(Math.log10(LOG_FLOOR))} are drawn on the bottom line; hover for the exact p.` : ''),
    draws, {
      n: rows.length, log: true, min: 10 ** bottom, max: 1, ticks, fmtY: (y) => pow10(Math.round(Math.log10(y))),
      refs: [{ y: ALARM, label: 'alarm: 1 in a million' }],
      xLabel: (i) => day(rows[i].date),
      series,
      title: `Chi-squared and Kolmogorov–Smirnov p-values over ${rows.length} days. Latest: ${fmtP(chi[chi.length - 1])} and ${fmtP(ks[ks.length - 1])}.`,
      tip: (i) => ({ head: day(rows[i].date), rows: series.map((s) => [s.color, fmtP(s.v[i]), s.name]) }),
    }, legend);
}

function orderTests(seq) {
  const box = el('div', { class: 'order' },
    el('h3', { text: `Order tests, ${day(snap.date)}` }),
    el('p', { text: `${num(seq.faces)} rolls in the order they came, from ${num(seq.streams)} server stream${seq.streams === 1 ? '' : 's'}` +
      (seq.short_streams ? `, ${num(seq.short_streams)} too short to test (under 100 rolls).` : '.') }));
  const t = seq.tests;
  if (!t) return box;
  let worst = 0;
  t.autocorrelation_p.forEach((p, i) => { if (p < t.autocorrelation_p[worst]) worst = i; });
  box.append(el('dl', {},
    el('dt', { text: 'Runs test p' }), el('dd', { text: fmtP(t.runs_p) }),
    el('dt', { text: 'Correlation, lags 1–20' }),
    el('dd', { text: `lowest of the 20: p ${fmtP(t.autocorrelation_p[worst])}, at lag ${worst + 1}` })));
  return box;
}

function countsTable(d) {
  const c = d.cumulative;
  const fair = c.n / d.sides;
  const body = el('tbody', {}, ...c.faces.map((f, i) => el('tr', {},
    el('td', { text: String(i + 1) }),
    el('td', { text: num(f) }),
    el('td', { text: num(d.day.faces[i]) }),
    el('td', { text: fair ? ((f / fair - 1) * 100).toFixed(1) + '%' : '—' }))));
  return el('details', {},
    el('summary', { text: `All ${num(d.sides)} face counts` }),
    el('div', { class: 'tablewrap' }, el('table', {},
      el('thead', {}, el('tr', {}, ...['Face', 'All rolls', day(snap.date), 'From fair'].map((h) => el('th', { scope: 'col', text: h })))),
      body)));
}

function downloads() {
  const ul = $('downloads');
  const link = (href, text, kind) => el('li', {}, el('a', { href, text }), ` (${kind})`);
  ul.append(
    link('/api/dice/fairness', 'Latest results', 'JSON'),
    link('/api/dice/fairness/history', "Every day's results", 'JSON'),
    link(`/api/dice/fairness/export/${snap.date}/counts.csv`, `Face counts rolled on ${day(snap.date)}`, 'CSV'));
  const seqs = snap.dice.filter((d) => d.sequences);
  if (seqs.length) {
    ul.append(el('li', {}, el('details', {},
      el('summary', { text: `Roll order on ${day(snap.date)} (${seqs.length} files)` }),
      el('ul', {}, ...seqs.map((d) => link(`/api/dice/fairness/export/${snap.date}/sequences/${d.die}-${d.source}.bin.gz`, `${d.die}, ${(SOURCES[d.source] || [d.source])[0]}`, 'gzip'))))));
  }
}

// chart draws a line or dot chart into box at its current width. Hover,
// touch and the arrow keys (once focused) move a readout; the counts table
// and the tiles carry the same numbers without it.
function chart(box, o) {
  const W = Math.max(box.clientWidth, 240);
  const H = o.h || 180;
  const L = 52;
  const R = o.endLabel ? 60 : 12;
  const T = 12;
  const B = 24;
  const pw = W - L - R;
  const ph = H - T - B;
  const X = (i) => L + (o.dots ? ((i + 0.5) * pw) / o.n : o.n === 1 ? pw / 2 : (i * pw) / (o.n - 1));
  const tr = o.log ? Math.log10 : (v) => v;
  const lo = tr(o.min);
  const hi = tr(o.max);
  const Y = (v) => T + ph - ((Math.min(Math.max(tr(v), lo), hi) - lo) / (hi - lo)) * ph;
  const svg = el('svg', { width: W, height: H, viewBox: `0 0 ${W} ${H}`, role: 'img', tabindex: 0, 'aria-label': o.title });

  if (o.band) {
    svg.append(el('rect', { class: 'band', x: L, width: pw, y: Y(o.band[1]), height: Y(o.band[0]) - Y(o.band[1]) }));
  }
  for (const v of o.ticks) {
    svg.append(el('line', { class: v === 0 && o.zero ? 'zero' : 'grid', x1: L, x2: L + pw, y1: Y(v), y2: Y(v) }));
    svg.append(el('text', { class: 'ytick', x: L - 8, y: Y(v), text: o.fmtY(v) }));
  }
  for (const r of o.refs || []) {
    svg.append(el('line', { class: 'ref', x1: L, x2: L + pw, y1: Y(r.y), y2: Y(r.y) }));
    svg.append(el('text', { class: 'reflabel', x: L + pw, y: Y(r.y) - 5, text: r.label }));
  }
  const fit = Math.max(1, Math.floor(pw / (o.dots && o.n <= 20 ? 22 : 64)));
  let xs;
  if (o.dots) {
    // Faces: 1, then round multiples (1, 25, 50, 75, 100).
    const step = o.n <= fit ? 1 : [5, 10, 20, 25, 50, 100, 200, 250, 500].find((s) => o.n / s <= fit / 2) || 1000;
    xs = [0];
    for (let f = step; f <= o.n; f += step) if (f - 1 >= step / 2) xs.push(f - 1);
  } else {
    const step = Math.ceil(o.n / fit);
    xs = [];
    for (let i = 0; i < o.n; i += step) xs.push(i);
    if (o.n - 1 - xs[xs.length - 1] >= step * 0.75) xs.push(o.n - 1);
  }
  for (const i of xs) svg.append(el('text', { class: 'xtick', x: X(i), y: H - 6, text: o.xLabel(i) }));

  for (const s of o.series) {
    if (o.dots) {
      const r = o.n > 100 ? 2 : 4;
      const g = el('g', {});
      s.v.forEach((v, i) => {
        const color = s.flag(i) ? COLOR.bad : s.color;
        if (o.n <= 60) g.append(el('line', { x1: X(i), x2: X(i), y1: Y(0), y2: Y(v), stroke: color, 'stroke-width': 2 }));
        g.append(el('circle', { cx: X(i), cy: Y(v), r, fill: color, stroke: COLOR.surface, 'stroke-width': o.n > 100 ? 0 : 2 }));
      });
      svg.append(g);
      s.v.forEach((v, i) => {
        if (s.flag(i)) svg.append(el('text', { class: 'endlabel', x: X(i) + 8, y: Y(v), text: `face ${i + 1}` }));
      });
      continue;
    }
    let d = '';
    let pen = false;
    s.v.forEach((v, i) => {
      if (v == null) { pen = false; return; }
      d += `${pen ? 'L' : 'M'}${X(i).toFixed(1)},${Y(v).toFixed(1)}`;
      pen = true;
    });
    svg.append(el('path', { d, fill: 'none', stroke: s.color, 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round' }));
    const i = s.v.length - 1;
    if (s.v[i] != null) {
      svg.append(el('circle', { cx: X(i), cy: Y(s.v[i]), r: 4, fill: s.color, stroke: COLOR.surface, 'stroke-width': 2 }));
      if (o.endLabel) svg.append(el('text', { class: 'endlabel', x: X(i) + 8, y: Y(s.v[i]), text: o.endLabel(s, i) }));
    }
  }

  const cross = el('line', { class: 'cross', y1: T, y2: T + ph, visibility: 'hidden' });
  const marks = el('g', { 'pointer-events': 'none' });
  svg.append(cross, marks);
  let at = o.n - 1;
  const show = (i, px, py) => {
    at = i;
    cross.setAttribute('x1', X(i));
    cross.setAttribute('x2', X(i));
    cross.setAttribute('visibility', o.dots ? 'hidden' : 'visible');
    marks.replaceChildren(...o.series.filter((s) => s.v[i] != null).map((s) =>
      el('circle', { cx: X(i), cy: Y(s.v[i]), r: o.dots && o.n > 100 ? 4 : 6, fill: 'none', stroke: '#efefef', 'stroke-width': 2 })));
    const box = svg.getBoundingClientRect();
    showTip(o.tip(i), px ?? box.left + X(i), py ?? box.top + T);
  };
  const clear = () => {
    cross.setAttribute('visibility', 'hidden');
    marks.replaceChildren();
    hideTip();
  };
  const index = (clientX) => {
    const x = clientX - svg.getBoundingClientRect().left - L;
    const i = o.dots ? Math.floor((x / pw) * o.n) : Math.round((x / pw) * (o.n - 1));
    return Math.min(o.n - 1, Math.max(0, i));
  };
  svg.addEventListener('pointermove', (e) => show(index(e.clientX), e.clientX, e.clientY));
  svg.addEventListener('pointerdown', (e) => show(index(e.clientX), e.clientX, e.clientY));
  svg.addEventListener('pointerleave', clear);
  svg.addEventListener('focus', () => show(at));
  svg.addEventListener('blur', clear);
  svg.addEventListener('keydown', (e) => {
    const move = { ArrowLeft: -1, ArrowRight: 1, Home: -Infinity, End: Infinity }[e.key];
    if (e.key === 'Escape') return clear();
    if (move === undefined) return;
    e.preventDefault();
    show(Math.min(o.n - 1, Math.max(0, at + move)));
  });
  box.replaceChildren(svg);
}

function showTip(t, x, y) {
  const tip = $('tip');
  tip.replaceChildren(el('div', { class: 'head', text: t.head }), ...t.rows.map(([color, value, label]) =>
    el('div', { class: 'row' },
      color ? el('span', { class: 'key', bg: color }) : null,
      el('strong', { text: value }), el('span', { text: label }))));
  tip.hidden = false;
  const r = tip.getBoundingClientRect();
  tip.style.left = Math.max(8, Math.min(x + 14, innerWidth - r.width - 8)) + 'px';
  tip.style.top = Math.max(8, Math.min(y + 14, innerHeight - r.height - 8)) + 'px';
}

function hideTip() {
  $('tip').hidden = true;
}

load();
