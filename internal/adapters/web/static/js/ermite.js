// ermite.js: the behaviour of the pages that htmx and hx-live do not give.
//
//  1. Keys. A global key *sequence* state machine ("g" then "h") and the
//     keystrokes aimed at inputs cannot be declared with hx-on. The keydown
//     handler only translates keys into DOM events named "k-<name>" on <body>;
//     keys.templ binds each of them (hx-on, one line each) to a function of
//     window.ermite below, which does the work: row cursor, dialogs, filters,
//     diff layout, permalink.
//  2. Clicks on [data-fire] elements fire the same events (header buttons).
//  3. ermiteLive applies the fragments of the event stream (see events.go),
//     and refreshes the marked regions after a content-free change signal.
//  4. The file of the diff in view is marked in the table of contents.
//  5. A handler that fails is shown in the hint badge.
//  6. The lines a diff hides load in place (ermiteGaps; e and E).
//  7. The service worker (ermiteInstall).
//  8. Chip lists kept on one line, with a … chip (ermiteFit).
//  9. The wide mode: every page takes the whole width (ermiteWide).
// 10. The theme switch of the header (ermiteThemeSwitch).
// 11. Owner navigation without a reload (ermiteNav).
//
// Preferences are kept by ermiteStore (store.js, loaded first).
(() => {
  // Marks the page as scripted: what does nothing without scripts (the filters,
  // the "go to" and help buttons) is hidden until this class is set (see the
  // utilities of 10-base.css).
  document.documentElement.classList.add('js');

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
  const body = () => document.body;

  // flash shows a message in the hint badge (body[data-flash], a status
  // region), then clears it unless another message came in the meantime.
  let flashTimer = 0;
  const flash = (msg, ms = 2000) => {
    body().dataset.flash = msg;
    clearTimeout(flashTimer);
    flashTimer = setTimeout(() => (body().dataset.flash = ''), ms);
  };

  // Rail tables are context, not the main row cursor.
  const visibleRows = () => $$('[data-rows] > :not([hidden])').filter((r) => !r.closest('.rail'));
  // setCursor puts data-cursor on el and takes it from the others.
  const setCursor = (el, others) => {
    for (const o of others) if (o !== el) o.removeAttribute('data-cursor');
    el.setAttribute('data-cursor', '');
  };
  const scrollPage = (to) => {
    scrollTo(0, to);
    $('#main')?.scrollTo(0, to);
  };

  const ermite = {
    flash,
    fire(name) {
      body().dispatchEvent(new CustomEvent('k-' + name, { bubbles: false }));
    },

    // Row cursor: j / k. In the side panel they move the focus between its
    // controls instead.
    move(d) {
      if ($('dialog[open]')) return;
      if (window.ermiteMR?.stepFiles(d) || window.ermiteRail.step(d)) return;
      if ($('.rail[aria-modal="true"]')) return;
      const rows = visibleRows();
      if (!rows.length) {
        scrollBy(0, d * 180);
        $('#main')?.scrollBy(0, d * 180);
        return;
      }
      const i = rows.findIndex((r) => r.hasAttribute('data-cursor'));
      const j = Math.max(0, Math.min(rows.length - 1, i + d));
      setCursor(rows[j], $$('[data-rows] > [data-cursor]'));
      rows[j].scrollIntoView({ block: 'nearest' });
      window.ermiteTree?.sync(rows[j]);
      window.ermiteFinder?.sync(); // the rows may be the file finder's options
      const mark = j + 1 + '/' + rows.length;
      body().dataset.nav = mark;
      setTimeout(() => body().dataset.nav === mark && (body().dataset.nav = ''), 1500);
    },
    // gg / G: first or last row, or the top or bottom of the page.
    edge(last) {
      const rows = visibleRows();
      const row = last ? rows.at(-1) : rows[0];
      if (!row) return scrollPage(last ? 1e9 : 0);
      setCursor(row, $$('[data-rows] > [data-cursor]'));
      row.scrollIntoView({ block: 'nearest' });
      window.ermiteTree?.sync(row);
      window.ermiteFinder?.sync();
    },
    open() {
      if ($('dialog[open]') || $('.rail[aria-modal="true"]') || window.ermiteTree?.open()) return;
      $('[data-cursor] a')?.click();
    },
    // l / h: in the Files view, open a directory or a file / close a directory
    // or go up. Elsewhere: into the side panel (the current file of a merge
    // request, else its main action, else its first control) and back to the
    // content. Enter then activates the control.
    rail(into) {
      if ($('dialog[open]')) return;
      if (window.ermiteTree?.key(into)) return;
      if (into && window.ermiteMR?.focusFiles()) return flash('files · j k move · enter open · h back');
      if (!into && window.ermiteMR?.leaveFiles()) return;
      const msg = into ? window.ermiteRail.enter() : window.ermiteRail.leave();
      if (msg) flash(msg);
    },
    // openFile opens a file of the diff the table of contents links to.
    openFile(id) {
      const f = document.getElementById(id);
      if (f) f.open = true;
    },
    focusFilter() {
      $('[data-filter]')?.focus();
    },
    go(sel) {
      $(sel)?.click();
    },
    // tab clicks the tab of a g key and says whether there was one.
    tab(key) {
      const el = $(`.tabs [data-key="g ${key}"]`);
      el?.click();
      return !!el;
    },

    // The preference "single-key shortcuts" (ermiteKeys): the checkbox of the
    // help dialog and the action of the palette.
    setKeysOff(off) {
      window.ermiteKeys.set(off);
    },
    toggleKeys() {
      const off = !window.ermiteKeys.off();
      window.ermiteKeys.set(off);
      ermite.closeDialogs();
      flash(off ? 'single-key shortcuts off · ctrl k and esc still work' : 'single-key shortcuts on');
    },

    // Dialogs.
    closeDialogs() {
      for (const d of $$('dialog[open]')) d.close();
    },
    dialog(id, focusId) {
      const d = document.getElementById(id);
      if (!d) return;
      window.ermiteRailPanel?.close(false);
      const opener = document.activeElement;
      ermite.closeDialogs();
      d.addEventListener('close', () => {
        // close events are queued: a replacement dialog may already be open.
        if (!document.querySelector('dialog[open]') && opener?.isConnected) opener.focus();
      }, { once: true });
      d.showModal();
      if (id === 'panel-cmd') window.ermiteCmd?.sync();
      if (focusId) document.getElementById(focusId)?.focus();
    },

    // filter hides the rows that do not contain the text of an input. The
    // input says which rows (data-filter, or data-pick for a list without a
    // cursor) and, optionally, the groups to hide when they have no row left
    // (data-groups). The cursor goes to the first row left.
    filter(input) {
      const rows = ermite.hide(input);
      if (input.dataset.filter) {
        const first = rows.find((r) => !r.hidden);
        for (const r of rows) r.toggleAttribute('data-cursor', r === first);
      }
    },
    // hide applies the text of a filter input to its rows and groups, without
    // moving the cursor, and returns the rows.
    hide(input) {
      const t = input.value.toLowerCase();
      // A bare data-filter marks a field with its own search (the file finder
      // of the Files view): there are no rows to hide.
      const sel = input.dataset.filter || input.dataset.pick;
      if (!sel) return [];
      const rows = $$(sel);
      for (const r of rows) {
        const was = r.hidden;
        r.hidden = !r.textContent.toLowerCase().includes(t);
        // A row shown again lays out its chips again (it had no width hidden).
        if (was && !r.hidden) for (const ul of $$('[data-fit]', r)) window.ermiteFit?.fit(ul);
      }
      if (input.dataset.groups) {
        for (const g of $$(input.dataset.groups)) g.hidden = !rows.some((r) => !r.hidden && g.contains(r));
      }
      return rows;
    },
    // The "go to" palette (ermiteCmd below).
    cmdFilter(input) {
      window.ermiteCmd.filter(input);
    },
    cmdKey(e) {
      window.ermiteCmd.key(e);
    },

    // Diff.
    layout(mode) {
      const el = $('[data-diff]');
      if (!el) return;
      if (el.hasAttribute('data-mr') && el.dataset.mobile === 'true') return;
      el.dataset.diff = mode;
      try { sessionStorage.setItem('diff', mode); } catch { /* storage refused: the layout holds for this page */ }
      for (const d of $$('[data-file]')) if ($('.dt', d)) d.open = true;
    },
    collapse() {
      const files = $$('[data-file]');
      const open = !files.some((d) => d.open);
      for (const d of files) d.open = open;
    },
    // e / E: the whole file in view, or every file of the diff, with every
    // line its hunks hide.
    expandFile() {
      const f = window.ermiteGaps.current();
      if (!f) return flash('no file in view');
      f.open = true;
      window.ermiteGaps.file(f).then((r) => {
        if (!r.done) return; // load said what failed
        flash(r.lines ? 'whole file' : 'nothing hidden in this file');
      });
    },
    async expandAll() {
      const files = $$('[data-file]').filter((f) => f.querySelector('tr.gap'));
      if (!files.length) return flash('nothing hidden in the loaded files');
      flash('loading every line…', 10000);
      for (const f of files) {
        if (!(await window.ermiteGaps.file(f)).done) return; // load said what failed
      }
      flash('every line of the loaded files');
    },
    nextNote() {
      const notes = $$('#diffs .cmt');
      if (!notes.length) return;
      const i = notes.findIndex((n) => n.getBoundingClientRect().top > innerHeight / 3);
      const n = notes[i < 0 ? 0 : i];
      const d = n.closest('details');
      if (d) d.open = true;
      n.scrollIntoView({ block: 'center' });
    },

    // y: pin the URL to the commit and copy it.
    async permalink() {
      const b = body().dataset;
      if (!b.sha) return flash('no ref to pin on this page');
      const enc = (b.ref || '').split('/').map(encodeURIComponent).join('/').replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      // The ref follows the repository and the route: /<repo>/<tree|blob|commits>/<ref>.
      const path = enc ? location.pathname.replace(new RegExp('^(/[^/]+/[^/]+/)' + enc + '(?=/|$)'), '$1' + b.sha) : location.pathname;
      if (path === location.pathname) return flash('this page has no ref to pin');
      history.replaceState(null, '', path + location.hash);
      try {
        await navigator.clipboard.writeText(location.href);
        flash('permalink ' + b.sha.slice(0, 7) + ' copied');
      } catch {
        flash('permalink in the address bar (copy refused)');
      }
    },

    // The [copy] button of a clone line: the label says "Copied" for 1.5 s,
    // and so does the accessible name; the hint badge (a status region)
    // announces it.
    async copy(btn) {
      const line = btn.closest('.clone-line')?.querySelector('code')?.textContent ?? '';
      btn.dataset.idleName ||= btn.getAttribute('aria-label') || '';
      let ok = true;
      try { await navigator.clipboard.writeText(line); } catch { ok = false; }
      btn.textContent = ok ? 'Copied' : 'Copy failed';
      btn.setAttribute('aria-label', (ok ? 'copied: ' : 'copy failed: ') + line);
      flash(ok ? 'copied' : 'copy failed', 1500);
      clearTimeout(btn._restore);
      btn._restore = setTimeout(() => {
        btn.textContent = btn.dataset.label;
        btn.setAttribute('aria-label', btn.dataset.idleName);
      }, 1500);
    },
  };
  window.ermite = ermite;

  // The "go to" palette is an editable combobox with a listbox popup: the
  // focus stays in #cmd-q, the options are the <li> of #cmd-list, and the one
  // with data-cursor is the active one (aria-selected on it, aria-activedescendant
  // on the field). sync keeps the two in step; it runs on every change of the
  // cursor or of the list, including the file hits files.js adds later.
  // Self-contained: jstest/palette.test.mjs evaluates this block alone.
  window.ermiteCmd = (() => {
    const list = () => document.getElementById('cmd-list');
    const field = () => document.getElementById('cmd-q');
    const options = () => [...list().querySelectorAll(':scope > li')];
    let seq = 0;
    const moveCursor = (li) => {
      for (const o of options()) if (o !== li) o.removeAttribute('data-cursor');
      li.setAttribute('data-cursor', '');
    };
    function sync() {
      const input = field();
      if (!input || !list()) return;
      const all = options();
      const shown = all.filter((li) => !li.hidden);
      const cur = shown.find((li) => li.hasAttribute('data-cursor'));
      for (const li of all) {
        li.id ||= 'cmd-h' + seq++;
        li.setAttribute('role', 'option');
        li.setAttribute('aria-selected', li === cur ? 'true' : 'false');
      }
      input.setAttribute('aria-expanded', shown.length ? 'true' : 'false');
      if (cur) input.setAttribute('aria-activedescendant', cur.id);
      else input.removeAttribute('aria-activedescendant');
    }
    return {
      sync,
      // filter hides the entries that do not contain the text of the field.
      // The file hits the finder adds (li.finder-hit, files.js) have no data-k:
      // the finder owns them.
      filter(input) {
        const t = input.value.toLowerCase().trim();
        const items = options().filter((li) => li.hasAttribute('data-k'));
        for (const li of items) li.hidden = !li.getAttribute('data-k').includes(t);
        const first = items.find((li) => !li.hidden);
        if (first) moveCursor(first);
        sync();
      },
      key(e) {
        const vis = options().filter((li) => !li.hidden);
        const i = vis.findIndex((li) => li.hasAttribute('data-cursor'));
        const step = e.key === 'ArrowDown' ? 1 : e.key === 'ArrowUp' ? -1 : 0;
        if (step) {
          e.preventDefault();
          const n = vis[Math.max(0, Math.min(vis.length - 1, i + step))];
          if (n) {
            moveCursor(n);
            n.scrollIntoView({ block: 'nearest' });
          }
          sync();
        } else if (e.key === 'Enter') {
          e.preventDefault();
          vis[Math.max(i, 0)]?.querySelector('a')?.click();
        }
      },
    };
  })();

  // The side panel (aside.rail) by keyboard: l enters it on its main action
  // (the primary button) or its first control, j / k step between its shown
  // controls (not hidden, not in a closed <details>), h leaves it for <main>.
  // Each returns the hint to flash, if any. Self-contained: jstest/rail.test.mjs
  // evaluates this block alone.
  window.ermiteRail = (() => {
    const CONTROLS = ['a', 'button', 'select', 'summary', 'input', 'textarea'];
    const reachable = (e) => {
      if (e.disabled || e.closest('[hidden]')) return false;
      if (e.tagName === 'A' && !e.hasAttribute('href')) return false;
      if (e.tagName === 'INPUT' && e.getAttribute('type') === 'hidden') return false;
      return !e.getClientRects || e.getClientRects().length > 0;
    };
    const rail = () => document.querySelector('.rail');
    // items walks the panel in document order.
    const items = (r) => {
      const out = [];
      const walk = (e) => {
        for (const c of e.children) {
          if (CONTROLS.includes(c.tagName.toLowerCase())) { if (reachable(c)) out.push(c); }
          else walk(c);
        }
      };
      walk(r);
      return out;
    };
    const inside = (r) => r && r.contains(document.activeElement);
    const go = (e) => { e.focus(); e.scrollIntoView({ block: 'nearest' }); };
    return {
      enter() {
        const r = rail();
        if (!r) return 'no side panel on this page';
        window.ermiteRailPanel?.open(false);
        const list = items(r);
        const target = list.find((e) => e.matches('.btn.primary')) || list[0];
        if (!target) return 'nothing to act on in the side panel';
        go(target);
        return 'side panel · j k move · enter act · h back';
      },
      leave() {
        if (inside(rail())) {
          window.ermiteRailPanel?.close(false);
          document.getElementById('main')?.focus({ preventScroll: true });
        }
      },
      // step moves d controls within the panel; false when the focus is not in it.
      step(d) {
        const r = rail();
        if (!inside(r)) return false;
        const list = items(r);
        const i = list.indexOf(document.activeElement);
        const next = list[Math.max(0, Math.min(list.length - 1, i + d))];
        if (next) go(next);
        return true;
      },
    };
  })();

  // The installed app: the service worker (/-/sw.js) is registered once the
  // page has loaded. With it and the manifest the browser offers the install
  // by itself (the address bar of a desktop, the menu or a banner on a phone);
  // the page leaves that offer alone. Self-contained: jstest/install.test.mjs
  // evaluates this block alone.
  window.ermiteInstall = (() => {
    const api = {
      // register installs the service worker; a browser without one, or a
      // refusal, leaves the site working as before.
      register() {
        if (!navigator.serviceWorker) return Promise.resolve(null);
        return navigator.serviceWorker.register('/-/sw.js', { scope: '/' }).catch(() => null);
      },
    };
    if (document.readyState === 'complete') api.register();
    else addEventListener('load', () => api.register(), { once: true });
    return api;
  })();

  // The hidden lines of a diff: a row .gap holds a button that loads them
  // (/context); the rows that come back replace the gap in the table of each
  // layout (the unified and the split tables hold one row each for it). A
  // file whose lines are all loaded has no gap left.
  window.ermiteGaps = (() => {
    const pending = new Map();
    // selectLoaded marks the loaded rows that fall in the range of lines the
    // URL selects (?on=new:21-149:a.go, a shift + click), as the server marks
    // the rows it sent: the range stays one block once its hidden lines show.
    // The loaded rows are context lines, the same on both sides.
    function selectLoaded(file, rows) {
      const m = /^(new|old):(?:(\d+)-)?(\d+):(.+)$/.exec(new URLSearchParams(location.search).get('on') || '');
      // data-file is the path comments name (the new path of a rename), as ?on=
      if (!m || file.dataset.file !== m[4]) return;
      const end = Number(m[3]);
      const start = m[2] ? Number(m[2]) : end;
      for (const r of rows) {
        const cells = [...r.querySelectorAll('td')];
        // unified: old, new, mark, text; split: old side, then new side
        const num = Number((cells.length === 4 ? cells[m[1] === 'old' ? 0 : 1] : cells[m[1] === 'old' ? 0 : 3])?.textContent.trim());
        if (!(num >= start && num <= end)) continue;
        if (cells.length === 4) r.classList.add('sel');
        else for (const c of cells) c.classList.add('sel');
      }
    }
    // load fills the gap the button is in, in both tables of its file.
    function load(btn) {
      const src = btn.dataset.src;
      const row = btn.closest('tr.gap');
      const file = row?.closest('[data-file]');
      if (!src || !file) return Promise.resolve(0);
      if (pending.has(src)) return pending.get(src);
      const key = row.dataset.gap;
      const table = btn.closest('table');
      const focused = document.activeElement === btn;
      btn.disabled = true;
      const p = fetch(src, { headers: { Accept: 'text/html' }, credentials: 'same-origin' })
        .then(async (res) => {
          if (!res.ok) throw new Error('loading the hidden lines: ' + res.status);
          const t = document.createElement('template');
          t.innerHTML = await res.text();
          let n = 0;
          for (const table of file.querySelectorAll('table.dt')) {
            const kind = table.classList.contains('spl') ? 'spl' : 'uni';
            const from = t.content.querySelector('tbody[data-for="' + kind + '"]');
            const at = [...table.querySelectorAll('tr.gap')].find((r) => r.dataset.gap === key);
            if (!from || !at) continue;
            const rows = [...from.children].map((r) => r.cloneNode(true));
            n = Math.max(n, rows.filter((r) => !r.classList.contains('gap')).length);
            selectLoaded(file, rows.filter((r) => !r.classList.contains('gap')));
            at.replaceWith(...rows);
          }
          // The focus was on the button, which is gone: on the gap that is
          // left in the same table, else on the content.
          if (focused && (document.activeElement === btn || document.activeElement === document.body)) {
            const next = [...(table?.querySelectorAll('tr.gap') || [])].find((r) => r.dataset.gap === key)?.querySelector('button');
            if (next) next.focus({ preventScroll: true });
            else document.getElementById('main')?.focus({ preventScroll: true });
          }
          return n;
        })
        .catch((err) => {
          btn.disabled = false;
          window.ermite?.flash?.(err.message, 4000);
          return -1;
        })
        .finally(() => pending.delete(src));
      pending.set(src, p);
      return p;
    }
    // file loads every gap of a file, until none is left (a long gap comes
    // back with a gap for the rest). A gap already loading is waited for.
    // done is false when a load failed (it said why) or the file never ran
    // out of gaps.
    async function file(f) {
      let lines = 0;
      for (let guard = 0; guard < 1000; guard++) {
        const btn = f.querySelector('tr.gap button[data-src]');
        if (!btn) return { done: true, lines };
        const n = await load(btn);
        if (n < 0) return { done: false, lines };
        if (btn.isConnected) {
          // an answer that did not take the gap's place: stop, not loop
          window.ermite?.flash?.('some hidden lines could not be shown', 4000);
          return { done: false, lines };
        }
        lines += n;
      }
      window.ermite?.flash?.('the file is too long to show every line at once', 4000);
      return { done: false, lines };
    }
    // current is the file in view: the one the table of contents marks, else
    // the last whose top is above the top third of the window.
    function current() {
      const a = document.querySelector('.files a[aria-current="true"]');
      const marked = a && document.getElementById(a.hash.slice(1));
      if (marked?.matches('[data-file]')) return marked;
      const files = [...document.querySelectorAll('[data-file]')];
      return files.findLast((f) => f.getBoundingClientRect().top < innerHeight / 3) ?? files[0] ?? null;
    }
    addEventListener('click', (e) => {
      const btn = e.target.closest?.('tr.gap button[data-src]');
      if (btn) load(btn);
    });
    return { load, file, current };
  })();

  // The preference "single-character shortcuts" (WCAG 2.1.4): off, the keys
  // that are one printable character (j, k, s, ?, :, G, 1-9 in the merge menu,
  // …) do nothing. Shortcuts with ctrl or cmd, escape, enter and the arrows
  // keep working. The choice is kept by ermiteStore ("keys-off": '1' when off)
  // and is made in the help dialog (a checkbox) or the palette (an action).
  // Self-contained with store.js: jstest/a11y.test.mjs evaluates this block.
  window.ermiteKeys = (() => {
    const pref = window.ermiteStore.pref('keys-off', { values: ['1', ''], fallback: '' });
    const isOff = () => pref.get() === '1';
    // apply shows the state: the checkbox and the note of the help dialog,
    // and the label of the palette action.
    function apply() {
      const off = isOff();
      const box = document.getElementById('keys-off');
      if (box) box.checked = off;
      const note = document.getElementById('keys-note');
      if (note) {
        note.textContent = off
          ? 'Single-key shortcuts are off: only ctrl k and esc, enter and the arrows work. Turn them on again here.'
          : 'Single-key shortcuts are on. ctrl k and esc work whatever this says.';
      }
      const act = document.querySelector('#cmd-list [data-fire="keys"] .lbl');
      if (act) act.textContent = off ? 'turn single-key shortcuts on' : 'turn single-key shortcuts off';
    }
    function set(v) {
      pref.set(v ? '1' : '');
      apply();
    }
    pref.watch(apply);
    apply();
    return {
      off: isOff,
      set,
      apply,
      // blocks says whether the preference turns this key off.
      blocks: (e) => isOff() && e.key.length === 1,
    };
  })();

  // The wide mode (w, on every page): the work area takes the whole width of
  // the screen, the rail at the right edge and the content in the rest.
  // The choice is kept by ermiteStore ("wide": '1' when wide) and shown
  // as html.wide, which the styles follow. Another tab's change applies here
  // at once.
  window.ermiteWide = (() => {
    const pref = window.ermiteStore.pref('wide', { values: ['1', ''], fallback: '' });
    function apply() {
      const wide = pref.get() === '1';
      document.documentElement.classList.toggle?.('wide', wide);
    }
    function toggle() {
      pref.set(pref.get() === '1' ? '' : '1');
      apply();
    }
    pref.watch(apply);
    apply();
    return { toggle, apply };
  })();

  // The theme switch: the header button [data-theme-switch] cycles the theme
  // of ermiteTheme (store.js, which applies it before the first paint):
  // auto → light → dark → auto. Its icon, label and title say the current
  // mode and the next one; a click flashes the new mode in the hint (a live
  // region). Another tab's change applies here at once, and on a page back
  // from the back/forward cache.
  // Self-contained with store.js: jstest/theme.test.mjs evaluates this block.
  window.ermiteThemeSwitch = (() => {
    const T = window.ermiteTheme;
    const icons = { auto: 'i-sun-moon', light: 'i-sun', dark: 'i-moon' };
    function apply() {
      const mode = T.apply();
      const label = `theme: ${mode} (switch to ${T.next(mode)})`;
      for (const b of document.querySelectorAll('[data-theme-switch]')) {
        b.setAttribute('aria-label', label);
        b.setAttribute('title', label);
        const ico = b.querySelector('.ico');
        if (ico) ico.className = 'ico ' + icons[mode];
      }
    }
    function cycle() {
      const mode = T.next(T.get());
      T.set(mode);
      apply();
      window.ermite?.flash('theme: ' + mode);
    }
    addEventListener('click', (e) => {
      if (e.target.closest?.('[data-theme-switch]')) cycle();
    });
    addEventListener('pageshow', (e) => { if (e.persisted) apply(); });
    T.watch(apply);
    apply();
    return { cycle, apply };
  })();

  // The menus of the bars (<details class="menu">: the diff view, the merge
  // menu): closing one hands the focus back to its button when it was inside,
  // so that a keyboard user keeps their place.
  function closeMenu(d) {
    const had = d.contains(document.activeElement);
    d.open = false;
    if (had) $('summary', d)?.focus();
  }
  // closeMenus closes every open menu (escape); true when one was open.
  function closeMenus() {
    const open = $$('details.menu[open]');
    for (const d of open) closeMenu(d);
    return open.length > 0;
  }

  // 1. Keys.
  const single = { j: 'j', k: 'k', G: 'bottom', '/': 'filter', '?': 'help', b: 'refs', f: 'cmd', ':': 'cmd', y: 'permalink',
    I: 'inbox', n: 'next', h: 'left', l: 'right', d: 'split', u: 'unified', x: 'collapse', w: 'wide', e: 'expand', E: 'expandAll', Enter: 'open', Escape: 'esc',
    // the merge request page (mr.js): the merge menu, mark read
    M: 'merge', R: 'read' };
  // Section keys are the second letter of the g sequence.
  const goto = { h: 'gh', s: 's', f: 'f', c: 'c', b: 'b', m: 'm', i: 'i', r: 'r', a: 'a', w: 'w', d: 'd', n: 'n', g: 'top' };
  let pending = 0;
  let pendingTimer = 0;
  addEventListener('keydown', (e) => {
    // The phone panel blocks page shortcuts but keeps its focus keys.
    if ($('.rail[aria-modal="true"]') && (e.ctrlKey || e.metaKey || e.altKey || !['h', 'j', 'k', 'l', 'Enter'].includes(e.key))) { pending = 0; return; }
    const typing = e.target.closest('input:not([type=checkbox], [type=radio], [type=submit], [type=button]), textarea, select, [contenteditable]');
    // ctrl k / cmd k opens the palette; in a field only cmd k, so that the
    // field keeps ctrl k (kill to end of line on macOS).
    if ((e.metaKey || (e.ctrlKey && !typing)) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === 'k') { e.preventDefault(); pending = 0; return ermite.fire('cmd'); }
    if (e.ctrlKey || e.metaKey || e.altKey) return;
    const mr = window.ermiteMR;
    if (e.key === 'Escape') {
      pending = 0;
      if (closeMenus() || mr?.leaveFiles()) return;
      if (typing) e.target.blur();
      return ermite.fire('esc');
    }
    // Single-character shortcuts turned off: only the keys above work.
    if (window.ermiteKeys.blocks(e)) { pending = 0; return; }
    // An open merge menu takes its keys (1-9, D) before the field check: its
    // radios and its checkbox hold the focus.
    if (mr?.menuKey(e)) return;
    if (typing) return;
    // An open dialog takes only the keys that move between dialogs: the page
    // behind it does not react (scripted clicks would go through inert).
    if ($('dialog[open]') && !['?', 'b', ':', 'f', 'Enter'].includes(e.key)) { pending = 0; return; }
    if (e.key === 'Enter' && e.target.closest('a, button, summary')) return;
    // Some layouts report lowercase e.key even with Shift. Uppercase actions
    // also interrupt a pending g rather than being swallowed by it.
    const actionKey = e.shiftKey ? e.key.toUpperCase() : e.key;
    if (['G', 'M', 'R', 'E', 'I'].includes(actionKey)) {
      pending = 0;
      if (actionKey === 'I' && !$('[data-inbox]')) return;
      e.preventDefault();
      return ermite.fire(single[actionKey]);
    }
    if (pending) {
      const name = goto[e.key];
      pending = 0;
      if (name) { e.preventDefault(); ermite.fire(name); }
      return;
    }
    if (e.key === 'g') { pending = 1; clearTimeout(pendingTimer); pendingTimer = setTimeout(() => (pending = 0), 1200); return; }
    // The arrows and Home / End are the tree's only while the focus is on one of
    // its rows (they scroll, or move the focus, anywhere else); j k l h are
    // page-level keys, as on the other lists.
    if (!e.shiftKey && e.target.closest?.('#tree-rows') && window.ermiteTree?.arrow(e.key)) { e.preventDefault(); return; }
    const name = single[e.key];
    if (!name || (name === 'inbox' && !$('[data-inbox]'))) return;
    if (e.key !== 'Enter' || !($('dialog[open]') || $('.rail[aria-modal="true"]'))) e.preventDefault();
    ermite.fire(name);
  });

  // 2. A [data-fire] element does what the key of that name does (the header
  // buttons, the diff layout links). The link to the refs page works without
  // scripts and is upgraded here to open the dialog; a click with a modifier
  // keeps its meaning (new tab).
  addEventListener('click', (e) => {
    const el = e.target.closest?.('[data-fire]');
    if (!el || e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    ermite.fire(el.dataset.fire);
    // A choice in a menu closes it; the focus goes back to its button.
    const menu = el.closest('details.menu');
    if (menu) closeMenu(menu);
  });
  // Listbox options own the interaction; their anchors are presentation only.
  // Keyboard activation also clicks this wrapper (palette, finder and j/k).
  addEventListener('click', (e) => {
    const target = e.target.closest?.('a[data-href]');
    const list = target?.closest?.('[role="listbox"]');
    if (!list || !['cmd-list', 'finder-list'].includes(list.id) || e.button) return;
    e.preventDefault();
    location.assign(target.dataset.href);
  });

  // A click outside an open menu closes it.
  addEventListener('click', (e) => {
    for (const d of $$('details.menu[open]')) if (!d.contains(e.target)) d.open = false;
  });
  for (const a of $$('a[data-fire="refs"]')) {
    a.setAttribute('aria-haspopup', 'dialog');
    a.setAttribute('aria-controls', 'panel-refs');
  }

  // A login link signs in without a click: its page submits its form once a
  // browser shows it, not while it is prerendered.
  const auto = $('form[data-autosubmit]');
  if (auto) {
    const go = () => auto.requestSubmit();
    if (document.prerendering) document.addEventListener('prerenderingchange', go, { once: true });
    else go();
  }

  // In the app shell the page does not scroll, <main> does: give it focus so arrows,
  // PageUp/PageDown and space scroll the content without a click first.
  if (!location.hash) document.getElementById('main')?.focus({ preventScroll: true });

  // 11. Owner navigation: an a[data-nav] link between owner pages swaps the
  // regions of the page (live stream, nav, view, command panel) in place of a
  // full load. Anything unexpected falls back to a plain load of the link,
  // unless a newer navigation took over.
  window.ermiteNav = (() => {
    let gen = 0;
    // The stream goes first: the old one is torn down before the new view lands.
    const regions = ['.hint-live', '#owner-nav', '#view', '#panel-cmd'];
    const focus = (el) => el?.focus({ preventScroll: true });
    // scroller is what scrolls the page: #main when the shell makes it scroll
    // (overflow-y auto or scroll), else the document.
    const scroller = () => {
      const main = document.querySelector('#main');
      const y = main && getComputedStyle(main).overflowY;
      return y === 'auto' || y === 'scroll' ? main : document.scrollingElement;
    };
    async function go(href, { push = false, replace = false, keepScroll = false, focusHref = '' } = {}) {
      const mine = ++gen;
      const fallback = () => { if (mine === gen) location.assign(href); return false; };
      try {
        // X-Ermite-Nav marks a visit: like a full load, it may renew the session.
        const res = await fetch(href, { credentials: 'same-origin', headers: { Accept: 'text/html', 'X-Ermite-Nav': '1' } });
        if (mine !== gen) return false;
        if (!res.ok || res.redirected) return fallback();
        const page = new DOMParser().parseFromString(await res.text(), 'text/html');
        if (mine !== gen) return false;
        if (!page.querySelector('#view')) return fallback();
        if (regions.some((sel) => !document.querySelector(sel) !== !page.querySelector(sel))) return fallback();
        // Read before the swaps: a shorter new view clamps the scroll.
        const y = scroller().scrollTop;
        for (const sel of regions) {
          const old = document.querySelector(sel), fresh = page.querySelector(sel);
          if (old && fresh) await window.ermiteLive.replaceRegion(old, fresh);
          if (mine !== gen) return false;
        }
        document.title = page.title;
        if (push) {
          history.replaceState({ ermiteNav: 1, y }, '');
          history.pushState({ ermiteNav: 1 }, '', href);
        } else if (replace) history.replaceState({ ermiteNav: 1 }, '', href);
        if (!keepScroll) scroller().scrollTop = 0;
        const link = focusHref && [...document.querySelectorAll('#view a[href]')].find((l) => l.href === focusHref);
        focus(link || document.querySelector('#view h1'));
        if (document.activeElement === document.body) focus(document.querySelector('#main'));
        window.ermiteFit?.all();
        for (const input of document.querySelectorAll('#view input[data-filter]')) {
          if (input.value) window.ermite?.hide(input);
        }
        return true;
      } catch {
        return fallback();
      }
    }
    document.addEventListener('click', (e) => {
      const a = e.target.closest?.('a[data-nav]');
      if (!a || e.defaultPrevented || e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      if ((a.target && a.target !== '_self') || a.hasAttribute('download')) return;
      if (new URL(a.href, location.href).origin !== location.origin) return;
      e.preventDefault();
      const keepScroll = a.dataset.nav === 'keep-scroll';
      const same = a.href === location.href;
      go(a.href, { push: !same, replace: same, keepScroll, focusHref: keepScroll ? a.href : '' });
    });
    if (document.querySelector('#view')) {
      // The popstate handler restores the scroll; the browser must not jump first.
      history.scrollRestoration = 'manual';
      history.replaceState({ ermiteNav: 1 }, '', location.href);
    }
    addEventListener('popstate', async (e) => {
      if (!e.state?.ermiteNav) return;
      const y = e.state.y ?? 0;
      if (await go(location.href, { push: false, keepScroll: true })) scroller().scrollTop = y;
    });
    return { go };
  })();
  // end owner navigation

  // 4. The table of contents of a diff marks the file in view: the last file
  // in the top third of the window, else the last file whose top is above that
  // line (the first file when none is). One observer tracks the files in the
  // band; it reports only when a file enters or leaves it, so a scroll costs
  // nothing in between, and a jump that skips the band is caught by the scan.
  let files = $$('.dfile');
  const links = new Map($$('.files a[href^="#"]').map((a) => [a.hash.slice(1), a]));
  if (files.length && links.size && 'IntersectionObserver' in window) {
    const inBand = new Set();
    let current = null;
    const mark = () => {
      const f = files.findLast((x) => inBand.has(x))
        ?? files.findLast((x) => x.getBoundingClientRect().top < innerHeight / 3)
        ?? files[0];
      if (f === current) return;
      links.get(current?.id)?.removeAttribute('aria-current');
      const a = links.get(f.id);
      a?.setAttribute('aria-current', 'true');
      // The list scrolls on its own: the current file stays in it. Only the
      // list moves, never the page (scrollIntoView would scroll the page to
      // the list when the rail is under the diff).
      const box = a?.closest('.files');
      if (a && box && box.scrollHeight > box.clientHeight && !box.contains(document.activeElement)) {
        const top = a.offsetTop;
        if (top < box.scrollTop) box.scrollTop = top;
        else if (top + a.offsetHeight > box.scrollTop + box.clientHeight) box.scrollTop = top + a.offsetHeight - box.clientHeight;
      }
      current = f;
    };
    const io = new IntersectionObserver((entries) => {
      for (const e of entries) {
        if (e.isIntersecting) inBand.add(e.target);
        else inBand.delete(e.target);
      }
      mark();
    }, { rootMargin: '0px 0px -67% 0px' });
    for (const f of files) io.observe(f);
    // A refreshed MR replaced the rail and the windowed diff. Rebuild once,
    // not once per file (which would make a large file list quadratic).
    ermite.refreshFiles = () => {
      io.disconnect(); inBand.clear(); current = null;
      files = $$('.dfile'); links.clear();
      for (const a of $$('.files a[href^="#"]')) links.set(a.hash.slice(1), a);
      for (const f of files) io.observe(f);
    };
    // A window of files of a merge request came in (mr.js): its files replace
    // placeholders, which the observer and the list knew by element.
    ermite.watchFile = (f, old) => {
      if (old) { io.unobserve(old); inBand.delete(old); }
      files = $$('.dfile');
      for (const x of [...inBand]) if (!x.isConnected) inBand.delete(x);
      if (current && !current.isConnected) current = null;
      io.observe(f);
    };
  }

  // 8. A list of chips on one line ([data-fit], the topics of a home row):
  // the chips that wrap out of sight are hidden and a "…" button after the
  // last one shown names them; pressing it opens the list (data-open) on as
  // many lines as it needs. Self-contained: jstest/fit.test.mjs evaluates
  // this block alone.
  window.ermiteFit = (() => {
    const fit = (ul) => {
      if (ul.hasAttribute('data-open')) return;
      // The … button is kept across fits, so that a refit (a resize) does not
      // take the focus from it.
      let more = ul.querySelector(':scope > li.more');
      let btn = more?.firstElementChild;
      const focused = !!btn && document.activeElement === btn;
      more?.remove();
      const chips = [...ul.children];
      for (const li of chips) li.hidden = false;
      const top = chips[0]?.offsetTop;
      if (top === undefined || chips.at(-1).offsetTop === top) {
        // Everything fits now: a focused … button hands the focus to the
        // last chip.
        if (focused && chips.length) {
          chips.at(-1).setAttribute('tabindex', '-1');
          chips.at(-1).focus({ preventScroll: true });
        }
        return;
      }
      if (!more) {
        more = document.createElement('li');
        more.className = 'more';
        btn = document.createElement('button');
        btn.type = 'button';
        btn.textContent = '…';
        more.append(btn);
      }
      ul.append(more);
      if (focused) btn.focus({ preventScroll: true });
      // Keep the chips of the first line, then drop from the end until the
      // … chip fits there too.
      let shown = chips.findIndex((li) => li.offsetTop !== top);
      for (const li of chips.slice(shown)) li.hidden = true;
      while (shown > 0 && more.offsetTop !== top) chips[--shown].hidden = true;
      const rest = chips.slice(shown).map((li) => li.textContent);
      btn.title = rest.join(', ');
      btn.setAttribute('aria-label', 'show ' + rest.length + ' more: ' + rest.join(', '));
    };
    // open shows every chip of the list of the … button pressed.
    const open = (btn) => {
      const ul = btn.closest('[data-fit]');
      if (!ul) return;
      const item = btn.closest('li');
      // The focus goes to the first chip that was hidden, now shown.
      const next = [...ul.children].find((li) => li.hidden);
      ul.setAttribute('data-open', '');
      item.remove();
      for (const li of ul.children) li.hidden = false;
      if (next) {
        next.setAttribute('tabindex', '-1');
        next.focus({ preventScroll: true });
      }
    };
    const all = (root = document) => {
      for (const ul of root.querySelectorAll('[data-fit]')) fit(ul);
    };
    return { fit, all, open };
  })();
  addEventListener('click', (e) => {
    const btn = e.target.closest?.('[data-fit] > li.more > button');
    if (btn) window.ermiteFit.open(btn);
  });
  {
    window.ermiteFit.all();
    // Widths change with the window and when the fonts arrive; one frame per
    // burst. Always listening: a live update can bring the first list.
    let pending = 0;
    const again = () => {
      if (pending) return;
      pending = requestAnimationFrame(() => { pending = 0; window.ermiteFit.all(); });
    };
    addEventListener('resize', again);
    document.fonts?.ready.then(again);
  }

  // 5. A failure of a handler or of a request (htmx logs it to the console
  // already) is shown, so that a key that does nothing is not a mystery.
  addEventListener('htmx:error', (e) => {
    if (e.target.closest?.('.hint-live')) return; // the stream says so itself ("live updates paused")
    const err = e.detail?.error;
    flash('something went wrong' + (err?.message ? ': ' + err.message : ''), 4000);
  });
})();

// Daily pulse values: delegated events also cover live-replaced home rows.
(() => {
  let active, index, bubble, guide, frame = 0, nextID = 0;
  let position;
  const statuses = new WeakMap();
  const figure = (target) => target.closest?.('figure.repo-pulse');
  const hide = () => {
    cancelAnimationFrame(frame); frame = 0;
    bubble?.remove(); guide?.remove();
    const status = statuses.get(active);
    if (status) status.textContent = '';
    active = bubble = guide = null;
  };
  const upgradeFigure = (el) => {
    if (el.dataset.js !== undefined) return;
    el.tabIndex = 0; el.dataset.js = '';
    const hint = document.createElement('span');
    hint.className = 'sr'; hint.id = 'pulse-hint-' + ++nextID;
    hint.textContent = 'Use left and right arrow keys to read each day';
    const status = document.createElement('span');
    status.className = 'sr'; status.id = 'pulse-status-' + nextID;
    status.setAttribute('aria-live', 'polite');
    status.setAttribute('aria-atomic', 'true');
    statuses.set(el, status);
    el.setAttribute('aria-describedby', [el.getAttribute('aria-describedby'), hint.id].filter(Boolean).join(' '));
    el.append(hint, status);
  };
  const upgrade = (root) => {
    if (root.matches?.('figure.repo-pulse')) upgradeFigure(root);
    root.querySelectorAll?.('figure.repo-pulse').forEach(upgradeFigure);
  };
  upgrade(document);
  window.ermitePulses = () => upgrade(document);
  new MutationObserver((records) => {
    if (active && !active.isConnected) hide();
    for (const record of records) {
      if (record.target.closest?.('.pulse-tooltip')) continue;
      for (const node of record.addedNodes) {
        if (!node.closest?.('.pulse-tooltip')) upgrade(node);
      }
    }
  }).observe(document.body, { childList: true, subtree: true });
  const move = (el, x, y) => {
    position = { el, x, y };
    if (frame) return;
    frame = requestAnimationFrame(() => {
      frame = 0;
      if (!bubble) return;
      const { el, x, y } = position;
      const rect = bubble.getBoundingClientRect();
      const card = el.closest('.repo').getBoundingClientRect();
      const left = Math.max(8, card.left);
      const right = Math.min(innerWidth - 8, card.right);
      bubble.style.left = Math.max(left, Math.min(x + 12, right - rect.width)) + 'px';
      bubble.style.top = Math.max(8, Math.min(y + 16, innerHeight - rect.height - 8)) + 'px';
    });
  };
  const show = (el, day, x, y, keyboard = false) => {
    const commits = el.dataset.daysCommits.split(',');
    const visitors = el.dataset.daysVisitors?.split(',');
    day = Math.max(0, Math.min(commits.length - 1, day));
    const changed = active !== el || index !== day;
    if (active !== el) hide();
    active = el; index = day;
    if (!bubble) {
      bubble = document.createElement('div');
      bubble.className = 'pulse-tooltip';
      bubble.setAttribute('aria-hidden', 'true');
      document.body.append(bubble);
      guide = document.createElementNS('http://www.w3.org/2000/svg', 'line');
      guide.classList.add('pulse-guide');
      guide.setAttribute('y1', '0'); guide.setAttribute('y2', '64');
      guide.setAttribute('aria-hidden', 'true');
      el.querySelector('svg').append(guide);
    }
    let label;
    if (changed || keyboard) {
      const date = new Date(el.dataset.end + 'T00:00:00Z');
      date.setUTCDate(date.getUTCDate() - (commits.length - 1 - day));
      label = date.toLocaleDateString(undefined, { day: 'numeric', month: 'short', timeZone: 'UTC' });
    }
    if (changed) {
      const gx = day / (commits.length - 1) * Number(el.dataset.endX);
      guide.setAttribute('x1', gx); guide.setAttribute('x2', gx);
      const heading = document.createElement('div');
      heading.textContent = label;
      bubble.replaceChildren(heading);
      const row = (kind, value) => {
        const line = document.createElement('div');
        const swatch = document.createElement('span');
        swatch.className = 'pulse-swatch pulse-swatch-' + kind;
        line.append(swatch, document.createTextNode(value + ' ' + kind));
        bubble.append(line);
      };
      row('commits', commits[day]);
      if (visitors) row('visitors', visitors[day]);
    }
    if (keyboard) {
      const text = label + ': ' + commits[day] + ' commits' + (visitors ? ', ' + visitors[day] + ' visitors' : '');
      const status = statuses.get(el);
      if (status && status.textContent !== text) status.textContent = text;
    }
    move(el, x, y);
  };
  const atPointer = (e) => {
    const el = figure(e.target);
    if (!el || !e.target.closest('svg')) return;
    const svg = el.querySelector('svg');
    const point = new DOMPoint(e.clientX, e.clientY).matrixTransform(svg.getScreenCTM().inverse());
    const day = Math.round(point.x / Number(el.dataset.endX) * (el.dataset.daysCommits.split(',').length - 1));
    show(el, day, e.clientX, e.clientY);
  };
  document.addEventListener('pointermove', (e) => { if (e.pointerType !== 'touch') atPointer(e); });
  document.addEventListener('pointerout', (e) => {
    if (e.pointerType !== 'touch' && figure(e.target) === active && !active?.contains(e.relatedTarget)) hide();
  });
  document.addEventListener('pointerdown', (e) => {
    if (e.pointerType === 'touch') { hide(); atPointer(e); }
    else if (!figure(e.target)) hide();
  });
  document.addEventListener('focusout', (e) => { if (figure(e.target) === active) hide(); });
  document.addEventListener('keydown', (e) => {
    const el = figure(e.target);
    if (!el || !['ArrowLeft', 'ArrowRight', 'Escape'].includes(e.key)) return;
    e.preventDefault(); e.stopPropagation();
    if (e.key === 'Escape') return hide();
    const n = el.dataset.daysCommits.split(',').length;
    const day = active === el ? index + (e.key === 'ArrowLeft' ? -1 : 1) : n - 1;
    const rect = el.getBoundingClientRect();
    show(el, day, rect.left + Math.max(0, Math.min(n - 1, day)) / (n - 1) * rect.width * Number(el.dataset.endX) / 600, rect.top, true);
  });
  document.addEventListener('scroll', hide, true);
  window.addEventListener('resize', hide);
})();

// ermiteLive applies the fragments of the event stream (/-/events, see
// internal/adapters/web/events.go). A fragment is a top-level element with an
// id: it replaces the element of the page that has the same id. A slot
// (data-slot: the place of a banner, a persistent status region) keeps its element and only gets the
// children of the fragment, so that screen readers announce the change. A
// refresh signal (and a gap on a marked page) re-reads the page after a short
// randomized delay and morphs only its [id][data-live-region] elements, plus
// the optional rail, keeping the edited fields and syncing the ref of the
// header; a page without marked regions reloads. After a re-read, the home rows
// with newer activity are marked for a minute. A stream the
// server refuses on reconnection (the repository is gone, the session ended)
// makes the page reload.
window.ermiteLive = (() => {
  // A refresh scheduler has one request in flight and a dirty bit for signals
  // received during that request. A signal rides a timer already waiting:
  // restarting it would let a steady flow starve the refresh on every page,
  // MR included. resume() (typing) does restart it. Drafts are checked again
  // after the fetch: typing while the network is slow is safe too.
  // delay may be a number or a function, for jitter and retry backoff.
  // failed() returns true to retry; anything else stops the current dirty run.
  function refresher({ blocked = () => false, fetchPage, apply, notice = () => {}, failed, delay = 300 }) {
    let timer = 0, busy = false, pending = false, generation = 0;
    const actions = new Map();
    const active = (request) => request === undefined
      ? [...actions.values()].some(Boolean)
      : actions.has(request);
    const stale = (started) => active() || generation !== started;
    const schedule = (restart = true) => {
      if (timer && !restart) return;
      clearTimeout(timer);
      timer = setTimeout(run, typeof delay === 'function' ? delay() : delay);
    };
    async function run() {
      timer = 0;
      if (busy || !pending || active()) return;
      if (blocked()) { notice(true); return; }
      busy = true;
      pending = false;
      const started = generation;
      try {
        const page = await fetchPage();
        if (stale(started)) { pending = true; return; }
        if (blocked()) { pending = true; notice(true); return; }
        if (await apply(page, () => !stale(started)) === false) { pending = true; notice(true); }
        else notice(false);
      } catch (error) {
        if (stale(started)) pending = true;
        else if (blocked()) { pending = true; notice(true); }
        else if (failed(error) === true) pending = true;
        else { pending = false; clearTimeout(timer); timer = 0; }
      }
      finally {
        busy = false;
        if (pending && !blocked() && !active()) schedule();
      }
    }
    return {
      actionStarted(request, refresh = true) {
        actions.set(request, refresh ? 1 : 0);
        if (refresh) { generation++; pending = true; }
        clearTimeout(timer); timer = 0;
      },
      actionFinished(request) {
        if (!actions.has(request)) return false;
        const refresh = actions.get(request);
        actions.delete(request);
        if (refresh) {
          generation++;
          pending = true;
          if (!active()) schedule();
        }
        return true;
      },
      request() { pending = true; schedule(false); },
      resume() { if (pending) schedule(); },
      pending() { return pending || busy; },
      active,
    };
  }

  let connection = null;
  window.addEventListener?.('htmx:sse:after:connection', (event) => {
    if (event.target.matches?.('.hint-live')) connection = event.detail.connection;
  });
  let reloadTimer = 0;
  let stopped = false;
  // The page's own actions (htmx action forms) already show their result: a
  // refresh of the event they cause is not announced while one is in flight and
  // for OWN_GRACE after it settles.
  const OWN_GRACE = 3000;
  let ownInFlight = 0;
  let ownUntil = 0;
  const isAction = (ctx) => ctx?.sourceElement?.matches?.('form[hx-post][hx-swap="none"]');
  // MR has its own scheduler and action hooks. The scheduler's map is the one
  // membership record; finishing never re-reads the form's attributes.
  let pageRefresh;
  // A reload that must happen, once the page's own actions have settled.
  let reloadDue = false;
  window.addEventListener?.('htmx:before:request', (event) => {
    const ctx = event.detail?.ctx;
    if (!isAction(ctx) || pageRefresh?.active(ctx)) return;
    ownInFlight++;
    clearTimeout(reloadTimer);
    reloadTimer = 0;
    pageRefresh.actionStarted(ctx, regions().length > 0 || pageRefresh.active());
  });
  window.addEventListener?.('htmx:finally:request', (event) => {
    const ctx = event.detail?.ctx;
    if (!pageRefresh?.active(ctx)) return;
    ownInFlight = Math.max(0, ownInFlight - 1);
    ownUntil = Date.now() + OWN_GRACE;
    pageRefresh.actionFinished(ctx);
    if (reloadDue && !ownInFlight) window.ermiteLive.reload();
  });
  const ownAction = () => ownInFlight > 0 || Date.now() < ownUntil;
  const regions = (root = document) => [...root.querySelectorAll('[id][data-live-region]')].filter((el) => el.id);
  // A stream that drops and comes back within LOST_AFTER (a proxy or the
  // server closing it, a network hiccup) is not worth a message.
  const LOST_AFTER = 5000;
  let lostTimer = 0;
  // The focus survives a swap. focusables are the controls of a fragment in
  // document order; where(root) says which one has the focus (its id, else its
  // tag and href or name, and its index among the controls) and refocus finds
  // it again in the element that replaced root.
  const FOCUSABLE = 'a[href], button:not([disabled]), input:not([type=hidden]):not([disabled]), select:not([disabled]), textarea:not([disabled]), summary, [tabindex]';
  // shown: not inside a hidden element (a filtered row, a folded block); the
  // browser refuses the focus there.
  const shown = (e) => !e.closest('[hidden]') && (!e.checkVisibility || e.checkVisibility());
  // keepOpen copies the disclosure state of old onto el, its fresh copy. An
  // open details keeps its state when it has an id or has an ancestor with an
  // id; the key is that ancestor's id plus the details' index among its
  // details children. Fragment swaps keep their existing rule that menus
  // (details.menu) are not kept; a whole-page refresh keys every details. The
  // return value is the id of the "more" summary (<li id>-more) of the row
  // whose open menu held the focus, or ''.
  const copyOpen = (old, el, all = false) => {
    let menuOf = '';
    if (all) {
      // Enumerate each side once. A details is keyed by its id, or by its
      // nearest identified ancestor and its ordinal among that owner's details.
      const keyed = (root) => {
        const nodes = [...root.querySelectorAll('details')];
        if (root.tagName === 'DETAILS') nodes.unshift(root);
        const out = new Map(), ordinals = new Map();
        for (const d of nodes) {
          if (d.id) { out.set('id:' + d.id, d); continue; }
          let owner = d.parentElement;
          while (owner && !owner.id) owner = owner.parentElement;
          if (!owner) continue;
          const ordinal = ordinals.get(owner.id) || 0;
          ordinals.set(owner.id, ordinal + 1);
          out.set('owner:' + owner.id + ':' + ordinal, d);
        }
        return out;
      };
      const fresh = keyed(el);
      for (const [key, d] of keyed(old)) {
        const same = fresh.get(key);
        if (!same) continue;
        if (d.hasAttribute('open')) same.setAttribute('open', '');
        else same.removeAttribute('open');
      }
      return menuOf;
    }
    const items = [...el.querySelectorAll('li')];
    if (el.tagName === 'LI') items.push(el);
    const twin = (li) => {
      const fresh = items.find((e) => e.id === li.id);
      return [...(fresh?.children || [])].find((c) => c.tagName === 'DETAILS' && !c.matches('.menu'));
    };
    for (const d of old.querySelectorAll('details')) {
      if (d.matches('.menu')) continue;
      const li = d.parentElement;
      if (li?.tagName !== 'LI' || !li.id) continue;
      const same = twin(li);
      if (!same) continue;
      if (d.hasAttribute('open')) same.setAttribute('open', '');
      else same.removeAttribute('open');
    }
    const fresh = [el, ...el.querySelectorAll('details[id]')];
    for (const d of old.querySelectorAll('details[id]')) {
      if (d.matches('.menu')) continue;
      const same = fresh.find((e) => e.tagName === 'DETAILS' && e.id === d.id);
      if (!same) continue;
      if (d.hasAttribute('open')) same.setAttribute('open', '');
      else same.removeAttribute('open');
    }
    for (const open of old.querySelectorAll('details.menu[open]')) {
      const row = open.closest('li');
      if (row?.id && open.contains(document.activeElement)) menuOf = row.id + '-more';
    }
    return menuOf;
  };
  // Fragment swaps and action morphs keep their original two-argument hook.
  const keepOpen = (old, el) => copyOpen(old, el);
  // An action answered with a morph of a [data-keep-open] element keeps its
  // disclosures as the live swap does.
  window.addEventListener('htmx:before:swap', (e) => {
    for (const task of e.detail.tasks || []) {
      const target = typeof task.target === 'string' ? document.querySelector(task.target) : task.target;
      if (!target?.id || !target.matches?.('[data-keep-open]')) continue;
      const incoming = [...(task.fragment?.children || [])].find((n) => n.id === target.id);
      if (incoming) keepOpen(target, incoming);
    }
  });
  const focusables = (root) => [...root.querySelectorAll(FOCUSABLE)].filter(shown);
  // take focuses e and says whether the focus is there now.
  const take = (e) => { e.focus({ preventScroll: true }); return document.activeElement === e; };
  const where = (root) => {
    const a = document.activeElement;
    if (!a || a === document.body || !root.contains(a)) return null;
    if (a === root) return { self: true };
    const all = focusables(root);
    return { id: a.id, tag: a.tagName, href: a.getAttribute('href'), name: a.getAttribute('name'), index: all.indexOf(a) };
  };
  const refocus = (root, w) => {
    if (w.self) return root.focus({ preventScroll: true });
    const all = focusables(root);
    const same = (e) => e.tagName === w.tag;
    const target =
      (w.id && all.find((e) => e.id === w.id)) ||
      (w.href != null && all.find((e) => same(e) && e.getAttribute('href') === w.href)) ||
      (w.name != null && all.find((e) => same(e) && e.getAttribute('name') === w.name)) ||
      (all[w.index] && same(all[w.index]) && all[w.index]) ||
      all[0];
    if (target) target.focus({ preventScroll: true });
    else if (root.hasAttribute('tabindex')) root.focus({ preventScroll: true });
  };
  const setState = (s) => { const el = document.querySelector('.hint-live'); if (el) el.dataset.state = s; };
  // fitIn lays out the one-line chip lists of a fragment now in the page.
  const fitIn = (el) => { for (const ul of el.querySelectorAll('[data-fit]')) window.ermiteFit?.fit(ul); };
  // The row cursor is identified by its row id, else by its first link.
  const cursorState = () => {
    const cursor = document.querySelector('[data-rows] > [data-cursor]');
    return cursor?.id || cursor?.querySelector('a')?.getAttribute('href');
  };
  // restoreCursor puts the cursor back on its row, else on the first row shown:
  // a cursor on a hidden row would open what the reader does not see.
  const restoreCursor = (key) => {
    const rows = [...document.querySelectorAll('[data-rows] > *')].filter((r) => !r.closest('.rail'));
    const visible = rows.filter((r) => !r.hidden);
    const back = (key && visible.find((r) => r.id === key || r.querySelector('a')?.getAttribute('href') === key)) || visible[0];
    for (const r of rows) r.toggleAttribute('data-cursor', r === back);
  };
  const reapplyFilters = () => {
    for (const input of document.querySelectorAll('input[data-filter]')) {
      if (input.value) window.ermite?.hide(input);
    }
  };
  // pageReads is how a refresher reads a page, for this module and for mr.js.
  // A retryable failure asks the scheduler for another turn; all other
  // failures mean that this URL no longer represents the same page. The wait the
  // server asked for also holds for a read that an action has superseded.
  function pageReads() {
    let retryDelay = 0;
    let failures = 0;
    const retry = (header) => {
      const seconds = typeof header === 'string' && /^\d+$/.test(header) ? Number(header) : NaN;
      retryDelay = Number.isFinite(seconds)
        ? Math.min(2000000000, Math.max(1000, seconds * 1000))
        : Math.min(30000, 1000 * 2 ** failures++);
      throw Object.assign(new Error('live refresh retry'), { retry: true });
    };
    return {
      // read returns the HTML at url.
      async read(url, headers = {}) {
        retryDelay = 0;
        let res;
        try {
          res = await fetch(url, { credentials: 'same-origin', signal: AbortSignal.timeout(30000),
            headers: { Accept: 'text/html', ...headers } });
        } catch { retry(); }
        if (res.redirected) throw new Error('live refresh redirected');
        if (res.status === 429 || res.status === 503) retry(res.headers?.get?.('Retry-After'));
        if (!res.ok) throw new Error('live refresh refused');
        try { return await res.text(); } catch { retry(); }
      },
      // succeeded ends the backoff: a read was applied.
      succeeded() { failures = 0; },
      failed(error) {
        if (error?.retry) return true;
        window.ermiteLive.reload(true);
        return false;
      },
      delay: () => retryDelay || 300 + Math.floor(Math.random() * 701),
    };
  }
  const reads = pageReads();
  const fetchPage = async () => {
    const url = new URL(location.href);
    url.hash = '';
    const html = await reads.read(url.href, { 'HX-Request': 'true' });
    return new DOMParser().parseFromString(html, 'text/html');
  };
  const pageScroller = () => {
    const main = document.querySelector('#main');
    const overflow = main && globalThis.getComputedStyle?.(main).overflowY;
    return overflow === 'auto' || overflow === 'scroll' ? main : document.scrollingElement;
  };
  // regionHTML is what a region shows, without what the scripts add to it (the
  // panel toggle in the tabs, the marks of htmx).
  const regionHTML = (el) => {
    const copy = el.cloneNode(true);
    for (const node of copy.querySelectorAll('.rail-context')) node.remove();
    // The home rows: their signature, pulse hints, chip button and marks.
    for (const node of copy.querySelectorAll('.signature, .repo-pulse > .sr, [data-fit] > li.more')) node.remove();
    for (const node of copy.querySelectorAll('.repos, .repo, .repo *')) {
      for (const name of ['data-identity', 'data-activity', 'data-layout', 'data-js', 'data-open', 'data-cursor',
        'style', 'tabindex', 'aria-describedby', 'hidden']) node.removeAttribute(name);
    }
    return copy.outerHTML
      .replace(/\sdata-htmx-powered="[^"]*"/g, '')
      .replace(/\shtmx-(?:added|swapping|settling)(?=\s|"|$)/g, '');
  };
  // A home row is new activity for this reader when a re-read brings it, or
  // moves its activity time (data-active) forward; the server cannot know. The
  // mark lasts a minute, through further re-reads.
  const marks = new Map(); // row id -> the timer that ends its mark
  const repoRows = () => [...document.querySelectorAll('#repo-rows > li[id]')];
  // homeState is what a morph of the home list loses or is compared with.
  const homeState = () => new Map(repoRows().map((row) => [row.id, {
    at: Date.parse(row.getAttribute('data-active')) || 0,
    open: !!row.querySelector('[data-fit][data-open]'),
  }]));
  const markActivity = (before) => {
    for (const row of repoRows()) {
      const was = before.get(row.id);
      if (!was || (Date.parse(row.getAttribute('data-active')) || 0) > was.at) {
        const { id } = row;
        clearTimeout(marks.get(id));
        marks.set(id, setTimeout(() => {
          marks.delete(id);
          document.getElementById(id)?.removeAttribute('data-activity');
        }, 60000));
      }
      if (marks.has(row.id)) row.setAttribute('data-activity', '');
      if (was?.open) row.querySelector('[data-fit]')?.setAttribute('data-open', '');
    }
  };
  // announce tells a screen reader that the page changed. The text goes away
  // again, so that the next change is announced too.
  const announce = () => {
    const status = document.getElementById('live-status');
    if (!status || status.textContent) return;
    status.textContent = 'page updated';
    setTimeout(() => { status.textContent = ''; }, 2000);
  };
  // The fields of the refreshed parts, known by their id: what the reader typed
  // or chose there stays, the others take the fresh value.
  const FIELDS = 'input:not([type=hidden]):not([type=file]):not([type=button]):not([type=submit]):not([type=reset]):not([type=image]), select, textarea';
  const toggles = (f) => f.type === 'checkbox' || f.type === 'radio';
  const defaultOptions = (f) => {
    const options = [...f.options];
    const marked = options.some((o) => o.defaultSelected);
    return options.map((o, i) => (marked || f.multiple ? o.defaultSelected : i === 0));
  };
  const fieldState = (f) => {
    if (f.tagName === 'SELECT') {
      const defaults = defaultOptions(f);
      return { edited: [...f.options].some((o, i) => o.selected !== defaults[i]),
        chosen: [...f.options].filter((o) => o.selected).map((o) => o.value) };
    }
    if (toggles(f)) return { edited: f.checked !== f.defaultChecked, checked: f.checked };
    return { edited: f.value !== f.defaultValue, value: f.value };
  };
  const restoreField = (f, state) => {
    if (f.tagName === 'SELECT') {
      const defaults = defaultOptions(f);
      const want = [...f.options].map((o, i) => (state.edited ? state.chosen.includes(o.value) : defaults[i]));
      if (f.multiple) [...f.options].forEach((o, i) => { o.selected = want[i]; });
      else if (want.includes(true)) f.selectedIndex = want.indexOf(true);
    } else if (toggles(f)) f.checked = state.edited ? state.checked : f.defaultChecked;
    else {
      const value = state.edited ? state.value : f.defaultValue;
      if (f.value !== value) f.value = value;
    }
  };
  // The edited ones go last: checking a radio unchecks the others of its group.
  const fieldsOf = (roots) => roots.flatMap((root) => [...root.querySelectorAll(FIELDS)])
    .filter((f) => f.id)
    .map((f) => ({ id: f.id, ...fieldState(f) }))
    .sort((a, b) => a.edited - b.edited);
  const restoreFields = (fields) => {
    for (const state of fields) {
      const f = document.getElementById(state.id);
      if (f) restoreField(f, state);
    }
  };
  // syncHead copies what a fresh page says of the ref shown and lies outside the
  // regions: the data of the body, and the ref button of the header.
  const syncHead = (page) => {
    const data = document.body?.dataset, fresh = page.body?.dataset;
    if (data && fresh) {
      for (const key of ['ref', 'sha', 'paths', 'blob']) {
        if (fresh[key] !== undefined) data[key] = fresh[key];
        else delete data[key];
      }
    }
    for (const sel of ['.hdr .ref .ref-name', '.hdr .ref .sha']) {
      const old = document.querySelector(sel), next = page.querySelector(sel);
      if (old && next) old.textContent = next.textContent;
    }
  };
  async function refreshPage(page, current) {
    const work = document.querySelector('.work');
    const oldRail = work?.querySelector(':scope > aside.rail');
    const freshRail = page.querySelector('.work > aside.rail');
    const currentRegions = regions().filter((old) => old !== oldRail);
    const pairs = currentRegions.map((old) => ({ old, fresh: page.getElementById(old.id) }));
    // A public swap also honours out-of-band directives in its text: they could
    // name an element outside the region being refreshed.
    const oob = '[hx-swap-oob], [data-hx-swap-oob], [hx-preserve], [data-hx-preserve], hx-oob, hx-partial, template[hx]';
    // Nothing may throw after the first morph for a reason that was knowable
    // before it: validate the complete fresh page first. The optional rail is
    // deliberately not a marked region.
    if (pairs.some(({ fresh }) => !fresh || !fresh.hasAttribute('data-live-region'))) {
      throw new Error('live refresh region missing');
    }
    if (freshRail && !work) throw new Error('live refresh rail has no work container');
    if (oldRail && freshRail) pairs.push({ old: oldRail, fresh: freshRail });
    if (pairs.some(({ fresh }) => fresh.matches(oob) || fresh.querySelector(oob))) {
      throw new Error('live refresh region has an out-of-band target');
    }
    if (!current()) return false;
    const active = document.activeElement;
    const focus = active && active !== document.body ? {
      node: active,
      owner: active.parentElement?.closest?.('[id]') || (active.id ? active : null),
      where: where(active.parentElement?.closest?.('[id]') || active),
      rail: oldRail?.contains(active),
    } : null;
    const filters = [...document.querySelectorAll('input[data-filter]')].map((input, index) => (
      { id: input.id, index, value: input.value }
    ));
    const fields = fieldsOf(pairs.map(({ old }) => old));
    const caret = active?.selectionStart != null && active.id ? { id: active.id,
      start: active.selectionStart, end: active.selectionEnd, direction: active.selectionDirection } : null;
    const cursor = cursorState();
    const scroller = pageScroller();
    const scroll = scroller && { left: scroller.scrollLeft, top: scroller.scrollTop };
    const railScroll = oldRail?.scrollTop;
    // What the reader sees: the regions, and the rail without its controls.
    const content = () => [...currentRegions, ...(work?.querySelector(':scope > aside.rail')?.children || [])]
      .filter((el) => !el.matches('.rail-controls')).map(regionHTML).join('');
    const before = content();
    const home = homeState();
    for (const { old, fresh } of pairs) {
      copyOpen(old, fresh, true);
      if (fresh.hasAttribute('autofocus')) fresh.removeAttribute('autofocus');
      window.ermiteComments?.preserveOpen(old, fresh);
      for (const el of fresh.querySelectorAll('[autofocus]')) el.removeAttribute('autofocus');
    }
    if (freshRail && !oldRail) {
      if (freshRail.hasAttribute('autofocus')) freshRail.removeAttribute('autofocus');
      for (const el of freshRail.querySelectorAll('[autofocus]')) el.removeAttribute('autofocus');
    }
    let morphed = false;
    try {
      for (const pair of pairs) {
        if (!current()) return false;
        await window.htmx.swap({ sourceElement: pair.old, target: pair.old,
          text: pair.fresh.outerHTML, swap: 'outerMorph settle:0 transition:false',
          push: false, replace: false, transition: false });
        morphed = true;
        // At once: no frame shows the home rows without layout or signature.
        window.ermiteHomeRows?.();
      }
      if (!current()) return false;
      if (oldRail && !freshRail) await window.htmx.swap({ sourceElement: oldRail, target: oldRail,
        text: '', swap: 'delete settle:0 transition:false', push: false, replace: false, transition: false });
      else if (!oldRail && freshRail) {
        const rail = document.adoptNode(freshRail);
        work?.append(rail);
        window.htmx.process(rail);
      }
      morphed ||= !!oldRail !== !!freshRail;
      if (!current()) return false;
      document.title = page.title;
      syncHead(page);
    } finally {
      if (morphed) {
        const currentFilters = [...document.querySelectorAll('input[data-filter]')];
        for (const f of filters) {
          const input = (f.id && document.getElementById(f.id)) || currentFilters[f.index];
          if (input) input.value = f.value;
        }
        restoreFields(fields);
        // The morph dropped what the scripts add to the home rows.
        window.ermiteHomeRows?.();
        window.ermitePulses?.();
        markActivity(home);
        reapplyFilters();
        if (home.size || repoRows().length) window.ermiteFit?.all();
        restoreCursor(cursor);
        // From the page itself: an interrupted batch may have removed the rail.
        work?.classList.toggle('has-rail', !!work.querySelector(':scope > aside.rail'));
        window.ermiteRailPanel?.refresh();
        // The focus is lost when its element was replaced, and also when it was
        // taken out and put back (the close button of the panel). A focus the
        // reader moved meanwhile is left alone.
        const now = document.activeElement;
        const lost = !now || now === document.body || !now.isConnected;
        if (focus && lost && focus.node.isConnected && shown(focus.node)) focus.node.focus({ preventScroll: true });
        else if (focus && lost) {
          const owner = focus.owner?.isConnected && shown(focus.owner) ? focus.owner : document.getElementById(focus.owner?.id);
          const toggle = focus.rail && document.querySelector('.rail-context');
          if (owner) refocus(owner, focus.where);
          else (toggle && shown(toggle) ? toggle : document.getElementById('main'))?.focus({ preventScroll: true });
        }
        const typing = caret && document.getElementById(caret.id);
        if (typing && document.activeElement === typing) typing.setSelectionRange?.(caret.start, caret.end, caret.direction);
        if (scroller && scroll) {
          scroller.scrollLeft = scroll.left;
          scroller.scrollTop = scroll.top;
        }
        const rail = work?.querySelector(':scope > aside.rail');
        if (rail && railScroll != null) rail.scrollTop = railScroll;
      }
    }
    // Only a batch applied whole gets here.
    reads.succeeded();
    if (!ownAction() && content() !== before) announce();
  }
  pageRefresh = refresher({ fetchPage, apply: refreshPage, failed: reads.failed, delay: reads.delay });
  return {
    refresher,
    syncHead,
    pageReads,
    // keepDisclosures copies the open state of every details of old, menus
    // included, onto fresh.
    keepDisclosures: (old, fresh) => { copyOpen(old, fresh, true); },
    // teardown runs remove, which deletes the stream element. hx-sse has no
    // public close API: its cleanup aborts the fetch, then calls
    // connection.reader.cancel() without catching the AbortError it rejects
    // with. Wrapping that one reader handles exactly this rejection, with no
    // timing window and no global filter.
    async teardown(remove) {
      const reader = connection?.reader;
      if (reader) connection.reader = { cancel: () => reader.cancel().catch(() => {}) };
      return remove();
    },
    resumeStream(element) {
      // The public connection includes id-only messages as well as named ones.
      const id = connection?.lastEventId;
      if (!id) return;
      const url = new URL(element.getAttribute('hx-sse:connect'), location.href);
      url.searchParams.set('after', id);
      element.setAttribute('hx-sse:connect', url.pathname + url.search);
    },
    // htmx 4's public delete swap invokes recursive before:cleanup (including
    // hx-sse's abort/reader.cancel and hx-live's binding disposal). Only an empty
    // string is parsed; the fetched nodes themselves are adopted, never serialized.
    async replaceRegion(old, fresh) {
      if (!old || !fresh) throw new Error('missing refresh region');
      for (const el of fresh.querySelectorAll('[autofocus]')) el.removeAttribute('autofocus');
      const marker = document.createComment('live region');
      old.before(marker);
      const remove = () => window.htmx.swap({ sourceElement: old, target: old, text: '',
        swap: 'delete settle:0 transition:false', push: false, replace: false });
      if (old.matches('.hint-live')) {
        window.ermiteLive.resumeStream(fresh);
        await window.ermiteLive.teardown(remove);
      } else await remove();
      const node = document.adoptNode(fresh);
      marker.replaceWith(node);
      window.htmx.process(node);
    },
    // lost is htmx:sse:close and htmx:sse:error: "live updates paused" shows
    // only if the stream is still down LOST_AFTER later.
    lost() {
      if (lostTimer) return;
      lostTimer = setTimeout(() => { lostTimer = 0; setState('offline'); }, LOST_AFTER);
    },
    // back is htmx:sse:after:connection.
    back() {
      clearTimeout(lostTimer);
      lostTimer = 0;
      setState('live');
    },
    swap(html) {
      const t = document.createElement('template');
      t.innerHTML = html;
      const cursorKey = cursorState();
      for (const el of [...t.content.children]) {
        const old = el.id && document.getElementById(el.id);
        if (old) window.ermiteMR?.touched?.(old);
        const had = old ? where(old) : null; // the focus is inside what is replaced
        if (!old) continue;
        if (old.hasAttribute('data-slot')) {
          old.replaceChildren(...el.childNodes);
          if (had) refocus(old, had);
          continue;
        }
        if (old.hasAttribute('data-cursor')) el.setAttribute('data-cursor', '');
        // data-keep-checks: the checkboxes the user ticked stay ticked.
        if (old.hasAttribute('data-keep-checks')) {
          for (const box of old.querySelectorAll('input[type=checkbox][name]:checked')) {
            const same = el.querySelector(`input[type=checkbox][name="${CSS.escape(box.name)}"]`);
            if (same) same.checked = true;
          }
        }
        // data-keep-open: the rows (li with an id) whose details were open stay
        // open. The menus (details.menu) are not kept; the focus that was in
        // one goes to the "more" summary of the same row (<li id>-more).
        let menuOf = '';
        // rowOf: the row (li with an id) holding the focus, for a control that
        // leaves it (the ⋯ of a row whose run starts).
        const rowOf = old.hasAttribute('data-keep-open') && had ? document.activeElement?.closest?.('li')?.id || '' : '';
        if (old.hasAttribute('data-keep-open')) menuOf = keepOpen(old, el);
        old.replaceWith(el);
        window.htmx?.process(el);
        fitIn(el);
        const more = menuOf && focusables(el).find((e) => e.id === menuOf);
        if (more) take(more);
        else if (had) {
          // A control that left its row hands the focus to the first control of
          // the same row, not to the control at the same index of another one.
          const all = focusables(el);
          const kept = had.id && all.some((e) => e.id === had.id);
          const same = rowOf && !kept && all.find((e) => e.closest('li')?.id === rowOf);
          if (same) take(same);
          else refocus(el, had);
        }
      }
      // The rows may have changed under an active filter: apply it again and
      // keep the cursor on its row while that row is still shown.
      reapplyFilters();
      if (cursorKey) restoreCursor(cursorKey);
    },
    // refresh handles a content-free change signal. It re-reads this URL and
    // morphs only marked regions; pages without any keep the full reload.
    // The merge request page has its own refresher (ermiteMR), which keeps
    // drafts, lazy windows and the scroll.
    refresh() {
      if (document.querySelector('#diffs[data-mr]') && window.ermiteMR) return window.ermiteMR.refresh();
      if (!regions().length) return this.reload();
      pageRefresh.request();
    },
    // A gap reloads pages that still use fragment swaps. The MR page and the
    // marked pages read themselves again.
    gap() {
      const mr = !!document.querySelector('#diffs[data-mr]');
      // Fragments may be lost: nothing shown on the MR page can be trusted.
      if (mr) window.ermiteMR?.forget?.();
      if (mr || regions().length) this.refresh();
      else this.reload();
    },
    // It never interrupts an action of the page: one that starts cancels the
    // timer, and the reload comes back once it settles. With replaceable (a
    // failed page read), the read that follows the action takes its place.
    reload(replaceable = false) {
      if (!replaceable) reloadDue = true;
      if (reloadTimer || ownInFlight) return;
      reloadTimer = setTimeout(() => {
        reloadTimer = 0;
        reloadDue = false;
        if (window.ermiteLive.canReload?.() !== false) location.reload();
      }, 300);
    },
    // error handles htmx:sse:error (detail.status is the status of a refused
    // reconnection). hx-sse retries for ever; a 404 or a 401 will not change by
    // itself, and the fetched page says what is the matter (or has no stream).
    // A page that reloaded for this a moment ago and still gets refused would
    // loop: it stops following the stream instead (see gate).
    error(status) {
      if (status !== 404 && status !== 401) return;
      let last = 0;
      try { last = +sessionStorage.getItem('ermite-live-reload') || 0; } catch { /* no storage: no guard */ }
      if (Date.now() - last < 15000) { stopped = true; return; }
      try { sessionStorage.setItem('ermite-live-reload', String(Date.now())); } catch { /* idem */ }
      this.reload();
    },
    // gate is htmx:sse:before:connection: once stopped, no more attempts.
    gate(event) {
      if (stopped) event.preventDefault();
    },
  };
})();

// Repository identity and the persistent home layout.
(() => {
  // A shared hue for the prefix, with offsets for the individual names.
  function hash(text) {
    let n = 2166136261;
    for (const c of text) n = Math.imul(n ^ c.codePointAt(0), 16777619);
    return n >>> 0;
  }
  // Independent 32-bit values from one hash, one per salt (murmur3 finalizer).
  function mix(h, salt) {
    let x = Math.imul(h ^ Math.imul(salt, 0x9e3779b1), 0x85ebca6b);
    x ^= x >>> 13;
    x = Math.imul(x, 0xc2b2ae35);
    x ^= x >>> 16;
    return x >>> 0;
  }
  const pick = (h, salt, count) => mix(h, salt) % count;
  const unit = (h, salt) => mix(h, salt) / 4294967296;
  function contour(lobes, depth) {
    const points = [];
    for (let j = 0; j < 144; j++) {
      const a = (2 * Math.PI * j) / 144;
      const r = 22 * (1 - depth + depth * Math.cos(lobes * a));
      points.push((r * Math.cos(a)).toFixed(2) + ' ' + (r * Math.sin(a)).toFixed(2));
    }
    return 'M' + points.join('L') + 'Z';
  }
  // The shape of a name: one rosette family, every parameter drawn from the
  // full name. Fewer lobes may dig deeper, so dense rosettes stay legible.
  function signature(name) {
    const h = hash(name);
    const lobes = 3 + pick(h, 1, 7);
    const depth = 0.08 + unit(h, 2) * (0.22 - (lobes - 3) * 0.025);
    const spin = pick(h, 3, 2) ? 1 : -1;
    const count = 5 + pick(h, 4, 4);
    const twist = 0.05 + unit(h, 5) * 0.15;
    const motion = pick(h, 6, 4); // spiral, vortex, zigzag, braid
    const drift = pick(h, 7, 3) - 1; // inner contours rounder, alike or deeper
    const offset = unit(h, 8) * 2 * Math.PI;
    const layers = [];
    for (let layer = 0; layer < count; layer++) {
      const t = layer / (count - 1);
      let angle = layer * twist;
      if (motion === 1) angle = twist * (count - 1) * 1.5 * t * t;
      else if (motion === 2) angle = layer % 2 ? twist * 1.6 : 0;
      else if (motion === 3) angle = layer * twist * 0.5 + (layer % 2 ? Math.PI / lobes : 0);
      layers.push({
        lobes,
        depth: Math.min(0.34, Math.max(0.04, depth * (1 + drift * 0.6 * t))),
        scale: 1 - t * 0.72,
        angle: spin * angle + offset,
        opacity: 1 - t * 0.45,
        fill: layer === count - 1 ? 0.75 : 0.062,
      });
    }
    return layers;
  }
  function identity(element, text) {
    const name = text.trim().toLowerCase();
    const [family, ...parts] = name.split(/[-_.]/);
    const suffix = parts.join('-');
    const n = hash(suffix || family);
    const base = 205 + (hash(family) % 80);
    const shift = [-90, -65, -39, -23, 23, 45, 65, 87][(n >>> 3) % 8];
    const hue = base + (suffix ? shift + Math.min(7, suffix.length) : 0);
    element.dataset.identity = name;
    element.style.setProperty('--hue', hue);
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '-24 -24 48 48');
    svg.setAttribute('class', 'signature');
    svg.setAttribute('aria-hidden', 'true');
    // Layers often share a depth: draw each distinct contour once.
    let depth, d;
    for (const layer of signature(name)) {
      if (layer.depth !== depth) [depth, d] = [layer.depth, contour(layer.lobes, layer.depth)];
      const path = document.createElementNS(svg.namespaceURI, 'path');
      const angle = ((layer.angle * 180) / Math.PI).toFixed(2);
      path.setAttribute('d', d);
      path.setAttribute('transform', `rotate(${angle}) scale(${layer.scale.toFixed(4)})`);
      path.setAttribute('stroke-width', (1.55 / layer.scale).toFixed(3));
      path.setAttribute('stroke-opacity', layer.opacity.toFixed(3));
      path.setAttribute('fill-opacity', layer.fill);
      svg.append(path);
    }
    return svg;
  }

  const crumb = document.querySelector('.crumbs li:first-child a');
  if (crumb) crumb.prepend(identity(document.body, crumb.textContent));

  const list = document.querySelector('#repo-rows');
  const picker = document.querySelector('.layout-switch');
  if (!list || !picker) return;
  const layout = window.ermiteStore.pref('repository-layout', { values: ['grid', 'list'], fallback: 'grid' });
  function select(value) {
    document.querySelector('#repo-rows').dataset.layout = value;
    for (const button of picker.children) button.setAttribute('aria-pressed', button.value === value);
  }
  for (const button of picker.children) {
    button.addEventListener('click', () => {
      select(button.value);
      layout.set(button.value);
    });
  }

  // Keep the release link when it matches the latest tag.
  function decorate(row) {
    const link = row.querySelector?.('.repo-name a');
    if (!link || row.dataset.identity) return;
    link.querySelector?.('.signature')?.remove();
    link.prepend(identity(row, link.textContent));
    const release = row.querySelector('.repo-release');
    const tag = row.querySelector('.repo-tag');
    if (tag && release) tag.hidden = tag.textContent.trim() === release.textContent.trim();
  }
  // Also called after a live refresh: the morph drops the layout and the
  // signatures.
  window.ermiteHomeRows = () => {
    const rows = document.querySelector('#repo-rows');
    if (!rows) return;
    select(layout.get());
    for (const row of rows.children) decorate(row);
  };
  window.ermiteHomeRows();
})();
