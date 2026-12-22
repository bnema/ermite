// Tests of static/js/ermite.js's live block (window.ermiteLive): stream state,
// fragments, the shared refresh scheduler, and whole-page region refreshes.
// Only that block is evaluated: the rest needs a page. Run with
//   node --test 'internal/adapters/web/jstest/*.test.mjs'
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

const src = readFileSync(new URL('../static/js/ermite.js', import.meta.url), 'utf8');
const start = src.indexOf('window.ermiteLive = ');
const liveSource = src.slice(start, src.indexOf('// Repository identity', start));

function setup(t) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const hint = { dataset: { state: 'connecting' } };
  const listeners = {};
  globalThis.window = { addEventListener: (name, fn) => { (listeners[name] ||= []).push(fn); } };
  globalThis.document = { querySelector: (sel) => (sel === '.hint-live' ? hint : null), querySelectorAll: () => [] };
  new Function(liveSource)();
  return { live: globalThis.window.ermiteLive, hint, listeners };
}

function emit(listeners, name, event) {
  for (const fn of listeners[name] || []) fn(event);
}

test('the shared scheduler supports an injectable delay', async (t) => {
  const { live } = setup(t);
  let calls = 0;
  const r = live.refresher({ fetchPage: async () => { calls++; return 'page'; },
    apply(page) { assert.equal(page, 'page'); }, failed() { assert.fail('unexpected failure'); }, delay: () => 17 });
  r.request();
  t.mock.timers.tick(16);
  assert.equal(calls, 0);
  t.mock.timers.tick(1);
  await new Promise((r) => setImmediate(r));
  assert.equal(calls, 1);
});

test('signals ride a waiting timer while resume restarts it', async (t) => {
  const { live } = setup(t);
  let calls = 0;
  const r = live.refresher({ fetchPage: async () => { calls++; return 'page'; }, apply() {},
    failed() { assert.fail('unexpected failure'); }, delay: () => 100 });
  r.request();
  t.mock.timers.tick(60);
  r.request();
  t.mock.timers.tick(60);
  assert.equal(calls, 1, 'a later signal does not postpone the first timer');
  await new Promise((resolve) => setImmediate(resolve));
  r.request();
  t.mock.timers.tick(60);
  r.resume();
  t.mock.timers.tick(60);
  assert.equal(calls, 1, 'resume restarts the pending delay');
  t.mock.timers.tick(40);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 2);
});

test('staggered signals never postpone the first timer', async (t) => {
  const { live } = setup(t);
  let calls = 0;
  const r = live.refresher({ fetchPage: async () => { calls++; return 'page'; }, apply() {},
    failed() { assert.fail('unexpected failure'); }, delay: () => 100 });
  for (let i = 0; i < 5; i++) {
    r.request();
    t.mock.timers.tick(20);
  }
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 1, 'signals at 0, 20, 40, 60 and 80 ms share the first timer');
});

test('a stale fetch rejection is dropped until the action settles', async (t) => {
  const { live } = setup(t);
  let reject, failed = 0, applied = 0, calls = 0;
  const r = live.refresher({
    fetchPage: () => ++calls === 1 ? new Promise((_, no) => { reject = no; }) : Promise.resolve('fresh'),
    apply: () => applied++, failed: () => { failed++; return false; }, delay: () => 100,
  });
  const action = {};
  r.request();
  t.mock.timers.tick(100);
  r.actionStarted(action);
  reject(new Error('old 500'));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(failed, 0, 'the stale error does not trigger the fatal fallback');
  assert.equal(applied, 0);
  r.actionFinished(action);
  t.mock.timers.tick(100);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 2);
  assert.equal(applied, 1);
});

test('a stale apply rejection is dropped until the action settles', async (t) => {
  const { live } = setup(t);
  let failed = 0, reject;
  const r = live.refresher({
    fetchPage: async () => 'page',
    apply: () => new Promise((_, no) => { reject = no; }),
    failed: () => { failed++; return false; }, delay: () => 100,
  });
  const action = {};
  r.request();
  t.mock.timers.tick(100);
  await new Promise((resolve) => setImmediate(resolve));
  r.actionStarted(action);
  reject(new Error('old apply'));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(failed, 0);
  r.actionFinished(action);
});

