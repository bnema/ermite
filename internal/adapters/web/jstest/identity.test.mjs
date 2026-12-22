// Run with node --test 'internal/adapters/web/jstest/*.test.mjs'.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { El, el, installDom } from './dom.mjs';

const src = readFileSync(new URL('../static/js/ermite.js', import.meta.url), 'utf8');
const block = src.slice(src.indexOf('// Repository identity'));

// run executes the identity block on a page with a breadcrumb `crumb` and,
// when `rows` is given, a home list of repository rows named after it, shown
// in the stored `layout`.
function run({ crumb, rows, layout = 'grid' }) {
  const doc = installDom();
  const classes = new Set();
  doc.documentElement = { classList: { toggle: (name, on) => (on ? classes.add(name) : classes.delete(name)) } };
  doc.createElementNS = (namespace, tag) => Object.assign(new El(tag), { namespaceURI: namespace });
  const prependable = (node) => Object.assign(node, { prepend: (child) => node.nodes.unshift(child) });
  const row = (name) => {
    const link = prependable(el('a'));
    link.textContent = name;
    const li = el('li', { cls: 'repo' }, el('h2', { cls: 'repo-name' }, link));
    // dom.mjs has no descendant selectors: answer the ones decorate() asks.
    li.querySelector = (sel) => (sel === '.repo-name a' || sel === 'a' ? link : null);
    return li;
  };
  const link = crumb && prependable(el('a'));
  if (link) link.textContent = crumb;
  const list = rows && el('ul', { id: 'repo-rows' }, ...rows.map(row));
  const count = el('span', { cls: 'count' });
  const buttons = ['grid', 'list'].map((value) => {
    const button = el('button', { value });
    button.addEventListener = (type, fn) => { if (type === 'click') button.click = fn; };
    return button;
  });
  const picker = el('div', { cls: 'layout-switch' }, ...buttons);
  const saved = [];
  const found = { '.crumbs li:first-child a': link, '#repo-rows': list, '.layout-switch': picker, '.index-title .count': count };
  doc.querySelector = (sel) => found[sel] ?? null;
  globalThis.ermiteStore = { pref: () => ({ get: () => layout, set: (value) => saved.push(value) }) };
  let observe;
  globalThis.MutationObserver = class {
    constructor(fn) { this.fn = fn; }
    observe(target, options) {
      assert.equal(target, list);
      assert.equal(options.childList, true);
      observe = this.fn;
    }
  };
  new Function(block)();
  // swap appends a row as SSE does and runs the observer.
  const swap = (node) => {
    list.append(node);
    observe([{ addedNodes: [node] }]);
  };
  return { body: doc.body, link, list, row, swap, classes, buttons, saved };
}

const signatureOf = (name) => run({ crumb: name });
const svgOf = (holder) => holder.querySelector('a').nodes[0];
const drawing = (svg) => svg.children.map((p) => [...p.attrs.entries()].join(';')).join('|');
const angleOf = (path) => Number(path.getAttribute('transform').match(/rotate\((-?[\d.]+)\)/)[1]);

test('a name always draws the same signature and hue', () => {
  const a = signatureOf('ermite-runner');
  const b = signatureOf('  Ermite-Runner\n');
  const svg = a.link.nodes[0];
  assert.equal(drawing(svg), drawing(signatureOf('ermite-runner').link.nodes[0]));
  assert.equal(drawing(svg), drawing(b.link.nodes[0]));
  assert.equal(svg.getAttribute('class'), 'signature');
  assert.equal(svg.getAttribute('aria-hidden'), 'true');
  assert.equal(b.body.dataset.identity, 'ermite-runner');
  // The hue keeps its family and suffix rule.
  assert.equal(a.body.style.props['--hue'], 239);
  assert.equal(b.body.style.props['--hue'], 239);
  assert.equal(signatureOf('ermite').body.style.props['--hue'], 256);
});

