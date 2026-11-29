// The Live Ops Console. DOM is built with createElement and textContent only.
const $ = (id) => document.getElementById(id);

// el builds an element: attrs sets class, text, on<event> handlers and plain
// attributes; children are nodes or strings (appended as text).
function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : String(v));
  }
  for (const c of kids.flat(Infinity)) if (c != null && c !== false) e.append(c);
  return e;
}

// fill replaces node's children with kids, nested arrays flattened and nulls skipped.
const fill = (node, ...kids) => node.replaceChildren(...kids.flat(Infinity).filter((c) => c != null && c !== false));

const safeURL = (u) => typeof u === 'string' && /^https?:\/\//i.test(u);
const t3link = (u) => safeURL(u) ? el('a', { href: u, target: '_blank', rel: 'noopener noreferrer' }, 'T3 ↗') : null;
const badge = (text, cls) => text ? el('span', { class: 'badge ' + (cls || text) }, text) : null;

let skew = 0; // server now minus local now, so ages read in hub time
function ago(t) {
  if (!t) return '';
  let s = Math.floor(Date.now() / 1000) + skew - t;
  const fut = s < 0;
  s = Math.abs(s);
  const v = s < 60 ? s + 's' : s < 3600 ? Math.floor(s / 60) + 'm' : s < 86400 ? Math.floor(s / 3600) + 'h' : Math.floor(s / 86400) + 'd';
  return fut ? 'in ' + v : v;
}
const age = (t) => el('time', { class: 'age', datetime: new Date(t * 1000).toISOString(), title: new Date(t * 1000).toLocaleString(), 'data-t': t }, ago(t));
const dur = (s) => s == null ? '' : s < 60 ? s + 's' : s < 3600 ? Math.floor(s / 60) + 'm ' + (s % 60) + 's' : Math.floor(s / 3600) + 'h ' + Math.floor(s % 3600 / 60) + 'm';

const ui = { q: '', repo: '', spec: 'open', tab: 'live', range: '24h' };
let data = null;
let histData = null;
let histLoadedRange = '';
let histReq = 0;

function svgEl(tag, attrs, ...kids) {
  const e = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    e.setAttribute(k, String(v));
  }
  for (const c of kids.flat(Infinity)) if (c != null && c !== false) e.append(c);
  return e;
}

function matches(...fields) {
  const q = ui.q.trim().toLowerCase();
  return !q || fields.some((f) => f != null && String(f).toLowerCase().includes(q));
}
const inRepo = (r) => !ui.repo || r === ui.repo;
const empty = (text) => el('p', { class: 'empty' }, text);

// --- top bar ---
function gauge(name, v) {
  if (v == null) return null;
  const n = Math.round(v);
  return el('span', { class: n >= 95 ? 'vhi' : n >= 85 ? 'hi' : '' }, `${name} ${n}`);
}
function renderBoxes(boxes) {
  $('boxes').replaceChildren(...boxes.map((b) => {
    const g = [gauge('cpu', b.cpu_pct), gauge('mem', b.mem_pct), gauge('disk', b.disk_pct)].filter(Boolean);
    const gauges = el('span', { class: 'gauges num' });
    g.forEach((x, i) => gauges.append(...(i ? [' · ', x] : [x])));
    const title = `${b.name} (${b.role}, ${b.os}) ${b.version || ''}\n${b.online ? 'online' : 'offline'}, seen ${ago(b.last_seen)} ago`;
    return el('li', { class: 'pill' + (b.online ? '' : ' off'), title },
      el('span', { class: b.online ? 'ok-dot' : 'off-dot', 'aria-hidden': 'true' }),
      el('b', null, b.name), el('span', { class: 'sr-only' }, b.online ? 'online' : 'offline'),
      g.length ? gauges : el('span', { class: 'gauges' }, b.online ? 'no sample' : 'offline'));
  }));
}
function renderRepoSelect() {
  const repos = new Set();
  data.leads.forEach((g) => repos.add(g.repo));
  data.specs.forEach((s) => repos.add(s.repo));
  data.routines.active.concat(data.routines.recent).forEach((j) => j.repo && repos.add(j.repo));
  const sel = $('repo');
  const have = [...sel.options].map((o) => o.value).slice(1).join('\n');
  const want = [...repos].filter(Boolean).sort();
  if (have === want.join('\n')) return;
  sel.replaceChildren(el('option', { value: '' }, 'All repos'), ...want.map((r) => el('option', { value: r }, r)));
  sel.value = want.includes(ui.repo) ? ui.repo : '';
}

