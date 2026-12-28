// claude-ctx-badge — the badge Claude runs at start-up. Built into the binary;
// to change its code, run `ctx-badge edit` (copies this to ~/.claude-ctx-badge/badge.js), save, then quit and reopen Claude.
//
// Each session's row shows its context's size, in a color: the lower of two levels, one for the size and one
// for how long it has been idle, so a big session only changes color once it has sat idle. Hovering the row
// adds the idle time. Where each level starts comes with the data, from Color Rules in the app's menu.
// By default:
//   size: blue < 50k, yellow < 100k, orange < 250k, red ≥ 250k
//   idle: blue < 15m, yellow < 30m, orange < 45m, red ≥ 45m (the 1h cache expires within 15 minutes)
// Once its prompt cache has expired (an hour after its last reply; 5 minutes with an API key), a session
// shows a timer and its idle time instead, in the color of Claude's own icons: its next message has Claude
// read the whole context again, at the full price. The open session's prompt box gets a border in the badge's color once it has been idle 30 minutes (half the cache's time, with 5
// minutes), and a gray one once its cache expired. The data comes from Context Badge every 30 s; when Claude
// opens first (at login, say), every 2 s until Context Badge is up.
(() => {
  // v: which badge this is (injection() in main.go), so Context Badge can tell when Claude still runs an older one.
  const URL = `http://127.0.0.1:47821/badge?v=${window.__ctxBadgeStarted ?? ''}`;
  const ID = 'ctx-badge';
  window.__ctxBadge?.stop?.();

  // A stopwatch: the mask the timer's color shows through.
  const TIMER = `url("data:image/svg+xml,${encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" ' +
    'viewBox="0 0 24 24" fill="none" stroke="black" stroke-width="2" stroke-linecap="round">' +
    '<path d="M10 2h4M12 14l3-3"/><circle cx="12" cy="14" r="8"/></svg>')}")`;

  const style = document.getElementById(`${ID}-css`) ?? document.head.appendChild(
    Object.assign(document.createElement('style'), { id: `${ID}-css` }));
  style.textContent = `
    /* The tag sits at the right end of the row, left of the status icon / ⋯ menu slot. */
    .ctx-badge-row[data-ctx]::after {
      content: attr(data-ctx);
      flex: none;
      display: inline-flex; align-items: center;
      height: 18px; padding: 0 7px 0 15px; border-radius: 999px;
      margin-inline-start: 6px;
      margin-inline-end: 0;
      transition: margin-inline-end 120ms ease-out;
      font: 500 10.5px/18px ui-monospace, SFMono-Regular, Menlo, monospace;
      letter-spacing: -0.2px; white-space: nowrap;
      color: color-mix(in srgb, var(--ctx-c) 30%, var(--cds-text-primary, #f2f2f2));
      background:
        radial-gradient(circle at 8px 50%, var(--ctx-c) 3px, transparent 3.5px),
        color-mix(in srgb, var(--ctx-c) 20%, transparent);
      box-shadow: inset 0 0 0 0.5px color-mix(in srgb, var(--ctx-c) 55%, transparent);
    }
    /* Since December 2026, Claude's row button is a column and its title a line inside: the tag sits at the end
       of the title's label, and Claude itself keeps the end slot (--cell-kept: 1) clear of the title. */
    .sb-row-title > .ctx-badge-row[data-ctx] > :last-child:not(.df-name-suffix) { margin-inline-end: 6px; }
    .sb-row-title > .ctx-badge-row[data-ctx]::after {
      margin-inline: auto calc(var(--cell-kept, 0) * 4px);
      transition: none;
    }
    /* Its prompt cache expired: a timer and the idle time in place of the tag. The background is only as wide as
       the timer, which is cut out of it by the first mask; the second leaves the text beside it whole. */
    .ctx-badge-row[data-ctx][data-ctx-expired]::after {
      content: attr(data-ctx-ago);
      padding: 0 0 0 17px; border-radius: 0; box-shadow: none;
      color: var(--cds-text-secondary, currentColor);
      background: linear-gradient(currentColor 0 0) left / 14px 100% no-repeat;
      -webkit-mask: ${TIMER} left / 14px 14px no-repeat, linear-gradient(#000 0 0) right / calc(100% - 16px) 100% no-repeat;
      mask: ${TIMER} left / 14px 14px no-repeat, linear-gradient(#000 0 0) right / calc(100% - 16px) 100% no-repeat;
    }
    /* Hovered (or focused from the keyboard): the size and the idle time. */
    [data-row]:is(:hover, :has(:focus-visible)) .ctx-badge-row[data-ctx]::after { content: attr(data-ctx-full); }
    /* In the older rows, make room only when the end slot is in use: a status icon, hover (⋯), or the selected row's ⋯. */
    [data-row]:is(:hover, :has(:focus-visible), [data-menu-at-rest], [data-menu-open="true"],
        :has([data-row-decoration] > *)) > .ctx-badge-row[data-ctx]::after {
      margin-inline-end: calc(var(--df-row-ctl-inset, calc((var(--df-row-h, 32px) - var(--df-row-ctl, 24px)) / 2))
        + var(--df-row-ctl, 24px) + 4px - var(--df-row-px, 8px));
    }
    :is(.ctx-badge-row, [data-ctx-ring])[data-ctx-level="0"] { --ctx-c: #3b82f6; }
    :is(.ctx-badge-row, [data-ctx-ring])[data-ctx-level="1"] { --ctx-c: #facc15; }
    :is(.ctx-badge-row, [data-ctx-ring])[data-ctx-level="2"] { --ctx-c: #f97316; }
    :is(.ctx-badge-row, [data-ctx-ring])[data-ctx-level="3"] { --ctx-c: #ef4444; }

    /* The open session's prompt box: a border inside its own, which moves nothing. */
    [data-ctx-ring] { outline: 1.5px solid var(--ctx-c) !important; outline-offset: -1.5px !important; }
    [data-ctx-ring="cold"] { --ctx-c: color-mix(in srgb, var(--cds-text-secondary, #888) 55%, transparent); }
  `;

  // Where yellow, orange and red start: tokens, and minutes idle.
  let rules = { tokens: [50e3, 100e3, 250e3], minutes: [15, 30, 45] };
  const steps = s => Array.isArray(s) && s.length === 3 && s.every((v, i) => v > 0 && (i === 0 || v > s[i - 1]));
  const level = (v, starts) => starts.filter(s => v >= s).length;
  const sizeLevel = t => level(t, rules.tokens);
  const idleLevel = ms => level(ms / 6e4, rules.minutes);
  const size = t => t >= 1e6 ? `${(t / 1e6).toFixed(1)}M` : `${Math.round(t / 1e3)}k`;
  const ago = ms => {
    const m = Math.max(0, Math.floor(ms / 6e4));
    if (m < 60) return `${m}m`;
    const h = Math.floor(m / 60);
    return h < 48 ? `${h}h` : `${Math.floor(h / 24)}d`;
  };

  // A session is idle since its last activity or its last reply, whichever came later (Claude keeps its last
  // activity from when a turn starts). Its prompt cache lasts ttl minutes from the request before its last
  // reply: expired a little early, then, as the request came before the reply.
  const idleOf = (d, now) => { const at = Math.max(+d.last || 0, +d.reply || 0); return at ? now - at : 0; };
  const ttlOf = d => (d.ttl > 0 ? d.ttl : 60) * 6e4;
  const expired = (d, now) => {
    const at = +d.reply || +d.last || 0, ttl = ttlOf(d);
    return at > 0 && now - at >= ttl - Math.min(6e4, ttl / 10);
  };

  // ── The border on the open session's prompt box.
  const RING_AFTER = 30 * 6e4;
  let ringed = new Set(); // the boxes with a border
  const sessionOf = box => {
    const id = box.closest('[data-session-id]')?.getAttribute('data-session-id')
      ?? decodeURIComponent(location.pathname.match(/^\/(?:epitaxy|code)\/([^/]+)/)?.[1] ?? '');
    return data[id] ? id : data['local_' + id] ? 'local_' + id : null;
  };
  // The visible rounded box: the prompt input itself or the nearest rounded ancestor.
  const frameOf = input => {
    for (let el = input, i = 0; el && i < 6; el = el.parentElement, i++) {
      if (parseFloat(getComputedStyle(el).borderTopLeftRadius) >= 10) return el;
    }
    return input;
  };
  const unring = box => { delete box.dataset.ctxRing; delete box.dataset.ctxLevel; };
  const paintRings = now => {
    const next = new Set();
    for (const input of document.querySelectorAll('.epitaxy-prompt-input')) {
      const id = sessionOf(input), d = id && data[id];
      if (!d || d.tokens == null) continue;
      const idle = idleOf(d, now), cold = expired(d, now);
      if (!cold && idle < Math.min(RING_AFTER, ttlOf(d) / 2)) continue;
      const box = frameOf(input), ring = cold ? 'cold' : 'warm';
      next.add(box);
      if (box.dataset.ctxRing !== ring) box.dataset.ctxRing = ring;
      const lvl = String(Math.min(sizeLevel(d.tokens), idleLevel(idle)));
      if (cold) delete box.dataset.ctxLevel;
      else if (box.dataset.ctxLevel !== lvl) box.dataset.ctxLevel = lvl;
    }
    for (const box of ringed) if (!next.has(box)) unring(box);
    ringed = next;
  };

  let data = {};
  const paint = () => {
    const now = Date.now();
    paintRings(now);
    for (const row of document.querySelectorAll('[data-row-key^="code:local_"]')) {
      const button = row.querySelector('[data-row-main-button]');
      if (!button) continue;
      const el = button.querySelector('.sb-row-title > [data-row-label]') ?? button;
      const d = data[row.dataset.rowKey.slice(5)];
      if (!d || d.tokens == null) {
        if (el.dataset.ctx) { for (const k of ['ctx', 'ctxAgo', 'ctxFull', 'ctxExpired']) delete el.dataset[k]; }
        continue;
      }
      const idle = idleOf(d, now);
      const label = size(d.tokens), since = ago(idle), full = `${label} · ${since}`;
      const lvl = String(Math.min(sizeLevel(d.tokens), idleLevel(idle)));
      if (!el.classList.contains('ctx-badge-row')) el.classList.add('ctx-badge-row');
      if (el.dataset.ctx !== label) el.dataset.ctx = label;
      if (el.dataset.ctxAgo !== since) el.dataset.ctxAgo = since;
      if (el.dataset.ctxFull !== full) el.dataset.ctxFull = full;
      if (el.dataset.ctxLevel !== lvl) el.dataset.ctxLevel = lvl;
      if (expired(d, now)) { if (el.dataset.ctxExpired == null) el.dataset.ctxExpired = ''; }
      else if (el.dataset.ctxExpired != null) delete el.dataset.ctxExpired;
    }
  };
  // Fresh data every 30 s. Claude can open before Context Badge does (both open at login): until Context
  // Badge first answers, ask every 2 s for the first few minutes, so the badge shows as soon as it's up.
  const born = Date.now();
  let loadedAt = 0, timer = 0, answered = false, failing = false, stopped = false;
  const load = async () => {
    loadedAt = Date.now();
    try {
      let res = await fetch(URL, { cache: 'no-store' });
      if (res.status === 404) res = await fetch(URL.replace(/badge\?.*$/, 'sessions'), { cache: 'no-store' }); // an older helper
      const got = await res.json();
      if (stopped) return;
      data = got.sessions ?? got;
      if (steps(got.rules?.tokens) && steps(got.rules?.minutes)) rules = got.rules;
      answered = true;
      failing = false;
      paint();
    } catch (e) {
      if (!failing) console.warn('[ctx-badge] helper not reachable:', e.message);
      failing = true;
    }
    if (stopped) return;
    clearTimeout(timer); // a load from onBack may overlap the timer's: keep one timer
    timer = setTimeout(load, answered || Date.now() - born > 3 * 6e4 ? 30_000 : 2_000);
  };
  // Coming back to Claude (e.g. after saving Color Rules): refresh now rather than at the next tick.
  const onBack = () => { if (document.visibilityState === 'visible' && Date.now() - loadedAt > 2000) load(); };
  addEventListener('focus', onBack);
  document.addEventListener('visibilitychange', onBack);

  let queued = false; // batch DOM bursts; our own attribute writes don't retrigger (childList only)
  const obs = new MutationObserver(() => { if (!queued) { queued = true; requestAnimationFrame(() => { queued = false; paint(); }); } });
  obs.observe(document.body, { childList: true, subtree: true });
  load();
  window.__ctxBadge = { stop() { stopped = true; clearTimeout(timer); obs.disconnect(); style.remove();
    removeEventListener('focus', onBack);
    document.removeEventListener('visibilitychange', onBack);
    ringed.forEach(unring); ringed.clear();
    document.querySelectorAll('.ctx-badge-row').forEach(r => { r.classList.remove('ctx-badge-row');
      for (const k of ['ctx', 'ctxAgo', 'ctxFull', 'ctxLevel', 'ctxExpired']) delete r.dataset[k]; }); } };
  console.log('[ctx-badge] running — window.__ctxBadge.stop() to remove');
})();
