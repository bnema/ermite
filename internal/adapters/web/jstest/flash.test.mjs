// Tests of ermite.flash of static/js/ermite.js: the message of the hint badge
// and its kind. Run with
//   node --test 'internal/adapters/web/jstest/*.test.mjs'
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { beforeEach, mock, test } from 'node:test';

// Only the flash block of the file is evaluated: the rest needs a page.
const src = readFileSync(new URL('../static/js/ermite.js', import.meta.url), 'utf8');
const start = src.indexOf('  let flashTimer = ');
const end = src.indexOf('\n  };', start) + '\n  };'.length;
const load = () => {
  const dataset = {};
  const flash = new Function('body', src.slice(start, end) + '\nreturn flash;')(() => ({ dataset }));
  return { dataset, flash };
};

beforeEach(() => {
  mock.timers.reset();
  mock.timers.enable({ apis: ['setTimeout'] });
});

test('a message is info unless it says otherwise', () => {
  const { dataset, flash } = load();
  flash('whole file');
  assert.deepEqual(dataset, { flash: 'whole file', flashKind: 'info' });
});

test('success and error messages carry their kind', () => {
  const { dataset, flash } = load();
  flash('copied', { kind: 'success' });
  assert.equal(dataset.flashKind, 'success');
  flash('copy failed', { kind: 'error' });
  assert.equal(dataset.flashKind, 'error');
});

test('the message and its kind are cleared after the delay', () => {
  const { dataset, flash } = load();
  flash('copied', { kind: 'success', ms: 1500 });
  mock.timers.tick(1499);
  assert.equal(dataset.flash, 'copied');
  mock.timers.tick(1);
  assert.deepEqual(dataset, { flash: '', flashKind: '' });
});

test('the timer of an older message leaves a newer one', () => {
  const { dataset, flash } = load();
  flash('copied', { kind: 'success', ms: 1000 });
  mock.timers.tick(500);
  flash('copy failed', { kind: 'error', ms: 1000 });
  mock.timers.tick(500);
  assert.deepEqual(dataset, { flash: 'copy failed', flashKind: 'error' });
});