// --- needs you ---
async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try { await navigator.clipboard.writeText(text); return true; } catch { /* fall through */ }
  }
  const ta = el('textarea', { readonly: true, 'aria-hidden': 'true', class: 'sr-only' }, text);
  ta.value = text;
  document.body.append(ta);
  ta.select();
  ta.setSelectionRange(0, text.length);
  let ok = false;
  try { ok = document.execCommand('copy'); } catch { ok = false; }
  ta.remove();
  return ok;
}
const needLabel = { asking: 'asking', blocked: 'blocked', silent: 'silent', approval: 'approval', t3_expiring: 'T3 expiring', t3_expired: 'T3 expired', offline: 'offline' };
function renderNeeds(needs) {
  const list = needs.filter((n) => matches(n.title, n.text, n.box, n.path));
  $('needs').hidden = list.length === 0;
  $('needs-n').textContent = list.length;
  $('needs-list').replaceChildren(...list.map((n) => {
    let btn = null;
    let row = null;
    let reset = 0;
    const doCopy = () => {
      copyText(n.command).then((ok) => {
        if (!ok || !btn) return;
        btn.textContent = 'Copied';
        btn.classList.add('copied');
        if (row) row.classList.add('copied');
        clearTimeout(reset);
        reset = setTimeout(() => {
          btn.textContent = 'Copy';
          btn.classList.remove('copied');
          if (row) row.classList.remove('copied');
        }, 1400);
      });
    };
    if (n.command) {
      btn = el('button', { type: 'button', class: 'btn copy-btn', 'aria-live': 'polite', onclick: (ev) => { ev.stopPropagation(); doCopy(); } }, 'Copy');
    }
    row = el('li', {
      class: 'row' + (n.command ? ' copyable' : ''),
      title: n.command ? 'Click to copy command' : null,
      onclick: n.command ? (ev) => {
        if (ev.target.closest('a, button') || window.getSelection()?.toString()) return;
        doCopy();
      } : null,
    },
      badge(needLabel[n.kind] || n.kind, n.kind),
      n.path ? el('button', { type: 'button', class: 'linkish', onclick: () => openLead(n.path) }, n.title) : el('span', { class: 'grow' }, n.title),
      n.box && n.path ? el('span', { class: 'muted' }, n.box) : null,
      n.kind.startsWith('t3') ? el('span', { class: 'muted' }, (n.kind === 't3_expired' ? 'expired ' + ago(n.at) + ' ago' : 'expires ' + ago(n.at)) + ' · sign in to T3 on ' + n.box) : null,
      n.kind.startsWith('t3') ? null : age(n.at),
      n.text ? el('div', { class: 'sub' }, n.text) : null,
      n.command ? el('div', { class: 'sub cmd' }, el('code', null, n.command), btn) : null);
    return row;
  }));
}

// --- leads ---
function nodeRow(n, top) { // top: a lead's own row, else an executor's list item
  return el(top ? 'div' : 'li', { class: 'row' + (n.state === 'done' || n.state === 'stopped' ? ' done-node' : '') },
    el('button', { type: 'button', class: 'linkish', onclick: () => openLead(n.path) }, n.path),
    badge(n.state),
    n.role !== 'lead' && n.role !== 'executor' ? badge(n.role, 'role') : null,
    n.spec_id ? el('span', { class: 'muted num' }, 'spec ' + String(n.spec_id).padStart(3, '0')) : null,
    n.hold_gate ? badge('hold: ' + n.hold_gate, 'hold') : null,
    n.ready_phase ? badge(n.ready_phase) : null,
    el('span', { class: 'muted hide-sm' }, n.host + (n.branch ? ' · ' + n.branch : '')),
    t3link(n.t3_url),
    age(n.updated_at),
    n.state_text ? el('div', { class: 'sub' }, n.state_text) : null);
}
function kids(n) {
  if (!n.executors || !n.executors.length) return null;
  return el('ul', { class: 'kids' }, n.executors.map((k) => [nodeRow(k, false), kids(k)]));
}
function treeText(n) { return [n.path, n.branch, n.host, n.state, n.state_text, ...(n.executors || []).map(treeText)].join(' '); }
function renderLeads(groups) {
  let count = 0;
  const out = groups.filter((g) => inRepo(g.repo)).map((g) => {
    const leads = g.leads.filter((l) => matches(g.repo, treeText(l)));
    count += leads.length;
    if (!leads.length) return null;
    return el('div', { class: 'repo' }, el('h3', null, g.repo || '(no repo)'),
      leads.map((l) => el('div', { class: 'lead' }, nodeRow(l, true), kids(l))));
  }).filter(Boolean);
  $('leads-n').textContent = count;
  $('leads').replaceChildren(...(out.length ? out : [empty('No live leads.')]));
}

// --- routines ---
function jobTable(jobs, finished) {
  const head = el('tr', null, ['Kind', 'Repo', 'Commit', 'Status', finished ? 'Took' : 'Worker', ''].map((h, i) =>
    el('th', { class: i === 4 && finished ? 'num' : null, scope: 'col' }, h)));
  return el('div', { class: 'scroll' }, el('table', { class: 'tbl' }, el('thead', null, head), el('tbody', null, jobs.map((j) => el('tr', null,
    el('td', null, j.kind), el('td', null, j.repo),
    el('td', { class: 'mono' }, (j.commit || '').slice(0, 8)),
    el('td', null, badge(j.status)),
    el('td', { class: finished ? 'num' : 'muted' }, finished ? dur(j.seconds || 0) : j.claimed_by || '—'),
    el('td', null, age(finished ? j.finished_at : j.created_at)))))));
}
function renderRoutines(r) {
  const f = (j) => inRepo(j.repo) && matches(j.kind, j.repo, j.commit, j.requester, j.status);
  const active = r.active.filter(f), recent = r.recent.filter(f);
  $('routines-n').textContent = active.length || '';
  $('routines').replaceChildren(
    active.length ? jobTable(active, false) : empty('No routine queued or running.'),
    el('h4', null, 'Recent'),
    recent.length ? jobTable(recent, true) : empty('No finished routines.'));
}

