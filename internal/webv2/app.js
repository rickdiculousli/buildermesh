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

const ui = { q: '', repo: '', spec: 'open' };
let data = null;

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

$('q').addEventListener('input', (e) => { ui.q = e.target.value; render(); });
$('repo').addEventListener('change', (e) => { ui.repo = e.target.value; render(); });
$('drawer-close').addEventListener('click', closeDrawer);
$('scrim').addEventListener('click', closeDrawer);
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && drawerPath) closeDrawer();
  if (e.key === '/' && document.activeElement === document.body) { e.preventDefault(); $('q').focus(); }
});
window.addEventListener('hashchange', onHash);
setInterval(refresh, 30000); // box metrics arrive on heartbeats, which emit no event
setInterval(() => document.querySelectorAll('time[data-t]').forEach((t) => { t.textContent = ago(Number(t.dataset.t)); }), 15000);
refresh();
onHash();
connect();
