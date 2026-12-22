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

// keepGlobals puts back, after the test, the globals a fake replaces.
function keepGlobals(t) {
  const names = ['window', 'document', 'location', 'fetch', 'DOMParser', 'getComputedStyle', 'AbortSignal'];
  const saved = names.map((name) => [name, Object.getOwnPropertyDescriptor(globalThis, name)]);
  t.after(() => {
    for (const [name, value] of saved) {
      if (value) Object.defineProperty(globalThis, name, value);
      else delete globalThis[name];
    }
  });
}

function setup(t) {
  keepGlobals(t);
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

test('the notice of an event caused by the page\'s own action is dropped', (t) => {
  keepGlobals(t);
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
  keepGlobals(t);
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
        if (ctx.swap.startsWith('outerMorph')) {
          ctx.target.morphed = ctx.text;
          ctx.target.text = ctx.text.replace(/<[^>]*>/g, '');
          ctx.target.isConnected = true;
        } else if (ctx.swap.startsWith('delete')) {
          ctx.target.removed = true;
          ctx.target.remove();
        }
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
    tagName: tag.toUpperCase(), id, live, parentElement: null, children: [], hidden: false, className: '',
    value: '', scrollTop: 0, scrollLeft: 0, isConnected: true, textContent: '',
    classList: { toggle() {} },
    setAttribute(k, v) { attrs.set(k, String(v)); if (k === 'id') this.id = String(v); },
    getAttribute(k) { return attrs.get(k) ?? null; },
    hasAttribute(k) { return attrs.has(k); },
    removeAttribute(k) { attrs.delete(k); },
    toggleAttribute(k, on) { if (on) attrs.set(k, ''); else attrs.delete(k); },
    matches(sel) { return sel === '[data-live-region]' ? this.live : sel === '.rail' ? this.className.split(/\s+/).includes('rail') : false; },
    closest(sel) { return sel === '[id]' && this.id ? this : this.parentElement?.closest(sel) || null; },
    contains(node) { return node === this || this.children.some((child) => child.contains(node)); },
    querySelector(sel) {
      if (sel === ':scope > aside.rail') return this.children.find((e) => e.tagName === 'ASIDE' && e.className.split(/\s+/).includes('rail')) || null;
      return null;
    },
    querySelectorAll(sel) {
      if (sel === '.rail-context') {
        const out = [];
        const walk = (node) => {
          for (const child of node.children) {
            if (child.className.split(' ').includes('rail-context')) out.push(child);
            walk(child);
          }
        };
        walk(this);
        return out;
      }
      return [];
    },
    append(...els) { for (const child of els) { this.children.push(child); child.parentElement = this; } },
    remove() {
      if (!this.parentElement) return;
      this.parentElement.children = this.parentElement.children.filter((child) => child !== this);
      this.parentElement = null;
      this.isConnected = false;
    },
    cloneNode() {
      const copy = element(this.tagName.toLowerCase(), this.id, this.live);
      copy.attrs = new Map(attrs);
      copy.className = this.className;
      copy.text = this.text;
      copy.textContent = this.textContent;
      copy.children = this.children.map((child) => child.cloneNode());
      for (const child of copy.children) child.parentElement = copy;
      return copy;
    },
    focus() { document.activeElement = this; },
    get outerHTML() {
      const at = [...attrs].map(([k, v]) => ` ${k}="${v}"`).join('');
      return `<${tag}${at}>${this.text || ''}${this.children.map((c) => c.outerHTML).join('')}</${tag}>`;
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

test('the reload of a failed read gives way to the read that follows an action', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  p.live.reload(true);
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
  p.live.reload(true);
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
  assert.equal(p.document.activeElement, control, 'a connected visible control keeps focus');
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
  freshDetails[3].removeAttribute('open');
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

// homeRefresh is a home page whose list the morph replaces with the rows of
// the next read: rows() lists them as name => activity time.
function homeRefresh(t, first) {
  const p = refreshPage(t, { responses: Array.from({ length: 8 }, () => response(pageHTML())) });
  t.mock.timers.reset();
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const build = (rows) => Object.entries(rows).map(([name, at]) => {
    const row = element('li', 'repo-' + name);
    row.setAttribute('data-active', at);
    row.querySelector = () => null;
    return row;
  });
  let current = build(first), next = first;
  const all = p.document.querySelectorAll.bind(p.document);
  p.document.querySelectorAll = (sel) => sel === '#repo-rows > li[id]' ? current : all(sel);
  const byId = p.document.getElementById.bind(p.document);
  p.document.getElementById = (id) => current.find((row) => row.id === id) || byId(id);
  const morph = window.htmx.swap;
  window.htmx.swap = async (ctx) => { await morph(ctx); current = build(next); };
  return {
    async refresh(rows) {
      next = rows;
      p.live.refresh();
      t.mock.timers.tick(1000);
      await new Promise((r) => setImmediate(r));
    },
    marked: () => current.filter((row) => row.hasAttribute('data-activity')).map((row) => row.id.slice(5)),
  };
}

const T1 = '2026-01-01T10:00:00Z', T2 = '2026-01-01T11:00:00Z';

test('a home row that is new or whose activity moved forward is marked, not an unchanged one', async (t) => {
  const home = homeRefresh(t, { a: T1, b: T1, c: T2, none: '' });
  assert.deepEqual(home.marked(), [], 'the page as loaded has no mark');
  await home.refresh({ d: T1, a: T2, b: T1, c: T1, none: '' });
  assert.deepEqual(home.marked(), ['d', 'a'], 'CI, description or an older time do not count');
});

test('the activity mark survives further refreshes and ends after a minute', async (t) => {
  const home = homeRefresh(t, { a: T1, b: T1 });
  await home.refresh({ a: T2, b: T1 });
  t.mock.timers.tick(30000);
  await home.refresh({ a: T2, b: T1 });
  assert.deepEqual(home.marked(), ['a']);
  t.mock.timers.tick(28999);
  assert.deepEqual(home.marked(), ['a']);
  t.mock.timers.tick(1);
  assert.deepEqual(home.marked(), []);
  await home.refresh({ a: T2, b: T1 });
  assert.deepEqual(home.marked(), [], 'an expired mark does not come back');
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
    if (mode !== 'add') p.work.append(rail);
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

test('a second swap rejection still restores state after the first morph', async (t) => {
  const p = refreshPage(t);
  const second = element('section', 'second', true);
  p.current.push(second);
  p.document.querySelectorAll = (sel) => sel === '[id][data-live-region]' ? [p.old, second] : [];
  p.document.scrollingElement = { scrollTop: 80, scrollLeft: 0 };
  const filter = element('input', 'filter');
  filter.value = 'needle';
  const rows = [element('tr', 'one'), element('tr', 'two')];
  rows[0].setAttribute('data-cursor', '');
  rows[0].hidden = true;
  p.document.querySelectorAll = (sel) => {
    if (sel === '[id][data-live-region]') return [p.old, second];
    if (sel === 'input[data-filter]') return [filter];
    if (sel === '[data-rows] > *') return rows;
    return [];
  };
  p.document.querySelector = (sel) => sel === '[data-rows] > [data-cursor]' ? rows[0] : sel === '.work' ? p.work : null;
  window.ermite.hide = () => {};
  const status = element('div', 'live-status');
  p.document.getElementById = (id) => id === 'live-status' ? status : id === 'filter' ? filter : null;
  let calls = 0;
  window.htmx.swap = async (ctx) => {
    p.swaps.push(ctx);
    if (++calls === 2) throw new Error('second failed');
    p.document.scrollingElement.scrollTop = 0;
    filter.value = '';
    ctx.target.text = 'changed';
    ctx.target.isConnected = true;
  };
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: (id) => id === 'live' ? element('section', 'live', true) : element('section', 'second', true), querySelector: () => null };
  } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.swaps.length, 2);
  assert.equal(p.document.scrollingElement.scrollTop, 80, 'scroll is restored in finally');
  assert.equal(status.textContent, '', 'a page left half updated is not announced');
  assert.equal(filter.value, 'needle', 'the filter is restored in finally');
  assert.equal(rows[0].hasAttribute('data-cursor'), false, 'the hidden cursor is repaired in finally');
  assert.equal(rows[1].hasAttribute('data-cursor'), true, 'the first visible row gets the cursor');
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1, 'the later failure still takes the fatal path');
});

test('an action shorter than the reload delay also replaces the reload of a failed read', async (t) => {
  const p = refreshPage(t, { responses: [response('', { status: 500 }), response(pageHTML())] });
  const ctx = { sourceElement: { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.tick(50);
  emit(p.listeners, 'htmx:before:request', { detail: { ctx } });
  t.mock.timers.tick(100);
  emit(p.listeners, 'htmx:finally:request', { detail: { ctx } });
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.fetches.length, 2);
  assert.equal(p.reloads.length, 0);
});

test('a reload waits for an action on a page without regions too', async (t) => {
  const p = refreshPage(t, { marked: false });
  const ctx = { sourceElement: { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' } };
  p.live.reload();
  emit(p.listeners, 'htmx:before:request', { detail: { ctx } });
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 0);
  emit(p.listeners, 'htmx:finally:request', { detail: { ctx } });
  t.mock.timers.tick(300);
  assert.equal(p.reloads.length, 1);
});

test('the wait asked by the server holds for a read that an action superseded', async (t) => {
  const p = refreshPage(t, { responses: [response('', { status: 429, retryAfter: '5' }), response(pageHTML())] });
  const ctx = { sourceElement: { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' } };
  p.live.refresh();
  t.mock.timers.tick(300);
  emit(p.listeners, 'htmx:before:request', { detail: { ctx } });
  await new Promise((resolve) => setImmediate(resolve));
  emit(p.listeners, 'htmx:finally:request', { detail: { ctx } });
  t.mock.timers.tick(4999);
  assert.equal(p.fetches.length, 1);
  t.mock.timers.tick(1);
  assert.equal(p.fetches.length, 2);
});

test('a refused stream still reloads the page after the action it waited for', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const ctx = { sourceElement: { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' } };
  emit(p.listeners, 'htmx:before:request', { detail: { ctx } });
  p.live.error(401);
  t.mock.timers.tick(5000);
  assert.equal(p.reloads.length, 0, 'the action is not interrupted');
  emit(p.listeners, 'htmx:finally:request', { detail: { ctx } });
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.reloads.length, 1, 'a page read cannot replace this reload');
});

test('a change of the rail alone is announced', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML('') + '<div class="work"><aside class="rail">refs</aside></div>')] });
  const rail = element('aside');
  rail.className = 'rail';
  const section = element('section');
  section.text = 'old title';
  rail.append(section);
  p.work.append(rail);
  const swap = window.htmx.swap;
  window.htmx.swap = async (ctx) => { if (ctx.target === rail) section.text = 'new title'; else await swap(ctx); };
  const status = element('div', 'live-status');
  p.document.getElementById = (id) => id === 'live-status' ? status : null;
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(status.textContent, 'page updated');
});

test('an action during the removal of the rail leaves no trace of the rail', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const rail = element('aside');
  rail.className = 'rail';
  p.work.append(rail);
  const toggles = [];
  p.work.classList.toggle = (name, on) => toggles.push([name, on]);
  const swap = window.htmx.swap;
  window.htmx.swap = async (ctx) => {
    await swap(ctx);
    if (ctx.target !== rail) return;
    const source = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
    emit(p.listeners, 'htmx:before:request', { detail: { ctx: { sourceElement: source } } });
  };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(toggles, [['has-rail', false]]);
});

test('preflight rejects a later bad region before the first swap', async (t) => {
  const p = refreshPage(t);
  const second = element('section', 'second', true);
  p.current.push(second);
  p.document.querySelectorAll = (sel) => sel === '[id][data-live-region]' ? [p.old, second] : [];
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: (id) => id === 'live' ? element('section', 'live', true) : null, querySelector: () => null };
  } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.swaps.length, 0, 'no region is touched when any pair is invalid');
});