// --- specs ---
const specGroups = {
  open: ['proposed', 'accepted', 'adjusting', 'building', 'blocked'],
  building: ['building'], proposed: ['proposed'], done: ['done'], later: ['later'], rejected: ['rejected'], all: null,
};
function renderSpecs(specs) {
  $('spec-filter').replaceChildren(...Object.keys(specGroups).map((k) => el('button', {
    type: 'button', class: 'chip', 'aria-pressed': String(ui.spec === k), onclick: () => { ui.spec = k; render(); },
  }, k)));
  const want = specGroups[ui.spec];
  const list = specs.filter((s) => inRepo(s.repo) && (!want || want.includes(s.status)) && matches(s.repo, s.title, s.status, s.lead, s.id))
    .sort((a, b) => (a.status === 'building' ? 0 : 1) - (b.status === 'building' ? 0 : 1) || a.repo.localeCompare(b.repo) || b.id - a.id);
  $('specs-n').textContent = list.length;
  if (!list.length) return $('specs').replaceChildren(empty('No specs match.'));
  $('specs').replaceChildren(el('div', { class: 'scroll' }, el('table', { class: 'tbl' },
    el('thead', null, el('tr', null, ['Repo', 'Spec', 'Title', 'Size', 'Status', 'Lead'].map((h) => el('th', { scope: 'col' }, h)))),
    el('tbody', null, list.map((s) => el('tr', null,
      el('td', null, s.repo), el('td', { class: 'mono' }, String(s.id).padStart(3, '0')), el('td', null, s.title),
      el('td', { class: 'muted' }, s.size || ''), el('td', null, badge(s.status || '?', s.status)),
      el('td', null, s.lead ? el('button', { type: 'button', class: 'linkish', onclick: () => openLead(s.lead) }, s.lead) : null)))))));
}

function render() {
  if (!data) return;
  renderBoxes(data.boxes);
  renderRepoSelect();
  renderNeeds(data.needs_you);
  renderLeads(data.leads);
  renderRoutines(data.routines);
  renderSpecs(data.specs);
}

async function getJSON(url) {
  const r = await fetch(url, { headers: { Accept: 'application/json' }, cache: 'no-store' });
  if (!r.ok) throw new Error(`${url}: ${r.status} ${(await r.text()).trim()}`);
  return r.json();
}
function showErr(e) { $('err').hidden = !e; $('err').textContent = e ? String(e.message || e) : ''; }

async function refresh() {
  try {
    data = await getJSON('api/overview');
    skew = data.now - Math.floor(Date.now() / 1000);
    showErr(null);
    render();
  } catch (e) { showErr(e); }
}

// --- drawer ---
let drawerPath = '';
let lastFocus = null;
function openLead(path) { location.hash = 'lead=' + encodeURIComponent(path); }
function closeDrawer() { history.replaceState(null, '', location.pathname + location.search); onHash(); }
function meta(pairs) {
  return el('dl', { class: 'meta' }, pairs.filter(([, v]) => v).map(([k, v]) => [el('dt', null, k), el('dd', null, v)]));
}
async function loadDrawer() {
  const path = drawerPath;
  let d;
  try { d = await getJSON('api/lead/' + encodeURIComponent(path)); } catch (e) {
    if (path === drawerPath) $('drawer-body').replaceChildren(el('p', { class: 'err' }, String(e.message || e)));
    return;
  }
  if (path !== drawerPath) return;
  const n = d.node;
  const body = $('drawer-body');
  const keep = body.scrollTop;
  fill(body,
    el('div', { class: 'row' }, badge(n.state), n.hold_gate ? badge('hold: ' + n.hold_gate, 'hold') : null, n.ready_phase ? badge(n.ready_phase) : null, t3link(n.t3_url), age(n.updated_at)),
    n.state_text ? el('p', null, n.state_text) : null,
    meta([['Repo', n.repo], ['Role', n.role], ['Spec', n.spec_id ? String(n.spec_id).padStart(3, '0') + (d.spec ? ' · ' + d.spec.title : '') : ''],
      ['Host', n.host], ['Branch', n.branch], ['Model', n.model], ['Hold', n.hold_text], ['Ready', n.ready_text]]),
    n.executors ? [el('h4', null, 'Executors'), el('ul', { class: 'rows' }, n.executors.map((k) => [nodeRow(k, false), kids(k)]))] : null,
    el('h4', null, 'Inbox'),
    d.inbox.length ? el('div', null, d.inbox.map((m) => el('div', { class: 'msg' + (m.unread ? ' unread' : '') },
      el('div', { class: 'row' }, el('span', { class: 'mono' }, m.from), badge(m.kind, 'role'), m.unread ? badge('unread', 'queued') : null, age(m.at)),
      el('div', { class: 'body' }, m.body)))) : empty('No messages.'),
    el('h4', null, 'Recent events'),
    d.events.length ? el('ul', { class: 'rows' }, d.events.map((e) => el('li', { class: 'row' },
      badge(e.kind, 'role'), el('span', { class: 'mono muted' }, e.node && e.node !== n.path ? e.node : e.from), age(e.at),
      e.text ? el('div', { class: 'sub' }, e.text) : null))) : empty('No events.'),
    el('h4', null, 'Spec'),
    d.spec && d.spec.text ? el('pre', null, d.spec.text) : empty(n.spec_id ? 'No local checkout of this spec.' : 'No spec.'));
  body.scrollTop = keep;
}
function onHash() {
  const hm = /^#history(?:=(1h|6h|24h|7d))?$/.exec(location.hash);
  if (hm) {
    ui.range = hm[1] || '24h';
    setTab('history');
    if (drawerPath) {
      $('drawer').hidden = $('scrim').hidden = true;
      drawerPath = '';
    }
    return;
  }
  setTab('live');
  const m = /^#lead=(.+)$/.exec(location.hash);
  const path = m ? decodeURIComponent(m[1]) : '';
  const open = !!path;
  if (open && !drawerPath) lastFocus = document.activeElement;
  $('drawer').hidden = $('scrim').hidden = !open;
  if (!open) {
    drawerPath = '';
    if (lastFocus && lastFocus.isConnected) lastFocus.focus();
    return;
  }
  if (path !== drawerPath) {
    drawerPath = path;
    $('drawer-h').textContent = path;
    $('drawer-body').replaceChildren(empty('Loading…'));
    $('drawer-close').focus();
  }
  loadDrawer();
}

