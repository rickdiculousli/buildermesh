// Generates the README's mesh pictures into <outdir>, each as -dark.svg and -light.svg:
//   mesh: a demo that plays all five scenes back to back, fast, with no text
//   mesh-<scene>: one scene looped on its own, with a still before it, its
//     opening moment and a beat after each step; the README explains it
// In a scene, what plays no part is dimmed.
// node mesh.mjs <outdir>
import { writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const NAMES = ["build", "coordinate", "route", "push", "level"];
const VARIANT = process.env.MESH_VARIANT ?? "";
if (!VARIANT) {
  // the README's colour key: a dot for each kind of chain, beside the word in the page's own font
  for (const [name, fill] of [["grey", "#8b949e"], ["teal", "#2b9d94"]])
    writeFileSync(join(process.argv[2], `dot-${name}.svg`), `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 12 12" width="12" height="12" role="img" aria-label="${name}"><circle cx="6" cy="6" r="5" fill="${fill}"/></svg>\n`);
  // one run per picture: the demo, then each scene
  for (const v of ["demo", "one", ...NAMES]) execFileSync(process.execPath, [fileURLToPath(import.meta.url), ...process.argv.slice(2)], { env: { ...process.env, MESH_VARIANT: v }, stdio: "inherit" });
  process.exit(0);
}
const DEMO = VARIANT === "demo";
const ONE = VARIANT === "one"; // the whole workflow on a single box: its bmesh serve embeds the hub
const ONLY = DEMO ? 0 : NAMES.indexOf(VARIANT) + 1; // the scene this picture loops; 0 for all
const F = DEMO ? 0.45 : 1;                           // the demo waits less between steps

const W = 960;
const css = [];
const out = [];
let n = 0;
let T = 0;      // the loop's length, set once the timeline is laid out
let ORIGIN = 0; // where on the timeline the loop starts
const pct = (t) => +(((t - ORIGIN) / T) * 100).toFixed(2);

// ---------- keyframes ----------
// Keyframes are built lazily (after T is known): anim() records points and
// returns a name; flush() writes them.
const pending = [];
const cache = new Map();
function anim(points) {
  const key = JSON.stringify(points);
  if (cache.has(key)) return cache.get(key);
  const name = "kf" + (n++).toString(36);
  cache.set(key, name);
  pending.push([name, points]);
  return name;
}
// a value part way between two keyframes: numbers (alone or inside a string like
// translate(...)) are mixed; anything else takes the nearer side
const NUM = /-?\d+(?:\.\d+)?/g;
function mix(x, y, f) {
  if (typeof x === "number" && typeof y === "number") return +(x + (y - x) * f).toFixed(3);
  const xs = String(x), ys = String(y), nx = xs.match(NUM), ny = ys.match(NUM);
  if (!nx || !ny || nx.length !== ny.length || xs.replace(NUM, "#") !== ys.replace(NUM, "#")) return f < 0.5 ? x : y;
  let i = 0;
  return xs.replace(NUM, () => { const v = +(+nx[i] + (+ny[i] - +nx[i]) * f).toFixed(2); i++; return String(v); });
}
const lerp = (a, b, f) => Object.fromEntries([...new Set([...Object.keys(a), ...Object.keys(b)])].map((k) => [k, a[k] === undefined ? b[k] : b[k] === undefined ? a[k] : mix(a[k], b[k], f)]));
// the points inside the loop's window, with the values at its two edges worked out
function cut(points) {
  const lo = ORIGIN, hi = ORIGIN + T;
  const pts = [...points].sort((p, q) => p[0] - q[0]);
  const at = (t) => {
    let i = pts.findIndex(([u]) => u > t);
    if (i === -1) return pts[pts.length - 1][1];
    if (i === 0) return pts[0][1];
    const [t0, a] = pts[i - 1], [t1, b] = pts[i];
    return t1 === t0 ? b : lerp(a, b, (t - t0) / (t1 - t0));
  };
  return [[lo, at(lo)], ...pts.filter(([u]) => u > lo && u < hi), [hi, at(hi)]];
}
function flush() {
  const fmt = (o) => Object.entries(o).map(([k, v]) => `${k}:${v}`).join(";");
  for (const [name, points] of pending) {
    // one value per offset (the latest wins), offsets sharing a value in one rule
    const at = new Map();
    for (const [t, o] of cut(points)) at.set(pct(t), fmt(o));
    const by = new Map();
    for (const [p, v] of at) by.set(v, [...(by.get(v) ?? []), `${p}%`]);
    css.push(`@keyframes ${name}{${[...by].map(([v, ps]) => `${ps.join(",")}{${v}}`).join("")}}`);
  }
}
const A = (name) => `style="animation-name:${name}"`;
// opacity windows: list of [tOn, tOff]; fade in before tOn, out after tOff
function windows(list, base = 0, on = 1, fade = 0.25, fadeOut = fade) {
  if (!list.length) return anim([[0, { opacity: base }], [1e9, { opacity: base }]]);
  const pts = [[0, { opacity: base }]];
  for (const [a, b] of list) if (!(a < b)) throw new Error(`windows ${JSON.stringify(list)}`);
  // overlapping windows (with their fades) merge into one
  const m = [];
  for (const w of [...list].sort((x, y) => x[0] - y[0])) {
    const p = m[m.length - 1];
    if (p && w[0] - fade <= p[1] + fadeOut) p[1] = Math.max(p[1], w[1]); else m.push([...w]);
  }
  list = m;
  for (const [a, b] of list) {
    if (a > 0) pts.push([a - fade, { opacity: base }]);
    pts.push([a, { opacity: on }], [b, { opacity: on }]);
    // a window still open when the loop ends stays on; one that starts after the loop is never seen
    if (!(T && b >= ORIGIN + T && a < ORIGIN + T)) pts.push([b + fadeOut, { opacity: base }]);
    else pts.push([1e9, { opacity: on }]);
  }
  if (pts[pts.length - 1][0] < 1e9) pts.push([1e9, { opacity: base }]);
  if (list[0][0] <= 0) pts.shift();
  return anim(pts);
}

// ---------- drawing helpers ----------
const esc = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;");
const text = (x, y, s, cls = "", extra = "") => `<text x="${x}" y="${y}"${cls ? ` class="${cls}"` : ""}${extra ? " " + extra : ""}>${s}</text>`;
const rect = (x, y, w, h, r, cls, extra = "") => `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx="${r}"${cls ? ` class="${cls}"` : ""}${extra ? " " + extra : ""}/>`;
const pd = (pts) => `M${pts.map((p) => p.join(" ")).join(" L")}`;
const sw = (s) => s.length * 6.6; // a 13px sans label's width, roughly
const pill = (x, y, label, cls = "pl") => {
  const ww = Math.round(label.length * 6.4 + 18);
  return `<g class="${cls}">${rect(x, y, ww, 22, 11, "pb")}${text(x + ww / 2, y + 15.5, esc(label), "s13 pt", 'text-anchor="middle"')}</g>`;
};



// ---------- geometry ----------
// Each box: a header; its hub part (on hub-box the hub itself, SQLite behind
// HTTP and one SSE stream, inside its bmesh serve; on a member, a note that it
// dials that hub); then bmesh in two halves: serve (the daemon, always on) and
// the commands its sessions run; then the sessions and checkouts. A session
// sends and reads through bmesh's commands (the wire on the right); serve acts
// on the box's sessions and checkouts (the wire on the left). A message stops
// at a part's border, the part lights, and the next leaves by another border.
const BOX = { y: 16, w: 292, h: ONE ? 346 : 282 };
const BX = ONE ? { b: -2000, h: 20, l: -2000 } : { b: 20, h: 334, l: 648 }; // build-box, hub-box, laptop; one box draws as hub-box does
const CMP = { y: BOX.y + 44, h: 56 };                   // the hub panel
const LINK = BOX.y + 92;                                // the wire between boxes
const BAR = { y: BOX.y + 114, h: 26 };                   // bmesh: serve | cli
const RY = (ONE ? [161, 193, 225, 257, 289, 321] : [161, 193, 225, 257]).map((d) => BOX.y + d);                 // row centres
const RH = 26;
const SV = (b) => ({ x: BX[b] + 12, w: 132, cx: BX[b] + 78 });    // bmesh serve
const CL = (b) => ({ x: BX[b] + 148, w: 132, cx: BX[b] + 214 });  // bmesh cli: the commands sessions run
const svLane = (b) => BX[b] + 22, clLane = (b) => BX[b] + 270;
const ROWX = (b) => BX[b] + 32, ROWW = 230;
const NH = { x: BX.h + 12, y: CMP.y, w: 268, h: CMP.h };   // the hub
const CONSOLE = DEMO || ONE || ONLY === 4;                // only these show the console
const CON = ONE ? { x: BX.h + BOX.w + 56, y: BOX.y + 96, w: 240, h: 132 } : { x: NH.x, y: BOX.y + BOX.h + 22, w: 268, h: 132 }; // under hub-box, or beside the one box
const NTY = BOX.y + BOX.h + 10;                             // the one box's console wire runs under it

// wires, as point lists. A member's halves run up and along the link to the hub's near side.
const half = (P, b) => (b === "h" ? [[P.cx, BAR.y], [P.cx, CMP.y + CMP.h]] : [[P.cx, BAR.y], [P.cx, LINK], [b === "b" ? NH.x : NH.x + NH.w, LINK]]);
const W_ = {
  svUp: (b) => half(SV(b), b),                   // serve up to the hub
  clUp: (b) => half(CL(b), b),                   // the commands, likewise
  toCl: (b, i) => [[ROWX(b) + ROWW, RY[i]], [clLane(b), RY[i]], [clLane(b), BAR.y + BAR.h]], // a session runs a bmesh command
  svTo: (b, i) => [[svLane(b), BAR.y + BAR.h], [svLane(b), RY[i]], [ROWX(b), RY[i]]],         // serve acts on a row
  // hub-box's serve serves the console, refreshed over the stream
  con: ONE
    ? [[svLane("h"), BAR.y + BAR.h], [svLane("h"), NTY], [CON.x - 24, NTY], [CON.x - 24, CON.y + CON.h / 2], [CON.x, CON.y + CON.h / 2]]
    : [[svLane("h"), BAR.y + BAR.h], [svLane("h"), CON.y]],
};
const rev = (p) => [...p].reverse();
const PART = { b: "B", h: "H", l: "L" };
// a session sends through bmesh to the hub; reads from the hub through bmesh; serve takes from / gives to the hub
const up = (b, i) => [W_.toCl(b, i), "cl" + PART[b], W_.clUp(b), "hub"];
const down = (b, i) => [rev(W_.clUp(b)), "cl" + PART[b], rev(W_.toCl(b, i))];
const svIn = (b) => [rev(W_.svUp(b)), "sv" + PART[b]];
const svOut = (b) => [W_.svUp(b), "hub"];
// a routine's result: from its row up to its box's serve, then on as serve sends it
const fromRoutine = (b, i) => [rev(W_.svTo(b, i)), "sv" + PART[b], ...svOut(b)];
// a box command: you, on the laptop, run bmesh build; it goes through the hub as a job on box.<name>,
// and that box's serve runs it and starts the lead
const boxCmd = (b, i) => [W_.toCl("l", 0), "clL", W_.clUp("l"), "hub", ...svIn(b), W_.svTo(b, i)];

// ---------- hops ----------
const SPEED = 210;
const SWEEP = 0.7; // the longest wires light end to end in this time
const lenOf = (pts) => pts.slice(1).reduce((a, p, i) => a + Math.hypot(p[0] - pts[i][0], p[1] - pts[i][1]), 0);
const hops = [];
const at = {}; // glow windows per part, by colour: at[part][colour] = [[a, b], ...]
const glowAt = (part, c, w) => (((at[part] ??= {})[c] ??= []).push(w));
function hop(c, pts, t0) {
  // short wires flash through; long ones take up to SWEEP
  const dur = +(0.16 + (SWEEP - 0.16) * Math.min(1, lenOf(pts) / 420)).toFixed(3);
  const h = { c, pts, t0, dur, land: t0 + dur, done: t0 + dur + 0.5 };
  hops.push(h);
  return h;
}
// a route: wires and the parts they pass through, e.g. [W_.toCl("b", 0), "clB", W_.clUp("b"), "hub"].
// A part lights while the message is in it; a part last in the list is where it ends.
// two colours for what a chain carries: teal, a message (an event, a result, repo.landed);
// grey, a command (a box command, hold, release, a job, a landing, an approval)
const MSG = "--tl", CMD = "--cm";
const PAUSE = DEMO ? 0.3 : 0.8; // a beat after a message lands before the next one moves
// Within a route the chain flows: a part lights as the pulse reaches it and the
// next wire starts almost at once; every wire and part of the route stays lit
// until the message lands, then they fade together.
const THRU = 0.06;
function route(c, t0, legs) {
  let t = t0, last = null;
  const hs = [], parts = [];
  for (let i = 0; i < legs.length; i++) {
    const l = legs[i];
    if (typeof l === "string") { parts.push([l, last.land - 0.08, i === legs.length - 1]); t = last.land + THRU; continue; }
    last = hop(c, l, t);
    hs.push(last);
  }
  const end = last.land;
  for (const h of hs) h.done = end + 0.5;
  for (const [p, a, isEnd] of parts) glowAt(p, c, [a, isEnd ? end + 0.8 : end + 0.5]);
  return { hops: hs, t0, land: end, done: end + 0.5, first: hs[0], last };
}
// one chain to the hub, then on to several places at once; all of it stays lit to the last arrival
function fork(c, t0, trunk, ...branches) {
  const a = route(c, t0, trunk);
  const bs = branches.map((legs) => route(c, a.land + THRU, legs));
  const end = Math.max(...bs.map((b) => b.land));
  for (const h of [...a.hops, ...bs.flatMap((b) => b.hops)]) h.done = end + 0.5;
  glowAt("hub", c, [a.land - 0.08, end + 0.5]);
  return { a, bs, land: end, done: end + 0.5, t0 };
}
// when a chain that passes the hub reaches it
const atHub = (r) => r.hops[1].land;

// ---------- the timeline ----------
const R = DEMO ? 0.5 : 1.6;    // the still moment after each scene
const HEAD = DEMO ? 0 : 0.8;   // a scene opens on its starting state for a moment before anything moves
const TAIL = DEMO ? 0.5 : 1.8; // and ends this long after its last step
const S = [];                  // scenes [start, end]
let t = 0.8;
// open a scene: s.go is when its first step starts; close it after its last step
const open = () => { const s = [t, 0]; s.go = t + HEAD; S.push(s); return s; };
const close = (s, ...extra) => {
  const last = Math.max(...hops.filter((h) => h.t0 >= s[0]).map((h) => h.done), ...extra);
  s[1] = last + TAIL;
  t = s[1] + R;
};

// 1. every box builds: the leads start one after another, quickly, and all run on
const s1 = open();
const run1 = (i, d = 0) => [s1.go + i * 0.35 + d, 0];
const RUN1 = { b: run1(0), bx: run1(0, 0.18), h: run1(1), hx: run1(1, 0.18) };
close(s1, s1.go + 0.7 + (DEMO ? 1.6 : 2.4));
for (const w of Object.values(RUN1)) w[1] = s1[1] - 0.3;

// 2. your chat keeps leads on other boxes in step: it starts a lead on build-box, then one on
// hub-box, each a box command through the hub; holds app-012 until api-007 lands; releases it
const s2 = open();
const C = {};
C.s1 = route(CMD, s2.go, boxCmd("b", 0));                       // bmesh build api 007: build-box's serve starts api-007
C.s2 = route(CMD, C.s1.land + PAUSE, boxCmd("h", 0));           // bmesh build app 012: hub-box's serve starts app-012
C.hold = route(CMD, C.s2.land + 1.6 * F, [...up("l", 0), ...down("h", 0)]); // a now hold: app-012 reads it and stops
C.gate = C.hold.land + 0.15;
C.bLand = C.gate + 1.8 * F;                                     // api-007, on build-box, lands
C.e = route(MSG, C.bLand + 0.5 * F, [...up("b", 0), ...down("l", 0)]);
// the release: through hub-box's serve, which wakes app-012
C.rel = route(CMD, C.e.land + PAUSE + 0.2 * F, [...up("l", 0), ...svIn("h"), W_.svTo("h", 0)]);
C.wake = C.rel.land;
close(s2, C.wake + 2.0 * F);

// 3. a check goes to the box that can run it: app-012's xcode job needs macOS; build-box is the Mac
const s3 = open();
const Q = {};
Q.q = route(CMD, s3.go, up("h", 0));
Q.park = [Q.q.land, Q.q.land + 1.6 * F];                       // waits on the hub for a Mac
Q.take = route(CMD, Q.park[1], [...svIn("b"), W_.svTo("b", 2)]); // build-box's serve takes it and runs the routine
Q.run = [Q.take.land, Q.take.land + 2.0 * F];
Q.rep = route(MSG, Q.run[1] + 0.3, [...fromRoutine("b", 2), ...down("h", 0)]); // the result: app-012 reads it
close(s3);

// 4. one live stream: every event goes into the hub, and hub-box's serve shows it on the console
const s4 = open();
const P = [];
const GAP4 = DEMO ? 2.6 : 4.2;
const toCon = (legs, t0, who, what, col) => { const a = route(MSG, t0, [...legs, ...svIn("h"), W_.con]); P.push({ a, who, what, col, at: a.land }); };
toCon(up("b", 0), s4.go, "api-007", "asking", "--am");
toCon(up("h", 0), s4.go + GAP4, "app-012", "blocked", "--rd");
toCon(svOut("l"), s4.go + 2 * GAP4, "laptop", "approval", "--hd"); // the laptop's serve files an approval
close(s4, P[2].at + (DEMO ? 0.8 : 1.6));

// 5. a landing levels every box: app-012 lands on hub-box; repo.landed reaches every box over the
// stream; the laptop, asleep, catches up when it wakes and holds its plugin checkout for your approval
const s5 = open();
const L = {};
const SETTLE = DEMO ? 0.4 : 1.6; // in this scene, a longer pause after each chain lands, to take in what changed
L.sleep = [ONLY === 5 ? s5[0] - 1 : s5[0] + 0.3, 0]; // its own picture opens with the laptop already asleep
// app-012 runs bmesh land; hub-box's daemon lands it and its checkout moves
L.req = route(CMD, s5.go, [...up("h", 0), ...svIn("h"), W_.svTo("h", 3)]);
L.land = L.req.land;
// repo.landed: from hub-box's serve into the hub, out to build-box's serve, which levels its checkout
L.ann = route(MSG, L.land + SETTLE, [...svOut("h"), ...svIn("b"), W_.svTo("b", 3)]);
L.wake = L.ann.land + SETTLE + 0.6 * F;
L.sleep[1] = L.wake;
// the laptop wakes; its stream reconnects and catches up: its app checkout levels ...
L.take = route(MSG, L.wake + SETTLE * 0.6, [...svIn("l"), W_.svTo("l", 2)]);
L.ff = L.take.land;
// ... and its plugins checkout, plugin-bearing on a secure box, is held for your approval
L.hp = hop(MSG, W_.svTo("l", 3), L.take.last.t0);
L.hp.done = L.take.done;
L.held = L.hp.land;
// you run bmesh box approve: it reads the approval key (a bmesh: dialog, then Keychain's) ...
L.ap1 = route(CMD, L.held + SETTLE + 0.4, [W_.toCl("l", 0), "clL", rev(W_.toCl("l", 1))]);
// ... and the signed approval goes through the hub to the laptop's serve, which checks it and moves the checkout
L.ap2 = route(CMD, L.ap1.land + 1.1, [W_.toCl("l", 1), "clL", W_.clUp("l"), "hub", ...svIn("l"), W_.svTo("l", 3)]);
L.moved = L.ap2.land;
close(s5, L.moved + 3.0 * F);

// when the laptop sleeps; in the levelling scene's own picture it dozes off again at the end, so the loop is seamless
const SLEEPS = DEMO ? [] : ONLY === 5 ? [L.sleep, [s5[1] - 0.2, s5[1] + 5]] : [L.sleep];
// the loop: the demo runs every scene; a scene's picture runs a short still, that scene, and a short still
if (ONLY === 1) { ORIGIN = s1.go + 1.5; T = 3; } // every box simply running: the loop sits inside the scene, after the starts
else if (ONLY) { const [a, b] = S[ONLY - 1]; ORIGIN = a; T = +(b + 0.5 - ORIGIN).toFixed(2); } // from the scene's opening state to just after its last fade
else T = +t.toFixed(2); // the last still runs into the first scene
// every message is home, and has faded, before its scene ends
for (const h of hops) {
  const sc = S.find(([a, b]) => h.t0 >= a && h.t0 < b);
  if (!sc || h.done > sc[1] - 0.3) throw new Error(`a hop at ${h.t0.toFixed(1)}s overruns its scene ${JSON.stringify(sc)}`);
}

// ---------- the demo's story ----------
// The demo isn't the scenes in a row: it's one workflow, end to end, that touches each of them once.
// Your chat on the laptop starts api-007 on build-box and app-012 on hub-box, each a box command
// through the hub; app-012's xcode check goes to the Mac and back; api-007 asks (it shows on the
// console); you hold app-012 until api-007 lands; you release it; app-012 lands, and repo.landed
// levels build-box and the laptop. Then it all settles and starts again.
let ST = null, OB = null;
if (ONE) {
  hops.length = 0;
  for (const k of Object.keys(at)) delete at[k];
  OB = {};
  const BEAT = 1.2; // on one box every wire is short and close together: a longer beat keeps messages apart
  const LONG = 2.2; // and a longer one still between the story's steps
  const POST = 2.6; // and after a lead lands and the console shows it, before the next action
  const oneCmd = (i) => [...up("h", 0), ...svIn("h"), W_.svTo("h", i)];
  // a lead runs bmesh land -> hub -> serve -> app checkout moves, then serve notifies the console via hub
  const land = (i, t) => {
    const req = route(CMD, t, [...up("h", i), ...svIn("h"), W_.svTo("h", 5)]);
    const e = route(MSG, req.land + 0.45, [...svOut("h"), ...svIn("h"), W_.con]);
    return { req, at: req.land, e };
  };
  OB.s1 = route(CMD, 0.8, oneCmd(1));                             // bmesh build app 012
  OB.s2 = route(CMD, OB.s1.land + 0.5, oneCmd(2));                // bmesh build app 013 (box cap reached)
  OB.go = [OB.s1.land, OB.s2.land];
  OB.try3 = OB.go[1] + 0.7;                                       // you ask for app-014 too: refused, the box is at its cap
  const toRoutine = [rev(W_.svUp("h")), "svH", W_.svTo("h", 4)];  // the hub to this box's serve, which runs it
  // app-012 queues xcode; the routine is free, so it runs straight away: one chain to it
  OB.take = route(CMD, OB.go[1] + LONG, [...up("h", 1), ...toRoutine]);
  OB.q = OB.take;
  // app-013 queues xcode too; the routine runs one job at a time and it's busy, so the job waits on the hub
  OB.q2 = route(CMD, OB.take.land + LONG, up("h", 2));
  OB.rep = route(MSG, OB.q2.land + 1.5 * BEAT, [...fromRoutine("h", 4), ...down("h", 1)]); // app-012's result
  OB.run = [OB.take.land, OB.rep.t0 - 0.1];
  OB.take2 = route(CMD, OB.rep.land + BEAT, toRoutine);                          // the routine is free: app-013's job runs
  OB.rep2 = route(MSG, OB.take2.land + 1.2 * BEAT, [...fromRoutine("h", 4), ...down("h", 2)]); // app-013's result
  OB.run2 = [OB.take2.land, OB.rep2.t0 - 0.1];
  OB.l2 = land(2, OB.rep2.land + BEAT);                                          // app-013 lands first
  OB.s3 = route(CMD, OB.l2.e.land + POST, oneCmd(3));                            // a slot is free: start app-014
  OB.go3 = OB.s3.land;
  // app-014 is quick but builds on app-012's change: you hold it until app-012 lands
  OB.hold = route(CMD, OB.go3 + LONG, [...up("h", 0), ...down("h", 3)]);
  OB.gate = OB.hold.land + 0.15;
  OB.l1 = land(1, OB.gate + BEAT);                                               // app-012, working all along, lands
  OB.rel = route(CMD, OB.l1.e.land + POST, [...up("h", 0), ...svIn("h"), W_.svTo("h", 3)]); // release; serve wakes app-014
  OB.wake = OB.rel.land;
  OB.l3 = land(3, OB.wake + BEAT);                                               // app-014 lands
  OB.end = OB.l3.e.land + POST;
  OB.cards = [
    { who: "app-013", what: "landed", col: "--ok", at: OB.l2.e.land },
    { who: "app-012", what: "landed", col: "--ok", at: OB.l1.e.land },
    { who: "app-014", what: "landed", col: "--ok", at: OB.l3.e.land },
  ];
  ORIGIN = 0;
  T = +(OB.end + 0.7).toFixed(2);
}
if (DEMO) {
  hops.length = 0;
  for (const k of Object.keys(at)) delete at[k];
  ST = {};
  const BEAT = 0.8; // every message starts at least this long after the one before it lands
  const POST = 1.6; // and after a lead lands and its report reaches you and the console
  ST.s1 = route(CMD, 0.8, boxCmd("b", 0));                       // bmesh build api 007, run on build-box
  ST.s2 = route(CMD, ST.s1.land + 0.5, boxCmd("h", 0));          // bmesh build app 012, run on hub-box
  ST.q = route(CMD, ST.s2.land + 1.0, up("h", 0));               // app-012 queues xcode
  ST.park = [ST.q.land, ST.q.land + 0.9];                        // it waits for a Mac
  ST.take = route(CMD, ST.park[1], [...svIn("b"), W_.svTo("b", 2)]);
  ST.run = [ST.take.land, 0]; // runs until just before its result goes back
  ST.ask = fork(MSG, ST.take.land + BEAT, up("b", 0), down("l", 0), [...svIn("h"), W_.con]); // api-007 asks: to you and the console
  ST.rep = route(MSG, ST.ask.land + BEAT, [...fromRoutine("b", 2), ...down("h", 0)]);          // the result, to app-012
  ST.run[1] = ST.rep.t0 - 0.1;
  ST.hold = route(CMD, ST.rep.land + BEAT, [...up("l", 0), ...down("h", 0)]);       // hold app-012 until api-007 lands
  ST.gate = ST.hold.land + 0.15;
  ST.lbReq = route(CMD, ST.gate + BEAT, [...up("b", 0), ...svIn("b")]);             // api-007 runs bmesh land; build-box's serve lands it
  ST.lb = ST.lbReq.land;
  ST.e1 = fork(MSG, ST.lb + 0.4, svOut("b"), down("l", 0), [...svIn("h"), W_.con]);
  ST.rel = route(CMD, ST.e1.land + POST, [...up("l", 0), ...svIn("h"), W_.svTo("h", 0)]); // release; serve wakes app-012
  ST.wake = ST.rel.land;
  ST.lhReq = route(CMD, ST.wake + 0.9, [...up("h", 0), ...svIn("h"), W_.svTo("h", 3)]); // app-012 runs bmesh land; hub-box's serve moves app
  ST.lh = ST.lhReq.land;
  // repo.landed: from hub-box's serve through the hub to build-box, the laptop, and the console
  ST.e2 = fork(MSG, ST.lh + 0.5, svOut("h"), [...svIn("b"), W_.svTo("b", 3)], [...svIn("l"), W_.svTo("l", 2)], [...svIn("h"), W_.con]);
  ST.end = ST.e2.land + 2.2;                                                       // the finished state holds, then fades
  ST.cards = [
    { who: "api-007", what: "asking", col: "--am", at: ST.ask.bs[1].land },
    { who: "api-007", what: "landed", col: "--ok", at: ST.e1.bs[1].land },
    { who: "app-012", what: "landed", col: "--ok", at: ST.e2.bs[2].land },
  ];
  ORIGIN = 0;
  T = +(ST.end + 0.7).toFixed(2);
}

// ---------- dimming ----------
// A part plays in some scenes; in the others it dims while the scene runs.
const DIM = 0.28;
function dimFor(plays) {
  if (DEMO || ONE) return anim([[0, { opacity: 1 }], [1e9, { opacity: 1 }]]); // in the demo's one workflow, everything takes part
  // a scene's own picture opens ready: what plays no part is dimmed from the first frame and stays so
  if (ONLY) { const o = plays.includes(ONLY) ? 1 : DIM; return anim([[0, { opacity: o }], [1e9, { opacity: o }]]); }
  const pts = [[0, { opacity: 1 }]];
  S.forEach(([a, b], i) => {
    if (plays.includes(i + 1)) return;
    pts.push([a, { opacity: 1 }], [a + 0.5, { opacity: DIM }], [b - 0.1, { opacity: DIM }], [b + 0.4, { opacity: 1 }]);
  });
  pts.push([1e9, { opacity: 1 }]);
  return anim(pts);
}
const part = (plays, inner) => `<g class="an${ONLY && !plays.includes(ONLY) ? " rm-dim" : ""}" ${A(dimFor(plays))}>${inner}</g>`;

// ---------- rows ----------
const glows = [];
const ring = (x, y, w, h, r, c, ws, fade = 0.2, fadeOut = 0.4) => glows.push(rect(x, y, w, h, r, `rg ${c}-s an hide`, A(windows(ws, 0, 1, fade, fadeOut))));
const rowGlow = (r, c, ws) => ring(r.x, r.y, r.w, r.h, 6, c, ws);
const pulse = (r, c, t) => ring(r.x, r.y, r.w, r.h, 6, c, [[t, t + 0.2]], 0.12, 0.35);
function mkRow(b, i, path, role, opt = {}) {
  const x = ROWX(b) + (opt.indent ?? 0), w = ROWW - (opt.indent ?? 0), y = RY[i] - RH / 2;
  const r = { x, y, w, h: RH, cy: RY[i], role, xe: x + w - 12, size: opt.size ?? 13 };
  r.ix = r.xe - sw(role) - 14; // where a state mark sits, left of the role
  if (!role) r.ix = r.xe - 10;
  r.svg = `${rect(x, y, w, RH, 6, "nd")}<circle cx="${x + 14}" cy="${RY[i]}" r="4.5" fill="var(--mu)"/>${text(x + 27, RY[i] + r.size * 0.35, esc(path), opt.cls ?? `m${r.size}`)}${role ? text(r.xe, RY[i] + 4.5, role, "s13 mu", 'text-anchor="end"') : ""}`;
  r.marks = [];
  return r;
}
// a state mark left of the role, and the role lit in its colour
const SPIN = (() => {
  const d = [];
  for (let k = 0; k < 8; k++) {
    const a = (k / 8) * 2 * Math.PI;
    d.push(`<circle cx="${(5 * Math.sin(a)).toFixed(2)}" cy="${(-5 * Math.cos(a)).toFixed(2)}" r="1.5" opacity="${(1 - k * 0.11).toFixed(2)}"/>`);
  }
  return `<g class="spin">${d.join("")}</g>`;
})();
const PAUSEMARK = `<rect x="-3.5" y="-4.5" width="2.5" height="9" rx="1"/><rect x="1" y="-4.5" width="2.5" height="9" rx="1"/>`;
const MARK = {
  run: ["wk", SPIN],
  // listening: a dot with arcs either side, the outer ones pulsing slowly
  listen: ["tl", `<circle r="2.2"/><path class="arc" d="M-5 -3.5 A5 5 0 0 0 -5 3.5 M5 -3.5 A5 5 0 0 1 5 3.5"/><path class="arc a2" d="M-8.5 -6 A9 9 0 0 0 -8.5 6 M8.5 -6 A9 9 0 0 1 8.5 6"/>`],
  held: ["hd", PAUSEMARK],
  done: ["ok", `<path d="M-4.5 0.5 L-1.5 3.5 L4.5 -3.5" class="ck"/>`],
  // held: the spinner stays where it was, stopped and grey
  frozen: ["mu", SPIN.replace('class="spin"', "")],
  // you sending a hold, or a release
  sendHold: ["cm", PAUSEMARK],
  sendGo: ["cm", `<path d="M-3 -5 L4.5 0 L-3 5 Z"/>`],
  // the approval key in use: a padlock
  key: ["cm", `<rect x="-4.5" y="-1" width="9" height="6.5" rx="1.5"/><path d="M-2.6 -1 V-3.2 A2.6 2.6 0 0 1 2.6 -3.2 V-1" fill="none" stroke="var(--cm)" stroke-width="1.6"/>`],
};
// and the state dot takes the mark's colour
function mark(r, kind, ws) {
  const [c, g] = MARK[kind];
  const ix = kind === "listen" ? r.ix - 5 : r.ix;
  r.marks.push(`<g class="an hide" ${A(windows(ws, 0, 1, 0.15, 0.15))}><circle cx="${r.x + 14}" cy="${r.cy}" r="4.5" fill="var(--${c})"/><g transform="translate(${ix.toFixed(1)},${r.cy})" class="${c}">${g}</g>${r.role ? text(r.xe, r.cy + 4.5, r.role, `s13 ${c}`, 'text-anchor="end"') : ""}</g>`);
}
function rmMark(r, kind) {
  const [c, g] = MARK[kind];
  const ix = kind === "listen" ? r.ix - 5 : r.ix;
  r.marks.push(`<g class="rm"><circle cx="${r.x + 14}" cy="${r.cy}" r="4.5" fill="var(--${c})"/><g transform="translate(${ix.toFixed(1)},${r.cy})" class="${c}">${g}</g>${r.role ? text(r.xe, r.cy + 4.5, r.role, `s13 ${c}`, 'text-anchor="end"') : ""}</g>`);
}
// the gaps between a node's working windows, within [a, b]
const between = (work, a, b) => {
  const out = [];
  let t = a;
  for (const [x, y] of [...work].sort((p, q) => p[0] - q[0])) { if (x - 0.4 > t + 1.0) out.push([t, x - 0.4]); t = Math.max(t, y + 0.4); }
  if (b > t + 1.0) out.push([t, b]);
  return out;
};
// working windows with gaps too short to read as listening closed up
const closed = (work) => {
  const m = [];
  for (const w of [...work].sort((p, q) => p[0] - q[0])) { const p = m[m.length - 1]; if (p && w[0] - p[1] < 1.6) p[1] = Math.max(p[1], w[1]); else m.push([...w]); }
  return m;
};
// the state dot in another colour
const dotAs = (r, c, ws) => r.marks.push(`<circle class="an hide" ${A(windows(ws, 0, 1, 0.2))} cx="${r.x + 14}" cy="${r.cy}" r="4.5" fill="var(${c})"/>`);
const rmDot = (r, c) => r.marks.push(`<circle class="rm" cx="${r.x + 14}" cy="${r.cy}" r="4.5" fill="var(${c})"/>`);
const row = (r) => r.svg + r.marks.join("");
// a small grey tag in a row, naming the command that just arrived
function tag(r, label, t0, dur, x = r.x + 96) {
  const w = Math.round(label.length * 6.6 + 16);
  glows.push(`<g class="an hide" ${A(windows([[t0, t0 + dur]], 0, 1, 0.15, 0.3))}>${rect(x, r.cy - 9, w, 18, 9, "tg")}${text(x + w / 2, r.cy + 4.3, label, "s13 cm", 'text-anchor="middle"')}</g>`);
}
function rmTag(r, label, x = r.x + 96) {
  const w = Math.round(label.length * 6.6 + 16);
  glows.push(`<g class="rm">${rect(x, r.cy - 9, w, 18, 9, "tg")}${text(x + w / 2, r.cy + 4.3, label, "s13 cm", 'text-anchor="middle"')}</g>`);
}
// where a held lead stopped: a bar at the row's edge
const heldBar = (r, a, b) => glows.push(`<rect x="${r.x + r.w - 5}" y="${r.y + 5}" width="3" height="${RH - 10}" rx="1.5" class="cm an hide" ${A(windows([[a, b]], 0, 1, 0.15, 0.25))}/>`);

// a checkout: the repo on the left; its branch and the commit it's at together on the right
function mkCheckout(b, i, repo, sha) {
  const x = ROWX(b), w = ROWW, y = RY[i] - RH / 2;
  const r = { x, y, w, h: RH, cy: RY[i], xe: x + w - 12, base: sha, marks: [] };
  r.svg = `${rect(x, y, w, RH, 6, "nd ck-row")}${text(x + 12, RY[i] + 4.55, repo, "m13")}`;
  r.at = (body, cls = "") => text(r.xe, RY[i] + 4.55, body, `m13${cls ? " " + cls : ""}`, 'text-anchor="end"');
  r.main = (s, cls = "mu") => `<tspan class="mu">main </tspan><tspan class="${cls}">${s}</tspan>`;
  r.marks.push(r.at(r.main(sha)));
  return r;
}
// states a checkout passes through, each [from, to, body]; the old commit shows before and after
function states(r, list, end) {
  r.marks.length = 0;
  const rmFinal = ONE || DEMO || ONLY === 5;
  r.marks.push(`<g class="an${rmFinal ? " rm-hide" : ""}" ${A(windows([[list[0][0], end + 0.35]], 1, 0, 0.08, 0.12))}>${r.at(r.main(r.base))}</g>`);
  list.forEach(([a, b, body], i) => r.marks.push(`<g class="an hide" ${A(windows([[a + 0.08, (i + 1 < list.length ? list[i + 1][0] - 0.08 : end)]], 0, 1, 0.08, 0.08))}>${r.at(body)}</g>`));
  if (rmFinal) r.marks.push(`<g class="rm">${r.at(list[list.length - 1][2])}</g>`);
}
const st = (word, cls) => `<tspan class="s13 ws ${cls}">${word}</tspan> `;
// held for an approval: the words in slate, and a pause mark left of them while it holds
const heldAs = (words) => `<tspan class="s13 ws hd">${words}</tspan>`;
const heldMark = (r, words, a, b) => r.marks.push(`<g class="an hide" ${A(windows([[a + 0.25, b]], 0, 1, 0.2, 0.3))}><g transform="translate(${(r.xe - sw(words) - 10).toFixed(1)},${r.cy})" class="hd">${PAUSEMARK}</g></g>`);

// ---------- the boxes ----------
const head = (b, name, role, os) => {
  const x = BX[b], nw = name.length * 9.2;
  return `<circle cx="${x + 18}" cy="${BOX.y + 24}" r="5" fill="var(--ok)"/>${text(x + 31, BOX.y + 29.5, name, "s16 b")}${role ? pill(x + 31 + nw + 10, BOX.y + 13, role) : ""}${os ? text(x + BOX.w - 16, BOX.y + 29.5, os, "s13 mu", 'text-anchor="end"') : ""}`;
};
const panel = (b) => rect(BX[b], BOX.y, BOX.w, BOX.h, 10, "pn");
// bmesh, in two halves: serve (always on, its dot stays green) and the commands sessions run
const serveOf = (b, plays) => part(plays, `${rect(SV(b).x, BAR.y, SV(b).w, BAR.h, 8, "cmp")}${text(SV(b).x + 24, BAR.y + 17.5, "bmesh serve", "m13")}`) + `<circle cx="${SV(b).x + 13}" cy="${BAR.y + 13}" r="4" fill="var(--ok)"/>`;
const cmdsOf = (b, plays) => part(plays, `${rect(CL(b).x, BAR.y, CL(b).w, BAR.h, 8, "cmp")}${text(CL(b).x + CL(b).w / 2, BAR.y + 17.5, "bmesh cli", "m13", 'text-anchor="middle"')}`);
const cmp = (P, name, sub) => [rect(P.x, P.y, P.w, P.h, 8, "cmp"), text(P.x + 14, P.y + 21, name, "s16 b"), text(P.x + 14, P.y + 40, sub, "s13 mu")].join("");
// a member's note where the hub would be
const member = (b) => `${text(BX[b] + 16, NH.y + 19, "member: dials hub-box's hub,", "s13 mu")}${text(BX[b] + 16, NH.y + 37, "signed HTTP and one SSE stream", "s13 mu")}`;

// build-box: a worker, the Mac
const bL = mkRow("b", 0, "api-007", "lead", { size: 14 });
const bX = mkRow("b", 1, "api-007.db", "executor", { indent: 18 });
const bM = mkRow("b", 2, "routine.xcode", "routine");
const bC = mkCheckout("b", 3, "app", "3f2a9c1e");
// hub-box: runs the hub, and is the admin box
const hL = mkRow("h", 0, "app-012", "lead", { size: 14 });
const hX = mkRow("h", 1, "app-012.ui", "executor", { indent: 18 });
const hV = mkRow("h", 2, "routine.review", "routine");
const hC = mkCheckout("h", 3, "app", "3f2a9c1e");
// the laptop: secure, where you work; its sessions load plugins from the plugins checkout
const lO = mkRow("l", 0, "you", ONLY === 5 ? "shell" : "chat", { size: 14, cls: "s14 b" });
const lK = mkRow("l", 1, "approval key", "Keychain", { cls: "s13" });
const lC = mkCheckout("l", 2, "app", "3f2a9c1e");
const lP = mkCheckout("l", 3, "plugins", "5c1e0a92");
// the one box: you, three leads, the xcode routine and the checkout
const O = ONE ? {
  co: mkRow("h", 0, "you", "chat", { size: 14, cls: "s14 b" }),
  t1: mkRow("h", 1, "app-012", "lead", { size: 14 }),
  t2: mkRow("h", 2, "app-013", "lead", { size: 14 }),
  t3: mkRow("h", 3, "app-014", "lead", { size: 14 }),
  rx: mkRow("h", 4, "routine.xcode", "routine"),
  ck: mkCheckout("h", 5, "app", "3f2a9c1e"),
} : null;

const sent = (r, c, rt) => rowGlow(r, c, [[rt.t0, rt.done]]); // the sender stays lit until its chain has connected
const got = (r, c, rt) => rowGlow(r, c, [[rt.land, rt.done + 0.3]]);
if (ONE) {
  const E = OB.end - 0.4, { co, t1, t2, t3, rx, ck } = O;
  // you: start two leads; start the third when a slot frees; hold it; release it; listen in between
  const work = [[OB.s1.t0, OB.try3 + 0.2], [OB.s3.t0, OB.s3.land]];
  const sendHold = [OB.hold.t0 - 0.5, OB.hold.land], sendGo = [OB.rel.t0 - 0.5, OB.rel.land];
  mark(co, "run", work); mark(co, "sendHold", [sendHold]); mark(co, "sendGo", [sendGo]);
  mark(co, "listen", between(closed([...work, sendHold, sendGo]), OB.try3 + 0.3, E));
  sent(co, "cm", OB.s1); sent(co, "cm", OB.s2); sent(co, "cm", OB.s3);
  pulse(t3, "am", OB.try3); // the third start is refused: two leads already working on this box
  pulse(t1, "cm", OB.go[0]); pulse(t2, "cm", OB.go[1]); pulse(t3, "cm", OB.go3);
  // app-012: queues xcode, gets its result, keeps working, lands
  mark(t1, "run", [[OB.go[0], OB.l1.at - 0.35]]); mark(t1, "done", [[OB.l1.at, E]]);
  sent(t1, "cm", OB.q); got(t1, "tl", OB.rep);
  // app-013: queues xcode, waits while the routine is busy, runs once it's free, lands first
  mark(t2, "run", [[OB.go[1], OB.q2.land - 0.35], [OB.take2.t0, OB.l2.at - 0.35]]); mark(t2, "frozen", [[OB.q2.land, OB.take2.t0 - 0.35]]); mark(t2, "done", [[OB.l2.at, E]]);
  tag(t2, "wait", OB.q2.land, OB.take2.t0 - OB.q2.land);
  sent(t2, "cm", OB.q2); got(t2, "tl", OB.rep2);
  // app-014: waits for a slot ([runner] max_leads = 2); starts; is held until app-012 lands; released, lands
  tag(t3, "max 2 leads", OB.try3 + 0.5, OB.s3.t0 - OB.try3 - 0.5);
  mark(t3, "run", [[OB.go3, OB.gate - 0.35], [OB.wake, OB.l3.at - 0.35]]); mark(t3, "frozen", [[OB.gate, OB.wake - 0.35]]); mark(t3, "done", [[OB.l3.at, E]]);
  heldBar(t3, OB.gate, OB.wake - 0.1);
  tag(t3, "hold", OB.hold.land, 1.6); tag(t3, "release", OB.rel.land, 1.6);
  sent(co, "cm", OB.hold); got(t3, "cm", OB.hold); sent(co, "cm", OB.rel); got(t3, "cm", OB.rel);
  // the xcode routine, run by this box's serve
  mark(rx, "run", [OB.run, OB.run2]); got(rx, "cm", OB.take); sent(rx, "tl", OB.rep); got(rx, "cm", OB.take2); sent(rx, "tl", OB.rep2);
  // each land runs through serve to move the checkout, then reports to the console
  for (const [r, l] of [[t2, OB.l2], [t1, OB.l1], [t3, OB.l3]]) {
    sent(r, "cm", l.req);
    rowGlow(ck, "cm", [[l.at, l.at + 0.8]]);
  }
  states(ck, [
    [OB.l2.at, 0, `${st("+1", "ok")}${ck.main("9b4e2c71", "ok")}`],
    [OB.l1.at, 0, `${st("+2", "ok")}${ck.main("c05a7d3e", "ok")}`],
    [OB.l3.at, 0, `${st("+3", "ok")}${ck.main("81d0b7a4", "ok")}`],
  ], E);
  rmMark(co, "listen"); rmMark(t1, "done"); rmMark(t2, "done"); rmMark(t3, "done");
} else if (!DEMO) {
// scene 1: every box builds, each on its own
mark(hL, "run", [RUN1.h]); mark(hX, "run", [RUN1.hx]);
mark(bL, "run", [RUN1.b]); mark(bX, "run", [RUN1.bx]);
pulse(hL, "cm", RUN1.h[0]); pulse(bL, "cm", RUN1.b[0]);

// scene 2: you start the leads, hold one, release it; you listen in between
const work2 = [C.s1.t0 - 0.3, C.s2.land];
const sendHold = [C.hold.t0 - 0.5, C.hold.land], sendGo = [C.e.land + 0.2, C.rel.land];
mark(lO, "run", [work2]); mark(lO, "sendHold", [sendHold]); mark(lO, "sendGo", [sendGo]);
mark(lO, "listen", between(closed([work2, sendHold, sendGo]), C.s1.t0, s2[1] - 0.3));
sent(lO, "cm", C.s1); sent(lO, "cm", C.s2);
pulse(bL, "cm", C.s1.land); pulse(hL, "cm", C.s2.land);
mark(bL, "run", [[C.s1.land, C.bLand - 0.35]]); mark(bL, "done", [[C.bLand, s2[1] - 0.2]]);
mark(hL, "run", [[C.s2.land, C.gate - 0.35], [C.wake, s2[1] - 0.3]]); mark(hL, "frozen", [[C.gate, C.wake - 0.35]]);
heldBar(hL, C.gate, C.wake - 0.1);
tag(hL, "hold", C.hold.land, 1.8); tag(hL, "release", C.rel.land, 1.8);
sent(lO, "cm", C.hold); got(hL, "cm", C.hold);
sent(bL, "tl", C.e); got(lO, "tl", C.e);
sent(lO, "cm", C.rel); got(hL, "cm", C.rel);

// scene 3: a check that needs a Mac
sent(hL, "cm", Q.q);
mark(hL, "run", [[s3[0] + 0.2, s3[1] - 0.3]]);
mark(bM, "run", [Q.run]);
got(bM, "cm", Q.take);
sent(bM, "tl", Q.rep); got(hL, "tl", Q.rep);

// scene 4: the stream to the console
sent(bL, "tl", P[0].a); dotAs(bL, "--am", [[P[0].a.t0, s4[1] - 0.2]]);
sent(hL, "tl", P[1].a); dotAs(hL, "--rd", [[P[1].a.t0, s4[1] - 0.2]]);
rowGlow(lP, "hd", [[P[2].a.t0 - 0.6, P[2].a.done]]);

// scene 5: levelling
const e5 = s5[1] - 0.2;
mark(hL, "run", [[s5[0] + 0.2, L.land - 0.35]]); mark(hL, "done", [[L.land, e5]]);
sent(hL, "cm", L.req);
rowGlow(hC, "cm", [[L.land, L.land + 0.9]]);
got(bC, "tl", L.ann); got(lC, "tl", L.take);
rowGlow(lP, "tl", [[L.held, L.held + 0.9]]);
mark(lO, "run", [[L.ap1.t0 - 0.3, L.ap2.t0 + 0.3]]);
mark(lO, "listen", between([[L.ap1.t0 - 0.3, L.ap2.t0 + 0.3]], L.wake + 0.3, e5));
tag(lO, "box approve", L.ap1.t0, L.ap2.t0 - L.ap1.t0 + 0.6, lO.x + 62);
sent(lO, "cm", L.ap1);
mark(lK, "key", [[L.ap1.land, L.ap2.t0 + 0.4]]);
got(lP, "cm", L.ap2);

const NEW = "81d0b7a4";
states(hC, [[L.land, 0, `${st("+3", "ok")}${hC.main(NEW, "ok")}`]], e5);
states(bC, [[L.ann.land, 0, `${st("+3", "ok")}${bC.main(NEW, "ok")}`]], e5);
states(lC, [[L.ff, 0, `${st("+3", "ok")}${lC.main(NEW, "ok")}`]], e5);
states(lP, [[L.held, 0, heldAs("waits for you")], [L.moved, 0, `${st("+2", "ok")}${lP.main("7d3e9a10", "ok")}`]], e5);
heldMark(lP, "waits for you", L.held, L.moved - 0.15);

if (ONLY === 1) { rmMark(hL, "run"); rmMark(hX, "run"); rmMark(bL, "run"); rmMark(bX, "run"); }
else if (ONLY === 2) { rmMark(lO, "listen"); rmMark(bL, "done"); rmMark(hL, "run"); rmTag(hL, "release"); }
else if (ONLY === 3) { rmMark(hL, "run"); rmMark(bM, "run"); }
else if (ONLY === 4) { rmDot(bL, "--am"); rmDot(hL, "--rd"); glows.push(rect(lP.x, lP.y, lP.w, lP.h, 6, "rg hd-s rm")); }
else if (ONLY === 5) { rmMark(hL, "done"); rmMark(lO, "listen"); rmMark(lK, "key"); }
} else // the demo's marks
{
  const E = ST.end - 0.4, NEW = "81d0b7a4";
  // you: start the leads, hold, release; listen in between
  const work = [[ST.s1.t0 - 0.3, ST.s2.land]];
  const sendHold = [ST.hold.t0 - 0.5, ST.hold.land], sendGo = [ST.rel.t0 - 0.5, ST.rel.land];
  mark(lO, "run", work); mark(lO, "sendHold", [sendHold]); mark(lO, "sendGo", [sendGo]);
  mark(lO, "listen", between(closed([...work, sendHold, sendGo]), ST.s2.land, E));
  sent(lO, "cm", ST.s1); sent(lO, "cm", ST.s2);
  pulse(bL, "cm", ST.s1.land); pulse(hL, "cm", ST.s2.land);
  // app-012: runs, queues xcode, gets its result, is held, released, lands
  mark(hL, "run", [[ST.s2.land, ST.gate - 0.35], [ST.wake, ST.lh - 0.35]]); mark(hL, "frozen", [[ST.gate, ST.wake - 0.35]]); mark(hL, "done", [[ST.lh, E]]);
  mark(hX, "run", [[ST.s2.land + 0.2, ST.lh - 0.35]]);
  heldBar(hL, ST.gate, ST.wake - 0.1);
  tag(hL, "hold", ST.hold.land, 1.6); tag(hL, "release", ST.rel.land, 1.6);
  sent(hL, "cm", ST.q); got(hL, "tl", ST.rep); sent(lO, "cm", ST.hold); got(hL, "cm", ST.hold); sent(lO, "cm", ST.rel); got(hL, "cm", ST.rel);
  sent(hL, "cm", ST.lhReq);
  // api-007 runs, asks, lands through build-box's serve
  mark(bL, "run", [[ST.s1.land, ST.lb - 0.35]]); mark(bL, "done", [[ST.lb, E]]); mark(bX, "run", [[ST.s1.land + 0.2, ST.lb - 0.35]]);
  dotAs(bL, "--am", [[ST.ask.t0, ST.lb - 0.35]]); sent(bL, "tl", ST.ask.a); got(lO, "tl", ST.ask.bs[0]);
  sent(bL, "cm", ST.lbReq); got(lO, "tl", ST.e1.bs[0]);
  // the xcode routine on build-box
  mark(bM, "run", [ST.run]); got(bM, "cm", ST.take); sent(bM, "tl", ST.rep);
  // app-012's land moves hub-box's checkout; repo.landed levels build-box's and the laptop's
  rowGlow(hC, "cm", [[ST.lh, ST.lh + 0.9]]);
  got(bC, "tl", ST.e2.bs[0]); got(lC, "tl", ST.e2.bs[1]);
  states(hC, [[ST.lh, 0, `${st("+3", "ok")}${hC.main(NEW, "ok")}`]], E);
  states(bC, [[ST.e2.bs[0].land, 0, `${st("+3", "ok")}${bC.main(NEW, "ok")}`]], E);
  states(lC, [[ST.e2.bs[1].land, 0, `${st("+3", "ok")}${lC.main(NEW, "ok")}`]], E);
  rmMark(lO, "listen"); rmMark(bL, "done"); rmMark(hL, "done");
}

// ---------- static wires ----------
// each half's wire up to the hub, and its lane down to the rows it serves
const lane = (x, rows, toX) => `M${x} ${BAR.y + BAR.h} V${Math.max(...rows.map((i) => RY[i]))} ${rows.map((i) => `M${x} ${RY[i]} H${toX}`).join(" ")}`;
// the laptop's halves are drawn to its own edge; the link from there to the hub is drawn apart, so it can break while it sleeps
const upTo = (pts, b) => (b === "l" ? pts.map(([x, y], i) => (i === pts.length - 1 ? [BX.l, y] : [x, y])) : pts);
const svWire = (b, rows) => `<path class="ln" d="${pd(upTo(W_.svUp(b), b))}${rows.length ? " " + lane(svLane(b), rows, ROWX(b)) : ""}"/>`;
const clWire = (b, rows) => `<path class="ln" d="${pd(upTo(W_.clUp(b), b))} ${lane(clLane(b), rows, ROWX(b) + ROWW)}"/>`;
const wires = [];
wires.push(part([2, 3, 5], svWire("b", [0, 2, 3])), part([2, 4], clWire("b", [0])));
wires.push(part([2, 4, 5], svWire("h", [0, 3])), part([2, 3, 4, 5], clWire("h", [0])));
const lpWires = [part([4, 5], svWire("l", [2, 3])), part([2, 5], clWire("l", [0, 1]))];
// the hub <-> laptop link: solid; broken while the laptop sleeps
const lk = `M${NH.x + NH.w} ${LINK} H${BX.l}`;
const LINKDOWN = DEMO ? [] : SLEEPS;
wires.push(part([2, 4, 5], `<path class="ln an" ${A(windows(SLEEPS, 1, 0, 0.3))} d="${lk}"/><path class="ln down an hide" ${A(windows(LINKDOWN, 0, 1, 0.3))} d="${lk}"/>`));
if (CONSOLE && !ONE) wires.push(part([4], `<path class="ln" d="${pd(W_.con)}"/>${text(svLane("h") - 8, CON.y - 6, "SSE", "s13 mu", 'text-anchor="end"')}`));

// a message is a pulse that sweeps its wire from where it starts: a blurred haze
// leads, a soft glow follows and the bright core comes last, so the front is misty
// and the wire seems to light almost at once; it holds, then fades
const litW = [];
const LAYERS = [["haze", -0.06, -0.18], ["glow", 0, -0.08], ["core", 0.08, 0]]; // [class, start shift, end shift]
const inLoop = (a, b) => !ONLY || (b >= ORIGIN && a <= ORIGIN + T);
for (const h of hops) {
  if (!inLoop(h.t0, h.done + 0.5)) continue; // another scene's: never seen in this picture
  const c = h.c.slice(2);
  const paths = LAYERS.map(([cls, s0, s1]) => {
    const a = h.t0 + s0, b = h.land + s1;
    const k = anim([[0, { opacity: 0, "stroke-dashoffset": 100 }], [a - 0.04, { opacity: 0, "stroke-dashoffset": 100 }], [a, { opacity: 1, "stroke-dashoffset": 100 }], [b, { opacity: 1, "stroke-dashoffset": 0 }], [h.done, { opacity: 1, "stroke-dashoffset": 0 }], [h.done + 0.45, { opacity: 0, "stroke-dashoffset": 0 }], [1e9, { opacity: 0, "stroke-dashoffset": 100 }]]);
    return `<path class="an hide lit ${cls} ${c}-s" pathLength="100" ${A(k)} d="${pd(h.pts)}"/>`;
  });
  litW.push(paths.join(""));
}

// ---------- the parts' glows ----------
if (DEMO) glowAt("hub", CMD, ST.park);
else if (ONE) glowAt("hub", CMD, [OB.q2.land, OB.take2.t0 + 0.2]);
else {
  glowAt("hub", CMD, [Q.park[0], Q.park[1]]);
  glowAt("hub", MSG, [atHub(L.ann), L.take.t0 - 0.3]);   // the hub keeps the event the laptop hasn't read
  glowAt("svL", MSG, [L.wake, L.wake + 0.9]);             // the laptop's stream reconnects
}
const SHAPE = { hub: [NH.x, NH.y, NH.w, NH.h, 8] };
for (const b of ["b", "h", "l"]) {
  SHAPE["sv" + PART[b]] = [SV(b).x, BAR.y, SV(b).w, BAR.h, 8];
  SHAPE["cl" + PART[b]] = [CL(b).x, BAR.y, CL(b).w, BAR.h, 8];
}
for (const [p, byc] of Object.entries(at)) for (const [c, ws] of Object.entries(byc)) ring(...SHAPE[p], c.slice(2), ws, 0.15, 0.4);

// ---------- assemble the boxes ----------
const bb = [panel("b"), head("b", "build-box", "worker", "macOS")];
const bbIn = [
  part([2, 3, 4, 5], member("b")),
  serveOf("b", [2, 3, 5]), cmdsOf("b", [2, 4]),
  part([1, 2, 4], row(bL)),
  part([1], `<path class="tr" d="M${bL.x + 14} ${bL.y + RH} V${RY[1]} H${bX.x}"/>` + row(bX)),
  part([3], row(bM)),
  part([5], row(bC)),
];
const hb = [panel("h"), head("h", "hub-box", "hub · admin", "linux")];
const hbIn = [
  part([2, 3, 4, 5], cmp(NH, "hub", 'SQLite + HTTP/SSE, in <tspan class="m13">bmesh serve</tspan>')),
  serveOf("h", [2, 4, 5]), cmdsOf("h", [2, 3, 4, 5]),
  part([1, 2, 3, 4, 5], row(hL)),
  part([1], `<path class="tr" d="M${hL.x + 14} ${hL.y + RH} V${RY[1]} H${hX.x}"/>` + row(hX)),
  part([], row(hV)),
  part([5], row(hC)),
];
// a word the hub shows for a moment: a job on its way, or one that waits
const waits = (w, words) => `<g class="an hide" ${A(windows([w], 0, 1, 0.15))}><circle cx="${NH.x + NH.w - 16}" cy="${NH.y + 16}" r="8" class="cm-f2"/><circle cx="${NH.x + NH.w - 16}" cy="${NH.y + 16}" r="4.5" fill="var(--cm)"/>${text(NH.x + NH.w - 30, NH.y + 21, words, "s13 cm", 'text-anchor="end"')}</g>`;
const parks = [];
if (ONE) parks.push(waits([OB.q2.land, OB.take2.t0], "xcode busy · 1 waits"));
else {
  const MAC = DEMO ? { park: ST.park, take: ST.take, run: ST.run } : Q;
  const starts = DEMO ? [ST.s1, ST.s2] : [C.s1, C.s2];
  starts.forEach((r, i) => parks.push(waits([atHub(r) - 0.1, r.land + 0.5], `job on box.${i ? "hub-box" : "build-box"}`)));
  parks.push(waits(MAC.park, "xcode · needs macOS"));
  if (!DEMO) parks.push(waits([atHub(L.ann) + 0.2, L.take.t0], "laptop catches up on wake"));
  // build-box's macOS answers the job's need, just before it takes it
  const macPill = `${rect(BX.b + BOX.w - 67, BOX.y + 14, 58, 22, 11, "tg")}${text(BX.b + BOX.w - 38, BOX.y + 29.5, "macOS", "s13 cm b", 'text-anchor="middle"')}`;
  parks.push(`<g class="an hide" ${A(windows([[MAC.park[0] + 0.4, MAC.take.land]], 0, 1, 0.2, 0.4))}>${macPill}</g>`);
  // the job meets its routine: the kind in routine.xcode lights
  const xcodeHl = rect(bM.x + 27 + 8 * 7.8 - 2, bM.cy - 9, 5 * 7.8 + 4, 18, 4, "hl");
  parks.push(`<g class="an hide" ${A(windows([[MAC.take.land, MAC.run[1]]], 0, 1, 0.2, 0.4))}>${xcodeHl}</g>`);
  if (ONLY === 3) parks.push(`<g class="rm">${macPill}${xcodeHl}</g>`);
}

const lpPill = BX.l + 31 + "laptop".length * 9.2 + 10;
const lp = [
  panel("l"), head("l", "laptop", ""),
  `<g class="an" ${A(windows(SLEEPS, 1, 0, 0.3))}>${pill(lpPill, BOX.y + 13, "secure")}${text(BX.l + BOX.w - 16, BOX.y + 29.5, "macOS", "s13 mu", 'text-anchor="end"')}</g>`,
];
const lpIn = [
  part([2, 4, 5], member("l")),
  serveOf("l", [4, 5]), cmdsOf("l", [2, 5]),
  part([2, 5], row(lO)),
  part([5], row(lK)),
  part([5], row(lC)),
  part([4, 5], row(lP)),
];
// asleep: the laptop fades, its dots grey and its badge says so
const lpG = [`<g class="an" ${A(windows(SLEEPS, 1, 0.45, 0.4))}>`, ...lp, ...lpWires, ...lpIn, `</g>`];
lpG.push(`<circle class="an hide" ${A(windows(SLEEPS, 0, 1, 0.3))} cx="${BX.l + 18}" cy="${BOX.y + 24}" r="5" fill="var(--mu)"/>`);
lpG.push(`<circle class="an hide" ${A(windows(SLEEPS, 0, 1, 0.3))} cx="${SV("l").x + 13}" cy="${BAR.y + 13}" r="4" fill="var(--mu)"/>`);
lpG.push(`<g class="an hide" ${A(windows(SLEEPS, 0, 1, 0.3))}>${pill(lpPill, BOX.y + 13, "asleep · secure", "pl sl")}</g>`);

// ---------- the console ----------
const cn = [`<g class="an" ${A(dimFor([4]))}>`];
cn.push(rect(CON.x, CON.y, CON.w, CON.h, 10, "pn"), `<path class="tr" d="M${CON.x} ${CON.y + 26} H${CON.x + CON.w}"/>`);
cn.push(text(CON.x + 14, CON.y + 18, "console", "s13 b"), text(CON.x + CON.w - 12, CON.y + 18, "127.0.0.1:3774", "m13 mu", 'text-anchor="end"'));
const CH = 26, CG = 6, cy0 = CON.y + 34;
const card = (p, y) => { const cx = CON.x + 8, cw = CON.w - 16; return `${rect(cx, y, cw, CH, 6, "card")}<circle cx="${cx + 13}" cy="${y + CH / 2}" r="3.5" fill="var(${p.col})"/>${text(cx + 25, y + 17.5, p.who, "m13 b")}${text(cx + cw - 10, y + 17.5, p.what, "s13", `text-anchor="end" style="fill:var(${p.col})"`)}`; };
const CARDS = ONE ? OB.cards : DEMO ? ST.cards : P, CARD_END = ONE ? OB.end - 0.2 : DEMO ? ST.end - 0.2 : s4[1];
CARDS.forEach((p, i) => {
  // a card lands on top; each later one pushes it down a slot
  const pts = [[0, { opacity: 0, transform: "translate(0px,0px)" }], [p.at - 0.05, { opacity: 0, transform: "translate(0px,0px)" }], [p.at + 0.35, { opacity: 1, transform: "translate(0px,0px)" }]];
  // the panel holds three: a card pushed to a fourth slot slides off and fades
  CARDS.slice(i + 1).forEach((q, k) => pts.push([q.at - 0.6, { opacity: k < 3 ? 1 : 0, transform: `translate(0px,${k * (CH + CG)}px)` }], [q.at - 0.15, { opacity: k + 1 < 3 ? 1 : 0, transform: `translate(0px,${(k + 1) * (CH + CG)}px)` }]));
  const lastY = (CARDS.length - 1 - i) * (CH + CG);
  pts.push([CARD_END - 0.2, { opacity: CARDS.length - 1 - i < 3 ? 1 : 0, transform: `translate(0px,${lastY}px)` }], [CARD_END + 0.3, { opacity: 0, transform: `translate(0px,${lastY}px)` }], [1e9, { opacity: 0, transform: "translate(0px,0px)" }]);
  cn.push(`<g class="an hide" ${A(anim(pts))}>${card(p, cy0)}</g>`);
});
// with motion off, the console shows where it ends: the newest three, newest on top
cn.push(`<g class="rm">${CARDS.slice(-3).reverse().map((p, k) => card(p, cy0 + k * (CH + CG))).join("")}</g>`, `</g>`);

// no text beyond the boxes' own labels: the README says what each picture shows
const HT = ONE ? Math.max(NTY + 26, CON.y + CON.h + 16) : CONSOLE ? CON.y + CON.h + 16 : BOX.y + BOX.h + 16;
const WIDTH = ONE ? CON.x + CON.w + 24 : W;

flush();

const style = `
svg{--fg:#e6edf3;--mu:#8b949e;--pf:#161b22;--ps:#30363d;--ed:#3d4652;--sc:#0d1117;--cp:#1c2129;--wk:#58a6ff;--tl:#39c5bb;--am:#d29922;--pu:#a371f7;--ok:#3fb950;--hd:#8fa7c4;--rd:#f85149;--cm:#c3cbd4}
svg.light{--fg:#1f2328;--mu:#59636e;--pf:#f6f8fa;--ps:#d0d7de;--ed:#c3ccd5;--sc:#ffffff;--cp:#ffffff;--wk:#0969da;--tl:#1a7f72;--am:#9a6700;--pu:#8250df;--ok:#1a7f37;--hd:#57728f;--rd:#cf222e;--cm:#6b7480}
text{fill:var(--fg)}
.s13,.s14,.s16,.s20{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","Noto Sans",Helvetica,Arial,sans-serif}
.s13{font-size:13px}.s14{font-size:14px}.s16{font-size:16px}.s20{font-size:20px}
.m13,.m14{font-family:ui-monospace,SFMono-Regular,"SF Mono",Menlo,Consolas,"Liberation Mono",monospace}
.m13{font-size:13px}.m14{font-size:14px}.m13,.m14{word-spacing:-0.3em}.ws{word-spacing:normal}
.b{font-weight:600}.mu{fill:var(--mu)}.tl{fill:var(--tl)}.am{fill:var(--am)}.pu{fill:var(--pu)}.ok{fill:var(--ok)}.wk{fill:var(--wk)}.hd{fill:var(--hd)}
.pn{fill:var(--pf);stroke:var(--ps);stroke-width:1.5}
.cmp{fill:var(--cp);stroke:var(--ed);stroke-width:1.5}
.nd{fill:none;stroke:var(--ps);stroke-width:1.5}.ck-row{stroke-dasharray:3 3}
.ln{stroke:var(--ed);stroke-width:1.5;fill:none}
.down{stroke-dasharray:4 6}
.tr{stroke:var(--ps);stroke-width:1.5;fill:none}
.ck{fill:none;stroke:var(--ok);stroke-width:2;stroke-linecap:round;stroke-linejoin:round}
.pb{fill:none;stroke:var(--ps);stroke-width:1.5}.pt{fill:var(--mu)}
.sl .pb{stroke:var(--hd)}.sl .pt{fill:var(--hd)}
.rg{fill:none;stroke-width:2}
.lit{fill:none;stroke-linecap:round;stroke-dasharray:100 100}.an.lit{animation-timing-function:cubic-bezier(.25,.8,.35,1)}
.haze{stroke-width:10;stroke-opacity:.22;filter:url(#mist)}.glow{stroke-width:5;stroke-opacity:.4}.core{stroke-width:2.5}
.tl-s{stroke:var(--tl)}.am-s{stroke:var(--am)}.pu-s{stroke:var(--pu)}.hd-s{stroke:var(--hd)}.wk-s{stroke:var(--wk)}
.cm-f2{fill:var(--cm);opacity:.3}.tg{fill:var(--pf);stroke:var(--cm);stroke-width:1.2}.hl{fill:var(--cm);fill-opacity:.25}.cm{fill:var(--cm)}.cm-s{stroke:var(--cm)}
.card{fill:var(--sc);stroke:var(--ps);stroke-width:1.5}
.an{animation-duration:${T}s;animation-iteration-count:infinite;animation-timing-function:ease-in-out}
.hide{opacity:0}
.spin{transform-box:fill-box;transform-origin:center;animation:sp .96s steps(8) infinite}
@keyframes sp{to{transform:rotate(360deg)}}
.arc{fill:none;stroke:var(--tl);stroke-width:1.8;stroke-linecap:round}.a2{animation:pg 1.8s ease-in-out infinite}
@keyframes pg{0%,100%{opacity:.45}50%{opacity:1}}
.rm{display:none}
@media (prefers-reduced-motion:reduce){*{animation:none!important}.rm{display:inline}.rm-hide{display:none!important}.rm-dim{opacity:.28!important}}
${css.join("\n")}
`;

const LABEL = {
  one: "All of it on one box: the laptop's bmesh serve runs the hub on loopback. You start two leads, the box's cap; app-012's xcode check runs on the same box; app-013 queues one too and waits on the hub while the routine is busy, then runs once it's free, and lands first; the freed slot starts app-014, which builds on app-012, so you hold it until app-012 lands, then release it; each land moves the checkout and shows on the console",
  demo: "Three boxes share one hub, inside hub-box's bmesh serve: SQLite behind HTTP and one SSE stream. One workflow, end to end: from the laptop you start api-007 on build-box and app-012 on hub-box, each a box command through the hub; app-012's check that needs macOS runs on build-box and its result comes back; api-007's question reaches you and the console; you hold app-012 until api-007 has landed, then release it; app-012 lands, and repo.landed levels build-box's and the laptop's checkouts",
  build: "Every box builds at once: the leads on build-box and hub-box start one after another and keep running, each in its own git worktree, with executors under them",
  coordinate: "From the laptop you start a lead on build-box, then one on hub-box, each a job on that box's queue in the hub, run by its bmesh serve; you hold app-012, which stops where it is, until api-007 has landed, then release it, and hub-box's bmesh serve wakes app-012",
  route: "app-012 on hub-box queues an xcode job that needs macOS; it waits on the hub until build-box, the Mac, takes it with its bmesh serve and runs routine.xcode, and the result comes back to app-012",
  push: "Every event goes into the hub and out over its one live stream: api-007 asking, app-012 blocked and an approval the laptop filed each reach the console that hub-box's bmesh serve serves",
  level: "app-012 lands on hub-box and moves its checkout; repo.landed goes through the hub to build-box, which levels at once; the laptop, asleep while app and plugins both receive commits, catches up when it wakes, levels its app checkout and holds its plugins checkout until you approve it in a shell with bmesh box approve, which reads the approval key in the Keychain",
};
const body = [
  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${WIDTH} ${HT}" width="${WIDTH}" height="${HT}" class="dark" role="img" aria-label="${esc(LABEL[VARIANT]).replace(/"/g, "&quot;")}">`,
  `<title>buildermesh across boxes${DEMO ? "" : ": " + VARIANT}</title>`,
  `<defs><filter id="mist" x="-20%" y="-20%" width="140%" height="140%"><feGaussianBlur stdDeviation="1.6"/></filter></defs>`,
  `<style>${style}</style>`,
  ...(ONE
    ? [panel("h"), head("h", "laptop", "single box", "macOS"),
      `<path class="ln" d="${pd(W_.svUp("h"))} ${lane(svLane("h"), [1, 2, 3, 4, 5], ROWX("h"))}"/>`,
      `<path class="ln" d="${pd(W_.clUp("h"))} ${lane(clLane("h"), [0, 1, 2, 3], ROWX("h") + ROWW)}"/>`,
      `<path class="ln" d="${pd(W_.con)}"/>${text(CON.x - 30, NTY + 15, "SSE", "s13 mu", 'text-anchor="end"')}`,
      cmp(NH, "hub", 'on loopback, in <tspan class="m13">bmesh serve</tspan>'), serveOf("h", []), cmdsOf("h", []),
      ...Object.values(O).map(row)]
    : [...bb, ...hb, ...wires, ...bbIn, ...hbIn, ...lpG]),
  ...litW, ...glows, ...parks, ...(CONSOLE ? cn : []), ...out,
  `</svg>\n`,
].join("\n");

const dir = process.argv[2];
const base = DEMO ? "mesh" : `mesh-${VARIANT}`;
writeFileSync(join(dir, `${base}-dark.svg`), body);
writeFileSync(join(dir, `${base}-light.svg`), body.replace('class="dark"', 'class="light"'));
console.log(`${base}: ${Buffer.byteLength(body)} bytes, loop ${T}s`);
