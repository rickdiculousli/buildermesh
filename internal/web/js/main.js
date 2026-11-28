// main: the console's views (the lead tree, routines, specs and a lead's
// page) and the recent events. Every mesh value goes in through textContent.
import { connect } from "./live.js";

const $ = (id) => document.getElementById(id);
const RECENT = 100;
let host = "";

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = String(text);
  return e;
}

async function getJSON(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(url + ": " + r.status);
  return r.json();
}

function nodeItem(t) {
  const li = el("li", "node");
  const a = el("a", "path", t.node.path);
  a.href = "#/lead/" + encodeURIComponent(t.node.path);
  li.append(a, el("span", "state " + (t.state.state || ""), t.state.state || "idle"));
  if (t.unread) li.append(el("span", "text", t.unread + " unread"));
  if (t.state.text) li.append(el("span", "text", t.state.text));
  if (t.children && t.children.length) {
    const ul = el("ul");
    for (const c of t.children) ul.append(nodeItem(c));
    li.append(ul);
  }
  return li;
}

function table(cols, rows) {
  const t = el("table"), hr = el("tr");
  for (const c of cols) hr.append(el("th", "", c));
  t.append(hr);
  for (const r of rows) {
    const tr = el("tr");
    for (const v of r) tr.append(el("td", "", v));
    t.append(tr);
  }
  return t;
}

async function drawTree() {
  const v = await getJSON("/api/tree");
  host = v.host || "";
  const ul = el("ul", "tree");
  for (const t of [...(v.leads || []), ...(v.orphans || [])]) ul.append(nodeItem(t));
  $("tree").replaceChildren(ul.children.length ? ul : el("p", "muted", "no leads"));
}

async function drawRoutines() {
  const v = await getJSON("/api/routines");
  const rows = v.routines.map((k) => [k.kind, k.mode || "-", k.instances.length, k.depth, k.results, k.leases.map((l) => l.key).join(" ")]);
  $("routines").replaceChildren(table(["kind", "mode", "instances", "queued", "results", "leases"], rows));
}

async function drawSpecs() {
  const v = await getJSON("/api/specs");
  $("specs").replaceChildren(table(["repo", "id", "status", "title"], v.map((s) => [s.repo, s.id, s.status, s.title])));
}

async function drawLead(path) {
  const v = await getJSON("/api/lead/" + encodeURIComponent(path));
  const box = el("div");
  box.append(el("h2", "path", v.node.path), el("p", "", (v.state.state || "idle") + (v.state.text ? " · " + v.state.text : "")));
  if (v.console_url) {
    const a = el("a", "", "open in console");
    a.href = v.console_url;
    box.append(a);
  }
  if (v.children.length) box.append(table(["child", "state", "unread"], v.children.map((c) => [c.node.path, c.state.state || "idle", c.unread])));
  if (v.spec) box.append(el("h3", "", "spec " + v.spec.id + " · " + (v.spec.status || "")), el("pre", "", v.spec.text));
  if (v.inbox.length) box.append(el("h3", "", "inbox"), table(["kind", "from", "text"], v.inbox.map((m) => [m.kind, m.from || "", m.text || ""])));
  $("lead").replaceChildren(box);
}

const VIEWS = { tree: drawTree, routines: drawRoutines, specs: drawSpecs };
let view = "tree", leadPath = "";

function draw() {
  const p = view === "lead" ? drawLead(leadPath) : VIEWS[view]();
  p.catch((e) => $("view-" + view).replaceChildren(el("p", "muted", e.message)));
}

// route shows the view the hash names: #/, #/routines, #/specs or #/lead/<path>.
function route() {
  const h = location.hash.replace(/^#\/?/, "");
  if (h.startsWith("lead/")) {
    view = "lead";
    leadPath = decodeURIComponent(h.slice(5));
  } else {
    view = VIEWS[h] ? h : "tree";
  }
  for (const id of ["tree", "routines", "specs", "lead"]) $("view-" + id).hidden = id !== view;
  for (const a of document.querySelectorAll("nav a[data-route]")) a.classList.toggle("on", a.dataset.route === view);
  draw();
}

function remember(f) {
  const li = el("li", "", f.at.slice(11, 19) + " " + f.subject.replace(/^bm\./, "") +
    (f.payload && f.payload.text ? " · " + f.payload.text : ""));
  const ol = $("recent");
  ol.prepend(li);
  while (ol.children.length > RECENT) ol.lastChild.remove();
}

let redraw = 0;
window.addEventListener("hashchange", route);
route();
connect({
  host: () => host,
  open: () => { $("recent").replaceChildren(); draw(); },
  frame: remember,
  live: () => { clearTimeout(redraw); redraw = setTimeout(draw, 500); },
});
setInterval(draw, 30000);