// --- history tab (lazy loaded) ---
const HIST_RANGES = ['1h', '6h', '24h', '7d'];
const SERIES_DASH = ['', '6 3', '2 3', '8 3 2 3', '4 2', '10 3'];

function fmtStep(sec) {
  if (sec >= 86400) return `${Math.round(sec / 86400)}d`;
  if (sec >= 3600) return `${Math.round(sec / 3600)}h`;
  return `${Math.round(sec / 60)}m`;
}

function fmtClock(sec, range, full) {
  const d = new Date(sec * 1000);
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  if (range !== '7d' && !full) return `${hh}:${mm}`;
  const mon = d.toLocaleString(undefined, { month: 'short' });
  const day = d.getDate();
  return full ? `${mon} ${day} ${hh}:${mm}` : `${mon} ${day}`;
}
function fmtTok(n) {
  if (!n) return '0';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}
const fmtUSD = (v) => '$' + (v || 0).toFixed(2);
function niceMax(v) {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  const r = v / p;
  return (r <= 1 ? 1 : r <= 2 ? 2 : r <= 5 ? 5 : 10) * p;
}

function setTab(tab) {
  const changed = ui.tab !== tab;
  ui.tab = tab;
  const isHist = tab === 'history';
  $('tab-live').setAttribute('aria-selected', String(!isHist));
  $('tab-live').setAttribute('tabindex', isHist ? '-1' : '0');
  $('tab-history').setAttribute('aria-selected', String(isHist));
  $('tab-history').setAttribute('tabindex', isHist ? '0' : '-1');
  $('live-view').hidden = isHist;
  $('live-filters').hidden = isHist;
  $('history-view').hidden = !isHist;
  document.title = isHist ? 'bmesh · history' : 'bmesh · live ops';
  if (isHist) {
    renderHistoryRanges();
    if (!histData || histLoadedRange !== ui.range || changed) loadHistory();
  }
}

function goTab(tab, focus) {
  if (tab === 'history') {
    const target = ui.range === '24h' ? '#history' : '#history=' + ui.range;
    if (location.hash !== target) location.hash = target;
    else setTab('history');
  } else {
    if (location.hash) history.replaceState(null, '', location.pathname + location.search);
    onHash();
  }
  if (focus) $(tab === 'history' ? 'tab-history' : 'tab-live').focus();
}

function renderHistoryRanges() {
  $('history-range').replaceChildren(...HIST_RANGES.map((r) => el('button', {
    type: 'button', class: 'chip', 'aria-pressed': String(ui.range === r),
    onclick: () => {
      if (ui.range === r) return;
      ui.range = r;
      location.hash = r === '24h' ? '#history' : '#history=' + r;
    },
  }, r)));
}

async function loadHistory(quiet) {
  const req = ++histReq;
  const range = ui.range;
  if (!quiet && histLoadedRange !== range) {
    $('history-body').replaceChildren(empty('Loading history…'));
  }
  try {
    const h = await getJSON('api/history?range=' + encodeURIComponent(range));
    if (req !== histReq) return;
    histData = h;
    histLoadedRange = range;
    showErr(null);
    renderHistory(h);
  } catch (e) {
    if (req === histReq) showErr(e);
  }
}