test('a terminal failure clears dirty work but allows an explicit later request', async (t) => {
  const { live } = setup(t);
  let reject, failed = 0, calls = 0;
  const r = live.refresher({
    fetchPage: () => { calls++; return new Promise((_, no) => { reject = no; }); },
    failed: () => { failed++; return false; }, delay: () => 100,
  });
  r.request();
  t.mock.timers.tick(100);
  r.request();
  reject(new Error('404'));
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.tick(10000);
  assert.equal(calls, 1, 'the signal during the failed fetch does not cause another request');
  assert.equal(failed, 1);
  assert.equal(r.pending(), false);
  r.request();
  t.mock.timers.tick(100);
  assert.equal(calls, 2, 'terminal is not a permanent lock');
});

test('a terminal failure cancels a timer scheduled while it was in flight', async (t) => {
  const { live } = setup(t);
  let reject, calls = 0;
  const r = live.refresher({
    fetchPage: () => { calls++; return new Promise((_, no) => { reject = no; }); },
    apply() {}, failed: () => false, delay: () => 100,
  });
  r.request();
  t.mock.timers.tick(100);
  r.request(); // a signal during the fetch arms a trailing timer
  reject(new Error('404'));
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.tick(1000);
  assert.equal(calls, 1);
  assert.equal(r.pending(), false);
});

test('a retryable failure keeps retrying', async (t) => {
  const { live } = setup(t);
  let calls = 0;
  const r = live.refresher({
    fetchPage: async () => { if (++calls === 1) throw new Error('offline'); return 'page'; },
    apply() {}, failed: () => true, delay: () => 100,
  });
  r.request();
  t.mock.timers.tick(100);
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.tick(100);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 2);
});

test('a drop shorter than the delay says nothing', (t) => {
  const { live, hint } = setup(t);
  live.back();
  live.lost();
  t.mock.timers.tick(4000);
  live.back();
  t.mock.timers.tick(10000);
  assert.equal(hint.dataset.state, 'live');
});

test('a drop that lasts shows offline, once, until the stream is back', (t) => {
  const { live, hint } = setup(t);
  live.lost();
  t.mock.timers.tick(3000);
  live.lost(); // a second error does not restart the delay
  t.mock.timers.tick(2000);
  assert.equal(hint.dataset.state, 'offline');
  live.back();
  assert.equal(hint.dataset.state, 'live');
});

test('stream teardown handles the reader cancellation that hx-sse leaves uncaught', async (t) => {
  const { live, listeners } = setup(t);
  assert.equal(listeners.unhandledrejection, undefined, 'no global rejection filter');
  const abort = Object.assign(new Error('signal is aborted without reason'), { name: 'AbortError' });
  let cancelled = 0;
  const connection = { reader: { cancel: () => { cancelled++; return Promise.reject(abort); } } };
  emit(listeners, 'htmx:sse:after:connection', { target: { matches: () => true }, detail: { connection } });
  const escaped = [];
  const onRejection = (reason) => escaped.push(reason);
  process.on('unhandledRejection', onRejection);
  try {
    // remove stands for hx-sse's cleanup: r.reader?.cancel?.(), result ignored.
    await live.teardown(() => { connection.reader?.cancel?.(); });
    await new Promise((resolve) => setImmediate(resolve));
    await new Promise((resolve) => setImmediate(resolve));
  } finally {
    process.off('unhandledRejection', onRejection);
  }
  assert.equal(cancelled, 1, 'the real reader is still cancelled');
  assert.deepEqual(escaped, [], 'no AbortError escapes the teardown');
});

test('replacement stream URL carries the last connection id, including id-only events', (t) => {
  const { live, listeners } = setup(t);
  const connection = { lastEventId: 'boot-7' };
  emit(listeners, 'htmx:sse:after:connection', { target: { matches: () => true }, detail: { connection } });
  connection.lastEventId = 'boot-8'; // hx-sse updates this even for id-only events.
  const saved = globalThis.location;
  globalThis.location = { href: 'https://forge.test/demo/merge-requests/1' };
  const element = { url: '/-/events?topic=repo%3Ademo&head=new', getAttribute() { return this.url; },
    setAttribute(name, value) { assert.equal(name, 'hx-sse:connect'); this.url = value; } };
  try {
    live.resumeStream(element);
    const url = new URL(element.url, location.href);
    assert.equal(url.searchParams.get('after'), 'boot-8');
    assert.equal(url.searchParams.get('head'), 'new');
    assert.equal(url.searchParams.get('topic'), 'repo:demo');
  } finally { globalThis.location = saved; }
});