test('an action between swaps restores once and does not announce', async (t) => {
  const p = refreshPage(t);
  const second = element('section', 'second', true);
  p.current.push(second);
  p.document.querySelectorAll = (sel) => sel === '[id][data-live-region]' ? [p.old, second] : [];
  const status = element('div', 'live-status');
  p.document.getElementById = (id) => id === 'live-status' ? status : p.current.find((e) => e.id === id) || null;
  let calls = 0, restored = 0;
  window.ermiteRailPanel = { refresh() { restored++; } };
  window.htmx.swap = async (ctx) => {
    p.swaps.push(ctx);
    ctx.target.text = 'changed';
    if (++calls === 1) {
      const form = { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' };
      emit(p.listeners, 'htmx:before:request', { detail: { ctx: { sourceElement: form } } });
    }
  };
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: (id) => element('section', id, true), querySelector: () => null };
  } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(restored, 1, 'rail/controller restoration runs once in finally');
  assert.equal(status.textContent, '', 'an own action refresh is silent');
});

for (const matches of [true, false]) test(`cursor ${matches ? 'moves to the first visible row' : 'clears when none match'}`, async (t) => {
    const p = refreshPage(t, { responses: [response(pageHTML())] });
    const filter = element('input', 'filter');
    filter.value = 'needle';
    const rows = [element('tr', 'gone'), element('tr', 'shown')];
    rows[0].setAttribute('data-cursor', '');
    rows[0].hidden = true;
    rows[1].hidden = !matches;
    p.document.querySelectorAll = (sel) => {
      if (sel === '[id][data-live-region]') return [p.old];
      if (sel === 'input[data-filter]') return [filter];
      if (sel === '[data-rows] > *') return rows;
      return [];
    };
    p.document.querySelector = (sel) => sel === '[data-rows] > [data-cursor]' ? rows[0] : sel === '.work' ? p.work : null;
    window.ermite.hide = () => {};
    p.live.refresh();
    t.mock.timers.tick(300);
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(rows[0].hasAttribute('data-cursor'), false, 'the hidden old cursor is removed');
    assert.equal(rows[1].hasAttribute('data-cursor'), matches, matches ? 'first visible row gets the cursor' : 'no visible row means no cursor');
});