function renderPctChart(title, field, h) {
  const W = 360, H = 140, L = 32, R = 352, T = 10, B = 116;
  const pw = R - L, ph = B - T;
  const end = h.now;
  const span = Math.max(1, end - h.since);
  const xOf = (t) => L + ((t - h.since) / span) * pw;
  const yOf = (v) => B - (Math.max(0, Math.min(100, v)) / 100) * ph;

  const latestParts = h.boxes.map((b) => {
    const pts = b.points.filter((p) => p[field] != null);
    if (!pts.length) return null;
    return `${b.name} ${pts[pts.length - 1][field].toFixed(0)}%`;
  }).filter(Boolean);
  const defaultReadout = latestParts.length ? 'now: ' + latestParts.join(' · ') : 'no samples';
  const readout = el('span', { class: 'chart-readout' }, defaultReadout);

  const svg = svgEl('svg', {
    class: 'chart-svg', viewBox: `0 0 ${W} ${H}`, role: 'img',
    'aria-label': `${title} over ${h.range}: ${defaultReadout}`,
  }, svgEl('title', null, `${title} (${h.range})`));

  [0, 50, 100].forEach((v) => {
    const y = yOf(v).toFixed(1);
    svg.append(svgEl('line', { class: 'ch-grid', x1: L, y1: y, x2: R, y2: y }));
    svg.append(svgEl('text', { class: 'ch-axis', x: L - 4, y: (yOf(v) + 3.5).toFixed(1), 'text-anchor': 'end' }, v + '%'));
  });
  [[h.since, 'start'], [Math.floor(h.since + span / 2), 'middle'], [end, 'end']].forEach(([t, anchor]) => {
    svg.append(svgEl('text', { class: 'ch-axis', x: xOf(t).toFixed(1), y: H - 6, 'text-anchor': anchor }, fmtClock(t, h.range, false)));
  });

  const gapLim = h.metric_step * 2.5;
  let hasAny = false;
  h.boxes.forEach((b, bi) => {
    const cls = `c${bi % 6}`;
    const dash = SERIES_DASH[bi % SERIES_DASH.length];
    let d = '';
    let prevAt = -1;
    let segLen = 0;
    let lastPt = null;
    const flushDot = () => {
      if (segLen === 1 && lastPt) {
        svg.append(svgEl('circle', { class: cls, cx: xOf(lastPt.at).toFixed(1), cy: yOf(lastPt[field]).toFixed(1), r: '2.2' }));
      }
    };
    for (const p of b.points) {
      if (p[field] == null) continue;
      hasAny = true;
      const x = xOf(p.at).toFixed(1), y = yOf(p[field]).toFixed(1);
      if (prevAt < 0 || p.at - prevAt > gapLim) {
        flushDot();
        d += `M${x} ${y}`;
        segLen = 1;
      } else {
        d += `L${x} ${y}`;
        segLen++;
      }
      prevAt = p.at;
      lastPt = p;
    }
    flushDot();
    if (d) svg.append(svgEl('path', { class: `ch-line ${cls}`, d, 'stroke-dasharray': dash || null }));
  });

  const cursor = svgEl('line', { class: 'ch-cursor', x1: L, y1: T, x2: L, y2: B, hidden: '' });
  svg.append(cursor);

  if (hasAny) {
    const hit = svgEl('rect', { class: 'ch-hit', x: L, y: T, width: pw, height: ph });
    const onMove = (ev) => {
      const rect = svg.getBoundingClientRect();
      const sx = ((ev.clientX - rect.left) / rect.width) * W;
      const frac = Math.max(0, Math.min(1, (sx - L) / pw));
      const targetT = h.since + frac * span;
      let snapT = null;
      const vals = [];
      for (const b of h.boxes) {
        let best = null, bestD = Infinity;
        for (const p of b.points) {
          if (p[field] == null) continue;
          const dist = Math.abs(p.at - targetT);
          if (dist < bestD) { bestD = dist; best = p; }
        }
        if (best && bestD <= h.metric_step * 1.5) {
          if (snapT == null) snapT = best.at;
          vals.push(`${b.name} ${best[field].toFixed(1)}%`);
        }
      }
      if (snapT != null) {
        const cx = xOf(snapT).toFixed(1);
        cursor.setAttribute('x1', cx);
        cursor.setAttribute('x2', cx);
        cursor.removeAttribute('hidden');
        readout.textContent = `${fmtClock(snapT, h.range, true)} · ${vals.join(' · ')}`;
      } else {
        cursor.setAttribute('hidden', '');
        readout.textContent = defaultReadout;
      }
    };
    hit.addEventListener('pointermove', onMove);
    hit.addEventListener('pointerleave', () => {
      cursor.setAttribute('hidden', '');
      readout.textContent = defaultReadout;
    });
    svg.append(hit);
  }

  return el('div', { class: 'chart-card' },
    el('div', { class: 'chart-head' }, el('span', { class: 'chart-title' }, title), readout),
    hasAny ? svg : empty('No samples in this window.'));
}