test('fresh home rows expire after a minute; later swaps still prepend and get a full minute', (t) => {
  const { live } = setup(t);
  let current = null, next = null;
  let prepends = 0;
  const rows = { dataset: { sort: 'activity', desc: 'true' }, prepend(el) {
    prepends++;
    current = el;
    el.parentElement = this;
  } };
  const fresh = () => {
    const attrs = new Set(['data-activity']);
    const pill = { removed: false, remove() { this.removed = true; } };
    return { id: 'repo-demo', pill, parentElement: rows,
      querySelectorAll: () => [],
      hasAttribute: (name) => attrs.has(name),
      removeAttribute: (name) => attrs.delete(name),
      querySelector: (sel) => sel === '.repo-activity' && !pill.removed ? pill : null,
      replaceWith(el) { current = el; el.parentElement = rows; },
    };
  };
  document.createElement = () => ({ set innerHTML(_) {}, content: { get children() { return [next]; } } });
  document.getElementById = (id) => id === 'repo-rows' ? rows : current;
  document.querySelectorAll = () => [];

  next = fresh();
  live.swap('first');
  const first = current;
  assert.equal(prepends, 1, 'a newly added repository is prepended');
  t.mock.timers.tick(30000);
  next = fresh();
  live.swap('second');
  const second = current;
  assert.equal(prepends, 2, 'later activity reorders the existing row');
  t.mock.timers.tick(30000);
  assert.equal(first.pill.removed, true);
  assert.equal(second.pill.removed, false, 'the old timer cannot remove the new badge');
  t.mock.timers.tick(29999);
  assert.equal(second.pill.removed, false);
  t.mock.timers.tick(1);
  assert.equal(second.pill.removed, true, 'removal also removes it from the accessibility tree');
  assert.equal(second.hasAttribute('data-activity'), false);
  next = fresh();
  live.swap('third');
  assert.equal(prepends, 3, 'activity still reorders after the previous badge expired');
  assert.equal(current.pill.removed, false);
  t.mock.timers.tick(60000);
  assert.equal(current.pill.removed, true);
});

test('the notice of an event caused by the page\'s own action is dropped', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const listeners = {};
  globalThis.window = { addEventListener: (name, fn) => { (listeners[name] ||= []).push(fn); } };
  const slot = { id: 'mr-notice', hasAttribute: (n) => n === 'data-slot', filled: 0,
    replaceChildren() { this.filled++; } };
  const notice = { id: 'mr-notice', childNodes: [], hasAttribute: () => false };
  globalThis.document = {
    querySelector: () => null,
    createElement: () => ({ set innerHTML(_) {}, content: { get children() { return [notice]; } } }),
    getElementById: (id) => (id === 'mr-notice' ? slot : null),
    querySelectorAll: () => [],
    activeElement: null,
  };
  new Function(liveSource)();
  const ermiteLive = globalThis.window.ermiteLive;
  const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
  const ev = { detail: { ctx: { sourceElement: form } } };

  emit(listeners, 'htmx:before:request', ev);
  ermiteLive.swap('during');
  assert.equal(slot.filled, 0, 'no notice while the action runs');
  emit(listeners, 'htmx:finally:request', ev);
  ermiteLive.swap('just after');
  assert.equal(slot.filled, 0, 'no notice for the event of the action just done');
  t.mock.timers.tick(3001);
  ermiteLive.swap('someone else');
  assert.equal(slot.filled, 1, 'a later change from elsewhere still shows');

  const other = { detail: { ctx: { sourceElement: { matches: () => false } } } };
  t.mock.timers.tick(10000);
  emit(listeners, 'htmx:before:request', other);
  ermiteLive.swap('unrelated request');
  assert.equal(slot.filled, 2, 'other htmx requests do not hide notices');
});

test('replaceRegion keeps the stream across a live swap and deletes other regions directly', async (t) => {
  const { live } = setup(t);
  const calls = [];
  const fresh = { querySelectorAll: () => [] };
  const marker = { replaceWith(n) { calls.push(['adopt', n]); } };
  const savedDoc = globalThis.document;
  globalThis.document = { createComment: () => marker, adoptNode: (n) => n };
  window.htmx = {
    swap: (o) => { calls.push(['delete', o.swap]); },
    process: (n) => { calls.push(['process', n]); },
  };
  live.resumeStream = (el) => { calls.push(['resume', el]); };
  live.teardown = async (remove) => { calls.push(['teardown']); await remove(); };
  const region = (isLive) => ({ before() {}, matches: (s) => isLive && s === '.hint-live' });
  try {
    await live.replaceRegion(region(true), fresh);
    assert.deepEqual(calls, [['resume', fresh], ['teardown'], ['delete', 'delete settle:0 transition:false'],
      ['adopt', fresh], ['process', fresh]]);
    calls.length = 0;
    await live.replaceRegion(region(false), fresh);
    assert.deepEqual(calls, [['delete', 'delete settle:0 transition:false'], ['adopt', fresh], ['process', fresh]]);
  } finally { globalThis.document = savedDoc; }
});