test('focus stays on a connected control and finds the nearest surviving comment owner', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const first = element('article', 'c1');
  const second = element('article', 'c2');
  const link1 = element('a');
  const link2 = element('a');
  link1.setAttribute('href', '/same');
  link2.setAttribute('href', '/same');
  first.append(link1); second.append(link2);
  p.old.append(first, second);
  p.document.activeElement = link2;
  const freshFirst = element('article', 'c1');
  const freshSecond = element('article', 'c2');
  const freshLink = element('a');
  freshLink.setAttribute('href', '/same');
  freshSecond.append(freshLink);
  const fresh = element('section', 'live', true);
  fresh.append(freshFirst, freshSecond);
  freshFirst.isConnected = freshSecond.isConnected = freshLink.isConnected = true;
  first.isConnected = second.isConnected = link2.isConnected = false;
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: (id) => id === 'live' ? fresh : id === 'c2' ? freshSecond : null, querySelector: () => null };
  } };
  p.document.getElementById = (id) => id === 'live' ? fresh : id === 'c2' ? freshSecond : null;
  freshSecond.querySelectorAll = (sel) => sel.startsWith('a[href], button') ? [freshLink] : [];
  freshLink.closest = () => null;
  freshLink.focus = () => { p.document.activeElement = freshLink; };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.document.activeElement, freshLink, 'the match is sought inside the surviving c2 owner, not c1 with the same link');
});