function renderBarChart(title, h, cfg) {
  const W = 540, H = 140, L = 42, R = 532, T = 10, B = 116;
  const pw = R - L, ph = B - T;
  const buckets = h.activity;
  const n = Math.max(1, buckets.length);
  const peak = buckets.reduce((m, b) => Math.max(m, cfg.total(b)), 0);
  let yMax = cfg.intAxis ? Math.max(2, Math.ceil(niceMax(peak))) : niceMax(peak);
  if (cfg.intAxis && yMax % 2) yMax += 1;
  const yOf = (v) => B - (Math.max(0, v) / yMax) * ph;

  const readout = el('span', { class: 'chart-readout' }, cfg.summary);
  const svg = svgEl('svg', {
    class: 'chart-svg', viewBox: `0 0 ${W} ${H}`, role: 'img',
    'aria-label': `${title} over ${h.range}: ${cfg.summary}`,
  }, svgEl('title', null, `${title} (${h.range})`));

  [0, yMax / 2, yMax].forEach((v) => {
    const y = yOf(v).toFixed(1);
    svg.append(svgEl('line', { class: 'ch-grid', x1: L, y1: y, x2: R, y2: y }));
    svg.append(svgEl('text', { class: 'ch-axis', x: L - 4, y: (yOf(v) + 3.5).toFixed(1), 'text-anchor': 'end' }, cfg.fmtY(v)));
  });

  const end = h.since + n * h.activity_step;
  [[0, h.since, 'start'], [0.5, Math.floor(h.since + (end - h.since) / 2), 'middle'], [1, end, 'end']].forEach(([f, t, anchor]) => {
    svg.append(svgEl('text', { class: 'ch-axis', x: (L + f * pw).toFixed(1), y: H - 6, 'text-anchor': anchor }, fmtClock(t, h.range, false)));
  });

  const slot = pw / n;
  const bw = Math.max(2, slot - Math.min(4, slot * 0.25));
  const pad = (slot - bw) / 2;
  buckets.forEach((b, i) => {
    const x = (L + i * slot + pad).toFixed(1);
    let base = 0;
    for (const part of cfg.parts(b)) {
      if (part.v <= 0) continue;
      const y1 = yOf(base + part.v), y0 = yOf(base);
      const bh = Math.max(1, y0 - y1);
      svg.append(svgEl('rect', { class: part.cls, x, y: y1.toFixed(1), width: bw.toFixed(1), height: bh.toFixed(1), rx: '1.5' }));
      base += part.v;
    }
  });

  const cursor = svgEl('line', { class: 'ch-cursor', x1: L, y1: T, x2: L, y2: B, hidden: '' });
  svg.append(cursor);
  const hit = svgEl('rect', { class: 'ch-hit', x: L, y: T, width: pw, height: ph });
  hit.addEventListener('pointermove', (ev) => {
    const rect = svg.getBoundingClientRect();
    const sx = ((ev.clientX - rect.left) / rect.width) * W;
    const i = Math.max(0, Math.min(n - 1, Math.floor((sx - L) / slot)));
    const b = buckets[i];
    const cx = (L + (i + 0.5) * slot).toFixed(1);
    cursor.setAttribute('x1', cx);
    cursor.setAttribute('x2', cx);
    cursor.removeAttribute('hidden');
    readout.textContent = `${fmtClock(b.at, h.range, true)} (${fmtStep(h.activity_step)}) · ${cfg.hover(b)}`;
  });
  hit.addEventListener('pointerleave', () => {
    cursor.setAttribute('hidden', '');
    readout.textContent = cfg.summary;
  });
  svg.append(hit);

  return el('div', { class: 'chart-card' },
    el('div', { class: 'chart-head' }, el('span', { class: 'chart-title' }, title), readout),
    svg);
}