// A small page fake for refresh. It deliberately implements only the DOM
// surface the live block uses; htmx.swap is the seam that applies fresh HTML.
function refreshPage(t, { marked = true, responses = [] } = {}) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  t.mock.method(Math, 'random', () => 0);
  const names = ['window', 'document', 'location', 'fetch', 'DOMParser', 'getComputedStyle', 'AbortSignal'];
  const saved = Object.fromEntries(names.map((name) => [name, globalThis[name]]));
  t.after(() => {
    for (const [name, value] of Object.entries(saved)) {
      if (value === undefined) delete globalThis[name];
      else globalThis[name] = value;
    }
  });
  const listeners = {};
  const old = element('section', 'live', marked);
  const draft = element('textarea', 'draft');
  draft.value = 'unfinished';
  const work = element('div', '', false);
  work.className = 'work';
  const current = [old, draft, work];
  const swaps = [];
  const fetches = [];
  const reloads = [];
  const document = {
    title: 'Old title', activeElement: null, body: element('body'), scrollingElement: null,
    querySelectorAll(sel) {
      if (sel === '[id][data-live-region]') return current.filter((e) => e.id && e.live);
      if (sel === 'input[data-filter]' || sel === '[data-rows] > *') return [];
      return [];
    },
    querySelector(sel) {
      if (sel === '[data-rows] > [data-cursor]') return this.cursor || null;
      if (sel === '#main') return this.main || null;
      if (sel === '.work') return work;
      return null;
    },
    getElementById(id) { return current.find((e) => e.id === id) || null; },
  };
  globalThis.window = {
    addEventListener(name, fn) { (listeners[name] ||= []).push(fn); },
    htmx: {
      async swap(ctx) {
        swaps.push(ctx);
        if (ctx.swap.startsWith('outerMorph')) ctx.target.morphed = ctx.text;
        else if (ctx.swap.startsWith('delete')) ctx.target.removed = true;
      },
      process() {},
    },
    ermite: { hide() {} },
  };
  globalThis.document = document;
  globalThis.location = { href: 'https://forge.test/o/r/issues/1?x=1#comment', reload: () => reloads.push(1) };
  globalThis.fetch = async (url, options) => {
    fetches.push({ url, options });
    const next = responses.shift() || response('<html><head><title>New title</title></head><body></body></html>');
    if (next instanceof Error) throw next;
    return next;
  };
  globalThis.DOMParser = class {
    parseFromString(html) { return freshDocument(html); }
  };
  globalThis.getComputedStyle = () => ({ overflowY: 'visible' });
  document.adoptNode = (node) => node;
  new Function(liveSource)();
  return { live: window.ermiteLive, listeners, old, draft, work, current, swaps, fetches, reloads, document };
}

function element(tag, id = '', live = false) {
  const attrs = new Map();
  if (id) attrs.set('id', id);
  if (live) attrs.set('data-live-region', '');
  return {
    tagName: tag.toUpperCase(), id, live, parentElement: null, children: [], hidden: false,
    value: '', scrollTop: 0, scrollLeft: 0,
    classList: { toggle() {} },
    setAttribute(k, v) { attrs.set(k, String(v)); if (k === 'id') this.id = String(v); },
    getAttribute(k) { return attrs.get(k) ?? null; },
    hasAttribute(k) { return attrs.has(k); },
    removeAttribute(k) { attrs.delete(k); },
    toggleAttribute(k, on) { if (on) attrs.set(k, ''); else attrs.delete(k); },
    matches(sel) { return sel === '[data-live-region]' ? this.live : false; },
    closest() { return null; }, contains(node) { return node === this; },
    querySelector(sel) {
      if (sel === ':scope > aside.rail') return this.children.find((e) => e.tagName === 'ASIDE' && e.className.split(/\s+/).includes('rail')) || null;
      return null;
    },
    querySelectorAll() { return []; },
    append(child) { this.children.push(child); child.parentElement = this; },
    focus() { document.activeElement = this; },
    get outerHTML() {
      const at = [...attrs].map(([k, v]) => ` ${k}="${v}"`).join('');
      return `<${tag}${at}>${this.text || ''}</${tag}>`;
    },
  };
}

