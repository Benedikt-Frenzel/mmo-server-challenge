// Trash Panda Tycoon - vanilla browser client for the MMO Server Challenge v1
// core contract plus the Trash Panda extension opcodes (0xA1-0xA7).
//
// Everything here is deliberately dependency-free: WebSocket binary framing,
// Canvas 2D art, Web Audio synth, and a small DOM HUD. The terrain generator is
// a port of internal/terrain/generate.go so the client knows where the static
// landmarks (Trash King Hideouts, Gold Dumpsters) are even though the map file
// only carries cell bitmasks.
(() => {
'use strict';

// ------------------------------------------------------------------ helpers
const TAU = Math.PI * 2;
const clamp = (v, a, b) => (v < a ? a : v > b ? b : v);
const lerp = (a, b, t) => a + (b - a) * t;
const fmt = (n) => Math.round(n).toLocaleString('en-US');
const dist = (ax, ay, bx, by) => Math.hypot(ax - bx, ay - by);
const $ = (sel) => document.querySelector(sel);
const FONT = 'ui-rounded, "SF Pro Rounded", "Nunito", "Segoe UI", system-ui, sans-serif';

function hash2(x, y, s = 0) {
  let h = (Math.imul(x | 0, 374761393) + Math.imul(y | 0, 668265263) + Math.imul(s | 0, 1442695041)) | 0;
  h = Math.imul(h ^ (h >>> 13), 1274126177);
  return (h ^ (h >>> 16)) >>> 0;
}

function rr(g, x, y, w, h, r) {
  r = Math.min(r, w / 2, h / 2);
  g.beginPath();
  g.moveTo(x + r, y);
  g.arcTo(x + w, y, x + w, y + h, r);
  g.arcTo(x + w, y + h, x, y + h, r);
  g.arcTo(x, y + h, x, y, r);
  g.arcTo(x, y, x + w, y, r);
  g.closePath();
}
function starPath(g, x, y, r, n = 5) {
  g.beginPath();
  for (let i = 0; i < n * 2; i++) {
    const a = -Math.PI / 2 + (i * Math.PI) / n;
    const rad = i % 2 ? r * 0.45 : r;
    if (i) g.lineTo(x + Math.cos(a) * rad, y + Math.sin(a) * rad);
    else g.moveTo(x + Math.cos(a) * rad, y + Math.sin(a) * rad);
  }
  g.closePath();
}
function fitText(g, text, maxW) {
  if (g.measureText(text).width <= maxW) return text;
  let s = text;
  while (s.length > 1 && g.measureText(s + '…').width > maxW) s = s.slice(0, -1);
  return s + '…';
}

// ------------------------------------------------------------------ codec
// Little-endian frames: u16 len (opcode + payload), u8 opcode, payload.
const enc = new TextEncoder();
const dec = new TextDecoder();

class Writer {
  constructor(op) { this.b = []; this.op = op; }
  u8(v) { this.b.push(v & 255); return this; }
  i8(v) { this.b.push(v & 255); return this; }
  u16(v) { this.b.push(v & 255, (v >> 8) & 255); return this; }
  u32(v) { this.b.push(v & 255, (v >> 8) & 255, (v >> 16) & 255, (v >>> 24) & 255); return this; }
  f32(v) {
    const dv = new DataView(new ArrayBuffer(4));
    dv.setFloat32(0, v, true);
    for (let i = 0; i < 4; i++) this.b.push(dv.getUint8(i));
    return this;
  }
  str(s, max = 255) {
    let bytes = enc.encode(String(s));
    if (bytes.length > max) {
      let n = max;
      while (n > 0 && (bytes[n] & 0xc0) === 0x80) n--;
      bytes = bytes.slice(0, n);
    }
    this.b.push(bytes.length, ...bytes);
    return this;
  }
  bytes() {
    const n = this.b.length + 1;
    return new Uint8Array([n & 255, n >> 8, this.op, ...this.b]);
  }
}

class Reader {
  constructor(dv, p) { this.dv = dv; this.p = p; }
  u8() { return this.dv.getUint8(this.p++); }
  i8() { return this.dv.getInt8(this.p++); }
  u16() { const v = this.dv.getUint16(this.p, true); this.p += 2; return v; }
  u32() { const v = this.dv.getUint32(this.p, true); this.p += 4; return v; }
  u64() { const lo = this.dv.getUint32(this.p, true); const hi = this.dv.getUint32(this.p + 4, true); this.p += 8; return hi * 4294967296 + lo; }
  f32() { const v = this.dv.getFloat32(this.p, true); this.p += 4; return v; }
  str() {
    const n = this.u8();
    const s = dec.decode(new Uint8Array(this.dv.buffer, this.dv.byteOffset + this.p, n));
    this.p += n;
    return s;
  }
}

// ------------------------------------------------------- terrain generation
// Port of internal/terrain/generate.go (and SplitMix64): same 4-layer city,
// same landmark picks. cmd/gen-terrain defaults to seed 1, which is the map
// checked in as terrain.txt.
const GRID = 400, CELL = 25, WORLD = GRID * CELL;
const M64 = (1n << 64n) - 1n;

class SplitMix64 {
  constructor(seed) { this.state = BigInt(seed); }
  next() {
    this.state = (this.state + 0x9e3779b97f4a7c15n) & M64;
    let z = this.state;
    z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & M64;
    z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & M64;
    return z ^ (z >> 31n);
  }
  below(n) { return Number(((this.next() >> 32n) * BigInt(n)) >> 32n); }
}

function generateCity(seed) {
  const rng = new SplitMix64(seed);
  const cells = new Uint8Array(GRID * GRID).fill(1);
  const at = (c, r) => r * GRID + c;

  for (let dy = 0; dy < 4; dy++) for (let dx = 0; dx < 4; dx++) {
    const ox = dx * 100 + 8 + rng.below(5), oy = dy * 100 + 8 + rng.below(5);
    for (let r = oy; r < oy + 30; r++) for (let c = ox; c < ox + 30; c++) {
      let v = 2;
      if (r === oy || r === oy + 29 || c === ox || c === ox + 29) v = 3;
      else if ((r - oy) % 10 === 5 || (c - ox) % 10 === 5) v = 3;
      cells[at(c, r)] = v;
    }
  }
  for (let dy = 0; dy < 4; dy++) for (let dx = 0; dx < 4; dx++)
    for (const baseY of [8, 20, 56, 68]) for (const baseX of [55, 65, 75, 85]) {
      const ox = dx * 100 + baseX, oy = dy * 100 + baseY;
      for (let r = oy; r < oy + 8; r++) for (let c = ox; c < ox + 8; c++) cells[at(c, r)] = 8;
      cells[at(ox, oy)] = 9;
    }
  for (const line of [50, 150, 250, 350]) for (let i = 0; i < GRID; i++) {
    cells[at(line, i)] |= 4;
    cells[at(i, line)] |= 4;
  }
  for (let dy = 0; dy < 4; dy++) for (let dx = 0; dx < 4; dx++) {
    const r = dy * 100 + 11;
    for (let c = dx * 100 + 51; c <= dx * 100 + 93; c++) cells[at(c, r)] |= 4;
  }

  return { cells, ...placeLandmarks(cells), free: 3, hot: 1 };
}

// PlaceLandmarks is a port of internal/terrain/generate.go: landmarks derive
// from the cells alone, so a terrain.txt loaded over HTTP gets the same
// Hideouts and Dumpsters as the server's generated map.
function placeLandmarks(cells) {
  const park = [], alley = [], sewer = [], roof = [];
  for (let i = 0; i < cells.length; i++) {
    const c = cells[i];
    if (c & 2) park.push(i);
    else if (c === 1) alley.push(i);
    else if (c & 4) sewer.push(i);
    else if (c === 8) roof.push(i);
  }
  const landmark = (i, layer) => ({ x: (i % GRID + 0.5) * CELL, y: ((i / GRID) | 0) * CELL + CELL / 2, layer });
  const dumpsters = [];
  const add = (cands, k, layer) => {
    const n = Math.min(k, cands.length);
    for (let i = 0; i < n; i++) dumpsters.push(landmark(cands[Math.floor(i * cands.length / n)], layer));
  };
  add(park, 10, 1);
  add(alley, 10, 0);
  add(sewer, 10, 2);
  add(roof, 10, 3);

  const used = new Set(dumpsters.map((d) => ((d.y / CELL) | 0) * GRID + ((d.x / CELL) | 0)));
  const hideouts = [];
  for (let i = 0; i < 10; i++) {
    const d = Math.floor(i * 16 / 10);
    const ox = (d % 4) * 100, oy = ((d / 4) | 0) * 100;
    let cell = -1;
    for (let k = 0; k < 100 * 100 && cell < 0; k++) {
      const c = ox + (45 + k) % 100;
      const r = oy + (45 + Math.floor(k / 100)) % 100;
      const idx = r * GRID + c;
      if ((cells[idx] & 1) && !used.has(idx)) { cell = idx; used.add(idx); }
    }
    if (cell >= 0) hideouts.push(landmark(cell, 0));
  }
  return { hideouts, dumpsters };
}

// --------------------------------------------------------------- world map
let map = null;          // { cells: Uint8Array, free, hot }
let landmarks = null;    // { hideouts, dumpsters }
let miniBase = null;     // 16x16 minimap ground colors

function maskAtCell(c, r) {
  if (!map || c < 0 || r < 0 || c >= GRID || r >= GRID) return 0;
  return map.cells[r * GRID + c];
}
function maskAt(x, y) {
  const c = clamp(Math.floor(x / CELL), 0, GRID - 1);
  const r = clamp(Math.floor(y / CELL), 0, GRID - 1);
  return map.cells[r * GRID + c];
}
function parseTerrain(text) {
  const lines = text.split('\n').map((l) => l.replace(/\r$/, '')).filter((l) => l.length > 0);
  let free = 0xf, hot = 0, i = 0;
  for (; i < lines.length; i++) {
    const m = /^(free|hotspot)\s+([0-9A-Fa-f])$/.exec(lines[i]);
    if (!m) break;
    if (m[1] === 'free') free = parseInt(m[2], 16); else hot = parseInt(m[2], 16);
  }
  if (!hot) hot = free;
  const rows = lines.slice(i);
  if (rows.length !== GRID) return null;
  const cells = new Uint8Array(GRID * GRID);
  for (let r = 0; r < GRID; r++) {
    if (rows[r].length !== GRID) return null;
    for (let c = 0; c < GRID; c++) {
      const v = parseInt(rows[r][c], 16);
      if (Number.isNaN(v)) return null;
      cells[r * GRID + c] = v;
    }
  }
  return { cells, free, hot };
}
function adoptMap(m) {
  map = m;
  landmarks = placeLandmarks(m.cells);
  chunkCache.clear();
  buildMiniBase();
}
async function loadTerrain() {
  for (const url of ['/terrain.txt', 'terrain.txt', '/data/terrain.txt', 'data/terrain.txt', '../terrain.txt']) {
    try {
      const res = await fetch(url, { cache: 'no-store' });
      if (!res.ok) continue;
      const m = parseTerrain(await res.text());
      if (m) { adoptMap(m); return; }
    } catch { /* fall through to the generated map */ }
  }
}

function buildMiniBase() {
  const S = 16, K = 25;
  miniBase = new Array(S * S);
  for (let my = 0; my < S; my++) for (let mx = 0; mx < S; mx++) {
    let park = 0, roof = 0, street = 0, sewer = 0;
    for (let y = my * K; y < (my + 1) * K; y += 5) for (let x = mx * K; x < (mx + 1) * K; x += 5) {
      const m = map.cells[y * GRID + x];
      if (m & 2) park++; else if (m & 8) roof++; else if (m & 1) street++; else if (m & 4) sewer++;
    }
    miniBase[my * S + mx] = park >= roof && park >= street && park > 0 ? '#2f6b3a'
      : roof >= street && roof > 0 ? '#4b5160' : street > 0 ? '#343a42' : sewer > 0 ? '#4a3a2c' : '#101318';
  }
}

// ------------------------------------------------------------------ audio
const audio = { ctx: null, master: null, noise: null, muted: localStorage.getItem('tp.muted') === '1' };
function initAudio() {
  if (audio.ctx) { if (audio.ctx.state === 'suspended') audio.ctx.resume(); return; }
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return;
  const ctx = new AC();
  audio.ctx = ctx;
  const master = ctx.createGain();
  master.gain.value = audio.muted ? 0 : 0.4;
  master.connect(ctx.destination);
  audio.master = master;
  const buf = ctx.createBuffer(1, ctx.sampleRate * 0.6, ctx.sampleRate);
  const d = buf.getChannelData(0);
  for (let i = 0; i < d.length; i++) d[i] = Math.random() * 2 - 1;
  audio.noise = buf;
}
function tone(freq, dur, { type = 'sine', vol = 0.2, slide = 0, at = 0 } = {}) {
  const ctx = audio.ctx;
  if (!ctx || audio.muted) return;
  const t0 = ctx.currentTime + at;
  const o = ctx.createOscillator(), g = ctx.createGain();
  o.type = type;
  o.frequency.setValueAtTime(freq, t0);
  if (slide) o.frequency.exponentialRampToValueAtTime(Math.max(20, freq + slide), t0 + dur);
  g.gain.setValueAtTime(0.0001, t0);
  g.gain.exponentialRampToValueAtTime(vol, t0 + 0.008);
  g.gain.exponentialRampToValueAtTime(0.0001, t0 + dur);
  o.connect(g).connect(audio.master);
  o.start(t0); o.stop(t0 + dur + 0.03);
}
function hiss(dur, { vol = 0.2, freq = 1200, q = 1, at = 0, slide = 0 } = {}) {
  const ctx = audio.ctx;
  if (!ctx || audio.muted || !audio.noise) return;
  const t0 = ctx.currentTime + at;
  const src = ctx.createBufferSource();
  src.buffer = audio.noise;
  const f = ctx.createBiquadFilter();
  f.type = 'bandpass';
  f.frequency.setValueAtTime(freq, t0);
  f.Q.value = q;
  if (slide) f.frequency.exponentialRampToValueAtTime(Math.max(40, freq + slide), t0 + dur);
  const g = ctx.createGain();
  g.gain.setValueAtTime(0.0001, t0);
  g.gain.exponentialRampToValueAtTime(vol, t0 + 0.012);
  g.gain.exponentialRampToValueAtTime(0.0001, t0 + dur);
  src.connect(f).connect(g).connect(audio.master);
  src.start(t0); src.stop(t0 + dur + 0.03);
}
const sfx = {
  chirp() { tone(900, 0.07, { type: 'triangle', vol: 0.1, slide: 500 }); tone(1400, 0.06, { type: 'triangle', vol: 0.08, slide: -300, at: 0.08 }); },
  screech() { tone(1800, 0.32, { type: 'sawtooth', vol: 0.07, slide: -1500 }); hiss(0.3, { vol: 0.1, freq: 2400, q: 0.8, slide: -1800 }); },
  rummage() { for (let i = 0; i < 3; i++) hiss(0.08, { vol: 0.09, freq: 700 + i * 420, q: 1.5, at: i * 0.07 }); },
  splat() { hiss(0.18, { vol: 0.2, freq: 900, slide: -700, q: 0.7 }); tone(160, 0.16, { type: 'sine', vol: 0.12, slide: -100 }); },
  clank() { tone(320, 0.12, { type: 'square', vol: 0.06 }); tone(480, 0.18, { type: 'triangle', vol: 0.08, at: 0.01 }); hiss(0.06, { vol: 0.08, freq: 3000 }); },
  win() { [523, 659, 784, 1047].forEach((f, i) => tone(f, 0.22, { type: 'triangle', vol: 0.11, at: i * 0.11 })); },
  bark() { tone(140, 0.12, { type: 'sawtooth', vol: 0.12, slide: -60 }); hiss(0.1, { vol: 0.09, freq: 500 }); tone(120, 0.14, { type: 'sawtooth', vol: 0.11, slide: -50, at: 0.16 }); },
  gong() { tone(110, 1.4, { type: 'sine', vol: 0.18 }); tone(220, 1.2, { type: 'sine', vol: 0.08, at: 0.01 }); tone(333, 1, { type: 'sine', vol: 0.05, at: 0.02 }); },
  error() { tone(220, 0.1, { type: 'square', vol: 0.06 }); tone(160, 0.16, { type: 'square', vol: 0.06, at: 0.1 }); },
  click() { tone(700, 0.05, { type: 'triangle', vol: 0.06 }); },
  pizza() { tone(660, 0.1, { type: 'triangle', vol: 0.1 }); tone(880, 0.12, { type: 'triangle', vol: 0.1, at: 0.1 }); },
};
// Remote events can arrive from hundreds of bots at once; one play per sound
// per 200 ms keeps the Pizza Truck crowd from turning into an air-raid siren.
const sfxGate = {};
function remoteSfx(name) {
  const now = performance.now();
  if (sfxGate[name] && now - sfxGate[name] < 200) return;
  sfxGate[name] = now;
  if (sfx[name]) sfx[name]();
}
function setMuted(m) {
  audio.muted = m;
  localStorage.setItem('tp.muted', m ? '1' : '0');
  if (audio.master) audio.master.gain.value = m ? 0 : 0.4;
  const b = $('#mute');
  b.textContent = m ? '∅' : '♪';
  b.classList.toggle('muted', m);
}

// ----------------------------------------------------------- DOM and view
const canvas = $('#game');
const ctx = canvas.getContext('2d');
const mini = $('#minimap');
const mctx = mini.getContext('2d');
let W = 0, H = 0, DPR = 1;
function resize() {
  DPR = Math.min(2, window.devicePixelRatio || 1);
  W = window.innerWidth;
  H = window.innerHeight;
  canvas.width = Math.round(W * DPR);
  canvas.height = Math.round(H * DPR);
  canvas.style.width = W + 'px';
  canvas.style.height = H + 'px';
}
window.addEventListener('resize', resize);

const cam = { x: WORLD / 2, y: WORLD / 2, zoom: 1 };
const sx = (x) => (x - cam.x) * cam.zoom + W / 2;
const sy = (y) => (y - cam.y) * cam.zoom + H / 2;
const screenToWorld = (px, py) => [cam.x + (px - W / 2) / cam.zoom, cam.y + (py - H / 2) / cam.zoom];
function inView(x, y, pad = 140) {
  const px = sx(x), py = sy(y);
  return px > -pad && px < W + pad && py > -pad && py < H + pad;
}

// ------------------------------------------------------------------ state
const me = {
  id: 0, name: '', x: WORLD / 2, y: WORLD / 2, rx: WORLD / 2, ry: WORLD / 2,
  layer: 0, hat: 0, emote: 0, emoteUntil: 0, face: 1, phase: 0.7, moving: false, tick: 0,
  balance: 0, chat: '', chatUntil: 0, lastUse: 0,
};
const ents = new Map();
const profile = { caps: 0, unlocked: 3, owned: 0, equipped: 0, got: false };
const hotspot = { x: WORLD / 2, y: WORLD / 2, r: 200, has: false, tick: 0 };
let density = new Uint8Array(256);
const keys = new Set();
let dir = [0, 0];
let moveSeq = 0, useSeq = 0, layerSeq = 0;
let mouseWorld = null;
let touchDir = null;
let lastBalance = 0;
let splatKind = 0;
let splatReady = 0;

// -------------------------------------------------------------------- net
const net = { ws: null, status: 'connecting', name: '', tries: 0, wanted: false, rx: new Uint8Array(0) };
const C = {
  HELLO: 0x01, MOVE: 0x02, USE: 0x03, LAYER: 0x04,
  DUMPSTER_START: 0xa1, DUMPSTER_FINISH: 0xa2, SHOP_BUY: 0xa3,
  SPLAT_THROW: 0xa4, EMOTE: 0xa5, CHAT: 0xa6,
};
const S = {
  WELCOME: 0x81, STATE: 0x82, LEAVE: 0x83, INFO: 0x84, RESULT: 0x85,
  HOTSPOT: 0x86, TICK_END: 0x87, REJECT: 0x88,
  PROFILE: 0xa1, DUMPSTER_RES: 0xa2, SPLAT_EVT: 0xa4, CHAT_EVT: 0xa6, HEATMAP: 0xa7,
};
function send(bytes) {
  const ws = net.ws;
  if (ws && ws.readyState === 1) ws.send(bytes);
}
function setStatus(kind) {
  net.status = kind;
  const el = $('#status');
  el.className = 'status ' + kind;
  $('#status-text').textContent = { online: 'Online', connecting: 'Connecting', offline: 'Reconnecting' }[kind] || kind;
}
function connect(name) {
  net.name = name;
  net.wanted = true;
  openSocket();
}
function openSocket() {
  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  const host = location.host || 'localhost:8080';
  net.rx = new Uint8Array(0);
  setStatus('connecting');
  let ws;
  try { ws = new WebSocket(`${proto}://${host}/ws`); } catch { scheduleReconnect(); return; }
  ws.binaryType = 'arraybuffer';
  net.ws = ws;
  ws.onopen = () => {
    if (net.ws !== ws) return;
    net.tries = 0;
    setStatus('online');
    send(new Writer(C.HELLO).str(net.name).bytes());
  };
  ws.onmessage = async (ev) => {
    let buf;
    if (ev.data instanceof ArrayBuffer) buf = new Uint8Array(ev.data);
    else if (ev.data && ev.data.arrayBuffer) buf = new Uint8Array(await ev.data.arrayBuffer());
    else return;
    feed(buf);
  };
  ws.onclose = () => {
    if (net.ws !== ws) return;
    net.ws = null;
    me.id = 0;
    ents.clear();
    setStatus('offline');
    scheduleReconnect();
  };
  ws.onerror = () => { /* onclose handles it */ };
}
function scheduleReconnect() {
  if (!net.wanted) return;
  net.tries++;
  const wait = Math.min(8000, 400 * 2 ** Math.min(net.tries, 5));
  setTimeout(() => { if (!net.ws && net.wanted) openSocket(); }, wait);
}
function feed(chunk) {
  const buf = new Uint8Array(net.rx.length + chunk.length);
  buf.set(net.rx);
  buf.set(chunk, net.rx.length);
  const dv = new DataView(buf.buffer, buf.byteOffset);
  let p = 0;
  while (buf.length - p >= 2) {
    const len = dv.getUint16(p, true);
    if (len === 0) { p += 2; continue; }
    if (buf.length - p - 2 < len) break;
    const op = buf[p + 2];
    try { handle(op, new Reader(dv, p + 3)); } catch (err) { console.warn('bad frame', op.toString(16), err); }
    p += 2 + len;
  }
  net.rx = buf.slice(p);
}

// ---------------------------------------------------------------- messages
const OUTCOMES = [
  { name: 'Half-Eaten Apple Core', tier: 'common', color: '#9aa4ad' },
  { name: 'Soggy French Fries', tier: 'uncommon', color: '#5fbf6a' },
  { name: 'Warm Garlic Knots', tier: 'rare', color: '#4b9dff' },
  { name: 'Whole Pepperoni Pizza', tier: 'epic', color: '#b05cff' },
  { name: 'Shiny Chrome Toaster', tier: 'legendary', color: '#ffc94a' },
  { name: 'Golden Truffle Pizza', tier: 'mythic', color: '#ff5f8a' },
];
const HATS = [
  null,
  { name: 'Pizza Box Crown', price: 50 },
  { name: 'Trash Lid Helmet', price: 100 },
  { name: 'Tin Foil Hat', price: 150 },
  { name: 'Chef Toque', price: 250 },
  { name: 'Banana Peel Wig', price: 400 },
  { name: 'Cool Shades', price: 600 },
  { name: 'Golden Trash Crown', price: 1500 },
];
const LAYER_NAMES = ['Street', 'Hedge', 'Sewer', 'Rooftop'];
const REASONS = {
  15: 'Too soon - the trash needs a second.',
  16: "Can't reach that layer from here.",
  17: 'That layer is locked. Find the Trash King.',
};

function handle(op, r) {
  switch (op) {
    case S.WELCOME: {
      me.id = r.u32();
      me.tick = r.u32();
      me.x = me.rx = r.f32();
      me.y = me.ry = r.f32();
      me.name = r.str();
      me.layer = 0;
      me.balance = 0;
      lastBalance = 0;
      profile.caps = 0; profile.unlocked = 3; profile.owned = 0; profile.equipped = 0; profile.got = false;
      $('#caps').textContent = '0';
      $('#balance').textContent = '0';
      cam.x = me.x; cam.y = me.y;
      sys(`You're in the city as <b>${esc(me.name)}</b>.`);
      toast(`Welcome, <b>${esc(me.name)}</b>!`);
      sfx.chirp();
      if (dir[0] || dir[1]) send(new Writer(C.MOVE).u32(++moveSeq).f32(dir[0]).f32(dir[1]).bytes());
      break;
    }
    case S.STATE: {
      r.u32();
      const n = r.u16();
      const now = performance.now();
      for (let i = 0; i < n; i++) {
        const id = r.u32(), x = r.f32(), y = r.f32(), flags = r.u8();
        if (id === me.id) continue; // TICK_END is authoritative for self
        applyState(id, x, y, flags, now);
      }
      break;
    }
    case S.LEAVE: {
      r.u32();
      const n = r.u16();
      for (let i = 0; i < n; i++) ents.delete(r.u32());
      break;
    }
    case S.INFO: {
      const id = r.u32(), name = r.str();
      if (id === me.id) break;
      let e = ents.get(id);
      if (!e) {
        e = newEnt(id, me.rx, me.ry, 0);
        e.noPos = true;
        ents.set(id, e);
      }
      e.name = name;
      break;
    }
    case S.RESULT: {
      r.u32();
      const outcome = r.u16();
      const balance = r.u64();
      const o = OUTCOMES[outcome] || OUTCOMES[0];
      const reward = Math.max(0, balance - lastBalance);
      lastBalance = balance;
      me.balance = balance;
      $('#balance').textContent = fmt(balance);
      lootToast(o, reward);
      addFloat(me.rx, me.ry - 12, `+${fmt(reward)}`, o.color);
      if (outcome >= 3) { sfx.gong(); burst(me.rx, me.ry - 20, o.color, 26); localEmote(5, 900); }
      else sfx.chirp();
      break;
    }
    case S.HOTSPOT: {
      const tick = r.u32(), x = r.f32(), y = r.f32(), rad = r.f32();
      const moved = hotspot.has && dist(x, y, hotspot.x, hotspot.y) > 120;
      hotspot.x = x; hotspot.y = y; hotspot.r = rad; hotspot.tick = tick; hotspot.has = true;
      if (moved) { toast('The <b>Pizza Truck</b> rolled in!'); sfx.pizza(); }
      break;
    }
    case S.TICK_END: {
      me.tick = r.u32();
      r.u32();
      const x = r.f32(), y = r.f32();
      const flags = r.u8(), layer = r.u8();
      me.x = x; me.y = y;
      if (dist(x, y, me.rx, me.ry) > 400) { me.rx = x; me.ry = y; }
      const old = me.layer;
      me.layer = layer;
      me.hat = (flags >> 2) & 7;
      if (performance.now() > me.emoteUntil) me.emote = flags >> 5;
      if (old !== layer) onLayerChanged(old, layer);
      break;
    }
    case S.REJECT: {
      const op = r.u8(), reason = r.u8();
      toast(REASONS[reason] || (reason === 1 ? 'Not right now.' : 'Rejected.'), 'bad');
      sfx.error();
      if (op === C.LAYER) flashLayerbar();
      break;
    }
    case S.PROFILE: {
      profile.caps = r.u64();
      profile.unlocked = r.u8();
      profile.owned = r.u8();
      profile.equipped = r.u8();
      profile.got = true;
      $('#caps').textContent = fmt(profile.caps);
      if (!$('#modal').classList.contains('hidden') && shopOpen) renderShop();
      break;
    }
    case S.DUMPSTER_RES: {
      const kind = r.u8(), id = r.u8(), val = r.u32(), hat = r.u8();
      onDumpsterRes(kind, id, val, hat);
      break;
    }
    case S.SPLAT_EVT: {
      const from = r.u32(), x = r.f32(), y = r.f32(), dx = r.i8(), dy = r.i8(), kind = r.u8();
      const len = Math.hypot(dx, dy) || 1;
      if (from !== me.id) spawnSplat(x, y, (dx / len) * 170, (dy / len) * 170, kind);
      if (dist(x, y, me.rx, me.ry) < 900) remoteSfx('splat');
      break;
    }
    case S.CHAT_EVT: {
      const from = r.u32(), text = r.str();
      const who = from === me.id ? me : ents.get(from);
      const name = from === me.id ? me.name : (who && who.name) || 'raccoon';
      if (who) { who.chat = text; who.chatUntil = performance.now() + 6000; }
      feedLine(name, text, from === me.id);
      remoteSfx('chirp');
      break;
    }
    case S.HEATMAP: {
      r.u32();
      for (let i = 0; i < 256; i++) density[i] = r.u8();
      break;
    }
  }
}
function esc(s) { return String(s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }
function onLayerChanged(from, to) {
  toast(`Layer: <b>${LAYER_NAMES[to] || to}</b>`, 'good');
  sfx.click();
  renderLayers();
}
function newEnt(id, x, y, flags) {
  return {
    id, x, y, rx: x, ry: y, name: '', layer: flags & 3, hat: (flags >> 2) & 7,
    emote: flags >> 5, face: 1, moving: false, phase: (hash2(id, 7) % 628) / 100,
    chat: '', chatUntil: 0, seen: performance.now(), noPos: false,
  };
}
function applyState(id, x, y, flags, now) {
  let e = ents.get(id);
  if (!e) { e = newEnt(id, x, y, flags); ents.set(id, e); }
  if (e.noPos || dist(x, y, e.x, e.y) > 500) { e.rx = x; e.ry = y; e.noPos = false; }
  e.x = x; e.y = y; e.seen = now;
  const prevEmote = e.emote;
  e.layer = flags & 3;
  e.hat = (flags >> 2) & 7;
  e.emote = flags >> 5;
  if (e.emote !== prevEmote) onEmote(e, e.emote);
}
function onEmote(e, emote) {
  const near = dist(e.x, e.y, me.rx, me.ry) < 900;
  if (!near) return;
  if (emote === 3) remoteSfx('screech');
  else if (emote === 5) { remoteSfx('win'); burst(e.x, e.y - 20, '#ffc94a', 12); }
  else if (emote === 2) remoteSfx('clank');
}

// ------------------------------------------------------------------ input
function updateDir() {
  let dx = 0, dy = 0;
  if (touchDir) { dx += touchDir[0]; dy += touchDir[1]; }
  if (keys.has('w') || keys.has('arrowup')) dy -= 1;
  if (keys.has('s') || keys.has('arrowdown')) dy += 1;
  if (keys.has('a') || keys.has('arrowleft')) dx -= 1;
  if (keys.has('d') || keys.has('arrowright')) dx += 1;
  if (dx && dy) { const l = Math.hypot(dx, dy); dx /= l; dy /= l; }
  if (dx === dir[0] && dy === dir[1]) return;
  dir = [dx, dy];
  if (dx) me.face = dx < 0 ? -1 : 1;
  if (me.id) send(new Writer(C.MOVE).u32(++moveSeq).f32(dx).f32(dy).bytes());
}
window.addEventListener('keydown', (e) => {
  const tgt = e.target;
  const typing = tgt && (tgt.tagName === 'INPUT' || tgt.tagName === 'TEXTAREA');
  if (typing) {
    if (e.key === 'Escape') tgt.blur();
    return;
  }
  const k = e.key.toLowerCase();
  if (['w', 'a', 's', 'd', 'arrowup', 'arrowdown', 'arrowleft', 'arrowright', ' '].includes(k)) {
    if (e.code === 'Space' || k === ' ') e.preventDefault();
    else if (k.startsWith('arrow')) e.preventDefault();
  }
  if (e.key === 'Enter') {
    e.preventDefault();
    if (!$('#help').classList.contains('hidden')) { hideHelp(); return; }
    if (!$('#modal').classList.contains('hidden')) { hideModal(); return; }
    $('#chat-input').focus();
    return;
  }
  if (dump.open) {
    if (e.code === 'Space') { e.preventDefault(); if (!e.repeat) dumpPress(); }
    else if (e.key === 'Escape') closeDumpster();
    return;
  }
  if (e.key === 'Escape') {
    if (!$('#help').classList.contains('hidden')) return hideHelp();
    if (!$('#modal').classList.contains('hidden')) return hideModal();
    return;
  }
  if (!$('#modal').classList.contains('hidden') || !$('#help').classList.contains('hidden')) return;
  if (k === 'h') return toggleHelp();
  if (k === 'm') return setMuted(!audio.muted);
  if (e.key === ' ') { e.preventDefault(); if (!e.repeat) scavenge(); return; }
  if (k === 'e' && !e.repeat) return interact();
  if (k === 'q' && !e.repeat) return throwSplat();
  if (k === 'r' && !e.repeat) return screech();
  if (k >= '1' && k <= '4' && !e.repeat) return switchLayer(+k - 1);
  if (['w', 'a', 's', 'd'].includes(k) || k.startsWith('arrow')) {
    keys.add(k);
    updateDir();
  }
});
window.addEventListener('keyup', (e) => {
  const k = e.key.toLowerCase();
  keys.delete(k);
  if (['w', 'a', 's', 'd', 'arrowup', 'arrowdown', 'arrowleft', 'arrowright'].includes(k)) updateDir();
});
window.addEventListener('blur', () => { keys.clear(); updateDir(); });

canvas.addEventListener('pointermove', (e) => {
  const rect = canvas.getBoundingClientRect();
  mouseWorld = screenToWorld(e.clientX - rect.left, e.clientY - rect.top);
});
canvas.addEventListener('pointerleave', () => { mouseWorld = null; });
canvas.addEventListener('wheel', (e) => {
  e.preventDefault();
  cam.zoom = clamp(cam.zoom * (e.deltaY > 0 ? 0.9 : 1.1), 0.35, 1.8);
}, { passive: false });
document.addEventListener('contextmenu', (e) => { if (e.target === canvas) e.preventDefault(); });

// touch thumbstick: quantized to 8 directions so a wobbly thumb is calm
{
  const st = $('#stick'), knob = st.querySelector('span');
  let pid = null;
  const at = (e) => {
    const rect = st.getBoundingClientRect();
    let x = e.clientX - (rect.left + rect.width / 2);
    let y = e.clientY - (rect.top + rect.height / 2);
    const d = Math.hypot(x, y), max = rect.width / 2 - 12;
    if (d > max) { x *= max / d; y *= max / d; }
    knob.style.transform = `translate(${x}px, ${y}px)`;
    if (d < 12) touchDir = [0, 0];
    else {
      const a = Math.round(Math.atan2(y, x) / (Math.PI / 4)) * (Math.PI / 4);
      touchDir = [Math.round(Math.cos(a) * 100) / 100, Math.round(Math.sin(a) * 100) / 100];
    }
    updateDir();
  };
  st.addEventListener('pointerdown', (e) => { e.preventDefault(); pid = e.pointerId; st.setPointerCapture(pid); at(e); });
  st.addEventListener('pointermove', (e) => { if (e.pointerId === pid) at(e); });
  const end = (e) => {
    if (e.pointerId !== pid) return;
    pid = null; touchDir = null; knob.style.transform = ''; updateDir();
  };
  st.addEventListener('pointerup', end);
  st.addEventListener('pointercancel', end);
}
for (const b of document.querySelectorAll('#touch-buttons button')) {
  b.addEventListener('click', () => {
    initAudio();
    const act = b.dataset.act;
    if (act === 'scavenge') scavenge();
    else if (act === 'interact') interact();
    else if (act === 'splat') throwSplat();
    else if (act === 'screech') screech();
  });
}
for (const b of document.querySelectorAll('#layerbar button')) {
  b.addEventListener('click', () => switchLayer(+b.dataset.layer));
}

// --------------------------------------------------------- game actions
function scavenge() {
  if (!me.id) return;
  if (performance.now() - me.lastUse < 950) { toast('Too soon - give the trash a second.', 'bad'); return; }
  me.lastUse = performance.now();
  send(new Writer(C.USE).u32(++useSeq).bytes());
  localEmote(1, 700);
  sfx.rummage();
}
function interact() {
  if (!me.id) return;
  const n = findNear();
  if (!n) { toast('Nothing to poke here.'); return; }
  if (n.kind === 'dumpster') startDumpster(n.id);
  else if (n.kind === 'hideout') openShop();
  else switchLayer(n.id);
}
function findNear() {
  if (!landmarks) return null;
  let best = null;
  for (let i = 0; i < landmarks.dumpsters.length; i++) {
    const d = landmarks.dumpsters[i];
    if (d.layer !== me.layer) continue;
    const dd = dist(d.x, d.y, me.rx, me.ry);
    if (dd < 80 && (!best || dd < best.dist)) best = { kind: 'dumpster', id: i, dist: dd };
  }
  for (let i = 0; i < landmarks.hideouts.length; i++) {
    const h = landmarks.hideouts[i];
    if (me.layer > 1) continue;
    const dd = dist(h.x, h.y, me.rx, me.ry);
    if (dd < 100 && (!best || dd < best.dist)) best = { kind: 'hideout', id: i, dist: dd };
  }
  if (!best) {
    const m = maskAt(me.rx, me.ry);
    if (m & (1 << me.layer)) {
      for (const l of [0, 1, 2, 3]) {
        if (l !== me.layer && (m & (1 << l))) { best = { kind: 'layer', id: l, dist: 0 }; break; }
      }
    }
  }
  return best;
}
function switchLayer(layer) {
  if (!me.id) return;
  if (layer === me.layer) return;
  const m = maskAt(me.rx, me.ry);
  if (!(m & (1 << layer))) {
    const where = layer === 2 ? 'a manhole' : layer === 3 ? 'a launch ramp' : layer === 1 ? 'a park path' : 'the street';
    toast(`No ${LAYER_NAMES[layer]} ground here. Look for ${where}.`, 'bad');
    return;
  }
  if (layer > 1 && !(profile.unlocked & (1 << layer))) {
    toast(`${LAYER_NAMES[layer]} is locked - the Trash King sells the ${layer === 2 ? 'Sewer Pass' : 'Trash Glider'}.`, 'bad');
    return;
  }
  send(new Writer(C.LAYER).u32(++layerSeq).u8(layer).bytes());
}
function throwSplat() {
  if (!me.id || performance.now() < splatReady) return;
  splatReady = performance.now() + 1500;
  const aim = mouseWorld || [me.rx + me.face * 200, me.ry];
  let dx = aim[0] - me.rx, dy = aim[1] - me.ry;
  const l = Math.hypot(dx, dy) || 1;
  dx = Math.round((dx / l) * 100);
  dy = Math.round((dy / l) * 100);
  if (!dx && !dy) dx = me.face * 100;
  const kind = splatKind;
  splatKind = (splatKind + 1) % 3;
  send(new Writer(C.SPLAT_THROW).i8(dx).i8(dy).u8(kind).bytes());
  const len = Math.hypot(dx, dy) || 1;
  spawnSplat(me.rx, me.ry, (dx / len) * 170, (dy / len) * 170, kind);
  localEmote(4, 500);
  sfx.splat();
}
function screech() {
  if (!me.id) return;
  send(new Writer(C.EMOTE).u8(3).bytes());
  localEmote(3, 900);
  sfx.screech();
}
function localEmote(v, ms) {
  me.emote = v;
  me.emoteUntil = performance.now() + ms;
}
function sendChat(text) {
  text = String(text).replace(/[\x00-\x1f\x7f-\x9f]/g, '').trim();
  if (!text || !me.id) return;
  send(new Writer(C.CHAT).str(text, 120).bytes());
}

// ------------------------------------------------------------- dumpster UI
// The server derives three stage targets from the attempt seed with
// SplitMix64: targets[i] = i*90 + 15 + rng.below(60), each with a ±8 tick
// window (internal/game/game.go pryWheel). One 90-tick wheel turn per stage.
const PRY_STAGE = 90, PRY_WINDOW = 8;
const dump = {
  open: false, id: 0, seed: 0, practice: false, waiting: false, done: false, pending: false,
  start: 0, stage: 0, presses: [], targets: [0, 0, 0], lastPress: -1, pendingAt: 0,
  flashUntil: 0, flashGood: true, result: '', closeTimer: 0,
};
function pryTargets(seed) {
  const rng = new SplitMix64(seed >>> 0);
  return [0, 1, 2].map((i) => i * PRY_STAGE + 15 + rng.below(60));
}
function startDumpster(id) {
  if (dump.open) return;
  keys.clear();
  updateDir();
  Object.assign(dump, {
    open: true, id, seed: 0, practice: false, waiting: true, done: false, pending: false,
    start: performance.now(), stage: 0, presses: [], lastPress: -1, result: '', flashUntil: 0,
  });
  send(new Writer(C.DUMPSTER_START).u8(id).bytes());
  $('#dump-sub').textContent = 'Rattling the lid…';
  $('#dumpster').classList.remove('hidden');
  $('#dump-practice').classList.remove('hidden');
  drawStages();
  sfx.clank();
}
function armWheel(seed, practice) {
  clearTimeout(dump.closeTimer);
  Object.assign(dump, {
    seed: seed >>> 0, waiting: false, practice, done: false,
    start: performance.now(), stage: 0, presses: [], lastPress: -1,
    targets: pryTargets(seed), result: '', flashUntil: 0,
  });
  $('#dump-practice').classList.add('hidden');
  $('#dump-sub').textContent = practice ? 'Practice pry - no caps at stake' : 'Lid-prying wheel armed';
  drawStages();
}

const dumpTick = () => Math.floor(((performance.now() - dump.start) / 1000) * 60);
function dumpPress() {
  if (!dump.open || dump.waiting || dump.done || dump.pending) return;
  const tick = dumpTick();
  if (tick === dump.lastPress) return; // one press per 60 Hz tick
  dump.lastPress = tick;
  if (tick > dump.targets[dump.stage] + PRY_WINDOW || tick > 300) return dumpFail();
  dump.presses.push(tick);
  if (Math.abs(tick - dump.targets[dump.stage]) <= PRY_WINDOW) {
    dump.stage++;
    dump.flashUntil = performance.now() + 260;
    dump.flashGood = true;
    sfx.clank();
    if (dump.stage >= 3) return dumpSend();
  } else {
    dump.flashUntil = performance.now() + 700;
    dump.flashGood = false;
    return dumpFail();
  }
  drawStages();
}
function sendFinish() {
  const w = new Writer(C.DUMPSTER_FINISH).u8(dump.id).u16(dump.presses.length);
  for (const p of dump.presses) w.u16(p);
  send(w.bytes());
}
function dumpFail() {
  if (dump.done) return;
  dump.done = true;
  dump.result = 'fail';
  dump.flashGood = false;
  drawStages();
  $('#dump-sub').textContent = 'The watchdog woke up…';
  sfx.bark();
  if (!dump.practice) sendFinish();
  dump.closeTimer = setTimeout(closeDumpster, 1700);
}
function dumpSend() {
  // Three hits. Practice never talks to the server; a real attempt waits for
  // DUMPSTER_RES(kind=1) before anything is celebrated.
  drawStages();
  if (dump.practice) {
    dump.done = true;
    dump.result = 'win';
    $('#dump-sub').textContent = 'Lid popped! (practice)';
    sfx.win();
    burst(me.rx, me.ry - 10, '#ffc94a', 30);
    dump.closeTimer = setTimeout(closeDumpster, 1500);
    return;
  }
  dump.pending = true;
  dump.pendingAt = performance.now();
  sendFinish();
  $('#dump-sub').textContent = 'Prying the lid…';
}
function closeDumpster() {
  clearTimeout(dump.closeTimer);
  dump.open = false;
  dump.pending = false;
  $('#dumpster').classList.add('hidden');
}
function onDumpsterRes(kind, id, val, hat) {
  if (kind === 0) {
    if (dump.open && id === dump.id && (dump.waiting || dump.practice)) armWheel(val, false);
    return;
  }
  if (kind === 1) {
    if (dump.open && id === dump.id && dump.pending) {
      dump.pending = false;
      dump.done = true;
      dump.result = 'win';
      $('#dump-sub').textContent = 'Lid popped!';
      burst(me.rx, me.ry - 10, '#ffc94a', 30);
      dump.closeTimer = setTimeout(closeDumpster, 1500);
    }
    toast(`Gold Dumpster: <b>+${fmt(val)} Caps</b>${hat ? ` and a <b>${HATS[hat] ? HATS[hat].name : 'hat'}</b>!` : ''}`, 'legendary');
    if (hat === 7) sfx.gong(); else sfx.win();
  } else if (kind === 2) {
    if (dump.open && id === dump.id && dump.pending) {
      dump.pending = false;
      dump.done = true;
      dump.result = 'fail';
      $('#dump-sub').textContent = 'The watchdog caught you';
      dump.closeTimer = setTimeout(closeDumpster, 1200);
    }
    toast('The watchdog caught you - no caps.', 'bad');
    sfx.bark();
  }
}
function drawStages() {
  const pips = document.querySelectorAll('#dump-stages i');
  pips.forEach((p, i) => {
    p.className = i < dump.stage ? 'on' : (dump.done && !dump.flashGood && i === dump.stage ? 'bad' : '');
  });
}
function drawDumpsterWheel(now) {
  const c = $('#dump-wheel');
  const g = c.getContext('2d');
  const S = c.width, cx = S / 2, cy = S / 2;
  g.clearRect(0, 0, S, S);
  g.fillStyle = '#10241b';
  g.beginPath(); g.arc(cx, cy, 174, 0, TAU); g.fill();
  g.strokeStyle = '#0a1711'; g.lineWidth = 12; g.stroke();
  g.strokeStyle = 'rgba(255,247,230,.14)'; g.lineWidth = 10;
  g.beginPath(); g.arc(cx, cy, 150, 0, TAU); g.stroke();

  if (dump.waiting) {
    const a = now / 400;
    g.strokeStyle = '#ffc94a'; g.lineWidth = 8; g.lineCap = 'round';
    g.beginPath(); g.arc(cx, cy, 150, a, a + 1.6); g.stroke();
    g.fillStyle = '#fff7e6'; g.font = `800 16px ${FONT}`; g.textAlign = 'center';
    g.fillText('Rattling the lid…', cx, cy + 6);
    return;
  }
  const tick = Math.max(0, ((now - dump.start) / 1000) * 60);
  const stage = Math.min(dump.stage, 2);
  const target = dump.targets[stage];
  const arcC = ((target % PRY_STAGE) / PRY_STAGE) * TAU;
  const arcHalf = (PRY_WINDOW / PRY_STAGE) * TAU;
  // the next stage's window shares this arc position but sits one lap away
  const onLap = Math.floor(tick / PRY_STAGE) === stage;
  g.strokeStyle = onLap ? '#a7e85f' : 'rgba(167,232,95,.22)';
  g.shadowColor = '#a7e85f';
  g.shadowBlur = onLap ? 16 : 0;
  g.lineWidth = 16; g.lineCap = 'butt';
  g.beginPath(); g.arc(cx, cy, 150, arcC - arcHalf, arcC + arcHalf); g.stroke();
  g.shadowBlur = 0;

  const a = ((tick % PRY_STAGE) / PRY_STAGE) * TAU;
  g.strokeStyle = '#ff5f8a'; g.lineWidth = 5; g.lineCap = 'round';
  g.beginPath(); g.moveTo(cx + Math.cos(a) * 26, cy + Math.sin(a) * 26); g.lineTo(cx + Math.cos(a) * 140, cy + Math.sin(a) * 140); g.stroke();
  g.fillStyle = '#fff7e6'; g.beginPath(); g.arc(cx, cy, 15, 0, TAU); g.fill();
  g.fillStyle = '#1c261f'; g.beginPath(); g.arc(cx, cy, 7, 0, TAU); g.fill();

  // watchdog peeking over the hub
  const angry = dump.flashUntil > now && !dump.flashGood;
  g.save(); g.translate(cx, cy + 58); g.scale(1.4, 1.4);
  g.fillStyle = '#8a6a4a'; g.beginPath(); g.arc(0, 4, 8, 0, TAU); g.fill();
  g.beginPath(); g.moveTo(-7, 2); g.lineTo(-10, -8); g.lineTo(-3, -3); g.closePath(); g.fill();
  g.beginPath(); g.moveTo(7, 2); g.lineTo(10, -8); g.lineTo(3, -3); g.closePath(); g.fill();
  g.fillStyle = '#2a2018'; g.beginPath(); g.arc(-3, 3, 1.3, 0, TAU); g.arc(3, 3, 1.3, 0, TAU); g.fill();
  g.fillStyle = '#e2604d'; g.beginPath(); g.ellipse(0, 8, 2.4, angry ? 2.4 : 1.2, 0, 0, TAU); g.fill();
  if (angry) { g.strokeStyle = '#e2604d'; g.lineWidth = 1.4; g.beginPath(); g.moveTo(-6, -2); g.lineTo(-1, 0); g.moveTo(6, -2); g.lineTo(1, 0); g.stroke(); }
  g.restore();

  g.fillStyle = '#fff7e6'; g.font = `900 14px ${FONT}`; g.textAlign = 'center';
  g.fillText(`STAGE ${Math.min(dump.stage + 1, 3)} / 3`, cx, cy + 110);
  g.fillStyle = 'rgba(255,247,230,.55)'; g.font = `700 11px ${FONT}`;
  g.fillText(`${Math.max(0, 300 - Math.floor(tick))} ticks left`, cx, cy + 128);

  if (dump.flashUntil > now) {
    g.fillStyle = dump.flashGood ? 'rgba(167,232,95,.2)' : 'rgba(226,96,77,.28)';
    g.beginPath(); g.arc(cx, cy, 174, 0, TAU); g.fill();
    g.fillStyle = dump.flashGood ? '#a7e85f' : '#ff8f7a';
    g.font = `900 30px ${FONT}`;
    g.fillText(dump.flashGood ? 'CLANK!' : 'WOOF!', cx, cy - 70);
  }
  if (dump.result === 'win') { g.fillStyle = '#a7e85f'; g.font = `900 30px ${FONT}`; g.fillText('POPPED!', cx, cy - 70); }
  if (dump.result === 'fail') { g.fillStyle = '#ff8f7a'; g.font = `900 30px ${FONT}`; g.fillText('BUSTED', cx, cy - 70); }
}
$('#dump-wheel').addEventListener('pointerdown', (e) => { e.preventDefault(); initAudio(); dumpPress(); });
$('#dump-practice').addEventListener('click', () => {
  if (dump.open && dump.waiting) armWheel(hash2(dump.id, Date.now() & 0xffff, 7), true);
});
$('#dump-abort').addEventListener('click', closeDumpster);

// ---------------------------------------------------------------- shop UI
let shopOpen = false;
function openShop() {
  shopOpen = true;
  keys.clear();
  updateDir();
  renderShop();
  $('#modal').classList.remove('hidden');
  sfx.click();
}
function hideModal() {
  shopOpen = false;
  $('#modal').classList.add('hidden');
}
function passRow(id, name, price, cls, desc) {
  const owned = (profile.unlocked >> id) & 1;
  return `<div class="shop-row">
    <div class="shop-ico ${cls}">${id === 2 ? '⇵' : '✈'}</div>
    <div class="shop-txt"><b>${name}</b><span>${desc}</span></div>
    <button class="btn small" data-buy="0:${id}" ${owned ? 'disabled' : ''}>${owned ? 'Unlocked' : `${fmt(price)} caps`}</button>
  </div>`;
}
function hatCard(i) {
  const owned = (profile.owned >> i) & 1;
  const eq = profile.equipped === i;
  return `<button class="hat ${owned ? 'owned' : ''} ${eq ? 'eq' : ''}" data-buy="${owned ? `2:${eq ? 0 : i}` : `1:${i}`}">
    <canvas class="hat-preview" data-hat="${i}" width="144" height="144"></canvas>
    <b>${HATS[i].name}</b>
    <em>${eq ? 'Unequip' : owned ? 'Equip' : `${fmt(HATS[i].price)} caps`}</em>
  </button>`;
}
function renderShop() {
  const p = profile;
  $('#modal-card').innerHTML = `
    <div class="modal-head">
      <div><h2>Trash King's Hideout</h2><div class="sub">${p.got ? 'The ledger is open' : 'Waiting for the ledger…'}</div></div>
      <button class="x" data-close aria-label="Close">×</button>
    </div>
    <div class="wallet-line"><svg class="ico" aria-hidden="true"><use href="#cap"/></svg><b>${fmt(p.caps)}</b> Caps</div>
    <div class="shop-h">Layer passes</div>
    ${passRow(2, 'Sewer Pass', 150, 'sewer', 'Slip into manholes and the tunnel network.')}
    ${passRow(3, 'Trash Glider', 600, 'roof', 'Launch off ramps onto the rooftops.')}
    <div class="shop-h">Hats</div>
    <div class="hat-grid">${[1, 2, 3, 4, 5, 6, 7].map(hatCard).join('')}</div>
    <p class="shop-note">${p.got ? 'Buying a hat wears it right away. Tap an equipped hat to take it off.' : 'The Trash King will sell once a server with the shop rules is connected.'}</p>`;
  const t = performance.now() / 1000;
  for (const cv of $('#modal-card').querySelectorAll('canvas.hat-preview')) {
    const i = +cv.dataset.hat;
    drawPanda(cv.getContext('2d'), 72, 128, 2.0, 1, { hat: i, layer: 0, phase: i * 1.7, emote: 0 }, t, 1);
  }
}
$('#modal-card').addEventListener('click', (e) => {
  if (e.target.closest('[data-close]')) return hideModal();
  const b = e.target.closest('[data-buy]');
  if (!b || b.disabled) return;
  const [type, id] = b.dataset.buy.split(':').map(Number);
  send(new Writer(C.SHOP_BUY).u8(type).u8(id).bytes());
  sfx.click();
});
$('#modal').addEventListener('pointerdown', (e) => { if (e.target === $('#modal')) hideModal(); });

// ------------------------------------------------------------------- help
function toggleHelp() { $('#help').classList.toggle('hidden'); }
function hideHelp() { $('#help').classList.add('hidden'); }
$('#help-btn').addEventListener('click', toggleHelp);
$('#help-close').addEventListener('click', hideHelp);
$('#help').addEventListener('pointerdown', (e) => { if (e.target === $('#help')) hideHelp(); });
$('#mute').addEventListener('click', () => { initAudio(); setMuted(!audio.muted); });

// ------------------------------------------------------------- join / chat
$('#join-form').addEventListener('submit', (e) => {
  e.preventDefault();
  initAudio();
  const name = ($('#join-name').value.trim() || 'raccoon').slice(0, 16);
  localStorage.setItem('tp.name', name);
  $('#join').classList.add('hidden');
  connect(name);
});
$('#join-name').value = localStorage.getItem('tp.name') || '';
if (!location.host) $('#join-note').textContent = 'Open this through tide-bridge (a WebSocket host) to play online.';
$('#chat-form').addEventListener('submit', (e) => {
  e.preventDefault();
  const input = $('#chat-input');
  sendChat(input.value);
  input.value = '';
  input.blur();
});

// ------------------------------------------------------------- world view
function clampCam() {
  const hw = W / 2 / cam.zoom, hh = H / 2 / cam.zoom;
  cam.x = hw * 2 >= WORLD ? WORLD / 2 : clamp(cam.x, hw, WORLD - hw);
  cam.y = hh * 2 >= WORLD ? WORLD / 2 : clamp(cam.y, hh, WORLD - hh);
}

// Terrain is cached per 25x25-cell chunk, per layer view. At 10 px per cell a
// chunk is 250x250 px, so a screenful is cheap to draw and cheap to keep.
const CHUNK = 25, CPX = 10, CHUNK_PX = CHUNK * CPX;
const chunkCache = new Map();
function getChunk(cx, cy, view) {
  const key = view + ':' + cx + ':' + cy;
  let cv = chunkCache.get(key);
  if (cv) { chunkCache.delete(key); chunkCache.set(key, cv); return cv; }
  cv = renderChunk(cx, cy, view);
  chunkCache.set(key, cv);
  if (chunkCache.size > 220) chunkCache.delete(chunkCache.keys().next().value);
  return cv;
}
function drawTerrain(view) {
  const z = cam.zoom;
  const x0 = cam.x - W / 2 / z, y0 = cam.y - H / 2 / z;
  const x1 = cam.x + W / 2 / z, y1 = cam.y + H / 2 / z;
  const c0 = clamp(Math.floor(x0 / CELL / CHUNK), 0, GRID / CHUNK - 1);
  const c1 = clamp(Math.floor(x1 / CELL / CHUNK), 0, GRID / CHUNK - 1);
  const r0 = clamp(Math.floor(y0 / CELL / CHUNK), 0, GRID / CHUNK - 1);
  const r1 = clamp(Math.floor(y1 / CELL / CHUNK), 0, GRID / CHUNK - 1);
  const span = CHUNK * CELL * z;
  for (let cy = r0; cy <= r1; cy++) for (let cx = c0; cx <= c1; cx++) {
    ctx.drawImage(getChunk(cx, cy, view), sx(cx * CHUNK * CELL), sy(cy * CHUNK * CELL), span + 0.5, span + 0.5);
  }
}
function renderChunk(cx, cy, view) {
  const cv = document.createElement('canvas');
  cv.width = cv.height = CHUNK_PX;
  const g = cv.getContext('2d');
  const c0 = cx * CHUNK, r0 = cy * CHUNK;
  for (let r = r0; r < r0 + CHUNK; r++) for (let c = c0; c < c0 + CHUNK; c++) {
    drawCell(g, (c - c0) * CPX, (r - r0) * CPX, map.cells[r * GRID + c], c, r, view);
  }
  return cv;
}
function drawCell(g, x, y, m, c, r, view) {
  const P = CPX, h = hash2(c, r, view + 1);

  if (view === 2) { // -------------------------------- sewer view
    if (m & 4) {
      g.fillStyle = '#3a2f28'; g.fillRect(x, y, P, P);
      g.fillStyle = h % 3 ? '#443830' : '#4b3e35'; g.fillRect(x + 1, y + 1, P - 2, P - 2);
      g.fillStyle = 'rgba(0,0,0,.25)';
      g.fillRect(x, y + 3 + (h % 3), P, 1);
      g.fillRect(x + (h % 5), y, 1, P);
      // warm rim light on the tunnel walls
      g.fillStyle = 'rgba(255,170,80,.13)';
      if (!(maskAtCell(c - 1, r) & 4)) g.fillRect(x, y, 2, P);
      if (!(maskAtCell(c + 1, r) & 4)) g.fillRect(x + P - 2, y, 2, P);
      if (!(maskAtCell(c, r - 1) & 4)) g.fillRect(x, y, P, 2);
      if (!(maskAtCell(c, r + 1) & 4)) g.fillRect(x, y + P - 2, P, 2);
      if ((c + r) % 9 === 0) { // caged lamp
        const gr = g.createRadialGradient(x + P / 2, y + P / 2, 0.5, x + P / 2, y + P / 2, P * 0.9);
        gr.addColorStop(0, 'rgba(255,200,110,.75)');
        gr.addColorStop(1, 'rgba(255,200,110,0)');
        g.fillStyle = gr; g.fillRect(x, y, P, P);
        g.fillStyle = '#ffd98a'; g.beginPath(); g.arc(x + P / 2, y + P / 2, 1.4, 0, TAU); g.fill();
      }
      if (m & 1) { // manhole shaft light from above
        const gr = g.createRadialGradient(x + P / 2, y + P / 2, 1, x + P / 2, y + P / 2, P * 0.7);
        gr.addColorStop(0, 'rgba(255,220,140,.9)');
        gr.addColorStop(1, 'rgba(255,220,140,0)');
        g.fillStyle = gr; g.fillRect(x, y, P, P);
        g.strokeStyle = '#7a6034'; g.lineWidth = 1.5;
        g.beginPath(); g.arc(x + P / 2, y + P / 2, 3, 0, TAU); g.stroke();
        g.beginPath(); g.moveTo(x + P / 2 - 2, y + P / 2); g.lineTo(x + P / 2 + 2, y + P / 2); g.stroke();
      }
      g.strokeStyle = '#2a211b'; g.lineWidth = 2;
      if (!(maskAtCell(c - 1, r) & 4)) { g.beginPath(); g.moveTo(x + 1, y); g.lineTo(x + 1, y + P); g.stroke(); }
      if (!(maskAtCell(c + 1, r) & 4)) { g.beginPath(); g.moveTo(x + P - 1, y); g.lineTo(x + P - 1, y + P); g.stroke(); }
      if (!(maskAtCell(c, r - 1) & 4)) { g.beginPath(); g.moveTo(x, y + 1); g.lineTo(x + P, y + 1); g.stroke(); }
      if (!(maskAtCell(c, r + 1) & 4)) { g.beginPath(); g.moveTo(x, y + P - 1); g.lineTo(x + P, y + P - 1); g.stroke(); }
      if (h % 9 === 0) { g.fillStyle = 'rgba(90,160,150,.25)'; g.beginPath(); g.ellipse(x + 5, y + 6, 2.6, 1.2, 0, 0, TAU); g.fill(); }
    } else {
      // dark earth, with the city above ghosted in so the sewer stays legible
      g.fillStyle = '#0c0f13'; g.fillRect(x, y, P, P);
      if (m & 2) { g.fillStyle = 'rgba(70,140,80,.07)'; g.fillRect(x, y, P, P); }
      else if (m & 8) { g.fillStyle = 'rgba(150,160,180,.09)'; g.fillRect(x, y, P, P); }
      else if (m & 1) { g.fillStyle = 'rgba(110,120,140,.06)'; g.fillRect(x, y, P, P); }
      if (h % 6 === 0) { g.fillStyle = 'rgba(255,255,255,.025)'; g.fillRect(x + (h % 8), y + (h % 7), 1, 1); }
    }
    return;
  }

  // ------------------------------------------------------- surface views
  let base;
  if (m & 2) base = m & 1 ? '#5f8a44' : '#35603a';
  else if (m & 8) base = m & 1 ? '#b58c33' : '#51555f';
  else if (m & 1) base = '#63676f';
  else if (m & 4) base = '#2e3137';
  else base = '#15181d';
  g.fillStyle = base;
  g.fillRect(x, y, P, P);
  g.fillStyle = h % 2 ? 'rgba(255,255,255,.025)' : 'rgba(0,0,0,.03)';
  g.fillRect(x, y, P, P);

  if (m & 2) {
    if (!(m & 1)) { // dense hedge
      g.fillStyle = '#2b5230';
      g.beginPath(); g.arc(x + 3, y + 6, 3.4, 0, TAU); g.arc(x + 7, y + 6.5, 3.2, 0, TAU); g.arc(x + 5, y + 3, 3.3, 0, TAU); g.fill();
      g.fillStyle = 'rgba(160,220,120,.22)';
      g.beginPath(); g.arc(x + 4.5, y + 4, 1.6, 0, TAU); g.fill();
    } else {
      if (h % 5 === 0) { g.fillStyle = h % 3 ? '#f2d45c' : '#f08fb0'; g.fillRect(x + 4, y + 4, 1.8, 1.8); }
      if (h % 11 === 0) {
        g.fillStyle = 'rgba(0,0,0,.18)'; g.beginPath(); g.ellipse(x + 5, y + 8, 4, 1.6, 0, 0, TAU); g.fill();
        g.fillStyle = '#3f7a42'; g.beginPath(); g.arc(x + 5, y + 4.5, 4, 0, TAU); g.fill();
        g.fillStyle = '#57a04f'; g.beginPath(); g.arc(x + 4, y + 3.5, 2.4, 0, TAU); g.fill();
      }
    }
  } else if (m & 8) {
    if (m & 1) { // launch ramp
      g.fillStyle = '#2b2b2b';
      g.beginPath(); g.moveTo(x + 1.5, y + 8.5); g.lineTo(x + 5, y + 2); g.lineTo(x + 8.5, y + 8.5); g.lineTo(x + 6.2, y + 8.5); g.lineTo(x + 5, y + 6); g.lineTo(x + 3.8, y + 8.5); g.closePath(); g.fill();
      g.fillStyle = '#f3c63c';
      g.beginPath(); g.moveTo(x + 3.4, y + 8.5); g.lineTo(x + 5, y + 5.2); g.lineTo(x + 6.6, y + 8.5); g.lineTo(x + 5.6, y + 8.5); g.lineTo(x + 5, y + 7); g.lineTo(x + 4.4, y + 8.5); g.closePath(); g.fill();
    } else {
      if (!(maskAtCell(c, r - 1) & 8)) { g.fillStyle = '#7a808c'; g.fillRect(x, y, P, 1.3); }
      if (!(maskAtCell(c - 1, r) & 8)) { g.fillStyle = '#6a707c'; g.fillRect(x, y, 1.3, P); }
      if (!(maskAtCell(c, r + 1) & 8)) { g.fillStyle = 'rgba(0,0,0,.35)'; g.fillRect(x, y + P - 1.6, P, 1.6); }
      if (!(maskAtCell(c + 1, r) & 8)) { g.fillStyle = 'rgba(0,0,0,.28)'; g.fillRect(x + P - 1.6, y, 1.6, P); }
      if (h % 4 === 0) { g.fillStyle = '#3c404a'; g.fillRect(x + 2, y + 2, 6, 4); g.fillStyle = '#6a707c'; g.fillRect(x + 2, y + 2, 6, 1); }
      if (h % 7 === 0) { g.fillStyle = '#7d828c'; g.beginPath(); g.arc(x + 5, y + 5, 1.6, 0, TAU); g.fill(); }
      if (h % 13 === 0) { g.strokeStyle = '#3a3d45'; g.lineWidth = 1; g.beginPath(); g.moveTo(x, y + 5); g.lineTo(x + 9, y + 5); g.stroke(); }
    }
  } else if (m & 1) {
    if (m & 4) { // manhole cover
      g.fillStyle = '#3a3d42'; g.beginPath(); g.arc(x + P / 2, y + P / 2, 3.2, 0, TAU); g.fill();
      g.strokeStyle = '#22252a'; g.lineWidth = 1; g.beginPath(); g.arc(x + P / 2, y + P / 2, 3.2, 0, TAU); g.stroke();
      g.strokeStyle = '#55585e'; g.beginPath(); g.moveTo(x + P / 2 - 2, y + P / 2); g.lineTo(x + P / 2 + 2, y + P / 2); g.stroke();
    } else {
      if (h % 13 === 0) { g.strokeStyle = 'rgba(20,22,26,.5)'; g.lineWidth = 1; g.beginPath(); g.moveTo(x + 2, y + 3); g.lineTo(x + 5, y + 6); g.lineTo(x + 4, y + 8); g.stroke(); }
      if (h % 23 === 0) {
        g.fillStyle = 'rgba(255,210,120,.15)'; g.beginPath(); g.arc(x + 5, y + 4, 4.5, 0, TAU); g.fill();
        g.fillStyle = '#ffd27a'; g.beginPath(); g.arc(x + 5, y + 4, 1.4, 0, TAU); g.fill();
        g.fillStyle = '#2c2f35'; g.fillRect(x + 4.7, y + 4, 0.7, 4);
      }
      if (h % 37 === 0) { g.fillStyle = 'rgba(80,170,90,.35)'; g.fillRect(x + 7, y + 7, 2, 1); }
    }
  }
  if (!(m & (1 << view))) {
    g.fillStyle = view === 0 ? 'rgba(5,10,16,.42)' : 'rgba(5,10,16,.58)';
    g.fillRect(x, y, P, P);
  } else if (view === 1 && (m & 2)) {
    g.fillStyle = 'rgba(140,230,120,.10)'; g.fillRect(x, y, P, P);
  } else if (view === 3 && (m & 8)) {
    g.fillStyle = 'rgba(255,220,150,.07)'; g.fillRect(x, y, P, P);
  }
}

function drawDistrictLines() {
  ctx.save();
  ctx.strokeStyle = 'rgba(255,255,255,.05)';
  ctx.lineWidth = 1;
  for (let d = 1; d < 4; d++) {
    const p = d * 100 * CELL;
    const x = sx(p), y = sy(p);
    if (x > 0 && x < W) { ctx.beginPath(); ctx.moveTo(x, 0); ctx.lineTo(x, H); ctx.stroke(); }
    if (y > 0 && y < H) { ctx.beginPath(); ctx.moveTo(0, y); ctx.lineTo(W, y); ctx.stroke(); }
  }
  ctx.restore();
}

// ------------------------------------------------------------------ props
function drawHideout(h, t) {
  if (!inView(h.x, h.y, 220)) return;
  const x = sx(h.x), y = sy(h.y), k = cam.zoom;
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(k, k);
  ctx.fillStyle = 'rgba(0,0,0,.25)';
  ctx.beginPath(); ctx.ellipse(0, 0, 56, 17, 0, 0, TAU); ctx.fill();
  // shack
  rr(ctx, -44, -48, 88, 48, 8);
  ctx.fillStyle = '#6b4a35'; ctx.fill();
  ctx.strokeStyle = '#2b2118'; ctx.lineWidth = 3; ctx.stroke();
  // roof
  ctx.beginPath(); ctx.moveTo(-55, -48); ctx.lineTo(-41, -72); ctx.lineTo(41, -72); ctx.lineTo(55, -48); ctx.closePath();
  ctx.fillStyle = '#2f6b4f'; ctx.fill();
  ctx.strokeStyle = '#1b2a20'; ctx.stroke();
  // awning
  for (let i = 0; i < 5; i++) { ctx.fillStyle = i % 2 ? '#fff3d6' : '#e2604d'; ctx.fillRect(-40 + i * 16, -46, 16, 11); }
  ctx.strokeStyle = '#2b2118'; ctx.lineWidth = 2; ctx.strokeRect(-40, -46, 80, 11);
  // door + window
  rr(ctx, -13, -33, 26, 33, 4); ctx.fillStyle = '#33261c'; ctx.fill(); ctx.stroke();
  ctx.fillStyle = '#ffcf6a'; ctx.beginPath(); ctx.arc(8, -17, 1.6, 0, TAU); ctx.fill();
  ctx.fillStyle = '#ffd98a'; rr(ctx, 20, -30, 14, 12, 2); ctx.fill(); ctx.strokeStyle = '#2b2118'; ctx.stroke();
  // sign
  rr(ctx, -36, -66, 72, 17, 6); ctx.fillStyle = '#1b2a20'; ctx.fill();
  ctx.strokeStyle = '#ffc94a'; ctx.lineWidth = 1.5; ctx.stroke();
  ctx.fillStyle = '#ffc94a'; ctx.font = `900 10px ${FONT}`; ctx.textAlign = 'center'; ctx.textBaseline = 'middle';
  ctx.fillText('TRASH KING', 0, -57);
  // crown above the sign, bobbing
  ctx.save(); ctx.translate(0, -76 + Math.sin(t * 2.4) * 2); ctx.rotate(Math.sin(t * 1.7) * 0.08);
  ctx.fillStyle = '#ffc94a'; ctx.strokeStyle = '#7a5200'; ctx.lineWidth = 1.2;
  ctx.beginPath(); ctx.moveTo(-9, 5); ctx.lineTo(-10, -4); ctx.lineTo(-4.5, 0); ctx.lineTo(0, -6); ctx.lineTo(4.5, 0); ctx.lineTo(10, -4); ctx.lineTo(9, 5); ctx.closePath(); ctx.fill(); ctx.stroke();
  ctx.fillStyle = '#ff5f8a'; ctx.beginPath(); ctx.arc(-4, 2, 1.2, 0, TAU); ctx.arc(4, 2, 1.2, 0, TAU); ctx.fill();
  ctx.restore();
  ctx.restore();
  // label
  ctx.save();
  ctx.font = `900 11px ${FONT}`; ctx.textAlign = 'center'; ctx.textBaseline = 'middle';
  const label = 'Trash King';
  const tw = ctx.measureText(label).width + 14;
  rr(ctx, x - tw / 2, y - 96 * k - 20, tw, 16, 8);
  ctx.fillStyle = 'rgba(27,42,32,.88)'; ctx.fill();
  ctx.fillStyle = '#ffc94a'; ctx.fillText(label, x, y - 96 * k - 12);
  ctx.restore();
}
function drawDumpster(d, i, t) {
  if (!inView(d.x, d.y, 120)) return;
  const showFull = d.layer === me.layer;
  const showGhost = (d.layer <= 1 && me.layer <= 1);
  if (!showFull && !showGhost) return;
  const x = sx(d.x), y = sy(d.y), k = cam.zoom;
  ctx.save();
  ctx.globalAlpha = showFull ? 1 : 0.4;
  ctx.translate(x, y);
  ctx.scale(k, k);
  ctx.fillStyle = 'rgba(0,0,0,.28)';
  ctx.beginPath(); ctx.ellipse(0, 1, 30, 9, 0, 0, TAU); ctx.fill();
  // body
  ctx.beginPath(); ctx.moveTo(-25, -22); ctx.lineTo(25, -22); ctx.lineTo(21, 0); ctx.lineTo(-21, 0); ctx.closePath();
  const grad = ctx.createLinearGradient(-25, -22, 25, 0);
  grad.addColorStop(0, '#ffe28a'); grad.addColorStop(0.5, '#ffc94a'); grad.addColorStop(1, '#c98f22');
  ctx.fillStyle = grad; ctx.fill();
  ctx.strokeStyle = '#5a3d10'; ctx.lineWidth = 2.4; ctx.stroke();
  // ribs
  ctx.strokeStyle = 'rgba(90,61,16,.5)'; ctx.lineWidth = 1.4;
  for (const x0 of [-13, 0, 13]) { ctx.beginPath(); ctx.moveTo(x0, -20); ctx.lineTo(x0 * 0.85, -1.5); ctx.stroke(); }
  // lid
  rr(ctx, -27, -30, 54, 9, 4); ctx.fillStyle = '#ffd76a'; ctx.fill(); ctx.stroke();
  // handle
  ctx.fillStyle = '#5a3d10'; rr(ctx, -8, -33.5, 16, 4, 2); ctx.fill();
  // glint
  const gl = (Math.sin(t * 3 + i * 1.7) + 1) / 2;
  ctx.globalAlpha *= 0.35 + gl * 0.65;
  ctx.fillStyle = '#fff6c9';
  starPath(ctx, 20, -26, 4 + gl * 2.5);
  ctx.fill();
  ctx.globalAlpha = 1;
  ctx.restore();
  if (showFull && dist(d.x, d.y, me.rx, me.ry) < 80) {
    ctx.save();
    ctx.font = `900 11px ${FONT}`; ctx.textAlign = 'center';
    ctx.fillStyle = 'rgba(27,42,32,.88)';
    const tw = ctx.measureText('Gold Dumpster').width + 14;
    rr(ctx, x - tw / 2, y - 52 * k, tw, 16, 8); ctx.fill();
    ctx.fillStyle = '#ffc94a'; ctx.textBaseline = 'middle';
    ctx.fillText('Gold Dumpster', x, y - 52 * k + 8);
    ctx.restore();
  }
}
function drawTruck(t) {
  if (!hotspot.has || !inView(hotspot.x, hotspot.y, 220)) return;
  const x = sx(hotspot.x), y = sy(hotspot.y), k = cam.zoom;
  const pulse = (Math.sin(t * 3) + 1) / 2;
  ctx.save();
  ctx.strokeStyle = `rgba(255,180,70,${0.55 - pulse * 0.42})`;
  ctx.lineWidth = 2.5;
  ctx.beginPath(); ctx.ellipse(x, y, (34 + pulse * 34) * k, (12 + pulse * 12) * k, 0, 0, TAU); ctx.stroke();
  ctx.globalAlpha = me.layer > 1 ? 0.4 : 1;
  ctx.translate(x, y);
  ctx.scale(k, k);
  ctx.fillStyle = 'rgba(0,0,0,.28)';
  ctx.beginPath(); ctx.ellipse(0, 2, 52, 14, 0, 0, TAU); ctx.fill();
  // wheels
  ctx.fillStyle = '#23262c';
  for (const wx of [-30, 26]) { ctx.beginPath(); ctx.arc(wx, -5, 8, 0, TAU); ctx.fill(); ctx.fillStyle = '#8f98a2'; ctx.beginPath(); ctx.arc(wx, -5, 3.4, 0, TAU); ctx.fill(); ctx.fillStyle = '#23262c'; }
  // body
  rr(ctx, -48, -38, 88, 34, 8);
  ctx.fillStyle = '#fff3d6'; ctx.fill();
  ctx.strokeStyle = '#2b2118'; ctx.lineWidth = 3; ctx.stroke();
  // cab
  rr(ctx, 40, -30, 22, 26, 6); ctx.fillStyle = '#e2604d'; ctx.fill(); ctx.stroke();
  ctx.fillStyle = '#a8d8e8'; rr(ctx, 45, -26, 13, 10, 3); ctx.fill();
  // stripe
  ctx.fillStyle = '#e2604d'; ctx.fillRect(-48, -18, 88, 7);
  // awning
  for (let i = 0; i < 6; i++) { ctx.fillStyle = i % 2 ? '#fff3d6' : '#e2604d'; ctx.fillRect(-44 + i * 14, -46, 14, 9); }
  ctx.strokeStyle = '#2b2118'; ctx.lineWidth = 2; ctx.strokeRect(-44, -46, 84, 9);
  // big pizza on the roof
  ctx.save(); ctx.translate(-6, -58 + Math.sin(t * 2.2) * 2); ctx.rotate(Math.sin(t * 1.6) * 0.12);
  ctx.fillStyle = '#ffc94a'; ctx.strokeStyle = '#7a5200'; ctx.lineWidth = 1.6;
  ctx.beginPath(); ctx.moveTo(0, -13); ctx.lineTo(14, 9); ctx.quadraticCurveTo(0, 14, -14, 9); ctx.closePath(); ctx.fill(); ctx.stroke();
  ctx.fillStyle = '#e2604d';
  for (const [px, py] of [[0, -2], [-5, 5], [5, 4]]) { ctx.beginPath(); ctx.arc(px, py, 2, 0, TAU); ctx.fill(); }
  ctx.restore();
  // hazard lights
  const flash = Math.sin(t * 9) > 0;
  ctx.globalAlpha = (me.layer > 1 ? 0.4 : 1) * (flash ? 1 : 0.35);
  ctx.fillStyle = '#ffb547';
  ctx.beginPath(); ctx.arc(-40, -42, 3.2, 0, TAU); ctx.fill();
  ctx.fillStyle = '#ff5f5f';
  ctx.beginPath(); ctx.arc(58, -31, 2.6, 0, TAU); ctx.fill();
  ctx.globalAlpha = me.layer > 1 ? 0.4 : 1;
  if (flash) {
    ctx.fillStyle = 'rgba(255,181,71,.25)';
    ctx.beginPath(); ctx.arc(-40, -42, 10, 0, TAU); ctx.fill();
  }
  // floating pizza slices
  for (let i = 0; i < 3; i++) {
    const a = t * 1.1 + i * (TAU / 3);
    const fx = Math.cos(a) * 34, fy = -76 + Math.sin(a * 1.3) * 7;
    ctx.save(); ctx.translate(fx, fy); ctx.rotate(a);
    ctx.fillStyle = '#ffc94a'; ctx.strokeStyle = '#7a5200'; ctx.lineWidth = 1;
    ctx.beginPath(); ctx.moveTo(0, -6); ctx.lineTo(6, 5); ctx.lineTo(-6, 5); ctx.closePath(); ctx.fill(); ctx.stroke();
    ctx.fillStyle = '#e2604d'; ctx.beginPath(); ctx.arc(0, 1.5, 1.4, 0, TAU); ctx.fill();
    ctx.restore();
  }
  ctx.restore();
  // label
  ctx.save();
  ctx.font = `900 12px ${FONT}`; ctx.textAlign = 'center'; ctx.textBaseline = 'middle';
  const label = 'PIZZA!';
  const tw = ctx.measureText(label).width + 16;
  rr(ctx, x - tw / 2, y - 100 * k, tw, 18, 9);
  ctx.fillStyle = 'rgba(226,96,77,.94)'; ctx.fill();
  ctx.fillStyle = '#fff3d6'; ctx.fillText(label, x, y - 100 * k + 9);
  ctx.restore();
}

// ------------------------------------------------------------- raccoon art
function drawPanda(g, x, y, k, face, p, t, alpha = 1) {
  const hat = p.hat || 0, emote = p.emote || 0, layer = p.layer || 0;
  const phase = p.phase || 0;
  const moving = !!p.moving;
  const bob = moving ? Math.abs(Math.sin(t * 9 + phase)) * 1.9 : Math.sin(t * 2.6 + phase) * 0.7;
  g.save();
  g.globalAlpha *= alpha;
  g.fillStyle = 'rgba(6,12,8,.3)';
  g.beginPath(); g.ellipse(x, y + 1, 13 * k, 4.2 * k, 0, 0, TAU); g.fill();
  g.translate(x, y - bob * k);
  g.scale(k * face, k);
  if (emote === 5) g.translate(0, -Math.abs(Math.sin(t * 8)) * 2.5);
  if (emote === 2) g.translate(Math.sin(t * 50) * 1.1, 0);

  if (layer === 3) drawGlider(g, t, phase);
  drawTail(g, t, phase, moving);
  drawLegs(g, t, phase, moving);
  if (layer === 2) drawSkateboard(g);
  drawBody(g);
  drawArms(g, t, emote, phase);
  drawHead(g, t, phase, emote);
  drawHat(g, hat, t);
  drawEmote(g, emote, t, phase);
  if (layer === 1) drawBush(g);
  g.restore();

  if (emote === 3) {
    for (let i = 0; i < 3; i++) {
      const u = (t * 1.5 + i / 3) % 1;
      g.strokeStyle = `rgba(255,247,230,${(1 - u) * 0.5})`;
      g.lineWidth = 3 * (1 - u) + 0.6;
      g.beginPath(); g.arc(x, y - 34 * k, (8 + u * 46) * k, 0, TAU); g.stroke();
    }
  }
  if (emote === 5) {
    const bounce = Math.abs(Math.sin(t * 8)) * 3;
    g.fillStyle = 'rgba(255,201,74,.8)';
    starPath(g, x - 18 * k, y - (48 + bounce) * k, 3 * k);
    g.fill();
  }
}
function drawTail(g, t, phase, moving) {
  const wag = Math.sin(t * 6 + phase) * (moving ? 0.24 : 0.13);
  g.save();
  g.translate(-8, -16);
  g.rotate(-0.25 + wag);
  const pt = (u) => [-15 * u, 6 * u - 24 * u * u];
  g.lineCap = 'round';
  g.lineJoin = 'round';
  g.strokeStyle = '#7d8492'; g.lineWidth = 7.5;
  g.beginPath(); g.moveTo(0, 0);
  for (let u = 0.1; u <= 1.001; u += 0.1) { const [px, py] = pt(u); g.lineTo(px, py); }
  g.stroke();
  g.strokeStyle = '#3b4048';
  for (const [a, b] of [[0.16, 0.34], [0.48, 0.66], [0.82, 1]]) {
    g.beginPath();
    for (let u = a; u <= b + 0.001; u += 0.06) { const [px, py] = pt(u); if (u === a) g.moveTo(px, py); else g.lineTo(px, py); }
    g.stroke();
  }
  g.restore();
}
function drawLegs(g, t, phase, moving) {
  const sw = moving ? Math.sin(t * 9 + phase) * 2.6 : 0;
  g.fillStyle = '#5f6570';
  g.beginPath(); g.ellipse(-5.5 + sw, -3, 3.6, 4.2, 0, 0, TAU); g.fill();
  g.beginPath(); g.ellipse(5.5 - sw, -3, 3.6, 4.2, 0, 0, TAU); g.fill();
  g.fillStyle = '#3b4048';
  g.beginPath(); g.ellipse(-5.5 + sw, -0.8, 3.8, 1.8, 0, 0, TAU); g.fill();
  g.beginPath(); g.ellipse(5.5 - sw, -0.8, 3.8, 1.8, 0, 0, TAU); g.fill();
}
function drawSkateboard(g) {
  g.fillStyle = '#c98f4a';
  rr(g, -13, -1.6, 26, 3.4, 1.6); g.fill();
  g.strokeStyle = '#6d4d2a'; g.lineWidth = 0.8; g.stroke();
  g.fillStyle = '#2b2f36';
  g.beginPath(); g.arc(-8, 2.6, 2.2, 0, TAU); g.arc(8, 2.6, 2.2, 0, TAU); g.fill();
  g.fillStyle = '#ff5f8a';
  g.beginPath(); g.arc(-8, 2.6, 0.9, 0, TAU); g.arc(8, 2.6, 0.9, 0, TAU); g.fill();
}
function drawGlider(g, t, phase) {
  g.save();
  g.translate(0, -24);
  g.rotate(Math.sin(t * 2 + phase) * 0.06);
  g.fillStyle = '#b98a55'; g.strokeStyle = '#6d4d2a'; g.lineWidth = 1;
  g.beginPath(); g.moveTo(-3, 0); g.lineTo(-21, -9); g.lineTo(-16, 3); g.lineTo(-3, 6); g.closePath(); g.fill(); g.stroke();
  g.beginPath(); g.moveTo(3, 0); g.lineTo(21, -9); g.lineTo(16, 3); g.lineTo(3, 6); g.closePath(); g.fill(); g.stroke();
  g.strokeStyle = 'rgba(109,77,42,.6)';
  g.beginPath(); g.moveTo(-4, 2); g.lineTo(-16, -4); g.moveTo(4, 2); g.lineTo(16, -4); g.stroke();
  g.restore();
}
function drawBody(g) {
  g.fillStyle = g._bodyGrad || (g._bodyGrad = (() => {
    const grad = g.createLinearGradient(0, -32, 0, -2);
    grad.addColorStop(0, '#98a0ab'); grad.addColorStop(0.55, '#7d8492'); grad.addColorStop(1, '#5c626d');
    return grad;
  })());
  g.beginPath(); g.ellipse(0, -17, 11.5, 14, 0, 0, TAU); g.fill();
  g.fillStyle = '#d8d3c4';
  g.beginPath(); g.ellipse(1.5, -14, 7, 9.5, -0.1, 0, TAU); g.fill();
}
function drawArms(g, t, emote, phase) {
  const wave = Math.sin(t * 4 + phase) * 0.15;
  g.fillStyle = '#6b727e';
  if (emote === 4) {
    g.beginPath(); g.ellipse(-10.5, -19, 3.4, 5.5, 0.5, 0, TAU); g.fill();
  } else if (emote === 5) {
    g.beginPath(); g.ellipse(-11, -24 + wave * 4, 3.2, 5.4, 0.9, 0, TAU); g.fill();
    g.beginPath(); g.ellipse(11, -24 - wave * 4, 3.2, 5.4, -0.9, 0, TAU); g.fill();
  } else {
    g.beginPath(); g.ellipse(-10.5, -19, 3.4, 5.5, 0.5, 0, TAU); g.fill();
    g.beginPath(); g.ellipse(10.5, -19, 3.4, 5.5, -0.5, 0, TAU); g.fill();
  }
  g.fillStyle = '#3b4048';
  g.beginPath(); g.arc(-11.6, -14.6, 2, 0, TAU); g.fill();
  g.beginPath(); g.arc(11.6, -14.6, 2, 0, TAU); g.fill();
}
function drawHead(g, t, phase, emote) {
  g.fillStyle = '#4d525c';
  g.beginPath(); g.arc(-7.8, -43.5, 4.6, 0, TAU); g.fill();
  g.beginPath(); g.arc(7.8, -43.5, 4.6, 0, TAU); g.fill();
  g.fillStyle = '#c98b9a';
  g.beginPath(); g.arc(-7.8, -43.5, 2.4, 0, TAU); g.fill();
  g.beginPath(); g.arc(7.8, -43.5, 2.4, 0, TAU); g.fill();
  const hg = g._headGrad || (g._headGrad = (() => {
    const gr = g.createLinearGradient(0, -46, 0, -24);
    gr.addColorStop(0, '#a2a9b3'); gr.addColorStop(1, '#7d8492');
    return gr;
  })());
  g.fillStyle = hg;
  g.beginPath(); g.arc(0, -34.5, 11, 0, TAU); g.fill();
  g.fillStyle = '#e9e2cf';
  g.beginPath(); g.ellipse(0, -29.5, 6.6, 5, 0, 0, TAU); g.fill();
  g.fillStyle = '#30343c';
  g.beginPath();
  g.ellipse(-4.3, -34.8, 4.4, 3.1, -0.15, 0, TAU);
  g.ellipse(4.3, -34.8, 4.4, 3.1, 0.15, 0, TAU);
  g.fill();
  g.beginPath(); g.ellipse(0, -35.6, 2.6, 1.6, 0, 0, TAU); g.fill();
  const blink = Math.sin(t * 1.7 + phase) > 0.985 ? 0.15 : 1;
  g.fillStyle = '#fff';
  g.beginPath(); g.ellipse(-4, -34.6, 2.1, 2.1 * blink, 0, 0, TAU); g.fill();
  g.beginPath(); g.ellipse(4, -34.6, 2.1, 2.1 * blink, 0, 0, TAU); g.fill();
  g.fillStyle = '#1a1d22';
  g.beginPath(); g.arc(-3.7, -34.4, 1.15 * blink + 0.1, 0, TAU); g.fill();
  g.beginPath(); g.arc(4.3, -34.4, 1.15 * blink + 0.1, 0, TAU); g.fill();
  g.fillStyle = '#fff';
  g.beginPath(); g.arc(-4.1, -35, 0.5, 0, TAU); g.fill();
  g.beginPath(); g.arc(3.9, -35, 0.5, 0, TAU); g.fill();
  g.fillStyle = '#20232a';
  g.beginPath(); g.moveTo(-1.6, -31.6); g.quadraticCurveTo(0, -29.8, 1.6, -31.6); g.quadraticCurveTo(0, -32.8, -1.6, -31.6); g.fill();
  g.strokeStyle = '#5a4a42'; g.lineWidth = 0.8;
  g.beginPath(); g.moveTo(0, -30.1); g.lineTo(0, -29);
  g.moveTo(0, -29); g.quadraticCurveTo(-1.6, -27.7, -2.6, -28.7);
  g.moveTo(0, -29); g.quadraticCurveTo(1.6, -27.7, 2.6, -28.7); g.stroke();
  if (emote === 3) {
    g.fillStyle = '#3a2329';
    g.beginPath(); g.ellipse(0, -27.4, 2.4, 2.1, 0, 0, TAU); g.fill();
    g.fillStyle = '#ff8fa8';
    g.beginPath(); g.ellipse(0, -26.6, 1.4, 0.9, 0, 0, TAU); g.fill();
  }
}
function drawHat(g, id, t) {
  if (!id) return;
  g.save();
  g.translate(0, id === 6 ? -34.6 : -44);
  switch (id) {
    case 1: {
      g.rotate(-0.08);
      const box = (yy, s) => {
        g.fillStyle = '#f2d9a4'; g.strokeStyle = '#8a5c2a'; g.lineWidth = 1;
        g.beginPath(); g.moveTo(-8 * s, yy); g.lineTo(8 * s, yy - 1.5); g.lineTo(7 * s, yy - 5); g.lineTo(-9 * s, yy - 3.5); g.closePath(); g.fill(); g.stroke();
        g.fillStyle = '#d94f3d'; g.beginPath(); g.arc(0, yy - 2.5, 2.1 * s, 0, TAU); g.fill();
      };
      box(0, 1); box(-4.5, 0.9);
      g.fillStyle = '#ffc94a'; g.strokeStyle = '#7a5200'; g.lineWidth = 1;
      g.beginPath(); g.moveTo(-5, -11); g.lineTo(-5, -16); g.lineTo(-2.5, -13.5); g.lineTo(0, -17); g.lineTo(2.5, -13.5); g.lineTo(5, -16); g.lineTo(5, -11); g.closePath(); g.fill(); g.stroke();
      break;
    }
    case 2: {
      g.fillStyle = '#b8c1c9'; g.strokeStyle = '#3b4048'; g.lineWidth = 1.4;
      g.beginPath(); g.arc(0, 0, 11.5, Math.PI, TAU); g.closePath(); g.fill(); g.stroke();
      g.fillStyle = '#6d7680';
      rr(g, -12.5, -1.5, 25, 3.4, 1.6); g.fill();
      g.strokeStyle = '#3b4048';
      rr(g, -4.5, -7, 9, 4, 2); g.stroke();
      g.fillStyle = '#7d8791'; g.fillRect(-2.5, -6.4, 5, 2.6);
      for (const px of [-8, 8]) { g.fillStyle = '#5a636d'; g.beginPath(); g.arc(px, -4, 0.9, 0, TAU); g.fill(); }
      break;
    }
    case 3: {
      g.fillStyle = '#cfd6dc'; g.strokeStyle = '#7b848d'; g.lineWidth = 1;
      g.beginPath(); g.moveTo(-11, 0); g.lineTo(0, -17); g.lineTo(11, 0); g.quadraticCurveTo(0, 3.5, -11, 0); g.closePath(); g.fill(); g.stroke();
      g.strokeStyle = 'rgba(255,255,255,.8)'; g.lineWidth = 0.8;
      g.beginPath(); g.moveTo(-5, -1); g.lineTo(-1, -9); g.moveTo(3, -2); g.lineTo(6, -7); g.stroke();
      break;
    }
    case 4: {
      g.fillStyle = '#fbf8ef'; g.strokeStyle = '#b9ae94'; g.lineWidth = 1;
      g.beginPath(); g.ellipse(0, -12, 10.5, 7.5, 0, 0, TAU); g.fill(); g.stroke();
      g.beginPath(); g.ellipse(-5, -9, 5, 4, 0, 0, TAU); g.fill();
      g.beginPath(); g.ellipse(5, -10, 5.5, 4.2, 0, 0, TAU); g.fill();
      g.fillStyle = '#e8e0cd'; rr(g, -8, -4, 16, 4.5, 2); g.fill();
      break;
    }
    case 5: {
      g.fillStyle = '#f7d94c'; g.strokeStyle = '#a8861a'; g.lineWidth = 1;
      for (const [a, len] of [[-1.15, 12], [-0.5, 14], [0.15, 13], [0.85, 11], [1.35, 9]]) {
        g.save(); g.rotate(a);
        g.beginPath(); g.moveTo(0, -2); g.quadraticCurveTo(1.8, -len * 0.55, 0.6, -len); g.quadraticCurveTo(-1.2, -len * 0.6, -1.6, -2); g.closePath(); g.fill(); g.stroke();
        g.restore();
      }
      g.fillStyle = '#ffe98a'; g.beginPath(); g.arc(0, -2, 2.4, 0, TAU); g.fill();
      break;
    }
    case 6: {
      g.fillStyle = '#15181d'; g.strokeStyle = '#000'; g.lineWidth = 1;
      rr(g, -9, -1, 8, 5.5, 2.4); g.fill();
      rr(g, 1, -1, 8, 5.5, 2.4); g.fill();
      g.fillRect(-2, 0, 4, 1.6);
      g.strokeStyle = '#3b4048';
      g.beginPath(); g.moveTo(-9, 0); g.lineTo(-11.5, -1); g.moveTo(9, 0); g.lineTo(11.5, -1); g.stroke();
      g.fillStyle = 'rgba(255,255,255,.6)';
      g.beginPath(); g.moveTo(-7, 3); g.lineTo(-5.5, 0); g.lineTo(-4, 0); g.lineTo(-6, 3); g.closePath(); g.fill();
      break;
    }
    case 7: {
      const grad = g.createLinearGradient(0, -16, 0, 0);
      grad.addColorStop(0, '#fff0a8'); grad.addColorStop(0.5, '#ffc94a'); grad.addColorStop(1, '#c98f22');
      g.fillStyle = grad; g.strokeStyle = '#7a5200'; g.lineWidth = 1.2;
      g.beginPath(); g.moveTo(-10, 0); g.lineTo(-11, -10); g.lineTo(-5.5, -5); g.lineTo(0, -13); g.lineTo(5.5, -5); g.lineTo(11, -10); g.lineTo(10, 0); g.closePath(); g.fill(); g.stroke();
      for (const [px, col] of [[-5, '#ff5f8a'], [0, '#39c5b4'], [5, '#ff5f8a']]) { g.fillStyle = col; g.beginPath(); g.arc(px, -2.6, 1.3, 0, TAU); g.fill(); }
      break;
    }
  }
  g.restore();
}
function drawEmote(g, emote, t, phase) {
  if (emote === 1) {
    for (let i = 0; i < 3; i++) {
      const a = t * 3 + i * 2.1 + phase;
      const px = Math.cos(a) * 14, py = -6 + Math.sin(a * 1.3) * 5;
      g.fillStyle = `rgba(255,220,120,${0.35 + 0.4 * Math.sin(t * 8 + i)})`;
      starPath(g, px, py, 2.2);
      g.fill();
    }
  } else if (emote === 2) {
    g.fillStyle = '#9fdcff';
    g.beginPath(); g.ellipse(13, -38 + Math.sin(t * 7) * 2, 1.6, 2.4, 0.3, 0, TAU); g.fill();
    g.strokeStyle = 'rgba(255,255,255,.6)'; g.lineWidth = 1;
    g.beginPath(); g.moveTo(-16, -42); g.lineTo(-19, -45); g.moveTo(16, -42); g.lineTo(19, -45); g.stroke();
  } else if (emote === 4) {
    g.save();
    g.translate(11, -22);
    g.rotate(-0.9 + Math.sin(t * 10) * 0.35);
    g.strokeStyle = '#6b727e'; g.lineWidth = 3.4; g.lineCap = 'round';
    g.beginPath(); g.moveTo(0, 0); g.lineTo(5, -8); g.stroke();
    g.fillStyle = '#f7d94c';
    g.beginPath(); g.ellipse(6, -10, 2.6, 1.6, 0.5, 0, TAU); g.fill();
    g.restore();
  } else if (emote === 5) {
    for (let i = 0; i < 4; i++) {
      const a = t * 4 + i * 1.6;
      g.fillStyle = ['#ffc94a', '#ff5f8a', '#a7e85f', '#39c5b4'][i];
      starPath(g, Math.cos(a) * 16, -30 + Math.sin(a) * 12, 2.6);
      g.fill();
    }
  }
}
function drawBush(g) {
  g.fillStyle = '#2f6b3a';
  for (const [x, y, r] of [[-8, -3, 5], [0, -2, 6], [8, -3, 5], [-4, -7, 4.5], [4, -7, 4.5]]) { g.beginPath(); g.arc(x, y, r, 0, TAU); g.fill(); }
  g.fillStyle = '#3f8a4a';
  for (const [x, y, r] of [[-5, -5, 3], [3, -4, 3.4], [7, -6, 2.6]]) { g.beginPath(); g.arc(x, y, r, 0, TAU); g.fill(); }
}

// --------------------------------------------------------------------- fx
const fx = { parts: [], splats: [], decals: [], floats: [] };
function burst(x, y, color, n) {
  for (let i = 0; i < n; i++) {
    const a = Math.random() * TAU, sp = 20 + Math.random() * 70;
    fx.parts.push({ x, y, vx: Math.cos(a) * sp, vy: Math.sin(a) * sp - 30, life: 0.6 + Math.random() * 0.6, max: 1.2, color, size: 1.5 + Math.random() * 2.2, spin: Math.random() * TAU });
  }
  if (fx.parts.length > 360) fx.parts.splice(0, fx.parts.length - 360);
}
function addFloat(x, y, text, color) { fx.floats.push({ x, y, text, color, t0: performance.now() }); }
function spawnSplat(x, y, dx, dy, kind) {
  fx.splats.push({ x0: x, y0: y, x1: x + dx, y1: y + dy, kind, t0: performance.now(), dur: 380 });
  if (fx.splats.length > 60) fx.splats.shift();
  fx.decals.push({ x: x + dx, y: y + dy, kind, t0: performance.now(), rot: Math.random() * TAU });
  if (fx.decals.length > 40) fx.decals.shift();
}
const SPLAT_COLORS = ['#f7d94c', '#7fd4c8', '#e2604d'];
function updateFx(dt, now) {
  for (const p of fx.parts) { p.x += p.vx * dt; p.y += p.vy * dt; p.vy += 90 * dt; p.vx *= 0.98; p.life -= dt; }
  fx.parts = fx.parts.filter((p) => p.life > 0);
  fx.splats = fx.splats.filter((s) => now - s.t0 < s.dur);
  fx.decals = fx.decals.filter((d) => now - d.t0 < 26000);
  fx.floats = fx.floats.filter((f) => now - f.t0 < 1300);
}
function drawDecals() {
  for (const d of fx.decals) {
    const u = (performance.now() - d.t0) / 26000;
    ctx.save();
    ctx.globalAlpha = (1 - u) * 0.75;
    ctx.translate(sx(d.x), sy(d.y));
    ctx.rotate(d.rot);
    ctx.scale(cam.zoom, cam.zoom);
    ctx.fillStyle = SPLAT_COLORS[d.kind % 3];
    ctx.beginPath();
    ctx.ellipse(0, 0, 9, 6, 0, 0, TAU);
    ctx.ellipse(6, 3, 3.5, 2.4, 0.4, 0, TAU);
    ctx.ellipse(-5, 4, 2.6, 2, -0.4, 0, TAU);
    ctx.fill();
    ctx.fillStyle = 'rgba(255,255,255,.25)';
    ctx.beginPath(); ctx.ellipse(-2, -2, 2.4, 1.4, -0.3, 0, TAU); ctx.fill();
    ctx.restore();
  }
}
function drawSplats(now) {
  for (const s of fx.splats) {
    const u = clamp((now - s.t0) / s.dur, 0, 1);
    const x = lerp(s.x0, s.x1, u), y = lerp(s.y0, s.y1, u) - Math.sin(u * Math.PI) * 42;
    ctx.save();
    ctx.translate(sx(x), sy(y));
    ctx.rotate(u * 9);
    ctx.scale(cam.zoom, cam.zoom);
    ctx.fillStyle = SPLAT_COLORS[s.kind % 3];
    ctx.beginPath(); ctx.ellipse(0, 0, 3.6, 2.6, 0, 0, TAU); ctx.fill();
    ctx.fillStyle = 'rgba(0,0,0,.25)';
    ctx.beginPath(); ctx.arc(1, 1, 1, 0, TAU); ctx.fill();
    ctx.restore();
  }
}
function drawParts() {
  for (const p of fx.parts) {
    ctx.globalAlpha = clamp(p.life / p.max, 0, 1);
    ctx.fillStyle = p.color;
    const px = sx(p.x), py = sy(p.y);
    if (p.spin % 2 > 1) {
      starPath(ctx, px, py, p.size * cam.zoom);
      ctx.fill();
    } else {
      ctx.beginPath(); ctx.arc(px, py, p.size * cam.zoom * 0.7, 0, TAU); ctx.fill();
    }
  }
  ctx.globalAlpha = 1;
}
function drawFloats(now) {
  ctx.save();
  ctx.textAlign = 'center';
  ctx.font = `900 14px ${FONT}`;
  for (const f of fx.floats) {
    const u = (now - f.t0) / 1300;
    ctx.globalAlpha = 1 - u;
    ctx.fillStyle = 'rgba(12,22,16,.75)';
    ctx.fillText(f.text, sx(f.x) + 1, sy(f.y) - 26 - u * 32 + 1);
    ctx.fillStyle = f.color;
    ctx.fillText(f.text, sx(f.x), sy(f.y) - 26 - u * 32);
  }
  ctx.restore();
  ctx.globalAlpha = 1;
}

// ----------------------------------------------------------------- labels
const nameWidths = new Map();
function nameWidth(g, name) {
  let w = nameWidths.get(name);
  if (w === undefined) {
    g.font = `800 11px ${FONT}`;
    w = g.measureText(name).width;
    if (nameWidths.size > 2000) nameWidths.clear();
    nameWidths.set(name, w);
  }
  return w;
}
function drawActorLabel(a, isMe) {
  const x = sx(a.rx);
  let y = sy(a.ry) - 64 * cam.zoom;
  if (x < -80 || x > W + 80 || y < -60 || y > H + 40) return;
  const now = performance.now();
  ctx.save();
  ctx.textAlign = 'center';
  ctx.textBaseline = 'middle';
  if (a.chat && a.chatUntil > now) {
    ctx.font = `700 12px ${FONT}`;
    const text = fitText(ctx, a.chat, 220);
    const tw = ctx.measureText(text).width + 18;
    rr(ctx, x - tw / 2, y - 30, tw, 22, 10);
    ctx.fillStyle = 'rgba(255,247,230,.96)'; ctx.fill();
    ctx.strokeStyle = 'rgba(28,38,31,.5)'; ctx.lineWidth = 1.5; ctx.stroke();
    ctx.beginPath(); ctx.moveTo(x - 5, y - 8); ctx.lineTo(x, y - 2); ctx.lineTo(x + 5, y - 8); ctx.fillStyle = 'rgba(255,247,230,.96)'; ctx.fill();
    ctx.fillStyle = '#1c261f';
    ctx.fillText(text, x, y - 18.5);
    y -= 34;
  }
  const name = isMe ? 'You' : a.name || '…';
  const tw = nameWidth(ctx, name) + 14;
  rr(ctx, x - tw / 2, y - 8, tw, 16, 8);
  ctx.fillStyle = isMe ? 'rgba(167,232,95,.95)' : 'rgba(12,24,16,.72)'; ctx.fill();
  ctx.fillStyle = isMe ? '#123526' : '#fff7e6';
  ctx.font = `800 11px ${FONT}`;
  ctx.fillText(name, x, y + 0.5);
  ctx.restore();
}

// ------------------------------------------------------------- minimap
function heatColor(v) {
  const hue = clamp(150 - v * 16, 0, 150);
  return `hsl(${hue} 90% 52%)`;
}
function drawMinimap(t) {
  const S = 192, K = S / 16;
  mctx.clearRect(0, 0, S, S);
  mctx.fillStyle = '#0d1b14';
  mctx.fillRect(0, 0, S, S);
  if (miniBase) {
    for (let y = 0; y < 16; y++) for (let x = 0; x < 16; x++) {
      mctx.fillStyle = miniBase[y * 16 + x];
      mctx.fillRect(x * K, y * K, K, K);
    }
  }
  for (let y = 0; y < 16; y++) for (let x = 0; x < 16; x++) {
    const v = density[y * 16 + x];
    if (!v) continue;
    mctx.globalAlpha = Math.min(0.85, 0.2 + v / 12);
    mctx.fillStyle = heatColor(v);
    mctx.fillRect(x * K, y * K, K, K);
  }
  mctx.globalAlpha = 1;
  mctx.strokeStyle = 'rgba(255,247,230,.08)';
  mctx.lineWidth = 1;
  for (let i = 1; i < 16; i++) {
    mctx.beginPath(); mctx.moveTo(i * K, 0); mctx.lineTo(i * K, S); mctx.stroke();
    mctx.beginPath(); mctx.moveTo(0, i * K); mctx.lineTo(S, i * K); mctx.stroke();
  }
  // Trash King hideouts
  if (landmarks) for (const h of landmarks.hideouts) {
    mctx.fillStyle = '#ff5f8a';
    mctx.fillRect((h.x / WORLD) * S - 2, (h.y / WORLD) * S - 2, 4, 4);
  }
  // Pizza Truck beacon
  if (hotspot.has) {
    const hx = (hotspot.x / WORLD) * S, hy = (hotspot.y / WORLD) * S;
    const pulse = (Math.sin(t * 3.4) + 1) / 2;
    mctx.strokeStyle = `rgba(255,201,74,${0.9 - pulse * 0.6})`;
    mctx.lineWidth = 2;
    mctx.beginPath(); mctx.arc(hx, hy, 4 + pulse * 8, 0, TAU); mctx.stroke();
    mctx.fillStyle = '#ffc94a';
    mctx.beginPath(); mctx.arc(hx, hy, 3, 0, TAU); mctx.fill();
  }
  // self
  const mx = (me.rx / WORLD) * S, my = (me.ry / WORLD) * S;
  mctx.fillStyle = '#fff';
  mctx.beginPath(); mctx.arc(mx, my, 4, 0, TAU); mctx.fill();
  mctx.fillStyle = '#a7e85f';
  mctx.beginPath(); mctx.arc(mx, my, 2.6, 0, TAU); mctx.fill();
  mctx.strokeStyle = 'rgba(0,0,0,.4)';
  mctx.lineWidth = 1;
  mctx.strokeRect(0.5, 0.5, S - 1, S - 1);
}

// ------------------------------------------------------------- off screen
function drawHotArrow(t) {
  if (!hotspot.has) return;
  const pad = 70;
  const x = sx(hotspot.x), y = sy(hotspot.y);
  if (x > pad && x < W - pad && y > pad && y < H - pad) return;
  const cxp = W / 2, cyp = H / 2;
  const ang = Math.atan2(y - cyp, x - cxp);
  const cos = Math.cos(ang), sin = Math.sin(ang);
  const rx = Math.min(Math.abs((W / 2 - pad) / (cos || 1e-6)), Math.abs((H / 2 - pad) / (sin || 1e-6)));
  const px = cxp + cos * rx, py = cyp + sin * rx;
  const d = dist(hotspot.x, hotspot.y, me.rx, me.ry);
  ctx.save();
  ctx.translate(px, py);
  ctx.rotate(ang);
  ctx.fillStyle = 'rgba(255,201,74,.95)';
  ctx.strokeStyle = '#1c261f';
  ctx.lineWidth = 2;
  ctx.beginPath(); ctx.moveTo(16, 0); ctx.lineTo(-8, -10); ctx.lineTo(-3, 0); ctx.lineTo(-8, 10); ctx.closePath();
  ctx.fill(); ctx.stroke();
  ctx.restore();
  ctx.save();
  ctx.font = `900 11px ${FONT}`;
  ctx.textAlign = 'center';
  ctx.fillStyle = 'rgba(12,24,16,.8)';
  const label = `Pizza ${Math.round(d)}u`;
  const tw = ctx.measureText(label).width + 12;
  rr(ctx, px - tw / 2, py + 14, tw, 16, 8); ctx.fill();
  ctx.fillStyle = '#ffc94a';
  ctx.fillText(label, px, py + 26);
  ctx.restore();
}

// ---------------------------------------------------------------- HUD bits
function toast(html, cls = '', ms = 2800) {
  const box = $('#toasts');
  const el = document.createElement('div');
  el.className = 'toast ' + cls;
  el.innerHTML = html;
  box.appendChild(el);
  while (box.children.length > 4) box.firstChild.remove();
  setTimeout(() => { el.style.opacity = '0'; el.style.transition = 'opacity .3s'; setTimeout(() => el.remove(), 320); }, ms);
}
function lootToast(o, reward) {
  toast(`<b>${o.name}</b> ${reward ? `+${fmt(reward)}` : ''}`, o.tier);
}
function feedLine(name, text, mine) {
  const f = $('#feed');
  const d = document.createElement('div');
  d.className = 'msg' + (mine ? ' mine' : '');
  d.innerHTML = `<b>${esc(name)}</b> ${esc(text)}`;
  f.appendChild(d);
  while (f.children.length > 7) f.firstChild.remove();
}
function sys(html) {
  const f = $('#feed');
  const d = document.createElement('div');
  d.className = 'msg sys';
  d.innerHTML = html;
  f.appendChild(d);
  while (f.children.length > 7) f.firstChild.remove();
}
function renderLayers() {
  for (const b of document.querySelectorAll('#layerbar button')) {
    const l = +b.dataset.layer;
    b.classList.toggle('on', l === me.layer);
    b.classList.toggle('dim', me.id ? !((maskAt(me.rx, me.ry) >> l) & 1) : l !== 0);
    b.classList.toggle('locked', l > 1 && !((profile.unlocked >> l) & 1));
  }
}
let flashTimer = 0;
function flashLayerbar() {
  const el = $('#layerbar');
  el.style.transition = 'none';
  el.style.transform = 'translateX(3px)';
  setTimeout(() => { el.style.transition = 'transform .15s'; el.style.transform = ''; }, 60);
}
function updateHint() {
  let html = '', key = '';
  if (!me.id) { key = 'conn'; html = 'Connecting to the city…'; }
  else {
    const n = findNear();
    if (n) {
      if (n.kind === 'dumpster') { key = 'd' + n.id; html = '<kbd>E</kbd> pry the <b>Gold Dumpster</b>'; }
      else if (n.kind === 'hideout') { key = 'h' + n.id; html = '<kbd>E</kbd> shop at the <b>Trash King</b>'; }
      else { key = 'l' + n.id; html = `<kbd>E</kbd> take the <b>${LAYER_NAMES[n.id]}</b> layer`; }
    } else if (hotspot.has && dist(hotspot.x, hotspot.y, me.rx, me.ry) < 260) {
      key = 'truck'; html = 'The <b>Pizza Truck</b> is right here - pile in!';
    } else {
      key = 'idle'; html = '<kbd>WASD</kbd> roam · <kbd>Space</kbd> scavenge';
    }
  }
  if (key !== updateHint.last) {
    updateHint.last = key;
    const el = $('#hint');
    el.innerHTML = html;
    el.classList.toggle('hidden', !html);
  }
}

// ------------------------------------------------------------- join preview
function drawJoinPreview(t) {
  const cv = $('#join-raccoon');
  if (!cv || $('#join').classList.contains('hidden')) return;
  const g = cv.getContext('2d');
  g.clearRect(0, 0, cv.width, cv.height);
  const hat = Math.floor(t / 2.2) % 8;
  g.save();
  g.fillStyle = 'rgba(28,38,31,.1)';
  g.beginPath(); g.ellipse(120, 138, 52, 12, 0, 0, TAU); g.fill();
  g.restore();
  drawPanda(g, 120, 136, 1.75, 1, { hat, layer: 0, phase: 0.4, emote: hat === 5 ? 5 : 0 }, t, 1);
}

// ------------------------------------------------------------- main loop
let lastFrame = performance.now();
let miniTimer = 0;
let mmHot = '';
function frame(now) {
  requestAnimationFrame(frame);
  tick(now);
}
function tick(now) {
  const dt = Math.min(0.05, (now - lastFrame) / 1000);
  lastFrame = now;
  const t = now / 1000;

  // smooth the camera and every actor toward its authoritative position
  const ck = 1 - Math.exp(-dt * 6);
  cam.x += (me.rx - cam.x) * ck;
  cam.y += (me.ry - cam.y) * ck;
  clampCam();
  const mk = 1 - Math.exp(-dt * 16);
  me.rx += (me.x - me.rx) * mk;
  me.ry += (me.y - me.ry) * mk;
  if (dist(me.x, me.y, me.rx, me.ry) > 400) { me.rx = me.x; me.ry = me.y; }
  me.moving = !!(dir[0] || dir[1]);
  for (const e of ents.values()) {
    const k = 1 - Math.exp(-dt * 14);
    const px = e.rx, py = e.ry;
    e.rx += (e.x - e.rx) * k;
    e.ry += (e.y - e.ry) * k;
    if (dist(e.x, e.y, e.rx, e.ry) > 500) { e.rx = e.x; e.ry = e.y; }
    e.moving = Math.hypot(e.rx - px, e.ry - py) > 0.02;
    if (Math.abs(e.rx - px) > 0.01) e.face = e.rx < px ? -1 : 1;
  }
  if (now % 1000 < 20 && ents.size) {
    for (const [id, e] of ents) if (now - e.seen > 8000) ents.delete(id);
  }
  updateFx(dt, now);

  render(now, t);
  if (now > miniTimer) { miniTimer = now + 50; drawMinimap(t); }
  updateHint();
  if (now > flashTimer) { flashTimer = now + 250; renderLayers(); }
  if (hotspot.has) {
    const d = Math.round(dist(hotspot.x, hotspot.y, me.rx, me.ry));
    const text = d < 200 ? 'Pizza Truck: here!' : `Pizza Truck: ${d}u`;
    if (text !== mmHot) { mmHot = text; $('#mm-hot').textContent = text; }
  }
  if (dump.open) {
    if (!dump.waiting && !dump.done && !dump.pending && (dumpTick() > 300 || dumpTick() > dump.targets[dump.stage] + PRY_WINDOW)) dumpFail();
    else if (dump.pending && now - dump.pendingAt > 2500) closeDumpster();
    drawDumpsterWheel(now);
  }
  drawJoinPreview(t);
}
function render(now, t) {
  ctx.setTransform(DPR, 0, 0, DPR, 0, 0);
  ctx.clearRect(0, 0, W, H);
  ctx.fillStyle = '#0b1d16';
  ctx.fillRect(0, 0, W, H);
  drawTerrain(me.layer);
  drawDistrictLines();
  drawDecals();

  // props and actors share one y-sorted pass so the world overlaps right
  const items = [];
  if (landmarks) {
    for (const h of landmarks.hideouts) if (inView(h.x, h.y, 220)) items.push({ y: h.y, kind: 'hideout', o: h });
    for (let i = 0; i < landmarks.dumpsters.length; i++) {
      const d = landmarks.dumpsters[i];
      if ((d.layer === me.layer || (d.layer <= 1 && me.layer <= 1)) && inView(d.x, d.y, 120)) items.push({ y: d.y, kind: 'dumpster', o: d, i });
    }
  }
  if (hotspot.has && inView(hotspot.x, hotspot.y, 220)) items.push({ y: hotspot.y, kind: 'truck' });
  const actors = [];
  for (const e of ents.values()) {
    if (!entVisible(e) || !inView(e.rx, e.ry, 160)) continue;
    const dx = e.rx - me.rx, dy = e.ry - me.ry;
    actors.push({ y: e.ry, kind: 'ent', o: e, d2: dx * dx + dy * dy });
  }
  const fullActorLimit = 80;
  if (actors.length > fullActorLimit) {
    actors.sort((a, b) => a.d2 - b.d2);
    for (const sameLayer of [false, true]) {
      ctx.fillStyle = sameLayer ? '#ffbc82' : 'rgba(255,188,130,.45)';
      ctx.beginPath();
      for (let i = fullActorLimit; i < actors.length; i++) {
        const e = actors[i].o;
        if ((e.layer === me.layer) !== sameLayer) continue;
        const x = sx(e.rx), y = sy(e.ry);
        ctx.moveTo(x + 3, y);
        ctx.arc(x, y, 3, 0, TAU);
      }
      ctx.fill();
    }
    actors.length = fullActorLimit;
  }
  items.push(...actors);
  items.push({ y: me.ry, kind: 'me' });
  items.sort((a, b) => a.y - b.y);
  for (const it of items) {
    if (it.kind === 'hideout') drawHideout(it.o, t);
    else if (it.kind === 'dumpster') drawDumpster(it.o, it.i, t);
    else if (it.kind === 'truck') drawTruck(t);
    else if (it.kind === 'ent') drawActor(it.o, false, t);

    else drawActor(me, true, t);
  }
  drawSplats(now);
  drawParts();

  for (const { o } of actors) drawActorLabel(o, false);
  drawActorLabel(me, true);
  drawFloats(now);
  drawHotArrow(t);

  // layer mood: sewers get a lantern vignette, rooftops a little height haze
  if (me.layer === 2) {
    const px = sx(me.rx), py = sy(me.ry);
    const gr = ctx.createRadialGradient(px, py, 60, px, py, Math.max(W, H) * 0.72);
    gr.addColorStop(0, 'rgba(8,10,14,0)');
    gr.addColorStop(1, 'rgba(4,6,9,.66)');
    ctx.fillStyle = gr;
    ctx.fillRect(0, 0, W, H);
  } else if (me.layer === 3) {
    const gr = ctx.createLinearGradient(0, 0, 0, H);
    gr.addColorStop(0, 'rgba(150,190,220,.08)');
    gr.addColorStop(1, 'rgba(10,20,16,.18)');
    ctx.fillStyle = gr;
    ctx.fillRect(0, 0, W, H);
  }
}
function entVisible(a) {
  if (a.noPos) return false;
  const sameLayer = (a.layer | 0) === me.layer;
  return sameLayer || (me.layer <= 1 && (a.layer | 0) <= 1);
}
function drawActor(a, isMe, t) {
  if (!isMe && !entVisible(a)) return;
  const x = sx(a.rx), y = sy(a.ry);
  if (x < -160 || x > W + 160 || y < -180 || y > H + 140) return;
  const sameLayer = (a.layer | 0) === me.layer;
  const alpha = isMe ? 1 : sameLayer ? 1 : 0.45;
  drawPanda(ctx, x, y, cam.zoom, a.face || 1, a, t, alpha);
}

// -------------------------------------------------------------------- boot
function boot() {
  resize();
  const city = generateCity(1);
  map = { cells: city.cells, free: city.free, hot: city.hot };
  landmarks = { hideouts: city.hideouts, dumpsters: city.dumpsters };
  buildMiniBase();
  setMuted(audio.muted);
  for (const ev of ['pointerdown', 'keydown']) window.addEventListener(ev, initAudio, { once: true });
  window.addEventListener('pointerdown', () => { if (audio.ctx && audio.ctx.state === 'suspended') audio.ctx.resume(); });
  requestAnimationFrame(frame);
  loadTerrain();
  setStatus('connecting');
}
boot();

// Debug handle for automated play-testing, like the reference client's.
window.__tp = {
  me, ents, profile, hotspot, cam, dump, HATS, OUTCOMES,
  density: () => density, map: () => map, landmarks: () => landmarks,
  generateCity, Writer, Reader, feed, switchLayer, startDumpster, tick,
  openShop, hideModal, closeDumpster,
};
})();