for (const moved of [false, true]) test(`a control taken out and put back ${moved ? 'does not steal a focus the reader moved' : 'gets its focus back'}`, async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML('new'))] });
  const close = element('button', 'rail-close');
  const other = element('input', 'other');
  p.document.activeElement = close;
  window.htmx.swap = async () => { close.isConnected = false; p.document.activeElement = moved ? other : p.document.body; };
  window.ermiteRailPanel = { refresh() { close.isConnected = true; } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.document.activeElement, moved ? other : close);
});

test('focus from a disappeared rail goes to its visible toggle or main', async (t) => {
  const p = refreshPage(t);
  const rail = element('aside');
  rail.className = 'rail';
  const control = element('button', 'rail-action');
  rail.append(control);
  p.work.append(rail);
  p.work.querySelector = () => rail;
  p.document.activeElement = control;
  control.isConnected = false;
  const toggle = element('button', 'rail-toggle');
  toggle.className = 'rail-context';
  p.document.querySelector = (sel) => sel === '.rail-context' ? toggle : sel === '.work' ? p.work : null;
  p.document.getElementById = (id) => id === 'main' ? p.document.main : null;
  p.document.main = element('main', 'main');
  globalThis.DOMParser = class { parseFromString() {
    return { title: 'New title', getElementById: () => element('section', 'live', true), querySelector: () => null };
  } };
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.document.activeElement, toggle);
});

for (const changed of [true, false]) test(`announcement ${changed ? 'reports a visible change' : 'stays silent when nothing changed'}`, async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML(changed ? 'new' : ''))] });
  const status = element('div', 'live-status');
  p.document.getElementById = (id) => id === 'live-status' ? status : p.current.find((e) => e.id === id) || null;
  p.old.text = '';
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(status.textContent, changed ? 'page updated' : '');
});