function response(body, { status = 200, redirected = false, retryAfter = null } = {}) {
  return { ok: status >= 200 && status < 300, status, redirected,
    headers: { get: (name) => name.toLowerCase() === 'retry-after' ? retryAfter : null },
    text: async () => body };
}

function freshDocument(html) {
  const title = /<title>(.*?)<\/title>/.exec(html)?.[1] || '';
  const regions = [...html.matchAll(/<(section|div|aside)\b([^>]*)\bid="([^"]+)"([^>]*)>([\s\S]*?)<\/\1>/g)].map((m) => {
    const el = element(m[1], m[3], /data-live-region/.test(m[2] + m[4]));
    el.text = m[5];
    el.className = /class="([^"]*)"/.exec(m[2] + m[4])?.[1] || '';
    el.attrs = m[2] + m[4];
    return el;
  });
  let rail = regions.find((e) => e.tagName === 'ASIDE' && e.className.includes('rail'));
  const railHTML = /<aside\b([^>]*)>([\s\S]*?)<\/aside>/.exec(html);
  if (!rail && railHTML && /class="[^"]*\brail\b/.test(railHTML[1])) {
    rail = element('aside');
    rail.className = 'rail';
    rail.text = railHTML[2];
  }
  return { title, getElementById: (id) => regions.find((e) => e.id === id) || null,
    querySelector: (sel) => sel === '.work > aside.rail' ? rail || null : null };
}

const pageHTML = (body = 'new', title = 'New title') =>
  `<html><head><title>${title}</title></head><body><section id="live" data-live-region>${body}</section></body></html>`;

test('refresh coalesces a burst and fetches the URL without its hash', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  p.live.refresh(); p.live.refresh(); p.live.refresh();
  t.mock.timers.tick(299);
  assert.equal(p.fetches.length, 0);
  t.mock.timers.tick(1);
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, 1);
  assert.equal(p.fetches[0].url, 'https://forge.test/o/r/issues/1?x=1');
  assert.equal(p.fetches[0].options.credentials, 'same-origin');
  assert.deepEqual(p.fetches[0].options.headers, { Accept: 'text/html', 'HX-Request': 'true' });
  assert.equal(p.swaps.length, 1);
  assert.equal(p.swaps[0].swap, 'outerMorph settle:0 transition:false');
  assert.equal(p.swaps[0].push, false);
  assert.equal(p.swaps[0].replace, false);
  assert.equal(p.swaps[0].transition, false);
  assert.equal(p.document.title, 'New title');
  assert.equal(p.draft.value, 'unfinished', 'content outside a region is untouched');
});

test('a signal during a fetch causes exactly one trailing fetch', async (t) => {
  let release;
  const pending = new Promise((r) => { release = r; });
  const p = refreshPage(t);
  globalThis.fetch = () => { p.fetches.push({}); return pending; };
  p.live.refresh();
  t.mock.timers.tick(300);
  p.live.refresh(); p.live.refresh();
  release(response(pageHTML()));
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, 1);
  globalThis.fetch = async () => { p.fetches.push({}); return response(pageHTML('second')); };
  t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, 2);
  t.mock.timers.tick(5000);
  assert.equal(p.fetches.length, 2);
});

test('an own action during a fetch invalidates the result and refreshes when it settles', async (t) => {
  let release;
  const pending = new Promise((r) => { release = r; });
  const p = refreshPage(t);
  let calls = 0;
  globalThis.fetch = () => { calls++; return calls === 1 ? pending : Promise.resolve(response(pageHTML('fresh'))); };
  const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
  const event = { detail: { ctx: { sourceElement: form } } };
  p.live.refresh(); t.mock.timers.tick(300);
  emit(p.listeners, 'htmx:before:request', event);
  release(response(pageHTML('stale')));
  await new Promise((r) => setImmediate(r));
  assert.equal(p.swaps.length, 0, 'the stale response is not applied');
  emit(p.listeners, 'htmx:finally:request', event);
  t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.equal(calls, 2, 'settling the action causes one fresh read');
  assert.equal(p.swaps.length, 1);
});