function renderModelUsage(h, hasCost) {
  const card = el('div', { class: 'chart-card' },
    el('div', { class: 'chart-head' },
      el('span', { class: 'chart-title' }, `${hasCost ? 'Spend by model' : 'Usage by model'} · ${h.range}`),
      el('span', { class: 'chart-readout' }, h.models.length ? `${h.models.length} models` : 'none')));
  if (!h.models.length) {
    card.append(empty('No model usage recorded in this window.'));
    return card;
  }
  const maxCost = Math.max(...h.models.map((m) => m.cost_usd), 0);
  const maxTok = Math.max(...h.models.map((m) => m.input_tokens + m.output_tokens + m.cache_tokens), 1);
  const cols = hasCost
    ? [
      el('th', { scope: 'col' }, 'Model'),
      el('th', { scope: 'col' }, 'Share'),
      el('th', { scope: 'col', class: 'num' }, 'Tokens'),
      el('th', { scope: 'col', class: 'num' }, 'Est. cost'),
    ]
    : [
      el('th', { scope: 'col' }, 'Model'),
      el('th', { scope: 'col' }, 'Share'),
      el('th', { scope: 'col', class: 'num hide-sm' }, 'In'),
      el('th', { scope: 'col', class: 'num hide-sm' }, 'Out'),
      el('th', { scope: 'col', class: 'num hide-sm' }, 'Cache'),
      el('th', { scope: 'col', class: 'num' }, 'Tokens'),
    ];
  card.append(el('div', { class: 'scroll' }, el('table', { class: 'tbl' },
    el('thead', null, el('tr', null, cols)),
    el('tbody', null, h.models.map((m, mi) => {
      const toks = m.input_tokens + m.output_tokens + m.cache_tokens;
      const pctW = hasCost && maxCost > 0 ? (m.cost_usd / maxCost) * 100 : (toks / maxTok) * 100;
      const barCls = hasCost ? 'model-bar-fg' : `ch-bar c${mi % 6}`;
      const bar = svgEl('svg', { class: 'model-bar-svg', viewBox: '0 0 100 10', preserveAspectRatio: 'none', 'aria-hidden': 'true' },
        svgEl('rect', { class: 'model-bar-bg', x: 0, y: 1, width: 100, height: 8, rx: 3 }),
        svgEl('rect', { class: barCls, x: 0, y: 1, width: Math.max(2, pctW).toFixed(1), height: 8, rx: 3 }));
      if (hasCost) {
        return el('tr', null,
          el('td', { class: 'mono' }, m.model),
          el('td', null, bar),
          el('td', { class: 'num mono', title: `in ${fmtTok(m.input_tokens)} · out ${fmtTok(m.output_tokens)} · cache ${fmtTok(m.cache_tokens)}` }, fmtTok(toks)),
          el('td', { class: 'num mono' }, fmtUSD(m.cost_usd)));
      }
      const dot = svgEl('svg', { class: 'model-dot', viewBox: '0 0 8 8', 'aria-hidden': 'true' },
        svgEl('rect', { class: `ch-bar c${mi % 6}`, x: 0, y: 0, width: 8, height: 8, rx: 2 }));
      return el('tr', null,
        el('td', { class: 'mono' }, el('span', { class: 'model-name' }, dot, m.model)),
        el('td', null, bar),
        el('td', { class: 'num mono muted hide-sm' }, fmtTok(m.input_tokens)),
        el('td', { class: 'num mono muted hide-sm' }, fmtTok(m.output_tokens)),
        el('td', { class: 'num mono muted hide-sm' }, fmtTok(m.cache_tokens)),
        el('td', { class: 'num mono' }, fmtTok(toks)));
    })))));
  return card;
}

function renderHistory(h) {
  const s = h.summary;
  const hasCost = s.cost_usd > 0;
  const totIn = h.models.reduce((a, m) => a + m.input_tokens, 0);
  const totOut = h.models.reduce((a, m) => a + m.output_tokens, 0);
  const totCache = h.models.reduce((a, m) => a + m.cache_tokens, 0);
  const passRate = s.routines_total ? Math.round((s.routines_ok / s.routines_total) * 100) + '% ok' : 'none finished';
  const kpis = el('div', { class: 'kpi-grid' },
    el('div', { class: 'kpi' },
      el('div', { class: 'label' }, 'Boxes tracked'),
      el('div', { class: 'val' }, String(s.box_count)),
      el('div', { class: 'sub' }, `${s.sample_count.toLocaleString()} samples in ${h.range}`)),
    el('div', { class: 'kpi' },
      el('div', { class: 'label' }, 'Landings'),
      el('div', { class: 'val' }, String(s.landings)),
      el('div', { class: 'sub' }, `in last ${h.range}`)),
    el('div', { class: 'kpi' },
      el('div', { class: 'label' }, 'Routine jobs'),
      el('div', { class: 'val' }, `${s.routines_ok} / ${s.routines_total}`),
      el('div', { class: 'sub' }, s.routines_fail ? `${passRate} · ${s.routines_fail} failed` : passRate)),
    el('div', { class: 'kpi' },
      el('div', { class: 'label' }, hasCost ? 'Estimated spend' : 'Tokens used'),
      el('div', { class: 'val' }, hasCost ? fmtUSD(s.cost_usd) : fmtTok(s.tokens)),
      el('div', { class: 'sub' }, hasCost ? `${fmtTok(s.tokens)} tokens · last ${h.range}` : `last ${h.range} · ${fmtTok(totIn)} in · ${fmtTok(totOut)} out · ${fmtTok(totCache)} cache`)));

  const legend = el('div', { class: 'legend' }, h.boxes.map((b, bi) => {
    const cls = `c${bi % 6}`;
    const dash = SERIES_DASH[bi % SERIES_DASH.length];
    const sw = svgEl('svg', { class: 'leg-sw', viewBox: '0 0 18 8', 'aria-hidden': 'true' },
      svgEl('line', { class: `ch-line ${cls}`, x1: 1, y1: 4, x2: 17, y2: 4, 'stroke-dasharray': dash || null }));
    return el('span', { class: 'leg-item' }, sw, el('span', { class: 'mono' }, b.name), !b.online ? el('span', { class: 'muted' }, '(offline)') : null);
  }));

  const health = el('div', { class: 'h-group' },
    el('div', { class: 'h-group-head' }, el('h3', null, `Box health · 0–100% scale · ${fmtStep(h.metric_step)} avg`), legend),
    el('div', { class: 'chart-grid cols-3' },
      renderPctChart('CPU', 'cpu_pct', h),
      renderPctChart('Memory', 'mem_pct', h),
      renderPctChart('Disk', 'disk_pct', h)));

  const usageChart = hasCost
    ? renderBarChart('Estimated spend', h, {
      intAxis: false,
      summary: `${fmtUSD(s.cost_usd)} total`,
      total: (b) => b.cost_usd,
      parts: (b) => [{ v: b.cost_usd, cls: 'bar-cost' }],
      fmtY: (v) => v === 0 ? '$0' : '$' + (v >= 10 ? v.toFixed(0) : v.toFixed(2)),
      hover: (b) => `${fmtUSD(b.cost_usd)} · ${fmtTok(b.tokens)} tok`,
    })
    : renderBarChart('Tokens', h, {
      intAxis: false,
      summary: `${fmtTok(s.tokens)} total`,
      total: (b) => b.tokens,
      parts: (b) => {
        if (!b.by_model) return [{ v: b.tokens, cls: 'bar-cost' }];
        return h.models.map((m, mi) => ({ v: b.by_model[m.model] || 0, cls: `ch-bar c${mi % 6}` }));
      },
      fmtY: (v) => v === 0 ? '0' : fmtTok(Math.round(v)),
      hover: (b) => {
        if (!b.by_model || !b.tokens) return `${fmtTok(b.tokens)} tok`;
        const parts = h.models.filter((m) => b.by_model[m.model] > 0).map((m) => `${m.model} ${fmtTok(b.by_model[m.model])}`);
        return parts.length ? `${fmtTok(b.tokens)} tok · ${parts.join(' · ')}` : `${fmtTok(b.tokens)} tok`;
      },
    });

  const activity = el('div', { class: 'h-group' },
    el('div', { class: 'h-group-head' }, el('h3', null, `${hasCost ? 'Throughput and spend' : 'Throughput and usage'} · ${fmtStep(h.activity_step)} bars · last ${h.range}`)),
    el('div', { class: 'chart-grid cols-2' },
      renderBarChart('Landings', h, {
        intAxis: true,
        summary: `${s.landings} total`,
        total: (b) => b.landings,
        parts: (b) => [{ v: b.landings, cls: 'bar-acc' }],
        fmtY: (v) => String(Math.round(v)),
        hover: (b) => `${b.landings} landed`,
      }),
      renderBarChart('Routine jobs', h, {
        intAxis: true,
        summary: `${s.routines_ok} ok · ${s.routines_fail} fail`,
        total: (b) => b.routines_ok + b.routines_fail,
        parts: (b) => [{ v: b.routines_ok, cls: 'bar-ok' }, { v: b.routines_fail, cls: 'bar-fail' }],
        fmtY: (v) => String(Math.round(v)),
        hover: (b) => `${b.routines_ok} ok · ${b.routines_fail} fail`,
      }),
      usageChart,
      renderModelUsage(h, hasCost)));

  $('history-body').replaceChildren(kpis, health, activity);
}