test('names sharing a suffix draw different signatures', () => {
  const pairs = [['atlas-cli', 'beacon-cli'], ['ermite-actions', 'gh-actions'], ['purego-webp', 'puregotk-webp']];
  for (const [x, y] of pairs) assert.notEqual(drawing(signatureOf(x).link.nodes[0]), drawing(signatureOf(y).link.nodes[0]), `${x} / ${y}`);
});

test('signatures stay inside their ranges and use all of them', () => {
  const lobes = new Set();
  const counts = new Set();
  const spins = new Set();
  let zigzag = 0;
  let drifting = 0;
  for (let i = 0; i < 300; i++) {
    const paths = signatureOf('repo-' + i).link.nodes[0].children;
    counts.add(paths.length);
    paths.forEach((path, j) => {
      const points = path.getAttribute('d').match(/^M(.*)Z$/)[1].split('L');
      assert.equal(points.length, 144);
      for (const point of points) {
        assert.match(point, /^-?\d+\.\d\d -?\d+\.\d\d$/);
        assert.ok(point.split(' ').every((v) => Math.abs(Number(v)) <= 22), `point ${point} outside the box`);
      }
      const scale = Number(path.getAttribute('transform').match(/scale\(([\d.]+)\)$/)[1]);
      assert.ok(Number.isFinite(angleOf(path)));
      assert.ok(scale > 0.27 && scale <= 1);
      assert.equal(path.getAttribute('fill-opacity'), j === paths.length - 1 ? '0.75' : '0.062');
    });
    // The outer contour has one maximum per lobe.
    const radii = paths[0].getAttribute('d').slice(1, -1).split('L').map((p) => Math.hypot(...p.split(' ').map(Number)));
    lobes.add(radii.filter((r, k) => r > radii.at(k - 1) && r >= radii[(k + 1) % radii.length]).length);
    // Every motion turns the second contour the way the signature spins.
    spins.add(Math.sign(angleOf(paths[1]) - angleOf(paths[0])));
    if (angleOf(paths[2]) === angleOf(paths[0])) zigzag++;
    if (paths.at(-1).getAttribute('d') !== paths[0].getAttribute('d')) drifting++;
  }
  assert.deepEqual([...counts].sort(), [5, 6, 7, 8]);
  assert.deepEqual([...lobes].sort((a, b) => a - b), [3, 4, 5, 6, 7, 8, 9]);
  assert.deepEqual([...spins].sort(), [-1, 1]);
  assert.ok(zigzag > 30 && zigzag < 120, `${zigzag} zigzags`);
  assert.ok(drifting > 120 && drifting < 280, `${drifting} drifting signatures`);
});

test('the layout switch shows the stored layout, then applies and stores the choice', () => {
  const { classes, buttons, saved } = run({ rows: ['zut'], layout: 'list' });
  const [grid, list] = buttons;
  const pressed = () => buttons.map((b) => b.getAttribute('aria-pressed'));
  assert.ok(classes.has('repo-list'));
  assert.deepEqual(pressed(), ['false', 'true']);
  grid.click();
  assert.ok(!classes.has('repo-list'));
  assert.deepEqual(pressed(), ['true', 'false']);
  list.click();
  assert.ok(classes.has('repo-list'));
  assert.deepEqual(saved, ['grid', 'list']);
});

test('home rows get the signature of their breadcrumb, once, also after a swap', () => {
  const page = run({ crumb: 'neferwl', rows: ['neferwl', 'zut'] });
  const [first, second] = page.list.children;
  assert.equal(drawing(svgOf(first)), drawing(page.link.nodes[0]));
  assert.notEqual(drawing(svgOf(first)), drawing(svgOf(second)));
  assert.equal(first.dataset.identity, 'neferwl');

  const fresh = page.row('ermite');
  page.swap(fresh);
  assert.equal(drawing(svgOf(fresh)), drawing(signatureOf('ermite').link.nodes[0]));

  page.swap(first); // a row already drawn keeps its single signature
  assert.equal(first.querySelector('a').nodes.filter((n) => n.tagName === 'SVG').length, 1);
});