for (const [name, res] of [
  ['404', response('gone', { status: 404 })],
  ['redirect', response(pageHTML(), { redirected: true })],
]) test(`${name} falls back to reload`, async (t) => {
  const p = refreshPage(t, { responses: [res] });
  p.live.refresh(); t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
  assert.equal(p.swaps.length, 0);
});

test('a missing region falls back to reload', async (t) => {
  const p = refreshPage(t, { responses: [response('<html><head><title>Other</title></head><body></body></html>')] });
  p.live.refresh(); t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
  assert.equal(p.swaps.length, 0);
});

for (const tc of [
  { name: 'numeric Retry-After and a signal riding the wait', retryAfter: '2', delays: [2000] },
  { name: 'missing Retry-After uses bounded backoff', retryAfter: null, delays: [1000, 2000, 4000, 8000, 16000, 30000, 30000] },
  { name: 'invalid Retry-After uses bounded backoff', retryAfter: 'Wed, 21 Oct 2015 07:28:00 GMT', delays: [1000, 2000] },
]) test(`retry table: ${tc.name}`, async (t) => {
  const failures = tc.delays.map((_, i) => response('', { status: i % 2 ? 503 : 429, retryAfter: tc.retryAfter }));
  const p = refreshPage(t, { responses: [...failures, response(pageHTML())] });
  p.live.refresh();
  t.mock.timers.tick(300);
  for (let i = 0; i < tc.delays.length; i++) {
    await new Promise((r) => setImmediate(r));
    assert.equal(p.fetches.length, i + 1);
    assert.equal(p.reloads.length, 0);
    if (i === 0) p.live.refresh(); // a signal rides, rather than restarts, the wait
    t.mock.timers.tick(tc.delays[i] - 1);
    assert.equal(p.fetches.length, i + 1, 'no early retry');
    t.mock.timers.tick(1);
  }
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, tc.delays.length + 1);
  assert.equal(p.swaps.length, 1);
  assert.equal(p.reloads.length, 0);

  // A success resets the backoff: the next network error waits 1 s, not the cap.
  let offline = true;
  globalThis.fetch = async (url, options) => {
    p.fetches.push({ url, options });
    if (offline) { offline = false; throw new Error('offline'); }
    return response(pageHTML('after retry'));
  };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  const beforeWait = p.fetches.length;
  t.mock.timers.tick(999);
  assert.equal(p.fetches.length, beforeWait, 'the reset backoff is one second');
  t.mock.timers.tick(1);
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, beforeWait + 1);
});

test('retry table: a redirected retryable status reloads', async (t) => {
  const p = refreshPage(t, { responses: [response('', { status: 429, redirected: true, retryAfter: '20' })] });
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
  t.mock.timers.tick(30000);
  assert.equal(p.fetches.length, 1);
});

test('a stalled page read times out and retries with the abort signal', async (t) => {
  const p = refreshPage(t);
  let options, rejectBody;
  const timeout = new Error('timeout');
  globalThis.AbortSignal = { timeout(ms) { assert.equal(ms, 30000); return timeout; } };
  globalThis.fetch = async (url, opts) => {
    p.fetches.push({ url, options: opts });
    options = opts;
    return { ok: true, status: 200, redirected: false, text: () => new Promise((_, no) => { rejectBody = no; }) };
  };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(options.signal, timeout);
  rejectBody(Object.assign(new Error('aborted'), { name: 'TimeoutError' }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.reloads.length, 0);
  assert.equal(p.fetches.length, 1);
  globalThis.fetch = async (url, opts) => { p.fetches.push({ url, options: opts }); return response(pageHTML()); };
  t.mock.timers.tick(1000);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.fetches.length, 2, 'the timeout is retryable, not fatal');
});

test('a reload veto is preserved without forcing a region read', async (t) => {
  const p = refreshPage(t);
  window.ermiteLive.canReload = () => false;
  p.live.reload();
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 0);
  assert.equal(p.fetches.length, 0);
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.fetches.length, 1, 'an explicit refresh remains allowed');
});

test('a scheduled reload waits for an action and re-reads first', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  p.live.reload();
  const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
  const event = { detail: { ctx: { sourceElement: form } } };
  emit(p.listeners, 'htmx:before:request', event);
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 0, 'the pending reload does not fire during the action');
  emit(p.listeners, 'htmx:finally:request', event);
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.fetches.length, 1);
  assert.equal(p.reloads.length, 0);
  assert.equal(p.swaps.length, 1);
});