// --- live updates ---
let timer = 0;
let touched = new Set();
function schedule(node) {
  if (node) touched.add(node);
  if (timer) return;
  timer = setTimeout(() => {
    timer = 0;
    const t = touched;
    touched = new Set();
    refresh();
    if (drawerPath && [...t].some((p) => p === drawerPath || p.startsWith(drawerPath + '.') || drawerPath.startsWith(p + '.'))) loadDrawer();
  }, 300);
}
function setConn(up) {
  const c = $('conn');
  c.className = 'conn ' + (up ? 'up' : 'down');
  c.textContent = up ? 'live' : 'reconnecting';
}
function connect() {
  const es = new EventSource('api/stream');
  es.addEventListener('hello', () => { setConn(true); refresh(); if (drawerPath) loadDrawer(); });
  es.addEventListener('change', (ev) => {
    let d = {};
    try { d = JSON.parse(ev.data); } catch { /* a frame we can't read still means something changed */ }
    schedule(d.node);
  });
  es.onerror = () => setConn(false);
}

$('tab-live').addEventListener('click', () => goTab('live', false));
$('tab-history').addEventListener('click', () => goTab('history', false));
document.querySelector('.tabs').addEventListener('keydown', (e) => {
  if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
    e.preventDefault();
    goTab(ui.tab === 'live' ? 'history' : 'live', true);
  } else if (e.key === 'Home') {
    e.preventDefault();
    goTab('live', true);
  } else if (e.key === 'End') {
    e.preventDefault();
    goTab('history', true);
  }
});
$('q').addEventListener('input', (e) => { ui.q = e.target.value; render(); });
$('repo').addEventListener('change', (e) => { ui.repo = e.target.value; render(); });
$('drawer-close').addEventListener('click', closeDrawer);
$('scrim').addEventListener('click', closeDrawer);
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && drawerPath) closeDrawer();
  if (e.key === '/' && ui.tab === 'live' && document.activeElement === document.body) { e.preventDefault(); $('q').focus(); }
});
window.addEventListener('hashchange', onHash);
setInterval(refresh, 30000); // box metrics arrive on heartbeats, which emit no event
setInterval(() => { if (ui.tab === 'history') loadHistory(true); }, 60000);
setInterval(() => document.querySelectorAll('time[data-t]').forEach((t) => { t.textContent = ago(Number(t.dataset.t)); }), 15000);
refresh();
onHash();
connect();