test('the re-read after an own action is silent; the next change is announced, then the text goes', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML('mine')), response(pageHTML('theirs'))] });
  t.mock.method(Date, 'now', () => clock);
  let clock = 10000;
  const status = element('div', 'live-status');
  p.document.getElementById = (id) => id === 'live-status' ? status : p.current.find((e) => e.id === id) || null;
  const ctx = { sourceElement: { matches: (sel) => sel === 'form[hx-post][hx-swap="none"]' } };
  emit(p.listeners, 'htmx:before:request', { detail: { ctx } });
  emit(p.listeners, 'htmx:finally:request', { detail: { ctx } });
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.swaps.length, 1, 'the page was re-read after the action');
  assert.equal(status.textContent, '', 'the action already showed its result');
  clock += 5000;
  p.live.refresh();
  t.mock.timers.tick(300);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(p.swaps.length, 2);
  assert.equal(status.textContent, 'page updated');
  t.mock.timers.tick(2000);
  assert.equal(status.textContent, '', 'cleared, so that the next change is announced');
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

// field is a form field as refreshPage reads it.
function field(id, props) {
  return Object.assign(element('input', id), { type: 'text', value: '', defaultValue: '' }, props);
}

test('refresh keeps what was typed or chosen, and gives untouched fields the fresh value', async (t) => {
  const p = refreshPage(t, { responses: [response(pageHTML())] });
  const select = (chosen, marked) => {
    const options = ['a', 'b'].map((value) => ({ value, selected: value === chosen, defaultSelected: value === marked }));
    return Object.defineProperty(Object.assign(element('select', 'pick'), { options }), 'selectedIndex',
      { set(n) { options.forEach((o, i) => { o.selected = i === n; }); } });
  };
  const caret = [];
  const before = [
    field('name', { value: 'typed', defaultValue: 'old', selectionStart: 1, selectionEnd: 3, selectionDirection: 'forward' }),
    field('untouched', { value: 'old', defaultValue: 'old' }),
    field('box', { type: 'checkbox', checked: true, defaultChecked: false }),
    select('b', 'a'),
    field('gone', { value: 'typed', defaultValue: '' }),
  ];
  // The same ids after the morph, as the fresh page has them.
  const after = [
    field('name', { value: 'new', defaultValue: 'new', setSelectionRange: (...range) => caret.push(range) }),
    field('untouched', { value: 'old', defaultValue: 'new' }),
    field('box', { type: 'checkbox', checked: false, defaultChecked: false }),
    select('a', 'a'),
  ];
  p.old.querySelectorAll = (sel) => sel.startsWith('input:not') ? before : [];
  p.old.contains = (node) => node === p.old || before.includes(node);
  p.document.activeElement = before[0];
  const found = p.document.getElementById;
  p.document.getElementById = (id) => (p.swaps.length ? after.find((f) => f.id === id) : null) || (id === 'live' ? found(id) : null);
  // The morph keeps the focused element.
  after[0].isConnected = true;
  window.htmx.swap = async (ctx) => { p.swaps.push(ctx); p.document.activeElement = after[0]; };
  p.live.refresh(); t.mock.timers.tick(300);
  await new Promise((r) => setImmediate(r));
  assert.equal(p.reloads.length, 0);
  assert.equal(after[0].value, 'typed');
  assert.equal(after[1].value, 'new');
  assert.equal(after[2].checked, true);
  assert.deepEqual(after[3].options.map((o) => o.selected), [false, true]);
  assert.deepEqual(caret, [[1, 3, 'forward']]);
});

test('syncHead copies the ref of a fresh page to the body and the header', (t) => {
  const { live } = setup(t);
  const name = { textContent: 'main' }, sha = { textContent: 'aaaaaaa' };
  const header = { '.hdr .ref .ref-name': name, '.hdr .ref .sha': sha };
  const body = { dataset: { ref: 'main', sha: 'aaa', paths: '/p/aaa', blob: '/b', nav: 'kept' } };
  globalThis.document = { body, querySelector: (sel) => header[sel] || null };
  const fresh = { '.hdr .ref .ref-name': { textContent: 'trunk' }, '.hdr .ref .sha': { textContent: 'bbbbbbb' } };
  live.syncHead({ body: { dataset: { ref: 'trunk', sha: 'bbb' } }, querySelector: (sel) => fresh[sel] });
  assert.deepEqual(body.dataset, { ref: 'trunk', sha: 'bbb', nav: 'kept' });
  assert.equal(name.textContent, 'trunk');
  assert.equal(sha.textContent, 'bbbbbbb');
});