test('a changed action form still finishes its recorded context', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
  const event = { detail: { ctx: { sourceElement: form } } };
  emit(p.listeners, 'htmx:before:request', event);
  form.matches = () => false;
  p.live.reload();
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 0, 'reload waits for the own action');
  emit(p.listeners, 'htmx:finally:request', event);
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.fetches.length, 1, 'settling re-reads regions instead of reloading');
  assert.equal(p.reloads.length, 0);
});

test('an action on a page without regions settles without scheduling a read', async (t) => {
  const p = refreshPage(t, { marked: false });
  const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
  const event = { detail: { ctx: { sourceElement: form } } };
  emit(p.listeners, 'htmx:before:request', event);
  form.matches = () => false;
  emit(p.listeners, 'htmx:finally:request', event);
  t.mock.timers.tick(1000);
  assert.equal(p.fetches.length, 0);
  assert.equal(p.reloads.length, 0);
});

test('a page without regions keeps full reload for refresh and gap', async (t) => {
  const p = refreshPage(t, { marked: false });
  p.live.refresh();
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
  assert.equal(p.fetches.length, 0);
  p.live.gap();
  t.mock.timers.tick(299);
  assert.equal(p.reloads.length, 1, 'a second signal does not reload early');
  t.mock.timers.tick(1);
  assert.equal(p.reloads.length, 2, 'a later gap follows the normal reload path');
});

test('gap with regions uses refresh rather than an immediate reload', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  p.live.gap();
  t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.equal(p.fetches.length, 1);
  assert.equal(p.reloads.length, 0);
  assert.equal(p.swaps.length, 1);
});

test('gap on the MR page keeps its existing reload behavior even with regions', async (t) => {
  const p = refreshPage(t);
  p.document.querySelector = (sel) => sel === '#diffs[data-mr]' ? {} : sel === '.work' ? p.work : null;
  p.live.gap();
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
  assert.equal(p.fetches.length, 0);
});

test('refresh preserves details, unfolded comments, filter, cursor, focus and scroll', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const oldDetails = element('details', 'old-details');
  oldDetails.setAttribute('open', '');
  const nestedDetails = element('details');
  const owner = element('div', 'owner');
  owner.append(nestedDetails);
  nestedDetails.setAttribute('open', '');
  p.old.querySelectorAll = (sel) => {
    if (sel === 'details') return [oldDetails, nestedDetails];
    if (sel === 'details.menu[open]') return [];
    return [];
  };
  const freshDetails = element('details', 'old-details');
  const freshNested = element('details');
  const freshOwner = element('div', 'owner');
  freshOwner.append(freshNested);
  nestedDetails.parentElement = owner;
  const fresh = element('section', 'live', true);
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: () => fresh, querySelector: () => null };
  } };
  let comments = 0;
  window.ermiteComments = { preserveOpen(old, next) { assert.equal(old, p.old); assert.equal(next, fresh); comments++; } };
  const filter = element('input', 'filter');
  filter.value = 'needle';
  const currentFilter = element('input', 'filter');
  const rows = [element('tr', 'one'), element('tr', 'two')];
  rows[0].setAttribute('data-cursor', '');
  rows[0].querySelector = () => ({ getAttribute: () => '/issues/1' });
  rows[1].querySelector = () => ({ getAttribute: () => '/issues/2' });
  const newRows = [element('tr', 'one'), element('tr', 'two')];
  newRows[0].querySelector = () => ({ getAttribute: () => '/issues/1' });
  newRows[1].querySelector = () => ({ getAttribute: () => '/issues/2' });
  p.document.querySelectorAll = (sel) => {
    if (sel === '[id][data-live-region]') return [p.old];
    if (sel === 'input[data-filter]') return p.swaps.length ? [currentFilter] : [filter];
    if (sel === '[data-rows] > *') return p.swaps.length ? newRows : rows;
    return [];
  };
  p.document.querySelector = (sel) => sel === '[data-rows] > [data-cursor]' ? rows[0] : sel === '.work' ? p.work : null;
  p.document.getElementById = (id) => id === 'filter' ? (p.swaps.length ? currentFilter : filter) : p.swaps.length ? fresh : p.old;
  p.document.scrollingElement = { scrollTop: 120, scrollLeft: 3 };
  const control = element('button', 'save');
  p.old.contains = (node) => node === p.old || node === control;
  p.document.activeElement = control;
  const freshControl = element('button', 'save');
  fresh.contains = (node) => node === fresh || node === freshControl;
  fresh.querySelectorAll = (sel) => {
    if (sel === 'details') return [freshDetails, freshNested];
    if (sel.startsWith('a[href], button')) return [freshControl];
    return [];
  };
  freshControl.closest = () => null;
  freshControl.focus = () => { p.document.activeElement = freshControl; };
  p.live.refresh(); t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.equal(freshDetails.hasAttribute('open'), true);
  assert.equal(freshNested.hasAttribute('open'), true, 'details under an identified ancestor stay open');
  assert.equal(comments, 1);
  assert.equal(currentFilter.value, 'needle', 'the post-morph input receives the old value');
  assert.equal(newRows[0].hasAttribute('data-cursor'), true);
  assert.equal(newRows[1].hasAttribute('data-cursor'), false);
  assert.equal(p.document.activeElement, freshControl);
  assert.equal(p.document.scrollingElement.scrollTop, 120);
  assert.equal(p.document.scrollingElement.scrollLeft, 3);
});

test('full disclosure preservation enumerates each side once', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  let oldReads = 0, freshReads = 0;
  const details = (owner) => Array.from({ length: 20 }, (_, i) => {
    const d = element('details');
    d.parentElement = owner;
    if (i === 3) d.setAttribute('open', '');
    return d;
  });
  const oldOwner = element('div', 'owner');
  const freshOwner = element('div', 'owner');
  const oldDetails = details(oldOwner);
  const freshDetails = details(freshOwner);
  p.old.querySelectorAll = (sel) => { if (sel === 'details') { oldReads++; return oldDetails; } return []; };
  const fresh = element('section', 'live', true);
  fresh.querySelectorAll = (sel) => { if (sel === 'details') { freshReads++; return freshDetails; } return []; };
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: () => fresh, querySelector: () => null };
  } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(oldReads, 1);
  assert.equal(freshReads, 1);
  assert.equal(freshDetails[3].hasAttribute('open'), true, 'anonymous details keep their owner ordinal');
  assert.equal(freshDetails[0].hasAttribute('open'), false);
});

test('refresh reapplies the active filter to newly arrived rows', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const filter = element('input', 'filter');
  filter.value = 'needle';
  const hidden = [];
  p.document.querySelectorAll = (sel) => {
    if (sel === '[id][data-live-region]') return [p.old];
    if (sel === 'input[data-filter]') return [filter];
    return [];
  };
  window.ermite.hide = (input) => { assert.equal(input, filter); hidden.push(input.value); };
  p.live.refresh(); t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(hidden, ['needle']);
});

for (const mode of ['add', 'morph', 'remove']) test(`refresh ${mode} rail`, async (t) => {
  {
    const p = refreshPage(t);
    const rail = element('aside');
    rail.className = 'rail';
    const toggles = [];
    let panel = 0;
    p.work.classList.toggle = (name, on) => toggles.push([name, on]);
    p.work.querySelector = (sel) => sel === ':scope > aside.rail'
      ? (mode === 'add' ? null : rail) : null;
    if (mode !== 'add') p.work.append(rail);
    if (mode === 'add') p.work.querySelector = () => null;
    window.ermiteRailPanel = { refresh() { panel++; } };
    const html = pageHTML() + (mode === 'remove' ? '' : '<div class="work"><aside class="rail">rail</aside></div>');
    globalThis.fetch = async () => response(html);
    p.live.refresh(); t.mock.timers.tick(300);
    await new Promise((r) => setImmediate(r));
    assert.deepEqual(toggles, [['has-rail', mode !== 'remove']]);
    assert.equal(panel, 1);
    if (mode === 'add') assert.equal(p.work.children.some((e) => e.tagName === 'ASIDE'), true);
    if (mode === 'morph') assert.equal(p.swaps.some((s) => s.target === rail && s.swap.startsWith('outerMorph')), true);
    if (mode === 'remove') assert.equal(p.swaps.some((s) => s.target === rail && s.swap.startsWith('delete')), true);
  }
});

test('a fatal answer cancels a refresh signalled while its fetch was in flight', async (t) => {
  let release;
  const p = refreshPage(t);
  globalThis.fetch = () => new Promise((r) => { release = r; });
  p.live.refresh(); t.mock.timers.tick(300);
  p.live.refresh();
  release(response('gone', { status: 404 }));
  await new Promise((r) => setImmediate(r));
  t.mock.timers.tick(5000);
  assert.equal(p.reloads.length, 1);
  assert.equal(p.swaps.length, 0);
});
