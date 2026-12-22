// ccdash hub portal — vanilla JS SPA. Routes (hash):
//   #/                      device list
//   #/d/<dev>               one device: approvals, sessions, new session
//   #/d/<dev>/s/<session>   a session: live terminal if hosted, else transcript + resume
//   #/d/<dev>/p/<ptyKey>    a fresh spawn's terminal (before discovery names it)
//   #/intake?url=…          quick request: a page (URL, screenshot) becomes a new session
"use strict";

const $ = (sel, el = document) => el.querySelector(sel);
const view = $("#view");
const enc = new TextEncoder();
let cleanup = []; // run on every route change (timers, sockets, terminals)
let me = null;

// ---------- helpers ----------

// The static shell in index.html is written in Japanese; translate its
// labels once, before anything else is drawn into it.
for (const el of document.querySelectorAll("#top [title], #top [aria-label], #tabbar, #taskstoggle")) {
  for (const a of ["title", "aria-label"]) if (el.hasAttribute(a)) el.setAttribute(a, T(el.getAttribute(a)));
}
for (const el of document.querySelectorAll("#tabbar span:not(.ti), #taskstoggle span, #gridlink, #orchlink")) {
  for (const n of el.childNodes) if (n.nodeType === Node.TEXT_NODE && n.textContent.trim()) n.textContent = T(n.textContent.trim());
}

function h(tag, attrs = {}, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "html") el.innerHTML = v; // only ever used with constant strings
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const kid of kids.flat()) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

function toast(msg, ms = 2500) {
  const t = $("#toast");
  t.textContent = msg;
  t.hidden = false;
  clearTimeout(toast._t);
  toast._t = setTimeout(() => (t.hidden = true), ms);
}

function rel(ts) {
  if (!ts) return "";
  const d = (Date.now() - new Date(ts).getTime()) / 1000;
  if (d < 60) return T("今");
  if (d < 3600) return T("{0}分前", Math.floor(d / 60));
  if (d < 86400) return T("{0}時間前", Math.floor(d / 3600));
  return T("{0}日前", Math.floor(d / 86400));
}

function shortPath(p, home) {
  if (!p) return "";
  if (home && (p === home || p.startsWith(home + "/"))) return "~" + p.slice(home.length);
  return p;
}

function base(p) {
  return (p || "").replace(/\/+$/, "").split("/").pop() || p;
}

class HTTPError extends Error {
  constructor(status, msg) { super(msg); this.status = status; }
}

let loggingIn = false;

// startLogin goes to the hub's login, but only while someone looks at the
// page. A poll in a background tab (or the installed app left in the
// background) used to start it at once, and the provider's login page then
// sat there for hours; finishing it later failed on Cloudflare Access with
// "Current authentication token is expired.". Wait for the page to be
// shown, so every login starts fresh in front of the user.
function startLogin() {
  const go = () => {
    try { sessionStorage.setItem("ccdash.next", location.hash); } catch {}
    location.href = "/auth/login?next=" + encodeURIComponent("/" + location.search); // the query carries the View
  };
  if (document.visibilityState !== "hidden") { go(); return; }
  const onShow = () => {
    if (document.visibilityState === "hidden") return;
    document.removeEventListener("visibilitychange", onShow);
    go();
  };
  document.addEventListener("visibilitychange", onShow);
}

// logoutDialog: log this browser out, or end every other login (a lost
// phone or laptop) and stay logged in here.
function logoutDialog(ev) {
  ev.preventDefault();
  dialog((body, close) => body.append(
    h("h1", {}, T("ログアウト")),
    h("p", {}, T("端末をなくしたときは「ほかの端末をすべてログアウト」で、このブラウザ以外のログイン（スマホのアプリも）を無効にできます。")),
    h("div", { class: "actions" },
      h("button", { type: "button", class: "btn danger", onclick: async () => {
        if (!confirm(T("このブラウザ以外のログインをすべて無効にしますか？"))) return;
        try {
          await api("/api/logout-others", { method: "POST" });
          close(); toast(T("ほかの端末をログアウトしました"));
        } catch (e) { toast(e.message || String(e)); }
      } }, T("ほかの端末をすべてログアウト")),
      h("button", { type: "button", class: "btn", onclick: () => { location.href = "/auth/logout"; } }, T("このブラウザからログアウト")),
      h("button", { class: "btn primary" }, T("閉じる")))));
}

async function api(path, opts = {}) {
  const init = { credentials: "same-origin", ...opts, headers: { ...(opts.headers || {}) } };
  if (opts.json !== undefined) {
    init.body = JSON.stringify(opts.json);
    init.headers["Content-Type"] = "application/json";
    delete init.json;
  }
  const r = await fetch(path, init);
  if (r.status === 401) {
    // Several polls hit the expired session at once; start one login.
    if (!loggingIn) {
      loggingIn = true;
      startLogin();
    }
    throw new HTTPError(401, "login required");
  }
  if (!r.ok) throw new HTTPError(r.status, (await r.text()).trim() || r.statusText);
  if (r.status === 204) return null;
  const ct = r.headers.get("Content-Type") || "";
  return ct.includes("json") ? r.json() : r.text();
}

const dev = (id) => ({
  get: (p) => api(`/api/d/${id}${p}`),
  post: (p, json) => api(`/api/d/${id}${p}`, { method: "POST", json: json ?? {} }),
  put: (p, json) => api(`/api/d/${id}${p}`, { method: "PUT", json: json ?? {} }),
  del: (p) => api(`/api/d/${id}${p}`, { method: "DELETE" }),
});

function every(ms, fn, bucket = cleanup) {
  let stopped = false, timer;
  const loop = async () => {
    try { await fn(); } catch (e) { if (e.status !== 401) console.warn(e); }
    if (!stopped) timer = setTimeout(loop, ms);
  };
  loop();
  bucket.push(() => { stopped = true; clearTimeout(timer); });
}

// Polling re-renders replace DOM nodes, which drops a text selection the
// operator is making for copy. deferWhileSelecting holds one render of el
// while a selection lives inside it and runs fn once it's cleared.
const selHolds = new Map(); // element → deferred render
const selectingIn = (el) => {
  const sel = getSelection();
  return !!sel && !sel.isCollapsed && sel.rangeCount > 0 && el.contains(sel.getRangeAt(0).commonAncestorContainer);
};
document.addEventListener("selectionchange", () => {
  for (const [el, fn] of selHolds) {
    if (!el.isConnected) { selHolds.delete(el); continue; }
    if (!selectingIn(el)) { selHolds.delete(el); fn(); }
  }
});
function deferWhileSelecting(el, fn) {
  if (!selectingIn(el)) return false;
  selHolds.set(el, fn);
  return true;
}

// crumbs sets the header: breadcrumbs on a wide screen; on a phone a
// native-style bar — a back chevron to the parent crumb and the page title.
function crumbs(...parts) {
  const nav = $("#crumbs");
  nav.replaceChildren();
  // The local portal (ccdash web) has no device list to go back to.
  if (me?.local && parts[0]?.text === T("端末")) parts[0] = { ...parts[0], text: T("ホーム") };
  parts.forEach((p, i) => {
    if (i) nav.append(" / ");
    nav.append(p.href ? h("a", { href: p.href }, p.text) : h("span", {}, p.text));
  });
  const last = parts[parts.length - 1], parent = parts[parts.length - 2];
  $("#navtitle").textContent = last?.text || "";
  const back = $("#navback");
  back.hidden = !parent?.href;
  if (parent?.href) back.href = parent.href;
}

// ---------- app shell (phone) ----------

// haptic: a short tick on Android for actions that change something.
function haptic(ms = 8) { try { navigator.vibrate?.(ms); } catch {} }

// paintShell marks the current tab in the bottom bar and hides the bar in
// detail views (a chat, a terminal, a diff), like a native app's push.
function paintShell(parts) {
  const detail = (parts[0] === "d" && (parts[2] === "s" || parts[2] === "p")) || (parts[0] === "o" && !!parts[2]);
  document.body.classList.toggle("detail", detail);
  const tab = parts[0] === "o" ? "orch" : parts[0] === "grid" ? "grid" : parts[0] === "tasks" ? "tasks" : parts[0] === "inbox" ? "inbox" : parts[0] === "d" || parts[0] === "s" ? "sessions" : "home";
  for (const a of document.querySelectorAll("#tabbar a")) a.classList.toggle("on", a.dataset.tab === tab);
}

// Page transitions: a push slides the new page in from the right, a pop
// slides back (View Transitions API; phones only, and not after a swipe
// back, which already animated).
let skipTransition = false;
const hashDepth = (hh) => hh.replace(/^#\/?/, "").split("/").filter(Boolean).length;
let lastDepth = hashDepth(location.hash || "#/");
function navigate() {
  const depth = hashDepth(location.hash || "#/");
  const dir = depth > lastDepth ? "push" : depth < lastDepth ? "pop" : "swap";
  lastDepth = depth;
  const animate = document.startViewTransition && !skipTransition && !wideQuery.matches &&
    !matchMedia("(prefers-reduced-motion: reduce)").matches && dir !== "swap";
  skipTransition = false;
  if (!animate) return route();
  document.documentElement.dataset.nav = dir;
  const t = document.startViewTransition(() => route());
  t.finished.finally(() => delete document.documentElement.dataset.nav);
}

// autoFocus focuses el only where a keyboard is at hand (a fine pointer
// that can hover: desktops). On phones, focusing an input on its own pops
// the on-screen keyboard over the page; let the user tap when they mean to
// type.
function autoFocus(el) {
  if (el && matchMedia("(hover: hover) and (pointer: fine)").matches) el.focus();
}

// Drafts: what was typed into a session's composer but not sent, kept per
// device + session (localStorage, so it also survives a reload) until it
// is sent. Switching sessions mid-sentence no longer loses it.
const draftKey = (id, ref) => `ccdash.draft.${id}.${ref}`;
function loadDraft(id, ref) { try { return localStorage.getItem(draftKey(id, ref)) || ""; } catch { return ""; } }
function saveDraft(id, ref, text) {
  try { text ? localStorage.setItem(draftKey(id, ref), text) : localStorage.removeItem(draftKey(id, ref)); } catch {}
}

function dialog(build) {
  const dlg = $("#dlg"), body = $("#dlg-body");
  body.replaceChildren();
  dlg.style.transform = "";
  // Dialogs build with `cond ? el : null`; DOM append would print "null".
  const append = Element.prototype.append.bind(body);
  body.append = (...kids) => append(...kids.flat().filter((k) => k != null && k !== false));
  build(body, () => dlg.close());
  dlg.showModal();
  return dlg;
}

// On a phone the dialog is a bottom sheet (app.css): tap outside or drag
// the grabber down to dismiss it.
function installSheet() {
  const dlg = $("#dlg"), grab = dlg.querySelector(".sheet-grab");
  dlg.addEventListener("click", (e) => { if (e.target === dlg) dlg.close(); });
  let y0 = null, dy = 0;
  grab.addEventListener("pointerdown", (e) => { y0 = e.clientY; dy = 0; grab.setPointerCapture(e.pointerId); dlg.style.transition = "none"; });
  grab.addEventListener("pointermove", (e) => {
    if (y0 == null) return;
    dy = Math.max(0, e.clientY - y0);
    dlg.style.transform = `translateY(${dy}px)`;
  });
  const end = () => {
    if (y0 == null) return;
    y0 = null;
    dlg.style.transition = "";
    if (dy > 90) dlg.close();
    dlg.style.transform = "";
  };
  grab.addEventListener("pointerup", end);
  grab.addEventListener("pointercancel", end);
}

async function copy(text) {
  try { await navigator.clipboard.writeText(text); toast(T("コピーしました")); }
  catch { toast(T("コピーできませんでした（手動で選択してください）")); }
}

// ---------- icons ----------
// Stroke icons drawn after Lucide (ISC). docs/design.md: icons come from
// here, never emoji. icon(name) is an inline SVG sized 1em in currentColor.
const ICONS = {
  key: '<path d="M2.586 17.414A2 2 0 0 0 2 18.828V21a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.172a2 2 0 0 0 1.414-.586l.814-.814a6.5 6.5 0 1 0-4-4z"/><circle cx="16.5" cy="7.5" r=".5" fill="currentColor"/>',
  bell: '<path d="M10.268 21a2 2 0 0 0 3.464 0"/><path d="M3.262 15.326A1 1 0 0 0 4 17h16a1 1 0 0 0 .74-1.673C19.41 13.956 18 12.499 18 8A6 6 0 0 0 6 8c0 4.499-1.411 5.956-2.738 7.326"/>',
  "bell-off": '<path d="M10.268 21a2 2 0 0 0 3.464 0"/><path d="M17 17H4a1 1 0 0 1-.74-1.673C4.59 13.956 6 12.499 6 8a6 6 0 0 1 .258-1.742"/><path d="m2 2 20 20"/><path d="M8.668 3.01A6 6 0 0 1 18 8c0 2.687.77 4.653 1.707 6.05"/>',
  sparkles: '<path d="M9.937 15.5A2 2 0 0 0 8.5 14.063l-6.135-1.582a.5.5 0 0 1 0-.962L8.5 9.936A2 2 0 0 0 9.937 8.5l1.582-6.135a.5.5 0 0 1 .963 0L14.063 8.5A2 2 0 0 0 15.5 9.937l6.135 1.581a.5.5 0 0 1 0 .964L15.5 14.063a2 2 0 0 0-1.437 1.437l-1.582 6.135a.5.5 0 0 1-.963 0z"/>',
  clock: '<circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/>',
  pin: '<path d="M12 17v5"/><path d="M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V7a1 1 0 0 1 1-1 2 2 0 0 0 0-4H8a2 2 0 0 0 0 4 1 1 0 0 1 1 1z"/>',
  grid: '<rect width="7" height="7" x="3" y="3" rx="1"/><rect width="7" height="7" x="14" y="3" rx="1"/><rect width="7" height="7" x="14" y="14" rx="1"/><rect width="7" height="7" x="3" y="14" rx="1"/>',
  folder: '<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>',
  mic: '<path d="M12 19v3"/><path d="M19 10v2a7 7 0 0 1-14 0v-2"/><rect x="9" y="2" width="6" height="13" rx="3"/>',
  plus: '<path d="M5 12h14"/><path d="M12 5v14"/>',
  image: '<rect width="18" height="18" x="3" y="3" rx="2"/><circle cx="9" cy="9" r="2"/><path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/>',
  more: '<circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/><circle cx="5" cy="12" r="1"/>',
  restart: '<path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/>',
  open: '<path d="M7 7h10v10"/><path d="M7 17 17 7"/>',
  x: '<path d="M18 6 6 18"/><path d="m6 6 12 12"/>',
  check: '<path d="M20 6 9 17l-5-5"/>',
  stop: '<rect width="12" height="12" x="6" y="6" rx="1.5" fill="currentColor"/>',
  play: '<path d="M6 4.5v15a1 1 0 0 0 1.5.86l12.5-7.5a1 1 0 0 0 0-1.72L7.5 3.64A1 1 0 0 0 6 4.5z" fill="currentColor"/>',
  edit: '<path d="M21.174 6.812a1 1 0 0 0-3.986-3.987L3.842 16.174a2 2 0 0 0-.5.83l-1.321 4.352a.5.5 0 0 0 .623.622l4.353-1.32a2 2 0 0 0 .83-.497z"/>',
  shuffle: '<path d="m18 14 4 4-4 4"/><path d="m18 2 4 4-4 4"/><path d="M2 18h1.973a4 4 0 0 0 3.3-1.7l5.454-7.6a4 4 0 0 1 3.3-1.7H22"/><path d="M2 6h1.972a4 4 0 0 1 3.6 2.2"/><path d="M22 18h-6.041a4 4 0 0 1-3.3-1.8l-.359-.45"/>',
  up: '<path d="m18 15-6-6-6 6"/>',
  down: '<path d="m6 9 6 6 6-6"/>',
  back: '<path d="m12 19-7-7 7-7"/><path d="M19 12H5"/>',
  terminal: '<path d="m4 17 6-6-6-6"/><path d="M12 19h8"/>',
  home: '<path d="M15 21v-8a1 1 0 0 0-1-1h-4a1 1 0 0 0-1 1v8"/><path d="M3 10a2 2 0 0 1 .709-1.528l7-5.999a2 2 0 0 1 2.582 0l7 5.999A2 2 0 0 1 21 10v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  list: '<path d="M3 12h.01"/><path d="M3 18h.01"/><path d="M3 6h.01"/><path d="M8 12h13"/><path d="M8 18h13"/><path d="M8 6h13"/>',
  chevron: '<path d="m15 18-6-6 6-6"/>',
  settings: '<path d="M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z"/><circle cx="12" cy="12" r="3"/>',
  clip: '<path d="m16 6-8.414 8.586a2 2 0 0 0 2.829 2.829l8.414-8.586a4 4 0 1 0-5.657-5.657l-8.379 8.551a6 6 0 1 0 8.485 8.485l8.379-8.551"/>',
  file: '<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/>',
  search: '<path d="m21 21-4.34-4.34"/><circle cx="11" cy="11" r="8"/>',
  tasks: '<path d="M13 5h8"/><path d="M13 12h8"/><path d="M13 19h8"/><path d="m3 17 2 2 4-4"/><path d="m3 7 2 2 4-4"/>',
  sidebar: '<rect width="18" height="18" x="3" y="3" rx="2"/><path d="M15 3v18"/>',
  expand: '<path d="M15 3h6v6"/><path d="M9 21H3v-6"/><path d="M21 3l-7 7"/><path d="M3 21l7-7"/>',
  eye: '<path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0"/><circle cx="12" cy="12" r="3"/>',
  child: '<path d="m15 10 5 5-5 5"/><path d="M4 4v7a4 4 0 0 0 4 4h12"/>',
  tree: '<path d="M21 12h-8"/><path d="M21 6H8"/><path d="M21 18h-8"/><path d="M3 6v4c0 1.1.9 2 2 2h3"/><path d="M3 10v6c0 1.1.9 2 2 2h3"/>',
  inbox: '<path d="M22 12h-6l-2 3h-4l-2-3H2"/><path d="M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/>',
  note: '<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M16 13H8"/><path d="M16 17H8"/><path d="M10 9H8"/>',
  download: '<path d="M12 15V3"/><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><path d="m7 10 5 5 5-5"/>',
};
function icon(name) {
  const el = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  el.setAttribute("viewBox", "0 0 24 24");
  el.setAttribute("class", "ic");
  el.setAttribute("aria-hidden", "true");
  el.innerHTML = ICONS[name] || "";
  return el;
}

const deviceCache = new Map(); // id → device row, for crumbs

// ---------- router ----------

// mainMount is where a page renders: the whole view, or — on a wide screen
// inside a device — the right pane next to the session list (TUI-style).
let mainMount = view;
let split = null; // { dev, left, right, cleanup }
const wideQuery = matchMedia("(min-width: 1024px)");

function closeSplit() {
  if (!split) return;
  split.cleanup.forEach((f) => { try { f(); } catch {} });
  split = null;
}

function openSplit() {
  const id = hostFilter !== ALL_HOSTS ? hostFilter : lastHost();
  closeSplit();
  view.replaceChildren();
  const left = h("div", { class: "split-list" });
  const right = h("div", { class: "split-main" });
  const handle = h("div", { class: "split-handle", title: T("ドラッグで幅を変更（ダブルクリックで初期値、← → キーでも調整）"), tabindex: "0", role: "separator", "aria-orientation": "vertical" });
  const box = h("div", { class: "split" }, left, handle, right);
  // Width of the list in percent: what the operator dragged to, else the
  // device's own TUI pane_ratio (the list's share of list + work, as the
  // TUI draws it beside the task pane or without it), else 34.
  let w = 34, saved = null, fallback = 34;
  try { saved = +localStorage.getItem("ccdash.listWidth") || null; } catch {}
  const setW = (v) => { w = Math.min(75, Math.max(15, v)); box.style.setProperty("--list-w", w + "%"); handle.setAttribute("aria-valuenow", String(Math.round(w))); };
  const save = () => { try { localStorage.setItem("ccdash.listWidth", String(Math.round(w))); } catch {} };
  setW(saved || fallback);
  // Read it even with a stored width: a double-click goes back to it.
  if (id) paneRatio(id).then((r) => { if (r) { fallback = r.listShare; if (!saved) setW(fallback); } });
  handle.addEventListener("pointerdown", (e) => {
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    box.classList.add("dragging");
    const rect = box.getBoundingClientRect();
    const move = (ev) => setW(((ev.clientX - rect.left) / rect.width) * 100);
    const up = () => {
      box.classList.remove("dragging");
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", up);
      handle.removeEventListener("pointercancel", up);
      // Keep what is shown: the CSS minimums (list 280px, chat 360px) may
      // have stopped the drag short of the pointer.
      setW((left.getBoundingClientRect().width / box.getBoundingClientRect().width) * 100);
      saved = w;
      save();
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", up);
    handle.addEventListener("pointercancel", up);
  });
  handle.addEventListener("dblclick", () => {
    saved = null;
    try { localStorage.removeItem("ccdash.listWidth"); } catch {}
    setW(fallback);
  });
  handle.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    setW(w + (e.key === "ArrowLeft" ? -2 : 2));
    saved = w;
    save();
  });
  view.append(box);
  split = { filter: hostFilter, left, right, cleanup: [] };
  devicePage({ mount: left, bucket: split.cleanup, compact: true });
}

// parsePaneRatio mirrors settings.ParsePaneRatio: "list:work:tasks", any
// positive numbers, scaled to 100 with every column ≥ 10% (the work pane
// takes the rounding). listShare is the list's percent of list + work.
function parsePaneRatio(v) {
  const f = String(v ?? "").split(/[:/ ,]+/).filter(Boolean);
  if (f.length !== 3 || !f.every((x) => /^\d+$/.test(x) && +x > 0)) return null;
  const sum = f.reduce((a, x) => a + +x, 0);
  const n = f.map((x) => Math.max(Math.floor((+x * 100) / sum), 10));
  n[1] += 100 - n[0] - n[1] - n[2];
  if (n[1] < 10) return null;
  return { list: n[0], work: n[1], tasks: n[2], listShare: Math.floor((n[0] * 100) / Math.max(1, n[0] + n[1])) };
}

// paneRatio reads a device's pane_ratio (the TUI's column widths) from its
// settings view; a minute's memo keeps route changes cheap.
const ratioMemo = new Map(); // device id → { at, p }
function paneRatio(id) {
  const m = ratioMemo.get(id);
  if (m && Date.now() - m.at < 60000) return m.p;
  const p = dev(id).get("/hub/settings")
    .then((rows) => parsePaneRatio(rows?.find?.((r) => r.key === "pane_ratio")?.value))
    .catch(() => null);
  ratioMemo.set(id, { at: Date.now(), p });
  return p;
}

let beforeGrid = "#/";

function route() {
  // #/login/<device> (the login push): the sign-in dialog over the home page.
  const lm = /^#\/login\/([^/]+)$/.exec(location.hash);
  if (lm) {
    history.replaceState(null, "", "#/");
    setTimeout(() => loginDialog(decodeURIComponent(lm[1])), 0);
  }
  // #/go/<dev>/<sid> (a notification, a <hub>/s/<id> link): the chat on
  // the page this browser shows chats on (sessionLinkHash).
  const gm = /^#\/go\/([^/]+)\/([^/?]+)\/?$/.exec(location.hash);
  if (gm) {
    const d = decodeURIComponent(gm[1]), s = decodeURIComponent(gm[2]);
    history.replaceState(history.state, "", sessionLinkHash(d, s, "", sessionHome));
    noteOutsideView(d, s);
  }
  cleanup.forEach((f) => { try { f(); } catch {} });
  cleanup = [];
  const parts = location.hash.replace(/^#\/?/, "").split("/").map(decodeURIComponent);
  noteSessionHome(parts[0]);
  paintShell(parts);
  if (parts[0] !== "o") closeOrchSplit();
  // The header's グリッド is a toggle: on the grid it leads back to where
  // you were before opening it.
  $("#orchlink")?.classList.toggle("on", parts[0] === "o");
  const gl = $("#gridlink");
  if (parts[0] === "grid") {
    gl.classList.add("on");
    gl.href = beforeGrid;
    gl.title = T("グリッド表示をやめる");
  } else {
    beforeGrid = location.hash || "#/";
    gl.classList.remove("on");
    gl.href = "#/grid";
    gl.title = T("セッションをまとめて表示（グリッド）");
  }
  const inDevice = parts[0] === "d" && parts[1];
  // #/s is the session list of every host; #/d/<host> is the same list
  // narrowed to that host (the filter sticks until changed).
  const inList = parts[0] === "s" || (inDevice && !parts[2]);
  if (inList) {
    setHostFilter(inDevice ? parts[1] : savedHostFilter(), false);
    listHash = location.hash;
  }
  paintTaskScope();
  if (parts[0] === "o") { paintListFold(); return orchRoute(parts); }
  if ((inDevice || parts[0] === "s") && wideQuery.matches) {
    if (!split || split.filter !== hostFilter) openSplit();
    paintListFold();
    split.right.replaceChildren();
    mainMount = split.right;
    split.left.querySelectorAll(".item.selected").forEach((e) => e.classList.remove("selected"));
    if (parts[2] === "s" && parts[3]) {
      split.left.querySelector(`.item[data-dev="${CSS.escape(parts[1])}"][data-sid="${CSS.escape(parts[3])}"]`)?.classList.add("selected");
      if (parts[4] === "diff") return diffPage(parts[1], parts[3]);
      return sessionPage(parts[1], parts[3], parts[4]);
    }
    if (parts[2] === "p" && parts[3]) return spawnPage(parts[1], parts[3], parts[4]);
    crumbs({ text: T("ホーム"), href: "#/" }, { text: T("セッション") });
    split.right.append(h("div", { class: "empty split-empty" }, T("左の一覧からセッションを選んでください")));
    return;
  }
  closeSplit();
  paintListFold();
  view.replaceChildren();
  mainMount = view;
  if (parts[0] === "grid") return gridPage();
  if (parts[0] === "tasks") return tasksPage(parts[1]);
  if (parts[0] === "inbox") return inboxPage();
  if (parts[0].split("?")[0] === "intake") return intakePage();
  if (parts[0] === "s") return devicePage();
  if (inDevice) {
    if (parts[2] === "s" && parts[3] && parts[4] === "diff") return diffPage(parts[1], parts[3]);
    if (parts[2] === "s" && parts[3]) return sessionPage(parts[1], parts[3], parts[4]);
    if (parts[2] === "p" && parts[3]) return spawnPage(parts[1], parts[3], parts[4]);
    return devicePage();
  }
  return devicesPage();
}

// ---------- swipe back ----------

// parentHash is where "back" leads from the current view: diff → its chat,
// a session or spawn → the device, a device → the board, the grid → where
// it was opened from. "" on the board.
function parentHash() {
  const parts = location.hash.replace(/^#\/?/, "").split("/").filter(Boolean);
  if (parts[0] === "grid") return beforeGrid || "#/";
  if (parts[0] === "s" || parts[0] === "inbox") return "#/";
  if (parts[0] === "o") return parts[2] ? "#/o" : "#/";
  if (parts[0] !== "d" || !parts[1]) return "";
  const dev = `#/d/${parts[1]}`;
  if (parts[2] === "s" && parts[3] && parts[4] === "diff") return `${dev}/s/${parts[3]}`;
  if (parts[2]) return listHash;
  return "#/";
}

// hashTrail mirrors this tab's in-app history so going back can use
// history.back() (keeping the browser's own back / forward consistent)
// when the previous entry is the parent.
const hashTrail = [location.hash || "#/"];
function noteHash() {
  const cur = location.hash || "#/";
  if (hashTrail[hashTrail.length - 2] === cur) hashTrail.pop();
  else if (hashTrail[hashTrail.length - 1] !== cur) hashTrail.push(cur);
}
function goBack() {
  const parent = parentHash();
  if (!parent) return;
  if (hashTrail[hashTrail.length - 2] === parent) history.back();
  else location.replace(parent);
}

// Swipe right to go back, like a native app: the page follows the finger
// and lets go past a third of the width (or a quick flick). Touch screens
// in the single-column layout only. Swipes that start in something that
// scrolls sideways or takes input are left alone, and outside an installed
// app the left edge belongs to the browser's own back gesture.
function blocksSwipe(el) {
  for (let n = el; n && n !== document.body; n = n.parentElement) {
    if (n.matches?.("input, textarea, select, dialog, .xterm, .tabs, pre, .grid")) return true;
    const ox = getComputedStyle(n).overflowX;
    if ((ox === "auto" || ox === "scroll") && n.scrollWidth > n.clientWidth + 2) return true;
  }
  return false;
}
function installSwipeBack() {
  if (!matchMedia("(pointer: coarse)").matches) return;
  const standalone = matchMedia("(display-mode: standalone)").matches || navigator.standalone === true;
  let sx = 0, sy = 0, st = 0, dx = 0, state = "idle"; // idle | maybe | drag
  const reset = (animate) => {
    view.style.transition = animate ? "transform .2s ease-out" : "none";
    view.style.transform = "";
    view.classList.remove("swiping");
  };
  addEventListener("touchstart", (e) => {
    state = "idle";
    if (e.touches.length !== 1 || wideQuery.matches || $("#dlg").open || !parentHash()) return;
    const t = e.touches[0];
    if (!standalone && t.clientX < 24) return;
    if (blocksSwipe(e.target)) return;
    sx = t.clientX; sy = t.clientY; st = e.timeStamp; dx = 0; state = "maybe";
  }, { passive: true });
  addEventListener("touchmove", (e) => {
    if (state === "idle") return;
    const t = e.touches[0], mx = t.clientX - sx, my = t.clientY - sy;
    if (state === "maybe") {
      if (Math.abs(my) > 10 && Math.abs(my) >= Math.abs(mx)) { state = "idle"; return; }
      if (mx < 14 || mx < Math.abs(my) * 1.5) return;
      state = "drag";
      view.classList.add("swiping");
    }
    e.preventDefault(); // hold the page still vertically while dragging
    dx = Math.max(0, mx);
    view.style.transition = "none";
    view.style.transform = `translateX(${dx}px)`;
  }, { passive: false });
  const end = (e) => {
    if (state !== "drag") { state = "idle"; return; }
    state = "idle";
    const flick = dx > 40 && dx / Math.max(1, e.timeStamp - st) > 0.6;
    if (dx < innerWidth / 3 && !flick) return reset(true);
    view.style.transition = "transform .15s ease-out";
    view.style.transform = `translateX(${innerWidth}px)`;
    setTimeout(() => { reset(false); skipTransition = true; goBack(); }, 150);
  };
  addEventListener("touchend", end);
  addEventListener("touchcancel", () => { if (state === "drag") reset(true); state = "idle"; });
}

// ---------- devices ----------

// The board: every connected device's sessions that need the operator,
// are working, or finished unread — the first thing to look at.
const BOARD_COLS = [["needs_you", T("要対応")], ["working", T("作業中")], ["done", T("未確認")]];

// What a session declared it hands back at the end of its turn (ccdash mcp
// set_status; model.WaitLabel in Go). answer / action also make it
// needs_you, with "回答待ち: <note>" as the reason.
const WAIT_LABEL = { answer: T("回答待ち"), action: T("作業待ち"), report: T("報告"), background: T("自動で続行") };
const WAIT_LABEL_NEEDS = { answer: true, action: true };
function waitDeclared(s) {
  return !!s && !!WAIT_LABEL[s.wait] && s.status !== "active";
}
// waitChip: the declared status as a chip — filled for the two that wait on
// the operator (they ask for action), a quiet word for the rest.
function waitChip(s) {
  if (!waitDeclared(s)) return null;
  return h("span", { class: "chip wait " + s.wait, title: s.wait_note || "" }, WAIT_LABEL[s.wait]);
}

function boardCard(c) {
  const s = c.session;
  const declared = waitDeclared(s) && s.attention !== "needs_you" ? WAIT_LABEL[s.wait] + (s.wait_note ? ": " + s.wait_note : "") : "";
  const reason = s.attention === "needs_you" ? (tr(s.attention_reason) || T("要対応")) : declared || (s.attention === "done" ? T("完了") : T("作業中"));
  return h("a", { class: "card " + (s.attention || "working"), href: `#/d/${c.device_id}/s/${encodeURIComponent(s.session_id)}` },
    h("div", { class: "row" }, h("span", { class: "chip" }, c.device_name), h("span", { class: "grow" }), h("span", { class: "muted small" }, rel(s.last_seen))),
    h("div", { class: titleClass("card-title", s) }, (s.num ? sref(s, c.device_id) + " " : "") + sessionTitle(s)),
    h("div", { class: "card-reason" }, reason),
    s.attention ? null : beamEl());
}

function devicesPage() {
  crumbs({ text: T("ホーム") });
  const list = h("div", { class: "list" }, h("div", { class: "empty" }, T("読み込み中…")));
  const board = h("div", { class: "board" });
  const local = !!me?.local;
  const todo = h("div", { class: "task-body" });
  const todoHead = h("div", { class: "row todo-head" }, h("h2", { class: "grow" }, T("やること")),
    h("a", { class: "btn small", href: "#/tasks", onclick: (e) => { if (wideQuery.matches) { e.preventDefault(); setTaskPane(true); } } }, T("すべて")));
  view.append(h("div", { class: "page" },
    h("section", { class: "todo" }, todoHead, todo),
    // Sessions of every host are one list; the host is picked when one is
    // started (newSession), not before.
    h("div", { class: "row home-actions" },
      h("a", { class: "btn grow", href: "#/s" }, icon("list"), T("すべてのセッション")),
      h("button", { class: "btn primary", onclick: () => newSession("") }, icon("plus"), T("新規セッション"))),
    board,
    h("div", { class: "row" },
      h("h1", { class: "grow" }, local ? T("このマシン") : T("端末")),
      local ? null : h("button", { class: "btn primary", onclick: addDevice }, icon("plus"), T("端末を追加"))),
    local ? null : h("h2", {}, T("登録済み")),
    list,
    local ? null : h("p", { class: "muted small" },
      T("端末側で "), h("span", { class: "mono" }, "ccdash hub join"), T(" を実行すると、その端末の collector がこのハブへ接続します。端末にポートを開ける必要はありません。"))));

  taskList(todo, { only: "", buckets: ["today", "tomorrow"], compact: true });
  // Empty columns say what that means (docs/design.md: empty states guide).
  const BOARD_EMPTY = { needs_you: T("あなたを待っているセッションはありません"), working: T("作業中のセッションはありません"), done: T("未確認の完了はありません") };
  const paintBoard = () => {
    const cols = BOARD_COLS.map(([k, label]) => {
      const cards = (lastBoard?.[k] || []).filter(cardInView);
      return h("div", { class: "board-col " + k },
        h("div", { class: "board-head" }, label, h("span", { class: "count" }, cards.length),
          k === "needs_you" && cards.length ? h("a", { class: "btn small board-answer", href: "#/inbox" }, T("まとめて答える")) : null),
        ...(cards.length ? cards.slice(0, 30).map(boardCard) : [h("div", { class: "muted small board-empty" }, BOARD_EMPTY[k] || T("なし"))]));
    });
    board.replaceChildren(...cols);
  };
  every(4000, async () => { updateBadge(await api("/api/board")); paintBoard(); });
  onView(paintBoard);
  every(5000, async () => {
    const ds = await api("/api/devices");
    ds.forEach((d) => deviceCache.set(d.id, d));
    list.replaceChildren(...(ds.length ? ds.map(deviceRow) : [h("div", { class: "empty" }, local ? T("collector に接続しています…") : T("まだ端末がありません。「端末を追加」から登録してください。"))]));
  });
}

function deviceRow(d) {
  const local = !!me?.local;
  const sub = d.online
    ? (local ? T("collector に接続中{0}", d.version ? " · ccdash " + d.version : "") : T("{0} · ccdash {1} · {2}から接続", d.hostname || "", d.version || "?", rel(d.since)))
    : local ? T("collector に接続していません（再接続を待っています）") : T("オフライン{0}", d.last_seen ? T(" · 最終接続 ") + rel(d.last_seen) : T(" · 未接続"));
  return h("div", { class: "item", onclick: () => d.online ? (location.hash = `#/d/${d.id}`) : toast(T("この端末はオフラインです")) },
    h("span", { class: "dot" + (d.online ? " on" : "") }),
    d.letter ? h("span", { class: "num mono", title: T("このホストのセッション番号の頭文字（例: ") + d.letter + T("12）") }, d.letter) : null,
    h("div", { class: "grow" }, h("div", { class: "title" }, d.name), h("div", { class: "sub" }, sub)),
    d.peer_access ? h("span", { class: "chip", title: T("この端末の ccdash mcp から他の端末へアクセスできます") }, PEER_LABEL[d.peer_access]) : null,
    d.online ? updateChip(d) : null,
    d.online ? h("button", { class: "btn small icon", title: T("この端末の Claude Code にログインし直す"), "aria-label": T("この端末の Claude Code にログインし直す"),
      onclick: (e) => { e.stopPropagation(); loginDialog(d.id, d.name); } }, icon("key")) : null,
    local ? null : h("button", { class: "btn small", onclick: (e) => { e.stopPropagation(); deviceMenu(d); } }, T("管理")));
}

// ---- ccdash update (docs/decisions/0011-auto-update.md) ----
// The hub carries each device's version and update state (/api/devices →
// update): a chip on the device's row, and the Update button when a newer
// release is out. The collector downloads it itself (no Claude involved)
// and restarts once no hosted session is busy.
function updateChip(d) {
  const u = d.update;
  if (!u) return null; // an older collector: updated by hand once
  if (u.running) return h("span", { class: "chip" }, T("更新中…"));
  if (u.installed && u.restart_needed) return h("span", { class: "chip pend", title: T("入れ替えました。この collector は自分では再起動できないので、動かしている所から再起動してください。") }, T("再起動が要る（{0}）", u.installed));
  if (u.installed) return h("span", { class: "chip", title: T("作業中のセッションが終わり次第、再起動して新しい版にします。") }, T("再起動待ち（{0}）", u.installed));
  if (!u.available) return u.auto && u.auto !== "off" ? h("span", { class: "chip", title: T("毎晩 3〜5 時に新しい版を見て、自動で更新します（{0}）", u.auto) }, T("自動更新")) : null;
  return h("button", { class: "btn small primary", title: T("{0} → {1}", u.current, u.latest),
    onclick: (e) => { e.stopPropagation(); updateDialog(d); } }, T("更新 {0}", u.latest));
}

function updateDialog(d) {
  const u = d.update;
  dialog((body, close) => {
    const go = h("button", { class: "btn primary", type: "button" }, T("更新する"));
    go.addEventListener("click", async () => {
      go.disabled = true;
      try {
        await dev(d.id).post("/api/update", {});
        close();
        toast(T("{0} の ccdash を更新しています。終わり次第、セッションが空いたら再起動します", d.name), 6000);
      } catch (e) { toast(e.message); go.disabled = false; }
    });
    body.append(h("h1", {}, T("{0} の ccdash を更新しますか？", d.name)),
      h("div", { class: "muted small" }, T("{0} → {1}（{2}）", u.current, u.latest, u.channel)),
      h("div", { class: "muted small" }, T("collector が GitHub のリリースを取ってきて入れ替え、作業中のセッションが終わってから再起動します。ホスト中のセッションは自動で再開されます。")),
      h("div", { class: "actions" }, h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("やめる")), go));
  });
}

function showToken(body, close, title, res) {
  body.append(
    h("h1", {}, title),
    h("p", {}, T("登録する端末で次を実行し、トークンを聞かれたら貼り付けてください。トークンはこの画面でしか表示されません。")),
    h("div", { class: "secret" }, res.join),
    h("div", { class: "row" }, h("span", { class: "grow muted small" }, T("トークン")), h("button", { type: "button", class: "btn small", onclick: () => copy(res.token) }, T("コピー"))),
    h("div", { class: "secret" }, res.token),
    h("p", { class: "muted small" }, T("接続には端末側で collector が動いている必要があります（"), h("span", { class: "mono" }, "ccdash server"), T(" か "), h("span", { class: "mono" }, "ccdash -k"), T("）。")),
    h("div", { class: "actions" }, h("button", { class: "btn primary", onclick: close }, T("閉じる"))));
}

function addDevice() {
  dialog((body, close) => {
    const name = h("input", { placeholder: T("例: desktop, macbook"), autofocus: true, required: true, maxlength: 64 });
    const go = async (e) => {
      e.preventDefault();
      try {
        const res = await api("/api/devices", { method: "POST", json: { name: name.value.trim() } });
        body.replaceChildren();
        showToken(body, close, T("「{0}」を追加しました", res.device.name), res);
      } catch (err) { toast(err.message); }
    };
    body.append(h("h1", {}, T("端末を追加")), h("label", {}, T("名前"), h("br"), name),
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("キャンセル")),
        h("button", { class: "btn primary", onclick: go }, T("追加"))));
  });
}

// Peer access (internal/hub/peer.go): whether this device's own ccdash mcp
// may reach the other devices through the hub with its device token.
const PEER_LABEL = { "": T("オフ"), read: T("他端末: 閲覧"), control: T("他端末: 操作") };

function deviceMenu(d) {
  dialog((body, close) => {
    const name = h("input", { value: d.name, maxlength: 64 });
    const letter = h("input", { value: d.letter || "", maxlength: 2, class: "mono", style: "width:4em;text-transform:uppercase" });
    const peer = h("select", { class: "mode" },
      h("option", { value: "", selected: !d.peer_access }, T("オフ（この端末からは自分のセッションだけ）")),
      h("option", { value: "read", selected: d.peer_access === "read" }, T("閲覧（他の端末のセッションを見る）")),
      h("option", { value: "control", selected: d.peer_access === "control" }, T("操作（他の端末で起動・停止・整理もできる）")));
    peer.addEventListener("change", async () => {
      try {
        await api(`/api/devices/${d.id}/peer`, { method: "POST", json: { access: peer.value } });
        d.peer_access = peer.value;
        toast(T("他の端末へのアクセスを変更しました"));
      } catch (e) { toast(e.message); peer.value = d.peer_access || ""; }
    });
    body.append(h("h1", {}, d.name),
      h("p", { class: "muted small" }, T("ID {0} · 登録 {1}", d.id, new Date(d.created_at).toLocaleString())),
      h("label", {}, T("名前"), h("br"), name),
      h("label", {}, T("頭文字（セッション番号の前に付く。例: "), d.letter || "A", T("12）"), h("br"), letter),
      h("label", {}, T("他の端末へのアクセス（この端末の ccdash mcp から）"), h("br"), peer),
      h("p", { class: "muted small" }, T("オンにすると、この端末の Claude が MCP 経由で他の端末のセッションを見たり（閲覧）、起動・停止・整理したり（操作）できます。この端末が乗っ取られると他の端末にも及ぶので、必要な端末だけに。承認の応答や端末の設定変更はどちらでもできません。")),
      h("div", { class: "actions" },
        h("button", { type: "button", class: "btn danger", onclick: async () => {
          if (!confirm(T("「{0}」を削除しますか？ 接続中のトンネルも切断されます。", d.name))) return;
          try { await api(`/api/devices/${d.id}`, { method: "DELETE" }); close(); toast(T("削除しました")); route(); } catch (e) { toast(e.message); }
        } }, T("削除")),
        h("button", { type: "button", class: "btn", onclick: async () => {
          if (!confirm(T("トークンを再発行しますか？ 古いトークンは即座に無効になります。"))) return;
          try { const res = await api(`/api/devices/${d.id}/rotate`, { method: "POST" }); body.replaceChildren(); showToken(body, close, T("トークンを再発行しました"), res); } catch (e) { toast(e.message); }
        } }, T("トークン再発行")),
        h("span", { class: "grow" }),
        h("button", { class: "btn", value: "cancel" }, T("閉じる")),
        h("button", { type: "button", class: "btn primary", onclick: async () => {
          try {
            if (name.value.trim() !== d.name) await api(`/api/devices/${d.id}/rename`, { method: "POST", json: { name: name.value.trim() } });
            const l = letter.value.trim().toUpperCase();
            if (l && l !== (d.letter || "")) await api(`/api/devices/${d.id}/letter`, { method: "POST", json: { letter: l } });
            close(); route();
          } catch (e) { toast(e.message); }
        } }, T("保存"))));
  });
}

async function deviceName(id) {
  if (!deviceCache.has(id)) {
    try { (await api("/api/devices")).forEach((d) => deviceCache.set(d.id, d)); } catch {}
  }
  return deviceCache.get(id)?.name || id;
}

// ---------- one device ----------

const infoCache = new Map();
async function deviceInfo(id) {
  if (!infoCache.has(id)) infoCache.set(id, await dev(id).get("/hub/info"));
  return infoCache.get(id);
}

// homeDir: the directory a session's work belongs to — its base when it runs
// in a work folder of its own (0020), else its cwd (Session.HomeDir).
function homeDir(s) { return s.base_dir || s.cwd || ""; }

function groupOf(s) {
  return s.user_group || base(s.base_dir) || s.repo || base(s.cwd) || "(none)";
}

// sessionColor: the session's automatic accent color — the same FNV-1a
// hash and palette as model.Session.Color, so the TUI shows the same color.
// sessionColorOf prefers the operator's pick (s.color, set from ⋯ or the
// TUI's c / C), then the session's #N, then this hash.
const SESSION_PALETTE = [
  "#ef4444", "#f97316", "#f59e0b", "#facc15", "#84cc16", "#22c55e",
  "#10b981", "#14b8a6", "#06b6d4", "#0ea5e9", "#3b82f6", "#6366f1",
  "#8b5cf6", "#a855f7", "#d946ef", "#ec4899", "#f43f5e", "#b45309",
  "#94a3b8", "#fca5a5", "#fde68a", "#86efac", "#93c5fd", "#c4b5fd",
];
function sessionColor(sid) {
  if (!sid) return "";
  let x = 0x811c9dc5;
  for (const b of new TextEncoder().encode(sid)) x = Math.imul(x ^ b, 16777619) >>> 0;
  return SESSION_PALETTE[x % SESSION_PALETTE.length];
}
// By #N first: 7 is coprime with the palette size, so consecutive sessions
// get different, far-apart colors (model.Session.Color does the same).
const sessionColorOf = (s) => s?.color || (s?.num > 0 ? SESSION_PALETTE[(s.num * 7) % SESSION_PALETTE.length] : sessionColor(s?.session_id));

// projectColorOf mirrors model.ProjectColorOf: the project's stored color
// (projects table, on each row as project_color), else an FNV-1a hash of
// the name into the palette.
function projectColorOf(name, stored) {
  if (stored) return stored;
  if (!name) return "";
  let x = 0x811c9dc5;
  for (const b of new TextEncoder().encode(name)) x = Math.imul(x ^ b, 16777619) >>> 0;
  return SESSION_PALETTE[x % SESSION_PALETTE.length];
}
// inkOn mirrors model.InkOn: black or white text on a "#rrggbb" band.
function inkOn(bg) {
  const v = parseInt((bg || "").slice(1), 16);
  if (!(bg?.length === 7) || Number.isNaN(v)) return "#ffffff";
  return 0.299 * (v >> 16 & 255) + 0.587 * (v >> 8 & 255) + 0.114 * (v & 255) > 150 ? "#111111" : "#ffffff";
}
// >>> orchtree
// The session list's order and the orchestrator tree, as pure functions
// (no DOM, no T()): TestOrchTree runs this block under node against
// internal/hub/testdata/orchtree.json, and the Android app and the TUI
// follow the same cases. Rows are the collectors' session rows; a session
// id is unique across hosts, so parents are matched by id alone.

// pinOrder: among two pinned sessions, the more recently pinned first.
function pinOrder(a, b) {
  if (!a.favorite || !b.favorite) return 0;
  const t = (v) => (v ? new Date(v).getTime() : 0);
  return t(b.pinned_at) - t(a.pinned_at);
}
// laterFirst mirrors the TUI: "watch later" sessions in their own block at
// the very top, the most recently marked first.
function laterFirst(rows) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const later = rows.filter((s) => s.later).sort((a, b) => t(b.later_at) - t(a.later_at));
  return later.length ? [...later, ...rows.filter((s) => !s.later)] : rows;
}
// newFirst lifts unread sessions into a 新着 block at the very top, the one
// that moved last first — on a phone the question is "what moved?", and the
// answer shouldn't be scattered over date and project blocks.
function newFirst(rows) {
  const t = (s) => new Date(s.last_activity || s.last_seen || 0).getTime();
  const fresh = rows.filter((s) => s.unseen).sort((a, b) => t(b) - t(a));
  return fresh.length ? [...fresh, ...rows.filter((s) => !s.unseen)] : rows;
}
const activityAt = (s) => new Date(s.last_activity || s.last_seen || 0).getTime();
function byActivity(rows) {
  return [...rows].sort((a, b) => (activityAt(b) - activityAt(a)) || ((b.num || 0) - (a.num || 0)));
}
// projectsFirst mirrors the TUI: project members go to the top, one block
// per project, in a stable order that activity never changes — projects by
// their operator-set order (project_order; ▲▼ on the band); inside a block
// pins first (latest pin first), then newest-started; the rest keep their
// order. With several hosts a project is one block whatever host its
// sessions run on (each host keeps its own order; the block takes the lowest).
function projectsFirst(rows) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  if (!rows.some((s) => s.project)) return rows;
  const ord = new Map();
  for (const s of rows) if (s.project) ord.set(s.project, Math.min(ord.get(s.project) ?? Infinity, s.project_order || 0));
  const inP = rows.filter((s) => s.project).sort((a, b) =>
    a.project === b.project ? (!!b.favorite - !!a.favorite) || pinOrder(a, b) || (t(b.first_seen) - t(a.first_seen)) || ((b.num || 0) - (a.num || 0))
      : (ord.get(a.project) - ord.get(b.project)) || a.project.localeCompare(b.project));
  return [...inP, ...rows.filter((s) => !s.project)];
}

// listSort is the list's base order, before any block is formed: pins
// first (latest pin first), then last seen.
function listSort(rows) {
  return [...rows].sort((a, b) => (!!b.favorite - !!a.favorite) || pinOrder(a, b) || (new Date(b.last_seen) - new Date(a.last_seen)));
}

const ROLE_ORCH = "orchestrator", ROLE_PROJECT_ORCH = "project-orchestrator";
// A global orchestrator is fixed at the top of the list, a project's at the
// top of its project block — unless archived (the アーカイブ view is flat).
const isTopOrch = (s) => s.role === ROLE_ORCH && !s.archived;
const isProjectOrch = (s) => s.role === ROLE_PROJECT_ORCH && !s.archived && !!s.project;
const TREE_MAX_DEPTH = 2;

// needsOperator: the session waits on the person — a pending approval, a
// question or dialog (attention needs_you), or a declared answer / action.
// The one rule behind every 判断待ち count (the first case of childGroup in
// internal/mcpserver/orchestrator.go).
function needsOperator(s) {
  return !!s && ((s.pending_count || 0) > 0 || s.attention === "needs_you" || s.wait === "answer" || s.wait === "action");
}

// childGroup files a session for the 子セッション pane, exactly as ccdash
// mcp's my_sessions does (childGroup in orchestrator.go): "needs" (waits on
// the operator), "working" (mid-turn, or running with a declared background
// wait), "reported" (a finished turn that is news: unread by the operator,
// or ended at / after shown — when its parent last listed its children),
// else "finished". shown and the times are Unix ms.
function childGroup(s, shown) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  if (needsOperator(s)) return "needs";
  const running = s.status === "active" || s.status === "idle";
  if (s.status === "active" || (running && s.wait === "background")) return "working";
  if (s.attention === "done" || s.unseen) return "reported";
  const end = Math.max(t(s.last_activity), t(s.attention_at), t(s.wait_at));
  return end && end >= shown ? "reported" : "finished";
}
// childShown is the "shown" of childGroup for a parent row: when it last
// called my_sessions (children_seen_at), else 30 min ago (reportWindow).
function childShown(parent, now) {
  const at = parent?.children_seen_at ? new Date(parent.children_seen_at).getTime() : 0;
  return at || now - 30 * 60 * 1000;
}
// childChangedAt orders the rows of a group, newest first (changedAt in Go).
function childChangedAt(s) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  return Math.max(t(s.last_seen), t(s.last_activity), t(s.attention_at), t(s.wait_at), t(s.first_seen));
}
// childGroups files rows (a parent's children) into the pane's sections.
function childGroups(rows, shown) {
  const g = { needs: [], working: [], reported: [], finished: [] };
  for (const s of rows) g[childGroup(s, shown)].push(s);
  for (const k of Object.keys(g)) g[k].sort((a, b) => childChangedAt(b) - childChangedAt(a));
  return g;
}

// treeIndex reads the parent links of rows once (O(n)): kids (parent id →
// children in row order), and for every session with descendants
// counts.get(id) = { n, needs } over its whole subtree (itself excluded).
// A parent that isn't among rows (archived, a host that is offline) leaves
// its children as roots; a cycle of parents is cut where it closes.
function treeIndex(rows) {
  const byId = new Map(), kids = new Map(), counts = new Map();
  for (const s of rows) byId.set(s.session_id, s);
  for (const s of rows) {
    if (!s.parent || s.parent === s.session_id || !byId.has(s.parent)) continue;
    if (!kids.has(s.parent)) kids.set(s.parent, []);
    kids.get(s.parent).push(s);
  }
  const state = new Map(); // id → 1 while being counted, 2 when done
  const count = (s) => {
    const id = s.session_id;
    if (state.get(id) === 2) return counts.get(id) || { n: 0, needs: 0 };
    state.set(id, 1);
    const c = { n: 0, needs: 0 };
    for (const k of kids.get(id) || []) {
      if (state.get(k.session_id) === 1) continue; // a cycle
      const kc = count(k);
      c.n += 1 + kc.n;
      c.needs += (needsOperator(k) ? 1 : 0) + kc.needs;
    }
    state.set(id, 2);
    if (c.n) counts.set(id, c);
    return c;
  };
  for (const s of rows) if (kids.has(s.session_id)) count(s);
  return { byId, kids, counts };
}

// subtreeIds: root and every session below it (the list's 子セッションだけ表示).
function subtreeIds(rows, root, index = treeIndex(rows)) {
  const out = new Set([root]), todo = [root];
  while (todo.length) {
    for (const k of index.kids.get(todo.pop()) || []) {
      if (!out.has(k.session_id)) { out.add(k.session_id); todo.push(k.session_id); }
    }
  }
  return out;
}

// listOrder lays the session list out. rows come in the base order
// (listSort); the result is one entry per
// shown row, in order: { s, bucket, depth, via }.
//   bucket  "orch" | "new" | "later" | "p:<project>" | "" (a date / pin band)
//   depth   0–2: how far the row is indented under the row it hangs from
//   via     the row's parent when that parent is not the row directly
//           above its level (shown as a "↳ <parent ref>" mark), else null
// opt: lift (新着を上に), flat (更新順), collapsed (a Set of global
// orchestrator ids whose own children are folded away).
//
// The order (docs: CLAUDE.md "The session list's order"):
//  1. "orch": every global orchestrator, oldest first (first_seen, num) —
//     never moved by activity, a pin, あとで見る or 新着. Under each (unless
//     collapsed) its descendants that are in no project, depth 1 and 2.
//  2. "new" (lift only): unread rows, last moved first.
//  3. "later": あとで見る rows, last marked first.
//  4. one block per project in project order: its project orchestrators
//     (oldest first), each followed by its tree; then the other members in
//     the base order of projectsFirst, each root followed by its tree. A
//     member hangs under its parent when that parent is in the same block.
//  5. the rest in base order (the DOM groups them by pin / date).
// Orchestrators never go to 2 or 3. A row taken by 2 or 3 leaves the tree;
// its own children stay where it was, one level up, with via set. Below
// depth 2 rows stay at depth 2 with via set. Without any role or parent
// this is exactly newFirst(laterFirst(projectsFirst(rows))).
function listOrder(rows, opt = {}) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const out = [];
  const oldest = (a, b) => (t(a.first_seen) - t(b.first_seen)) || ((a.num || 0) - (b.num || 0));
  const tops = rows.filter(isTopOrch).sort(oldest);
  const index = treeIndex(rows);
  const parentOf = (s) => (s.parent && s.parent !== s.session_id && index.byId.get(s.parent)) || null;
  const put = (s, bucket, depth, marked) => out.push({ s, bucket, depth, via: marked ? parentOf(s) : null });
  if (opt.flat) {
    for (const s of tops) put(s, "orch", 0, true);
    for (const s of byActivity(rows)) if (!isTopOrch(s)) put(s, "", 0, true);
    return out;
  }
  const fixed = (s) => isTopOrch(s) || isProjectOrch(s);
  const lifted = (s) => !!opt.lift && !!s.unseen && !fixed(s);
  const away = (s) => !fixed(s) && (lifted(s) || !!s.later);
  const base = projectsFirst(rows);
  const done = new Set(); // rows placed (or folded away) by a tree walk
  // walk places the children of p that belong to this tree (ok), depth
  // first in row order. under is the depth of the row they hang from.
  const walk = (p, under, bucket, ok, show, loose) => {
    for (const c of index.kids.get(p.session_id) || []) {
      if (!ok(c) || done.has(c.session_id)) continue;
      done.add(c.session_id);
      if (away(c)) { walk(c, under, bucket, ok, show, true); continue; }
      const depth = Math.min(under + 1, TREE_MAX_DEPTH);
      if (show) put(c, bucket, depth, loose || depth !== under + 1);
      walk(c, depth, bucket, ok, show, false);
    }
  };
  const noProject = (c) => !c.project && !fixed(c);
  for (const o of tops) {
    done.add(o.session_id);
    put(o, "orch", 0, true);
    walk(o, 0, "orch", noProject, !opt.collapsed?.has(o.session_id), false);
  }
  // A walk marks an "away" row done only to pass through it; it is still
  // shown, in its own block.
  const sorted = laterFirst(base);
  if (opt.lift) for (const s of [...sorted.filter(lifted)].sort((a, b) => activityAt(b) - activityAt(a))) put(s, "new", 0, true);
  for (const s of sorted) if (s.later && !lifted(s) && !fixed(s)) put(s, "later", 0, true);
  let at = 0;
  while (at < base.length && base[at].project) {
    const name = base[at].project, bucket = "p:" + name;
    let end = at;
    while (end < base.length && base[end].project === name) end++;
    const members = base.slice(at, end).filter((s) => !isTopOrch(s));
    at = end;
    const mine = (c) => c.project === name && !isTopOrch(c);
    // root places a member that hangs from nothing in this block.
    const root = (s) => {
      if (done.has(s.session_id)) return;
      done.add(s.session_id);
      if (away(s)) { walk(s, -1, bucket, mine, true, true); return; }
      put(s, bucket, 0, true);
      walk(s, 0, bucket, mine, true, false);
    };
    for (const s of members.filter(isProjectOrch).sort(oldest)) root(s);
    for (const s of members) { const p = parentOf(s); if (!p || !mine(p)) root(s); }
    for (const s of members) root(s); // what a cycle of parents left over
  }
  for (; at < base.length; at++) {
    const s = base[at];
    if (isTopOrch(s) || away(s) || done.has(s.session_id)) continue;
    put(s, "", 0, true);
  }
  return out;
}

// inboxGroups files the sessions that wait on the operator (needsOperator)
// for #/inbox: under the orchestrator that watches them — the nearest one
// up the parent chain, else their project's orchestrator — else under
// their project, else under "". Groups: orchestrators (global first, then
// oldest first), then projects by name, then the rest; rows oldest wait
// first. Each: { orch, project, rows }.
function inboxGroups(rows) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const index = treeIndex(rows);
  const projOrch = new Map();
  for (const s of rows) if (isProjectOrch(s) && !projOrch.has(s.project)) projOrch.set(s.project, s);
  const watcher = (s) => {
    const seen = new Set([s.session_id]);
    for (let p = index.byId.get(s.parent); p && !seen.has(p.session_id); p = index.byId.get(p.parent)) {
      if (isTopOrch(p) || isProjectOrch(p)) return p;
      seen.add(p.session_id);
    }
    if (isTopOrch(s) || isProjectOrch(s)) return s;
    return (s.project && projOrch.get(s.project)) || null;
  };
  const groups = new Map();
  for (const s of rows) {
    if (!needsOperator(s) || s.archived) continue;
    const o = watcher(s);
    const key = o ? "o:" + o.session_id : s.project ? "p:" + s.project : "";
    if (!groups.has(key)) groups.set(key, { orch: o, project: o ? o.project || "" : s.project || "", rows: [] });
    groups.get(key).rows.push(s);
  }
  const since = (s) => Math.max(t(s.attention_at), t(s.wait_at)) || t(s.last_activity) || t(s.last_seen);
  const rank = (g) => (g.orch ? (isTopOrch(g.orch) ? 0 : 1) : g.project ? 2 : 3);
  const out = [...groups.values()];
  for (const g of out) g.rows.sort((a, b) => since(a) - since(b));
  return out.sort((a, b) => (rank(a) - rank(b)) ||
    (a.orch && b.orch ? (t(a.orch.first_seen) - t(b.orch.first_seen)) || ((a.orch.num || 0) - (b.orch.num || 0)) : a.project.localeCompare(b.project)));
}
// <<< orchtree

// The 新着 block is on unless turned off. The choice is a per-user pref
// (/api/prefs new_first, cached in look) so every browser — and the local
// portal, whose localStorage is another origin's — shows the same list.
function newFirstOn() {
  return look.new_first !== "off";
}
// 更新順 (list_order "recent", a per-user pref like new_first): one flat
// list, the session that moved last first, whatever its project — no
// project, pin, あとで見る or 新着 blocks; only date bands by that same
// time, so the order and the bands agree (global orchestrators still sit
// on top). Off = the project blocks.
function recentOrderOn() {
  return look.list_order === "recent";
}
// unifyProjectColors gives every session of a project the same color in a
// list mixing hosts: each host stores its own copy of the project, and a
// copy made on first use there may have drawn another color. The first
// host's wins — by host letter (A, B, … in registration order), so the list
// and the grid agree whatever order their rows came in; shareProjectColor
// keeps the copies in step.
function unifyProjectColors(rows, get = (x) => x) {
  const best = new Map(); // project → { letter, color }
  for (const x of rows) {
    const s = get(x);
    if (!s.project) continue;
    const l = s.host_letter || "~", cur = best.get(s.project);
    if (!cur || l < cur.letter) best.set(s.project, { letter: l, color: s.project_color || "" });
  }
  for (const x of rows) {
    const s = get(x);
    if (s.project) s.project_color = best.get(s.project).color;
  }
  return rows;
}
// shareProjectColor copies a project's color from one host to the other
// online hosts that have the project (never creating it where it isn't).
async function shareProjectColor(from, name, color = "") {
  try {
    if (!color) color = ((await dev(from).get("/api/projects")) || []).find((p) => p.name === name)?.color || "";
    if (!/^#[0-9a-f]{6}$/i.test(color)) return;
    const ds = (await onlineDevices()).filter((d) => d.online && d.id !== from);
    await Promise.all(ds.map(async (d) => {
      const has = ((await dev(d.id).get("/api/projects").catch(() => [])) || []).find((p) => p.name === name);
      if (has && has.color !== color) await dev(d.id).post("/api/projects/color", { project: name, color }).catch(() => {});
    }));
  } catch {}
}
// projectRecent: a project's most recently seen session (any host) — where
// a new session in it starts by default.
function projectRecent(rows, name) {
  return rows.filter((x) => x.project === name).sort((a, b) => new Date(b.last_seen || 0) - new Date(a.last_seen || 0))[0];
}
// projectPicker: choose a project for one or more sessions. Existing
// projects (GET /api/projects — also the ones whose sessions are all
// archived) are chips in their colors; typing filters them, and a name
// that isn't listed is created on 作成. pick(name) receives "" for 外す.
// The chips are every online host's projects, merged by name: a project
// is one set of sessions whatever hosts they run on (a host creates its
// copy on first use).
async function projectPicker(id, { current = "", count = 1 } = {}, pick) {
  let ids = [id];
  try { ids = [...new Set([id, ...(await onlineDevices()).filter((d) => d.online).map((d) => d.id)])]; } catch {}
  const per = await Promise.all(ids.map((d) => dev(d).get("/api/projects").catch((e) => { if (d === id) toast(e.message); return []; })));
  const byName = new Map();
  for (const p of per.flat().filter(Boolean)) {
    const m = byName.get(p.name);
    if (m) m.sessions = (m.sessions || 0) + (p.sessions || 0);
    else byName.set(p.name, { ...p });
  }
  const projects = [...byName.values()];
  dialog((body, close) => {
    const input = h("input", { class: "grow", placeholder: T("プロジェクトを検索、または新しい名前を入力") });
    const chips = h("div", { class: "proj-chips" });
    const create = h("button", { type: "button", class: "btn primary" }, T("作成"));
    const choose = (name) => { close(); pick(name, byName.get(name)?.color || ""); };
    const paint = () => {
      const q = input.value.trim();
      const ql = q.toLowerCase();
      const hits = projects.filter((p) => p.name !== current && (!ql || p.name.toLowerCase().includes(ql)));
      chips.replaceChildren(...(hits.length ? hits.map((p) => {
        const c = projectColorOf(p.name, p.color);
        return h("button", { type: "button", class: "proj-chip", style: `--proj:${c};--ink:${inkOn(c)}`, onclick: () => choose(p.name) },
          p.name, h("span", { class: "n" }, String(p.sessions)));
      }) : [h("span", { class: "muted small" }, projects.length ? T("一致するプロジェクトはありません") : T("まだプロジェクトはありません — 名前を入力して作成"))]));
      const exists = projects.some((p) => p.name === q);
      create.hidden = !q || exists;
      create.textContent = T("「{0}」を作成", q);
    };
    input.addEventListener("input", paint);
    input.addEventListener("keydown", (e) => {
      if (e.key !== "Enter" || e.isComposing) return;
      e.preventDefault();
      const q = input.value.trim();
      if (q) choose(q);
    });
    create.addEventListener("click", () => { const q = input.value.trim(); if (q) choose(q); });
    body.append(
      h("h1", {}, count > 1 ? T("{0} 件をプロジェクトへ", count) : T("プロジェクトを選ぶ")),
      current ? h("p", { class: "muted small" }, T("いまのプロジェクト: {0}", current)) : null,
      chips,
      h("div", { class: "row" }, input, create),
      h("div", { class: "actions" },
        current || count > 1 ? h("button", { type: "button", class: "btn", onclick: () => choose("") }, T("プロジェクトから外す")) : null,
        h("button", { class: "btn" }, T("キャンセル"))));
    paint();
    setTimeout(() => autoFocus(input), 0);
  });
}

function projectHeader(name, color, members, onNew, onMove, onMenu, kids = null) {
  const running = members.filter((s) => s.status === "active" || s.status === "idle").length;
  const needs = members.filter(needsOperator).length;
  const fresh = members.filter((s) => s.unseen).length;
  // kids: what the project's orchestrator has under it (treeIndex counts).
  const meta = [T("{0} セッション", members.length), kids?.n ? T("子 {0}", kids.n) : null, running ? T("{0} 稼働中", running) : null, needs ? T("{0} 要対応", needs) : null, fresh ? `${fresh} NEW` : null].filter(Boolean).join(" · ");
  return h("div", { class: "bucket project", style: `--proj:${color};--ink:${inkOn(color)}` },
    h("span", { class: "proj-dot" }), h("b", {}, name), h("span", { class: "proj-meta" }, meta),
    onMove ? h("button", { type: "button", class: "proj-new", title: T("プロジェクトを上へ"), "aria-label": T("プロジェクトを上へ"), onclick: (e) => { e.stopPropagation(); onMove(-1); } }, icon("up")) : null,
    onMove ? h("button", { type: "button", class: "proj-new", title: T("プロジェクトを下へ"), "aria-label": T("プロジェクトを下へ"), onclick: (e) => { e.stopPropagation(); onMove(1); } }, icon("down")) : null,
    onMenu ? h("button", { type: "button", class: "proj-new", title: T("プロジェクトの設定（作業ディレクトリ・依頼文の注意）"), "aria-label": T("プロジェクトの設定（作業ディレクトリ・依頼文の注意）"), onclick: (e) => { e.stopPropagation(); onMenu(); } }, icon("more")) : null,
    onNew ? h("button", { type: "button", class: "proj-new", title: T("このプロジェクトで新規セッション"), "aria-label": T("このプロジェクトで新規セッション"), onclick: (e) => { e.stopPropagation(); onNew(); } }, icon("plus")) : null);
}

// sref is a session's handle: its host's letter and number ("A42"), unique
// across machines (model.Session.Ref); "#42" while the host has no letter.
function sref(s, dev) {
  if (!s?.num) return "";
  const l = s.host_letter || (dev && deviceCache.get(dev)?.letter) || "";
  return l ? `${l}${s.num}` : `#${s.num}`;
}

function sessionTitle(s) {
  return s.custom_title || s.gen_title || s.title || T("(無題)");
}

// titleClass adds "titling" (a spinner before the title, app.css) while
// claude -p is generating the session's title.
function titleClass(base, s) {
  return s?.title_status === "running" ? base + " titling" : base;
}
const TITLING_TIP = T("タイトルを生成しています（claude -p）");

// Tabs mirror the TUI's strip: "" = 最新 (everything, newest first), then
// user-named groups and — unless the device turned auto_repo_tabs off —
// repo / cwd names, alphabetical. The choice is remembered per device.
function uniqueGroups(sessions, autoRepo) {
  const user = new Set(), auto = new Set();
  for (const s of sessions) {
    if (s.user_group) user.add(s.user_group);
    else if (autoRepo) {
      const g = base(s.base_dir) || s.repo || base(s.cwd);
      if (g) auto.add(g);
    }
  }
  for (const u of user) auto.delete(u);
  return ["", ...[...user, ...auto].sort()];
}

// dateBucket follows the TUI's date grouping (pinned sessions on top).
function dateBucket(s, flat = false) {
  if (s.favorite && !flat) return T("ピン留め");
  const t = new Date(flat ? activityAt(s) : s.last_seen);
  const now = new Date();
  const day = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const days = Math.round((day(now) - day(t)) / 86400000);
  if (days <= 0) return T("今日");
  if (days === 1) return T("昨日");
  if (days <= 7) return T("今週");
  if (days <= 30) return T("今月");
  return LANG === "en" ? t.toLocaleDateString("en", { year: "numeric", month: "long" }) : `${t.getFullYear()}年${t.getMonth() + 1}月`;
}

// revealInStrip scrolls a horizontal strip so el is visible, without
// touching any other scroll position (unlike scrollIntoView).
function revealInStrip(strip, el) {
  if (!strip || !el) return;
  const sr = strip.getBoundingClientRect(), er = el.getBoundingClientRect();
  if (er.left < sr.left) strip.scrollLeft += er.left - sr.left - 8;
  else if (er.right > sr.right) strip.scrollLeft += er.right - sr.right + 8;
}

const tabKey = (id) => `ccdash.tab.${id}`;
function loadTab(id) { try { return localStorage.getItem(tabKey(id)) || ""; } catch { return ""; } }
function saveTab(id, g) { try { localStorage.setItem(tabKey(id), g); } catch {} }

// ---------- sessions (every host) ----------

// The session list covers every online host at once; a host is a session's
// attribute (a chip on its row), not a page you enter first — the host is
// picked only when a session is started (newSession). hostFilter narrows
// the list to one host: a setting in 表示 (lookDialog), remembered per
// browser, or — for that page only — #/d/<host> (a host's own page from
// ホーム, with its status, usage, settings, restart).
const ALL_HOSTS = "*";
function savedHostFilter() { try { return localStorage.getItem("ccdash.hostFilter") || ALL_HOSTS; } catch { return ALL_HOSTS; } }
let hostFilter = savedHostFilter();
function setHostFilter(v, persist = true) {
  hostFilter = v || ALL_HOSTS;
  if (persist) try { localStorage.setItem("ccdash.hostFilter", hostFilter); } catch {}
}
// The list a session's back button / swipe returns to.
let listHash = "#/s";

// refreshList rebuilds the session list in place (the split's left pane on
// a wide screen, else the page).
function refreshList() {
  if (split && wideQuery.matches) {
    split.cleanup.forEach((f) => { try { f(); } catch {} });
    split.cleanup = [];
    split.left.replaceChildren();
    split.filter = hostFilter;
    devicePage({ mount: split.left, bucket: split.cleanup, compact: true });
    return;
  }
  route();
}

// onlineDevices: the hosts the list reads (cached rows from /api/devices).
async function onlineDevices() {
  const ds = await api("/api/devices");
  ds.forEach((d) => deviceCache.set(d.id, d));
  return ds;
}

const sessKey = (s) => s._dev + "\t" + s.session_id;

// ---- the orchestrator tree in the list (0009 §8, §10) ----
// Which global orchestrators have their own children folded away: a
// per-browser convenience, like the chosen tab.
const orchFoldKey = "ccdash.orchFold";
function orchFolded() {
  try { const v = JSON.parse(localStorage.getItem(orchFoldKey) || "[]"); return new Set(Array.isArray(v) ? v : []); } catch { return new Set(); }
}
function setOrchFolded(sid, on) {
  const v = orchFolded();
  on ? v.add(sid) : v.delete(sid);
  try { localStorage.setItem(orchFoldKey, JSON.stringify([...v].slice(-50))); } catch {}
}
// listSubtree narrows the list to one session and everything under it
// (子セッションだけ表示); listRepaint redraws the list on screen, if any.
let listSubtree = null; // { sid, label }
let listRepaint = null;
function showSubtree(s, devId) {
  listSubtree = s ? { sid: s.session_id, label: ((s.num ? sref(s, devId) + " " : "") + sessionTitle(s)).trim() } : null;
  const parts = location.hash.replace(/^#\/?/, "").split("/");
  const onList = parts[0] === "s" || (parts[0] === "d" && parts[1] && !parts[2]);
  if ((split && wideQuery.matches) || onList) listRepaint?.();
  else location.hash = "#/s";
}
// kidsChip: how many sessions a row has under it and how many of them wait
// on the operator; pressing it narrows the list to them.
function kidsChip(c, onClick) {
  if (!c?.n) return null;
  return h("button", { type: "button", class: "chip kids", title: T("子セッションだけ表示"),
    onclick: (e) => { e.stopPropagation(); onClick(); } },
    icon("tree"), T("子 {0}", c.n), c.needs ? h("b", {}, T("判断待ち {0}", c.needs)) : null);
}

async function devicePage(opts = {}) {
  const mount = opts.mount || mainMount;
  const bucket = opts.bucket || cleanup;
  let devs = [];
  try { devs = await onlineDevices(); } catch {}
  // A filter naming a host that is gone falls back to every host.
  if (hostFilter !== ALL_HOSTS && devs.length && !devs.some((d) => d.id === hostFilter)) setHostFilter(ALL_HOSTS, hostFilter === savedHostFilter());
  const single = hostFilter !== ALL_HOSTS ? hostFilter : "";
  const onlyOne = !single && devs.filter((d) => d.online).length === 1 && devs.length === 1 ? devs[0].id : "";
  const one = single || onlyOne; // the host this page is about, if just one
  const name = one ? await deviceName(one) : T("セッション");
  if (!opts.compact) crumbs({ text: T("ホーム"), href: "#/" }, { text: single ? name : T("セッション") });
  const approvals = h("div");
  const spawns = h("div");
  const tabs = h("div", { class: "tabs" });
  tabs.addEventListener("wheel", (e) => {
    if (Math.abs(e.deltaY) > Math.abs(e.deltaX) && tabs.scrollWidth > tabs.clientWidth) {
      e.preventDefault();
      tabs.scrollLeft += e.deltaY;
    }
  }, { passive: false });
  const list = h("div", { class: "list" }, h("div", { class: "empty" }, T("読み込み中…")));
  const more = h("div");
  const filter = h("input", { type: "search", placeholder: T("タイトル・パス・#番号・ホストで絞り込み"), "aria-label": T("絞り込み") });
  let showArchived = false;
  const liftBtn = h("button", { class: "btn small" + (newFirstOn() ? " on" : ""), title: T("未読（NEW）のセッションを一覧の先頭にまとめる"),
    onclick: () => {
      setLook({ ...look, new_first: newFirstOn() ? "off" : "on" });
      render();
    } }, T("新着を上に"));
  const orderBtn = h("button", { class: "btn small" + (recentOrderOn() ? " on" : ""), title: T("プロジェクトでまとめず、最近動いた順に全部を並べる"),
    onclick: () => {
      setLook({ ...look, list_order: recentOrderOn() ? "" : "recent" });
      limit = 100;
      render();
    } }, T("更新順"));
  const archBtn = h("button", { class: "btn small", onclick: () => { showArchived = !showArchived; selected.clear(); paintSel(); archBtn.classList.toggle("on", showArchived); archBtn.textContent = showArchived ? T("アーカイブ表示中") : T("アーカイブ"); refreshNow(); } }, T("アーカイブ"));
  const status = h("div", { class: "muted small" });
  const settingsBox = h("details", { class: "settings-box", hidden: !one }, h("summary", {}, T("端末の設定（閲覧のみ）")));
  const usageCard = h("div", { class: "usage-card", hidden: true });
  if (one) {
    const loadUsage = async () => {
      const u = await dev(one).get("/api/usage?days=7").catch(() => null);
      if (!u) return;
      const days = [];
      for (let i = 6; i >= 0; i--) {
        const dt = new Date(Date.now() - i * 86400000);
        const key = `${dt.getFullYear()}-${String(dt.getMonth() + 1).padStart(2, "0")}-${String(dt.getDate()).padStart(2, "0")}`;
        days.push([`${dt.getMonth() + 1}/${dt.getDate()}`, u.by_day?.[key]?.cost || 0]);
      }
      const max = Math.max(...days.map((x) => x[1]), 0.01);
      usageCard.hidden = !u.range?.messages;
      usageCard.replaceChildren(
        h("div", { class: "row" },
          h("div", { class: "grow" }, h("div", { class: "muted small" }, T("今日（API 換算）")), h("b", { class: "big" }, fmtUSD(u.today?.cost || 0))),
          h("div", {}, h("div", { class: "muted small" }, T("7 日間")), h("b", {}, fmtUSD(u.range?.cost || 0)), h("span", { class: "muted small" }, ` · ${fmtTok(tokTotal(u.range || {}))} tok`))),
        // Only today's value is printed; the others are in each bar's tooltip.
        h("div", { class: "bars", title: T("日別（API 換算）") }, days.map(([d, v], i) => h("div", { class: "bar" + (i === days.length - 1 ? " today" : ""), title: `${d} ${fmtUSD(v)}` },
          h("span", { style: `height:${Math.max(3, Math.round((v / max) * 44))}px` }), h("small", {}, i === days.length - 1 ? T("今日") : d)))));
    };
    loadUsage();
    const usageTimer = setInterval(loadUsage, 60000);
    bucket.push(() => clearInterval(usageTimer));
    settingsBox.addEventListener("toggle", async () => {
      if (!settingsBox.open || settingsBox.dataset.loaded) return;
      try {
        const rows = await dev(one).get("/hub/settings");
        settingsBox.dataset.loaded = "1";
        settingsBox.append(
          h("div", { class: "row brief-entry" },
            h("div", { class: "grow" }, h("div", {}, T("共通の注意")), h("div", { class: "sub" }, T("統括（MCP の start_session）が始めるセッションの依頼文の末尾に、毎回付ける文です。"))),
            h("button", { type: "button", class: "btn small", onclick: () => commonBrief(one) }, T("編集"))),
          h("div", { class: "row brief-entry" },
            h("div", { class: "grow" }, h("div", {}, T("外部の送り手")), h("div", { class: "sub" }, T("ポコや Grok など、あなたの入力をセッションに届けるプログラム。届いた文の吹き出しの色と名前。"))),
            h("button", { type: "button", class: "btn small", onclick: () => sendersDialog(one) }, T("編集"))),
          h("div", { class: "list" }, rows.map((r) => h("div", { class: "item", style: "cursor:default", title: r.help },
          h("div", { class: "grow" }, h("div", {}, r.label), h("div", { class: "sub" }, r.help)),
          h("span", { class: "chip" + (r.value === true ? " idle" : "") }, r.value === true ? "ON" : r.value === false ? "OFF" : String(r.value ?? "")))),
          h("p", { class: "muted small" }, T("変更は端末の TUI（, キー）から。ハブからは変更できません。"))));
      } catch (e) { toast(e.message); }
    });
  }
  // Checkboxes on the rows select sessions for bulk actions: put them on
  // the grid, archive (or unarchive), put them in a project, or generate
  // titles with claude -p. Keys are "<host>\t<session>": the selection can
  // span hosts, and each action goes to each session's own host.
  const selected = new Set();
  const selBar = h("div", { class: "sel-bar", hidden: true });
  const sel = {
    set: selected,
    toggle(k, on) { on ? selected.add(k) : selected.delete(k); paintSel(); render(); },
  };
  const picked = () => [...selected].map((k) => { const [d, sid] = k.split("\t"); return { d, sid }; });
  const bulk = async (label, fn) => {
    let ok = 0, ng = 0, lastErr = "";
    for (const { d, sid } of picked()) {
      try { await fn(d, sid); ok++; } catch (e) { ng++; lastErr = e.message; }
    }
    toast(T("{0}: {1} 件", label, ok) + (ng ? T("（失敗 {0} 件: {1}）", ng, lastErr) : ""));
    selected.clear();
    paintSel();
    refreshNow();
  };
  // A project is a name: sessions on several hosts can share one (each
  // host stores its members; the list and grid merge them by name).
  const setProject = () => {
    const d0 = picked()[0]?.d;
    if (!d0) return;
    const hosts = new Set(picked().map((p) => p.d));
    projectPicker(d0, { count: selected.size }, async (pname, color) => {
      await bulk(pname ? T("プロジェクト「{0}」に追加", pname) : T("プロジェクトから外す"),
        (d, sid) => dev(d).post(`/api/sessions/${encodeURIComponent(sid)}/project`, { project: pname }));
      if (!pname) return;
      // One color on every host the project now has.
      if (!color) color = ((await dev(d0).get("/api/projects").catch(() => [])) || []).find((p) => p.name === pname)?.color || "";
      if (color) { await Promise.all([...hosts].map((d) => dev(d).post("/api/projects/color", { project: pname, color }).catch(() => {}))); refreshNow(); }
    });
  };
  const genTitles = async () => {
    const byDev = new Map();
    for (const { d, sid } of picked()) { if (!byDev.has(d)) byDev.set(d, []); byDev.get(d).push(sid); }
    let ok = 0, lastErr = "";
    for (const [d, ids] of byDev) {
      for (let i = 0; i < ids.length; i += 10) {
        try { await dev(d).post("/api/titles", { sessionIds: ids.slice(i, i + 10) }); ok += Math.min(10, ids.length - i); }
        catch (e) { lastErr = e.message; }
      }
    }
    toast(ok ? T("タイトルを生成しています（claude -p, {0} 件）", ok) : T("生成できませんでした: ") + lastErr);
    selected.clear();
    paintSel();
    render();
  };
  const paintSel = () => {
    selBar.hidden = !selected.size;
    list.classList.toggle("selecting", selected.size > 0);
    if (!selected.size) return;
    const keys = picked().map(({ d, sid }) => d + ":" + sid);
    selBar.replaceChildren(
      h("b", {}, T("{0} 件選択", selected.size)),
      h("button", { class: "btn small", onclick: () => {
        keys.forEach((k) => gridList.put(k, true));
        toast(T("グリッドに追加しました")); selected.clear(); paintSel(); render();
      } }, icon("grid"), T("グリッドに追加")),
      h("button", { class: "btn small", onclick: () => {
        keys.forEach((k) => gridList.put(k, false));
        toast(T("グリッドから外しました")); selected.clear(); paintSel(); render();
      } }, T("グリッドから外す")),
      h("button", { class: "btn small", onclick: () => bulk(showArchived ? T("アーカイブ解除") : T("アーカイブ"),
        (d, sid) => dev(d).post(`/api/sessions/${encodeURIComponent(sid)}/archive`, { archived: !showArchived })) },
        showArchived ? T("アーカイブ解除") : T("アーカイブ")),
      h("button", { class: "btn small", title: T("複数のセッションを一つのプロジェクトにまとめる"), onclick: setProject }, icon("folder"), T("プロジェクト")),
      h("button", { class: "btn small", onclick: () => bulk(T("あとで見る"), (d, sid) => dev(d).post(`/api/sessions/${encodeURIComponent(sid)}/later`, { later: true })) }, icon("clock"), T("あとで見る")),
      h("button", { class: "btn small", title: T("claude -p でタイトルを生成"), onclick: genTitles }, T("タイトル生成")),
      h("span", { class: "grow" }),
      h("button", { class: "btn small", onclick: () => { for (const k of visible) selected.add(k); paintSel(); render(); } }, T("表示中を全選択")),
      h("button", { class: "btn small", onclick: () => { selected.clear(); paintSel(); render(); } }, T("選択解除")));
  };
  let visible = [];
  const treeNote = h("div", { class: "row host-note muted small", hidden: true });
  mount.append(h("div", { class: "page" + (opts.compact ? " compact" : "") },
    h("div", { class: "row" },
      h("h1", { class: "grow" }, single ? name : T("セッション")),
      one ? h("button", { class: "btn icon", title: T("この端末の Claude Code にログインし直す"), onclick: () => loginDialog(one), "aria-label": T("この端末の Claude Code にログインし直す") }, icon("key")) : null,
      one ? h("button", { class: "btn icon", title: T("この端末の ccdash collector を再起動（ホスト中のセッションは自動で再開）"), onclick: () => restartCollector(one), "aria-label": T("collector を再起動") }, icon("restart")) : null,
      h("button", { class: "btn", title: T("スキル・コマンドを新しいセッションで実行（TUI の S）"),
        onclick: () => {
          const hid = one || lastHost();
          if (!hid) return toast(T("接続中のホストがありません"));
          skillPicker(hid, recentCwds((last?.sessions || []).filter((s) => s._dev === hid)));
        } }, T("スキル実行")),
      h("button", { class: "btn primary", onclick: () => newSession(one || "") }, icon("plus"), T("新規セッション"))),
    single ? h("div", { class: "row host-note muted small" },
      h("span", { class: "grow" }, T("{0} のセッションだけを表示中", name)),
      h("button", { class: "btn small", onclick: () => {
        setHostFilter(ALL_HOSTS, !location.hash.startsWith("#/d/") || savedHostFilter() === single);
        if (location.hash.startsWith("#/d/")) location.hash = "#/s"; else refreshList();
      } }, T("すべてのホストを表示"))) : null,
    status, usageCard, approvals, spawns,
    tabs,
    h("div", { class: "row", style: "margin-bottom:8px" }, h("label", { class: "search grow" }, icon("search"), filter), orderBtn, liftBtn, archBtn),
    treeNote, selBar, list, more, settingsBox,
    one ? h("details", { class: "orch-settings-box" }, h("summary", {}, T("統括の設定")), orchDefaultsSection(one)) : null));

  let last = null, tab = loadTab(one || ALL_HOSTS), limit = 100, briefs = {}, briefsAt = 0, shownTab = null;
  const render = () => {
    if (!last) return;
    if (deferWhileSelecting(list, render)) return;
    const { sessions: every, ptys, infos } = last;
    const vix = viewIndex(viewDefs, every);
    const sessions = every.filter((s) => vix.has(viewSel, s));
    const multi = new Set(every.map((s) => s._dev)).size > 1 || !one;
    const live = new Set(ptys.filter((p) => p.alive).map((p) => p._dev + "\t" + p.key));
    const autoRepo = Object.values(infos).every((i) => i?.autoRepoTabs !== false);
    const groups = uniqueGroups(sessions, autoRepo);
    if (!groups.includes(tab)) tab = "";

    tabs.replaceChildren(...groups.map((g) => {
      const n = g ? sessions.filter((s) => groupOf(s) === g).length : sessions.length;
      const active = (s) => s.status === "active" || s.status === "idle";
      const mine = g ? sessions.filter((s) => groupOf(s) === g) : sessions;
      const running = mine.some(active);
      const fresh = mine.filter((s) => s.unseen).length;
      return h("button", {
        class: "tab" + (g === tab ? " on" : ""),
        onclick: () => { tab = g; limit = 100; saveTab(one || ALL_HOSTS, g); render(); },
      }, running ? h("span", { class: "dot on" }) : null, g || T("最新"), h("span", { class: "count" }, n),
        fresh ? h("span", { class: "count new", title: T("NEW {0} 件", fresh) }, fresh) : null);
    }));
    // Bring the active tab into view only when it changes, and only by
    // scrolling the strip sideways: scrollIntoView also scrolls the page,
    // which yanked a reader back up to the tabs on every 3 s refresh.
    if (shownTab !== tab) {
      shownTab = tab;
      revealInStrip(tabs, tabs.querySelector(".tab.on"));
    }

    // The parent links and the counts come from every session, whatever
    // the View, the tab or the search shows.
    const index = treeIndex(every);
    if (listSubtree && !index.byId.has(listSubtree.sid)) listSubtree = null; // archived, or its host left
    const under = listSubtree ? subtreeIds(every, listSubtree.sid, index) : null;
    treeNote.hidden = !under;
    if (under && treeNote.dataset.sid !== listSubtree.sid) {
      treeNote.dataset.sid = listSubtree.sid;
      treeNote.replaceChildren(
        h("span", { class: "grow" }, T("「{0}」とその子セッションだけを表示中", listSubtree.label)),
        h("button", { class: "btn small", onclick: () => { listSubtree = null; delete treeNote.dataset.sid; render(); } }, T("すべてのセッションを表示")));
    }
    const q = filter.value.trim().toLowerCase();
    const hit = (s) => !q || `${sessionTitle(s)} ${s.cwd} #${s.num} ${sref(s, s._dev)} ${groupOf(s)} ${s.project || ""} ${s._devName}`.toLowerCase().includes(q);
    // A subtree was asked for by name: it shows whole, whatever the View.
    const rows = listSort((under ? every.filter((s) => under.has(s.session_id)) : sessions)
      .filter((s) => !tab || groupOf(s) === tab)
      .filter(hit));
    const elsewhere = q && !under ? every.filter((s) => hit(s) && !vix.has(viewSel, s)).length : 0;
    // Read on every render: another browser may have flipped them (loadLook).
    const flat = recentOrderOn();
    orderBtn.classList.toggle("on", flat);
    // 新着を上に has nothing to lift in 更新順: what moved is on top already.
    liftBtn.hidden = flat;
    const lift = newFirstOn() && !flat;
    liftBtn.classList.toggle("on", lift);
    // The order, the bands and who hangs under whom: listOrder (orchtree).
    const folded = orchFolded();
    const entries = listOrder(rows, { flat, lift: lift && !showArchived, collapsed: folded });
    const ordered = entries.map((e) => e.s);
    const freshRows = ordered.filter((s) => s.unseen);
    const out = [];
    let bk = null;
    visible = ordered.slice(0, limit).map(sessKey);
    for (const e of entries.slice(0, limit)) {
      const s = e.s;
      // A project is one block across hosts: two hosts' "web" merge.
      const b = e.bucket || "d:" + dateBucket(s, flat);
      if (b !== bk) {
        bk = b;
        const members = e.bucket.startsWith("p:") ? ordered.filter((x) => x.project === s.project) : null;
        out.push(e.bucket === "new" ? h("div", { class: "bucket new" }, icon("bell"), T("新着 {0}", freshRows.length), h("span", { class: "grow" }),
          h("button", { type: "button", class: "btn small", title: T("新着をすべて既読にする"), onclick: (ev) => { ev.stopPropagation(); markAllSeen(freshRows); } }, T("すべて既読")))
          : e.bucket === "orch" ? h("div", { class: "bucket orch" }, T("統括"))
          : e.bucket === "later" ? h("div", { class: "bucket later" }, icon("clock"), T("あとで見る"))
          : members
          ? projectHeader(s.project, projectColorOf(s.project, s.project_color), members,
            // The project's directory: where its most recent session works
            // (on that session's host; the dialog can switch hosts).
            () => { const r = projectRecent(ordered, s.project); newSession(r._dev, { cwd: homeDir(r), project: s.project }); },
            async (delta) => {
              // Each host keeps its own order: move the project on all of them.
              const hosts = [...new Set(members.map((x) => x._dev))];
              try { await moveProject(s.project, delta, hosts, new Set(ordered.map((x) => x.project))); refreshNow(); } catch (err) { toast(err.message); }
            },
            // Its directory and note are per host: open on the host of
            // its most recent session (the dialog can switch).
            () => projectSettings(s.project, projectRecent(ordered, s.project)._dev),
            index.counts.get(members.find(isProjectOrch)?.session_id))
          : h("div", { class: "bucket" }, b.slice(2)));
      }
      const isFold = folded.has(s.session_id);
      out.push(sessionRow(s._dev, s, live.has(s._dev + "\t" + s.session_id), infos[s._dev], !tab, sel, briefs[sessKey(s)], multi ? s._devName : "", flat, {
        depth: e.depth, via: e.via,
        kids: index.counts.get(s.session_id),
        onKids: () => { limit = 100; showSubtree(listSubtree?.sid === s.session_id ? null : s, s._dev); },
        // A global orchestrator's own (no-project) children fold away.
        fold: e.bucket === "orch" && !flat && isTopOrch(s) && (index.kids.get(s.session_id) || []).some((c) => !c.project)
          ? { on: isFold, toggle: () => { setOrchFolded(s.session_id, !isFold); render(); } } : null,
      }));
    }
    list.replaceChildren(...(out.length ? out : [h("div", { class: "empty" }, q ? T("該当なし") : devs.some((d) => d.online) ? (viewNarrows() ? T("この View にセッションはありません") : T("セッションがありません")) : T("接続中のホストがありません"))]));
    more.replaceChildren(...[rows.length > limit
      ? h("button", { class: "btn", style: "margin-top:8px;width:100%", onclick: () => { limit += 100; render(); } }, T("さらに表示（残り {0}）", rows.length - limit)) : null,
      elsewhere ? h("div", { class: "row view-elsewhere" }, h("span", { class: "grow" }, T("ほかの View に {0} 件", elsewhere)),
        h("button", { class: "btn small", onclick: () => setView(VIEW_ALL) }, T("すべてから探す"))) : null].filter(Boolean));

    // Fresh spawns not yet tied to a session row.
    const byPid = new Map();
    for (const p of ptys) {
      const k = p._dev + "\t" + p.pid;
      if (!byPid.has(k)) byPid.set(k, []);
      byPid.get(k).push(p);
    }
    const fresh = [...byPid.values()].filter((ps) => ps.every((p) => p.key.startsWith("pid-"))).map((ps) => ps[0])
      .filter((p) => vix.has(viewSel, p));
    // A spawn can wait on a dialog before claude registers a session (the
    // folder-trust question in a new folder): show it, open it to answer.
    spawns.replaceChildren(...(fresh.length ? [h("h2", {}, T("起動中（未登録）")), h("div", { class: "list" },
      fresh.map((p) => h("div", { class: "item srow", onclick: () => (location.hash = `#/d/${p._dev}/p/${encodeURIComponent(p.key)}`) },
        h("div", { class: "grow" },
          h("div", { class: "title mono" }, p.cwd ? p.cwd.split("/").filter(Boolean).pop() : p.key),
          p.prompt ? h("div", { class: "muted small" }, p.prompt) : null),
        h("div", { class: "srow-tail" }, multi ? h("span", { class: "chip host" }, deviceCache.get(p._dev)?.name || p._dev) : null,
          p.prompt ? h("span", { class: "chip pend" }, T("要対応")) : h("span", { class: "chip live" }, "live")))))] : []));
  };
  filter.addEventListener("input", render);
  listRepaint = render;
  onView(() => { limit = 100; selected.clear(); paintSel(); render(); paintApprovals(); }, bucket);
  bucket.push(() => { if (listRepaint === render) listRepaint = null; });
  const markAllSeen = async (rows) => {
    await Promise.all(rows.map((s) => dev(s._dev).post(`/api/sessions/${encodeURIComponent(s.session_id)}/seen`, {}).catch(() => {})));
    toast(T("{0} 件を既読にしました", rows.length));
    refreshNow();
  };

  // One box per host for approvals, so each keeps its own redraw signature.
  const apBoxes = new Map();
  let paintApprovals = () => {};
  const refreshNow = () => tick();
  const tick = async () => {
    if (!one) { try { devs = await onlineDevices(); } catch {} }
    const ids = one ? [one] : devs.filter((d) => d.online).map((d) => d.id);
    const per = await Promise.all(ids.map(async (id) => {
      const d = dev(id);
      try {
        const [sessions, aps, ptys, info] = await Promise.all([
          d.get(showArchived ? "/api/sessions?archived=1" : "/api/sessions").then((x) => x || []), d.get("/api/approvals").then((x) => x || []),
          d.get("/pty/").then((x) => x || []).catch(() => []), deviceInfo(id),
        ]);
        return { id, sessions, aps, ptys, info };
      } catch (e) {
        if (one) throw e;
        return null; // a host that drops mid-poll leaves the list, not the page
      }
    }));
    const sessions = [], ptys = [], infos = {};
    const nameOf = (id) => deviceCache.get(id)?.name || id;
    for (const r of per.filter(Boolean)) {
      for (const s of r.sessions) sessions.push(Object.assign(s, { _dev: r.id, _devName: nameOf(r.id) }));
      for (const p of r.ptys) ptys.push(Object.assign(p, { _dev: r.id }));
      infos[r.id] = r.info;
    }
    unifyProjectColors(sessions);
    last = { sessions, ptys, infos };
    // Model / context / cost per row: a transcript scan, so not every tick.
    if (Date.now() - briefsAt > 30000) {
      briefsAt = Date.now();
      Promise.all(ids.map((id) => dev(id).get(showArchived ? "/api/usage/sessions?archived=1" : "/api/usage/sessions")
        .then((b) => Object.entries(b || {}).map(([sid, v]) => [id + "\t" + sid, v])).catch(() => [])))
        .then((xs) => { briefs = Object.fromEntries(xs.flat()); render(); });
    }
    if (one && infos[one]) {
      const info = infos[one];
      status.textContent = (info.hostname && info.hostname !== name ? info.hostname + " · " : "") + `ccdash ${info.version}` +
        (info.attachEnabled ? "" : T(" · attach OFF（閲覧のみ）")) + (info.approveEnabled ? "" : T(" · 承認 OFF"));
    } else {
      const off = devs.filter((d) => !d.online).map((d) => d.name);
      status.textContent = off.length ? T("オフライン: {0}", off.join(", ")) : "";
    }
    for (const r of per.filter(Boolean)) if (!apBoxes.has(r.id)) { const el = h("div"); apBoxes.set(r.id, el); approvals.append(el); }
    paintApprovals = () => {
      const vix = viewIndex(viewDefs, sessions);
      const byId = new Map(sessions.map((s) => [s.session_id, s]));
      for (const r of per.filter(Boolean)) if (apBoxes.has(r.id)) renderApprovals(apBoxes.get(r.id), r.id,
        r.aps.filter((a) => !byId.has(a.session_id) || vix.has(viewSel, byId.get(a.session_id))), r.sessions, one ? "" : nameOf(r.id));
    };
    paintApprovals();
    for (const [id, el] of apBoxes) if (!ids.includes(id)) { el.remove(); apBoxes.delete(id); }
    render();
  };
  every(3000, tick, bucket);
}

// lastHost: the host a new session starts on by default — the last one
// used for a new session, else the first online one.
function lastHost() {
  let v = "";
  try { v = localStorage.getItem("ccdash.newSessionHost") || ""; } catch {}
  const ds = [...deviceCache.values()];
  if (v && ds.some((d) => d.id === v && d.online)) return v;
  return ds.find((d) => d.online)?.id || v;
}

// restartCollector re-execs the device's collector (POST /api/restart). The
// claudes it hosts are stopped and resumed by the new process; the tunnel
// drops for a few seconds meanwhile. The default is to schedule it
// ({"when":"idle"}): the collector waits until none of them is busy, and
// the header's small mark says so meanwhile (pollRestartMark). Right now is
// the other choice, after a list of what it cuts off (restartNowDialog).
async function restartCollector(id) {
  // A collector older than scheduled restarts has no GET /api/restart (and
  // would take {"when":"idle"} as "now"): offer only the immediate one.
  const rs = await dev(id).get("/api/restart").catch(() => null);
  if (!rs) return restartNowDialog(id, null);
  if (rs.pending) return restartPendingDialog(id, rs);
  dialog((body, close) => {
    const later = h("button", { class: "btn primary", type: "button" }, T("作業が終わったら再起動"));
    later.addEventListener("click", async () => {
      later.disabled = true;
      try {
        const r = await dev(id).post("/api/restart", { when: "idle", by: "portal" });
        const n = r?.waiting?.length || 0;
        close();
        toast(n ? T("再起動を予約しました。作業中の {0} 件が終わり次第、再起動します", n) : T("再起動を予約しました。まもなく再起動します"), 6000);
        setTimeout(pollRestartMark, RESTART_MARK_LAG);
      } catch (e) { toast(e.message); later.disabled = false; }
    });
    body.append(h("h1", {}, T("この端末の ccdash を再起動しますか？")),
      h("div", { class: "muted small" }, restartResumes(rs) + T("数秒〜数十秒、この端末に接続できなくなります。")),
      h("ul", { class: "small restart-choices" },
        h("li", {}, h("b", {}, T("作業が終わったら再起動")), T("：作業の途中のセッションが無くなってから再起動します。途中で切れる作業はありません（2 時間で終わらなければ取りやめ）。")),
        h("li", {}, h("b", {}, T("今すぐ再起動")), T("：途中で切れるセッションを確かめてから再起動します。"))),
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("やめる")),
        h("button", { class: "btn danger", type: "button", onclick: () => { close(); restartNowDialog(id, rs, () => restartCollector(id)); } }, T("今すぐ再起動…")), later));
  });
}

const restartResumes = (rs) => T("ホスト中のセッション {0} 件はいったん止まり、自動で再開されます。", rs.hosted) +
  (rs.archived ? T("アーカイブ済みで待機中の {0} 件は再開しません（開けば再開できます）。", rs.archived) : "") +
  (rs.unregistered ? T("まだ最初のメッセージ前の {0} 件は再開されません。", rs.unregistered) : "");

// restartRows: the sessions a restart waits for or cuts off; each leads to
// its chat, so the operator can finish or answer it.
function restartRows(id, rows, close) {
  return h("div", { class: "restart-rows" }, ...rows.map((b) => h("a", { href: `#/d/${id}/s/${encodeURIComponent(b.session_id)}`, onclick: close },
    h("b", {}, (b.num ? sref({ num: b.num }, id) : "") || (b.session_id || "").slice(0, 8)), h("span", { class: "grow" }, b.title || ""), h("span", { class: "muted small" }, tr(b.why)))));
}
const restartWork = (rows) => (rows || []).filter((b) => b.kind !== "ask");
const restartAsk = (rows) => (rows || []).filter((b) => b.kind === "ask");

// restartPendingDialog: the device already has a restart scheduled.
function restartPendingDialog(id, rs) {
  dialog((body, close) => {
    const cancel = h("button", { class: "btn", type: "button" }, T("予約を取り消す"));
    cancel.addEventListener("click", async () => {
      cancel.disabled = true;
      try { await dev(id).del("/api/restart"); close(); toast(T("再起動の予約を取り消しました")); restartMarkDrop(id); }
      catch (e) { toast(e.message); cancel.disabled = false; }
    });
    const work = restartWork(rs.waiting), ask = restartAsk(rs.waiting);
    const until = rs.deadline ? new Date(rs.deadline).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
    body.append(h("h1", {}, T("{0} の ccdash は再起動待ちです", deviceCache.get(id)?.name || T("この端末"))),
      h("div", { class: "muted small" }, work.length + ask.length ? T("次のセッションが終わると再起動します。{0} までに終わらなければ取りやめます。", until) : T("まもなく再起動します。")),
      work.length ? h("h2", {}, T("作業中 {0}", work.length)) : null, work.length ? restartRows(id, work, close) : null,
      ask.length ? h("h2", {}, T("答えを待っている {0}", ask.length)) : null, ask.length ? restartRows(id, ask, close) : null,
      h("div", { class: "actions" }, cancel,
        h("button", { class: "btn danger", type: "button", onclick: () => { close(); restartNowDialog(id, rs, () => restartPendingDialog(id, rs)); } }, T("今すぐ再起動…")),
        h("button", { class: "btn primary", value: "cancel", formnovalidate: true }, T("閉じる"))));
  });
}

// restartNowDialog asks once more, naming what is cut off. rs.busy is there
// on a collector that tells those sessions to go on (restart.go); an older
// one only resumes them. back reopens the dialog it came from.
async function restartNowDialog(id, rs, back) {
  if (rs) rs = await dev(id).get("/api/restart").catch(() => rs); // as of now
  dialog((body, close) => {
    const now = h("button", { class: "btn danger solid", type: "button" }, T("今すぐ再起動"));
    now.addEventListener("click", async () => {
      now.disabled = true;
      try {
        const r = await dev(id).post("/api/restart", {});
        close();
        toast(T("再起動しています… {0} 件を再開します", r?.resuming ?? 0), 6000);
        restartMarkDrop(id);
      } catch (e) { toast(e.message); now.disabled = false; }
    });
    const knows = Array.isArray(rs?.busy);
    const work = restartWork(knows ? rs.busy : rs?.waiting), ask = restartAsk(knows ? rs.busy : []);
    body.append(h("h1", {}, work.length + ask.length ? T("作業の途中でも、今すぐ再起動しますか？") : T("今すぐ再起動しますか？")),
      !knows ? h("p", { class: "muted small" }, T("この端末の ccdash は古いため、途中で切れたセッションに続きは頼まれません。応答中の内容は中断されます。")) : null,
      work.length ? h("h2", {}, knows ? T("途中で切れる {0} 件: 再開して、続きを自動で頼みます", work.length) : T("途中で切れる {0} 件", work.length)) : null,
      work.length ? restartRows(id, work, close) : null,
      ask.length ? h("h2", {}, T("確認の画面が消える {0} 件: 再開して、要対応にします", ask.length)) : null,
      ask.length ? restartRows(id, ask, close) : null,
      knows ? h("div", { class: "muted small" }, T("ほかの {0} 件は、待機中のまま再開します。", Math.max(0, rs.hosted - work.length - ask.length))) : null,
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel", formnovalidate: true, onclick: () => { if (back) setTimeout(back, 0); } }, back ? T("戻る") : T("やめる")), now));
  });
}

// ---- restart mark ----
// A device with a restart scheduled, or one that has just restarted, is a
// small mark in the header: how many sessions it waits for, then what the
// restart did. Pressing it opens the list. The hub carries the state per
// device (/api/devices → restart). A finished restart shows for ten
// minutes, or — when a session did not come back — until it is opened.
const RESTART_MARK_LAG = 4500; // the hub's copy lags its watch poll
const RESTART_RESULT_MS = 10 * 60000;
const restartMarkHold = new Map(); // device id → until (ms): hide its schedule
const restartSeenKey = "ccdash.restartSeen";
function restartMarkDrop(id) {
  restartMarkHold.set(id, Date.now() + RESTART_MARK_LAG + 5000);
  pollRestartMark();
}
const restartSeen = () => { try { return JSON.parse(localStorage.getItem(restartSeenKey) || "{}") || {}; } catch { return {}; } };
function restartNews(d) {
  const r = d.restart?.result;
  if (!r?.done || restartSeen()[d.id] === r.at) return null;
  if (r.failed?.length) return r;
  return Date.now() - new Date(r.at) < RESTART_RESULT_MS && (r.continued?.length || r.asked?.length) ? r : null;
}

function restartResultDialog(d, r) {
  try { localStorage.setItem(restartSeenKey, JSON.stringify({ ...restartSeen(), [d.id]: r.at })); } catch {}
  pollRestartMark();
  dialog((body, close) => {
    const part = (title, rows) => rows?.length ? [h("h2", {}, title), restartRows(d.id, rows, close)] : [];
    body.append(h("h1", {}, T("{0} の ccdash は再起動しました", d.name || d.id)),
      h("div", { class: "muted small" }, T("{0} 件を再開しました。", r.resumed)),
      ...part(T("続きを頼んだ {0} 件", r.continued?.length), r.continued),
      ...part(T("確認の画面が消えた {0} 件", r.asked?.length), r.asked),
      ...part(T("再開できなかった {0} 件", r.failed?.length), r.failed),
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

async function pollRestartMark() {
  let ds;
  try { ds = await api("/api/devices"); } catch { return; }
  paintLoginBar(ds);
  const mark = $("#restartmark");
  const pend = ds.filter((d) => d.restart?.pending && !(restartMarkHold.get(d.id) > Date.now()));
  const news = ds.map((d) => [d, restartNews(d)]).filter(([, r]) => r);
  mark.hidden = !pend.length && !news.length;
  if (mark.hidden) return;
  const waits = pend.reduce((n, d) => n + (d.restart.waiting || []).length, 0);
  const failed = news.reduce((n, [, r]) => n + (r.failed || []).length, 0);
  const [word, n] = pend.length ? [T("再起動待ち"), waits] : [T("再起動しました"), failed];
  const tail = pend.length ? (n ? " " + n : "") : n ? " · " + T("失敗 {0}", n) : "";
  const label = word + tail + ": " + (pend.length ? pend : news.map(([d]) => d)).map((d) => d.name).join(", ");
  mark.title = label;
  mark.setAttribute("aria-label", label);
  mark.classList.toggle("bad", !pend.length && failed > 0);
  mark.replaceChildren(icon("restart"), h("span", { class: "hide-sm" }, word), tail);
  mark.onclick = () => {
    if (!pend.length) return restartResultDialog(...news[0]);
    const open = (d) => dev(d.id).get("/api/restart").then((rs) => rs.pending ? restartPendingDialog(d.id, rs) : pollRestartMark()).catch((e) => toast(e.message));
    if (pend.length === 1) return open(pend[0]);
    dialog((body, close) => body.append(h("h1", {}, T("再起動待ちの端末")),
      h("div", { class: "view-list" }, ...pend.map((d) => h("button", { type: "button", class: "view-row", onclick: () => { close(); open(d); } },
        h("span", { class: "grow" }, d.name), h("span", { class: "muted small" }, T("待ち {0}", (d.restart.waiting || []).length))))),
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる")))));
  };
}

// ---- login bar / sign-in (docs/decisions/0010-relogin.md) ----
// Claude Code keeps one login per machine. When it stops working, the
// device's collector flags the sessions stopped on "Login expired · Please
// run /login" and the hub carries the machine's state (/api/devices →
// login). The bar names the machine; its button runs the sign-in on that
// machine: the collector starts `claude auth login`, the dialog shows the
// URL (open / copy) and takes the code back. The URL and the code never
// leave this dialog (no toast, no storage).
const LOGIN_REASON = "ログイン切れ";
const loginBarHold = new Map(); // device id → until (ms): hide its note
function paintLoginBar(ds) {
  const bar = $("#loginbar");
  if (!bar) return;
  const due = ds.filter((d) => d.online && d.login && (d.login.expired || d.login.soon) && !(loginBarHold.get(d.id) > Date.now()));
  bar.hidden = !due.length;
  bar.replaceChildren(...due.map((d) => {
    const l = d.login;
    const go = h("button", { class: "btn primary", type: "button" }, T("ログインし直す"));
    go.addEventListener("click", () => loginDialog(d.id, d.name));
    const who = ds.length > 1 ? d.name + T(" の ") : "";
    const title = l.expired ? who + T("Claude Code のログインが切れています") : who + T("Claude Code のログインの期限が近づいています");
    const ss = l.sessions || [];
    const detail = l.expired
      ? (ss.length ? T("止まっているセッション（{0} 件）:", ss.length) : T("このマシンの Claude Code が使えません。"))
      : T("期限: {0}", fmtDateTime(l.expires_at));
    const links = ss.slice(0, 6).map((x) => {
      const ref = (x.num ? sref({ num: x.num }, d.id) : "") || x.session_id.slice(0, 8);
      return h("a", { class: "rn-wait", href: `#/d/${d.id}/s/${encodeURIComponent(x.session_id)}`, title: x.title || "" },
        h("b", {}, ref), x.title ? h("span", { class: "rn-wait-title" }, " — " + x.title) : null);
    });
    return h("div", { class: "restart-note login-note", role: "status" }, icon("key"),
      h("div", { class: "grow" },
        h("div", { class: "rn-title" }, title),
        h("div", { class: "muted small" }, detail, links.length ? h("div", { class: "rn-waits" }, ...links) : null)),
      go);
  }));
}

function fmtDateTime(v) {
  const t = new Date(v);
  if (isNaN(t)) return "";
  return t.toLocaleString(LANG === "en" ? "en" : "ja-JP", { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

// loginDialog runs the sign-in on device id. Closing it before the end
// cancels the sign-in there.
async function loginDialog(id, name) {
  name = name || await deviceName(id);
  let flow = null, finished = false;
  const step = h("div", { class: "login-steps" }, h("div", { class: "muted small" }, T("ログインを始めています…")));
  // The login now: when it reaches its limit (for logging in before that).
  const now = h("div", { class: "muted small", hidden: true });
  dev(id).get("/api/login").then((st) => {
    if (st?.expired) now.textContent = T("今のログインは切れています。");
    else if (st?.expires_at) now.textContent = T("今のログインの期限: {0}", fmtDateTime(st.expires_at));
    now.hidden = !now.textContent;
  }).catch(() => {});
  const dlg = dialog((body, close) => {
    body.append(h("h1", {}, T("{0} の Claude Code にログインし直す", name)),
      h("div", { class: "muted small" }, T("このマシンでログインし直すと、このマシンのセッションはすべて使えるようになります。")),
      now,
      step,
      h("div", { class: "actions" }, h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("閉じる"))));
  });
  const onClose = () => {
    dlg.removeEventListener("close", onClose);
    if (flow && !finished) dev(id).post("/api/login/cancel", {}).catch(() => {});
  };
  dlg.addEventListener("close", onClose);

  const fail = (msg, old) => {
    finished = true;
    const again = h("button", { class: "btn primary", type: "button" }, T("やり直す"));
    again.addEventListener("click", () => { dlg.close(); loginDialog(id, name); });
    step.replaceChildren(h("div", { class: "login-err" }, msg), old ? null : h("div", { class: "actions" }, again));
  };
  const done = (f) => {
    finished = true;
    loginBarHold.set(id, Date.now() + 10000);
    setTimeout(pollRestartMark, 500);
    const refs = (xs) => (xs || []).join(" ");
    step.replaceChildren(
      h("div", { class: "login-ok" }, icon("check"), " ", f.account ? T("{0} でログインしました", f.account) : T("ログインしました")),
      f.resumed?.length ? h("div", { class: "small" }, T("続きを指示したセッション: {0}", refs(f.resumed))) : null,
      f.left?.length ? h("div", { class: "small" }, T("続きを送ってほしいセッション: {0}（ccdash の外で動いているか、作業中でした）", refs(f.left))) : null);
  };
  const show = (f) => {
    flow = f;
    if (f.state === "done") return done(f);
    if (f.state === "failed" || f.state === "cancelled") return fail(f.error ? tr(f.error) : T("ログインできませんでした"));
    if (f.state !== "url" || !f.url) return fail(T("ログインの URL が出ませんでした。このマシンで claude が動くか確かめてください。"));
    const open = h("a", { class: "btn primary", href: f.url, target: "_blank", rel: "noopener noreferrer" }, icon("open"), " ", T("ログインのページを開く"));
    const cp = h("button", { class: "btn", type: "button" }, T("URL をコピー"));
    cp.addEventListener("click", () => copy(f.url));
    const code = h("input", { type: "text", class: "login-code", autocomplete: "off", autocapitalize: "off", spellcheck: "false",
      placeholder: T("コードを貼り付け") });
    const send = h("button", { class: "btn primary", type: "button" }, T("送る"));
    const submit = async () => {
      const v = code.value.trim();
      if (!v) return code.focus();
      send.disabled = code.disabled = true;
      send.textContent = T("確かめています…");
      try {
        const r = await dev(id).post("/api/login/code", { id: f.id, code: v });
        if (r.state === "exchanging") return pollFlow();
        show(r);
      } catch (e) {
        send.disabled = code.disabled = false;
        send.textContent = T("送る");
        toast(e.message);
      }
    };
    send.addEventListener("click", submit);
    code.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.isComposing) { e.preventDefault(); submit(); } });
    step.replaceChildren(
      h("div", { class: "login-step" }, h("b", {}, "1. "), T("ページを開いて、ログインを許可してください（スマホのブラウザでもかまいません）。"),
        h("div", { class: "login-url" }, f.url),
        h("div", { class: "row-btns" }, open, cp)),
      h("div", { class: "login-step" }, h("b", {}, "2. "), T("表示されたコードを貼り付けて送ってください。"),
        h("div", { class: "row-btns" }, code, send)));
  };
  const pollFlow = async () => {
    for (let i = 0; i < 40 && dlg.open; i++) {
      await new Promise((r) => setTimeout(r, 1500));
      const st = await dev(id).get("/api/login").catch(() => null);
      const f = st?.flow;
      if (f && f.id === flow?.id && f.state !== "exchanging") return show(f);
    }
    if (dlg.open) fail(T("ログインの結果がわかりませんでした。しばらくしてから状態を確かめてください。"));
  };
  try {
    show(await dev(id).post("/api/login/start", {}));
  } catch (e) {
    // An older collector has no /api/login/start.
    if (e.status === 404 || (e.status === 403 && /^not available through the hub$/.test(e.message))) {
      fail(T("{0} の ccdash は古いため、ここからはログインできません。ccdash を更新するか、そのマシンのセッションで /login を実行してください。", name), true);
    } else fail(e.message);
  }
}

// loginCard: in a session's chat, a card when the session stopped on the
// login error (the collector's mark, or — for an older collector — the
// transcript's last reply).
function loginCard(id, session, items, hosted) {
  const marked = session?.attention === "needs_you" && session.attention_reason === LOGIN_REASON;
  const last = items?.length ? items[items.length - 1] : null;
  const said = last?.kind === "assistant" && /Please run \/login|Login expired/.test(last.text || "");
  if (!marked && !said) return null;
  const go = h("button", { class: "btn primary", type: "button" }, icon("key"), " ", T("ログインし直す"));
  go.addEventListener("click", () => loginDialog(id));
  return h("div", { class: "restart-note login-note chat-login" }, icon("key"),
    h("div", { class: "grow" },
      h("div", { class: "rn-title" }, T("Claude Code のログインが切れています")),
      h("div", { class: "muted small" }, hosted ? T("ログインし直すと、このセッションに続きを指示します。") : T("ログインし直したら、このセッションに続きを送ってください。"))),
    go);
}

// ---- working beam ----
// While Claude is mid-turn, a gradient comet circles the session's row or
// tile (see .beam in app.css): a conic gradient, masked to a thin ring.
// The gradient is drawn once on a square the size of the box's diagonal
// and turned by transform: rotate — a compositor animation, no repaint per
// frame. The angle keyframes are computed so the comet's head moves along
// the edge at one speed, whatever the box's shape (a plain spin crawls
// along the long sides). Phase follows the clock, so a row rebuilt by a
// refresh carries on where the old one was.
const BEAM_MS = 3200;
const beamOff = () => document.documentElement.classList.contains("no-beam") || matchMedia("(prefers-reduced-motion: reduce)").matches;
const beamRO = new ResizeObserver((entries) => {
  for (const e of entries) {
    if (!e.target.isConnected) { beamRO.unobserve(e.target); stopBeam(e.target); continue; }
    runBeam(e.target);
  }
});
function stopBeam(b) { b._anim?.cancel(); b._anim = null; }
// beamKeyframes: rotate angles (clockwise from 12 o'clock) that aim at
// evenly spaced points round a w×h box, starting at the top centre.
function beamKeyframes(w, ht, n = 72) {
  const P = 2 * (w + ht);
  const at = (d) => { // point at distance d clockwise from the top centre, relative to the centre
    d = (d + w / 2) % P;
    if (d < w) return [d - w / 2, -ht / 2];
    if ((d -= w) < ht) return [w / 2, d - ht / 2];
    if ((d -= ht) < w) return [w / 2 - d, ht / 2];
    return [-w / 2, ht / 2 - (d - w)];
  };
  const out = [];
  let prev = 0;
  for (let k = 0; k <= n; k++) {
    const [x, y] = at((P * k) / n);
    let deg = (Math.atan2(x, -y) * 180) / Math.PI;
    while (deg < prev - 1e-6) deg += 360; // keep turning one way
    if (k === n) deg = 360;
    out.push({ transform: `rotate(${deg}deg)`, offset: k / n });
    prev = deg;
  }
  return out;
}
function runBeam(b) {
  stopBeam(b);
  const w = b.clientWidth, ht = b.clientHeight, i = b.firstChild;
  if (!w || !ht || !i) return;
  const D = Math.ceil(Math.hypot(w, ht)) + 4;
  Object.assign(i.style, { width: D + "px", height: D + "px", marginLeft: -D / 2 + "px", marginTop: -D / 2 + "px" });
  if (beamOff()) return;
  b._anim = i.animate(beamKeyframes(w, ht), { duration: BEAM_MS, iterations: Infinity, easing: "linear" });
  b._anim.currentTime = Date.now() % BEAM_MS;
}
function beamEl() {
  const b = h("span", { class: "beam", "aria-hidden": "true" }, h("i"));
  beamRO.observe(b); // fires once laid out → runBeam
  return b;
}
const refreshBeams = () => document.querySelectorAll(".beam").forEach(runBeam);
// setBeam lights or puts out the beam on a box that stays mounted across
// refreshes (a grid tile, the chat header), keeping a running one going.
function setBeam(el, on) {
  if (on && !el.classList.contains("working")) el.append(beamEl());
  else if (!on) el.querySelector(":scope > .beam")?.remove();
  el.classList.toggle("working", on);
}

// statusTag: a session's state as a dot + Japanese word (docs/design.md:
// status is words, not English pills).
const STATUS_JA = { active: T("作業中"), idle: T("待機中"), recent: T("停止"), stopped: T("停止") };
function statusTag(st) {
  return h("span", { class: "stat " + st }, h("i"), STATUS_JA[st] || st);
}

// recentReply mirrors model.Session.RecentReply: finished a turn within
// RECENT_REPLY_MS and already seen — NEW is gone, a quiet "返信 3分前" stays.
const RECENT_REPLY_MS = 30 * 60 * 1000;
// SEEN_DWELL_MS: how long an open chat must be looked at before it counts
// as seen (twin of seenDwell in internal/tui). engagedTile is the grid tile
// last clicked / focused — the only tile that can become seen.
const SEEN_DWELL_MS = 3000;
// ANSWER_PATH: the device routes that carry the operator's answer to a
// session (typed text / keys, an approval's allow or deny).
const ANSWER_PATH = /^\/(pty\/[^/]+\/input|approvals\/[^/]+\/decide)$/;
let engagedTile = null;
function recentReply(s) {
  return !!s && !s.unseen && s.status !== "active" && s.attention !== "needs_you" && !s.pending_count &&
    !!s.last_activity && Date.now() - new Date(s.last_activity).getTime() < RECENT_REPLY_MS;
}
// freshChip: NEW (unread progress, with how long ago it moved) or
// "返信 3分前" (recently replied, seen).
function freshChip(s) {
  if (s?.unseen) return h("span", { class: "chip new", title: T("最後に見た後に進捗あり") }, "NEW" + (s.last_activity ? " · " + rel(s.last_activity) : ""));
  if (recentReply(s)) return h("span", { class: "chip recent", title: T("最近返信あり（既読）") }, T("返信 ") + rel(s.last_activity));
  return null;
}

// justNew: a session that turned unread a moment ago flashes once (its row
// and its grid tile): this browser saw it go unread just now, and it moved
// within the last minute — so opening a page doesn't light up everything
// that has been unread for an hour.
const newSince = new Map(); // "dev\tsid" → when this browser first saw it unread
function justNew(dev, s) {
  const k = dev + "\t" + s?.session_id;
  if (!s?.unseen) { newSince.delete(k); return false; }
  if (!newSince.has(k)) newSince.set(k, Date.now() - new Date(s.last_activity || 0).getTime() < 60000 ? Date.now() : 0);
  return Date.now() - newSince.get(k) < NEW_FLASH_MS;
}
const NEW_FLASH_MS = 2400;

// projectChip: in 更新順 there is no project band over a row, so the row
// names its project itself, in the project's color.
// ---- orchestrator roles (docs/decisions/0009-orchestrator.md §7, §10) ----
// A session the operator made an orchestrator: ccdash starts and resumes it
// with the role's rules, without the working tools, on the role's model.
// ROLE_LABEL is the badge on its row and chat header (the Android app's
// roleLabel is the twin).
const ROLE_BAR_MIN = 560; // px: the narrowest chat header that still shows the badge
const ROLE_LABEL = { [ROLE_ORCH]: T("統括"), [ROLE_PROJECT_ORCH]: T("プロジェクト統括") };
function roleTitle(s) {
  if (s?.role === ROLE_ORCH) return T("全体の統括: 依頼を受けてセッションに渡し、見守って報告します");
  if (s?.role === ROLE_PROJECT_ORCH) return T("プロジェクト「{0}」の統括: このプロジェクトのセッションを見守ります", s.project || "");
  return "";
}
function roleChip(s) {
  return ROLE_LABEL[s?.role] ? h("span", { class: "chip role", title: roleTitle(s) }, ROLE_LABEL[s.role]) : null;
}

// agentChip says a session runs something other than Claude Code (Session.agent).
const isCodex = (s) => s?.agent === "codex";
function agentChip(s) {
  return isCodex(s) ? h("span", { class: "chip role", title: T("OpenAI の Codex が動かすセッション") }, "Codex") : null;
}

// roleSettings reads what a host does to an orchestrator: the tools it
// takes away and the model / effort it starts with. old = the host's
// ccdash predates roles (its /hub/settings has no orchestrator_deny).
async function roleSettings(id) {
  const rows = await dev(id).get("/hub/settings").catch(() => null);
  const val = (k) => { const v = rows?.find?.((r) => r.key === k)?.value; return typeof v === "string" && v !== "default" ? v : ""; };
  return { old: !Array.isArray(rows) || !rows.some((r) => r.key === "orchestrator_deny"),
    deny: val("orchestrator_deny"), model: val("orchestrator_model"), effort: val("orchestrator_effort") };
}

// roleExplain is the short text under the role controls: what changes.
function roleExplain(rs) {
  return T("統括にすると、起動・再開のたびに ccdash が統括のルールを渡し、作業用の道具（{0}）を外し、モデルを {1}・effort を {2} にします。作業は自分でせず、ほかのセッションに渡す役です。",
    rs.deny ? rs.deny.split(/\s+/).join("・") : T("なし"), rs.model || T("既定"), rs.effort || T("既定"));
}

// setRole posts a role change and, when the session is running under
// ccdash, offers the restart that makes it take effect.
async function setRole(id, s, body, done, refresh) {
  const d = dev(id), sid = s.session_id;
  let r;
  try { r = await d.post(`/api/sessions/${encodeURIComponent(sid)}/role`, body); }
  catch (e) { toast(e.message, 5000); return; }
  refresh?.();
  if (!r?.restart_needed && !r?.restart_needed_from) { toast(done); return; }
  const restart = async (key) => {
    try { await d.post(`/pty/${encodeURIComponent(key)}/restart`, {}); }
    catch (e) { toast(e.message, 5000); return false; }
    return true;
  };
  dialog((bodyEl, close) => {
    const go = h("button", { type: "button", class: "btn primary", onclick: async () => {
      go.disabled = true;
      let ok = true;
      if (r.restart_needed) ok = await restart(sid);
      if (ok && r.restart_needed_from && body.from) ok = await restart(body.from);
      close();
      if (ok) toast(T("再起動しました"));
      setTimeout(() => refresh?.(), 800);
    } }, T("再起動して反映"));
    bodyEl.append(h("h1", {}, done),
      h("p", {}, T("このセッションはいま ccdash の上で動いています。役割（統括のルール・外す道具・モデル）は、次に起動し直したときから反映されます。")),
      h("p", { class: "muted small" }, T("再起動は claude を終了して claude --resume で起動し直します。会話は残りますが、応答中の内容は中断されます。")),
      h("div", { class: "actions" }, h("button", { class: "btn" }, T("あとで")), go));
  });
}

// roleTakeover picks the orchestrator this session takes over from: its
// role and its children move over in one step.
function roleTakeover(id, s, refresh) {
  dialog(async (body, close) => {
    body.append(h("h1", {}, T("統括を引き継ぐ")),
      h("p", { class: "muted small" }, T("選んだ統括の役割と、その子セッションを、このセッション（{0}）に移します。元のセッションは統括ではなくなります。", (s.num ? sref(s, id) + " " : "") + sessionTitle(s))));
    const list = h("div", { class: "col role-pick" }, h("p", { class: "muted small" }, T("読み込み中…")));
    body.append(list, h("div", { class: "actions" }, h("button", { class: "btn" }, T("キャンセル"))));
    let all = [];
    try { all = (await dev(id).get("/api/sessions")) || []; } catch (e) { list.replaceChildren(h("p", { class: "attach-off small" }, e.message)); return; }
    const from = all.filter((x) => ROLE_LABEL[x.role] && x.session_id !== s.session_id);
    if (!from.length) { list.replaceChildren(h("p", { class: "muted" }, T("このホストに、引き継げる統括がありません。"))); return; }
    list.replaceChildren(...from.map((x) => h("button", { type: "button", class: "btn role-from", onclick: () => {
      if (x.role === ROLE_PROJECT_ORCH && !s.project) { toast(T("先に、このセッションをプロジェクト「{0}」に入れてください", x.project || ""), 5000); return; }
      close();
      setRole(id, s, { from: x.session_id }, T("統括を引き継ぎました"), refresh);
    } }, h("span", { class: "num" }, sref(x, id)), h("span", { class: "grow title" }, sessionTitle(x)), roleChip(x),
      x.role === ROLE_PROJECT_ORCH && x.project ? h("span", { class: "muted small" }, x.project) : null)));
  });
}

// roleSection is the session menu's part for roles.
function roleSection(id, s, close, refresh) {
  const box = h("div", { class: "col role-box" }, h("p", { class: "muted small" }, T("読み込み中…")));
  roleSettings(id).then((rs) => {
    if (rs.old) { box.replaceChildren(h("p", { class: "attach-off small" }, T("このホストの ccdash は古いため、統括にできません。ccdash を更新してください。"))); return; }
    const act = (body, done) => () => { close(); setRole(id, s, body, done, refresh); };
    box.replaceChildren(
      h("p", { class: "muted small" }, roleExplain(rs)),
      h("div", { class: "menu-grid" },
        s.role !== ROLE_ORCH ? h("button", { type: "button", class: "btn", onclick: act({ role: ROLE_ORCH }, T("統括にしました")) }, T("統括にする")) : null,
        s.project && s.role !== ROLE_PROJECT_ORCH ? h("button", { type: "button", class: "btn", title: T("プロジェクト「{0}」の統括にします（プロジェクトに 1 つ。いまの統括と入れ替わります）", s.project),
          onclick: act({ role: ROLE_PROJECT_ORCH }, T("プロジェクト「{0}」の統括にしました", s.project)) }, T("プロジェクトの統括にする")) : null,
        s.role ? h("button", { type: "button", class: "btn", onclick: act({ role: "" }, T("統括をやめました")) }, T("統括をやめる")) : null,
        h("button", { type: "button", class: "btn", onclick: () => { close(); roleTakeover(id, s, refresh); } }, T("統括を引き継ぐ…"))));
  });
  return box;
}

// viaChip: "↳ B880" — the row's parent, shown where the row doesn't sit
// right under it (tree.via from listOrder).
function viaChip(p) {
  if (!p) return null;
  const ref = sref(p, p._dev) || sessionTitle(p);
  return h("span", { class: "chip via", title: T("親セッション: {0}", ((p.num ? sref(p, p._dev) + " " : "") + sessionTitle(p)).trim()) }, icon("child"), ref);
}

function sessionRow(id, s, live, info, showGroup, sel = null, brief = null, hostName = "", projectChip = false, tree = null) {
  const chips = [];
  const vc = viaChip(tree?.via) || senderParentChip(s, id);
  if (vc) chips.push(vc);
  if (projectChip && s.project) {
    const c = projectColorOf(s.project, s.project_color);
    chips.push(h("span", { class: "chip proj", style: `--proj:${c};--ink:${inkOn(c)}`, title: T("プロジェクト") }, s.project));
  }
  if (hostName) chips.push(h("span", { class: "chip host", title: T("このセッションが動くホスト") }, hostName));
  const ac = agentChip(s);
  if (ac) chips.push(ac);
  const rc = roleChip(s);
  if (rc) chips.push(rc);
  const fresh = freshChip(s);
  if (fresh) chips.push(fresh);
  // (watch-later rows sit under the あとで見る band, which says so)
  if (live) chips.push(h("span", { class: "chip live", title: T("ccdash 上で動いています（チャットから操作できます）") }, "live"));
  const wc = waitChip(s);
  if (wc && (s.attention === "needs_you" || !WAIT_LABEL_NEEDS[s.wait])) chips.push(wc);
  if (s.attention === "needs_you") { if (!wc) chips.push(h("span", { class: "chip pend", title: tr(s.attention_reason) }, T("要対応"))); }
  else if (s.attention === "done") chips.push(h("span", { class: "chip done" }, T("未確認")));
  if (s.account && s.account !== "default") chips.unshift(h("span", { class: "chip" }, s.account));
  const kc = kidsChip(tree?.kids, tree?.onKids || (() => showSubtree(s, id)));
  const foldBtn = tree?.fold ? h("button", { type: "button", class: "grid-mark fold", title: tree.fold.on ? T("子セッションをひらく") : T("子セッションをたたむ"),
    "aria-label": tree.fold.on ? T("子セッションをひらく") : T("子セッションをたたむ"), "aria-expanded": tree.fold.on ? "false" : "true",
    onclick: (e) => { e.stopPropagation(); tree.fold.toggle(); } }, icon(tree.fold.on ? "down" : "up")) : null;
  const sub = [s.attention === "needs_you" && s.attention_reason ? "? " + tr(s.attention_reason)
    : waitDeclared(s) && !WAIT_LABEL_NEEDS[s.wait] && s.wait_note ? s.wait_note : null,
    showGroup ? groupOf(s) : null, shortPath(s.cwd, info?.home), s.branch, rel(s.last_seen)].filter(Boolean).join(" · ");
  const here = decodeURIComponent(location.hash).startsWith(`#/d/${id}/s/${s.session_id}`);
  const gk = id + ":" + s.session_id;
  const mark = h("button", { class: "grid-mark" + (gridList.is(gk, s) ? " on" : ""), type: "button", title: T("グリッドに表示する／外す"), "aria-label": T("グリッドに表示する／外す") }, icon("grid"));
  mark.addEventListener("click", (e) => {
    e.stopPropagation();
    const on = !gridList.is(gk, s);
    gridList.put(gk, on);
    mark.classList.toggle("on", on);
    toast(on ? T("グリッドに追加しました") : T("グリッドから外しました"));
  });
  const check = sel && h("input", { type: "checkbox", class: "row-check", title: T("選択してまとめて操作") });
  const sk = id + "\t" + s.session_id;
  if (check) {
    check.checked = sel.set.has(sk);
    check.addEventListener("click", (e) => e.stopPropagation());
    check.addEventListener("change", () => sel.toggle(sk, check.checked));
  }
  const proj = s.project ? `;--proj:${projectColorOf(s.project, s.project_color)}` : "";
  return h("div", { class: "item srow" + (here ? " selected" : "") + (check?.checked ? " checked" : "") + (s.project ? " in-project" : "") + (s.status === "active" ? " working" : "") +
    (s.unseen ? " unseen" : "") + (justNew(id, s) ? " just-new" : "") + (tree?.depth ? " depth-" + tree.depth : ""), "data-sid": s.session_id, "data-dev": id, title: sub || null,
    style: `--sess:${sessionColorOf(s)}${proj}`, onclick: (e) => {
    if (selectingIn(e.currentTarget)) return; // a drag to copy text, not a tap
    if (e.currentTarget.dataset.longpressed) { delete e.currentTarget.dataset.longpressed; return; }
    // While some rows are selected (edit mode), a tap toggles the row.
    if (sel && sel.set.size) { sel.toggle(sk, !sel.set.has(sk)); haptic(); return; }
    location.hash = `#/d/${id}/s/${encodeURIComponent(s.session_id)}`;
  }, onpointerdown: (e) => {
    // Long press selects (how a phone list enters edit mode).
    if (!sel || e.pointerType !== "touch") return;
    const row = e.currentTarget;
    const t = setTimeout(() => { row.dataset.longpressed = "1"; haptic(15); sel.toggle(sk, true); }, 480);
    const cancel = () => { clearTimeout(t); row.removeEventListener("pointerup", cancel); row.removeEventListener("pointermove", moved); row.removeEventListener("pointercancel", cancel); };
    const x0 = e.clientX, y0 = e.clientY;
    const moved = (ev) => { if (Math.abs(ev.clientX - x0) + Math.abs(ev.clientY - y0) > 10) cancel(); };
    row.addEventListener("pointerup", cancel);
    row.addEventListener("pointermove", moved);
    row.addEventListener("pointercancel", cancel);
  } },
    check || null,
    h("span", { class: "num" }, sref(s, id)),
    h("div", { class: "grow" },
      h("div", { class: titleClass("title", s), title: s.title_status === "running" ? TITLING_TIP : null }, s.favorite ? h("span", { class: "pin", title: T("ピン留め") }, icon("pin")) : null, sessionTitle(s)),
      // Two lines only: the title, then badges · state · model. The details
      // (reason, path, branch, when) are the row's tooltip.
      h("div", { class: "sub" }, chips.length ? h("span", { class: "badges" }, ...chips) : null, statusTag(s.status), kc,
        brief ? h("span", { class: "sub-text usage" }, usageLine(brief)) : null)),
    h("span", { class: "srow-tail" }, foldBtn, mark),
    s.status === "active" ? beamEl() : null);
}

// DIALOG_TOOLS ask permission only because they need the operator; their
// dialog is the prompt, answered through the question / screen cards.
// The collector no longer makes approvals of them (dialogTools in
// server.go); an older one still holds them for 25 s, so they're hidden
// here and released by the card that answers them (releaseDialogHold).
const DIALOG_TOOLS = new Set(["AskUserQuestion", "ExitPlanMode"]);

// onDecided: called after an allow / deny went through (a chat marks itself seen).
function renderApprovals(el, id, aps, sessions, hostName = "", onDecided = null) {
  aps = (aps || []).filter((a) => !DIALOG_TOOLS.has(a.tool));
  const byId = new Map(sessions.map((s) => [s.session_id, s]));
  // Polled: redraw only when the list changes, so a scrolled tool input or
  // a selection in it stays put.
  const sig = JSON.stringify((aps || []).map((a) => [a.id, byId.has(a.session_id) ? sessionTitle(byId.get(a.session_id)) : "", isCodex(byId.get(a.session_id))]));
  if (el.dataset.sig === sig) return;
  el.dataset.sig = sig;
  if (!aps?.length) { el.replaceChildren(); return; }
  el.replaceChildren(h("h2", {}, T("承認待ち ({0})", aps.length) + (hostName ? ` · ${hostName}` : "")), ...aps.map((a) => {
    const s = byId.get(a.session_id);
    // What it is for and the exact command, both in sight: the decision
    // needs the command, so nothing is folded here.
    const ti = a.tool_input && typeof a.tool_input === "object" ? a.tool_input : null;
    const head = ti ? toolHead(a.tool, ti) : { text: "", said: false };
    const cmd = ti ? toolCommand(ti) : "";
    const rest = cmd ? toolRest(ti) : a.tool_input;
    let input = "";
    try { if (rest != null) input = JSON.stringify(rest, null, 2); } catch {}
    const decide = async (behavior, keep = false) => {
      try { await dev(id).post(`/approvals/${a.id}/decide`, { behavior, keep }); toast(behavior === "allow" ? T("許可しました") : T("拒否しました")); onDecided?.(); }
      catch (e) { toast(e.message); }
    };
    return h("div", { class: "approval" },
      h("div", { class: "row" }, h("b", { title: a.tool }, toolName(a.tool)), h("span", { class: "grow muted small" }, s ? `${s.num ? sref(s, id) + " " : ""}${sessionTitle(s)}` : a.session_id)),
      head.said ? h("div", { class: "approval-why" }, head.text) : null,
      cmd ? h("pre", { class: "mono" }, "$ " + cmd) : null,
      input ? h("pre", { class: "mono" + (cmd ? " rest" : "") }, input) : null,
      h("div", { class: "row" },
        h("button", { class: "btn primary", onclick: () => decide("allow") }, T("許可")),
        // Codex takes no lasting rule with its answer.
        isCodex(s) ? null : h("button", { class: "btn", onclick: () => decide("allow", true) }, T("常に許可")),
        h("button", { class: "btn danger", onclick: () => decide("deny") }, T("拒否"))));
  }));
}

// releaseDialogHold lets an older collector's held PermissionRequest for a
// dialog tool go ("allow" without input only lets Claude show its own
// dialog), so the keys typed next reach it. True when one was released.
async function releaseDialogHold(d, sid, tool) {
  if (!sid) return false;
  const aps = await d.get("/api/approvals").catch(() => null);
  const held = (aps || []).filter((a) => a.session_id === sid && a.tool === tool);
  for (const a of held) await d.post(`/approvals/${a.id}/decide`, { behavior: "allow" }).catch(() => {});
  return held.length > 0;
}

// START_MODELS / START_EFFORTS are what the new-session dialog offers
// besides 既定: claude's model aliases (a full id goes in the host's
// default_model setting) and the levels claude --effort takes.
const START_MODELS = ["fable", "opus", "sonnet", "haiku"];
// START_CODEX_MODELS: for a host whose Codex hasn't listed its own models yet
// (codexModels asks the host first).
const START_CODEX_MODELS = ["gpt-6.3-astra", "gpt-6.2-sol", "gpt-6-luna"];
const CODEX_EFFORTS = ["low", "medium", "high", "xhigh", "max", "ultra"];
const codexFallback = () => START_CODEX_MODELS.map((id) => ({ id, name: id, efforts: CODEX_EFFORTS }));
async function codexModels(host) {
  const info = await dev(host).get("/api/start-info").catch(() => null);
  return info?.codex_models?.length ? info.codex_models : codexFallback();
}
const START_EFFORTS = ["low", "medium", "high", "xhigh", "max"];

// newSession picks a directory and starts claude there — optionally with a
// first message, e.g. a skill / slash command like the TUI's skill picker
// (S). A project skill only loads inside its project, so picking one moves
// the directory there.
//
// The host comes first: a new session starts on whichever online host is
// picked (default: the one given — a project's host — else the last one
// used), then the directory is picked on that host.
function newSession(id, preset = {}) {
  dialog(async (body, close) => {
    if (!preset.project && !preset.cwd) {
      const at = await viewStart(id).catch(() => null);
      if (at) { preset = { ...preset, cwd: at.cwd, project: at.project }; id = at.id; }
    }
    let ds = [];
    try { ds = await onlineDevices(); } catch {}
    id = id || lastHost();
    if (!ds.some((d) => d.id === id && d.online)) id = ds.find((d) => d.online)?.id || id;
    if (!id) {
      body.append(h("p", {}, T("接続中のホストがありません。")), h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
      return;
    }
    // A preset directory (a project's, a skill's) belongs to the host it
    // came with; switching hosts drops it.
    const presetHost = id;
    let info = await deviceInfo(id).catch(() => null);
    const hostSel = h("select", { class: "grow mode", "aria-label": T("起動するホスト") },
      ...ds.map((d) => h("option", { value: d.id, disabled: !d.online, selected: d.id === id }, d.name + (d.online ? (d.hostname && d.hostname !== d.name ? ` (${d.hostname})` : "") : T(" — オフライン")))));
    const hostRow = h("label", { class: "row host-pick", hidden: ds.length < 2 }, h("span", { class: "muted small" }, T("ホスト")), hostSel);
    const attachOff = h("p", { class: "attach-off small", hidden: true }, T("このホストは attach が OFF のため、新規セッションを起動できません。"));
    const path = h("input", { class: "grow mono", value: preset.cwd || info?.newSessionDir || "" });
    const dirs = h("div", { class: "dirlist" });
    const prompt = h("textarea", { rows: 2, class: "grow", placeholder: T("最初の指示（任意）。/ でスキル・コマンドを選べます") });
    prompt.value = preset.prompt || ""; // a textarea's value attribute isn't its content
    const mode = h("select", { class: "mode" },
      h("option", { value: "" }, T("権限モード: 既定")),
      h("option", { value: "manual" }, T("manual（毎回確認）")),
      h("option", { value: "acceptEdits" }, T("acceptEdits（編集は自動許可）")),
      h("option", { value: "auto" }, T("auto（自動判断）")),
      h("option", { value: "plan" }, T("plan（計画だけ立てる）")));
    // Model and effort always open on 既定 (nothing sent: the host's
    // default_model / default_effort settings apply, else claude's own).
    // The last pick is deliberately not remembered — a model picked once
    // must not stick to every later session.
    const modelDef = h("option", { value: "" }, T("モデル: 既定"));
    const model = h("select", { class: "mode", "aria-label": T("モデル") });
    let cxModels = codexFallback();
    const modelOptions = (list) => model.replaceChildren(modelDef, ...list.map((m) => h("option", { value: m.id || m }, T("モデル: {0}", m.name || m))));
    modelOptions(START_MODELS);
    // The agent: offered only where the host says it can start Codex. Claude's
    // permission modes, roles and default model don't apply to it.
    const agent = h("select", { class: "mode", "aria-label": T("エージェント"), hidden: true },
      h("option", { value: "" }, "Claude Code"), h("option", { value: "codex" }, "Codex"));
    const agentNote = h("p", { class: "muted small", hidden: true }, T("Codex に渡した内容は OpenAI に送られます。できる操作の範囲は、ホストの Codex の設定に従います。"));
    const effortDef = h("option", { value: "" }, T("effort: 既定"));
    const effort = h("select", { class: "mode", "aria-label": "effort" }, effortDef,
      ...START_EFFORTS.map((x) => h("option", { value: x }, T("effort: {0}", x))));
    // The role: none, the global orchestrator, or — when the session
    // starts in a project — that project's orchestrator. With a role the
    // two selects' 既定 is the role's model / effort, not the host's.
    const role = h("select", { class: "mode", "aria-label": T("役割") },
      h("option", { value: "" }, T("役割: なし")),
      h("option", { value: ROLE_ORCH }, T("役割: 統括")),
      preset.project ? h("option", { value: ROLE_PROJECT_ORCH }, T("役割: プロジェクトの統括")) : null);
    const roleNote = h("p", { class: "muted small", hidden: true });
    const paintAgents = async () => {
      const host = id;
      const info = await dev(host).get("/api/start-info").catch(() => null);
      if (host !== id) return;
      cxModels = info?.codex_models?.length ? info.codex_models : codexFallback();
      if (agent.value) paintAgent();
      agent.hidden = !info?.agents?.includes("codex");
      if (agent.hidden && agent.value) { agent.value = ""; paintAgent(); }
    };
    // Codex's levels depend on the model; Claude Code's are the same for all.
    const paintEfforts = () => {
      const was = effort.value;
      const list = agent.value ? cxModels.find((m) => m.id === model.value)?.efforts || CODEX_EFFORTS : START_EFFORTS;
      effort.replaceChildren(effortDef, ...list.map((x) => h("option", { value: x }, T("effort: {0}", x))));
      effort.value = list.includes(was) ? was : "";
    };
    const paintAgent = () => {
      const cx = agent.value === "codex";
      model.value = "";
      modelOptions(cx ? cxModels : START_MODELS);
      paintEfforts();
      mode.hidden = role.hidden = cx;
      if (cx) mode.value = role.value = "";
      agentNote.hidden = !cx;
      startBtn.textContent = cx ? T("ここで Codex を起動") : T("ここで claude を起動");
      paintDefaults();
    };
    const paintDefaults = async () => {
      const host = id;
      if (agent.value) { // its own pair of defaults; no roles
        roleNote.hidden = true;
        model.disabled = effort.disabled = false;
        const rows = await dev(host).get("/hub/settings").catch(() => null);
        if (host !== id || !agent.value) return;
        const val = (k) => { const v = rows?.find?.((r) => r.key === k)?.value; return typeof v === "string" && v !== "default" ? v : ""; };
        const dm = val("default_codex_model"), de = val("default_codex_effort");
        modelDef.textContent = dm ? T("モデル: 既定（{0}）", dm) : T("モデル: 既定");
        effortDef.textContent = de ? T("effort: 既定（{0}）", de) : T("effort: 既定");
        return;
      }
      const rows = await dev(host).get("/hub/settings").catch(() => null);
      if (host !== id || agent.value) return; // the host or the agent changed meanwhile
      const val = (k) => { const v = rows?.find?.((r) => r.key === k)?.value; return typeof v === "string" && v !== "default" ? v : ""; };
      // A collector from before roles ignores the field: don't offer it.
      const noRoles = !Array.isArray(rows) || !rows.some((r) => r.key === "orchestrator_deny");
      role.disabled = noRoles;
      role.title = noRoles ? T("このホストの ccdash は古いため、統括にできません。ccdash を更新してください。") : "";
      if (noRoles) role.value = "";
      roleNote.hidden = !role.value;
      if (role.value) {
        let pm = "", pe = "";
        if (role.value === ROLE_PROJECT_ORCH) {
          const ps = await dev(host).get("/api/projects").catch(() => null);
          if (host !== id) return;
          const p = ps?.find?.((x) => x.name === preset.project);
          pm = p?.orchestrator_model || ""; pe = p?.orchestrator_effort || "";
        }
        const rs = { deny: val("orchestrator_deny"), model: pm || val("orchestrator_model"), effort: pe || val("orchestrator_effort") };
        roleNote.textContent = roleExplain(rs);
        modelDef.textContent = rs.model ? T("モデル: 既定（{0}）", rs.model) : T("モデル: 既定");
        effortDef.textContent = rs.effort ? T("effort: 既定（{0}）", rs.effort) : T("effort: 既定");
        return;
      }
      // A collector from before these settings ignores the two fields.
      const old = Array.isArray(rows) && !rows.some((r) => r.key === "default_model");
      model.disabled = effort.disabled = old;
      model.title = effort.title = old ? T("このホストの ccdash は古いため、モデルを選べません") : "";
      if (old) model.value = effort.value = "";
      const dm = val("default_model"), de = val("default_effort");
      modelDef.textContent = dm ? T("モデル: 既定（{0}）", dm) : T("モデル: 既定");
      effortDef.textContent = de ? T("effort: 既定（{0}）", de) : T("effort: 既定");
    };
    paintDefaults();
    role.addEventListener("change", paintDefaults);
    agent.addEventListener("change", paintAgent);
    model.addEventListener("change", paintEfforts);
    const skillBox = h("div", { class: "dirlist skills", hidden: true });
    let skillList = null;
    const loadSkills = async () => {
      try { skillList = (await dev(id).get(`/hub/skills?dir=${encodeURIComponent(path.value)}`)) || []; } catch { skillList = []; }
    };
    const showSkills = async () => {
      const v = prompt.value;
      if (agent.value || !v.startsWith("/") || /\s/.test(v)) { skillBox.hidden = true; return; }
      if (!skillList) await loadSkills();
      const q = v.slice(1).toLowerCase();
      const hits = skillList.filter((k) => k.name.toLowerCase().includes(q) || (k.description || "").toLowerCase().includes(q)).slice(0, 40);
      skillBox.hidden = !hits.length;
      skillBox.replaceChildren(...hits.map((k) => h("div", { onclick: () => {
        prompt.value = "/" + k.name + " ";
        if (k.dir) { path.value = k.dir; load(k.dir); }
        skillBox.hidden = true;
        prompt.focus();
      } }, h("b", {}, "/" + k.name), k.source === "project" ? h("span", { class: "chip" }, "project") : null,
        k.description ? h("div", { class: "muted small" }, k.description) : null)));
    };
    prompt.addEventListener("input", showSkills);
    const load = async (p) => {
      try {
        const r = await dev(id).get(`/hub/dirs?path=${encodeURIComponent(p)}`);
        if (path.value !== r.path) skillList = null;
        path.value = r.path;
        homeNote.hidden = !!agent.value || !info?.home || r.path !== info.home;
        dirs.replaceChildren(
          h("div", { onclick: () => load(r.parent) }, "../"),
          ...r.dirs.map((d) => h("div", { onclick: () => load(r.path.replace(/\/$/, "") + "/" + d) }, d + "/")));
      } catch (e) { toast(e.message); }
    };
    path.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); load(path.value); } });
    const startBtn = h("button", { class: "btn primary" }, T("ここで claude を起動"));
    const paintAttach = () => {
      const off = !!info && !info.attachEnabled;
      attachOff.hidden = !off;
      startBtn.disabled = off;
    };
    hostSel.addEventListener("change", async () => {
      id = hostSel.value;
      skillList = null;
      info = await deviceInfo(id).catch(() => null);
      paintAttach();
      paintAgents();
      paintDefaults();
      path.value = id === presetHost && preset.cwd ? preset.cwd : info?.newSessionDir || "";
      load(path.value);
    });
    // A project spans hosts, so it goes with the session whichever host
    // is picked (that host creates its copy of the project).
    const projectNote = h("p", { class: "muted small", hidden: !preset.project }, T("プロジェクト「{0}」に入ります", preset.project || ""), " ",
      h("button", { type: "button", class: "btn small", onclick: () => {
        preset = { ...preset, project: "" };
        projectNote.hidden = true;
        role.querySelector(`option[value="${ROLE_PROJECT_ORCH}"]`)?.remove();
        paintDefaults();
      } }, T("入れない")));
    const homeNote = h("p", { class: "attach-off small", hidden: true }, T("ホームフォルダで始めると、再開や ccdash の再起動のたびに「Trust this folder?」の確認が出ます（Claude Code がホームの信頼を保存しないため）。別のフォルダをおすすめします。"));
    const start = async (e) => {
      e.preventDefault();
      let first = prompt.value.trim();
      if (first.startsWith("-")) first = " " + first;
      try {
        const project = preset.project || "";
        const req = { cwd: path.value, cols: 120, rows: 36, prompt: first, permissionMode: mode.value, project };
        if (model.value) req.model = model.value;
        if (effort.value) req.effort = effort.value;
        if (role.value) req.role = role.value;
        if (agent.value) req.agent = agent.value;
        const r = await dev(id).post("/pty/start", req);
        try { localStorage.setItem("ccdash.newSessionHost", id); } catch {}
        close();
        location.hash = `#/d/${id}/p/${encodeURIComponent(r.ptyKey)}`;
      } catch (err) { toast(err.message); }
    };
    startBtn.addEventListener("click", start);
    body.append(h("h1", {}, T("新規セッション")),
      hostRow, attachOff,
      projectNote,
      h("div", { class: "row" }, path, h("button", { type: "button", class: "btn", onclick: () => load(path.value) }, T("移動"))),
      homeNote,
      dirs,
      h("div", { class: "col" }, prompt, skillBox, h("div", { class: "row start-opts" }, agent, mode, model, effort, role), agentNote, roleNote),
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel" }, T("キャンセル")),
        startBtn));
    paintAttach();
    paintAgents();
    load(path.value);
    if (preset.prompt) showSkills();
  });
}

// hostPicker is the "which host" row of a dialog that edits per-host
// values (newSession's rule: the host comes first). onChange gets the
// picked device id; the row hides itself when there is only one host.
function hostPicker(ds, id, onChange) {
  const sel = h("select", { class: "grow mode", "aria-label": T("編集するホスト") },
    ...ds.map((d) => h("option", { value: d.id, disabled: !d.online, selected: d.id === id }, d.name + (d.online ? (d.hostname && d.hostname !== d.name ? ` (${d.hostname})` : "") : T(" — オフライン")))));
  sel.addEventListener("change", () => onChange(sel.value));
  return h("label", { class: "row host-pick", hidden: ds.length < 2 }, h("span", { class: "muted small" }, T("ホスト")), sel);
}

// briefHost loads what a host has for the notes: its common note and
// its projects. A collector from before the notes refuses
// /api/brief-common through the hub (not on its allowlist) — old: true.
async function briefHost(id) {
  const out = { common: "", projects: [], old: false, attach: true };
  try { out.attach = !!(await deviceInfo(id)).attachEnabled; } catch {}
  try { out.common = (await dev(id).get("/api/brief-common"))?.brief || ""; } catch (e) { out.old = true; }
  try { out.projects = (await dev(id).get("/api/projects")) || []; } catch {}
  // For the project's orchestrator: who it is, and the host's settings
  // for the role (absent on a ccdash from before roles).
  out.settings = {}; out.sessions = [];
  try { for (const r of (await dev(id).get("/hub/settings")) || []) out.settings[r.key] = typeof r.value === "string" && r.value !== "default" ? r.value : ""; } catch {}
  try { out.sessions = (await dev(id).get("/api/sessions")) || []; } catch {}
  return out;
}

// briefState is the line under the host row: why this host can't be
// edited, or (several hosts) that the values are this host's own.
function briefState(st, hostName, multi) {
  if (st.old) return h("p", { class: "attach-off small" }, T("このホストの ccdash は古いため、ここでは編集できません。ccdash を更新してください。"));
  if (!st.attach) return h("p", { class: "attach-off small" }, T("このホストは attach が OFF のため、ここでは編集できません（そのホストで ccdash brief を使ってください）。"));
  return multi ? h("p", { class: "muted small" }, T("ホストごとに保存します。いま編集しているのは「{0}」です。", hostName)) : null;
}

// projectSettings edits one project's working directory and its note for
// start_session briefs — per host, so the dialog says which host it edits
// and can switch. Only people write these (no MCP tool can): the note is
// appended to every brief an orchestrating session sends for the project.
function projectSettings(name, id) {
  dialog(async (body, close) => {
    let ds = [];
    try { ds = await onlineDevices(); } catch {}
    id = id || lastHost();
    if (!ds.some((d) => d.id === id && d.online)) id = ds.find((d) => d.online)?.id || id;
    if (!id) {
      body.append(h("p", {}, T("接続中のホストがありません。")), h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
      return;
    }
    const box = h("div", { class: "col brief-form" });
    const paint = async () => {
      const host = id;
      box.replaceChildren(h("p", { class: "muted small" }, T("読み込み中…")));
      const st = await briefHost(host);
      if (host !== id) return; // the host changed meanwhile
      const p = st.projects.find((x) => x.name === name) || {};
      const locked = st.old || !st.attach;
      const hostName = deviceCache.get(host)?.name || host;
      const path = h("input", { class: "grow mono", value: p.dir || "", disabled: locked, "aria-label": T("作業ディレクトリ"),
        placeholder: p.recent_dir ? T("未設定（最近のセッション: {0}）", p.recent_dir) : T("未設定") });
      const dirs = h("div", { class: "dirlist", hidden: true });
      const load = async (at) => {
        try {
          const r = await dev(host).get(`/hub/dirs?path=${encodeURIComponent(at)}`);
          path.value = r.path;
          dirs.hidden = false;
          dirs.replaceChildren(
            h("div", { onclick: () => load(r.parent) }, "../"),
            ...r.dirs.map((d) => h("div", { onclick: () => load(r.path.replace(/\/$/, "") + "/" + d) }, d + "/")));
        } catch (e) { toast(e.message); }
      };
      path.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); load(path.value); } });
      const clearBtn = h("button", { type: "button", class: "btn", disabled: locked || !p.dir, onclick: () => saveDir("") }, T("解除"));
      const saveDir = async (dir) => {
        try {
          const r = await dev(host).post("/api/projects/dir", { project: name, dir });
          path.value = r?.dir || "";
          clearBtn.disabled = !r?.dir;
          dirs.hidden = true;
          toast(r?.dir ? T("作業ディレクトリを保存しました") : T("作業ディレクトリを解除しました"));
        } catch (e) { toast(e.message); }
      };
      const note = h("textarea", { rows: 6, class: "grow", disabled: locked, "aria-label": T("依頼文の注意"),
        placeholder: T("例: PR は main に向ける。デプロイの前に確認する。") });
      note.value = p.brief || "";
      const saveNote = async () => {
        try {
          await dev(host).post("/api/projects/brief", { project: name, brief: note.value });
          toast(note.value.trim() ? T("依頼文の注意を保存しました") : T("依頼文の注意を消しました"));
        } catch (e) { toast(e.message); }
      };
      // What this project's orchestrator runs with ("" = the host's
      // orchestrator_model / orchestrator_effort settings).
      const noRoles = !("orchestrator_deny" in (st.settings || {}));
      const om = h("select", { class: "mode", disabled: locked || noRoles, "aria-label": T("統括のモデル") },
        h("option", { value: "" }, st.settings?.orchestrator_model ? T("モデル: 設定どおり（{0}）", st.settings.orchestrator_model) : T("モデル: 設定どおり")),
        ...START_MODELS.map((m) => h("option", { value: m }, T("モデル: {0}", m))));
      if (p.orchestrator_model && !START_MODELS.includes(p.orchestrator_model)) om.append(h("option", { value: p.orchestrator_model }, T("モデル: {0}", p.orchestrator_model)));
      om.value = p.orchestrator_model || "";
      const oe = h("select", { class: "mode", disabled: locked || noRoles, "aria-label": T("統括の effort") },
        h("option", { value: "" }, st.settings?.orchestrator_effort ? T("effort: 設定どおり（{0}）", st.settings.orchestrator_effort) : T("effort: 設定どおり")),
        ...START_EFFORTS.map((x) => h("option", { value: x }, T("effort: {0}", x))));
      oe.value = p.orchestrator_effort || "";
      const saveOrch = async () => {
        try {
          await dev(host).post("/api/projects/orchestrator", { project: name, model: om.value, effort: oe.value });
          toast(T("統括のモデルと effort を保存しました"));
        } catch (e) { toast(e.message); }
      };
      const orch = p.orchestrator ? st.sessions.find((x) => x.session_id === p.orchestrator) : null;
      box.replaceChildren(...[
        briefState(st, hostName, ds.length > 1),
        h("label", {}, T("このプロジェクトの統括")),
        orch ? h("a", { class: "row role-current", href: `#/d/${host}/s/${encodeURIComponent(orch.session_id)}`, onclick: () => close() },
          h("span", { class: "num" }, sref(orch, host)), h("span", { class: "grow title" }, sessionTitle(orch)), roleChip(orch))
          : h("p", { class: "muted small" }, noRoles ? T("このホストの ccdash は古いため、統括にできません。ccdash を更新してください。")
            : T("まだいません。プロジェクトのセッションのメニュー「プロジェクトの統括にする」か、帯の ＋ の「役割」で置けます。")),
        h("div", { class: "row start-opts" }, om, oe,
          h("button", { type: "button", class: "btn", disabled: locked || noRoles, onclick: saveOrch }, T("保存"))),
        h("label", {}, T("作業ディレクトリ")),
        h("div", { class: "row brief-dir" }, path,
          h("button", { type: "button", class: "btn", disabled: locked, onclick: () => load(path.value || p.recent_dir || "") }, T("選ぶ")),
          h("button", { type: "button", class: "btn", disabled: locked, onclick: () => saveDir(path.value.trim()) }, T("保存")),
          clearBtn),
        dirs,
        h("p", { class: "muted small" }, T("統括がプロジェクト名だけで始めたセッションは、ここで起動します。")),
        h("label", {}, T("依頼文の注意")),
        note,
        h("div", { class: "row" }, h("span", { class: "grow muted small" }, T("統括（MCP の start_session）が始めるセッションの依頼文の末尾に、「## このプロジェクトの注意」として付きます。")),
          h("button", { type: "button", class: "btn", disabled: locked, onclick: saveNote }, T("注意を保存"))),
      ].filter(Boolean));
    };
    body.append(h("h1", {}, T("プロジェクト「{0}」の設定", name)),
      hostPicker(ds, id, (v) => { id = v; paint(); }),
      box,
      h("div", { class: "actions" },
        h("button", { type: "button", class: "btn", onclick: () => { close(); commonBrief(id); } }, T("共通の注意…")),
        h("span", { class: "grow" }),
        h("button", { class: "btn primary" }, T("閉じる"))));
    paint();
  });
}

// sendersDialog shows a host's outside senders (0013) and edits how their
// inputs look: label and colour. Adding one, its token and removing it
// are `ccdash sender` on that machine only — never here.
function sendersDialog(id) {
  dialog(async (body, close) => {
    let ds = [];
    try { ds = await onlineDevices(); } catch {}
    id = id || lastHost();
    if (!ds.some((d) => d.id === id && d.online)) id = ds.find((d) => d.online)?.id || id;
    if (!id) {
      body.append(h("p", {}, T("接続中のホストがありません。")), h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
      return;
    }
    const box = h("div", { class: "col" });
    const paint = async () => {
      const host = id;
      box.replaceChildren(h("p", { class: "muted small" }, T("読み込み中…")));
      let list = null, attach = true;
      try { attach = !!(await deviceInfo(host)).attachEnabled; } catch {}
      try { list = (await dev(host).get("/api/senders")) || []; } catch {}
      if (host !== id) return;
      if (list == null) {
        box.replaceChildren(h("p", { class: "attach-off small" }, T("このホストの ccdash は古いため、外部の送り手を扱えません。ccdash を更新してください。")));
        return;
      }
      const rows = list.map((x) => {
        const label = h("input", { type: "text", value: x.label, maxlength: 24, class: "grow", disabled: !attach, "aria-label": T("表示名") });
        const color = h("input", { type: "color", value: x.color, disabled: !attach, "aria-label": T("色") });
        const save = async () => {
          try {
            await dev(host).post(`/api/senders/${encodeURIComponent(x.name)}`, { label: label.value.trim(), color: color.value });
            toast(T("「{0}」を保存しました", label.value.trim() || x.name));
          } catch (e) { toast(e.message); }
        };
        const used = x.last_used_at ? T("最後に使った日時: {0}", new Date(x.last_used_at).toLocaleString()) : T("まだ使われていません");
        return h("div", { class: "col" },
          h("div", { class: "sender-row" }, h("span", { class: "name mono small" }, x.name), label, color,
            h("button", { type: "button", class: "btn small", disabled: !attach, onclick: save }, T("保存"))),
          h("div", { class: "muted small" }, used));
      });
      box.replaceChildren(...[
        !attach ? h("p", { class: "attach-off small" }, T("このホストは attach が OFF のため、ここでは編集できません（そのホストで ccdash sender set を使ってください）。")) : null,
        ...(rows.length ? rows : [h("p", { class: "muted small" }, T("登録された送り手はありません。"))]),
        h("p", { class: "muted small" }, T("送り手から届いた文は、あなたの入力として扱われ、チャットではその色の吹き出しに「〇〇から」と付きます。承認の確認画面や作業中のセッションには届きません。")),
        h("p", { class: "muted small" }, T("追加・トークンの作り直し・削除は、そのホストで ccdash sender を使います（トークンはここには表示しません）。")),
      ].filter(Boolean));
    };
    body.append(h("h1", {}, T("外部の送り手")),
      hostPicker(ds, id, (v) => { id = v; paint(); }),
      box,
      h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
    paint();
  });
}

// commonBrief edits a host's common note: the text appended to every
// brief an orchestrating session sends there, whatever the project.
function commonBrief(id) {
  dialog(async (body, close) => {
    let ds = [];
    try { ds = await onlineDevices(); } catch {}
    id = id || lastHost();
    if (!ds.some((d) => d.id === id && d.online)) id = ds.find((d) => d.online)?.id || id;
    if (!id) {
      body.append(h("p", {}, T("接続中のホストがありません。")), h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
      return;
    }
    const box = h("div", { class: "col brief-form" });
    const paint = async () => {
      const host = id;
      box.replaceChildren(h("p", { class: "muted small" }, T("読み込み中…")));
      const st = await briefHost(host);
      if (host !== id) return;
      const locked = st.old || !st.attach;
      const note = h("textarea", { rows: 10, class: "grow", disabled: locked, "aria-label": T("共通の注意"),
        placeholder: T("例: 応答は日本語。最初に git pull --ff-only。デプロイ・再起動・マージの前に確認する。秘密を表示しない。") });
      note.value = st.common;
      const save = async () => {
        try {
          const r = await dev(host).put("/api/brief-common", { brief: note.value });
          note.value = r?.brief ?? note.value;
          toast(note.value.trim() ? T("共通の注意を保存しました") : T("共通の注意を消しました"));
        } catch (e) { toast(e.message); }
      };
      box.replaceChildren(...[
        briefState(st, deviceCache.get(host)?.name || host, ds.length > 1),
        note,
        h("div", { class: "row" }, h("span", { class: "grow muted small" }, T("統括（MCP の start_session）が始めるすべてのセッションの依頼文の末尾に、「## 共通の注意」として付きます。変えられるのは、この画面と ccdash brief だけです。")),
          h("button", { type: "button", class: "btn primary", disabled: locked, onclick: save }, T("保存"))),
      ].filter(Boolean));
    };
    body.append(h("h1", {}, T("共通の注意")),
      hostPicker(ds, id, (v) => { id = v; paint(); }),
      box,
      h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
    paint();
  });
}

// recentCwds: distinct session directories, most recently seen first.
function recentCwds(sessions) {
  const out = [];
  for (const s of [...(sessions || [])].sort((a, b) => new Date(b.last_seen) - new Date(a.last_seen))) {
    const dir = homeDir(s);
    if (dir && !out.includes(dir)) out.push(dir);
    if (out.length >= 40) break;
  }
  return out;
}

// filterSkills mirrors the TUI's (internal/tui/skillpicker.go): name
// prefix (also the part after "plugin:") first, then name substring, then
// description / project directory. Once arguments follow, nothing matches.
function filterSkills(list, input) {
  if (/\S\s/.test(input.trim())) return [];
  const q = input.trim().replace(/^\//, "").toLowerCase();
  if (!q) return list;
  const prefix = [], name = [], desc = [];
  for (const k of list) {
    const ln = k.name.toLowerCase(), short = ln.includes(":") ? ln.slice(ln.indexOf(":") + 1) : "";
    if (ln.startsWith(q) || (short && short.startsWith(q))) prefix.push(k);
    else if (ln.includes(q)) name.push(k);
    else if ((k.description || "").toLowerCase().includes(q) || (k.dir || "").toLowerCase().includes(q)) desc.push(k);
  }
  return [...prefix, ...name, ...desc];
}

// skillPicker is the TUI's `S`: the device's skills and slash commands
// (project skills of the recent session directories first), filtered as
// you type. Picking one opens the new-session dialog with "/<skill> " as the
// first message — in the skill's project for a project skill, since it only
// loads there. Free text with no match (built-ins, arguments) goes as-is.
function skillPicker(id, dirs) {
  dialog(async (body, close) => {
    const input = h("input", { class: "grow mono", placeholder: T("スキル名で絞り込み（引数は スペースのあとに）"), autocomplete: "off" });
    const list = h("div", { class: "dirlist skills" }, h("div", { class: "muted" }, T("読み込み中…")));
    let all = null, sel = 0, hits = [], tabbed = null;
    const go = (k) => {
      let first = input.value.trim();
      if (k) {
        // Keep arguments typed after a completed name.
        if (!first.startsWith("/" + k.name + " ")) first = "/" + k.name;
      } else if (first && !first.startsWith("/")) first = "/" + first;
      if (!first) return;
      close();
      // A bare "/name" gets a trailing space so arguments can follow.
      newSession(id, { cwd: k?.dir, prompt: /\s/.test(first) ? first : first + " " });
    };
    const paint = () => {
      if (!all) return;
      hits = filterSkills(all, input.value);
      sel = Math.min(sel, Math.max(hits.length - 1, 0));
      const rows = hits.slice(0, 80).map((k, i) => h("div", { class: i === sel ? "on" : null, onclick: () => go(k) },
        h("b", {}, "/" + k.name), k.source === "project" ? h("span", { class: "chip" }, "project") : null,
        k.dir ? h("span", { class: "muted small" }, " " + k.dir) : null,
        k.description ? h("div", { class: "muted small" }, k.description) : null));
      const typed = input.value.trim();
      if (!rows.length) rows.push(h("div", { class: "muted", onclick: () => go(null) },
        typed ? T("Enter で {0} を実行", typed.startsWith("/") ? typed : "/" + typed) : T("スキルが見つかりません")));
      list.replaceChildren(...rows);
      list.querySelector(".on")?.scrollIntoView({ block: "nearest" });
    };
    input.addEventListener("input", () => { sel = 0; paint(); });
    input.addEventListener("keydown", (e) => {
      if (e.isComposing) return;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        if (hits.length) sel = (sel + (e.key === "ArrowDown" ? 1 : -1) + hits.length) % hits.length;
        paint();
      } else if (e.key === "Tab" && hits.length) {
        // Complete the name and drop into argument mode, as in the TUI.
        e.preventDefault();
        input.value = "/" + hits[sel].name + " ";
        tabbed = hits[sel];
        paint();
      } else if (e.key === "Enter") {
        e.preventDefault();
        const t = input.value.trim();
        go(hits[sel] || (tabbed && (t + " ").startsWith("/" + tabbed.name + " ") ? tabbed : null));
      }
    });
    body.append(h("h1", {}, T("スキル実行")),
      h("p", { class: "muted small" }, T("選んだスキルを最初の指示にして新しいセッションを起動します。")),
      h("div", { class: "row" }, input),
      list,
      h("div", { class: "actions" }, h("button", { class: "btn", value: "cancel" }, T("キャンセル"))));
    input.focus();
    const q = new URLSearchParams();
    for (const d of dirs || []) q.append("dir", d);
    try { all = (await dev(id).get(`/hub/skills?${q}`)) || []; } catch (e) { all = []; toast(e.message); }
    paint();
  });
}

// ---------- session (chat) ----------

// Sessions open as a chat: the transcript JSONL rendered as messages, a
// composer that types into the ccdash-hosted PTY, approval cards, and — for
// TUI-only prompts (permission dialogs without hooks, menus, the folder
// trust prompt) — the bottom of the emulated screen with one-tap answers.
// The xterm view stays one button away (…/term).

function sessionPage(id, sid, mode) {
  return mode === "term" ? termRoute(id, { sid }) : chatPage(id, { sid });
}

function spawnPage(id, key, mode) {
  return mode === "term" ? termRoute(id, { key }) : chatPage(id, { key });
}

// aliasOf finds the session id a fresh pid-<N> spawn was registered under.
function aliasOf(ptys, key) {
  const p = ptys.find((x) => x.key === key);
  if (!p) return null;
  return ptys.find((x) => x.pid === p.pid && !x.key.startsWith("pid-"))?.key || null;
}

async function termRoute(id, { sid, key }) {
  const mount = mainMount;
  const name = await deviceName(id);
  const ptys = (await dev(id).get("/pty/").catch(() => [])) || [];
  const k = key || sid;
  const chatHref = sid ? `#/d/${id}/s/${encodeURIComponent(sid)}` : `#/d/${id}/p/${encodeURIComponent(key)}`;
  crumbs({ text: T("ホーム"), href: "#/" }, { text: name, href: `#/d/${id}` }, { text: T("ターミナル") });
  if (!ptys.some((p) => p.key === k && p.alive)) {
    toast(T("このセッションは ccdash 上で動いていません"));
    location.replace(chatHref);
    return;
  }
  if (mainMount !== mount) return; // navigated away meanwhile
  terminal(id, k, sid ? T("ターミナル") : T("新規セッション"), chatHref);
}

// ---- markdown-lite (escape first, then a few safe constructs) ----

function esc(s) {
  return s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function inlineMd(s) {
  return s
    .replace(/`([^`\n]+)`/g, "<code>$1</code>")
    .replace(/\*\*([^*\n]+)\*\*/g, "<b>$1</b>")
    .replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
  // Bare URLs are linked after rendering (linkify), wherever they are.
}

// linkify turns every bare http(s) URL in el's text into a link — after
// Japanese text, inside inline code, code blocks, tool output — leaving
// existing links alone. Trailing punctuation stays text.
const URL_RE = /https?:\/\/[^\s<>"'`\u0080-\uffff]+/g; // raw non-ASCII ends it (日本語 right after a URL)
function linkify(el) {
  const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT, {
    acceptNode: (n) => n.parentElement?.closest("a, textarea, input") ? NodeFilter.FILTER_REJECT
      : /https?:\/\//.test(n.data) ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_SKIP,
  });
  const nodes = [];
  for (let n = walker.nextNode(); n; n = walker.nextNode()) nodes.push(n);
  for (const n of nodes) {
    const frag = document.createDocumentFragment();
    let at = 0;
    for (const m of n.data.matchAll(URL_RE)) {
      let url = m[0];
      // Sentence punctuation and an unmatched closing bracket aren't part of it.
      const count = (c) => url.split(c).length - 1;
      for (;;) {
        const ch = url.slice(-1);
        if (/[.,;:!?。、」』）]/.test(ch) || (ch === ")" && count(")") > count("(")) || (ch === "]" && count("]") > count("["))) url = url.slice(0, -1);
        else break;
      }
      if (url.length <= "https://".length) continue;
      frag.append(n.data.slice(at, m.index), h("a", { href: url, target: "_blank", rel: "noopener noreferrer" }, url));
      at = m.index + url.length;
    }
    if (!at) continue;
    frag.append(n.data.slice(at));
    n.replaceWith(frag);
  }
  return el;
}

// Files named in a reply. The rules for what a path means live on the
// machine that has the files (POST /hub/fs/resolve, internal/sessfiles):
// the page only picks out what looks like a path, asks, and links what
// was found — a name that leads nowhere stays text. refLike / proseRefs
// have a twin in the Android app; both run testdata/fileref.json.
// >>> fileref
// refLike: could this inline `code` be a file or a directory?
function refLike(s) {
  const p = String(s).trim();
  if (p.length < 3 || p.length > 300 || /[\s"'<>|*?`$\\=;]/.test(p) || p.includes("://")) return false;
  return p.includes("/") || /\.[A-Za-z][A-Za-z0-9]{0,9}(:\d+(-\d+)?(:\d+)?|#L\d+(-L?\d+)?)?$/.test(p);
}
// proseRefs finds the paths in plain text: runs of path characters that
// hold a "/". What touches one (日本語, a bracket, a space) ends it, and
// sentence punctuation at its end isn't part of it.
function proseRefs(text) {
  const out = [];
  for (const m of String(text).matchAll(/[\w./@+:~#-]+/g)) {
    const ref = m[0].replace(/[.,:;]+$/, "");
    if (ref.includes("/") && refLike(ref)) out.push({ at: m.index, ref });
  }
  return out;
}
// <<< fileref

// askRefs asks one session's machine about paths, many replies at a time:
// answer(ref → {path, line, dir, more} | null) is called at once for what
// is known. "Not there" is asked again after a while — the file may come.
const refMemo = new Map(); // "<dev>\t<sid>" → {known: Map, queue: Set, waiting: []}
const REF_RETRY_MS = 60 * 1000;
function askRefs(devId, sid, refs, answer) {
  const key = devId + "\t" + sid;
  let m = refMemo.get(key);
  if (!m) refMemo.set(key, m = { known: new Map(), queue: new Set(), waiting: [], timer: 0, off: false });
  const fresh = (r) => { const k = m.known.get(r); return k && (k.hit || Date.now() - k.at < REF_RETRY_MS); };
  const hit = (r) => m.known.get(r)?.hit || null;
  if (m.off || refs.every(fresh)) return answer(hit);
  refs.forEach((r) => { if (!fresh(r)) m.queue.add(r); });
  m.waiting.push(() => answer(hit));
  if (m.timer) return;
  m.timer = setTimeout(async () => {
    m.timer = 0;
    const ask = [...m.queue], done = m.waiting;
    m.queue = new Set();
    m.waiting = [];
    try {
      for (let i = 0; i < ask.length; i += 100) {
        const part = ask.slice(i, i + 100);
        const j = await dev(devId).post("/hub/fs/resolve", { session: sid, refs: part });
        const got = new Map((j.refs || []).map((r) => [r.ref, r]));
        for (const r of part) m.known.set(r, { hit: got.get(r) || null, at: Date.now() });
      }
    } catch (e) {
      // An older collector, or files are OFF there: no links from it.
      if (e.status === 403 || e.status === 404) m.off = true;
    }
    done.forEach((f) => f());
  }, 60);
}

// fileLinks makes the paths in a rendered reply open the file pane
// (open(path, {line, dir})): inline `code` and paths in the prose. Code
// blocks and existing links are left alone.
function fileLinks(el, ask, open) {
  const codes = [], texts = [], refs = new Set();
  for (const c of el.querySelectorAll("code")) {
    if (c.closest("pre, a, button") || !refLike(c.textContent)) continue;
    codes.push(c);
    refs.add(c.textContent.trim());
  }
  const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT, {
    acceptNode: (n) => n.parentElement?.closest("a, button, pre, code, textarea, input") ? NodeFilter.FILTER_REJECT
      : n.data.includes("/") ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_SKIP,
  });
  for (let n = walker.nextNode(); n; n = walker.nextNode()) {
    const found = proseRefs(n.data);
    if (!found.length) continue;
    texts.push([n, found]);
    found.forEach((f) => refs.add(f.ref));
  }
  if (!refs.size) return el;
  const link = (f, ...kids) => h("button", { type: "button", class: "file-link",
    title: f.more ? T("候補が {0} 件あります", f.more.length + 1) : f.dir ? T("フォルダを横に開く: {0}", f.path) : T("横に開く: {0}", f.path + (f.line ? ":" + f.line : "")),
    onclick: (e) => { e.preventDefault(); e.stopPropagation(); if (f.more) pickFile(f, open); else open(f.path, { line: f.line, dir: f.dir }); } }, ...kids);
  ask([...refs], (hit) => {
    for (const c of codes) {
      const f = hit(c.textContent.trim());
      if (f) c.replaceWith(link(f, c.cloneNode(true)));
    }
    for (const [n, found] of texts) {
      const frag = document.createDocumentFragment();
      let at = 0;
      for (const { at: i, ref } of found) {
        const f = hit(ref);
        if (!f) continue;
        frag.append(n.data.slice(at, i), link(f, ref));
        at = i + ref.length;
      }
      if (!at) continue;
      frag.append(n.data.slice(at));
      n.replaceWith(frag);
    }
  });
  return el;
}

// pickFile asks which file a name in a reply means when several fit.
function pickFile(f, open) {
  dialog((body, close) => {
    body.append(h("h1", {}, T("どのファイルを開きますか？")), h("div", { class: "muted small" }, f.ref),
      h("div", { class: "fv-pick" }, ...[f.path, ...f.more].map((p) =>
        h("button", { type: "button", class: "btn", onclick: () => { close(); open(p, { line: f.line }); } }, p))),
      h("div", { class: "actions" }, h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("キャンセル"))));
  });
}

function md(text) {
  const out = [];
  const lines = text.split("\n");
  let i = 0, callout = false;
  // Open lists, outermost first: {tag, indent}. A deeper-indented item
  // opens a list inside the open <li>, so "  - x" nests under "- y".
  const lists = [];
  const closeList = () => { while (lists.length) out.push(`</li></${lists.pop().tag}>`); };
  const listItem = (tag, indent, body) => {
    while (lists.length && lists.at(-1).indent > indent) out.push(`</li></${lists.pop().tag}>`);
    const top = lists.at(-1);
    if (top && top.indent === indent && top.tag !== tag) out.push(`</li></${lists.pop().tag}>`);
    if (lists.at(-1)?.indent === indent) out.push("</li>");
    else { out.push(`<${tag}>`); lists.push({ tag, indent }); }
    out.push(`<li>${inlineMd(body)}`);
  };
  while (i < lines.length) {
    const line = lines[i];
    const fence = line.match(/^\s*```(\S*)/);
    if (fence) {
      closeList();
      const buf = [];
      i++;
      while (i < lines.length && !/^\s*```/.test(lines[i])) buf.push(lines[i++]);
      i++;
      out.push(`<pre class="code"><code>${esc(buf.join("\n"))}</code></pre>`);
      continue;
    }
    // Tables: consecutive "| a | b |" lines; the |---| row is dropped.
    if (/^\s*\|.*\|\s*$/.test(line)) {
      closeList();
      const rows = [];
      while (i < lines.length && /^\s*\|.*\|\s*$/.test(lines[i])) rows.push(lines[i++]);
      const cells = (r) => r.trim().replace(/^\||\|$/g, "").split("|").map((c) => inlineMd(esc(c.trim())));
      const body = rows.filter((r) => !/^\s*\|[\s:|-]+\|\s*$/.test(r)).map(cells);
      const head = rows.length > 1 && /^\s*\|[\s:|-]+\|\s*$/.test(rows[1]) ? body.shift() : null;
      out.push(`<div class="md-table"><table>${head ? `<thead><tr>${head.map((c) => `<th>${c}</th>`).join("")}</tr></thead>` : ""}<tbody>${body.map((r) => `<tr>${r.map((c) => `<td>${c}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`);
      continue;
    }
    const e = esc(line);
    let m;
    if ((m = e.match(/^(#{1,4})\s+(.*)$/))) {
      closeList();
      out.push(`<div class="md-h">${inlineMd(m[2])}</div>`);
    } else if ((m = e.match(/^(\s*)[-*]\s+(.*)$/))) {
      listItem("ul", m[1].replace(/\t/g, "    ").length, m[2]);
    } else if ((m = e.match(/^(\s*)\d+[.)]\s+(.*)$/))) {
      listItem("ol", m[1].replace(/\t/g, "    ").length, m[2]);
    } else if (/^\s*`?★\s*Insight\s*─+`?\s*$/.test(line)) {
      // Claude's explanatory-style "★ Insight ───" … "───" block: a callout.
      closeList();
      out.push('<div class="md-callout"><div class="md-callout-h">★ Insight</div>');
      callout = true;
    } else if (/^\s*`?─{8,}`?\s*$/.test(line)) {
      closeList();
      out.push(callout ? "</div>" : '<hr class="md-hr">');
      callout = false;
    } else if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      closeList();
      out.push('<hr class="md-hr">');
    } else if (e.trim() === "") {
      closeList();
      out.push('<div class="md-gap"></div>');
    } else {
      closeList();
      out.push(`<div>${inlineMd(e)}</div>`);
    }
    i++;
  }
  closeList();
  if (callout) out.push("</div>");
  return out.join("");
}

// ---- transcript → chat items ----

// decodeEntries turns a transcript chunk into its JSON entries. A tail
// read usually starts mid-line; that fragment just fails to parse.
function decodeEntries(b64) {
  if (!b64) return [];
  const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  const out = [];
  for (const line of new TextDecoder().decode(bytes).split("\n")) {
    try { out.push(JSON.parse(line)); } catch {}
  }
  return out;
}

function parseTranscript(entries, opts = {}) {
  const raw = [];
  const tools = new Map(); // tool_use id → item
  // Every item carries its entry's time (at, ms) for the chat's times and
  // day / gap dividers (chatTimeline).
  let at = 0;
  const items = { push: (it) => raw.push(Object.assign(it, at ? { at } : {})) };
  for (const e of entries) {
    at = e.timestamp ? Date.parse(e.timestamp) || 0 : 0;
    // A message sent while Claude was working is recorded as a
    // queued_command attachment, not a user turn.
    // Only human-sent ones: background-task notifications use the same
    // attachment type (origin.kind "task-notification").
    if (e.type === "attachment" && e.attachment?.type === "queued_command" && (!e.isSidechain || opts.sidechain)) {
      if ((e.attachment.origin?.kind ?? "human") !== "human") continue;
      const q = e.attachment.prompt;
      const t = typeof q === "string" ? q : Array.isArray(q) ? q.map((x) => x.text || "").join("") : "";
      if (t.trim()) items.push({ kind: "user", text: t.trim(), queued: true });
      continue;
    }
    if ((e.type !== "user" && e.type !== "assistant") || !e.message || (e.isSidechain && !opts.sidechain)) continue;
    // Context compaction writes its summary as a user turn; show a note instead.
    if (e.isCompactSummary) { items.push({ kind: "note", text: T("会話が長くなったため要約して続行しました") }); continue; }
    // Files Claude sent the operator (SendUserFile): shown as images /
    // download cards after the tool call.
    const att = e.toolUseResult?.attachments;
    if (e.type === "user" && Array.isArray(att) && att.length) {
      items.push({ kind: "files", caption: e.toolUseResult.caption || "", files: att.filter((a) => a?.path) });
    }
    const c = e.message.content;
    const parts = typeof c === "string" ? [{ type: "text", text: c }] : Array.isArray(c) ? c : [];
    for (const p of parts) {
      if (p.type === "text" && p.text?.trim()) {
        let t = p.text.trim();
        if (e.type === "user") {
          if ((e.origin?.kind ?? "human") !== "human") continue;
          if (e.isMeta || /^<(local-command|system-reminder|task-notification)/.test(t)) continue;
          const cmd = t.match(/<command-name>([^<]*)<\/command-name>/);
          if (cmd) {
            const args = t.match(/<command-args>([\s\S]*?)<\/command-args>/)?.[1]?.trim();
            items.push({ kind: "user", text: cmd[1] + (args ? " " + args : "") });
            continue;
          }
          if (/^\[Request interrupted/.test(t)) { items.push({ kind: "note", text: T("中断しました") }); continue; }
          // Bash mode ("! cmd"): the command, then its output as its own entry.
          const bin = t.match(/^<bash-input>([\s\S]*)<\/bash-input>$/);
          if (bin) { items.push({ kind: "user", text: "! " + bin[1].trim() }); continue; }
          if (/^<bash-(stdout|stderr)>/.test(t)) {
            const tag = (k) => t.match(new RegExp(`<bash-${k}>([\\s\\S]*?)</bash-${k}>`))?.[1] || "";
            items.push({ kind: "bashout", stdout: tag("stdout").trimEnd(), stderr: tag("stderr").trimEnd() });
            continue;
          }
          items.push(e.uuid ? { kind: "user", text: t, uuid: e.uuid } : { kind: "user", text: t });
        } else {
          items.push({ kind: "assistant", text: t });
        }
      } else if (p.type === "thinking" && p.thinking?.trim()) {
        items.push({ kind: "thinking", text: p.thinking.trim() });
      } else if (p.type === "tool_use") {
        const it = { kind: "tool", id: p.id, name: p.name, input: p.input || {}, result: null, error: false };
        tools.set(p.id, it);
        items.push(it);
      } else if (p.type === "tool_result") {
        const it = tools.get(p.tool_use_id);
        if (!it) continue;
        const rc = p.content;
        it.result = typeof rc === "string" ? rc : Array.isArray(rc) ? rc.map((x) => x.text || (x.type === "image" ? T("[画像]") : "")).join("\n") : "";
        it.error = !!p.is_error;
        if (e.toolUseResult?.answers) it.answers = e.toolUseResult.answers;
      } else if (p.type === "image") {
        const src = p.source?.type === "base64" && /^image\/(png|jpeg|gif|webp)$/.test(p.source.media_type || "")
          ? `data:${p.source.media_type};base64,${p.source.data}` : null;
        items.push(src ? { kind: "image", role: e.type, src } : { kind: e.type === "user" ? "user" : "assistant", text: T("[画像]") });
      }
    }
  }
  return raw;
}

// ---- chat times ----

// A gap this long between two messages gets a divider with the time, like a
// messaging app; a new day always gets one with the date.
const CHAT_GAP_MS = 60 * 60 * 1000;
const WEEK_JA = "日月火水木金土";
function dayKey(t) { const d = new Date(t); return `${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`; }
function hhmm(t) { const d = new Date(t); return `${d.getHours()}:${String(d.getMinutes()).padStart(2, "0")}`; }
// dayLabel: 今日 / 昨日 / 10月14日（火） / 2025年12月3日（水）.
function dayLabel(t) {
  const d = new Date(t), now = new Date();
  if (dayKey(t) === dayKey(now)) return T("今日");
  if (dayKey(t) === dayKey(now.getTime() - 86400000)) return T("昨日");
  const thisYear = d.getFullYear() === now.getFullYear();
  if (LANG === "en") return d.toLocaleDateString("en", { weekday: "short", month: "short", day: "numeric", year: thisYear ? undefined : "numeric" });
  const md = `${d.getMonth() + 1}月${d.getDate()}日（${WEEK_JA[d.getDay()]}）`;
  return thisYear ? md : `${d.getFullYear()}年${md}`;
}
// chatDivider says what comes before an item at time t after one at prev:
// the day when it changed, the time after a long gap, else nothing.
function chatDivider(prev, t) {
  if (!t) return "";
  if (!prev || dayKey(prev) !== dayKey(t)) return dayLabel(t) + " " + hhmm(t);
  if (t - prev >= CHAT_GAP_MS) return hhmm(t);
  return "";
}
// The messages that show their own time: what you typed and Claude's replies.
const TIMED_KINDS = new Set(["user", "assistant", "image", "bashout", "files"]);
function msgTime(it) {
  return h("div", { class: "msg-time " + (it.kind === "user" || it.role === "user" ? "mine" : "theirs"), title: new Date(it.at).toLocaleString("ja-JP") }, hhmm(it.at));
}

// >>> toolhead
// What a tool call's row says while it is closed. Tested through node by
// TestToolHead (internal/hub/toolhead_test.go, cases in testdata/toolhead.json);
// the Android app's toolHead / toolName / toolCommand (logic/Transcript.kt) are
// the twins — keep the rules alike.

// toolName: "mcp__home-gw__grafana__query_loki_logs" → "home-gw/grafana/query_loki_logs".
function toolName(name) {
  name = String(name || "");
  return name.startsWith("mcp__") ? name.slice(5).split("__").join("/") : name;
}

// toolHead is the headline: { text, said }. said = Claude's own one-line
// `description` of the call ("Qm guest exec で Strata の設定を見る"), shown as
// prose; otherwise the argument that names the call best (file name, search
// pattern, URL, an MCP tool's arguments…), shown as code.
function toolHead(name, inp) {
  inp = inp && typeof inp === "object" && !Array.isArray(inp) ? inp : {};
  const str = (k) => (typeof inp[k] === "string" ? inp[k].trim() : "");
  const line = (v) => v.split("\n")[0].trim().slice(0, 200);
  const base = (p) => p.replace(/\/+$/, "").split("/").pop() || p;
  const code = (v) => ({ text: line(v), said: false });
  const said = str("description");
  if (said) return { text: line(said), said: true };
  switch (name) {
    case "Read": case "Edit": case "Write": case "MultiEdit": case "NotebookEdit": {
      const f = str("file_path") || str("notebook_path");
      if (f) return code(base(f));
      break;
    }
    case "Grep": case "Glob":
      if (str("pattern")) return code(str("pattern"));
      break;
    case "Skill":
      if (str("skill")) return code(str("skill"));
      break;
    case "TodoWrite": {
      const todos = Array.isArray(inp.todos) ? inp.todos : [];
      const now = todos.find((t) => t && t.status === "in_progress") || todos[0];
      if (now && typeof now.content === "string" && now.content.trim()) return { text: line(now.content.trim()), said: true };
      break;
    }
  }
  for (const k of ["command", "file_path", "path", "pattern", "url", "query", "prompt"]) {
    if (str(k)) return code(k === "file_path" ? base(str(k)) : str(k));
  }
  // Anything else (MCP tools): the plain arguments as key=value; a lone
  // text argument stands by itself.
  const plain = Object.keys(inp).filter((k) => str(k) || typeof inp[k] === "number" || typeof inp[k] === "boolean");
  if (plain.length === 1 && str(plain[0])) return code(str(plain[0]));
  return code(plain.map((k) => k + "=" + (str(k) ? line(str(k)) : inp[k])).join(" "));
}

// toolCommand: the command line of a call that has one (Bash), else "".
function toolCommand(inp) {
  return inp && typeof inp.command === "string" ? inp.command : "";
}

// toolRest: the input without what the row already shows on its own (the
// description in the headline, the command in its own block); null when
// nothing is left.
function toolRest(inp) {
  const rest = {};
  for (const k of Object.keys(inp || {})) if (k !== "command" && k !== "description") rest[k] = inp[k];
  return Object.keys(rest).length ? rest : null;
}
// <<< toolhead

// toolInputNodes: a call's input opened up — `$ command` in full, then the
// other arguments; a call with no command shows its whole input.
function toolInputNodes(inp) {
  const cmd = toolCommand(inp);
  if (!cmd) return [h("pre", {}, JSON.stringify(inp, null, 2).slice(0, 4000))];
  const rest = toolRest(inp);
  return [h("pre", { class: "cmd" }, "$ " + cmd), rest ? h("pre", { class: "rest" }, JSON.stringify(rest, null, 2).slice(0, 4000)) : null];
}

// askCard renders an AskUserQuestion. Pending (no tool_result yet) and the
// session hosted by ccdash → an answerable form; the element is cached by
// tool id so the 1.5 s re-render doesn't wipe half-made choices. Answered →
// a read-only summary from toolUseResult.answers.
function askCard(it, ctx) {
  const qs = Array.isArray(it.input.questions) ? it.input.questions : [];
  if (it.result != null) {
    const ans = it.answers || {};
    return h("div", { class: "ask done" },
      h("div", { class: "ask-head" }, T("質問に回答しました")),
      qs.map((q) => h("div", { class: "ask-q" }, h("div", { class: "muted small" }, q.question), h("div", {}, "→ " + (ans[q.question] ?? T("（回答なし）"))))));
  }
  if (ctx.askCards.has(it.id)) {
    const el = ctx.askCards.get(it.id);
    el.querySelector(".ask-submit").disabled = !ctx.hosted() || el.dataset.busy === "1";
    return el;
  }
  const state = qs.map(() => ({ picks: new Set(), other: "" }));
  const el = h("div", { class: "ask" }, h("div", { class: "ask-head" }, T("Claude からの質問")));
  qs.forEach((q, qi) => {
    const multi = !!q.multiSelect;
    const opts = h("div", { class: "ask-opts" });
    const other = h("input", { placeholder: multi ? "" : T("その他（自由入力）"), class: "ask-other", hidden: multi });
    const paint = () => opts.querySelectorAll(".ask-opt").forEach((b, i) => {
      const on = state[qi].picks.has(i);
      b.classList.toggle("on", on);
      b.querySelector(".ask-mark").textContent = multi ? (on ? "☑" : "☐") : (on ? "●" : "○");
    });
    (q.options || []).forEach((o, oi) => {
      opts.append(h("button", { type: "button", class: "ask-opt", onclick: () => {
        const p = state[qi].picks;
        if (multi) p.has(oi) ? p.delete(oi) : p.add(oi);
        else { p.clear(); p.add(oi); other.value = ""; state[qi].other = ""; }
        paint();
      } }, h("span", { class: "ask-mark" }, multi ? "☐" : "○"), h("span", {}, h("b", {}, o.label), o.description && o.description !== o.label ? h("div", { class: "muted small" }, o.description) : null)));
    });
    other.addEventListener("input", () => { state[qi].other = other.value; if (other.value) { state[qi].picks.clear(); paint(); } });
    el.append(h("div", { class: "ask-q" },
      h("div", { class: "row" }, q.header ? h("span", { class: "chip" }, q.header) : null, multi ? h("span", { class: "muted small" }, T("複数選択可")) : null),
      h("div", { class: "ask-text" }, q.question), opts, other));
  });
  const submit = h("button", { type: "button", class: "btn primary ask-submit", disabled: !ctx.hosted(), onclick: async () => {
    const missing = state.findIndex((st) => !st.picks.size && !st.other.trim());
    if (missing >= 0) { toast(T("「{0}」に回答してください", qs[missing].header || qs[missing].question)); return; }
    el.dataset.busy = "1";
    submit.disabled = true;
    submit.textContent = T("送信中…");
    try {
      await ctx.answer(qs, state);
      submit.textContent = T("回答しました");
    } catch (e) {
      toast(e.message);
      el.dataset.busy = "";
      submit.disabled = false;
      submit.textContent = T("回答する");
    }
  } }, T("回答する"));
  el.append(h("div", { class: "row" }, submit, ctx.hosted() ? null : h("span", { class: "muted small" }, T("このセッションは ccdash 上で動いていないため、ここからは回答できません"))));
  ctx.askCards.set(it.id, el);
  return el;
}

// userText splits a user turn around Claude Code's paste wrappers
// (<pasted_content id="…"> … </pasted_content id="…">): typed text stays
// as is, each paste becomes a collapsed block.
const PASTE_RE = /<pasted_content id="[^"]*">\n?([\s\S]*?)\n?<\/pasted_content id="[^"]*">/g;
// >>> senders
// What an outside sender typed as the operator (docs/decisions/0013):
// the collector lists it per session (GET /api/sessions/{id}/inputs) with
// the transcript entry it became. markSenders puts the sender on those
// prompts (it.src) and says whether one is still waiting for its entry;
// senderBubble draws the bubble on a ground tinted with the sender's
// colour, under "<label>から". The Android app's twin is
// logic/Senders.kt — keep the two alike.
const SENDER_COLOR_RE = /^#[0-9a-fA-F]{6}$/;
function markSenders(items, inputs, now = Date.now()) {
  const by = new Map();
  let waiting = false;
  for (const x of inputs || []) {
    if (x.entry_uuid) by.set(x.entry_uuid, { label: x.label || x.sender, color: SENDER_COLOR_RE.test(x.color) ? x.color : "", sender: x.sender,
      start: typeof x.ref === "string" && x.ref.startsWith(SENDER_START_REF) });
    else if (now - Date.parse(x.delivered_at) < 120000) waiting = true;
  }
  for (const it of items) if (it.kind === "user" && it.uuid && by.has(it.uuid)) it.src = by.get(it.uuid);
  return waiting;
}
function senderBubble(it) {
  const src = it.src;
  // start: the request a sender's start_session started the session with
  // (written by the front end's model, docs/decisions/0014).
  const title = src.start ? T("{0} がセッションを起動したときの依頼", src.label) : T("{0} から届いた入力（本人の入力として扱われます）", src.label);
  return h("div", { class: "bubble user ext", style: src.color ? `--sender:${src.color}` : null, title },
    h("div", { class: "ext-from" }, h("span", { class: "ext-dot", "aria-hidden": "true" }), T("{0}から", src.label)),
    ...userText(it.text));
}
// Sessions an outside sender started (ccdash mcp --sender, 0014) have the
// parent "sender:<name>": the list marks them with the sender's name and
// colour (senderParentChip; the looks come from the host's /api/senders).
const SENDER_PARENT = "sender:", SENDER_START_REF = "start:";
function senderOfParent(p) { return typeof p === "string" && p.startsWith(SENDER_PARENT) ? p.slice(SENDER_PARENT.length) : ""; }
// <<< senders
const senderLooks = new Map(); // device id → Map(name → {label, color})
function senderLook(dev, name) {
  if (!senderLooks.has(dev)) {
    const m = new Map();
    senderLooks.set(dev, m);
    sharedGet(dev, "/api/senders", 60000).then((list) => {
      for (const x of list || []) m.set(x.name, { label: x.label || x.name, color: SENDER_COLOR_RE.test(x.color) ? x.color : "" });
    }).catch(() => setTimeout(() => senderLooks.delete(dev), 60000));
  }
  return senderLooks.get(dev).get(name) || { label: name, color: "" };
}
function senderParentChip(s, dev) {
  const name = senderOfParent(s.parent);
  if (!name) return null;
  const look = senderLook(dev, name);
  return h("span", { class: "chip via sender", style: look.color ? `--sender:${look.color}` : null, title: T("{0} が起動したセッション", look.label) },
    h("span", { class: "ext-dot", "aria-hidden": "true" }), look.label);
}

function userText(text) {
  const out = [];
  let at = 0;
  for (const m of text.matchAll(PASTE_RE)) {
    const before = text.slice(at, m.index).trim();
    if (before) out.push(h("div", {}, before));
    const body = m[1];
    const n = body.split("\n").length;
    out.push(h("details", { class: "paste" }, h("summary", {}, T("📋 貼り付け（{0} 行）", n)), h("pre", {}, body)));
    at = m.index + m[0].length;
  }
  const rest = text.slice(at).trim();
  if (rest || !out.length) out.push(h("div", {}, rest));
  return out;
}

// ---- links to this portal ----

// followPortalLink keeps links to this hub (a session link from ccdash mcp,
// <hub>/s/<id>, or a /#/… route) in the current tab / installed app,
// moving to the chat in place instead of opening a new browser tab.
async function followPortalLink(e) {
  const a = e.target.closest?.("a[href]");
  if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  let u;
  try { u = new URL(a.href, location.href); } catch { return; }
  if (u.origin !== location.origin) return;
  const sm = u.pathname.match(/^\/s\/([^/]+)\/?$/);
  if (!sm && !(u.pathname === "/" && u.hash.startsWith("#/"))) return;
  e.preventDefault();
  if (!sm) { location.hash = u.hash; return; }
  const sid = decodeURIComponent(sm[1]);
  const from = location.hash;
  try {
    const r = await api(`/api/locate/${encodeURIComponent(sid)}`);
    linkView(u);
    location.hash = sessionLinkHash(r.device_id, sid, from, sessionHome);
    noteOutsideView(r.device_id, sid);
  } catch {
    toast(T("このセッションを持つ端末が見つかりません（オフラインかもしれません）"), 4000);
  }
}

// sessionHome: which of the two pages that show a chat this browser used
// last — "o" (the 統括 page) or "d" (the session list). A link to a session
// opened from neither (a notification, home, a fresh window) lands there.
const sessionHomeKey = "ccdash.sessionHome";
let sessionHome = (() => { try { return localStorage.getItem(sessionHomeKey) || "d"; } catch { return "d"; } })();
function noteSessionHome(first) {
  const home = first === "o" ? "o" : first === "d" || first === "s" ? "d" : "";
  if (!home || home === sessionHome) return;
  sessionHome = home;
  try { localStorage.setItem(sessionHomeKey, home); } catch {}
}

// linkView: a link that names a View (?view=) opens in it; one that doesn't
// keeps the View that is picked.
function linkView(u) {
  const v = u?.searchParams?.get("view");
  if (v && v !== viewSel) setView(v);
}

// noteOutsideView says so when a session opened from a link is not in the
// picked View: the chat opens anyway and the View stays (chats are never
// narrowed), so the list beside it may not show the row.
async function noteOutsideView(dev, sid) {
  if (!viewNarrows()) return;
  try {
    const { sessions } = await allSessions();
    const s = sessions.find((x) => x._dev === dev && x.session_id === sid);
    if (s && !viewIndex(viewDefs, sessions).has(viewSel, s)) toast(T("このセッションは View「{0}」に入っていません（View はそのまま）", viewName()), 5000);
  } catch {}
}

// ---- document preview (Markdown / HTML reports Claude wrote or sent) ----

// previewKind: "md" | "html" | "txt" for a previewable path, else "".
function previewKind(path) {
  const ext = (path.match(/\.([a-z0-9]+)$/i)?.[1] || "").toLowerCase();
  return { md: "md", markdown: "md", html: "html", htm: "html", txt: "txt" }[ext] || "";
}

// loadScript adds a vendored script once (marked / DOMPurify load only
// when a preview is opened).
const scriptLoads = new Map();
function loadScript(src) {
  if (!scriptLoads.has(src)) scriptLoads.set(src, new Promise((res, rej) => document.head.append(h("script", { src, onload: res, onerror: () => rej(new Error(T("読み込めませんでした: ") + src)) }))));
  return scriptLoads.get(src);
}

// previewFile opens a document: Markdown rendered (marked + DOMPurify),
// an HTML report in a sandboxed frame (scripts run in an opaque origin — no
// access to the portal), plain text as is. The file comes from the device's
// /hub/file (transcript-recorded paths only). It opens either as a large
// viewer or (desktop) in a sidebar beside the chat; the bar's button
// switches, and the choice is remembered.
const previewModeKey = "ccdash.previewMode";
function previewMode() {
  if (!matchMedia("(min-width: 768px)").matches) return "modal";
  try { return localStorage.getItem(previewModeKey) === "side" ? "side" : "modal"; } catch { return "modal"; }
}
async function previewFile(url, path, mode = previewMode()) {
  const kind = previewKind(path), name = path.split("/").pop();
  const content = h("div", { class: "viewer-body" }, h("div", { class: "muted" }, T("読み込み中…")));
  let close;
  const swap = h("button", { type: "button", class: "btn small icon hide-sm", title: mode === "side" ? T("大きく開く") : T("サイドバーで開く"), "aria-label": mode === "side" ? T("大きく開く") : T("サイドバーで開く"),
    onclick: () => { const next = mode === "side" ? "modal" : "side"; try { localStorage.setItem(previewModeKey, next); } catch {} close(); previewFile(url, path, next); } },
    icon(mode === "side" ? "expand" : "sidebar"));
  const bar = h("div", { class: "viewer-bar" },
    h("button", { type: "button", class: "btn small icon", "aria-label": T("閉じる"), title: T("閉じる"), onclick: () => close() }, icon("x")),
    h("div", { class: "grow viewer-title" }, h("b", {}, name), h("span", { class: "muted small mono" }, path)),
    swap,
    h("a", { class: "btn small", href: url, download: name }, icon("download"), h("span", { class: "hide-sm" }, T("ダウンロード"))));
  if (mode === "side") {
    document.querySelector("#side")?.remove();
    const side = h("aside", { id: "side", class: "viewer side" }, sideHandle(), bar, content);
    close = () => { side.remove(); document.body.classList.remove("side-open"); };
    document.body.append(side);
    document.body.classList.add("side-open");
  } else {
    const dlg = h("dialog", { class: "viewer" }, bar, content);
    close = () => dlg.close();
    dlg.addEventListener("close", () => dlg.remove());
    dlg.addEventListener("click", (e) => { if (e.target === dlg) dlg.close(); });
    document.body.append(dlg);
    dlg.showModal();
  }
  try {
    const r = await fetch(url, { credentials: "same-origin" });
    if (!r.ok) throw new Error(r.status === 404 ? T("ファイルが見つかりません（端末から消えたか、移動されました）") : (await r.text()).trim() || r.statusText);
    const text = await r.text();
    if (kind === "html") {
      content.replaceChildren(h("iframe", { class: "viewer-frame", sandbox: "allow-scripts allow-popups", srcdoc: text, title: name }));
    } else if (kind === "md") {
      await Promise.all([loadScript("vendor/marked@12.0.2/marked.min.js"), loadScript("vendor/dompurify@3.4.16/purify.min.js")]);
      const doc = h("article", { class: "doc" });
      doc.innerHTML = DOMPurify.sanitize(marked.parse(text, { gfm: true, breaks: false }));
      for (const a of doc.querySelectorAll("a[href]")) { a.target = "_blank"; a.rel = "noopener noreferrer"; }
      content.replaceChildren(doc);
    } else {
      content.replaceChildren(h("pre", { class: "doc-text" }, text));
    }
  } catch (e) {
    content.replaceChildren(h("div", { class: "empty" }, e.message));
  }
}

// fmtSize: 624633 → "610 KB".
function fmtSize(n) {
  if (!n && n !== 0) return "";
  const u = ["B", "KB", "MB", "GB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(n < 10 ? 1 : 0) : n) + " " + u[i];
}

// ---- the file pane (docs/decisions/0012-file-viewer.md) ----

// openFilePane shows a session's files beside the chat — in the preview
// sidebar's place (#side; a full-screen sheet on a phone): the files the
// session made, a tree of its working directory, and one file, Markdown rendered (marked +
// DOMPurify), code and text with line numbers, images inline, HTML in a
// sandboxed frame, anything else as a download card. Everything is read
// from the device that holds the session (/hub/fs/list, /hub/fs/read),
// which applies every limit (cwd only, no secrets, size caps); while the
// pane is visible the open file is re-read with If-Modified-Since (304 =
// unchanged), so a draft being written updates in place. One pane at a
// time; opening another session's file replaces it.
// The right pane's width (#side: the file pane and the preview sidebar):
// dragged on its left edge like the session list, kept per browser in
// localStorage (ccdash.sideWidth, percent of the window); the CSS keeps
// it ≥ 320px and leaves the page ≥ 400px. Double-click = the default.
const sideWidthKey = "ccdash.sideWidth";
function setSidePick(pct) {
  if (pct == null) document.documentElement.style.removeProperty("--side-pick");
  else document.documentElement.style.setProperty("--side-pick", Math.min(85, Math.max(15, pct)).toFixed(1) + "vw");
}
try { setSidePick(+localStorage.getItem(sideWidthKey) || null); } catch {}
function sideHandle() {
  const handle = h("div", { class: "split-handle side-handle", title: T("ドラッグで幅を変更（ダブルクリックで初期値、← → キーでも調整）"), tabindex: "0", role: "separator", "aria-orientation": "vertical" });
  const cur = () => (parseFloat(getComputedStyle(handle.parentElement).width) / innerWidth) * 100;
  const save = () => { try { localStorage.setItem(sideWidthKey, cur().toFixed(1)); } catch {} };
  let frame = 0;
  const relayout = () => { if (!frame) frame = requestAnimationFrame(() => { frame = 0; window.dispatchEvent(new Event("resize")); }); };
  handle.addEventListener("pointerdown", (e) => {
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    document.body.classList.add("side-resizing");
    const move = (ev) => { setSidePick(((innerWidth - ev.clientX) / innerWidth) * 100); relayout(); };
    const up = () => {
      document.body.classList.remove("side-resizing");
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", up);
      handle.removeEventListener("pointercancel", up);
      // Keep what is shown: the CSS limits may have stopped the drag short.
      setSidePick(cur());
      save();
      relayout();
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", up);
    handle.addEventListener("pointercancel", up);
  });
  handle.addEventListener("dblclick", () => {
    try { localStorage.removeItem(sideWidthKey); } catch {}
    setSidePick(null);
    relayout();
  });
  handle.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    setSidePick(cur() + (e.key === "ArrowLeft" ? 1 : -1));
    save();
    relayout();
  });
  return handle;
}

let filePaneCur = null;
// open_file calls this browser has shown ("<dev>\t<sid>" → at, ms); one
// older than VIEW_FRESH_MS no longer opens by itself (the chat's card does).
const viewSeenKey = "ccdash.viewSeen";
const VIEW_FRESH_MS = 30 * 60 * 1000;
function openFilePane(devId, sid, opts = {}) {
  if (filePaneCur && filePaneCur.dev === devId && filePaneCur.sid === sid && filePaneCur.alive()) {
    if (opts.owner) filePaneCur.owner = opts.owner;
    if (opts.dir) filePaneCur.showDir(opts.path);
    else if (opts.path) filePaneCur.show(opts.path, opts);
    else filePaneCur.setTree(true);
    return filePaneCur;
  }
  filePaneCur?.close();
  filePaneCur = filePane(devId, sid, opts);
  return filePaneCur;
}

function fvJoin(dir, href) {
  const out = [];
  for (const part of ((href.startsWith("/") ? "" : dir + "/") + href).split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") { if (!out.length) return null; out.pop(); } else out.push(part);
  }
  // A file outside the working directory goes by its absolute path.
  return (dir.startsWith("/") && !href.startsWith("/") ? "/" : "") + out.join("/");
}

function filePane(devId, sid, { path = "", dir = false, line = 0, heading = "", from = "", owner = null, insert = null } = {}) {
  const enc = encodeURIComponent;
  const base = `/api/d/${devId}/hub/fs/`;
  const readURL = (p, extra = "") => `${base}read?session=${enc(sid)}&path=${enc(p)}${extra}`;
  const wide = matchMedia("(min-width: 768px)").matches;
  let cur = "", lastMod = "", kind = "", closed = false, timer = 0, jump = null;
  const nameEl = h("b", {}, T("ファイル"));
  const pathEl = h("span", { class: "muted small mono" });
  const fromEl = h("span", { class: "muted small", hidden: true });
  const flashEl = h("span", { class: "fv-flash", hidden: true, "aria-live": "polite" });
  const treeBtn = h("button", { type: "button", class: "btn small icon", title: T("ファイルの一覧に戻る"), "aria-label": T("ファイルの一覧に戻る"), onclick: () => setTree(treeEl.hidden || !cur) }, icon("tree"));
  const insertBtn = insert ? h("button", { type: "button", class: "btn small", hidden: true, title: T("このファイルのパスをチャットの入力欄に入れる"), onclick: () => cur && insert(cur) }, T("パスを入力")) : null;
  const dlBtn = h("a", { class: "btn small icon", hidden: true, title: T("ダウンロード"), "aria-label": T("ダウンロード") }, icon("download"));
  const bar = h("div", { class: "viewer-bar" },
    h("button", { type: "button", class: "btn small icon", "aria-label": T("閉じる"), title: T("閉じる"), onclick: () => api.close() }, icon("x")),
    h("div", { class: "grow viewer-title" }, h("span", {}, nameEl, " ", flashEl), pathEl, fromEl),
    treeBtn, insertBtn, dlBtn);
  const treeEl = h("nav", { class: "fv-tree", hidden: true, "aria-label": T("ファイルのツリー") });
  const content = h("div", { class: "viewer-body fv-body" }, h("div", { class: "empty" }, T("一覧からファイルを選んでください")));
  const main = h("div", { class: "fv-main" }, treeEl, content);
  let box, dlg = null;
  if (wide) {
    document.querySelector("#side")?.remove();
    box = h("aside", { id: "side", class: "viewer side fv", "aria-label": T("ファイル") }, sideHandle(), bar, main);
    document.body.append(box);
    document.body.classList.add("side-open");
  } else {
    box = dlg = h("dialog", { class: "viewer fv" }, bar, main);
    dlg.addEventListener("close", () => api.close());
    document.body.append(dlg);
    dlg.showModal();
  }

  // ---- tree ----
  const buttons = new Map(); // path → its tree button
  const fileIcon = (name) => icon(/\.(png|jpe?g|gif|webp|avif)$/i.test(name) ? "image" : /\.(md|markdown|txt)$/i.test(name) ? "note" : "file");
  async function loadDir(dir, ul) {
    ul.replaceChildren(h("li", { class: "muted small fv-msg" }, T("読み込み中…")));
    let j;
    try {
      j = await dev(devId).get(`/hub/fs/list?session=${enc(sid)}&dir=${enc(dir)}`);
    } catch (e) {
      ul.replaceChildren(h("li", { class: "muted small fv-msg" }, fvError(e.status, e.message)));
      return;
    }
    const rows = (j.entries || []).map((e) => {
      const li = h("li");
      const b = h("button", { type: "button", class: "fv-row" + (e.denied ? " denied" : ""), title: e.denied ? T("開けません: ") + e.denied : e.path,
        "aria-disabled": e.denied ? "true" : null },
        e.dir ? icon("folder") : fileIcon(e.name), h("span", { class: "grow" }, e.name), e.dir || !e.size ? null : h("span", { class: "muted" }, fmtSize(e.size)));
      li.append(b);
      if (e.denied) return li;
      if (e.dir) {
        const sub = h("ul", { hidden: true });
        li.append(sub);
        b.addEventListener("click", () => {
          sub.hidden = !sub.hidden;
          b.classList.toggle("open", !sub.hidden);
          if (!sub.hidden && !sub.dataset.loaded) { sub.dataset.loaded = "1"; loadDir(e.path, sub); }
        });
      } else {
        buttons.set(e.path, b);
        b.classList.toggle("cur", e.path === cur);
        b.addEventListener("click", () => show(e.path));
      }
      return li;
    });
    if (j.more) rows.push(h("li", { class: "muted small fv-msg" }, T("多すぎるため一部だけ表示しています")));
    if (!rows.length) rows.push(h("li", { class: "muted small fv-msg" }, T("空のフォルダです")));
    ul.replaceChildren(...rows);
  }
  // Two lists take turns: the session's own files (what it wrote or
  // changed, newest first — what one usually looks for) and the folders,
  // from the working directory or from one a reply named.
  const ownUl = h("ul", { class: "fv-own" }), rootUl = h("ul");
  const ownBtn = h("button", { type: "button", class: "btn small", onclick: () => pickList("own") }, T("このセッションのファイル"));
  const dirsBtn = h("button", { type: "button", class: "btn small", onclick: () => pickList("dirs", "") }, T("フォルダ"));
  const dirHead = h("div", { class: "fv-dir muted small mono", hidden: true });
  treeEl.append(h("div", { class: "seg fv-lists", role: "group", "aria-label": T("一覧の切り替え") }, ownBtn, dirsBtn), dirHead, ownUl, rootUl);
  let list = "", rootDir = null, ownTick = 0;
  async function loadOwn() {
    if (!ownUl.children.length) ownUl.replaceChildren(h("li", { class: "muted small fv-msg" }, T("読み込み中…")));
    let j;
    try {
      j = await dev(devId).get(`/hub/fs/session?session=${enc(sid)}`);
    } catch (e) {
      if (closed || list !== "own") return;
      // An older collector has only the folders.
      if (e.status === 403 || e.status === 404) { ownBtn.hidden = true; pickList("dirs", ""); }
      else ownUl.replaceChildren(h("li", { class: "muted small fv-msg" }, fvError(e.status, e.message)));
      return;
    }
    const files = j.files || [];
    ownUl.replaceChildren(...files.map((f) => {
      const at = f.path.includes("/") ? f.path.slice(0, f.path.lastIndexOf("/")) : "";
      const b = h("button", { type: "button", class: "fv-row" + (f.path === cur ? " cur" : ""), title: f.path, onclick: () => show(f.path) },
        fileIcon(f.name), h("span", { class: "grow" }, f.name, at ? h("span", { class: "fv-at muted" }, at) : null),
        h("span", { class: "muted" }, new Date(f.mtime).toLocaleString([], { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" })));
      b.dataset.path = f.path;
      return h("li", {}, b);
    }));
    if (!files.length) ownUl.replaceChildren(h("li", { class: "muted small fv-msg" }, T("このセッションが作ったり変えたりしたファイルはまだありません")));
  }
  function pickList(which, dir) {
    list = which;
    ownUl.hidden = which !== "own";
    rootUl.hidden = which === "own";
    ownBtn.classList.toggle("on", which === "own");
    dirsBtn.classList.toggle("on", which !== "own");
    ownBtn.setAttribute("aria-pressed", String(which === "own"));
    dirsBtn.setAttribute("aria-pressed", String(which !== "own"));
    if (which === "own") { dirHead.hidden = true; loadOwn(); return; }
    if (rootDir !== dir) { rootDir = dir; buttons.clear(); loadDir(dir, rootUl); }
    dirHead.hidden = !dir;
    dirHead.textContent = dir;
  }
  // The lists and the file take the whole pane in turn: the ファイル
  // button (no path) shows the lists, picking a file swaps to it, the tree
  // button goes back (and, with a file open, forth again).
  function setTree(on) {
    if (!on && !cur) on = true; // nothing to show instead
    treeEl.hidden = !on;
    content.hidden = on;
    treeBtn.classList.toggle("on", on);
    treeBtn.title = treeBtn.ariaLabel = on && cur ? T("ファイルに戻る") : T("ファイルの一覧に戻る");
    if (on) {
      if (!list || list === "own") pickList("own");
      for (const b of ownUl.querySelectorAll(".fv-row")) b.classList.toggle("cur", b.dataset.path === cur);
      requestAnimationFrame(() => buttons.get(cur)?.scrollIntoView({ block: "nearest" }));
    }
  }
  function showDir(d) {
    pickList("dirs", d === "." ? "" : d);
    setTree(true);
  }
  if (dir) showDir(path);
  else if (!path) setTree(true); // else show() below takes the pane

  // ---- one file ----
  async function fetchFile(p, ims) {
    const r = await fetch(readURL(p), { credentials: "same-origin", headers: ims ? { "If-Modified-Since": ims } : {} });
    if (r.status === 401) { startLogin(); throw new Error(T("ログインが必要です")); }
    return r;
  }
  function render(p, r, text) {
    const name = p.split("/").pop();
    kind = r.headers.get("X-File-Kind") || "text";
    if (kind === "md") {
      const doc = h("article", { class: "doc" });
      doc.innerHTML = DOMPurify.sanitize(marked.parse(text, { gfm: true, breaks: false }));
      const dir = p.includes("/") ? p.slice(0, p.lastIndexOf("/")) : "";
      for (const a of doc.querySelectorAll("a[href]")) {
        const href = a.getAttribute("href");
        if (/^[a-z][a-z0-9+.-]*:/i.test(href) || href.startsWith("//")) { a.target = "_blank"; a.rel = "noopener noreferrer"; continue; }
        if (href.startsWith("#")) continue;
        let to = null;
        try { to = fvJoin(dir, decodeURIComponent(href.split("#")[0])); } catch {}
        if (to == null) continue;
        a.addEventListener("click", (e) => { e.preventDefault(); show(to); });
      }
      for (const img of doc.querySelectorAll("img[src]")) {
        const src = img.getAttribute("src");
        if (/^[a-z][a-z0-9+.-]*:/i.test(src) || src.startsWith("//")) continue;
        let to = null;
        try { to = fvJoin(dir, decodeURIComponent(src)); } catch {}
        if (to != null) img.src = readURL(to);
      }
      doc.querySelectorAll("h1, h2, h3, h4, h5, h6").forEach((el, i) => { el.id = "fv-h-" + i; });
      return doc;
    }
    if (kind === "html") return h("iframe", { class: "viewer-frame", sandbox: "allow-scripts allow-popups", srcdoc: text, title: name });
    if (kind === "image") return h("div", { class: "fv-img" }, h("img", { src: readURL(p) + "&t=" + enc(lastMod), alt: name }));
    if (kind === "binary") {
      return h("div", { class: "sent fv-card" }, h("a", { class: "sent-file", href: readURL(p, "&download=1"), download: name },
        icon("file"), h("span", { class: "grow" }, h("b", {}, name), h("span", { class: "muted small" }, T("この形式は表示できません。ダウンロードして開いてください"))), icon("download")));
    }
    const lines = text.split("\n");
    if (lines.length > 1 && lines[lines.length - 1] === "") lines.pop();
    return h("div", { class: "fv-code" },
      h("pre", { class: "fv-gutter", "aria-hidden": "true" }, lines.map((_, i) => i + 1).join("\n")),
      h("pre", { class: "fv-src" }, lines.join("\n")));
  }
  function doJump() {
    if (!jump) return;
    const { line: ln, heading: hd } = jump;
    jump = null;
    content.querySelector(".fv-hl")?.remove();
    content.querySelector(".fv-target")?.classList.remove("fv-target");
    if (ln && kind !== "md") {
      const code = content.querySelector(".fv-code");
      if (!code) return;
      const lh = parseFloat(getComputedStyle(code).lineHeight) || 20;
      const top = 12 + (ln - 1) * lh;
      code.append(h("div", { class: "fv-hl", style: `top:${top}px` }));
      content.scrollTop = Math.max(0, top - content.clientHeight / 3);
      return;
    }
    if (hd && kind === "md") {
      const want = hd.trim().toLowerCase();
      const hs = [...content.querySelectorAll(".doc h1, .doc h2, .doc h3, .doc h4, .doc h5, .doc h6")];
      const txt = (el) => el.textContent.trim().toLowerCase();
      const el = hs.find((x) => txt(x) === want) || hs.find((x) => txt(x).startsWith(want)) || hs.find((x) => txt(x).includes(want));
      if (el) { el.classList.add("fv-target"); content.scrollTop = Math.max(0, el.offsetTop - 16); }
    }
  }
  async function show(p, o = {}) {
    cur = p;
    setTree(false); // a file takes the pane from the tree
    lastMod = "";
    jump = (o.line || o.heading) ? { line: o.line || 0, heading: o.heading || "" } : null;
    nameEl.textContent = p.split("/").pop();
    pathEl.textContent = p;
    fromEl.textContent = o.from || "";
    fromEl.hidden = !o.from;
    for (const [k, b] of buttons) b.classList.toggle("cur", k === p);
    if (insertBtn) insertBtn.hidden = false;
    dlBtn.hidden = false;
    dlBtn.href = readURL(p, "&download=1");
    dlBtn.download = p.split("/").pop();
    content.replaceChildren(h("div", { class: "muted fv-msg" }, T("読み込み中…")));
    content.scrollTop = 0;
    try {
      const r = await fetchFile(p);
      if (cur !== p) return;
      if (!r.ok) throw Object.assign(new Error((await r.text()).trim() || r.statusText), { status: r.status });
      lastMod = r.headers.get("Last-Modified") || "";
      const k = r.headers.get("X-File-Kind");
      if (k === "md") await Promise.all([loadScript("vendor/marked@12.0.2/marked.min.js"), loadScript("vendor/dompurify@3.4.16/purify.min.js")]);
      const text = k === "image" || k === "binary" ? "" : await r.text();
      if (cur !== p) return;
      content.replaceChildren(render(p, r, text));
      requestAnimationFrame(doJump);
    } catch (e) {
      if (cur !== p) return;
      kind = "";
      content.replaceChildren(h("div", { class: "empty" }, fvError(e.status, e.message)));
    }
  }
  // Re-read the open file while the pane is visible: 304 when unchanged;
  // a change redraws it where the reader was.
  async function refresh() {
    if (!closed && !box.isConnected) { api.close(); return; } // another preview took #side
    // The session's own list follows its work too, at a slower pace.
    if (!closed && !document.hidden && !treeEl.hidden && list === "own" && ++ownTick % 4 === 0) loadOwn();
    if (closed || !cur || !lastMod || document.hidden || !kind) return;
    const p = cur;
    let r;
    try { r = await fetchFile(p, lastMod); } catch { return; }
    if (r.status !== 200 || cur !== p) return;
    lastMod = r.headers.get("Last-Modified") || lastMod;
    const k = r.headers.get("X-File-Kind");
    const text = k === "image" || k === "binary" ? "" : await r.text();
    if (cur !== p || closed) return;
    const top = content.scrollTop;
    content.replaceChildren(render(p, r, text));
    content.scrollTop = top;
    flashEl.textContent = T("更新されました");
    flashEl.hidden = false;
    clearTimeout(flashEl._t);
    flashEl._t = setTimeout(() => { flashEl.hidden = true; }, 2500);
  }
  timer = setInterval(refresh, me?.local ? 2000 : 3000);

  const api = {
    dev: devId, sid, owner,
    alive: () => !closed && box.isConnected,
    show,
    showDir,
    setTree,
    close() {
      if (closed) return;
      closed = true;
      clearInterval(timer);
      if (dlg) { if (dlg.open) dlg.close(); dlg.remove(); }
      else if (box.isConnected) { box.remove(); document.body.classList.remove("side-open"); }
      if (filePaneCur === api) filePaneCur = null;
    },
  };
  if (path && !dir) show(path, { line, heading, from });
  return api;
}

// fvError says why a file or folder can't be shown, from the device's answer.
function fvError(status, detail) {
  const why = status === 403 ? T("表示できません（作業ディレクトリの外か、秘密情報を含む可能性のあるファイルです。または、この端末の設定でファイル表示が OFF です）")
    : status === 404 ? T("見つかりません（消えたか、移動されました）")
    : status === 413 ? T("大きすぎて表示できません（テキストは 2 MB、画像は 10 MB まで）")
    : status === 502 || status === 503 ? T("端末に接続できません")
    : T("読み込めませんでした");
  return h("span", {}, why, detail && status !== 404 ? h("span", { class: "muted small fv-detail" }, detail) : null);
}

// ---- "! command" lines in Claude's replies ----

// bangCmd returns the command of a one-line "! command" (Claude Code's
// bash mode, the way Claude asks you to run something), or "". Prose
// (prose = true) needs the space after "!", so "!important" stays text.
function bangCmd(line, prose) {
  const m = String(line).trim().match(prose ? /^!\s+([^\s!=].*)$/ : /^!\s*([^\s!=].*)$/);
  return m && !m[1].includes("\n") ? m[1].trim() : "";
}

// bangLinks puts a "コマンドを実行する" button next to each "! command" in a
// rendered reply — a plain line, a list item, an inline `! cmd` or a line
// of a code block — and hands the command to run (which asks before
// sending anything). The command text itself stays plain text.
function bangLinks(el, run) {
  const btn = (cmd, label) => h("button", { class: "btn small bang-btn", type: "button", title: "! " + cmd,
    onclick: (e) => { e.preventDefault(); e.stopPropagation(); run(cmd); } }, icon("terminal"), label || T("コマンドを実行する"));
  const done = new Set();
  for (const c of el.querySelectorAll("code")) {
    if (c.closest("pre")) continue;
    const cmd = bangCmd(c.textContent);
    if (!cmd) continue;
    c.after(" ", btn(cmd));
    let top = c; // the line it sits in: its list item, or the bubble's child
    while (top.parentElement && top.parentElement !== el && top.tagName !== "LI") top = top.parentElement;
    done.add(top);
  }
  for (const n of el.querySelectorAll(":scope > div, li")) {
    if (done.has(n)) continue;
    const cmd = bangCmd(n.textContent, true);
    if (cmd) n.append(" ", btn(cmd));
  }
  for (const pre of el.querySelectorAll("pre.code")) {
    const cmds = pre.textContent.split("\n").map((l) => bangCmd(l)).filter(Boolean);
    if (!cmds.length) continue;
    pre.after(h("div", { class: "bang-row" }, ...cmds.map((cmd) =>
      btn(cmd, cmds.length > 1 ? T("実行: ") + (cmd.length > 40 ? cmd.slice(0, 40) + "…" : cmd) : ""))));
  }
}

// confirmBang shows the command and sends it only on an explicit yes.
function confirmBang(cmd, send) {
  dialog((body, close) => {
    const yes = h("button", { class: "btn primary", type: "button" }, T("はい（実行する）"));
    yes.addEventListener("click", async () => {
      yes.disabled = true;
      try { await send(cmd); close(); toast(T("コマンドを送りました")); }
      catch (e) { toast(e.message); yes.disabled = false; }
    });
    body.append(h("h1", {}, T("このコマンドを実行しますか？")),
      h("div", { class: "muted small" }, T("このセッションの claude にシェルコマンド（! モード）として送ります。端末上でそのまま実行されます。")),
      h("pre", { class: "mono bang-cmd" }, "! " + cmd),
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel", formnovalidate: true }, T("いいえ")),
        yes));
  });
}

function renderItem(it, ctx) {
  const el = renderItemRaw(it, ctx);
  if (!el) return el;
  linkify(el);
  // File paths in a reply open the file pane (not in a grid tile).
  if (it.kind === "assistant" && ctx?.openFile && ctx.askRefs) fileLinks(el, ctx.askRefs, ctx.openFile);
  return el;
}

function renderItemRaw(it, ctx) {
  if (it.kind === "tool" && it.name === "AskUserQuestion" && ctx) return askCard(it, ctx);
  switch (it.kind) {
    case "user":
      if (it.src) return senderBubble(it);
      return h("div", { class: "bubble user" + (it.queued ? " queued" : ""), title: it.queued ? T("作業中に送信") : null }, ...userText(it.text));
    case "image":
      return h("a", { class: "chat-img " + it.role, href: it.src, target: "_blank", rel: "noopener" }, h("img", { src: it.src, alt: T("画像"), loading: "lazy" }));
    case "assistant": {
      const el = h("div", { class: "bubble assistant" });
      el.innerHTML = md(it.text);
      if (ctx?.runBang) bangLinks(el, ctx.runBang);
      return el;
    }
    case "files": {
      const url = ctx?.fileURL;
      const kids = it.files.map((f) => {
        const name = f.path.split("/").pop();
        const src = url ? url(f.path) : null;
        if (f.isImage && src) return h("a", { class: "sent-img", href: src, target: "_blank", rel: "noopener" }, h("img", { src, alt: name, loading: "lazy" }));
        if (src && previewKind(f.path)) return h("button", { type: "button", class: "sent-file", onclick: () => previewFile(src, f.path) },
          icon("file"), h("span", { class: "grow" }, h("b", {}, name), h("span", { class: "muted small" }, fmtSize(f.size))), icon("eye"));
        return h(src ? "a" : "div", { class: "sent-file", href: src, download: src ? name : null },
          icon("file"), h("span", { class: "grow" }, h("b", {}, name), h("span", { class: "muted small" }, fmtSize(f.size))),
          src ? icon("download") : null);
      });
      return h("div", { class: "sent" }, it.caption ? h("div", { class: "muted small" }, it.caption) : null, ...kids);
    }
    case "bashout": {
      const out = [it.stdout, it.stderr].filter(Boolean).join("\n");
      const lines = out ? out.split("\n").length : 0;
      return h("details", { class: "tool bashout", open: lines > 0 && lines <= 12 },
        h("summary", {}, it.stderr && !it.stdout ? "✗ " : "$ ", T("シェルの出力"), lines ? T("（{0} 行）", lines) : T("（出力なし）")),
        out ? h("pre", { class: it.stderr && !it.stdout ? "err" : "" }, out.length > 6000 ? out.slice(0, 6000) + "\n…" : out) : null);
    }
    case "thinking":
      return h("details", { class: "thinking" }, h("summary", {}, T("思考")), h("div", {}, it.text));
    case "note":
      return h("div", { class: "note" }, it.text);
    case "tool": {
      const state = it.result == null ? "…" : it.error ? "✗" : "✓";
      const head = toolHead(it.name, it.input);
      const body = [];
      if (it.name === "Edit" && it.input.old_string != null) {
        body.push(h("pre", { class: "diff" }, ...String(it.input.old_string).split("\n").map((l) => h("div", { class: "del" }, "- " + l)),
          ...String(it.input.new_string ?? "").split("\n").map((l) => h("div", { class: "add" }, "+ " + l))));
      } else if (it.name === "TodoWrite" && Array.isArray(it.input.todos)) {
        body.push(h("div", {}, it.input.todos.map((t) => h("div", {}, (t.status === "completed" ? "☑ " : t.status === "in_progress" ? "▶ " : "☐ ") + (t.content || "")))));
      } else {
        body.push(...toolInputNodes(it.input));
      }
      if (it.result != null) body.push(h("pre", { class: it.error ? "err" : "" }, it.result.length > 6000 ? it.result.slice(0, 6000) + "\n…" : it.result));
      const agent = (it.name === "Agent" || it.name === "Task") && ctx?.agentFor?.(it.id);
      if (agent) body.unshift(h("button", { type: "button", class: "btn small", onclick: (e) => { e.preventDefault(); ctx.openAgent(agent); } }, T("サブエージェントの記録を見る")));
      // A document Claude wrote (Markdown / HTML report): preview it.
      const fp = it.input?.file_path;
      const doc = /^(Write|Edit|MultiEdit)$/.test(it.name) && fp && previewKind(fp) && ctx?.fileURL?.(fp);
      // open_file (ccdash mcp): open that file in the file pane again.
      const shown = /^mcp__ccdash__open_file$/.test(it.name) && it.input?.path && !it.error && ctx?.openFile;
      return h("details", { class: "tool" + (it.error ? " error" : "") },
        h("summary", { title: it.name }, h("span", { class: "tstate" }, state), h("b", {}, toolName(it.name)), " ", h("span", { class: "targ" + (head.said ? " said" : "") }, head.text),
          doc ? h("button", { type: "button", class: "btn small preview-btn", onclick: (e) => { e.preventDefault(); e.stopPropagation(); previewFile(doc, fp); } }, icon("eye"), T("プレビュー")) : null,
          shown ? h("button", { type: "button", class: "btn small preview-btn", onclick: (e) => { e.preventDefault(); e.stopPropagation(); ctx.openFile(it.input.path, { line: it.input.line, heading: it.input.heading }); } }, icon("folder"), T("開く")) : null),
        ...body);
    }
  }
  return null;
}

// ---- TUI prompt detection (menus / permission dialogs on the screen) ----

// screenAsk parses Claude Code's AskUserQuestion dialog off the screen.
// The question isn't in the transcript until it's answered, so the screen
// is the only source while it's pending. Layout (one question at a time):
//   ←  ☐ 果物  ☐ 色  ✔ Submit  →      (tab bar; a lone "☐ 季節" for one question)
//   好きな果物はどれですか？
//   ❯ 1. りんご                       (multi-select: "1. [✔] 赤")
//        description
//     4. Type something.
//   ─────
//     5. Chat about this
//   Enter to select · …
function screenAsk(rows) {
  const footer = rows.findIndex((r) => /Enter to select/.test(r));
  if (footer < 0 || !rows.some((r) => /Chat about this/.test(r))) return null;
  let tabRow = -1;
  for (let i = footer; i >= 0; i--) if (/[☐☒]\s*\S/.test(rows[i])) { tabRow = i; break; }
  if (tabRow < 0) return null;
  const tabs = [...rows[tabRow].matchAll(/([☐☒])\s+([^☐☒✔→←]+?)(?=\s{2,}|\s*[☐☒✔→]|$)/g)].map((m) => ({ done: m[1] === "☒", name: m[2].trim() }));
  const opt = /^\s*(❯)?\s*(\d{1,2})\.\s+(?:\[([ ✔✓x])\]\s+)?(.*?)\s*$/;
  const options = [];
  const question = [];
  let multi = false;
  for (let i = tabRow + 1; i < footer; i++) {
    const r = rows[i];
    if (/[─━]{3}/.test(r)) continue;
    const m = r.match(opt);
    if (m) {
      if (/^Chat about this/.test(m[4])) continue;
      if (m[3] !== undefined) multi = true;
      options.push({ n: m[2], label: m[4], checked: m[3] !== undefined && m[3] !== " ", cursor: !!m[1], desc: [] });
    } else if (options.length) {
      const t = r.trim();
      if (t && t !== "Submit") options[options.length - 1].desc.push(t);
    } else if (r.trim()) {
      question.push(r.trim());
    }
  }
  if (!options.length) return null;
  const last = options[options.length - 1];
  const other = /^Type something/.test(last.label) || (last.cursor && !last.desc.length) ? last : null;
  return { kind: "ask", tabs, question: question.join(" "), options, multi, other, key: rows.slice(tabRow, footer).join("\n") };
}

// >>> codexprompt
// codexPrompt reads a Codex dialog (an approval Codex shows itself, a
// question, the folder / hooks trust) off the screen: the bottom-most "›" on
// a numbered option. Codex's digits don't all confirm, so an option is
// answered the way a person does it everywhere: arrows to it, then Enter.
// Null while its prompt box is up — the "›" is then the box, or past prompts.
// The Android app's codexPrompt (logic/CodexPrompt.kt) is the twin; both run
// testdata/codexprompt.json.
function codexPrompt(rows) {
  const opt = /^\s*(›\s+)?(\d{1,2})\.\s+(\S.*?)\s*$/;
  if (rows.some((r) => /\? for shortcuts/.test(r))) return null;
  let sel = -1;
  for (let i = rows.length - 1; i >= 0; i--) if (/^\s*›/.test(rows[i])) { sel = i; break; }
  if (sel < 0 || !opt.test(rows[sel])) return null;
  const numCol = rows[sel].search(/\d/);
  const more = (l) => !opt.test(l) && l.trim() !== "" && l.search(/\S/) > numCol;
  let start = sel, end = sel;
  for (let i = sel - 1; i >= 0 && (opt.test(rows[i]) || more(rows[i])); i--) if (opt.test(rows[i])) start = i;
  for (let i = sel + 1; i < rows.length && (opt.test(rows[i]) || more(rows[i])); i++) if (opt.test(rows[i])) end = i;
  const found = [];
  let cur = 0;
  for (let i = start; i <= end; i++) {
    const m = rows[i].match(opt);
    if (!m) continue;
    if (i === sel) cur = found.length;
    found.push(`${m[2]}. ${m[3].replace(/\s{2,}/g, " — ")}`);
  }
  const options = found.map((label, i) => ({ label, keys: (i < cur ? "\x1b[A" : "\x1b[B").repeat(Math.abs(i - cur)) + "\r" }));
  let top = start;
  while (top > 0 && start - top < 14 && !/^\s*[›•]/.test(rows[top - 1])) top--;
  let bottom = Math.min(rows.length - 1, end + 3);
  const context = rows.slice(top, bottom + 1).join("\n").replace(/^\s*\n/, "").replace(/\s+$/, "");
  const kind = /Would you like to/.test(context) ? "approve" : /^\s*Question \d+\/\d+/m.test(context) ? "question" : "other";
  return { options, context, kind, key: context };
}
// <<< codexprompt

function screenPrompt(rows, codex = false) {
  if (codex) {
    const pr = codexPrompt(rows);
    return pr && { ...pr, title: pr.kind === "approve" ? T("許可の確認") : pr.kind === "question" ? T("質問") : T("ターミナルで選択が必要です") };
  }
  const ask = screenAsk(rows);
  if (ask) return ask;
  const clean = (r) => r.replace(/^\s*[│|]/, " ").replace(/[│|]\s*$/, "");
  const lines = rows.map(clean);
  const opt = /^\s*(?:❯\s*)?(\d{1,2})[.)]\s+(.+?)\s*$/;
  // Only the bottom-most "❯" row counts: higher ones are past prompts in
  // the scrollback, and an empty one is claude's input box (no dialog).
  let sel = -1;
  for (let i = lines.length - 1; i >= 0; i--) if (/^\s*❯/.test(lines[i])) { sel = i; break; }
  if (sel < 0 || !/^\s*❯\s*\S/.test(lines[sel])) return null;
  let start = sel, end = sel, options = [];
  if (opt.test(lines[sel])) {
    // Numbered menu (permission dialogs, plan approval, AskUserQuestion…):
    // a digit selects and confirms.
    // Options may carry indented description lines (AskUserQuestion);
    // skip those, stop at anything else (a rule, the footer hint…).
    const numCol = lines[sel].search(/\d/);
    const desc = (l) => !opt.test(l) && l.trim() !== "" && l.search(/\S/) > numCol && !/[─━]{3}/.test(l);
    for (let i = sel - 1; i >= 0 && (opt.test(lines[i]) || desc(lines[i])); i--) if (opt.test(lines[i])) start = i;
    for (let i = sel + 1; i < lines.length && (opt.test(lines[i]) || desc(lines[i])); i++) if (opt.test(lines[i])) end = i;
    for (let i = start; i <= end; i++) {
      const m = lines[i].match(opt);
      if (m) options.push({ label: `${m[1]}. ${m[2]}`, keys: m[1] });
    }
  } else {
    // Unnumbered list (e.g. the theme picker): siblings sit in the column
    // after the cursor glyph. A lone "❯" line is the input prompt, not a menu.
    const col = lines[sel].indexOf("❯");
    const sib = (l) => l.length > col + 2 && l.slice(0, col + 1).trim() === "" && l.slice(col + 1).trim() !== "";
    while (start > 0 && sib(lines[start - 1])) start--;
    while (end + 1 < lines.length && sib(lines[end + 1])) end++;
    if (end - start < 1) return null;
    options = [{ label: "↑", keys: "\x1b[A" }, { label: "↓", keys: "\x1b[B" }, { label: T("決定 (Enter)"), keys: "\r" }];
  }
  let top = Math.max(0, start - 12);
  for (let i = start - 1; i >= top; i--) if (/^\s*[╭┌]/.test(rows[i])) { top = i; break; }
  const bottom = Math.min(rows.length - 1, end + 3);
  const context = rows.slice(top, bottom + 1).join("\n").replace(/\s+$/, "");
  const title = /Ready to submit your answers|Review your answers/.test(context) ? T("回答の確認")
    : /Do you want to (proceed|make this edit|create|allow)|Allow .* to/i.test(context) ? T("許可の確認")
    : /Would you like to proceed/i.test(context) ? T("プランの確認")
    : T("ターミナルで選択が必要です");
  return { options, context, title, key: context };
}

// prepareImage keeps small PNG/JPEG/GIF/WebP as-is and re-encodes
// anything big or exotic (HEIC from a phone camera, 12 MP photos) to a
// JPEG no larger than 2048 px — plenty for Claude, cheap over the tunnel.
async function prepareImage(file) {
  const ok = ["image/png", "image/jpeg", "image/gif", "image/webp"].includes(file.type);
  if (ok && file.size <= 3 * 1024 * 1024) return file;
  const bmp = await createImageBitmap(file);
  const scale = Math.min(1, 2048 / Math.max(bmp.width, bmp.height));
  const c = document.createElement("canvas");
  c.width = Math.round(bmp.width * scale);
  c.height = Math.round(bmp.height * scale);
  c.getContext("2d").drawImage(bmp, 0, 0, c.width, c.height);
  bmp.close?.();
  return await new Promise((res, rej) => c.toBlob((b) => (b ? res(b) : rej(new Error("encode failed"))), "image/jpeg", 0.85));
}

// askScreenCard renders the on-screen AskUserQuestion as a form. Every
// click sends the key a person would press, and the card re-renders from
// the next screen read (a single-select pick advances to the next question
// by itself; multi-select toggles, then "次へ" moves on).
function askScreenCard(a, keys, d, ptyKey) {
  const otherInput = h("input", { placeholder: T("その他（自由入力）"), class: "ask-other grow" });
  const sendOther = async () => {
    const t = otherInput.value.trim();
    if (!t) return;
    await keys(a.other.n);
    await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { text: t, paste: true });
    await new Promise((r) => setTimeout(r, 300));
    await keys("\r");
  };
  otherInput.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.isComposing && e.keyCode !== 229) { e.preventDefault(); sendOther(); } });
  const choices = a.options.filter((o) => o !== a.other);
  return h("div", { class: "ask" },
    h("div", { class: "row" },
      h("span", { class: "ask-head grow" }, T("Claude からの質問")),
      h("button", { class: "btn small", title: T("質問をキャンセル (Esc)"), onclick: () => keys("\x1b") }, T("キャンセル"))),
    a.tabs.length > 1 ? h("div", { class: "ask-tabs" }, a.tabs.map((t) => h("span", { class: "chip" + (t.done ? " idle" : "") }, (t.done ? "✓ " : "") + t.name))) : null,
    h("div", { class: "ask-text" }, a.question, a.multi && !/複数/.test(a.question) ? h("span", { class: "muted small" }, T("（複数選択可）")) : null),
    h("div", { class: "ask-opts" }, choices.map((o) => h("button", {
      type: "button", class: "ask-opt" + (o.checked ? " on" : ""), onclick: () => keys(o.n),
    }, h("span", { class: "ask-mark" }, a.multi ? (o.checked ? "☑" : "☐") : o.n + "."),
      h("span", {}, h("b", {}, o.label), o.desc.length && o.desc.join(" ") !== o.label ? h("div", { class: "muted small" }, o.desc.join(" ")) : null)))),
    a.other && !a.multi ? h("div", { class: "row" }, otherInput, h("button", { type: "button", class: "btn", onclick: sendOther }, T("送信"))) : null,
    a.multi ? h("div", { class: "row" }, h("button", { type: "button", class: "btn primary", onclick: () => keys("\x1b[C") }, T("次へ →"))) : null);
}

// sessionMenu: the TUI's per-session keys (t rename, T group, p project,
// P project color, f pin, x archive, ctrl+t title) as one dialog.
function sessionMenu(id, s, groups, refresh, actions = null) {
  const sid = s.session_id;
  const d = dev(id);
  const post = async (path, json, done) => {
    try { await d.post(`/api/sessions/${encodeURIComponent(sid)}${path}`, json); toast(done); refresh(); }
    catch (e) { toast(e.message); }
  };
  dialog((body, close) => {
    const title = h("input", { class: "grow", value: s.custom_title || "", placeholder: s.gen_title || s.title || T("タイトル") });
    const group = h("input", { class: "grow", value: s.user_group || "", placeholder: s.repo || base(s.cwd) || T("グループ"), list: "group-names" });
    const projColor = projectColorOf(s.project, s.project_color);
    // 依頼: shown once the host says it kept a brief or a message for this
    // session (an older collector has neither).
    const briefBtn = h("button", { type: "button", class: "btn", hidden: true }, icon("note"), T("依頼"));
    loadBrief(id, sid).then((data) => {
      if (!data) return;
      briefBtn.hidden = false;
      briefBtn.onclick = () => { close(); briefDialog(s, id, data); };
    });
    // 子セッションだけ表示: for an orchestrator, or once a child is found.
    const kidsBtn = h("button", { type: "button", class: "btn", hidden: !ROLE_LABEL[s.role], onclick: () => { close(); showSubtree(s, id); } }, icon("tree"), T("子セッションだけ表示"));
    if (kidsBtn.hidden) allSessions().then(({ sessions }) => { kidsBtn.hidden = !sessions.some((x) => x.parent === sid); }).catch(() => {});
    const postProjectColor = async (color, done) => {
      close();
      try {
        await d.post("/api/projects/color", { project: s.project, color });
        await shareProjectColor(id, s.project, color === "random" ? "" : color);
        toast(done); refresh();
      } catch (e) { toast(e.message); }
    };
    // From a chat's bar: what its bar hides when narrow (ファイル, 差分, …).
    const acts = actions ? actions(close) : [];
    body.append(
      h("h1", {}, (s.num ? sref(s, id) + " " : "") + sessionTitle(s)),
      acts.length ? h("div", { class: "menu-grid menu-acts" }, acts) : null,
      h("datalist", { id: "group-names" }, groups.map((g) => h("option", { value: g }))),
      h("label", {}, T("タイトル（空にすると自動のものに戻す）")),
      h("div", { class: "row" }, title, h("button", { type: "button", class: "btn", onclick: () => { close(); post("/title", { title: title.value.trim() }, T("タイトルを保存しました")); } }, T("保存"))),
      h("label", {}, T("色（一覧・グリッドの縦線。TUI の c / C と共通）")),
      h("div", { class: "swatches" },
        SESSION_PALETTE.map((c) => h("button", {
          type: "button", class: "swatch" + (sessionColorOf(s) === c ? " on" : ""), style: `--c:${c}`, title: c,
          onclick: () => { close(); post("/color", { color: c }, T("色を変更しました")); },
        })),
        h("button", { type: "button", class: "btn small", title: T("いま動いているセッションの色と被らない（似ていない）色を引き直す"), onclick: () => {
          close();
          post("/color", { color: "random" }, T("色を引き直しました"));
        } }, icon("shuffle"), T("引き直す")),
        h("button", { type: "button", class: "btn small", disabled: !s.color, onclick: () => { close(); post("/color", { color: "" }, T("色を自動に戻しました")); } }, T("自動に戻す"))),
      h("label", {}, T("プロジェクト（複数のセッションをまとめて一覧の上に表示）")),
      h("div", { class: "row" },
        s.project ? h("span", { class: "proj-chip static", style: `--proj:${projColor};--ink:${inkOn(projColor)}` }, s.project) : h("span", { class: "muted small grow" }, T("なし")),
        h("span", { class: "grow" }),
        h("button", { type: "button", class: "btn", onclick: () => {
          close();
          projectPicker(id, { current: s.project || "" }, async (v, color) => {
            await post("/project", { project: v }, v ? T("プロジェクト「{0}」に入れました", v) : T("プロジェクトから外しました"));
            // Joining another host's project: take its color here too.
            if (v && color) d.post("/api/projects/color", { project: v, color }).then(refresh).catch(() => {});
          });
        } }, s.project ? T("変更…") : T("プロジェクトに入れる…"))),
      s.project ? h("label", {}, T("プロジェクト「{0}」の色（TUI の P と共通）", s.project)) : null,
      s.project ? h("div", { class: "swatches" },
        SESSION_PALETTE.map((c) => h("button", {
          type: "button", class: "swatch" + (projColor === c ? " on" : ""), style: `--c:${c}`, title: c,
          onclick: () => postProjectColor(c, T("プロジェクトの色を変更しました")),
        })),
        h("button", { type: "button", class: "btn small", title: T("ほかのプロジェクトと被らない色を引き直す"), onclick: () => postProjectColor("random", T("プロジェクトの色を引き直しました")) }, icon("shuffle"), T("引き直す"))) : null,
      h("label", {}, T("役割（統括）")),
      s.role ? h("div", { class: "row" }, roleChip(s), h("span", { class: "muted small grow" }, roleTitle(s))) : null,
      roleSection(id, s, close, refresh),
      h("label", {}, T("グループ（空にすると repo 名に戻す）")),
      h("div", { class: "row" }, group, h("button", { type: "button", class: "btn", onclick: () => { close(); post("/group", { group: group.value.trim() }, T("グループを保存しました")); } }, T("保存"))),
      h("div", { class: "menu-grid" },
        h("button", { type: "button", class: "btn", onclick: () => { close(); post("/favorite", { favorite: !s.favorite }, s.favorite ? T("ピン留めを外しました") : T("ピン留めしました")); } }, icon("pin"), s.favorite ? T("ピン留めを外す") : T("ピン留め")),
        h("button", { type: "button", class: "btn", onclick: () => { close(); post("/later", { later: !s.later }, s.later ? T("「あとで見る」から外しました") : T("「あとで見る」に入れました")); } }, icon("clock"), s.later ? T("あとで見るを外す") : T("あとで見る")),
        h("button", { type: "button", class: "btn", onclick: () => { close(); post("/archive", { archived: !s.archived }, s.archived ? T("アーカイブを解除しました") : T("アーカイブしました")); } }, s.archived ? T("アーカイブを解除") : T("アーカイブ")),
        h("button", { type: "button", class: "btn", onclick: async () => {
          close();
          try { await d.post("/api/titles", { sessionIds: [sid] }); toast(T("タイトルを生成しています（claude -p）")); refresh(); } catch (e) { toast(e.message); }
        } }, T("タイトルを自動生成")),
        briefBtn, kidsBtn),
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

// ---- grid view ----

// The grid shows an operator-chosen list of "device:session" keys, kept
// per browser. null = never chosen: the grid seeds it with what's running.
// Session lists mark entries onto it directly.
// The grid's sessions are the devices' session rows (grid / grid_at): one
// list shared by every browser and the TUI's grid (V). A change shows at
// once through a local overlay until the next poll reports it.
const gridList = {
  overlay: new Map(), // "device:session" → { on, at }
  is(key, s) { const o = this.overlay.get(key); return o ? o.on : !!s?.grid; },
  at(key, s) { const o = this.overlay.get(key); return o?.on ? o.at : (s?.grid_at ? Date.parse(s.grid_at) : 0); },
  put(key, on) {
    const i = key.indexOf(":"), d = key.slice(0, i), sid = key.slice(i + 1);
    this.overlay.set(key, { on, at: Date.now() });
    return dev(d).post(`/api/sessions/${encodeURIComponent(sid)}/grid`, { grid: on })
      .catch((e) => { this.overlay.delete(key); toast(T("グリッドを更新できませんでした: ") + e.message, 4000); });
  },
  // settle drops overlay entries the devices now report.
  settle(all) {
    for (const c of all) {
      const k = c.device_id + ":" + c.session.session_id, o = this.overlay.get(k);
      if (o && o.on === !!c.session.grid) this.overlay.delete(k);
    }
  },
  // takeLegacy hands over (once) the per-browser list kept before the grid
  // moved onto the devices.
  takeLegacy() {
    try {
      const v = JSON.parse(localStorage.getItem("ccdash.gridItems"));
      localStorage.removeItem("ccdash.gridItems");
      return Array.isArray(v) ? v : [];
    } catch { return []; }
  },
};
//
// Every running session across devices on one screen: a tile each with its
// state, why it wants you, the latest exchange (live), and a one-line reply.

// gridTile is a chatView in compact mode (see chatView): the tile and the
// chat page are one implementation.
function gridTile(c) {
  const v = chatView(c.device_id, { sid: c.session.session_id, compact: true, deviceName: c.device_name });
  return { el: v.el, update() {}, refresh: async () => {}, scrollLog: v.scrollBottom, destroy: v.destroy };
}

// toolLabel: "Bash テストを流す" — a tool call in one short line (its headline).
function toolLabel(it) {
  return (toolName(it.name) + " " + toolHead(it.name, it.input || {}).text).trim().slice(0, 80);
}

function gridState(s) {
  if (waitDeclared(s) && (s.attention === "needs_you" || !WAIT_LABEL_NEEDS[s.wait])) return WAIT_LABEL[s.wait];
  return s.attention === "needs_you" ? T("要対応") : s.status === "active" ? T("作業中") : s.attention === "done" ? T("未確認")
    : s.status === "idle" ? T("待機中") : T("停止");
}

// layoutGrid picks the column count that makes tiles largest for this many
// tiles in this much space, then stretches them to fill it. Tiles shrink as
// the count grows; below the minimum size the grid scrolls instead.
function layoutGrid(grid, n) {
  if (!n) return;
  for (const t of grid.children) t.style.gridColumn = "";
  if (grid.classList.contains("has-max")) {
    grid.style.gridTemplateColumns = "minmax(0, 1fr)";
    grid.style.gridAutoRows = `${Math.max(200, grid.clientHeight)}px`;
    return;
  }
  const gap = 10, minW = 300, minH = 200;
  const W = grid.clientWidth, H = grid.clientHeight;
  if (W < 700) { // phone: one column of comfortable tiles
    grid.style.gridTemplateColumns = "1fr";
    grid.style.gridAutoRows = "320px";
    return;
  }
  let best = { cols: 1, area: -1, h: minH };
  for (let cols = 1; cols <= n; cols++) {
    const rows = Math.ceil(n / cols);
    const w = (W - gap * (cols - 1)) / cols;
    if (w < minW && cols > 1) break;
    const h = Math.max(minH, (H - gap * (rows - 1)) / rows);
    // Usable area of one tile (a sliver narrower than 0.6:1 or wider than
    // 2.5:1 doesn't count beyond that shape), discounted for empty cells.
    // A layout that has to scroll only gets credit for what's on screen.
    const visible = Math.min(1, H / (rows * h + gap * (rows - 1)));
    const area = Math.min(w, h * 2.5) * Math.min(h, w / 0.6) * Math.sqrt(n / (cols * rows)) * visible;
    if (area > best.area) best = { cols, area, h };
  }
  // A part-filled last row stretches across: with C columns and r tiles
  // left over, the grid has C·r tracks — full rows' tiles span r, the last
  // row's span C — so 5 tiles in 3 columns end with two halves, not a gap.
  const C = best.cols, rem = n % C;
  if (rem && n > C) {
    grid.style.gridTemplateColumns = `repeat(${C * rem}, minmax(0, 1fr))`;
    [...grid.children].forEach((t, i) => { t.style.gridColumn = `span ${i >= n - rem ? C : rem}`; });
  } else {
    grid.style.gridTemplateColumns = `repeat(${C}, minmax(0, 1fr))`;
  }
  grid.style.gridAutoRows = `${Math.floor(best.h)}px`;
}

// ---- grid: マス目 (snap) layout helpers ----
const SNAP_GAP = 12, SNAP_MIN_CELL = 300;
// Per browser: the group order and, per column count, each tile's cells.
const gridSnapStore = {
  get() {
    try {
      const v = JSON.parse(localStorage.getItem("ccdash.gridSnap") || "null");
      if (v && Array.isArray(v.order) && v.layouts && typeof v.layouts === "object") return v;
    } catch {}
    return { order: [], layouts: {} };
  },
  set(v) { try { localStorage.setItem("ccdash.gridSnap", JSON.stringify(v)); } catch {} },
};
// groupKeyOf: the group a grid tile belongs to — its project, else the
// session list's group (repo / directory). A project name means one group
// whichever hosts its sessions run on, like the session list's bands.
function groupKeyOf(c) {
  const s = c.session;
  return s.project ? `p\t${s.project}` : `g\t${groupOf(s)}`;
}
function groupLabelOf(c) {
  const s = c.session;
  return s.project || groupOf(s) || T("その他");
}
const cellsOverlap = (a, b) => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
// firstFree: the first 1×1 cell no rect covers — row by row within the
// rects' current width and height, else in the columns right of them, else
// at the start of a new row.
function firstFree(rects, cols) {
  const width = Math.min(cols, Math.max(1, ...rects.map((r) => r.x + r.w)));
  const height = Math.max(0, ...rects.map((r) => r.y + r.h));
  const free = (x, y) => !rects.some((r) => cellsOverlap(r, { x, y, w: 1, h: 1 }));
  for (let y = 0; y < height; y++) for (let x = 0; x < width; x++) if (free(x, y)) return { x, y, w: 1, h: 1 };
  for (let x = width; x < cols; x++) for (let y = 0; y < Math.max(1, height); y++) if (free(x, y)) return { x, y, w: 1, h: 1 };
  return { x: 0, y: height, w: 1, h: 1 };
}
// unoverlap returns the rects that must move down so that none overlap,
// keeping the upper-left ones (and first, if given) where they are.
function unoverlap(rects, first = null) {
  const out = {}, placed = [];
  const order = Object.entries(rects).sort((a, b) => (b[0] === first) - (a[0] === first) || a[1].y - b[1].y || a[1].x - b[1].x);
  for (const [k, r0] of order) {
    const r = { ...r0 };
    while (placed.some((p) => cellsOverlap(p, r))) r.y++;
    placed.push(r);
    if (r.y !== r0.y) out[k] = r;
  }
  return out;
}
// scaleCells fits rects laid out in a w0×h0 box into a w×h one, scaling
// each edge and snapping it to cells (at least 1×1, inside the width), then
// pushing down whatever would overlap.
function scaleCells(rects, w0, h0, w, h) {
  const sc = (v, a, b) => Math.round((v * b) / Math.max(1, a));
  const out = {};
  for (const [k, r] of Object.entries(rects)) {
    const x = Math.min(w - 1, sc(r.x, w0, w)), y = sc(r.y, h0, h);
    const x2 = Math.min(w, Math.max(x + 1, sc(r.x + r.w, w0, w))), y2 = Math.max(y + 1, sc(r.y + r.h, h0, h));
    out[k] = { x, y, w: x2 - x, h: y2 - y };
  }
  return Object.assign(out, unoverlap(out));
}
// settleCells puts tile k at target (it was at from) among its peers and
// returns every rect that changed: one peer of the same size under it swaps
// into k's old place; otherwise peers in the way are pushed down, top to
// bottom, until nothing overlaps.
function settleCells(peers, k, from, target) {
  const out = { [k]: target };
  const hit = Object.entries(peers).filter(([, r]) => cellsOverlap(r, target));
  if (hit.length === 1 && hit[0][1].w === target.w && hit[0][1].h === target.h && (from.w === target.w && from.h === target.h)) {
    const swapped = { ...hit[0][1], x: from.x, y: from.y };
    if (!Object.entries(peers).some(([pk, r]) => pk !== hit[0][0] && cellsOverlap(r, swapped))) { out[hit[0][0]] = swapped; return out; }
  }
  // The moved tile goes first so it keeps its place; the rest yield.
  return Object.assign(out, unoverlap({ ...peers, [k]: target }, k));
}

function gridPage() {
  const mount = mainMount;
  const tiles = new Map();
  crumbs({ text: T("グリッド") });
  // Which sessions are on the grid is the operator's choice: × takes a tile
  // off, ＋ places any session that isn't on it yet. Kept per browser as
  // "device:session" keys in grid_at order, kept on the devices' session
  // rows (gridList) so the TUI's grid shows the same. With none chosen the
  // grid is automatic: whatever wants you or is working (same rule as the
  // TUI's).
  let items = [], auto = false, legacyDone = false;
  let all = []; // every session the hub knows, from the last poll
  const keyOf = (c) => c.device_id + ":" + c.session.session_id;
  const busy = (s) => !!s.attention || s.status === "active" || s.unseen || s.pending_count > 0;
  const computeItems = () => {
    const shown = all.filter(cardInView);
    const marked = shown.filter((c) => gridList.is(keyOf(c), c.session))
      .sort((a, b) => gridList.at(keyOf(a), a.session) - gridList.at(keyOf(b), b.session) || (a.session.num || 0) - (b.session.num || 0));
    auto = !marked.length;
    items = (auto ? shown.filter((c) => busy(c.session)) : marked).map(keyOf);
  };
  // pinAuto turns the automatic set into chosen tiles (minus except) — what
  // closing or adding a tile means while the grid is automatic.
  const pinAuto = (except) => { if (auto) items.filter((k) => k !== except).forEach((k) => gridList.put(k, true)); };
  const grid = h("div", { class: "grid" });
  const relayout = () => placeTiles();
  // Two layouts. 整列: the tiles fill the screen (layoutGrid). マス目: a grid
  // of cells the tiles snap into — 1×1 at least, any w×h — dragged by the
  // header and resized from the corner. Either way the tiles stay with their
  // group (groupKeyOf: project, else the list's group). In マス目 a group of
  // two or more is a framed box of cells its tiles can't leave: the box
  // resizes from its own corner (its tiles scale with it), and boxes and
  // lone tiles are dragged (box header / lone tile's header) to reorder;
  // narrow ones sit side by side. A group of one is just its tile.
  // Cells, box sizes and order are per browser (screens differ), per column count.
  let snapMode = false;
  try { snapMode = ["snap", "free"].includes(localStorage.getItem("ccdash.gridMode")); } catch {}
  const snap = gridSnapStore.get();
  const saveSnap = () => gridSnapStore.set(snap);
  const keyOfEl = (el) => [...tiles].find(([, t]) => t.el === el)?.[0];
  const byKeyNow = () => new Map(all.map((c) => [keyOf(c), c]));
  // groupOrder: the groups of the tiles on screen, in the operator's order
  // (new groups go last, in tile order).
  const groupOrder = (keys) => {
    const byKey = byKeyNow(), seen = [];
    for (const k of keys) { const c = byKey.get(k); if (c) { const g = groupKeyOf(c); if (!seen.includes(g)) seen.push(g); } }
    const known = snap.order.filter((g) => seen.includes(g));
    const order = [...known, ...seen.filter((g) => !known.includes(g))];
    if (order.some((g, i) => snap.order[i] !== g) || snap.order.length !== order.length) {
      // Keep groups that are off screen right now at the end, for when they come back.
      snap.order = [...order, ...snap.order.filter((g) => !order.includes(g))];
      saveSnap();
    }
    return order;
  };
  // groupedItems: the tile order both layouts start from — group by group,
  // the grid list's order inside a group.
  const groupedItems = () => {
    const byKey = byKeyNow(), order = groupOrder(items);
    const gi = (k) => { const c = byKey.get(k); return c ? order.indexOf(groupKeyOf(c)) : 1e9; };
    return items.map((k, i) => [k, i]).sort((a, b) => gi(a[0]) - gi(b[0]) || a[1] - b[1]).map(([k]) => k);
  };
  const metrics = () => {
    const cs = getComputedStyle(grid);
    const W = grid.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight) - 1, H = grid.clientHeight;
    const cols = W < 700 ? 1 : Math.max(2, Math.min(8, Math.floor((W + SNAP_GAP) / (SNAP_MIN_CELL + SNAP_GAP))));
    const cw = (W - SNAP_GAP * (cols - 1)) / cols;
    const ch = W < 700 ? 320 : Math.max(200, Math.round(Math.min(cw * 0.8, (H - SNAP_GAP * 2 - 34) / 3)));
    return { cols, cw, ch };
  };
  const sections = new Map(); // group key → { el, head, body }
  const section = (g, c) => {
    let sec = sections.get(g);
    if (!sec) {
      const body = h("div", { class: "gsec-body" });
      const head = h("div", { class: "gsec-head", title: T("ドラッグでグループを移動") });
      const grip = h("div", { class: "gsec-resize", title: T("ドラッグでグループの大きさを変更（中のタイルも合わせて変わる）") });
      sec = { el: h("div", { class: "gsec", "data-group": g }, head, body, grip), head, body };
      sections.set(g, sec);
    }
    const color = c.session.project ? projectColorOf(c.session.project, c.session.project_color) : "";
    sec.el.style.setProperty("--proj", color || "var(--line)");
    sec.label = groupLabelOf(c);
    return sec;
  };
  const paintHead = (sec, g, n, idx, total) => {
    const sig = `${sec.label}|${n}|${idx}|${total}`;
    if (sec.head.dataset.sig === sig) return;
    sec.head.dataset.sig = sig;
    const move = (d) => { const o = [...snap.order], i = o.indexOf(g), j = i + d; if (i < 0 || j < 0 || j >= o.length) return; [o[i], o[j]] = [o[j], o[i]]; snap.order = o; saveSnap(); relayout(); };
    sec.head.replaceChildren(h("span", { class: "proj-dot" }), h("b", {}, sec.label), h("span", { class: "muted small" }, `${n}`), h("span", { class: "grow" }),
      h("button", { type: "button", class: "gsec-btn", title: T("このグループを前へ"), "aria-label": T("このグループを前へ"), disabled: idx === 0, onclick: () => move(-1) }, icon("up")),
      h("button", { type: "button", class: "gsec-btn", title: T("このグループを後ろへ"), "aria-label": T("このグループを後ろへ"), disabled: idx === total - 1, onclick: () => move(1) }, icon("down")),
      h("button", { type: "button", class: "gsec-btn", title: T("このグループのタイルを並べ直す"), "aria-label": T("このグループのタイルを並べ直す"), onclick: () => arrangeGroup(g) }, icon("grid")));
  };
  // The cell layout for this column count; one made for another count is
  // carried over (clamped) until the operator changes something here.
  const cellsFor = (cols) => {
    if (snap.layouts[cols]) return snap.layouts[cols];
    const counts = Object.keys(snap.layouts).map(Number).sort((a, b) => Math.abs(a - cols) - Math.abs(b - cols));
    const from = counts.length ? snap.layouts[counts[0]] : {};
    const out = {};
    for (const [k, r] of Object.entries(from)) { const w = Math.min(r.w, cols); out[k] = { x: Math.min(r.x, cols - w), y: r.y, w, h: r.h }; }
    return out;
  };
  let cells = {}, curCols = 0, boxes = {};
  const commitCells = () => { snap.layouts[curCols] = cells; saveSnap(); };
  // A group box's own size (cells) for this column count, carried over
  // (clamped) from the nearest count like the tiles' cells.
  const boxesFor = (cols) => {
    snap.boxes ||= {};
    if (snap.boxes[cols]) return snap.boxes[cols];
    const counts = Object.keys(snap.boxes).map(Number).sort((a, b) => Math.abs(a - cols) - Math.abs(b - cols));
    const out = {};
    for (const [g, b] of Object.entries(counts.length ? snap.boxes[counts[0]] : {})) out[g] = { w: Math.min(b.w, cols), h: b.h };
    return out;
  };
  const commitBoxes = () => { snap.boxes ||= {}; snap.boxes[curCols] = boxes; saveSnap(); };
  const groupTiles = (g) => { const byKey = byKeyNow(); return groupedItems().filter((k) => tiles.has(k) && byKey.get(k) && groupKeyOf(byKey.get(k)) === g); };
  // arrangeGroup packs a group's tiles row by row: 2×2 while they fit in
  // two rows of the width, else 1×1.
  const arrangeGroup = (g, keys = groupTiles(g)) => {
    const n = keys.length;
    const s = curCols >= 2 && n * 4 <= curCols * 2 * 2 && n <= 2 ? 2 : curCols >= 4 && n <= curCols / 2 ? 2 : 1;
    const per = Math.max(1, Math.floor(curCols / s));
    keys.forEach((k, i) => { cells[k] = { x: (i % per) * s, y: Math.floor(i / per) * s, w: s, h: s }; });
    delete boxes[g];
    commitCells();
    commitBoxes();
    relayout();
  };
  const placeSnap = () => {
    const m = metrics();
    if (m.cols !== curCols) { curCols = m.cols; cells = cellsFor(curCols); boxes = boxesFor(curCols); }
    grid.style.setProperty("--cw", m.cw + "px");
    grid.style.setProperty("--ch", m.ch + "px");
    const byKey = byKeyNow(), order = groupOrder(items);
    const keys = groupedItems().filter((k) => tiles.has(k) && byKey.get(k));
    const live = new Set();
    let changed = false;
    order.forEach((g, idx) => {
      const mine = keys.filter((k) => groupKeyOf(byKey.get(k)) === g);
      if (!mine.length) return;
      live.add(g);
      const sec = section(g, byKey.get(mine[0]));
      // A group of one is just its tile: no frame, no header, at the box's origin.
      const lone = mine.length === 1;
      sec.el.classList.toggle("lone", lone);
      if (lone && cells[mine[0]] && (cells[mine[0]].x || cells[mine[0]].y)) { cells[mine[0]] = { ...cells[mine[0]], x: 0, y: 0 }; changed = true; }
      if (!lone) paintHead(sec, g, mine.length, idx, order.length);
      // A tile without cells takes the first free 1×1 within the group's
      // width (or a new row); a group with none at all gets arranged.
      if (mine.every((k) => !cells[k])) {
        const n = mine.length, s = n <= 2 && m.cols >= 4 ? 2 : 1, per = Math.max(1, Math.floor(m.cols / s));
        mine.forEach((k, i) => { cells[k] = { x: (i % per) * s, y: Math.floor(i / per) * s, w: s, h: s }; });
        changed = true;
      }
      for (const k of mine) {
        if (cells[k]) continue;
        cells[k] = firstFree(mine.filter((x) => cells[x]).map((x) => cells[x]), m.cols);
        changed = true;
      }
      // Cells carried over from another column count (or older data) may
      // overlap: push the later ones down.
      const fixed = unoverlap(Object.fromEntries(mine.map((k) => [k, cells[k]])));
      for (const [k, r] of Object.entries(fixed)) { cells[k] = r; changed = true; }
      const rects = mine.map((k) => cells[k]);
      // A box is as big as the operator made it, and never smaller than its tiles.
      const box = !lone && boxes[g] || { w: 1, h: 1 };
      const wc = Math.min(m.cols, Math.max(box.w, ...rects.map((r) => r.x + r.w))), hc = Math.max(box.h, ...rects.map((r) => r.y + r.h));
      sec.body.style.gridTemplateColumns = `repeat(${wc}, var(--cw))`;
      sec.body.style.gridTemplateRows = `repeat(${hc}, var(--ch))`;
      sec.el.style.width = `calc(${wc} * var(--cw) + ${(wc - 1) * SNAP_GAP}px)`;
      if (grid.children[idx] !== sec.el) grid.insertBefore(sec.el, grid.children[idx] || null);
      mine.forEach((k) => {
        const el = tiles.get(k).el, r = cells[k];
        el.style.gridColumn = `${r.x + 1} / span ${r.w}`;
        el.style.gridRow = `${r.y + 1} / span ${r.h}`;
        // Cells place it; only move a tile that is in another container
        // (moving a node blurs the reply box you are typing in).
        if (el.parentNode !== sec.body) sec.body.append(el);
      });
    });
    for (const [g, sec] of sections) if (!live.has(g)) { sec.el.remove(); sections.delete(g); }
    if (changed) commitCells();
  };
  // unSnap puts the tiles back as the grid's own children (整列 / maximised).
  const unSnap = () => {
    for (const [, t] of tiles) { t.el.style.gridRow = ""; t.el.style.gridColumn = ""; t.el.style.transform = ""; }
    for (const [, sec] of sections) sec.el.remove();
    sections.clear();
    grid.querySelectorAll(".gsec").forEach((x) => x.remove());
  };
  const layoutMode = () => (snapMode && !maxKey ? "snap" : "auto");
  const setMode = (m) => {
    snapMode = m;
    try { localStorage.setItem("ccdash.gridMode", m ? "snap" : "auto"); } catch {}
    modeAuto.classList.toggle("on", !m);
    modeSnap.classList.toggle("on", m);
    resetBtn.hidden = !m;
    render();
  };
  const modeAuto = h("button", { class: "btn small", title: T("タイルを画面いっぱいに自動で並べる（グループ順）"), onclick: () => setMode(false) }, T("整列"));
  const modeSnap = h("button", { class: "btn small", title: T("マス目にはめて、動かす・大きさを変える"), onclick: () => setMode(true) }, T("マス目"));
  const resetBtn = h("button", { class: "btn small", title: T("全グループを並べ直す"), onclick: () => {
    for (const g of groupOrder(items)) { const ks = groupTiles(g); ks.forEach((k) => delete cells[k]); delete boxes[g]; }
    commitCells();
    commitBoxes();
    relayout();
  } }, T("並べ直す"));
  // Drag (header) / resize (corner) in マス目: the tile follows the pointer,
  // a ghost shows the cells it will take, and on release it snaps there;
  // tiles in the way are pushed down (one of the same size swaps instead).
  // reorderBox drags a group box (or a lone tile) and drops it before or
  // after the box under the pointer.
  const reorderBox = (e, sec) => {
    e.preventDefault();
    const g = sec.dataset.group, sx = e.clientX, sy = e.clientY;
    let target = null, after = false;
    window.getSelection()?.removeAllRanges();
    grid.classList.add("moving");
    sec.classList.add("lifted");
    const clear = () => grid.querySelectorAll(".drop-before, .drop-after").forEach((x) => x.classList.remove("drop-before", "drop-after"));
    const move = (ev) => {
      sec.style.transform = `translate(${ev.clientX - sx}px, ${ev.clientY - sy}px)`;
      const under = document.elementsFromPoint(ev.clientX, ev.clientY).map((x) => x.closest?.(".gsec")).find((x) => x && x !== sec && grid.contains(x));
      clear();
      target = under || null;
      if (target) {
        const r = target.getBoundingClientRect();
        after = ev.clientX > r.left + r.width / 2;
        target.classList.add(after ? "drop-after" : "drop-before");
      }
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      window.removeEventListener("pointercancel", up);
      grid.classList.remove("moving");
      sec.classList.remove("lifted");
      sec.style.transform = "";
      clear();
      if (target) {
        const tg = target.dataset.group, o = snap.order.filter((x) => x !== g);
        o.splice(o.indexOf(tg) + (after ? 1 : 0), 0, g);
        snap.order = o;
        saveSnap();
      }
      relayout();
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
    window.addEventListener("pointercancel", up);
  };
  // resizeBox drags a group box's corner: the box snaps to cells, and on
  // release its tiles scale with it (then nothing may overlap).
  const resizeBox = (e, sec) => {
    e.preventDefault();
    const g = sec.dataset.group, keys = groupTiles(g);
    const m = metrics(), stepX = m.cw + SNAP_GAP, stepY = m.ch + SNAP_GAP;
    const w0 = Math.round((sec.querySelector(".gsec-body").offsetWidth + SNAP_GAP) / stepX);
    const h0 = Math.round((sec.querySelector(".gsec-body").offsetHeight + SNAP_GAP) / stepY);
    const sx = e.clientX, sy = e.clientY;
    let w = w0, hh = h0;
    const ghost = h("div", { class: "box-ghost" });
    sec.append(ghost);
    grid.classList.add("moving");
    const show = () => {
      ghost.style.width = `calc(${w} * var(--cw) + ${(w - 1) * SNAP_GAP}px)`;
      ghost.style.height = `calc(${hh} * var(--ch) + ${(hh - 1) * SNAP_GAP}px)`;
    };
    show();
    const move = (ev) => {
      w = Math.max(1, Math.min(m.cols, Math.round((w0 * stepX + ev.clientX - sx) / stepX)));
      hh = Math.max(1, Math.min(12, Math.round((h0 * stepY + ev.clientY - sy) / stepY)));
      show();
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      window.removeEventListener("pointercancel", up);
      grid.classList.remove("moving");
      ghost.remove();
      if (w !== w0 || hh !== h0) {
        Object.assign(cells, scaleCells(Object.fromEntries(keys.map((k) => [k, cells[k]])), w0, h0, w, hh));
        boxes[g] = { w, h: hh };
        commitCells();
        commitBoxes();
      }
      relayout();
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
    window.addEventListener("pointercancel", up);
  };
  grid.addEventListener("pointerdown", (e) => {
    if (layoutMode() !== "snap" || e.button !== 0) return;
    const box = e.target.closest(".gsec");
    if (box && !box.classList.contains("lone")) {
      if (e.target.closest(".gsec-resize")) return resizeBox(e, box);
      if (e.target.closest(".gsec-head") && !e.target.closest("button")) return reorderBox(e, box);
    }
    const el = e.target.closest(".tile");
    const k = el && keyOfEl(el);
    if (!k || !cells[k]) return;
    const resizing = e.target.closest(".tile-resize");
    const dragging = !resizing && e.target.closest(".term-bar, .tile-head") && !e.target.closest("a, button, input, textarea, select");
    if (!resizing && !dragging) return;
    // A lone tile has nowhere to go inside its box: dragging it moves the box.
    if (dragging && box?.classList.contains("lone")) return reorderBox(e, box);
    e.preventDefault();
    const body = el.parentNode, sec = body.closest(".gsec"), g = sec?.dataset.group;
    const m = metrics(), stepX = m.cw + SNAP_GAP, stepY = m.ch + SNAP_GAP;
    const r0 = { ...cells[k] }, sx = e.clientX, sy = e.clientY;
    const ghost = h("div", { class: "snap-ghost" });
    body.append(ghost);
    grid.classList.add("moving");
    el.classList.add("lifted");
    let target = { ...r0 };
    const show = () => {
      ghost.style.gridColumn = `${target.x + 1} / span ${target.w}`;
      ghost.style.gridRow = `${target.y + 1} / span ${target.h}`;
      // Let the section grow while the ghost reaches past its edge.
      const others = groupTiles(g).filter((x) => x !== k).map((x) => cells[x]);
      const bx = !sec.classList.contains("lone") && boxes[g] || { w: 1, h: 1 };
      const wc = Math.max(bx.w, target.x + target.w, ...others.map((r) => r.x + r.w)), hc = Math.max(bx.h, target.y + target.h, ...others.map((r) => r.y + r.h));
      body.style.gridTemplateColumns = `repeat(${wc}, var(--cw))`;
      body.style.gridTemplateRows = `repeat(${Math.max(hc, r0.y + r0.h)}, var(--ch))`;
      sec.style.width = `calc(${wc} * var(--cw) + ${(wc - 1) * SNAP_GAP}px)`;
    };
    show();
    const move = (ev) => {
      const dx = ev.clientX - sx, dy = ev.clientY - sy;
      if (resizing) {
        const w = Math.max(1, Math.min(m.cols - r0.x, Math.round((r0.w * stepX + dx) / stepX)));
        const hh = Math.max(1, Math.min(6, Math.round((r0.h * stepY + dy) / stepY)));
        target = { ...r0, w, h: hh };
        el.style.width = (r0.w * stepX - SNAP_GAP + dx) + "px";
        el.style.height = (r0.h * stepY - SNAP_GAP + dy) + "px";
        el.style.zIndex = "5";
      } else {
        target = { ...r0, x: Math.max(0, Math.min(m.cols - r0.w, Math.round(r0.x + dx / stepX))), y: Math.max(0, Math.round(r0.y + dy / stepY)) };
        el.style.transform = `translate(${dx}px, ${dy}px)`;
      }
      show();
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      window.removeEventListener("pointercancel", up);
      grid.classList.remove("moving");
      el.classList.remove("lifted");
      ghost.remove();
      Object.assign(el.style, { transform: "", width: "", height: "", zIndex: "" });
      if (target.x !== r0.x || target.y !== r0.y || target.w !== r0.w || target.h !== r0.h) {
        const peers = Object.fromEntries(groupTiles(g).filter((x) => x !== k).map((x) => [x, cells[x]]));
        Object.assign(cells, settleCells(peers, k, r0, target));
        commitCells();
      }
      relayout();
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
    window.addEventListener("pointercancel", up);
  });
  // Double-clicking a tile's title maximizes it over the grid; again (or
  // Esc) restores. The choice survives the 4 s refresh.
  let maxKey = null;
  const applyMax = () => {
    let found = false;
    for (const [k, t] of tiles) {
      const on = k === maxKey;
      t.el.classList.toggle("max", on);
      found ||= on;
    }
    if (!found) maxKey = null;
    grid.classList.toggle("has-max", !!maxKey);
    placeTiles();
    if (maxKey) tiles.get(maxKey)?.scrollLog?.();
  };
  grid.addEventListener("tile-close", (e) => {
    const k = keyOfEl(e.target);
    if (!k) return;
    if (auto) pinAuto(k); else gridList.put(k, false);
    items = items.filter((x) => x !== k);
    if (cells[k]) { delete cells[k]; commitCells(); }
    if (maxKey === k) maxKey = null;
    tiles.get(k)?.el.remove();
    tiles.get(k)?.destroy();
    tiles.delete(k);
    render();
  });
  const pick = () => dialog((body, close) => {
    const placed = new Set(items);
    const rest = all.filter((c) => cardInView(c) && !placed.has(keyOf(c)));
    const q = h("input", { placeholder: T("絞り込み（タイトル・端末・#番号）") });
    const list = h("div", { class: "list pick-list" });
    const draw = () => {
      const f = q.value.trim().toLowerCase();
      const rows = rest.filter((c) => !f || `${c.device_name} #${c.session.num} ${sref(c.session, c.device_id)} ${sessionTitle(c.session)} ${c.session.cwd || ""}`.toLowerCase().includes(f));
      list.replaceChildren(...(rows.length ? rows.map((c) => h("button", { class: "pick-item", type: "button", onclick: () => {
        pinAuto();
        gridList.put(keyOf(c), true);
        items = [...items, keyOf(c)];
        auto = false;
        close();
        render();
      } },
        h("div", { class: "row" }, h("span", { class: "chip dev" }, c.device_name), h("span", { class: "chip" }, gridState(c.session)),
          h("span", { class: "grow" }), h("span", { class: "muted small" }, rel(c.session.last_seen))),
        h("div", { class: titleClass("card-title", c.session) }, (c.session.num ? sref(c.session, c.device_id) + " " : "") + sessionTitle(c.session))))
        : [h("div", { class: "muted small" }, rest.length ? T("一致するセッションはありません") : T("追加できるセッションはありません（すべて配置済み）"))]));
    };
    q.addEventListener("input", draw);
    body.append(h("h1", {}, T("グリッドに追加")), q, list,
      h("div", { class: "row" }, h("span", { class: "grow" }), h("button", { class: "btn", type: "button", onclick: close }, T("閉じる"))));
    draw();
    setTimeout(() => autoFocus(q), 0);
  });
  grid.addEventListener("tile-max", (e) => {
    const k = [...tiles].find(([, t]) => t.el === e.target)?.[0];
    if (e.detail?.on && maxKey === k) return; // already the big one
    maxKey = e.detail?.on || maxKey !== k ? k : null;
    applyMax();
  });
  const onKey = (e) => { if (e.key === "Escape" && maxKey) { maxKey = null; applyMax(); } };
  document.addEventListener("keydown", onKey);
  cleanup.push(() => document.removeEventListener("keydown", onKey));
  const ro = new ResizeObserver(relayout);
  ro.observe(grid);
  cleanup.push(() => ro.disconnect());
  cleanup.push(() => tiles.forEach((t) => t.destroy()));
  const count = h("span", { class: "muted small" });
  const addBtn = h("button", { class: "btn small primary", title: T("セッションをグリッドに置く"), onclick: () => pick() }, icon("plus"), T("追加"));
  const empty = h("div", { class: "empty", hidden: true }, h("p", {}, T("グリッドにセッションがありません")),
    h("button", { class: "btn primary", onclick: () => pick() }, icon("plus"), T("セッションを追加")));
  mount.append(h("div", { class: "grid-page" },
    h("div", { class: "row grid-top" }, h("h1", { class: "grow" }, T("グリッド")), count, addBtn,
      h("div", { class: "seg" }, modeAuto, modeSnap), resetBtn), empty, grid));
  // render places a tile for each listed key the hub knows, in list order
  // (a session on an offline device comes back with the device).
  // placeTiles puts the tiles where the layout wants them: in マス目, into
  // their group's section; in 整列 (or with one maximised), as the grid's
  // own children in group order.
  const placeTiles = () => {
    const snapNow = layoutMode() === "snap";
    grid.classList.toggle("snap", snapNow);
    if (snapNow) { placeSnap(); return; }
    if (sections.size) unSnap();
    let i = 0;
    for (const k of groupedItems()) {
      const t = tiles.get(k);
      if (!t) continue;
      // Keep order, but only move a tile that is out of place: moving a
      // node blurs the reply box you are typing in.
      const at = grid.children[i];
      if (at !== t.el) grid.insertBefore(t.el, at || null);
      i++;
    }
    layoutGrid(grid, grid.childElementCount);
  };
  const render = () => {
    const byKey = new Map(all.map((c) => [keyOf(c), c]));
    const shown = [];
    for (const k of items) {
      const c = byKey.get(k);
      if (!c) continue;
      let t = tiles.get(k);
      if (!t) { t = gridTile(c); tiles.set(k, t); grid.append(t.el); }
      t.update(c);
      shown.push(c);
    }
    for (const [k, t] of tiles) if (!byKey.has(k) || !items.includes(k)) { t.el.remove(); t.destroy(); tiles.delete(k); }
    empty.hidden = tiles.size > 0;
    applyMax();
    const needs = shown.filter((c) => c.session.attention === "needs_you").length;
    const working = shown.filter((c) => c.session.status === "active").length;
    count.textContent = (auto && shown.length ? T("自動（要対応・作業中・未確認） · ") : "") + T("{0} 件 · 要対応 {1} · 作業中 {2}", shown.length, needs, working);
  };
  setMode(snapMode);
  const tick = async () => {
    all = unifyProjectColors((await api("/api/active?all=1")) || [], (c) => c.session);
    gridList.settle(all);
    if (!legacyDone) {
      // A list this browser kept before the grid moved onto the devices:
      // put it there once, in order.
      legacyDone = true;
      const known = new Set(all.map(keyOf));
      for (const k of gridList.takeLegacy()) if (known.has(k)) await gridList.put(k, true);
    }
    computeItems();
    render();
    await Promise.all([...tiles.values()].map((t) => t.refresh().catch(() => {})));
  };
  onView(() => { computeItems(); render(); return Promise.all([...tiles.values()].map((t) => t.refresh().catch(() => {}))); });
  every(4000, tick);
}

// ---- usage (API-price estimate) ----

function fmtTok(n) {
  if (n >= 1e9) return (n / 1e9).toFixed(1) + "B";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (n >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return String(n);
}
const fmtUSD = (v) => "$" + (v >= 100 ? v.toFixed(0) : v.toFixed(2));
const shortModel = (m) => (m || "").replace(/^claude-/, "");
// usageLine: "opus-5-5 · 文脈 85.2k · $1.23" (a Brief or a SessionUsage).
const usageLine = (u) => [shortModel(u.model), u.context ? T("文脈 ") + fmtTok(u.context) : "",
  fmtUSD(u.cost ?? u.total?.cost ?? 0)].filter(Boolean).join(" · ");
// modelName: "claude-opus-5-5" → "Opus 5.5" ("-20251001" date suffixes dropped).
function modelName(m) {
  const parts = (m || "").replace(/^claude-/, "").replace(/-\d{8}$/, "").split("-");
  const fam = parts.filter((p) => !/^\d+$/.test(p)).join(" ");
  const ver = parts.filter((p) => /^\d+$/.test(p)).join(".");
  return [fam.charAt(0).toUpperCase() + fam.slice(1), ver].filter(Boolean).join(" ");
}
// contextWindow: the transcript doesn't say which window a model ran with,
// so 200k unless the prompt already outgrew it (then the 1M window).
const contextWindow = (ctx) => (ctx > 200000 ? 1000000 : 200000);

// ctxPart: a context fill bar with "pct% used/size".
function ctxPart(pct, used, size) {
  pct = Math.max(0, Math.min(100, Math.round(pct)));
  return h("span", { class: "st-ctx", title: T("文脈（直近の応答時点）") },
    h("span", { class: "st-bar" + (pct >= 80 ? " hot" : pct >= 50 ? " warm" : "") }, h("span", { style: `width:${pct}%` })),
    ` ${pct}%` + (used ? ` ${fmtTok(used)}/${fmtTok(size)}` : ""));
}
const fmtDur = (ms) => {
  const m = Math.floor(ms / 60000);
  return m >= 60 ? `${Math.floor(m / 60)}h${m % 60}m` : `${m}m`;
};

// modelPart: the status line's model name; with onModel it is a button
// that opens the model menu (modelMenu).
function modelPart(label, onModel) {
  if (!onModel) return h("span", { class: "st-model" }, "◆ " + label);
  return h("button", { type: "button", class: "st-model", title: T("モデルを切り替える"), onclick: (e) => { e.stopPropagation(); onModel(); } }, "◆ " + label, icon("down"));
}

// MODELS are the choices of the model menu: what `/model <arg>` accepts
// (Claude Code's aliases, or a full model id).
const MODELS = [
  { arg: "default", label: T("既定"), note: T("アカウントの推奨モデル") },
  { arg: "opus", label: "Opus", note: T("最上位（opus の最新）"), fam: "opus" },
  { arg: "sonnet", label: "Sonnet", note: T("速さと性能のバランス（sonnet の最新）"), fam: "sonnet" },
  { arg: "haiku", label: "Haiku", note: T("軽く速い（haiku の最新）"), fam: "haiku" },
  { arg: "claude-fable-5-1", label: "Fable 5.1", note: "claude-fable-5-1", fam: "fable" },
  { arg: "opusplan", label: "Opus Plan", note: T("計画は Opus、実行は Sonnet") },
];
// modelMenu: pick a model; pick(arg) types `/model <arg>` into the session.
// For Codex, codex is the host's own list (GET /api/start-info) and a pick is
// "<id> --reasoning=<level>", which its /model takes the same way.
function modelMenu(current, pick, codex = null) {
  if (codex) return codexModelMenu(current, pick, codex);
  dialog((body, close) => {
    const cur = (current || "").toLowerCase();
    const other = h("input", { class: "grow mono", placeholder: T("モデル ID（例: claude-sonnet-5-5）"), autocomplete: "off" });
    const go = (arg) => { arg = arg.trim(); if (!arg) return; close(); pick(arg); };
    other.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.isComposing) { e.preventDefault(); go(other.value); } });
    body.append(h("h1", {}, T("モデルを切り替え")),
      current ? h("p", { class: "muted small" }, T("いまのモデル: {0}", current)) : null,
      h("div", { class: "dirlist skills model-list" }, MODELS.map((m) => h("div", {
        class: m.fam && cur.includes(m.fam) ? "on" : null, onclick: () => go(m.arg),
      }, h("b", {}, m.label), h("span", { class: "muted small mono" }, " /model " + m.arg), h("div", { class: "muted small" }, m.note)))),
      h("label", {}, T("ほかのモデル")),
      h("div", { class: "row" }, other, h("button", { type: "button", class: "btn", onclick: () => go(other.value) }, T("切り替え"))),
      h("p", { class: "muted small" }, T("セッションに /model を送ります。次の応答から新しいモデルになります。")),
      h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
  });
}

function codexModelMenu(current, pick, models) {
  dialog((body, close) => {
    const cur = (current || "").toLowerCase();
    const go = (arg) => { close(); pick(arg); };
    body.append(h("h1", {}, T("モデルを切り替え")),
      current ? h("p", { class: "muted small" }, T("いまのモデル: {0}", current)) : null,
      h("div", { class: "dirlist skills model-list" }, models.map((m) => h("div", { class: cur.startsWith(m.name.toLowerCase()) ? "on" : null },
        h("div", { onclick: () => go(m.id) }, h("b", {}, m.name), h("span", { class: "muted small mono" }, " /model " + m.id)),
        h("div", { class: "row wrap" }, (m.efforts || []).map((e) => h("button", { type: "button", class: "btn small" + (cur === (m.name + " " + e).toLowerCase() ? " primary" : ""),
          title: e === m.default_effort ? T("このモデルの既定") : null, onclick: () => go(`${m.id} --reasoning=${e}`) }, e)))))),
      h("p", { class: "muted small" }, T("セッションに /model を送ります。次の応答から新しいモデルになります。")),
      h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
  });
}

// liveStatusParts: the chat's status line from Claude Code's statusLine
// JSON (see https://code.claude.com/docs/en/statusline).
function liveStatusParts(st, onModel) {
  const out = [modelPart(st.model?.display_name || modelName(st.model?.id), onModel)];
  const cw = st.context_window;
  if (cw?.context_window_size) {
    const u = cw.current_usage;
    const used = u ? (u.input_tokens || 0) + (u.cache_creation_input_tokens || 0) + (u.cache_read_input_tokens || 0) : cw.total_input_tokens || 0;
    const pct = cw.used_percentage ?? (used / cw.context_window_size) * 100;
    out.push(ctxPart(pct, used, cw.context_window_size));
  }
  if (st.cost?.total_cost_usd != null) out.push(h("span", { class: "st-cost", title: T("このセッションの概算コスト（Claude Code の推定）") }, fmtUSD(st.cost.total_cost_usd)));
  const add = st.cost?.total_lines_added || 0, del = st.cost?.total_lines_removed || 0;
  if (add || del) out.push(h("span", { class: "st-lines" }, h("span", { class: "add" }, `+${add}`), " ", h("span", { class: "del" }, `−${del}`)));
  if (st.cost?.total_duration_ms) out.push(h("span", { class: "st-dur" }, "⏱ " + fmtDur(st.cost.total_duration_ms)));
  const rl = st.rate_limits?.five_hour;
  if (rl?.used_percentage != null) out.push(h("span", { class: "st-rate", title: T("5 時間枠の使用率") }, `5h ${Math.round(rl.used_percentage)}%`));
  return out;
}

// statusParts: the chat's status line for a SessionUsage.
function statusParts(u, onModel) {
  const out = [modelPart(modelName(u.model), onModel)];
  if (u.context) {
    const win = contextWindow(u.context);
    out.push(ctxPart((u.context / win) * 100, u.context, win));
  }
  out.push(h("span", { class: "st-cost" }, fmtUSD(u.total?.cost ?? 0)));
  return out;
}
const tokTotal = (t) => (t.input || 0) + (t.output || 0) + (t.cache_write || 0) + (t.cache_read || 0);

function usageDialog(u, title) {
  dialog((body) => {
    const rows = Object.entries(u.by_model || {}).sort((a, b) => b[1].cost - a[1].cost);
    body.append(h("h1", {}, title),
      h("p", { class: "muted small" }, T("API の定価で換算した概算です（サブスクリプションの実際の請求額ではありません）。")),
      u.model ? h("p", { class: "small" }, T("現在のモデル: {0}", u.model) + (u.context ? T(" · 文脈 {0} トークン（直近の応答時点）", fmtTok(u.context)) : "")) : null,
      u.total ? h("p", { class: "small" }, T("合計 {0} トークン · {1} 応答 · {2}", fmtTok(tokTotal(u.total)), u.total.messages, fmtUSD(u.total.cost))) : null,
      h("div", { class: "md-table" }, h("table", {},
        h("thead", {}, h("tr", {}, [T("モデル"), T("入力"), T("出力"), T("キャッシュ書込"), T("キャッシュ読込"), T("概算")].map((x) => h("th", {}, x)))),
        h("tbody", {}, rows.map(([m, t]) => h("tr", {}, [m, fmtTok(t.input), fmtTok(t.output), fmtTok(t.cache_write), fmtTok(t.cache_read), fmtUSD(t.cost)].map((x) => h("td", {}, x))))))),
      u.subagents?.messages ? h("p", { class: "small" }, T("うちサブエージェント: {0}（{1} トークン）", fmtUSD(u.subagents.cost), fmtTok(tokTotal(u.subagents)))) : null,
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

// ---- composer helpers ----

// Claude Code built-ins worth having one tap away (the device's own skills
// and commands are appended from /hub/skills).
// CODEX_SLASH: the same for a Codex session (Codex 0.179.0's own commands,
// without those that end or delete the conversation or sign the host out).
const CODEX_SLASH = [
  { name: "compact", description: T("会話を要約して文脈を圧縮") },
  { name: "new", description: T("新しい会話を始める") },
  { name: "model", description: T("モデルを切り替え") },
  { name: "status", description: T("バージョン・モデル・アカウントの状態") },
  { name: "review", description: T("変更のレビュー") },
  { name: "diff", description: T("変更の差分を見る") },
  { name: "plan", description: T("計画だけ立てるモード") },
  { name: "recap", description: T("ここまでの要約") },
  { name: "init", description: T("AGENTS.md を作成") },
  { name: "permissions", description: T("ツールの許可設定") },
  { name: "fast", description: T("Fast モードの切り替え") },
  { name: "goal", description: T("目標を決めて長く続けさせる") },
  { name: "resume", description: T("別の会話を再開") },
  { name: "fork", description: T("この会話を枝分かれさせる") },
  { name: "rename", description: T("会話の名前を変える") },
  { name: "export", description: T("会話を書き出す") },
  { name: "skills", description: T("スキルを使う") },
  { name: "subagents", description: T("サブエージェントの管理") },
  { name: "mcp", description: T("MCP サーバーの管理") },
  { name: "hooks", description: T("フックの設定") },
  { name: "memories", description: T("メモリの設定") },
  { name: "ps", description: T("裏で動いている端末の一覧") },
];
const BUILTIN_SLASH = [
  { name: "compact", description: T("会話を要約して文脈を圧縮") },
  { name: "clear", description: T("会話をクリア") },
  { name: "model", description: T("モデルを切り替え") },
  { name: "context", description: T("文脈の使用状況") },
  { name: "cost", description: T("このセッションのコスト") },
  { name: "review", description: T("変更のレビュー") },
  { name: "init", description: T("CLAUDE.md を作成") },
  { name: "memory", description: T("メモリを編集") },
  { name: "usage", description: T("プランの使用量と上限") },
  { name: "status", description: T("バージョン・モデル・アカウントの状態") },
  { name: "rewind", description: T("会話やコードを前の時点に戻す") },
  { name: "resume", description: T("別の会話を再開") },
  { name: "export", description: T("会話を書き出す") },
  { name: "add-dir", description: T("作業ディレクトリを追加") },
  { name: "agents", description: T("サブエージェントの管理") },
  { name: "mcp", description: T("MCP サーバーの管理") },
  { name: "hooks", description: T("フックの設定") },
  { name: "permissions", description: T("ツールの許可設定") },
  { name: "plugin", description: T("プラグインの管理") },
  { name: "config", description: T("設定") },
  { name: "doctor", description: T("インストールの診断") },
  { name: "fast", description: T("Fast モードの切り替え") },
  { name: "release-notes", description: T("リリースノート") },
];

function editQuick(paint) {
  dialog(async (body, close) => {
    const cmds = await api("/api/quick").catch(() => []);
    const ta = h("textarea", { rows: 8, class: "grow" });
    ta.value = cmds.join("\n");
    body.append(h("h1", {}, T("クイックコマンド")),
      h("p", { class: "muted small" }, T("1 行に 1 つ。チャットの入力欄の上にボタンとして並び、タップで送信します（全端末・全ブラウザで共通）。")),
      ta,
      h("div", { class: "actions" },
        h("button", { class: "btn", value: "cancel" }, T("キャンセル")),
        h("button", { type: "button", class: "btn primary", onclick: async () => {
          try { paint(await api("/api/quick", { method: "PUT", json: ta.value.split("\n") })); close(); }
          catch (e) { toast(e.message); }
        } }, T("保存"))));
  });
}

let recog = null;
function speechSupported() { return !!(window.SpeechRecognition || window.webkitSpeechRecognition); }
function stopDictation() { try { recog?.stop(); } catch {} recog = null; }
function toggleDictation(btn, input, autosize) {
  if (recog) { stopDictation(); btn.classList.remove("on"); return; }
  const R = window.SpeechRecognition || window.webkitSpeechRecognition;
  recog = new R();
  recog.lang = "ja-JP";
  recog.interimResults = true;
  recog.continuous = true;
  const base = input.value ? input.value.replace(/\s*$/, " ") : "";
  let finalText = "";
  recog.onresult = (e) => {
    let interim = "";
    for (let i = e.resultIndex; i < e.results.length; i++) {
      if (e.results[i].isFinal) finalText += e.results[i][0].transcript;
      else interim += e.results[i][0].transcript;
    }
    input.value = base + finalText + interim;
    autosize();
  };
  recog.onend = () => { btn.classList.remove("on"); recog = null; };
  recog.onerror = (e) => { if (e.error !== "aborted") toast(T("音声入力: ") + e.error); };
  btn.classList.add("on");
  recog.start();
}

// ---- diff review ----
//
// Annotate the session's working-tree diff line by line, then send every
// note to Claude as ONE prompt (batched feedback keeps the revision
// coherent). Notes wait in localStorage until sent.

function parseDiff(text) {
  const files = [];
  let f = null, oldNo = 0, newNo = 0;
  for (const line of text.split("\n")) {
    if (line.startsWith("diff --git ")) {
      const m = line.match(/^diff --git a\/(.+?) b\/(.+)$/);
      f = { path: m ? m[2] : line.slice(11), old: m ? m[1] : "", lines: [], added: 0, deleted: 0, binary: false };
      files.push(f);
      continue;
    }
    if (!f) continue;
    if (line.startsWith("+++ ")) { const p = line.slice(4).replace(/^b\//, ""); if (p !== "/dev/null") f.path = p; continue; }
    if (line.startsWith("--- ") || line.startsWith("index ") || line.startsWith("new file") || line.startsWith("deleted file") || line.startsWith("similarity") || line.startsWith("rename ") || line.startsWith("old mode") || line.startsWith("new mode")) continue;
    if (line.startsWith("Binary files")) { f.binary = true; continue; }
    const hunk = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/);
    if (hunk) { oldNo = +hunk[1]; newNo = +hunk[2]; f.lines.push({ kind: "hunk", text: line }); continue; }
    if (line.startsWith("+")) { f.lines.push({ kind: "add", newNo: newNo++, text: line.slice(1) }); f.added++; }
    else if (line.startsWith("-")) { f.lines.push({ kind: "del", oldNo: oldNo++, text: line.slice(1) }); f.deleted++; }
    else if (line.startsWith(" ")) f.lines.push({ kind: "ctx", oldNo: oldNo++, newNo: newNo++, text: line.slice(1) });
  }
  return files;
}

const reviewKey = (id, sid) => `ccdash.review.${id}.${sid}`;
function loadNotes(id, sid) { try { return JSON.parse(localStorage.getItem(reviewKey(id, sid)) || "[]"); } catch { return []; } }
function saveNotes(id, sid, notes) { try { localStorage.setItem(reviewKey(id, sid), JSON.stringify(notes)); } catch {} }

function reviewPrompt(notes, general) {
  const out = [T("差分レビューのコメントです。それぞれ対応してください。"), ""];
  notes.forEach((n, i) => {
    const where = n.line ? `${n.path}:${n.line}` : n.path;
    const code = n.code ? T("（{0} `{1}`）", n.side === "del" ? "-" : n.side === "add" ? "+" : " ", n.code.trim().slice(0, 120)) : "";
    out.push(`${i + 1}. ${where}${code}`);
    for (const l of n.text.split("\n")) out.push("   " + l);
  });
  if (general.trim()) out.push("", T("全体について:"), general.trim());
  return out.join("\n");
}

// sendToSession types text into the session's claude, resuming it with the
// text as the first prompt when it isn't running under ccdash.
// resumeSession starts `claude --resume` for a stopped session in a hosted
// PTY, as sending a message would, but without a prompt.
async function resumeSession(id, sid) {
  const d = dev(id);
  const ptys = (await d.get("/pty/").catch(() => [])) || [];
  if (ptys.some((p) => p.key === sid && p.alive)) return false;
  const sessions = (await d.get("/api/sessions").catch(() => [])) || [];
  const s = sessions.find((x) => x.session_id === sid);
  if (s && (s.status === "active" || s.status === "idle") &&
    !confirm(T("このセッションは ccdash 管理外のターミナルで実行中のようです。ここで別インスタンスとして再開しますか？"))) throw new Error(T("キャンセルしました"));
  await d.post("/pty/start", { sessionId: sid, resumeId: sid, cwd: s?.cwd || "", cols: 120, rows: 40 });
  return true;
}

async function sendToSession(id, sid, text) {
  const d = dev(id);
  const ptys = (await d.get("/pty/").catch(() => [])) || [];
  if (ptys.some((p) => p.key === sid && p.alive)) {
    await d.post(`/pty/${encodeURIComponent(sid)}/input`, { text, submit: true });
    return;
  }
  const sessions = (await d.get("/api/sessions").catch(() => [])) || [];
  const s = sessions.find((x) => x.session_id === sid);
  if (s && (s.status === "active" || s.status === "idle") &&
    !confirm(T("このセッションは ccdash 管理外のターミナルで実行中のようです。ここで別インスタンスとして再開して送信しますか？"))) throw new Error(T("キャンセルしました"));
  await d.post("/pty/start", { sessionId: sid, resumeId: sid, cwd: s?.cwd || "", cols: 120, rows: 40, prompt: text.startsWith("-") ? " " + text : text });
}

async function diffPage(id, sid) {
  const mount = mainMount;
  const name = await deviceName(id);
  const d = dev(id);
  const chatHref = `#/d/${id}/s/${encodeURIComponent(sid)}`;
  crumbs({ text: T("ホーム"), href: "#/" }, { text: name, href: `#/d/${id}` }, { text: T("差分"), href: chatHref });
  let notes = loadNotes(id, sid);
  const info = h("div", { class: "muted small" }, T("読み込み中…"));
  const filesEl = h("div", { class: "diff-files" });
  const general = h("textarea", { rows: 2, placeholder: T("全体へのコメント（任意）") });
  const sendBtn = h("button", { class: "btn primary" }, T("Claude に送る"));
  const countEl = h("span", { class: "grow muted small" });
  const paintCount = () => {
    countEl.textContent = notes.length ? T("コメント {0} 件", notes.length) : T("行をタップしてコメント");
    sendBtn.disabled = !notes.length && !general.value.trim();
  };
  general.addEventListener("input", paintCount);
  sendBtn.addEventListener("click", async () => {
    sendBtn.disabled = true;
    try {
      await sendToSession(id, sid, reviewPrompt(notes, general.value));
      notes = [];
      saveNotes(id, sid, notes);
      toast(T("レビューを送りました"));
      location.hash = chatHref;
    } catch (e) { toast(e.message); paintCount(); }
  });
  mount.append(h("div", { class: "chat-wrap" },
    h("div", { class: "term-bar" }, h("a", { class: "btn small icon", href: chatHref, "aria-label": T("戻る"), title: T("戻る") }, icon("back")), h("span", { class: "grow title" }, T("差分レビュー")),
      h("button", { class: "btn small", onclick: () => route() }, T("更新"))),
    h("div", { class: "chat" }, h("div", { class: "page diff-page" }, info, filesEl)),
    h("div", { class: "chat-bottom" }, h("div", { class: "composer col" }, general, h("div", { class: "row" }, countEl, sendBtn)))));
  paintCount();

  let st, diffText;
  try {
    [st, diffText] = await Promise.all([
      d.get(`/hub/git/status?session=${encodeURIComponent(sid)}`),
      d.get(`/hub/git/diff?session=${encodeURIComponent(sid)}`),
    ]);
  } catch (e) { info.textContent = e.message; return; }
  if (!st.repo) { info.textContent = T("このセッションのディレクトリは git リポジトリではありません"); return; }
  info.replaceChildren(
    h("b", {}, st.branch || "?"),
    st.upstream ? ` → ${st.upstream}` : "",
    st.ahead ? ` · ↑${st.ahead}` : "", st.behind ? ` · ↓${st.behind}` : "",
    st.head ? T(" · 最新 {0} {1}（{2}）", st.head.hash, st.head.subject, st.head.when) : "",
    diffText.truncated ? T(" · 差分が大きいため途中まで") : "");
  const files = parseDiff(diffText.diff || "");
  if (!files.length) { filesEl.append(h("div", { class: "empty" }, T("変更はありません"))); return; }

  const noteFor = (path, ln) => notes.find((n) => n.path === path && n.key === ln);
  const renderFile = (f) => {
    const body = h("div", { class: "diff-body" });
    const det = h("details", { class: "diff-file", open: files.length <= 3 },
      h("summary", {}, h("span", { class: "mono grow" }, f.path),
        h("span", { class: "add" }, `+${f.added}`), " ", h("span", { class: "del" }, `-${f.deleted}`),
        h("span", { class: "note-count" }, "")),
      body);
    const paintCountChip = () => {
      const n = notes.filter((x) => x.path === f.path).length;
      det.querySelector(".note-count").textContent = n ? ` 💬${n}` : "";
    };
    const draw = () => {
      if (f.binary) { body.replaceChildren(h("div", { class: "muted small" }, T("バイナリファイル"))); return; }
      body.replaceChildren(...f.lines.map((l, idx) => {
        if (l.kind === "hunk") return h("div", { class: "dl hunk" }, l.text);
        const key = `${l.kind}:${l.newNo ?? ""}:${l.oldNo ?? ""}:${idx}`;
        const row = h("div", { class: "dl " + l.kind },
          h("span", { class: "ln" }, l.oldNo ?? ""), h("span", { class: "ln" }, l.newNo ?? ""),
          h("span", { class: "code" }, (l.kind === "add" ? "+" : l.kind === "del" ? "-" : " ") + l.text));
        const wrap = h("div", {}, row);
        const existing = noteFor(f.path, key);
        const editor = (n) => {
          const ta = h("textarea", { rows: 2, placeholder: T("この行へのコメント") });
          ta.value = n?.text || "";
          const box = h("div", { class: "note-editor" }, ta, h("div", { class: "row" },
            n ? h("button", { type: "button", class: "btn small danger", onclick: () => { notes = notes.filter((x) => x !== n); saveNotes(id, sid, notes); paintCount(); paintCountChip(); draw(); } }, T("削除")) : null,
            h("span", { class: "grow" }),
            h("button", { type: "button", class: "btn small", onclick: () => draw() }, T("閉じる")),
            h("button", { type: "button", class: "btn small primary", onclick: () => {
              const text = ta.value.trim();
              if (!text) return;
              if (n) n.text = text;
              else notes.push({ path: f.path, key, line: l.newNo ?? l.oldNo, side: l.kind, code: l.text, text });
              saveNotes(id, sid, notes); paintCount(); paintCountChip(); draw();
            } }, T("保存"))));
          wrap.append(box);
          setTimeout(() => ta.focus(), 0);
        };
        if (existing) wrap.append(h("div", { class: "note", onclick: () => { wrap.lastChild.remove(); editor(existing); } }, "💬 " + existing.text));
        row.addEventListener("click", () => { if (!wrap.querySelector(".note-editor")) editor(existing); });
        return wrap;
      }));
    };
    det.addEventListener("toggle", () => { if (det.open && !body.childElementCount) draw(); });
    if (det.open) draw();
    paintCountChip();
    return det;
  };
  filesEl.replaceChildren(...files.map(renderFile));
}

// ---- subagents ----

function elapsed(from, to) {
  const s = Math.max(0, Math.round(((to ? new Date(to) : new Date()) - new Date(from)) / 1000));
  if (s < 60) return T("{0}秒", s);
  if (s < 3600) return T("{0}分", Math.floor(s / 60));
  return T("{0}時間{1}分", Math.floor(s / 3600), Math.floor((s % 3600) / 60));
}

const AGENT_STATE = { running: T("実行中"), done: T("完了"), stale: T("応答なし") };

function agentRow(a, open) {
  return h("div", { class: "agent " + a.status, onclick: () => open(a) },
    h("span", { class: "agent-dot" }),
    h("div", { class: "grow" },
      h("div", { class: "row" },
        h("b", { class: "grow agent-desc" }, a.description || a.agentId),
        h("span", { class: "chip" }, a.agentType || "agent"),
        a.background ? h("span", { class: "chip" }, "bg") : null),
      h("div", { class: "sub" }, T("{0} · {1} · ツール {2}{3}", AGENT_STATE[a.status] || a.status, a.status === "running" ? elapsed(a.startedAt) : elapsed(a.startedAt, a.updatedAt), a.tools, a.activity ? " · " + a.activity : ""))));
}

// openAgent shows one subagent's own transcript (it lives in a separate
// file; entries are isSidechain) and, once it handed back, its report.
function openAgent(id, sid, a) {
  dialog(async (body, close) => {
    const log = h("div", { class: "chat-log agent-log" }, h("div", { class: "muted" }, T("読み込み中…")));
    const reload = async () => {
      try {
        const t = await dev(id).get(`/hub/subagents/${encodeURIComponent(sid)}/${encodeURIComponent(a.agentId)}?bytes=524288`);
        const items = parseTranscript(decodeEntries(t.data), { sidechain: true });
        log.replaceChildren(...(items.length ? items.map((it) => renderItem(it)).filter(Boolean) : [h("div", { class: "muted" }, T("まだ記録がありません"))]));
        log.scrollTop = log.scrollHeight;
      } catch (e) { log.replaceChildren(h("div", { class: "muted" }, e.message)); }
    };
    body.append(
      h("div", { class: "row" }, h("h1", { class: "grow" }, a.description || a.agentId), h("span", { class: "chip" }, a.agentType || "agent")),
      h("div", { class: "muted small" }, T("{0} · 開始 {1} · ツール {2}", AGENT_STATE[a.status] || a.status, a.startedAt ? new Date(a.startedAt).toLocaleTimeString() : "?", a.tools)),
      a.report ? h("details", { class: "summary-card", open: true }, h("summary", {}, T("報告")), h("div", {}, a.report)) : null,
      log,
      h("div", { class: "actions" },
        h("button", { type: "button", class: "btn", onclick: reload }, T("更新")),
        h("button", { class: "btn primary" }, T("閉じる"))));
    reload();
  });
}

// ---------- orchestrators: 子セッション pane, 判断待ち (0009 §6, §8) ----------

// allSessions: every online host's unarchived sessions as one list (rows
// carry _dev / _devName), and — with ptys — their PTYs. It reads through
// sharedGet, so a chat, the pane and the cards on one page share requests.
async function allSessions({ ptys = false } = {}) {
  const devs = (await onlineDevices()).filter((d) => d.online);
  const per = await Promise.all(devs.map(async (d) => {
    try {
      const [ss, ps] = await Promise.all([sharedGet(d.id, "/api/sessions"), ptys ? sharedGet(d.id, "/pty/").catch(() => []) : []]);
      return { d, ss: ss || [], ps: ps || [] };
    } catch { return null; } // a host that drops mid-poll leaves the list
  }));
  const sessions = [], pty = [];
  for (const r of per.filter(Boolean)) {
    for (const s of r.ss) sessions.push(Object.assign(s, { _dev: r.d.id, _devName: r.d.name || r.d.id }));
    for (const p of r.ps) pty.push(Object.assign(p, { _dev: r.d.id, _devName: r.d.name || r.d.id }));
  }
  unifyProjectColors(sessions);
  return { sessions, ptys: pty, multi: devs.length > 1 };
}

// placeNodes puts nodes into parent in order, moving only what is out of
// place (moving a node blurs an input inside it) and dropping the rest.
function placeNodes(parent, nodes) {
  nodes.forEach((n, i) => { if (parent.children[i] !== n) parent.insertBefore(n, parent.children[i] || null); });
  while (parent.children.length > nodes.length) parent.lastElementChild.remove();
}

// memoNode keeps a polled node while what it shows (sig) holds.
function memoNode(cache, key, sig, build) {
  const hit = cache.get(key);
  if (hit && hit.sig === sig) { hit.used = true; return hit.el; }
  const el = build();
  cache.set(key, { sig, el, used: true });
  return el;
}
function sweepNodes(cache) {
  for (const [k, v] of cache) { if (!v.used) cache.delete(k); else v.used = false; }
}

// kidRow: one session in the 子セッション pane (and a 判断待ち entry past
// the mounted cards): ref, title, project, what it declared, how long ago.
function kidRow(s, kids, multi) {
  const why = s.attention === "needs_you" && s.attention_reason ? tr(s.attention_reason)
    : waitDeclared(s) && s.wait_note ? s.wait_note : "";
  const chips = [agentChip(s), roleChip(s), multi ? h("span", { class: "chip host" }, s._devName) : null];
  if (s.project) {
    const c = projectColorOf(s.project, s.project_color);
    chips.push(h("span", { class: "chip proj", style: `--proj:${c};--ink:${inkOn(c)}` }, s.project));
  }
  const wc = waitChip(s);
  if (wc) chips.push(wc);
  else if (needsOperator(s)) chips.push(h("span", { class: "chip pend" }, T("要対応")));
  const fc = freshChip(s);
  if (fc) chips.push(fc);
  return h("a", { class: "kid-row" + (s.status === "active" ? " working" : ""), href: `#/d/${s._dev}/s/${encodeURIComponent(s.session_id)}`, style: `--sess:${sessionColorOf(s)}` },
    h("div", { class: "kid-top" }, h("span", { class: "num" }, sref(s, s._dev)), h("span", { class: "title grow" }, sessionTitle(s)),
      h("span", { class: "muted small" }, rel(new Date(childChangedAt(s)).toISOString()))),
    h("div", { class: "sub" }, h("span", { class: "badges" }, ...chips.filter(Boolean)), statusTag(s.status),
      kids?.n ? h("span", { class: "muted" }, T("子 {0}", kids.n) + (kids.needs ? " · " + T("判断待ち {0}", kids.needs) : "")) : null),
    why ? h("div", { class: "kid-why" }, why) : null);
}
const kidSig = (s, kids, multi) => JSON.stringify([s.num, sessionTitle(s), s.project, s.project_color, s.status, s.attention, s.attention_reason, s.wait, s.wait_note,
  s.unseen, s.role, s.pending_count, kids?.n, kids?.needs, multi, Math.floor((Date.now() - childChangedAt(s)) / 60000)]);

// decisionList keeps the 判断待ち cards of a page: one slot per waiting
// session, a chatView in decisionOnly mode inside it. Each round the
// caller asks slot() for every waiting entry — { s } (a session row with
// _dev) or { pty } (a spawn stopped on a dialog before it has a session) —
// in the order shown, then calls done(). To keep the polling sane, only
// the first cap slots hold a card (the rest are plain rows; more() raises
// the cap), a card is mounted only while its slot is near the viewport,
// and done() destroys the cards of sessions that no longer wait. A card
// that holds the focus is never torn down under the operator.
const DECISION_CAP = 6;
function decisionList(bucket) {
  const slots = new Map(); // "dev\tid" → { el, view, near, on, entry }
  const rows = new Map();
  let cap = DECISION_CAP, round = [];
  const byEl = new WeakMap();
  const io = "IntersectionObserver" in window ? new IntersectionObserver((es) => {
    for (const e of es) { const sl = byEl.get(e.target); if (sl) { sl.near = e.isIntersecting; sync(sl); } }
  }, { rootMargin: "400px 0px" }) : null;
  const drop = (sl) => {
    if (!sl.view) return;
    sl.el.style.minHeight = sl.el.offsetHeight + "px"; // the page keeps its length
    sl.view.destroy();
    sl.view = null;
    sl.el.replaceChildren();
  };
  const sync = (sl) => {
    const want = sl.on && sl.near;
    if (want && !sl.view) {
      const e = sl.entry;
      sl.view = chatView(e.s ? e.s._dev : e.pty._dev, { sid: e.s?.session_id, key: e.s ? undefined : e.pty.key, decisionOnly: true, deviceName: e.multi ? (e.s || e.pty)._devName : "" });
      sl.el.style.minHeight = "";
      sl.el.replaceChildren(sl.view.el);
    } else if (!want && sl.view && !sl.el.contains(document.activeElement)) {
      drop(sl);
    }
  };
  const keyOf = (e) => (e.s ? e.s._dev + "\t" + e.s.session_id : e.pty._dev + "\tpty:" + e.pty.key);
  const api = {
    // slot returns the node for a waiting entry.
    slot(entry) {
      const k = keyOf(entry);
      let sl = slots.get(k);
      if (!sl) {
        sl = { el: h("div", { class: "dec-slot" }), view: null, near: !io, on: false, entry };
        slots.set(k, sl);
        byEl.set(sl.el, sl);
        io?.observe(sl.el);
      }
      sl.entry = entry;
      const at = round.push(k) - 1;
      const on = at < cap || !!sl.view && sl.el.contains(document.activeElement);
      if (on !== sl.on && !on) drop(sl);
      sl.on = on;
      // A card not mounted yet (below the fold) keeps a place to scroll to.
      if (on && !sl.view && !sl.el.style.minHeight) sl.el.style.minHeight = "72px";
      if (on) sync(sl);
      else if (entry.s) {
        sl.el.style.minHeight = "";
        const row = memoNode(rows, k, kidSig(entry.s, null, entry.multi), () => kidRow(entry.s, null, entry.multi));
        if (sl.el.firstChild !== row) sl.el.replaceChildren(row);
      }
      return sl.el;
    },
    // done ends a round: forget the sessions that stopped waiting.
    done() {
      const keep = new Set(round);
      for (const [k, sl] of slots) {
        if (keep.has(k)) continue;
        io?.unobserve(sl.el);
        sl.view?.destroy();
        sl.el.remove();
        slots.delete(k);
      }
      sweepNodes(rows);
      const left = Math.max(0, round.length - cap);
      round = [];
      return left;
    },
    // more is the button under the list while some entries are rows.
    more(left, repaint) {
      return left ? h("button", { type: "button", class: "btn dec-more", onclick: () => { cap += DECISION_CAP; repaint(); } }, T("さらに表示（残り {0}）", left)) : null;
    },
    destroy() {
      io?.disconnect();
      for (const sl of slots.values()) sl.view?.destroy();
      slots.clear();
    },
  };
  bucket.push(api.destroy);
  return api;
}

// kidsPane is the 子セッション pane of a chat: docked right in the tasks
// pane's place on a wide screen (it covers the tasks while open), a full
// sheet behind the chat bar's toggle on a phone. It shows only for a
// session that has a role or children. Sections, as ccdash mcp's
// my_sessions files them (childGroups): 判断待ち — every session under this
// one that waits on the operator, as cards answered in place — then the
// direct children 作業中 / 報告あり / 終わり. A project orchestrator also
// gets its project's other sessions (folded), a global one each project
// orchestrator with its counts. Children on other hosts are included.
const kidsOpenKey = "ccdash.kidsOpen";
const KIDS_FINISHED = 20;
// noGlobal (the 統括 page, 0019 §2): no pane for a global orchestrator —
// the rail already files what it started under the projects.
function kidsPane(id, sid, bucket, { noGlobal = false } = {}) {
  const count = h("span", { class: "count", hidden: true });
  const button = h("button", { type: "button", class: "btn small kids-toggle", hidden: true, title: T("子セッション"), "aria-label": T("子セッション") },
    icon("tree"), h("span", { class: "hide-sm" }, T("子セッション")), count);
  const title = h("span", { class: "grow" }, T("子セッション"));
  const body = h("div", { class: "kids-body" });
  const el = h("aside", { id: "kidspane", "aria-label": T("子セッション") },
    h("div", { class: "task-bar" }, title,
      h("button", { class: "btn small icon", title: T("閉じる"), "aria-label": T("閉じる"), onclick: () => setOpen(false, true) }, icon("x"))),
    body);
  // Wide: open unless closed before (kept per browser). Phone: a sheet,
  // closed until asked for.
  let open = false, relevant = false, finCap = KIDS_FINISHED;
  try { open = wideQuery.matches && localStorage.getItem(kidsOpenKey) !== "0"; } catch {}
  const cards = decisionList(bucket);
  const rows = new Map(), heads = new Map();
  const others = h("details", { class: "kids-others" }, h("summary", {}), h("div", { class: "kids-list" }));
  const paintPane = () => {
    const on = open && relevant;
    button.classList.toggle("on", on);
    if (on === el.isConnected) return;
    if (on) document.body.append(el); else el.remove();
    document.body.classList.toggle("kids-open", on);
    requestAnimationFrame(() => window.dispatchEvent(new Event("resize")));
  };
  function setOpen(on, keep) {
    open = on;
    if (keep && wideQuery.matches) try { localStorage.setItem(kidsOpenKey, on ? "1" : "0"); } catch {}
    paintPane();
    if (on) tick().catch(() => {});
    else cards.done();
  }
  button.addEventListener("click", () => setOpen(!open, true));
  // On a phone, following a row or a card's link leaves the sheet.
  el.addEventListener("click", (e) => { if (!wideQuery.matches && e.target.closest("a[href]")) setOpen(false); });
  const head = (key, label, n) => memoNode(heads, key, label + n, () => h("h3", { class: "kids-head" }, label, h("span", { class: "count" }, n)));
  const row = (s, index, multi) => memoNode(rows, s._dev + "\t" + s.session_id, kidSig(s, index.counts.get(s.session_id), multi), () => kidRow(s, index.counts.get(s.session_id), multi));
  async function tick() {
    const { sessions, multi } = await allSessions();
    const index = treeIndex(sessions);
    const self = index.byId.get(sid);
    const direct = index.kids.get(sid) || [];
    relevant = !!self && (!!ROLE_LABEL[self.role] || direct.length > 0) && !(noGlobal && self.role === ROLE_ORCH);
    button.hidden = !relevant;
    const c = index.counts.get(sid) || { n: 0, needs: 0 };
    // On a phone's bar: only the number that waits (else the total).
    const sig = c.n + "/" + c.needs;
    if (count.dataset.sig !== sig) {
      count.dataset.sig = sig;
      count.hidden = !c.n;
      count.replaceChildren(h("span", { class: c.needs ? "hide-sm" : null }, String(c.n) + (c.needs ? " · " : "")),
        c.needs ? h("b", {}, h("span", { class: "hide-sm" }, T("判断待ち") + " "), String(c.needs)) : null);
    }
    paintPane();
    if (!open || !relevant) { cards.done(); return; } // a closed pane keeps no card polling
    title.textContent = T("子セッション {0}", c.n);
    const under = subtreeIds(sessions, sid, index);
    const g = childGroups(direct, childShown(self, Date.now()));
    // Everything under this session that waits on the operator, the
    // longest wait first — not only the direct children.
    const waitAt = (s) => Math.max(new Date(s.attention_at || 0).getTime(), new Date(s.wait_at || 0).getTime()) || childChangedAt(s);
    const needs = sessions.filter((s) => s.session_id !== sid && under.has(s.session_id) && needsOperator(s)).sort((a, b) => waitAt(a) - waitAt(b));
    const out = [];
    if (needs.length) {
      out.push(head("needs", T("判断待ち"), needs.length), ...needs.map((s) => cards.slot({ s, multi })));
    }
    const left = cards.done();
    if (left) out.push(memoNode(heads, "more", String(left), () => cards.more(left, () => tick().catch(() => {}))));
    for (const [k, label] of [["working", T("作業中")], ["reported", T("報告あり")], ["finished", T("終わり")]]) {
      const list = g[k];
      if (!list.length) continue;
      const shown = k === "finished" ? list.slice(0, finCap) : list;
      out.push(head(k, label, list.length), ...shown.map((s) => row(s, index, multi)));
      if (shown.length < list.length) out.push(memoNode(heads, "fin-more", String(list.length - shown.length), () =>
        h("button", { type: "button", class: "btn dec-more", onclick: () => { finCap += KIDS_FINISHED; tick().catch(() => {}); } }, T("さらに表示（残り {0}）", list.length - shown.length))));
    }
    if (!c.n) out.push(memoNode(heads, "empty", "", () => h("div", { class: "muted small kids-empty" }, T("子セッションはまだありません。この統括が start_session で始めたセッションがここに並びます。"))));
    if (self.role === ROLE_ORCH) {
      // Each project's orchestrator, with what its own children are doing.
      const pos = sessions.filter((s) => isProjectOrch(s) && s.session_id !== sid).sort((a, b) => (a.project || "").localeCompare(b.project || ""));
      if (pos.length) out.push(head("pos", T("プロジェクトの統括"), pos.length), ...pos.map((s) => {
        const pg = childGroups(index.kids.get(s.session_id) || [], childShown(s, Date.now()));
        const sum = [pg.needs.length ? T("判断待ち {0}", pg.needs.length) : null, pg.working.length ? T("作業中 {0}", pg.working.length) : null,
          pg.reported.length ? T("報告あり {0}", pg.reported.length) : null].filter(Boolean).join(" · ");
        return memoNode(rows, "po\t" + s.session_id, kidSig(s, index.counts.get(s.session_id), multi) + sum, () => {
          const r = kidRow(s, index.counts.get(s.session_id), multi);
          if (sum) r.append(h("div", { class: "kid-why" + (pg.needs.length ? " needs" : "") }, sum));
          return r;
        });
      }));
    }
    if (self.role === ROLE_PROJECT_ORCH && self.project) {
      // The rest of its project: sessions the operator started by hand, or
      // another session's children.
      const rest = listSort(sessions.filter((s) => s.project === self.project && !under.has(s.session_id)));
      if (rest.length) {
        const n = rest.filter(needsOperator).length;
        others.firstChild.textContent = T("このプロジェクトのほかのセッション {0}", rest.length) + (n ? " · " + T("判断待ち {0}", n) : "");
        placeNodes(others.lastChild, rest.map((s) => row(s, index, multi)));
        out.push(others);
      }
    }
    sweepNodes(rows);
    sweepNodes(heads);
    placeNodes(body, out);
  }
  every(3000, tick, bucket);
  bucket.push(() => { el.remove(); document.body.classList.remove("kids-open"); requestAnimationFrame(() => window.dispatchEvent(new Event("resize"))); });
  return { button };
}

// >>> orchhome
// The 統括 page (#/o, docs/decisions/0019-orchestrator-home.md): the
// orchestrators down the left — the global one(s) on every View, then the
// project orchestrators and the projects without one, each opening like an
// accordion — and the chat of whichever is picked on the right. Pure
// functions first (orchRail, railGroups); the Android app's twin is
// logic/OrchHome.kt.

// orchRail files rows (every host's sessions) into the rail: globals (role
// orchestrator, never narrowed by the View), projOrchs ({o, rows}: a
// project orchestrator in the View with its project's sessions and its own
// children), noOrch ({project, rows}: projects in the View with no
// orchestrator) and loose (sessions in no project). The global
// orchestrator keeps no children of its own (0019 §2): what it started
// sits with its project. inView(s) / inViewProject(p) narrow.
function orchRail(rows, { inView = () => true, inViewProject = () => true } = {}) {
  const live = rows.filter((s) => !s.archived);
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const byFirst = (a, b) => t(a.first_seen) - t(b.first_seen) || (a.num || 0) - (b.num || 0);
  const globals = live.filter((s) => s.role === ROLE_ORCH).sort(byFirst);
  const orchs = live.filter((s) => isProjectOrch(s)).sort(byFirst);
  const byId = new Map(orchs.map((o) => [o.session_id, o]));
  const firstOf = new Map();
  for (const o of orchs) if (!firstOf.has(o.project)) firstOf.set(o.project, o);
  const under = new Map(orchs.map((o) => [o.session_id, []]));
  const projects = new Map(), loose = [];
  for (const s of live) {
    if (s.role === ROLE_ORCH || isProjectOrch(s)) continue;
    const o = byId.get(s.parent) || (s.project && firstOf.get(s.project));
    if (o) { under.get(o.session_id).push(s); continue; }
    if (!inView(s)) continue;
    if (s.project) {
      if (!projects.has(s.project)) projects.set(s.project, []);
      projects.get(s.project).push(s);
    } else loose.push(s);
  }
  const latest = (rs) => Math.max(0, ...rs.map((s) => t(s.last_activity) || t(s.last_seen)));
  const projOrchs = orchs.filter((o) => inViewProject(o.project)).map((o) => ({ o, rows: under.get(o.session_id) }));
  const noOrch = [...projects].map(([project, rs]) => ({ project, rows: rs })).sort((a, b) => latest(b.rows) - latest(a.rows));
  return { globals, projOrchs, noOrch, loose };
}

// railGroups lays out one accordion: group "" = by day (今日 / 昨日 /
// それより前) or "status" (childGroup's four), order "" = last activity or
// "created" = first seen, newest first, pins first in each group. The
// last group (それより前 / 終わり) starts folded — but a folded group still
// shows its newest RAIL_PEEK rows (peek), and one that is the accordion's
// only group isn't folded at all: an open project never shows nothing.
function railGroups(rows, group, order, now = Date.now()) {
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const at = (s) => order === "created" ? t(s.first_seen) : (t(s.last_activity) || t(s.last_seen) || t(s.first_seen));
  const sorted = [...rows].sort((a, b) => (b.favorite ? 1 : 0) - (a.favorite ? 1 : 0) || at(b) - at(a));
  let defs;
  if (group === "status") {
    const shown = now - 30 * 60 * 1000;
    defs = [["needs", T("判断待ち")], ["working", T("作業中")], ["reported", T("報告あり")], ["finished", T("終わり")]]
      .map(([k, label]) => ({ key: k, label, rows: sorted.filter((s) => childGroup(s, shown) === k), folded: k === "finished" }));
  } else {
    const d0 = new Date(now); d0.setHours(0, 0, 0, 0);
    const today = d0.getTime(), yesterday = today - 86400000;
    defs = [
      { key: "today", label: T("今日"), rows: sorted.filter((s) => at(s) >= today) },
      { key: "yesterday", label: T("昨日"), rows: sorted.filter((s) => at(s) >= yesterday && at(s) < today) },
      { key: "earlier", label: T("それより前"), rows: sorted.filter((s) => at(s) < yesterday), folded: true },
    ];
  }
  const out = defs.filter((g) => g.rows.length);
  if (out.length === 1) out[0].folded = false;
  for (const g of out) g.peek = g.folded ? Math.min(RAIL_PEEK, g.rows.length) : g.rows.length;
  return out;
}
const RAIL_PEEK = 3;

// railSearch: the rows whose title, ref, #number, project, path or host
// holds every word of q (case-insensitive), newest first. "" = none.
// text(s) is what is searched (the page passes the shown title and ref).
function railSearch(rows, q, text = (s) => `${s.title || ""} ${s.ref || ""}`) {
  const words = (q || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return [];
  const t = (v) => (v ? new Date(v).getTime() : 0);
  const at = (s) => t(s.last_activity) || t(s.last_seen) || t(s.first_seen);
  return rows.filter((s) => {
    const hay = `${text(s)} #${s.num || ""} ${s.project || ""} ${s.cwd || ""} ${s._devName || ""} ${s.session_id || ""}`.toLowerCase();
    return words.every((w) => hay.includes(w));
  }).sort((a, b) => at(b) - at(a));
}

// orchLinkTarget: where a link clicked on the 統括 page should go so the
// page stays — a session's chat (#/d/<dev>/s/<sid>, as a hash or a full
// URL of this portal, base = the page's URL) becomes #/o/<dev>/<sid>.
// "" = leave the link alone (another site, a diff, a terminal, a host page).
function orchLinkTarget(href, base) {
  if (!href) return "";
  let hash = "";
  if (href.startsWith("#")) hash = href;
  else {
    let u, b;
    try { u = new URL(href, base); b = new URL(base); } catch { return ""; }
    if (u.origin !== b.origin || u.pathname !== b.pathname) return "";
    hash = u.hash;
  }
  const m = /^#\/d\/([^/]+)\/s\/([^/?#]+)\/?$/.exec(hash);
  return m ? `#/o/${m[1]}/${m[2]}` : "";
}

// sessionLinkHash: where a link to a session lands once its device is
// known — a <hub>/s/<id> link (what ccdash mcp hands out), a notification,
// #/go/<dev>/<sid>. The page it was opened from keeps it: the 統括 page, or
// the session list; from any other page (home, tasks, a fresh window) the
// one of the two this browser used last (home: "o" = 統括, else the list).
function sessionLinkHash(dev, sid, from, home) {
  const d = encodeURIComponent(dev), s = encodeURIComponent(sid), f = String(from || "");
  const orch = f.startsWith("#/o") || (!/^#\/(d|s)(\/|$)/.test(f) && home === "o");
  return orch ? `#/o/${d}/${s}` : `#/d/${d}/s/${s}`;
}

// railCounts: 判断待ち / 作業中 / 報告あり / 終わり over rows.
function railCounts(rows, now = Date.now()) {
  const c = { needs: 0, working: 0, reported: 0, finished: 0 };
  const shown = now - 30 * 60 * 1000;
  for (const s of rows) c[childGroup(s, shown)]++;
  return c;
}
// <<< orchhome

const RAIL_CAP = 8;
const orchOpenKey = "ccdash.orchOpen", orchLastKey = "ccdash.orchLast";
function orchOpenSet() {
  try { const v = JSON.parse(localStorage.getItem(orchOpenKey) || "[]"); return new Set(Array.isArray(v) ? v : []); } catch { return new Set(); }
}
function setOrchOpen(key, on) {
  const v = orchOpenSet();
  on ? v.add(key) : v.delete(key);
  try { localStorage.setItem(orchOpenKey, JSON.stringify([...v])); } catch {}
}
const orchHref = (s) => `#/o/${encodeURIComponent(s._dev)}/${encodeURIComponent(s.session_id)}`;

let orchSplit = null; // { left, right, cleanup, paint } while #/o is open on a wide screen
function closeOrchSplit() {
  if (!orchSplit) return;
  orchSplit.cleanup.forEach((f) => { try { f(); } catch {} });
  orchSplit = null;
}

// orchRailHandle: the bar between the 統括 rail and the chat. Drag it (or
// ← → when focused) to set the rail's width; it is kept per browser, and a
// double-click goes back to the default.
const orchRailWidthKey = "ccdash.orchRailWidth", ORCH_RAIL_DEFAULT = 26;
function orchRailHandle(box, left) {
  const handle = h("div", { class: "split-handle", title: T("ドラッグで幅を変更（ダブルクリックで初期値、← → キーでも調整）"), tabindex: "0", role: "separator", "aria-orientation": "vertical" });
  let w = ORCH_RAIL_DEFAULT, frame = 0;
  const relayout = () => { if (!frame) frame = requestAnimationFrame(() => { frame = 0; window.dispatchEvent(new Event("resize")); }); };
  const setW = (v) => { w = Math.min(70, Math.max(12, v)); box.style.setProperty("--rail-w", w + "%"); handle.setAttribute("aria-valuenow", String(Math.round(w))); relayout(); };
  const save = () => { try { localStorage.setItem(orchRailWidthKey, w.toFixed(1)); } catch {} };
  let saved = null;
  try { saved = +localStorage.getItem(orchRailWidthKey) || null; } catch {}
  setW(saved || ORCH_RAIL_DEFAULT);
  handle.addEventListener("pointerdown", (e) => {
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    box.classList.add("dragging");
    const rect = box.getBoundingClientRect();
    const move = (ev) => setW(((ev.clientX - rect.left) / rect.width) * 100);
    const up = () => {
      box.classList.remove("dragging");
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", up);
      handle.removeEventListener("pointercancel", up);
      // Keep what is shown: the CSS minimums may stop short of the pointer.
      setW((left.getBoundingClientRect().width / box.getBoundingClientRect().width) * 100);
      save();
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", up);
    handle.addEventListener("pointercancel", up);
  });
  handle.addEventListener("dblclick", () => { try { localStorage.removeItem(orchRailWidthKey); } catch {} setW(ORCH_RAIL_DEFAULT); });
  handle.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    setW(w + (e.key === "ArrowLeft" ? -2 : 2));
    save();
  });
  return handle;
}

// orchRoute: #/o (the rail; on a wide screen also the last orchestrator's
// chat) and #/o/<dev>/<session> (that session's chat, any session).
function orchRoute(parts) {
  const id = parts[1] || "", sid = parts[2] || "";
  if (wideQuery.matches) {
    if (!orchSplit) {
      closeSplit();
      view.replaceChildren();
      const left = h("div", { class: "split-list orch-rail-pane" });
      const right = h("div", { class: "split-main" });
      const box = h("div", { class: "split orch-split" }, left);
      box.append(orchRailHandle(box, left), right);
      view.append(box);
      orchSplit = { left, right, cleanup: [], paint: null };
      orchSplit.paint = orchRailView(left, orchSplit.cleanup);
    }
    orchSplit.right.replaceChildren();
    mainMount = orchSplit.right;
    orchSplit.paint?.({ id, sid });
    crumbs({ text: T("ホーム"), href: "#/" }, { text: T("統括") });
    if (id && sid) {
      try { localStorage.setItem(orchLastKey, `${id}/${sid}`); } catch {}
      return chatPage(id, { sid, orch: true });
    }
    orchSplit.right.append(h("div", { class: "empty split-empty" }, T("左の統括を選んでください")));
    return;
  }
  closeOrchSplit();
  view.replaceChildren();
  mainMount = view;
  if (id && sid) {
    try { localStorage.setItem(orchLastKey, `${id}/${sid}`); } catch {}
    return chatPage(id, { sid, orch: true });
  }
  crumbs({ text: T("ホーム"), href: "#/" }, { text: T("統括") });
  const box = h("div", { class: "page orch-rail-page" });
  view.append(box);
  orchRailView(box, cleanup)({ id: "", sid: "" });
}

// orchRailView draws the rail into mount and polls; the returned paint
// ({id, sid}) marks what the chat shows (and opens its accordion).
function orchRailView(mount, bucket) {
  let cur = { id: "", sid: "" }, data = null, picked = false;
  const groupSel = h("select", { class: "btn small rail-pick", "aria-label": T("グループ") },
    h("option", { value: "" }, T("グループ: 日付")), h("option", { value: "status" }, T("グループ: 状態")));
  const orderSel = h("select", { class: "btn small rail-pick", "aria-label": T("ソート") },
    h("option", { value: "" }, T("ソート: 更新順")), h("option", { value: "created" }, T("ソート: 作成順")));
  groupSel.value = look.rail_group || "";
  orderSel.value = look.rail_order || "";
  const pick = () => { setLook({ ...look, rail_group: groupSel.value, rail_order: orderSel.value }); render(); };
  groupSel.addEventListener("change", pick);
  orderSel.addEventListener("change", pick);
  const digest = h("div", { class: "orch-digest", hidden: true });
  // セッション検索 (every session the rail knows, in the View): while it
  // holds text the accordions give way to a flat list of hits.
  const search = h("input", { type: "search", placeholder: T("セッションを検索（タイトル・#番号・プロジェクト・パス）"), "aria-label": T("セッションを検索") });
  search.addEventListener("input", () => render());
  search.addEventListener("keydown", (e) => { if (e.key === "Escape" && search.value) { search.value = ""; render(); } });
  const list = h("div", { class: "orch-rail" }, h("div", { class: "empty" }, T("読み込み中…")));
  const more = new Set(); // group keys shown past RAIL_CAP
  const unfold = new Set(); // folded groups opened by hand
  const setBtn = h("button", { type: "button", class: "btn small icon", title: T("統括の設定"), "aria-label": T("統括の設定"), onclick: () => dialog(async (body) => {
    body.append(h("h2", {}, T("統括の設定")));
    const ds = (await onlineDevices().catch(() => [])).filter((d) => d.online);
    for (const d of ds) body.append(h("div", { class: "muted small" }, d.name || d.id), orchDefaultsSection(d.id));
    body.append(h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
  }) }, icon("settings"));
  mount.append(h("div", { class: "orch-rail-head" }, h("h1", { class: "grow" }, T("統括")), setBtn),
    h("div", { class: "orch-rail-picks" }, groupSel, orderSel),
    h("label", { class: "search orch-rail-search" }, icon("search"), search), digest, list);

  const rowOf = (s, multi) => {
    const needs = needsOperator(s);
    const word = needs ? T("要対応") : s.status === "active" ? T("作業中") : s.status === "idle" ? T("待機中") : T("停止");
    const on = cur.id === s._dev && cur.sid === s.session_id;
    const working = s.status === "active";
    return h("a", { class: "rail-row" + (on ? " on" : "") + (working ? " working" : "") + (s.unseen ? " unseen" : ""), href: orchHref(s), title: s.unseen ? T("最後に見た後に進捗あり") : null },
      h("span", { class: "sdot", style: `--c:${sessionColorOf(s)}` }),
      h("span", { class: "ref mono" }, sref(s, s._dev)),
      h("span", { class: "t" }, sessionTitle(s)),
      multi ? h("span", { class: "muted small" }, s._devName) : null,
      s.unseen ? h("span", { class: "chip new" }, "NEW") : null,
      h("span", { class: "w small" + (needs ? " warn" : "") }, word),
      working ? beamEl() : null);
  };
  const groupsOf = (key, rows, multi) => {
    const out = [];
    for (const g of railGroups(rows, look.rail_group || "", look.rail_order || "")) {
      const gk = key + "\t" + g.key;
      const folded = g.folded && !unfold.has(gk);
      out.push(h("button", { type: "button", class: "rail-gh" + (g.key === "needs" ? " warn" : ""), "aria-expanded": String(!folded),
        onclick: () => { folded ? unfold.add(gk) : unfold.delete(gk); render(); } }, `${g.label} ${g.rows.length}`));
      if (folded) {
        // Folded, not empty: the newest few, and the rest behind a button.
        out.push(...g.rows.slice(0, g.peek).map((s) => rowOf(s, multi)));
        if (g.rows.length > g.peek) out.push(h("button", { type: "button", class: "rail-more", onclick: () => { unfold.add(gk); render(); } }, T("ほか {0} 件を表示", g.rows.length - g.peek)));
        continue;
      }
      const cap = more.has(gk) ? g.rows.length : RAIL_CAP;
      out.push(...g.rows.slice(0, cap).map((s) => rowOf(s, multi)));
      if (g.rows.length > cap) out.push(h("button", { type: "button", class: "rail-more", onclick: () => { more.add(gk); render(); } }, T("さらに {0}", g.rows.length - cap)));
    }
    return out;
  };
  const counts = (rows) => (rows || []).filter(needsOperator).length;
  const entry = ({ key, kind, label, ref, color, rows, s, multi, open }) => {
    const n = counts(rows) + (s && needsOperator(s) ? 1 : 0);
    const on = s && cur.id === s._dev && cur.sid === s.session_id;
    const chev = rows ? h("button", { type: "button", class: "rail-chev" + (open ? " open" : ""), "aria-expanded": String(open),
      "aria-label": open ? T("たたむ") : T("開く"), onclick: (e) => { e.preventDefault(); setOrchOpen(key, !open); render(); } }) : h("span", { class: "rail-chev none" });
    const badge = kind === "global" ? h("span", { class: "orch-badge global" }, T("全体"))
      : kind === "project" ? h("span", { class: "orch-badge pj", style: `--pc:${color}` }, "PJ") : h("span", { class: "rail-gut", style: `--pc:${color}` });
    const working = !!s && s.status === "active";
    const head = h(s ? "a" : "div", { class: `rail-entry ${kind}` + (on ? " on" : "") + (working ? " working" : ""), style: color ? `--pc:${color}` : null, href: s ? orchHref(s) : null,
      onclick: s ? null : () => { setOrchOpen(key, !open); render(); } },
      chev, badge, h("span", { class: "nm" }, label), ref ? h("span", { class: "ref mono" }, ref) : null,
      multi && s ? h("span", { class: "muted small" }, s._devName) : null,
      h("span", { class: "sp" }), s?.unseen ? h("span", { class: "chip new", title: T("最後に見た後に進捗あり") }, "NEW") : null,
      n ? h("span", { class: "chip warnfill" }, n) : rows ? h("span", { class: "muted small" }, rows.length) : null,
      working ? beamEl() : null);
    return [head, open && rows ? h("div", { class: "rail-acc", style: color ? `--pc:${color}` : null }, rows.length ? groupsOf(key, rows, multi) : h("div", { class: "muted small rail-empty" }, T("セッションはありません"))) : null];
  };

  const digestOf = (rail, sel) => {
    if (!sel) return null;
    // The global orchestrator and a project one show the same box (the
    // project one's): four numbers — over every session in the View for
    // the global one, over its project for a project one.
    let rows, scope;
    if (sel.role === ROLE_ORCH) {
      rows = [...rail.projOrchs.flatMap((x) => x.rows), ...rail.noOrch.flatMap((p) => p.rows), ...rail.loose];
      scope = T("全体");
    } else {
      const po = rail.projOrchs.find((x) => x.o === sel);
      if (!po) return null;
      rows = po.rows;
      scope = T("{0}の統括の下", po.o.project);
    }
    const c = railCounts(rows);
    return [h("div", { class: "dg-head" }, h("strong", {}, T("いま")), h("span", { class: "muted small" }, scope)),
      h("div", { class: "dg-stats" }, h("span", {}, h("b", { class: "warn-t" }, c.needs), T(" 判断待ち")), h("span", {}, h("b", {}, c.working), T(" 作業中")), h("span", {}, h("b", {}, c.reported), T(" 報告あり")), h("span", {}, h("b", {}, c.finished), T(" 終わり")))];
  };

  function render() {
    if (!data) return;
    const { sessions, multi } = data;
    const vix = viewIndex(viewDefs, sessions);
    const rail = orchRail(sessions, { inView: (s) => vix.has(viewSel, s), inViewProject: (p) => vix.hasProject(viewSel, p) });
    const all = [...rail.globals, ...rail.projOrchs.map((x) => x.o)];
    let sel = all.find((s) => s._dev === cur.id && s.session_id === cur.sid);
    // A chat of a session that isn't an orchestrator: its orchestrator or
    // project stays open.
    let curKey = "";
    if (!sel && cur.sid) {
      const po = rail.projOrchs.find((x) => x.rows.some((s) => s._dev === cur.id && s.session_id === cur.sid));
      if (po) { sel = po.o; curKey = "o:" + sessKey(po.o); }
      else {
        const np = rail.noOrch.find((x) => x.rows.some((s) => s._dev === cur.id && s.session_id === cur.sid));
        if (np) curKey = "p:" + np.project;
        else if (rail.loose.some((s) => s._dev === cur.id && s.session_id === cur.sid)) curKey = "p:";
      }
    } else if (sel) curKey = "o:" + sessKey(sel);
    // Wide screen, nothing picked: the last orchestrator, else the first global one.
    if (!cur.sid && wideQuery.matches && !picked && all.length) {
      picked = true;
      let last = ""; try { last = localStorage.getItem(orchLastKey) || ""; } catch {}
      const s = all.find((x) => `${x._dev}/${x.session_id}` === last) || all[0];
      location.replace(orchHref(s));
      return;
    }
    const opened = orchOpenSet();
    const out = [];
    out.push(h("div", { class: "rail-h" }, T("全体")));
    if (!rail.globals.length) out.push(h("div", { class: "muted small rail-empty" }, T("全体の統括はいません（ccdash role で決めます）")));
    for (const s of rail.globals) out.push(...entry({ key: "o:" + sessKey(s), kind: "global", label: T("全体の統括"), ref: sref(s, s._dev), s, multi }));
    if (rail.projOrchs.length) out.push(h("div", { class: "rail-h" }, T("プロジェクトの統括")));
    for (const { o, rows } of rail.projOrchs) {
      const key = "o:" + sessKey(o);
      out.push(...entry({ key, kind: "project", label: T("{0}の統括", o.project), ref: sref(o, o._dev), color: projectColorOf(o.project, o.project_color), rows, s: o, multi, open: key === curKey || opened.has(key) }));
    }
    if (rail.noOrch.length || rail.loose.length) out.push(h("div", { class: "rail-h" }, T("統括の無いプロジェクト")));
    for (const { project, rows } of rail.noOrch) {
      const key = "p:" + project;
      out.push(...entry({ key, kind: "plain", label: project, color: projectColorOf(project, rows.find((s) => s.project_color)?.project_color), rows, multi, open: key === curKey || opened.has(key) }));
    }
    if (rail.loose.length) out.push(...entry({ key: "p:", kind: "plain", label: T("プロジェクトなし"), color: "var(--line)", rows: rail.loose, multi, open: curKey === "p:" || opened.has("p:") }));
    const q = search.value.trim();
    if (q) {
      const pool = [...rail.globals, ...rail.projOrchs.flatMap((x) => [x.o, ...x.rows]), ...rail.noOrch.flatMap((p) => p.rows), ...rail.loose];
      const hits = railSearch(pool, q, (s) => `${sessionTitle(s)} ${sref(s, s._dev)}`);
      const capped = more.has("\tsearch") ? hits : hits.slice(0, 50);
      list.replaceChildren(h("div", { class: "rail-h" }, T("検索結果 {0}", hits.length)),
        ...(hits.length ? capped.map((s) => rowOf(s, multi)) : [h("div", { class: "muted small rail-empty" }, T("見つかりません"))]),
        hits.length > capped.length ? h("button", { type: "button", class: "rail-more", onclick: () => { more.add("\tsearch"); render(); } }, T("さらに {0}", hits.length - capped.length)) : "");
    } else list.replaceChildren(...out.flat().filter(Boolean));
    // The page alone (a phone): the last orchestrator's digest, else the first global one.
    if (!sel && !cur.sid) {
      let last = ""; try { last = localStorage.getItem(orchLastKey) || ""; } catch {}
      sel = all.find((x) => `${x._dev}/${x.session_id}` === last) || rail.globals[0];
    }
    const dg = digestOf(rail, sel);
    digest.hidden = !dg;
    if (dg) digest.replaceChildren(...dg);
  }
  const tick = async () => {
    try { data = await allSessions(); } catch { return; }
    render();
  };
  tick();
  const timer = setInterval(() => { if (!document.hidden) tick(); }, 3000);
  bucket.push(() => clearInterval(timer));
  onView(render, bucket);
  return (c) => { cur = c; render(); };
}

// orchEffortChip: the effort an orchestrator starts with, in its chat's
// bar (0019 §5) — 「即応 · low」 — and the place to change it. Nothing for
// other sessions, or on a collector without /api/orchestrator-defaults.
function orchEffortChip(id, sid) {
  const el = h("button", { type: "button", class: "chip quick bar-more", hidden: true, title: T("この統括の effort（次に起動・再開したときから効きます）") });
  (async () => {
    const rows = (await sharedGet(id, "/api/sessions").catch(() => [])) || [];
    const s = rows.find((x) => x.session_id === sid);
    if (!s || (s.role !== ROLE_ORCH && s.role !== ROLE_PROJECT_ORCH)) return;
    let defs, projects = [];
    try { defs = await dev(id).get("/api/orchestrator-defaults"); } catch { return; }
    const proj = s.role === ROLE_PROJECT_ORCH;
    if (proj) projects = (await dev(id).get("/api/projects").catch(() => [])) || [];
    const p = proj ? projects.find((x) => x.name === s.project) : null;
    const base = proj ? defs.project_effort : defs.effort;
    const val = (proj && p?.orchestrator_effort) || base;
    el.textContent = val === "low" ? T("即応 · low") : `effort · ${val === "default" ? T("既定") : val}`;
    el.hidden = false;
    el.onclick = () => dialog((body, close) => {
      body.append(h("h2", {}, proj ? T("{0}の統括の effort", s.project) : T("全体の統括の effort")),
        h("p", { class: "muted small" }, proj ? T("いまは「{0}」。ここで変えると、このプロジェクトの統括だけを上書きします。", (p?.orchestrator_effort) ? T("このプロジェクトの値") : T("プロジェクトの統括の既定")) : T("全体の統括が起動・再開するときの値です。")),
        h("div", { class: "seg-row" }, ...["low", "medium", "high", "xhigh", "max"].map((e) => h("button", { type: "button", class: "btn" + (e === val ? " on" : ""), onclick: async () => {
          try {
            if (proj) await dev(id).post("/api/projects/orchestrator", { project: s.project, model: p?.orchestrator_model || "", effort: e });
            else await dev(id).post("/api/orchestrator-defaults", { effort: e });
            toast(T("保存しました。次に起動・再開したときから効きます"));
            close();
            el.textContent = e === "low" ? T("即応 · low") : `effort · ${e}`;
          } catch (err) { toast(err.message); }
        } }, e))),
        proj && p?.orchestrator_effort ? h("button", { type: "button", class: "btn small", onclick: async () => {
          try { await dev(id).post("/api/projects/orchestrator", { project: s.project, model: p?.orchestrator_model || "", effort: "" }); toast(T("既定に戻しました")); close(); } catch (err) { toast(err.message); }
        } }, T("プロジェクトの統括の既定に戻す")) : null,
        h("p", { class: "muted small" }, T("変えた値は、統括を次に起動・再開したときから効きます。既定値は端末の設定の「統括」で変えられます。")),
        h("div", { class: "actions" }, h("button", { class: "btn" }, T("閉じる"))));
    });
  })();
  return el;
}

// orchDefaultsSection: the host's 統括 settings (0019 §5) — the global
// orchestrator's effort, the project orchestrators' default, the model.
function orchDefaultsSection(id) {
  const box = h("div", { class: "col orch-defaults" }, h("h3", {}, T("統括")), h("p", { class: "muted small" }, T("読み込み中…")));
  (async () => {
    let d;
    try { d = await dev(id).get("/api/orchestrator-defaults"); } catch {
      box.replaceChildren(h("h3", {}, T("統括")), h("p", { class: "muted small" }, T("この端末の ccdash は古いので、ここでは変えられません（ccdash update で更新）")));
      return;
    }
    const opts = (v) => ["default", "low", "medium", "high", "xhigh", "max"].map((e) => h("option", { value: e, selected: e === v }, e === "default" ? T("Claude の既定") : e));
    const eff = h("select", { class: "mode", "aria-label": T("全体の統括の effort") }, opts(d.effort));
    const peff = h("select", { class: "mode", "aria-label": T("プロジェクトの統括の既定") }, opts(d.project_effort));
    const model = h("input", { class: "mono", value: d.model || "", placeholder: T("空なら Claude の既定"), "aria-label": T("統括のモデル") });
    const save = async (body) => {
      try { await dev(id).post("/api/orchestrator-defaults", body); toast(T("保存しました。次に起動・再開したときから効きます")); } catch (e) { toast(e.message); }
    };
    eff.addEventListener("change", () => save({ effort: eff.value }));
    peff.addEventListener("change", () => save({ project_effort: peff.value }));
    model.addEventListener("change", () => save({ model: model.value.trim() }));
    box.replaceChildren(h("h3", {}, T("統括")),
      h("label", { class: "row" }, h("span", { class: "grow" }, T("全体の統括の effort")), eff),
      h("label", { class: "row" }, h("span", { class: "grow" }, T("プロジェクトの統括の既定")), peff),
      h("label", { class: "row" }, h("span", { class: "grow" }, T("統括のモデル")), model),
      h("p", { class: "muted small" }, T("即応を優先するなら low。プロジェクトごとの上書きは、プロジェクトの設定か統括の会話の見出しで変えます。変えた値は、統括を次に起動・再開したときから効きます。")));
  })();
  return box;
}

// inboxPage (#/inbox) is the one place for everything that waits on the
// operator, on every host: a card per session, answered in place, grouped
// by the orchestrator that watches it, else its project (inboxGroups).
// Spawns stopped on a dialog before they have a session come last.
function inboxPage() {
  crumbs({ text: T("ホーム"), href: "#/" }, { text: T("判断待ち") });
  const body = h("div", { class: "inbox" }, h("div", { class: "empty" }, T("読み込み中…")));
  const total = h("span", { class: "count" });
  view.append(h("div", { class: "page inbox-page" },
    h("div", { class: "row" }, h("h1", { class: "grow" }, T("判断待ち"), total)),
    h("p", { class: "muted small" }, T("承認・質問・回答・操作を待っているセッションです。ここで答えると、そのセッションに直接届きます。")),
    body));
  const cards = decisionList(cleanup);
  const heads = new Map();
  const tick = async () => {
    const { sessions, ptys, multi } = await allSessions({ ptys: true });
    const vix = viewIndex(viewDefs, sessions);
    const every = inboxGroups(sessions);
    const groups = every.map((g) => ({ ...g, rows: g.rows.filter((s) => vix.has(viewSel, s)) })).filter((g) => g.rows.length);
    const hiddenRows = every.reduce((n, g) => n + g.rows.length, 0) - groups.reduce((n, g) => n + g.rows.length, 0);
    // A spawn with no session yet that shows a dialog (the folder-trust
    // question): only its own screen can answer it.
    const named = new Set(ptys.filter((p) => !p.key.startsWith("pid-")).map((p) => p._dev + "\t" + p.pid));
    const spawns = ptys.filter((p) => p.key.startsWith("pid-") && p.prompt && !named.has(p._dev + "\t" + p.pid) && vix.has(viewSel, p));
    const out = [];
    let n = 0;
    for (const g of groups) {
      n += g.rows.length;
      const o = g.orch;
      const key = o ? "o:" + o.session_id : "p:" + g.project;
      const color = g.project ? projectColorOf(g.project, g.rows.find((s) => s.project === g.project)?.project_color || o?.project_color) : "";
      const label = o ? `${sref(o, o._dev)} ${sessionTitle(o)}`.trim() : g.project || T("そのほか");
      out.push(memoNode(heads, key, JSON.stringify([label, o?.role, g.project, color, g.rows.length]), () => h("h2", { class: "inbox-head" },
        o ? roleChip(o) : null,
        o ? h("a", { href: `#/d/${o._dev}/s/${encodeURIComponent(o.session_id)}`, class: "grow" }, label) : h("span", { class: "grow" }, label),
        o && g.project ? h("span", { class: "chip proj", style: `--proj:${color};--ink:${inkOn(color)}` }, g.project) : null,
        h("span", { class: "count" }, g.rows.length))));
      for (const s of g.rows) out.push(cards.slot({ s, multi }));
    }
    if (spawns.length) {
      n += spawns.length;
      out.push(memoNode(heads, "spawns", String(spawns.length), () => h("h2", { class: "inbox-head" }, h("span", { class: "grow" }, T("起動中（未登録）")), h("span", { class: "count" }, spawns.length))));
      for (const p of spawns) out.push(cards.slot({ pty: p, multi }));
    }
    const left = cards.done();
    if (left) out.push(memoNode(heads, "more", String(left), () => cards.more(left, () => tick().catch(() => {}))));
    if (!n) out.push(memoNode(heads, "empty", viewSel, () => h("div", { class: "empty" }, viewNarrows() ? T("この View で待っているセッションはありません") : T("あなたを待っているセッションはありません"))));
    if (hiddenRows) out.push(memoNode(heads, "hidden", String(hiddenRows), () => h("div", { class: "row view-elsewhere" },
      h("span", { class: "grow" }, T("ほかの View に {0} 件", hiddenRows)), h("button", { type: "button", class: "btn small", onclick: viewDialog }, T("見る")))));
    sweepNodes(heads);
    total.textContent = n ? String(n) : "";
    placeNodes(body, out);
  };
  onView(tick);
  every(3000, tick);
}

// briefDialog shows what a session was asked to do — the brief ccdash kept
// when it started it (the caller's own text, then the operator's notes
// ccdash appended: own_len / notes) — and the messages other sessions sent
// it through tell_session, with who sent them.
const BRIEF_NOTE = { common: T("共通の注意"), project: T("プロジェクトの注意") };
function briefParts(b) {
  const text = b.text || "";
  if (!b.own_len || !(b.notes || []).length) return { own: text, notes: "" };
  // own_len counts bytes of the UTF-8 text.
  const bytes = enc.encode(text);
  if (b.own_len >= bytes.length) return { own: text, notes: "" };
  const dec = new TextDecoder();
  return { own: dec.decode(bytes.slice(0, b.own_len)).replace(/\s+$/, ""), notes: dec.decode(bytes.slice(b.own_len)).trim() };
}
// loadBrief: { briefs, messages } of a session, or null when there is
// nothing to show (none kept, or a collector from before briefs).
async function loadBrief(id, sid) {
  const r = await dev(id).get(`/api/sessions/${encodeURIComponent(sid)}/brief?messages=1`).catch(() => null);
  const briefs = Array.isArray(r) ? r : r?.briefs || [];
  const messages = Array.isArray(r) ? [] : r?.messages || [];
  return briefs.length || messages.length ? { briefs, messages } : null;
}
function briefDialog(s, id, data) {
  const when = (t) => (t && new Date(t).getFullYear() > 2000 ? new Date(t).toLocaleString() : "");
  dialog((body) => {
    body.append(h("h1", {}, T("依頼")),
      h("p", { class: "muted small" }, (s.num ? sref(s, id) + " " : "") + sessionTitle(s)));
    for (const b of data.briefs) {
      const { own, notes } = briefParts(b);
      body.append(h("div", { class: "brief-item" },
        h("div", { class: "muted small" }, [when(b.created_at), b.project || "", b.cwd || ""].filter(Boolean).join(" · ")),
        h("pre", { class: "brief-text" }, own),
        notes ? h("details", { class: "brief-notes" },
          h("summary", {}, T("ccdash が付けた注意（{0}）", (b.notes || []).map((n) => BRIEF_NOTE[n] || n).join("・"))),
          h("pre", { class: "brief-text" }, notes)) : null));
    }
    if (data.messages.length) {
      body.append(h("h2", {}, T("受け取った伝言 {0}", data.messages.length)));
      for (const m of data.messages) {
        const from = [m.from_ref, m.from_host].filter(Boolean).join(" · ") || T("不明なセッション");
        const state = when(m.delivered_at) ? T("{0} に届いた", when(m.delivered_at)) : T("まだ届いていません（手すきになったら届きます）");
        body.append(h("div", { class: "brief-item" },
          h("div", { class: "muted small" }, T("{0} から", from) + " · " + when(m.created_at) + " · " + state),
          h("pre", { class: "brief-text" }, m.text)));
      }
    }
    body.append(h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

// ---- the chat view ----

// chatPage mounts a full-screen chatView for one session (or fresh spawn).
async function chatPage(id, { sid, key, orch = false }) {
  // An orchestrator's chat (or any session with children) gets the
  // 子セッション pane; its toggle sits in the chat's bar.
  const kids = sid ? kidsPane(id, sid, cleanup, { noGlobal: orch }) : null;
  const v = chatView(id, { sid, key, orch, headerExtra: [kids?.button, sid ? orchEffortChip(id, sid) : null] });
  mainMount.append(v.el);
  cleanup.push(v.destroy);
}

// sharedGet memoizes a device GET for a moment, so several views of one
// device (the grid's tiles, the chat) polling together cost one request.
const sharedGets = new Map(); // "id path" → { at, p }
function sharedGet(id, path, ttl = 1200) {
  const k = id + " " + path, hit = sharedGets.get(k);
  if (hit && Date.now() - hit.at < ttl) return hit.p;
  const p = dev(id).get(path);
  sharedGets.set(k, { at: Date.now(), p });
  p.catch(() => sharedGets.delete(k));
  return p;
}

// chatView is the one session UI: the chat page shows it full screen, and
// each grid tile is the same view in compact mode (opts.compact) — so the
// grid can do everything the chat can (choice / permission cards, questions,
// approvals, subagents, images, voice, / completion, quick commands, !
// commands, stop) instead of keeping a second, thinner implementation.
// Returns { el, destroy, scrollBottom }; destroy stops its polling.
//
// decisionOnly is the same view cut down to what the operator has to
// answer (a 判断待ち card: the 子セッション pane, #/inbox): the pending
// approvals, the pending question / screen prompt, the "! command" buttons
// of the latest reply, and — for a declared answer / action — that reply's
// end and the input box. Everything still goes straight to this session
// through the routes the chat uses; like a grid tile it becomes "seen" only
// once engaged (clicked / focused), never by being listed.
// headerExtra: nodes the page adds to the full chat's bar.
function chatView(id, { sid, key, compact = false, decisionOnly = false, deviceName: devName = "", headerExtra = null, orch = false }) {
  const tile = compact || decisionOnly; // one of many on screen
  const bucket = [];
  // Answering from here is reading it: what is typed or decided in this
  // chat (a 子セッション card included, which otherwise needs a click and
  // a dwell, and often leaves before the dwell is over) marks it seen.
  const d0 = dev(id);
  const seenNow = () => {
    if (!sid) return;
    d0.post(`/api/sessions/${encodeURIComponent(sid)}/seen`, {}).catch(() => {});
    if (session) { session.unseen = false; if (session.attention === "done") session.attention = ""; }
  };
  const d = { ...d0, post: async (p, json) => {
    const r = await d0.post(p, json);
    // A resume with a prompt (送信で再開) is an answer too.
    if (ANSWER_PATH.test(p) || (p === "/pty/start" && json?.resumeId && json.resumeId === sid)) seenNow();
    return r;
  } };
  let name = devName;
  let session = null, ptyKey = key || null, hosted = false, info = null;
  let lastStat = "", items = [], pendingSends = [];
  let lookingSince = 0;
  // History window: the poll reads only the last TAIL bytes and splices
  // them onto what's loaded (by entry uuid), so "older history" loaded
  // once stays without re-downloading megabytes on every update.
  const TAIL = tile ? 98304 : 393216; // a tile shows less; "older history" still loads more
  let entries = [], hasOlder = false, loadedBytes = 0, loadingOlder = false;
  // Why the log is empty: not read yet, the read failed, or there is
  // nothing (loaded: the collector answered about the transcript).
  let loaded = false, loadErr = "";
  const tailURL = (bytes) => `/api/sessions/${encodeURIComponent(sid)}/transcript?mode=tail&bytes=${bytes}`;
  // Outside senders' inputs (markSenders). fresh: the transcript was just
  // re-read; otherwise only while one is still unmatched. True when a
  // prompt got its sender.
  let senderInputs = [], sendersPending = false, sendersOld = false;
  const loadSenders = async (fresh) => {
    if (sendersOld || !sid) return false;
    if (fresh || sendersPending) {
      try { senderInputs = (await d.get(`/api/sessions/${encodeURIComponent(sid)}/inputs`)) || []; }
      catch (e) { if (e.status === 403 || e.status === 404) sendersOld = true; return false; }
    }
    const before = items.filter((x) => x.src).length;
    sendersPending = markSenders(items, senderInputs);
    return items.filter((x) => x.src).length !== before;
  };
  const splice = (fresh) => {
    const firstID = fresh.find((e) => e.uuid)?.uuid;
    const at = firstID ? entries.findIndex((e) => e.uuid === firstID) : -1;
    if (entries.length && at >= 0) {
      entries = entries.slice(0, at).concat(fresh);
      return true;
    }
    return false;
  };

  const titleEl = h("span", { class: "grow title sess-title" }, T("読み込み中…"));
  const statusEl = h("span", { class: "chip" });
  const freshEl = h("span", { hidden: true });
  const waitEl = h("span", { hidden: true });
  const roleEl = h("span", { hidden: true });
  const termBtn = h("a", { class: "btn small bar-more", href: "#" }, T("ターミナル"));
  const endBtn = h("button", { class: "btn small danger bar-more", hidden: true, title: T("claude を終了してアーカイブする"), onclick: async () => {
    if (!confirm(END_CONFIRM)) return;
    try { toast(await endAndArchive(d, ptyKey, sid)); } catch (e) { toast(e.message); }
  } }, T("終了"));
  const restartBtn = h("button", { class: "btn small bar-more", hidden: true, title: T("claude を終了して --resume で起動し直す"), onclick: async () => {
    if (!confirm(T("このセッションの claude を再起動しますか？（終了して claude --resume で起動し直します。応答中の内容は中断されます）"))) return;
    restartBtn.disabled = true;
    try { await d.post(`/pty/${encodeURIComponent(ptyKey)}/restart`, {}); toast(T("再起動しました")); }
    catch (e) { toast(e.message); }
    finally { restartBtn.disabled = false; setTimeout(poll, 800); }
  } }, T("再起動"));
  let allGroups = [];
  const diffBtn = h("a", { class: "btn small bar-more", hidden: true, title: T("変更の差分を見てコメントする") }, T("差分"));
  // The file pane (0012): this button opens the session's tree; open_file
  // calls — this session's own (target self) and its children's (target
  // parent, on any host) — open the file they name (checkViews).
  const paneOwner = {};
  const openFiles = (path, o = {}) => {
    if (!sid && !o.sid) return;
    openFilePane(o.dev || id, o.sid || sid, { path, dir: o.dir, line: o.line, heading: o.heading, from: o.from, owner: paneOwner,
      insert: (o.dev || id) === id && (o.sid || sid) === sid ? insertPath : null });
  };
  const insertPath = (p) => {
    const at = input.selectionStart ?? input.value.length, end = input.selectionEnd ?? at;
    const pre = at > 0 && !/\s$/.test(input.value.slice(0, at)) ? " " : "";
    input.setRangeText(pre + p + " ", at, end, "end");
    input.dispatchEvent(new Event("input", { bubbles: true }));
    input.focus();
  };
  const filesBtn = tile ? null : h("button", { class: "btn small bar-more", type: "button", hidden: true, title: T("このセッションのファイルを横に表示"), onclick: () => openFiles("") },
    icon("folder"), h("span", { class: "hide-sm" }, T("ファイル")));
  bucket.push(() => { if (filePaneCur?.owner === paneOwner) filePaneCur.close(); });
  let lastUsage = null;
  // The session's details and settings (title, color, project, …). On the
  // chat page a click anywhere on the bar's free space opens it too, and it
  // lists what the bar hides when narrow.
  const barMore = () => [filesBtn, diffBtn, termBtn, restartBtn, endBtn, ...[headerExtra].flat()].filter((b) => b?.classList?.contains("bar-more") && !b.hidden);
  const menuActions = (close) => barMore().map((b) => h("button", { type: "button", class: "btn" + (b.classList.contains("danger") ? " danger" : ""), title: b.title || "",
    onclick: () => { close(); b.click(); } }, b.textContent.trim() || b.title));
  const openMenu = () => session ? sessionMenu(id, session, allGroups, poll, compact || decisionOnly ? null : menuActions) : toast(T("まだセッションが登録されていません"));
  const menuBtn = h("button", { class: "btn small" + (compact ? "" : " icon"), title: T("セッションの詳細と設定"), onclick: openMenu, "aria-label": T("セッションの詳細と設定") }, icon("settings"));
  const chatHref = () => sid ? `#/d/${id}/s/${encodeURIComponent(sid)}` : `#/d/${id}/p/${encodeURIComponent(ptyKey)}`;
  const stopTop = h("button", { class: "btn small" + (compact ? " icon" : ""), type: "button", title: T("Esc を送って作業を中断"), "aria-label": T("中断"), hidden: true, onclick: () => keys("\x1b") }, icon("stop"), compact ? null : T("中断"));
  // Tile: maximise / restore (double-click the title does the same).
  const maxBtn = compact ? h("button", { class: "btn small icon tile-maxbtn", type: "button", title: T("大きく表示 / 戻す"), "aria-label": T("大きく表示 / 戻す"),
    onclick: () => root.dispatchEvent(new CustomEvent("tile-max", { bubbles: true })) }, icon("expand")) : null;
  let root;
  // A decision card: why it waits, and the way into its chat.
  const reasonEl = h("div", { class: "dec-reason", hidden: true });
  const openChat = h("a", { class: "btn small icon", href: "#", title: T("チャットを開く"), "aria-label": T("チャットを開く"), onclick: (e) => { e.preventDefault(); location.hash = chatHref(); } }, icon("open"));
  const bar = decisionOnly
    ? h("div", { class: "term-bar dec-head" }, devName ? h("span", { class: "chip dev" }, devName) : null, titleEl, roleEl, statusEl, openChat)
    : compact
    ? h("div", { class: "term-bar tile-head" },
      h("span", { class: "chip dev" }, devName), titleEl, roleEl, freshEl, waitEl, statusEl, stopTop,
      h("a", { class: "btn small icon", href: "#", title: T("チャット画面で開く"), "aria-label": T("チャット画面で開く"), onclick: (e) => { e.preventDefault(); location.hash = chatHref(); } }, icon("open")),
      maxBtn, menuBtn,
      h("button", { class: "btn small icon tile-close", type: "button", title: T("グリッドから外す"), "aria-label": T("グリッドから外す"), onclick: () => root.dispatchEvent(new CustomEvent("tile-close", { bubbles: true })) }, icon("x")))
    : h("div", { class: "term-bar chat-head", title: T("クリックでセッションの詳細と設定") },
      h("a", { class: "btn small icon", href: listHash, "aria-label": T("戻る"), title: T("戻る"), onclick: (e) => { e.preventDefault(); goBack(); } }, icon("back")), titleEl,
      h("span", { class: "bar-chips" }, roleEl, freshEl, waitEl, statusEl), headerExtra, filesBtn, diffBtn, termBtn, restartBtn, endBtn, menuBtn);
  // The chat page's bar: its free space (the title, the chips) opens the menu.
  if (!compact && !decisionOnly) bar.addEventListener("click", (e) => {
    if (e.target.closest("a, button, input, select, textarea")) return;
    openMenu();
  });
  if (compact) titleEl.addEventListener("dblclick", () => root.dispatchEvent(new CustomEvent("tile-max", { bubbles: true })));
  const log = h("div", { class: "chat-log" }, h("div", { class: "empty" }, T("読み込み中…")));
  const scroller = h("div", { class: "chat" }, log);
  const approvalsEl = h("div", { class: "chat-dock" });
  const loginEl = h("div", { class: "chat-dock", hidden: true });
  let loginSig = "";
  // Subagents: a bar under the header when the session has any; the list
  // opens below it.
  let agents = [], agentsOpen = false, agentTick = 0;
  const agentList = h("div", { class: "agent-list", hidden: true });
  const agentBar = h("button", { class: "agent-bar", hidden: true, onclick: () => { agentsOpen = !agentsOpen; paintAgents(); } });
  const openThisAgent = (a) => openAgent(id, sid, a);
  const paintAgents = () => {
    const running = agents.filter((a) => a.status === "running").length;
    agentBar.hidden = !agents.length;
    agentBar.classList.toggle("busy", running > 0);
    agentBar.replaceChildren(h("span", { class: "agent-dot" + (running ? " spin" : "") }),
      running ? T("サブエージェント {0} 件実行中", running) : T("サブエージェント {0} 件", agents.length),
      h("span", { class: "muted small" }, running && agents.length > running ? T("（全 {0} 件）", agents.length) : ""),
      h("span", { class: "grow" }), icon(agentsOpen ? "up" : "down"));
    agentList.hidden = !agentsOpen || !agents.length;
    if (!agentList.hidden) agentList.replaceChildren(...agents.map((a) => agentRow(a, openThisAgent)));
  };
  const promptEl = h("div", { class: "chat-dock" });
  const input = h("textarea", { rows: 1, placeholder: T("メッセージ"), enterkeyhint: "send", title: T("Enter で送信 / Shift+Enter で改行") });
  const sendBtn = h("button", { class: "btn primary" }, T("送信"));
  const stopBtn = h("button", { class: "btn", hidden: true, title: T("Esc を送って作業を中断"), onclick: () => keys("\x1b") }, T("中断"));
  // Attachments: picked, pasted or dropped; images shown as thumbnails,
  // other files (PDF, text, …) as a name card, until sent. Claude Code
  // turns a pasted image path into [Image #N] and Reads any other path.
  let attachments = []; // { blob, url, name, image }
  const thumbs = h("div", { class: "thumbs" });
  const fileInput = h("input", { type: "file", multiple: true, hidden: true });
  const attachBtn = h("button", { type: "button", class: "btn attach", title: T("ファイルを添付（画像・PDF など）"), "aria-label": T("ファイルを添付"), onclick: () => fileInput.click() }, icon("clip"));
  const renderThumbs = () => {
    thumbs.replaceChildren(...attachments.map((a, i) => h("div", { class: "thumb" + (a.image ? "" : " file"), title: a.name },
      a.image ? h("img", { src: a.url, alt: "" }) : [icon("file"), h("span", { class: "thumb-name" }, a.name)],
      h("button", { type: "button", title: T("外す"), onclick: () => { if (a.url) URL.revokeObjectURL(a.url); attachments.splice(i, 1); renderThumbs(); }, "aria-label": T("外す") }, icon("x")))));
  };
  const addFiles = async (files) => {
    for (const f of files) {
      if (f.size > 20 * 1024 * 1024 && !f.type.startsWith("image/")) { toast(T("{0} は大きすぎます（20 MB まで）", f.name)); continue; }
      if (!f.type.startsWith("image/") || f.type === "image/svg+xml") { attachments.push({ blob: f, name: f.name || "file", image: false }); continue; }
      try {
        const blob = await prepareImage(f);
        attachments.push({ blob, url: URL.createObjectURL(blob), name: f.name || "image", image: true });
      } catch (e) { toast(T("画像を読み込めませんでした: ") + e.message); }
    }
    renderThumbs();
  };
  fileInput.addEventListener("change", () => { addFiles([...fileInput.files]); fileInput.value = ""; });
  input.addEventListener("paste", (e) => {
    const files = [...(e.clipboardData?.files || [])];
    if (files.length) { e.preventDefault(); addFiles(files); }
  });
  bucket.push(() => attachments.forEach((a) => a.url && URL.revokeObjectURL(a.url)));
  // Voice input (Web Speech API): dictation is appended to the message.
  const micBtn = speechSupported() ? h("button", { type: "button", class: "btn attach mic", title: T("音声入力"), "aria-label": T("音声入力") }, icon("mic")) : null;
  micBtn?.addEventListener("click", () => toggleDictation(micBtn, input, autosize));
  bucket.push(() => stopDictation());
  // "/" completion: the slash commands and skills this session can run
  // (its own transcript's list, plus the device's) for the "/word" at the
  // caret — at the start of the message or after a space anywhere in it.
  // The "/" button types a "/" at the caret (handy on a phone). ↑↓ move,
  // Enter / Tab pick, Esc closes until the word changes.
  const slashBox = h("div", { class: "slash-box", hidden: true });
  let slashList = null, slashHits = [], slashSel = 0, slashTok = null, slashShut = -1;
  const slashToken = () => {
    const at = input.selectionStart ?? input.value.length;
    if (at !== input.selectionEnd) return null;
    const m = input.value.slice(0, at).match(/(?:^|\s)\/([^\s/]*)$/);
    return m ? { start: at - m[1].length - 1, end: at, q: m[1].toLowerCase() } : null;
  };
  const paintSlash = () => {
    slashBox.hidden = !slashHits.length;
    slashBox.replaceChildren(...slashHits.map((k, i) => h("div", { class: i === slashSel ? "sel" : null, onmousedown: (e) => e.preventDefault(), onclick: () => pickSlash(k) },
      h("b", {}, "/" + k.name), k.description ? h("span", { class: "muted small" }, " " + k.description) : null)));
    slashBox.querySelector(".sel")?.scrollIntoView({ block: "nearest" });
  };
  const showSlash = async () => {
    const tok = slashToken();
    if (!tok || tok.start === slashShut) { slashTok = null; slashHits = []; slashBox.hidden = true; return; }
    slashShut = -1;
    if (!slashList && isCodex(session)) slashList = CODEX_SLASH; // its own commands; Claude Code's skills aren't its
    if (!slashList) {
      const q = new URLSearchParams({ dir: session?.cwd || "" });
      if (sid) q.set("session", sid);
      const skills = (await d.get(`/hub/skills?${q}`).catch(() => [])) || [];
      slashList = [...BUILTIN_SLASH, ...skills.filter((k) => !BUILTIN_SLASH.some((b) => b.name === k.name)).map((k) => ({ name: k.name, description: k.description }))];
    }
    const now = slashToken(); // the caret may have moved while loading
    if (!now) { slashBox.hidden = true; return; }
    if (slashTok?.q !== now.q) slashSel = 0;
    slashTok = now;
    slashHits = filterSkills(slashList, now.q).slice(0, now.q ? 30 : 80);
    paintSlash();
  };
  const closeSlash = () => { if (slashTok) slashShut = slashTok.start; slashTok = null; slashHits = []; slashBox.hidden = true; };
  const pickSlash = (k) => {
    const tok = slashTok || slashToken();
    slashTok = null; slashHits = []; slashBox.hidden = true;
    if (!tok) return;
    const v = input.value;
    // /model alone opens the portal's own menu instead of Claude Code's picker.
    if (k.name === "model" && !v.slice(0, tok.start).trim() && !v.slice(tok.end).trim()) { input.value = ""; keepDraft(); autosize(); return openModelMenu(); }
    const after = v.slice(tok.end).replace(/^\S*/, ""); // the rest of the word being replaced
    const ins = "/" + k.name + (after.startsWith(" ") ? "" : " ");
    input.value = v.slice(0, tok.start) + ins + after;
    const at = tok.start + ins.length + (after.startsWith(" ") ? 1 : 0);
    autosize();
    keepDraft();
    input.focus();
    input.setSelectionRange(at, at);
  };
  const slashBtn = h("button", { type: "button", class: "btn attach slash", title: T("スラッシュコマンド・スキル（文中にも入れられます）"), "aria-label": T("スラッシュコマンド・スキル"), onmousedown: (e) => e.preventDefault(), onclick: () => {
    if (!slashBox.hidden) { closeSlash(); return; }
    const v = input.value;
    const at = input.selectionStart ?? v.length, end = input.selectionEnd ?? at;
    const pre = at > 0 && !/\s/.test(v[at - 1]) ? " " : "";
    input.value = v.slice(0, at) + pre + "/" + v.slice(end);
    const c = at + pre.length + 1;
    input.focus();
    input.setSelectionRange(c, c);
    autosize();
    keepDraft();
    showSlash();
  } }, "/");
  input.addEventListener("input", showSlash);
  input.addEventListener("click", showSlash);
  input.addEventListener("blur", () => setTimeout(() => { if (document.activeElement !== input) { slashBox.hidden = true; slashTok = null; slashHits = []; } }, 150));
  input.addEventListener("keydown", (e) => {
    if (slashBox.hidden || !slashHits.length || e.isComposing || e.keyCode === 229) return;
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closeSlash(); }
    else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      slashSel = (slashSel + (e.key === "ArrowDown" ? 1 : -1) + slashHits.length) % slashHits.length;
      paintSlash();
    } else if ((e.key === "Enter" && !e.shiftKey) || e.key === "Tab") {
      e.preventDefault();
      e.stopImmediatePropagation();
      pickSlash(slashHits[slashSel]);
    }
  });
  input.addEventListener("keyup", (e) => { if (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "Home" || e.key === "End") showSlash(); });
  // Quick commands: one tap sends a saved prompt.
  const quickRow = h("div", { class: "quick-row" });
  const sendQuick = (text) => { input.value = text; autosize(); composer.requestSubmit(); };
  const paintQuick = (cmds) => quickRow.replaceChildren(
    ...cmds.map((c) => h("button", { type: "button", class: "chip quick", title: c, onclick: () => sendQuick(c) }, c.length > 18 ? c.slice(0, 18) + "…" : c)),
    h("button", { type: "button", class: "chip quick edit", title: T("クイックコマンドを編集"), "aria-label": T("クイックコマンドを編集"), onclick: () => editQuick(paintQuick) }, icon("edit")));
  if (!decisionOnly) api("/api/quick").then(paintQuick).catch(() => {});
  const composer = h("form", { class: "composer" }, attachBtn, micBtn, slashBtn, h("div", { class: "grow col" }, thumbs, slashBox, input), fileInput, h("div", { class: "row" }, stopBtn, sendBtn));
  for (const ev of ["dragover", "drop"]) {
    scroller.addEventListener(ev, (e) => {
      if (![...(e.dataTransfer?.types || [])].includes("Files")) return;
      e.preventDefault();
      if (ev === "drop") addFiles([...e.dataTransfer.files]);
    });
  }
  // Right of the shortcuts: the status Claude Code itself reports (relayed
  // by ccdash's statusLine hook: model, context window, cost, lines, time,
  // rate limits), or — when none arrived lately — model · context · cost
  // from the transcript. Tap for the token / cost breakdown.
  const statusLine = h("div", { class: "chat-status", hidden: true, role: "button", tabindex: "0", title: T("トークンと API 換算コストの内訳"), onclick: () => lastUsage && usageDialog(lastUsage, T("このセッションの使用量")) });
  statusLine.addEventListener("keydown", (e) => { if ((e.key === "Enter" || e.key === " ") && e.target === statusLine) { e.preventDefault(); statusLine.click(); } });
  // The model name opens the model menu, which types `/model <arg>`.
  async function openModelMenu() {
    const codex = isCodex(session) ? await codexModels(id) : null;
    const fresh = liveSt?.data;
    const current = fresh?.model?.display_name || fresh?.model?.id || (lastUsage?.model ? modelName(lastUsage.model) : "");
    modelMenu(current, async (arg) => {
      if (!hosted || !ptyKey) return toast(T("このセッションは ccdash 上で動いていないため切り替えできません"), 4000);
      if (promptEl.childElementCount) return toast(isCodex(session) ? T("Codex が選択を待っています。先に上のカードで回答してください") : T("Claude が選択を待っています。先に上のカードで回答してください"), 4000);
      if (isCodex(session) && session.status === "active") return toast(T("作業が終わってから切り替えてください"), 4000);
      haptic();
      try {
        await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { text: "/model " + arg, submit: true });
        toast(T("/model {0} を送りました", arg));
        statusSig = "";
        setTimeout(poll, 800);
      } catch (e) { toast(e.message); }
    }, codex);
  }
  let liveSt = null, statusSig = "";
  const paintStatus = () => {
    const fresh = liveSt && Date.now() - new Date(liveSt.at) < 15 * 60000 ? liveSt.data : null;
    const sig = (hosted ? "h" : "") + (fresh ? "s:" + JSON.stringify([fresh.model, fresh.context_window, fresh.cost, fresh.rate_limits])
      : lastUsage ? "u:" + JSON.stringify([lastUsage.model, lastUsage.context, lastUsage.total?.cost]) : "");
    if (sig === statusSig) return;
    statusSig = sig;
    statusLine.hidden = !fresh && !lastUsage;
    const onModel = hosted ? openModelMenu : null;
    statusLine.replaceChildren(...(fresh ? liveStatusParts(fresh, onModel) : lastUsage ? statusParts(lastUsage, onModel) : []));
  };
  root = h("div", { class: decisionOnly ? "chat-wrap decision" : compact ? "tile chat-wrap compact" : "chat-wrap" }, bar, decisionOnly ? reasonEl : null, agentBar, agentList, scroller,
    h("div", { class: "chat-bottom" }, loginEl, approvalsEl, promptEl, h("div", { class: "quick-bar" }, quickRow, statusLine), composer),
    compact ? h("div", { class: "tile-resize", title: T("ドラッグで大きさを変更") }) : null);

  const autosize = () => { input.style.height = "auto"; input.style.height = Math.min(input.scrollHeight, 200) + "px"; };
  input.addEventListener("input", autosize);
  // The draft follows the session: a fresh spawn's PTY key until the
  // session ID is known (keepDraft moves it over then).
  let draftRef = sid || ptyKey;
  const keepDraft = () => {
    const ref = sid || ptyKey;
    if (ref !== draftRef) { saveDraft(id, draftRef, ""); draftRef = ref; }
    saveDraft(id, draftRef, input.value);
  };
  input.value = loadDraft(id, draftRef);
  if (input.value) requestAnimationFrame(autosize);
  input.addEventListener("input", keepDraft);
  bucket.push(keepDraft); // also catches text set by the quick buttons / slash picker
  // On a touch screen, typing into a tile maximises it: the on-screen
  // keyboard would otherwise cover most of a small tile.
  // engaged / lookingSince gate MarkSeen (see poll).
  if (tile) {
    root.addEventListener("pointerdown", () => { engagedTile = root; });
    root.addEventListener("focusin", () => { engagedTile = root; });
  }
  if (compact) input.addEventListener("focus", () => {
    if (matchMedia("(pointer: coarse)").matches) root.dispatchEvent(new CustomEvent("tile-max", { bubbles: true, detail: { on: true } }));
  });
  input.addEventListener("keydown", (e) => {
    const mobile = matchMedia("(pointer: coarse)").matches;
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing && e.keyCode !== 229 && !mobile) {
      e.preventDefault();
      composer.requestSubmit();
    }
  });

  const atBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 80;
  // Drives Claude Code's AskUserQuestion dialog from the portal's choices,
  // mirroring the keys a person would press: a digit picks a single-select
  // option (and advances), toggles a multi-select one (→ advances); "Type
  // something" is the option after the last, then the text and Enter. With
  // several questions a review step follows; its "1" submits.
  const askCtx = {
    askCards: new Map(),
    agentFor: (toolUseId) => agents.find((a) => a.toolUseId === toolUseId),
    openAgent: (a) => openAgent(id, sid, a),
    hosted: () => hosted,
    fileURL: (path) => sid ? `/api/d/${id}/hub/file?session=${encodeURIComponent(sid)}&path=${encodeURIComponent(path)}` : null,
    openFile: tile ? null : (path, o) => openFiles(path, o),
    askRefs: (refs, answer) => { if (sid) askRefs(id, sid, refs, answer); },
    runBang: (cmd) => {
      if (!hosted || !ptyKey) return toast(T("このセッションは ccdash 上で動いていないため実行できません"), 4000);
      if (promptEl.childElementCount) return toast(T("Claude が選択を待っています。先に上のカードで回答してください"), 4000);
      confirmBang(cmd, async (c) => {
        // "!" typed into claude's empty input switches it to bash mode;
        // the command follows as plain text, then Enter.
        await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { keys: "!" });
        await new Promise((r) => setTimeout(r, 250));
        await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { text: c, submit: true });
        pendingSends.push({ text: "! " + c, match: c, at: Date.now() });
        render(true);
        setTimeout(poll, 600);
      });
    },
    answer: async (qs, state) => {
      if (!hosted) throw new Error(T("ccdash 上で動いていないため回答できません"));
      const pause = (ms) => new Promise((r) => setTimeout(r, ms));
      if (await releaseDialogHold(d, sid, "AskUserQuestion")) await pause(700);
      const send = async (body) => { await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, body); await pause(300); };
      for (let qi = 0; qi < qs.length; qi++) {
        const q = qs[qi], st = state[qi], n = (q.options || []).length;
        if (!q.multiSelect) {
          if (st.other.trim()) {
            await send({ keys: String(n + 1) });
            await send({ text: st.other.trim(), paste: true });
            await send({ keys: "\r" });
          } else {
            await send({ keys: String([...st.picks][0] + 1) });
          }
        } else {
          for (const i of [...st.picks].sort()) await send({ keys: String(i + 1) });
          await send({ keys: "\x1b[C" });
        }
      }
      await pause(700);
      const scr = await d.get(`/pty/${encodeURIComponent(ptyKey)}/text`).catch(() => null);
      if (scr && scr.rows.some((r) => /Submit answers/.test(r))) await send({ keys: "1" });
      setTimeout(poll, 800);
    },
  };

  async function loadOlder() {
    if (loadingOlder || !sid) return;
    loadingOlder = true;
    render(false);
    try {
      const stat = await d.get(`/api/sessions/${encodeURIComponent(sid)}/transcript?mode=stat`);
      const want = loadedBytes * 4;
      const full = want >= stat.size;
      const t = await d.get(full ? `/api/sessions/${encodeURIComponent(sid)}/transcript?mode=full` : tailURL(want));
      const fromBottom = scroller.scrollHeight - scroller.scrollTop;
      entries = decodeEntries(t.data);
      loadedBytes = full ? stat.size : want;
      hasOlder = !full && !t.whole;
      items = parseTranscript(entries);
      markSenders(items, senderInputs);
      loadingOlder = false;
      render(false);
      scroller.scrollTop = scroller.scrollHeight - fromBottom;
    } catch (e) {
      loadingOlder = false;
      toast(e.message);
      render(false);
    }
  }

  // backfill widens a window that shows nothing until it does. A collector
  // older than v1.9.0 sends the plain end of the file, which one screenshot
  // (or Claude Code's own records of it) can fill on its own.
  async function backfill(size) {
    while (!items.length && hasOlder) {
      const want = loadedBytes * 4, full = want >= size;
      const t = await d.get(full ? `/api/sessions/${encodeURIComponent(sid)}/transcript?mode=full` : tailURL(want));
      entries = decodeEntries(t.data);
      loadedBytes = full ? size : want;
      hasOlder = !full && !t.whole;
      items = parseTranscript(entries);
    }
  }

  // render runs on every poll, so it must not rebuild what didn't change:
  // a rebuilt node closes the <details> the operator opened, drops the
  // focus / IME composition of an input in it and jumps the scroll. Nodes
  // are kept by a signature of what they show and reused while it holds;
  // a tool card rebuilt for its result keeps the open state it had.
  // decisionNodes: what a decision card shows of the transcript — the
  // pending question, and the latest reply when the session declared that
  // it waits for an answer / action or when that reply offers "! command"
  // buttons (a reply the operator has since answered is not the latest).
  const decisionNodes = (keep) => {
    const out = [];
    for (const it of items) if (it.kind === "tool" && it.name === "AskUserQuestion" && it.result == null) out.push(renderItem(it, askCtx));
    const lastTalk = items.filter((x) => x.kind === "assistant" || x.kind === "user").pop();
    if (lastTalk?.kind === "assistant") {
      const declared = !!WAIT_LABEL_NEEDS[session?.wait];
      out.push(keep("r" + (declared ? "d" : "b") + sigOf(lastTalk), () => {
        const el = renderItem(lastTalk, askCtx);
        if (!el || (!declared && !el.querySelector(".bang-btn"))) return null;
        const box = h("div", { class: "dec-reply" }, el);
        requestAnimationFrame(() => (box.scrollTop = box.scrollHeight)); // its end is what asks
        return box;
      }));
    }
    return out.filter(Boolean);
  };
  let shown = new Map(); // signature → nodes drawn by the last render
  // item → JSON (items are only mutated inside parseTranscript, and by
  // markSenders — which resets this when it marks a drawn item).
  let sigs = new WeakMap();
  const sigsReset = () => { sigs = new WeakMap(); };
  const toolOpen = new Map(); // tool_use id → open, as the operator left it
  log.addEventListener("toggle", (e) => {
    const k = e.target.dataset?.tool;
    if (k) toolOpen.set(k, e.target.open);
  }, true);
  const sigOf = (it) => {
    let s = sigs.get(it);
    if (s == null) { s = JSON.stringify(it); sigs.set(it, s); }
    // A subagent's record button appears once its files are found.
    if ((it.name === "Agent" || it.name === "Task") && askCtx.agentFor(it.id)) return s + "\0agent";
    // A reply's file links need the cwd, which may arrive after the first draw.
    return it.kind === "assistant" ? s + "\0" + (session?.cwd || "") : s;
  };
  const render = (stick) => {
    if (deferWhileSelecting(log, () => render(atBottom()))) return;
    const next = new Map();
    const keep = (sig, build) => {
      const node = shown.get(sig)?.shift() || build();
      if (!node) return null;
      if (!next.has(sig)) next.set(sig, []);
      next.get(sig).push(node);
      return node;
    };
    let prevAt = 0;
    const nodes = decisionOnly ? decisionNodes(keep) : items.flatMap((it) => {
      // A new day, or a long pause, gets a divider; messages their time.
      const div = chatDivider(prevAt, it.at);
      if (it.at) prevAt = it.at;
      const out = div ? [keep("d" + div + it.at, () => h("div", { class: "chat-divider", role: "separator" }, h("span", {}, div)))] : [];
      // A pending question's card is cached by askCard itself (its picks
      // and typed text live in it); renderItem refreshes its button.
      if (it.kind === "tool" && it.name === "AskUserQuestion" && it.result == null) return [...out, renderItem(it, askCtx)];
      out.push(keep("i" + sigOf(it), () => {
        const el = renderItem(it, askCtx);
        if (el?.tagName === "DETAILS" && it.kind === "tool" && it.id) {
          el.dataset.tool = it.id;
          if (toolOpen.has(it.id)) el.open = toolOpen.get(it.id);
        }
        return el;
      }));
      if (it.at && TIMED_KINDS.has(it.kind)) out.push(keep("t" + sigOf(it), () => msgTime(it)));
      return out;
    }).filter(Boolean);
    if (hasOlder && nodes.length && !decisionOnly) {
      nodes.unshift(keep("o" + loadingOlder, () => h("button", { class: "btn older", disabled: loadingOlder, onclick: loadOlder },
        loadingOlder ? T("読み込み中…") : T("↑ 古い履歴を読み込む"))));
    }
    pendingSends = pendingSends.filter((p) => Date.now() - p.at < 120000);
    for (const p of pendingSends) nodes.push(keep("p" + p.at + p.text, () => h("div", { class: "bubble user pending" }, p.text)));
    if (!nodes.length && !decisionOnly) {
      const msg = ptyKey && !sid ? T("claude を起動しました。メッセージを送って始めましょう。")
        : loadErr ? T("会話を取得できませんでした（{0}）。自動でやり直しています。", loadErr)
        : !loaded ? T("読み込み中…") : T("まだメッセージがありません。");
      nodes.push(keep("e" + msg, () => h("div", { class: "empty" }, msg)));
    }
    if (session?.status === "active") {
      // Working: the dots, and the tool running right now (a long tool call
      // otherwise looks like nothing is happening).
      const last = items.filter((x) => x.kind === "tool").pop();
      const running = last && last.result == null ? T("実行中: ") + toolLabel(last) : "";
      nodes.push(keep("w" + running, () => h("div", { class: "working-line" }, h("div", { class: "typing" }, h("span"), h("span"), h("span")),
        running ? h("span", { class: "muted small mono" }, running) : null)));
    }
    shown = next;
    // Put each node in place, moving only what is out of place (moving a
    // node blurs an input inside it), then drop what is left over.
    nodes.forEach((n, i) => { if (log.children[i] !== n) log.insertBefore(n, log.children[i] || null); });
    while (log.children.length > nodes.length) log.lastElementChild.remove();
    if (stick) scroller.scrollTop = scroller.scrollHeight;
  };

  async function keys(seq) {
    if (!ptyKey || !hosted) return;
    haptic();
    try { await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { keys: seq }); } catch (e) { toast(e.message); }
    setTimeout(poll, 350);
  }

  composer.addEventListener("submit", async (e) => {
    e.preventDefault();
    const text = input.value.replace(/\s+$/, "");
    if (!text && !attachments.length) return;
    if (hosted && promptEl.childElementCount) {
      // Keystrokes would land in the dialog (or linger in claude's input
      // and merge into the next message) — answer it first.
      toast(T("Claude が選択を待っています。先に上のカードで回答するか、キャンセルしてください"), 4000);
      promptEl.scrollIntoView({ block: "nearest" });
      return;
    }
    sendBtn.disabled = true;
    haptic();
    try {
      if (attachments.length && !info?.attachEnabled) throw new Error(T("この端末は attach が OFF のためファイルを送れません"));
      const paths = [];
      for (const a of attachments) {
        const r = await fetch(`/api/d/${id}/hub/upload`, { method: "POST", credentials: "same-origin",
          headers: { "Content-Type": a.blob.type || "application/octet-stream", "X-Filename": encodeURIComponent(a.name || "") }, body: a.blob });
        if (!r.ok) throw new Error(T("{0} のアップロードに失敗: ", a.name || T("ファイル")) + ((await r.text()).trim() || r.status));
        paths.push((await r.json()).path);
      }
      if (hosted) {
        // Each path as its own paste: Claude Code turns a pasted image
        // path into an [Image #N] attachment, like drag-and-drop; any
        // other file stays a path it Reads.
        for (const p of paths) {
          await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { text: p, paste: true });
          await new Promise((res) => setTimeout(res, 350));
        }
        await d.post(`/pty/${encodeURIComponent(ptyKey)}/input`, { text: text ? (paths.length ? " " : "") + text : "", submit: true });
      } else {
        if (!info?.attachEnabled) throw new Error(T("この端末は attach が OFF のため送信できません"));
        if (session && (session.status === "active" || session.status === "idle") &&
          !confirm(T("このセッションは ccdash 管理外のターミナルで実行中のようです。ここで別インスタンスとして再開して送信しますか？"))) return;
        const prompt = [...paths, text].filter(Boolean).join(" ");
        const r = await d.post("/pty/start", {
          sessionId: sid, resumeId: sid, cwd: session?.cwd || "", cols: 120, rows: 40,
          prompt: prompt.startsWith("-") ? " " + prompt : prompt,
        });
        ptyKey = r.ptyKey;
        hosted = true;
      }
      pendingSends.push({ text: [attachments.length ? `🖼 ×${attachments.length}` : "", text].filter(Boolean).join(" "), match: text.trim(), at: Date.now() });
      attachments.forEach((a) => URL.revokeObjectURL(a.url));
      attachments = [];
      renderThumbs();
      input.value = "";
      keepDraft(); // sent: drop the draft
      autosize();
      render(true);
      setTimeout(poll, 600);
    } catch (err) { toast(err.message); }
    finally { sendBtn.disabled = false; }
  });

  // checkViews opens the newest open_file call meant for this chat that
  // this browser hasn't shown yet (and that isn't stale): the session's own
  // (target self, on its row) or a child's (target parent: children may be
  // on any host, so every third poll reads all hosts' rows — memoized).
  let viewTick = 0;
  async function checkViews() {
    const cand = [];
    if (session?.view?.target === "self") cand.push({ v: session.view, dev: id, sid });
    if (viewTick++ % 3 === 0) {
      const { sessions: all } = await allSessions();
      for (const c of all) {
        if (c.parent === sid && c.view?.target === "parent") cand.push({ v: c.view, dev: c._dev, sid: c.session_id, from: T("{0} が開きました", sref(c, c._dev) + " " + sessionTitle(c)) });
      }
    }
    if (!cand.length) return;
    let seen = {};
    try { seen = JSON.parse(localStorage.getItem(viewSeenKey) || "{}") || {}; } catch {}
    const fresh = cand.filter((c) => {
      const at = Date.parse(c.v.at || "");
      return at && Date.now() - at < VIEW_FRESH_MS && at > (seen[c.dev + "\t" + c.sid] || 0);
    }).sort((a, b) => Date.parse(b.v.at) - Date.parse(a.v.at));
    if (!fresh.length) return;
    const c = fresh[0];
    for (const x of fresh) seen[x.dev + "\t" + x.sid] = Date.parse(x.v.at);
    for (const k of Object.keys(seen)) if (Date.now() - seen[k] > VIEW_FRESH_MS) delete seen[k];
    try { localStorage.setItem(viewSeenKey, JSON.stringify(seen)); } catch {}
    openFiles(c.v.path, { dev: c.dev, sid: c.sid, line: c.v.line, heading: c.v.heading, from: c.from || T("エージェントが開きました") });
  }

  async function poll() {
    try { await pollOnce(); } catch (e) {
      // Nothing on screen yet: say the read failed instead of "no messages".
      if (!items.length && e.status !== 401) { loadErr = e.message || String(e); render(false); }
      throw e;
    }
  }
  async function pollOnce() {
    const [sessions, ptys, aps] = await Promise.all([
      sharedGet(id, "/api/sessions").then((x) => x || []),
      sharedGet(id, "/pty/").then((x) => x || []).catch(() => []),
      sharedGet(id, "/api/approvals").then((x) => x || []).catch(() => []),
    ]);
    if (!name) name = await deviceName(id);
    info = info || (await deviceInfo(id));
    allGroups = uniqueGroups(sessions, true).filter(Boolean);
    if (!sid && ptyKey) {
      const a = aliasOf(ptys, ptyKey);
      if (a) { sid = a; if (!tile) history.replaceState(null, "", `#/d/${id}/s/${encodeURIComponent(sid)}`); }
    }
    if (sid) {
      if (ptys.some((p) => p.key === sid && p.alive)) ptyKey = sid;
      session = sessions.find((s) => s.session_id === sid) ||
        (await d.get("/api/sessions?archived=1").catch(() => []))?.find((s) => s.session_id === sid) || session;
    }
    hosted = !!ptyKey && ptys.some((p) => p.key === ptyKey && p.alive);
    // Open, visible and looked at for SEEN_DWELL_MS: the operator has seen
    // it (clears "done" and the NEW mark; while it works, each poll keeps
    // it seen). A grid tile counts only once engaged (focused, clicked,
    // maximised) — merely being on screen among many tiles isn't reading.
    const looking = !!sid && !document.hidden && document.hasFocus() && (!tile || engagedTile === root);
    if (!looking) lookingSince = 0;
    else if (!lookingSince) lookingSince = Date.now();
    if ((session?.attention === "done" || session?.unseen) && looking && Date.now() - lookingSince >= SEEN_DWELL_MS) {
      d.post(`/api/sessions/${encodeURIComponent(sid)}/seen`, {}).catch(() => {});
      session.attention = "";
      session.unseen = false;
    }
    if (filesBtn) {
      filesBtn.hidden = !sid || !session?.cwd;
      checkViews().catch(() => {});
    }
    freshEl.replaceChildren();
    const fc = freshChip(session);
    if (fc) { freshEl.className = fc.className; freshEl.title = fc.title; freshEl.textContent = fc.textContent; }
    freshEl.hidden = !fc;
    const wc = waitChip(session);
    if (wc) { waitEl.className = wc.className; waitEl.title = wc.title; waitEl.textContent = wc.textContent; }
    waitEl.hidden = !wc;
    const rc = roleChip(session) || agentChip(session); // a Codex session has no role
    if (rc) { roleEl.className = rc.className; roleEl.title = rc.title; roleEl.textContent = rc.textContent; }
    // Only where the bar has room for it: on a phone (or a narrow pane) the
    // title and the buttons already fill the bar, and the badge would push
    // the menu off the edge. The list row and the session menu show it.
    roleEl.hidden = !rc || bar.clientWidth < ROLE_BAR_MIN;
    if (compact) {
      root.classList.toggle("unseen", !!session?.unseen);
      root.classList.toggle("just-new", justNew(id, session));
    }

    const spawnDir = !sid && decisionOnly ? base(ptys.find((p) => p.key === ptyKey)?.cwd || "") : "";
    const title = session ? (session.num ? sref(session, id) + " " : "") + sessionTitle(session) : sid ? sid : spawnDir || T("新規セッション");
    titleEl.textContent = title;
    titleEl.classList.toggle("titling", session?.title_status === "running");
    titleEl.style.setProperty("--sess", session ? sessionColorOf(session) : sessionColor(sid));
    if (!tile) {
      // From the 統括 page the way back is the 統括 page, not the host's list.
      if (orch) crumbs({ text: T("ホーム"), href: "#/" }, { text: T("統括"), href: "#/o" }, { text: title });
      else crumbs({ text: T("ホーム"), href: "#/" }, { text: name, href: `#/d/${id}` }, { text: title });
      // Full screen (the phone app's usual view): the light runs round the
      // header while Claude is mid-turn, like a tile's frame.
      setBeam(bar, session?.status === "active");
    } else {
      root.style.setProperty("--sess", session ? sessionColorOf(session) : sessionColor(sid || ptyKey || ""));
      root.classList.toggle("needs", session?.attention === "needs_you");
      setBeam(root, session?.status === "active");
    }
    // A ccdash-hosted claude is alive even when discovery still files the
    // session as recent/stopped (no hook fired since it was resumed).
    let st = session?.status || (hosted ? "idle" : "");
    if (hosted && (st === "recent" || st === "stopped")) st = "idle";
    statusEl.textContent = { active: T("作業中"), idle: T("待機中"), recent: T("停止"), stopped: T("停止") }[st] || st;
    statusEl.className = "chip " + st;
    statusEl.hidden = !st;
    termBtn.hidden = !hosted;
    termBtn.href = sid ? `#/d/${id}/s/${encodeURIComponent(sid)}/term` : `#/d/${id}/p/${encodeURIComponent(ptyKey)}/term`;
    endBtn.hidden = !hosted;
    restartBtn.hidden = !hosted || !sid; // nothing to resume before the first prompt
    stopBtn.hidden = !(hosted && session?.status === "active");
    stopTop.hidden = stopBtn.hidden;
    if (compact) stopBtn.hidden = true; // the tile's header has 中断
    input.placeholder = hosted ? (decisionOnly ? T("返事を入力") : T("メッセージ")) : tile ? T("送信で再開") : T("送信するとこのセッションを再開します");
    if (decisionOnly) {
      // Why it waits, in full; the input box only for a declared answer /
      // action (an approval or a dialog is answered by its own card).
      const declared = !!WAIT_LABEL_NEEDS[session?.wait];
      const why = session?.attention === "needs_you" && session.attention_reason ? tr(session.attention_reason)
        : declared ? WAIT_LABEL[session.wait] + (session.wait_note ? ": " + session.wait_note : "") : "";
      reasonEl.textContent = why;
      reasonEl.hidden = !why;
      composer.hidden = !declared;
    }

    // approvals for this session
    renderApprovals(approvalsEl, id, sid ? aps.filter((a) => a.session_id === sid) : [], sessions, "", seenNow);
    approvalsEl.querySelector("h2")?.remove();

    // transcript
    if (sid) {
      const stat = await d.get(`/api/sessions/${encodeURIComponent(sid)}/transcript?mode=stat`).catch((e) => {
        // No transcript yet (an older collector says 500 for a missing file)
        // is an empty chat; anything else is a failed read.
        const none = e.status === 404 || (e.status === 500 && /no such file/.test(e.message));
        loadErr = none ? "" : e.message || String(e);
        loaded = loaded || none;
        return null;
      });
      const sig = stat ? `${stat.mtime}/${stat.size}` : "";
      if (sig && sig !== lastStat) {
        const stick = atBottom() || !items.length;
        const t = await d.get(tailURL(TAIL));
        const fresh = decodeEntries(t.data);
        if (!splice(fresh)) {
          // First load, or more than TAIL bytes arrived since the last
          // poll: start the window over from the tail.
          entries = fresh;
          loadedBytes = TAIL;
          hasOlder = !t.whole && stat.size > TAIL;
        }
        items = parseTranscript(entries);
        await backfill(stat.size);
        loaded = true;
        loadErr = "";
        lastStat = sig; // only once read: a failed read is tried again
        await loadSenders(true);
        const users = items.filter((x) => x.kind === "user").map((x) => x.text);
        // Drop a placeholder once its text shows up in any user turn (it may
        // be merged with other text, e.g. after an image or a queued line),
        // and after 2 minutes regardless.
        pendingSends = pendingSends.filter((p) => Date.now() - p.at < 120000 && !(p.match && users.some((u) => u.includes(p.match))));
        render(stick);
      } else {
        // An input whose entry the collector hasn't matched yet: ask again.
        if (sendersPending && await loadSenders(false)) sigsReset();
        render(atBottom());
      }
    } else {
      render(atBottom());
    }

    // Stopped on Claude Code's login error: a card to log the machine in.
    const lastItem = items.length ? items[items.length - 1] : null;
    const lsig = JSON.stringify([session?.attention, session?.attention_reason, lastItem?.kind, lastItem?.text, hosted]);
    if (lsig !== loginSig) {
      loginSig = lsig;
      const card = loginCard(id, session, items, hosted);
      loginEl.replaceChildren(...(card ? [card] : []));
      loginEl.hidden = !card;
    }

    // A decision card needs none of the rest but the screen prompt.
    const full = !decisionOnly;
    // Claude Code's own status (every other poll; served from memory)
    if (full && sid && agentTick % 2 === 0) {
      liveSt = await d.get(`/api/sessions/${encodeURIComponent(sid)}/statusline`).catch(() => null);
    }

    // usage (every seventh poll)
    if (full && sid && agentTick % 7 === 0) {
      const u = await d.get(`/api/sessions/${encodeURIComponent(sid)}/usage`).catch(() => null);
      if (u?.total?.messages) { lastUsage = u; paintStatus(); }
    }

    // git changes (every fifth poll)
    if (full && sid && agentTick % 5 === 0) {
      const g = await d.get(`/hub/git/status?session=${encodeURIComponent(sid)}`).catch(() => null);
      const n = g?.files?.length || 0;
      diffBtn.hidden = !g?.repo;
      diffBtn.textContent = n ? T("差分 {0}", n) : T("差分");
      diffBtn.href = `#/d/${id}/s/${encodeURIComponent(sid)}/diff`;
    }

    // subagents (every third poll: it reads a directory of transcripts)
    if (full && sid && agentTick++ % 3 === 0) {
      const list = await d.get(`/hub/subagents?session=${encodeURIComponent(sid)}`).catch(() => null);
      if (Array.isArray(list)) { agents = list; paintAgents(); }
    }

    // TUI prompt on the screen
    if (hosted) {
      const scr = await d.get(`/pty/${encodeURIComponent(ptyKey)}/text`).catch(() => null);
      const askPending = items.some((x) => x.kind === "tool" && x.name === "AskUserQuestion" && x.result == null);
      const pr = scr && !askPending && screenPrompt(scr.rows, isCodex(session) || isCodex(ptys.find((p) => p.key === ptyKey)));
      if (!scr) {
        // The screen read failed (a blip): keep the card, and whatever is
        // being typed into it, until a read says the dialog is gone.
      } else if (!pr) {
        promptEl.replaceChildren();
        delete promptEl.dataset.key;
      } else if (promptEl.dataset.key !== pr.key) {
        promptEl.dataset.key = pr.key;
        // The same dialog redrawn (a multi-select tick, a tab marked done):
        // carry the free-text answer and its focus over to the new card.
        const prev = promptEl.querySelector(".ask-other");
        const typed = prev?.value || "", focused = !!prev && document.activeElement === prev;
        promptEl.replaceChildren(pr.kind === "ask" ? askScreenCard(pr, keys, d, ptyKey) : h("div", { class: "approval" },
          h("div", { class: "row" }, h("b", { class: "grow" }, pr.title), h("button", { class: "btn small", onclick: () => keys("\x1b") }, "Esc")),
          (() => { const pre = h("pre", { class: "mono screen" }, pr.context); requestAnimationFrame(() => (pre.scrollTop = pre.scrollHeight)); return pre; })(),
          h("div", { class: "opts" }, pr.options.map((o) => h("button", { class: "btn", onclick: () => keys(o.keys) }, o.label)))));
        const nextOther = promptEl.querySelector(".ask-other");
        if (nextOther && typed) nextOther.value = typed;
        if (nextOther && focused) nextOther.focus();
      }
    } else {
      promptEl.replaceChildren();
    }
    paintStatus();
  }

  render(false); // 読み込み中… until the first read is back
  every(tile ? 3000 : 1500, poll, bucket);
  if (!tile) autoFocus(input);
  return {
    el: root,
    destroy: () => bucket.splice(0).forEach((fn) => { try { fn(); } catch {} }),
    scrollBottom: () => requestAnimationFrame(() => (scroller.scrollTop = scroller.scrollHeight)),
  };
}



// ---------- terminal ----------

const KEYS = [
  ["Esc", "\x1b"], ["Tab", "\t"], ["⇧Tab", "\x1b[Z"], ["↑", "\x1b[A"], ["↓", "\x1b[B"],
  ["←", "\x1b[D"], ["→", "\x1b[C"], ["^C", "\x03"], ["Enter", "\r"],
];

const END_CONFIRM = T("このセッションの claude を終了してアーカイブしますか？（後から再開・アーカイブ解除できます）");

// endAndArchive stops a hosted claude and archives its session. A fresh
// pid-<N> spawn is archived under the session id it was aliased to; one that
// never registered a session has nothing to archive.
async function endAndArchive(d, key, sid) {
  if (!sid) sid = key.startsWith("pid-") ? aliasOf((await d.get("/pty/").catch(() => [])) || [], key) : key;
  await d.del(`/pty/${encodeURIComponent(key)}`);
  if (!sid) return T("終了しました");
  await d.post(`/api/sessions/${encodeURIComponent(sid)}/archive`, { archived: true });
  return T("終了してアーカイブしました");
}

function terminal(id, key, title, chatHref) {
  const host = mainMount;
  const mount = h("div", { id: "term" });
  const sendInput = h("input", { placeholder: T("テキストを送信（日本語入力向け・Enter で送信+改行）"), enterkeyhint: "send", autocomplete: "off" });
  let ws = null, term = null, fit = null, closedByUs = false;

  const send = (data) => {
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(enc.encode(data));
  };
  const bar = h("div", { class: "term-bar" },
    h("a", { class: "btn small icon", href: chatHref, "aria-label": T("戻る"), title: T("戻る") }, icon("back")),
    h("span", { class: "grow title" }, title),
    h("span", { class: "muted small hide-sm" }, key),
    h("a", { class: "btn small", href: chatHref, title: T("ターミナルの接続を切ってチャット表示に戻ります。claude は端末上で動き続けます") }, T("チャット")),
    h("button", { class: "btn small danger", title: T("claude を終了してアーカイブする"), onclick: async () => {
      if (!confirm(END_CONFIRM)) return;
      closedByUs = true;
      try { toast(await endAndArchive(dev(id), key)); location.hash = `#/d/${id}`; } catch (e) { toast(e.message); }
    } }, T("終了")));
  const keys = h("div", { class: "keys" }, KEYS.map(([label, seq]) =>
    h("button", { class: "btn", onclick: () => { send(seq); term?.focus(); } }, label)));
  const sendbar = h("form", { class: "sendbar", onsubmit: (e) => {
    e.preventDefault();
    if (!sendInput.value) { send("\r"); return; }
    send(sendInput.value);
    // Give the TUI a beat to take the text before the submitting Enter.
    setTimeout(() => send("\r"), 30);
    sendInput.value = "";
  } }, sendInput, h("button", { class: "btn" }, T("送信")));
  const wrap = h("div", { class: "term-wrap" }, bar, mount, sendbar, keys);
  host.append(wrap);

  term = new Terminal({
    fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono").trim() || "monospace",
    fontSize: window.innerWidth < 640 ? 12 : 14,
    cursorBlink: true,
    scrollback: 5000,
    theme: { background: "#111418" },
    allowProposedApi: true,
  });
  fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  try { term.loadAddon(new WebLinksAddon.WebLinksAddon()); } catch {}
  term.open(mount);
  fit.fit();
  autoFocus(term);

  const connect = () => {
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    ws = new WebSocket(`${proto}//${location.host}/api/d/${id}/ws/pty/${encodeURIComponent(key)}?cols=${term.cols}&rows=${term.rows}`);
    ws.binaryType = "arraybuffer";
    let opened = false;
    ws.onopen = () => { opened = true; };
    ws.onmessage = (e) => term.write(new Uint8Array(e.data));
    ws.onclose = async () => {
      if (closedByUs) return;
      let why = T("切断されました。");
      if (!opened) {
        // The upgrade was refused; ask the device why.
        try {
          const ptys = await dev(id).get("/pty/");
          why = ptys.some((p) => p.key === key && p.alive)
            ? T("接続できませんでした。別のクライアント（端末の ccdash の全画面 attach や別タブ）が接続中の可能性があります。")
            : T("セッションが見つかりません（終了した可能性があります）。");
        } catch (e) { why = T("接続できませんでした: ") + e.message; }
      }
      term.write(`\r\n\x1b[33m[ccdash] ${why}\x1b[0m\r\n`);
      bar.querySelector(".reconnect")?.remove();
      bar.insertBefore(h("button", { class: "btn small primary reconnect", onclick: (ev) => { ev.target.remove(); connect(); } }, T("再接続")), bar.children[3]);
    };
  };
  term.onData(send);
  term.onBinary((d) => { if (ws?.readyState === WebSocket.OPEN) ws.send(Uint8Array.from(d, (c) => c.charCodeAt(0))); });
  term.onResize(({ cols, rows }) => {
    if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "resize", cols, rows }));
  });
  const ro = new ResizeObserver(() => { try { fit.fit(); } catch {} });
  ro.observe(mount);
  connect();

  cleanup.push(() => {
    closedByUs = true;
    ro.disconnect();
    try { ws?.close(); } catch {}
    try { term.dispose(); } catch {}
  });
}

// ---------- notifications (Web Push) ----------

function b64urlToBytes(s) {
  const pad = "=".repeat((4 - (s.length % 4)) % 4);
  const raw = atob((s + pad).replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(raw, (c) => c.charCodeAt(0));
}

async function pushSubscription() {
  const reg = await navigator.serviceWorker?.ready;
  return reg ? reg.pushManager.getSubscription() : null;
}

// ---------- Views (docs/decisions/0017-views.md) ----------
//
// A View is a named set of projects; the one picked narrows every page that
// lists things (sessions, grid, home, 判断待ち, tasks), never a chat. The
// list of Views is the hub's, shared by every device. Which one is picked
// is this browser's: it is always in the URL (?view=<id>, "all" included),
// so a bookmark, a reload or a browser restart opens the same one; a URL
// without it gets the one picked last.

// >>> views
// liveViews: the Views people see — no deleted ones, in order, "rest" on
// the newest edit that has it. (Go: views.Live; Android: logic/Views.kt.)
function liveViews(vs) {
  const out = (vs || []).filter((v) => !v.deleted).map((v) => ({ ...v, projects: v.projects || [] }));
  const at = (v) => v.updated_at || 0;
  let rest = null;
  for (const v of out) if (v.rest && (!rest || at(v) > at(rest) || (at(v) === at(rest) && v.id > rest.id))) rest = v;
  for (const v of out) v.rest = v === rest;
  return out.sort((a, b) => (a.ord || 0) - (b.ord || 0) || (a.id < b.id ? -1 : 1));
}
// viewIndex answers whether a selection (a View's id, "all", "unfiled" =
// what no View names) shows a session. A session in no project counts as
// its nearest ancestor's project; a selection that is gone shows all.
function viewIndex(vs, rows) {
  const live = liveViews(vs);
  const byId = new Map((rows || []).map((s) => [s.session_id, s]));
  const named = (p) => !!p && live.some((v) => v.projects.includes(p));
  const project = (s) => {
    const seen = new Set();
    while (s && !s.project && s.parent && !seen.has(s.session_id)) {
      seen.add(s.session_id);
      s = byId.get(s.parent);
    }
    return s?.project || "";
  };
  const hasProject = (sel, p) => {
    if (sel === "unfiled") return !named(p);
    const v = live.find((x) => x.id === sel);
    return !v || (!!p && v.projects.includes(p)) || (v.rest && !named(p));
  };
  return { project, hasProject, has: (sel, s) => hasProject(sel, project(s)) };
}
// <<< views

const VIEW_ALL = "all", VIEW_UNFILED = "unfiled";
const viewKey = "ccdash.view", viewDefsKey = "ccdash.views", notifyAllKey = "ccdash.notifyAll";
const VIEW_COLORS = ["#6366f1", "#d946ef", "#10b981", "#0ea5e9", "#f59e0b", "#ef4444"]; // views.Palette
let viewDefs = [];
try { viewDefs = liveViews(JSON.parse(localStorage.getItem(viewDefsKey) || "[]")); } catch {}
const urlView = () => new URLSearchParams(location.search).get("view") || "";
const lastView = () => { try { return localStorage.getItem(viewKey) || VIEW_ALL; } catch { return VIEW_ALL; } };
const notifyAll = () => { try { return localStorage.getItem(notifyAllKey) === "1"; } catch { return false; } };
let viewSel = urlView() || lastView();
const currentView = () => viewDefs.find((v) => v.id === viewSel);
const viewNarrows = () => viewSel !== VIEW_ALL;
const viewName = () => currentView()?.name || (viewSel === VIEW_UNFILED ? T("未分類") : T("すべて"));

// writeViewURL puts the picked View into the address, keeping the page.
function writeViewURL() {
  if (urlView() === viewSel) return;
  const u = new URL(location.href);
  u.searchParams.set("view", viewSel);
  history.replaceState(history.state, "", u);
}

// onView runs fn whenever the picked View or the list of Views changes.
function onView(fn, bucket = cleanup) {
  const run = () => { try { Promise.resolve(fn()).catch(() => {}); } catch (e) { console.warn(e); } };
  window.addEventListener("ccdash-view", run);
  bucket.push(() => window.removeEventListener("ccdash-view", run));
}
function viewChanged() {
  writeViewURL();
  updateBadge();
  window.dispatchEvent(new Event("ccdash-view"));
}
function setView(id) {
  viewSel = id || VIEW_ALL;
  try { localStorage.setItem(viewKey, viewSel); } catch {}
  haptic();
  viewChanged();
  pushFollow();
}

// loadViews reads the hub's list; a View deleted elsewhere falls back to
// everything, so a page never stays narrowed to something that is gone.
async function loadViews() {
  let got;
  try { got = liveViews((await api("/api/views"))?.views); } catch { return; }
  const changed = JSON.stringify(got) !== JSON.stringify(viewDefs);
  viewDefs = got;
  try { localStorage.setItem(viewDefsKey, JSON.stringify(got)); } catch {}
  const known = (id) => id === VIEW_ALL || id === VIEW_UNFILED || got.some((v) => v.id === id);
  if (!known(lastView())) { try { localStorage.setItem(viewKey, VIEW_ALL); } catch {} }
  if (!known(viewSel)) {
    toast(T("選んでいた View はもうありません。すべてを表示します"), 5000);
    viewSel = VIEW_ALL;
    viewChanged();
  } else if (changed) viewChanged();
}

// cardInView: a board / grid card; the hub already followed its parents.
const cardInView = (c) => !viewNarrows() || viewIndex(viewDefs).hasProject(viewSel, c.view_project || "");

// subJSON: what the hub keeps about this browser's notifications: where to
// send them, and which View they follow.
const subJSON = (sub) => ({ ...sub.toJSON(), view: lastView(), notify_all: notifyAll() });
async function pushFollow() {
  try {
    if (!("Notification" in window) || Notification.permission !== "granted") return;
    const sub = await pushSubscription();
    if (sub) await api("/api/push/subscribe", { method: "POST", json: subJSON(sub) });
  } catch (e) { toast(T("通知の設定を保存できませんでした: ") + e.message); }
}

const viewDot = (color) => h("span", { class: "view-dot", style: color ? `background:${color}` : "" });

// viewDialog: the switcher. Each row says how many of its sessions need the
// operator, so a wait in another View is one look away.
function viewDialog() {
  dialog((body, close) => {
    const needs = lastBoard?.needs_you || [];
    const ix = viewIndex(viewDefs);
    const row = (id, name, color) => {
      const n = needs.filter((c) => ix.hasProject(id, c.view_project || "")).length;
      return h("button", { type: "button", class: "view-row" + (id === viewSel ? " on" : ""), "aria-pressed": String(id === viewSel), onclick: () => { close(); setView(id); } },
        viewDot(color), h("span", { class: "grow" }, name), n ? h("span", { class: "view-needs" }, T("要対応 {0}", n)) : null);
    };
    const ring = (all, label) => {
      const r = h("input", { type: "radio", name: "viewring", checked: notifyAll() === all });
      r.addEventListener("change", () => { try { localStorage.setItem(notifyAllKey, all ? "1" : "0"); } catch {} pushFollow(); });
      return h("label", { class: "check" }, r, label);
    };
    body.append(h("h1", {}, "View"),
      h("div", { class: "view-list" },
        row(VIEW_ALL, T("すべて"), ""),
        ...viewDefs.map((v) => row(v.id, v.name, v.color)),
        viewDefs.length && !viewDefs.some((v) => v.rest) ? row(VIEW_UNFILED, T("未分類"), "") : null),
      h("button", { type: "button", class: "btn", onclick: () => { close(); viewsDialog(); } }, icon("edit"), T("View を編集")),
      h("label", {}, T("この端末の通知")),
      ring(false, T("この View だけ鳴らす")), ring(true, T("全部鳴らす")),
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

async function saveView(v) {
  const saved = await api("/api/views", { method: "POST", json: v });
  await loadViews();
  return saved;
}

// viewsDialog: every View, to edit, reorder or add one.
function viewsDialog() {
  dialog((body, close) => {
    const move = async (i) => {
      try {
        const order = [...viewDefs];
        [order[i - 1], order[i]] = [order[i], order[i - 1]];
        for (const [n, v] of order.entries()) if (v.ord !== n + 1) await api("/api/views", { method: "POST", json: { ...v, ord: n + 1 } });
        await loadViews();
      } catch (e) { toast(e.message); }
      close(); viewsDialog();
    };
    body.append(h("h1", {}, T("View を編集")),
      h("p", { class: "muted small" }, T("プロジェクトをまとめて、それだけを表示します。全部の端末で共通です。")),
      h("div", { class: "view-list" }, ...viewDefs.map((v, i) => h("div", { class: "row" },
        h("button", { type: "button", class: "view-row grow", onclick: () => { close(); viewEditor(v); } }, viewDot(v.color),
          h("span", { class: "grow" }, v.name, h("div", { class: "muted small" }, [...v.projects, v.rest ? T("残り全部") : ""].filter(Boolean).join(T("・")) || T("まだ空です")))),
        i ? h("button", { type: "button", class: "btn small icon", title: T("上へ"), "aria-label": T("{0} を上へ", v.name), onclick: () => move(i) }, icon("up")) : null))),
      h("div", { class: "actions" },
        h("button", { type: "button", class: "btn", onclick: () => { close(); viewEditor(null); } }, icon("plus"), T("新しい View")),
        h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

// allProjects: every online host's projects by name, with who has them.
async function allProjects() {
  const ds = (await onlineDevices()).filter((d) => d.online);
  const per = await Promise.all(ds.map((d) => dev(d.id).get("/api/projects").then((ps) => ({ d, ps: ps || [] })).catch(() => ({ d, ps: [] }))));
  const out = new Map();
  for (const { d, ps } of per) for (const p of ps) {
    if (!out.has(p.name)) out.set(p.name, { name: p.name, color: p.color, hosts: [] });
    out.get(p.name).hosts.push(d.name || d.id);
  }
  return [...out.values()];
}

function viewEditor(v) {
  dialog(async (body, close) => {
    const back = () => { close(); viewsDialog(); };
    const picked = new Set(v?.projects || []);
    let color = v?.color || VIEW_COLORS.find((c) => !viewDefs.some((x) => x.color === c)) || VIEW_COLORS[0];
    const name = h("input", { class: "grow", placeholder: T("名前（例: 仕事）"), "aria-label": T("View の名前"), value: v?.name || "", maxlength: 60, autocomplete: "off" });
    const sw = h("div", { class: "swatches" });
    const custom = h("input", { type: "color", class: "swatch-custom", title: T("好きな色"), value: color });
    const paintSw = () => sw.replaceChildren(...VIEW_COLORS.map((c) => h("button", { type: "button", class: "swatch" + (c === color ? " on" : ""), style: `--c:${c}`, "aria-label": c, onclick: () => { color = c; paintSw(); } })), custom);
    custom.addEventListener("change", () => { color = custom.value; paintSw(); });
    paintSw();
    const rest = h("input", { type: "checkbox", checked: !!v?.rest });
    const list = h("div", { class: "view-projects" }, h("div", { class: "muted small" }, T("読み込み中…")));
    const save = h("button", { type: "button", class: "btn primary" }, T("保存"));
    save.addEventListener("click", async () => {
      if (!name.value.trim()) { name.focus(); return; }
      save.disabled = true;
      try {
        await saveView({ id: v?.id || "", ord: v?.ord || 0, name: name.value.trim(), color, projects: [...picked], rest: rest.checked });
        back();
      } catch (e) { toast(e.message); save.disabled = false; }
    });
    name.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); if (!e.isComposing) save.click(); } });
    body.append(h("h1", {}, v ? T("View を編集") : T("新しい View")), name, sw, list,
      h("label", { class: "check" }, rest, T("残り全部をこの View に入れる")),
      h("p", { class: "muted small" }, T("どの View にも選んでいないプロジェクトと、プロジェクトの無いセッションです。1 つの View だけに付けられます。")),
      h("div", { class: "actions" },
        v ? h("button", { type: "button", class: "btn danger", onclick: async () => {
          if (!confirm(T("View「{0}」を削除しますか？プロジェクトやセッションは消えません。", v.name))) return;
          try { await saveView({ ...v, deleted: true }); back(); } catch (e) { toast(e.message); }
        } }, T("削除")) : null,
        h("button", { type: "button", class: "btn", onclick: back }, T("キャンセル")), save));
    autoFocus(name);
    let ps = [];
    try { ps = await allProjects(); } catch {}
    // A name no online host has now (renamed, or its host is offline) stays
    // listed, so it can be taken out.
    for (const p of picked) if (!ps.some((x) => x.name === p)) ps.push({ name: p, hosts: [] });
    const others = (p) => viewDefs.filter((x) => x.id !== v?.id && x.projects.includes(p)).map((x) => x.name);
    const line = (p) => {
      const box = h("input", { type: "checkbox", checked: picked.has(p.name) });
      box.addEventListener("change", () => { box.checked ? picked.add(p.name) : picked.delete(p.name); });
      return h("label", { class: "check" }, box, viewDot(projectColorOf(p.name, p.color)),
        h("span", { class: "grow" }, p.name, h("div", { class: "muted small" }, p.hosts.join(T("・")) || T("いまオンラインのホストには無い名前"))),
        ...others(p.name).map((n) => h("span", { class: "chip" }, n)));
    };
    const filed = ps.filter((p) => viewDefs.some((x) => x.projects.includes(p.name))), free = ps.filter((p) => !filed.includes(p));
    list.replaceChildren(...[
      filed.length ? h("h2", {}, T("View に入れてあるプロジェクト")) : null, ...filed.map(line),
      free.length ? h("h2", {}, T("どの View にも選んでいないプロジェクト")) : null, ...free.map(line),
      ps.length ? null : h("div", { class: "muted small" }, T("プロジェクトがまだありません"))].filter(Boolean));
  });
}

// viewStart is where a new session starts while a View is picked: the
// project, host and directory used last in it. The rest / unfiled Views
// have no one project, so they start like すべて.
async function viewStart(hostId) {
  const v = currentView();
  if (!v || v.rest || !v.projects.length) return null;
  const { sessions } = await allSessions();
  const last = sessions.filter((s) => v.projects.includes(s.project) && (!hostId || s._dev === hostId)).sort((a, b) => new Date(b.last_seen || 0) - new Date(a.last_seen || 0))[0];
  return last ? { id: last._dev, cwd: homeDir(last), project: last.project } : { id: hostId, project: v.projects[0] };
}

// moveProject moves a project's band one place past the next one on screen
// (a hidden project in between would swallow a plain ±1).
async function moveProject(name, delta, hosts, shown) {
  await Promise.all(hosts.map(async (d) => {
    if (!viewNarrows()) return dev(d).post("/api/projects/order", { project: name, delta });
    const names = ((await dev(d).get("/api/projects")) || []).map((p) => p.name);
    const from = names.indexOf(name);
    let to = from + delta;
    while (names[to] !== undefined && !shown.has(names[to])) to += delta;
    if (from < 0 || names[to] === undefined) return;
    names.splice(to, 0, names.splice(from, 1)[0]);
    await dev(d).post("/api/projects/order", { order: names });
  }));
}

// ---- look: theme + accent (per user, /api/prefs; theme.js applies) ----

const ACCENTS = [
  ["#e8590c", T("オレンジ")], ["#d97706", T("アンバー")], ["#e03131", T("レッド")], ["#d6336c", T("ピンク")],
  ["#7048e8", T("バイオレット")], ["#4263eb", T("インディゴ")], ["#1c7ed6", T("ブルー")], ["#0c8599", T("シアン")],
  ["#099268", T("ティール")], ["#2f9e44", T("グリーン")], ["#495057", T("グラファイト")],
];
let look = {};
try { look = JSON.parse(localStorage.getItem("ccdash.look") || "{}"); } catch {}
function setLook(p, save = true) {
  const relang = (p.lang || "") !== (look.lang || "");
  look = { theme: p.theme || "", accent: p.accent || "", new_first: p.new_first || "", list_order: p.list_order || "", lang: p.lang || "",
    rail_group: p.rail_group || "", rail_order: p.rail_order || "", font_pane: p.font_pane || "", font_main: p.font_main || "" };
  let stored = false;
  try { localStorage.setItem("ccdash.look", JSON.stringify(look)); stored = true; } catch {}
  window.applyLook?.(look);
  const saved = save ? api("/api/prefs", { method: "PUT", json: look }).catch((e) => toast(T("設定を保存できませんでした: ") + e.message)) : Promise.resolve();
  // Every string is translated as it is drawn, so a new language means a
  // reload (i18n.js reads it from the localStorage copy).
  if (relang && stored) saved.then(() => location.reload());
}
// pushLang tells the service worker which language to show notifications
// in (it can't read localStorage; the hub sends both).
function pushLang() {
  self.caches?.open("ccdash-prefs").then((c) => c.put("/__lang", new Response(LANG))).catch(() => {});
}
pushLang();
// loadLook picks up the hub's copy (another device may have changed it).
// A 新着を上に choice from before it was a pref (this browser's
// localStorage) is carried up once.
function loadLook() {
  api("/api/prefs").then((p) => {
    if (!p) return;
    let old = null;
    try { old = localStorage.getItem("ccdash.newFirst"); localStorage.removeItem("ccdash.newFirst"); } catch {}
    if (!p.new_first && (old === "1" || old === "0")) { setLook({ ...p, new_first: old === "1" ? "on" : "off" }); return; }
    if (p.theme !== look.theme || p.accent !== look.accent || (p.new_first || "") !== (look.new_first || "") || (p.list_order || "") !== (look.list_order || "") || (p.lang || "") !== (look.lang || "")) setLook(p, false);
  }).catch(() => {});
}
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => window.applyLook?.(look));

function lookDialog() {
  dialog((body, close) => {
    const seg = h("div", { class: "seg wide" });
    const paintSeg = () => seg.replaceChildren(...[["", T("自動")], ["light", T("ライト")], ["dark", T("ダーク")]].map(([v, label]) =>
      h("button", { type: "button", class: "btn" + ((look.theme || "") === v ? " on" : ""), onclick: () => { setLook({ ...look, theme: v }); paintSeg(); } }, label)));
    const sw = h("div", { class: "swatches" });
    const custom = h("input", { type: "color", class: "swatch-custom", title: T("好きな色"), value: look.accent || "#e8590c" });
    custom.addEventListener("change", () => { setLook({ ...look, accent: custom.value }); paintSw(); });
    const paintSw = () => sw.replaceChildren(
      ...ACCENTS.map(([c, name]) => h("button", { type: "button", class: "swatch" + ((look.accent || "#e8590c") === c ? " on" : ""), style: `--c:${c}`, title: name, "aria-label": name,
        onclick: () => { setLook({ ...look, accent: c === "#e8590c" ? "" : c }); paintSw(); } })),
      custom);
    paintSeg(); paintSw();
    const beamOn = () => { try { return localStorage.getItem("ccdash.beam") !== "off"; } catch { return true; } };
    const beam = h("input", { type: "checkbox", checked: beamOn() });
    beam.addEventListener("change", () => {
      try { localStorage.setItem("ccdash.beam", beam.checked ? "on" : "off"); } catch {}
      document.documentElement.classList.toggle("no-beam", !beam.checked);
      refreshBeams();
    });
    // Which hosts the session list shows (normally all of them, merged).
    const hostSel = h("select", { class: "mode", "aria-label": T("一覧に出すホスト") }, h("option", { value: ALL_HOSTS }, T("すべてのホスト（まとめて表示）")));
    const hostBox = h("div", { hidden: true }, h("label", {}, T("セッション一覧に出すホスト")), hostSel,
      h("p", { class: "muted small" }, T("新規セッションはこの設定に関係なく、起動するときにホストを選べます。")));
    onlineDevices().then((ds) => {
      if (ds.length < 2 && savedHostFilter() === ALL_HOSTS) return;
      const cur = savedHostFilter();
      hostSel.append(...ds.map((d) => h("option", { value: d.id, selected: d.id === cur }, d.name + (d.online ? "" : T("（オフライン）")))));
      hostSel.value = cur;
      hostBox.hidden = false;
    }).catch(() => {});
    hostSel.addEventListener("change", () => {
      setHostFilter(hostSel.value);
      if (location.hash === "#/s" || location.hash.startsWith("#/d/")) refreshList();
    });
    const langSeg = h("div", { class: "seg wide" }, ...[["", T("自動")], ["ja", "日本語"], ["en", "English"]].map(([v, label]) =>
      h("button", { type: "button", class: "btn" + ((look.lang || "") === v ? " on" : ""), onclick: () => setLook({ ...look, lang: v }) }, label)));
    // Text size, three steps, for the left pane and the rest apart.
    const fontSeg = (key) => {
      const seg = h("div", { class: "seg wide" });
      const paint = () => seg.replaceChildren(...[["", T("標準")], ["l", T("大きめ")], ["xl", T("もっと大きく")]].map(([v, label]) =>
        h("button", { type: "button", class: "btn" + ((look[key] || "") === v ? " on" : ""), onclick: () => { setLook({ ...look, [key]: v }); paint(); } }, label)));
      paint();
      return seg;
    };
    body.append(h("h1", {}, T("表示")),
      h("label", {}, T("言語")), langSeg, h("p", { class: "muted small" }, T("言語を変えると画面を読み込み直します。")),
      h("label", {}, T("テーマ")), seg,
      h("label", {}, T("アクセントカラー")), sw,
      h("label", {}, T("文字の大きさ（左のペイン）")), fontSeg("font_pane"),
      h("label", {}, T("文字の大きさ（メイン）")), fontSeg("font_main"),
      h("p", { class: "muted small" }, T("左のペインはセッション一覧と統括の欄です。ターミナルの文字は変わりません。")),
      h("label", { class: "check" }, beam, T("作業中のセッションの枠をアニメーションする")),
      hostBox,
      h("p", { class: "muted small" }, T("この設定はアカウントごとに保存され、ブラウザとアプリで共通です（アニメーションのみこの端末だけ）。")),
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
  });
}

function lookButton() {
  try { document.documentElement.classList.toggle("no-beam", localStorage.getItem("ccdash.beam") === "off"); } catch {}
  return h("button", { class: "btn small icon", title: T("表示設定"), "aria-label": T("表示設定"), onclick: lookDialog }, icon("settings"));
}

function notifyButton() {
  if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) return null;
  const btn = h("button", { class: "btn small icon bell", title: T("通知") }, icon("bell-off"));
  const paint = async () => {
    const on = Notification.permission === "granted" && !!(await pushSubscription().catch(() => null));
    btn.replaceChildren(icon(on ? "bell" : "bell-off"));
    btn.title = on ? T("通知 ON（タップで設定）") : T("通知 OFF（タップで ON）");
    btn.dataset.on = on ? "1" : "";
  };
  btn.addEventListener("click", async () => {
    try {
      if (btn.dataset.on) {
        dialog((body, close) => body.append(
          h("h1", {}, T("通知")),
          h("p", {}, T("承認待ち・Claude からの質問や確認・作業の完了を、このブラウザに通知します。")),
          h("div", { class: "actions" },
            h("button", { type: "button", class: "btn", onclick: () => { close(); pushDiagnose(); } }, T("テスト通知")),
            h("button", { type: "button", class: "btn danger", onclick: async () => {
              const sub = await pushSubscription();
              if (sub) { await api("/api/push/unsubscribe", { method: "POST", json: { endpoint: sub.endpoint } }); await sub.unsubscribe(); }
              close(); paint(); toast(T("通知を OFF にしました"));
            } }, T("OFF にする")),
            h("button", { class: "btn primary" }, T("閉じる")))));
        return;
      }
      if ((await Notification.requestPermission()) !== "granted") { pushDiagnose(); return; }
      const { publicKey } = await api("/api/push/key");
      const reg = await navigator.serviceWorker.ready;
      const sub = (await reg.pushManager.getSubscription()) ||
        await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64urlToBytes(publicKey) });
      await api("/api/push/subscribe", { method: "POST", json: subJSON(sub) });
      toast(T("通知を ON にしました"));
      paint();
    } catch (e) { paint(); pushDiagnose(); }
  });
  paint();
  return btn;
}

// pushDiagnose is the notification test: it walks the chain one link at
// a time — permission, the browser showing a notification by itself, this
// browser's subscription on the hub, hub → push service (the service's
// answer), push service → this browser (the service worker reports back)
// — so a failure names the link that broke.
function pushDiagnose() {
  dialog((body, close) => {
    const rows = h("div", { class: "diag" });
    const step = (title) => {
      const mark = h("span", { class: "diag-mark" }, icon("clock"));
      const note = h("div", { class: "muted small" });
      const row = h("div", { class: "diag-row" }, mark, h("div", { class: "grow" }, h("div", {}, title), note));
      rows.append(row);
      const set = (state, text) => {
        row.dataset.state = state;
        mark.replaceChildren(icon(state === "ok" ? "check" : state === "bad" ? "x" : "clock"));
        note.textContent = text || "";
      };
      return { ok: (t) => set("ok", t), bad: (t) => set("bad", t), wait: (t) => set("wait", t) };
    };
    // Dummy notifications: a real-looking one through the real path, now
    // or later (switch to another app meanwhile). Each has its own tag, so
    // none silently replaces an earlier one in the notification center.
    const dummyNote = h("div", { class: "muted small" });
    const dummy = (delay) => async () => {
      try {
        const sub = await pushSubscription();
        if (!sub) { dummyNote.textContent = T("このブラウザはまだ購読していません（上のテストを先に）"); return; }
        const res = await api("/api/push/test", { method: "POST", json: { endpoint: sub.endpoint, dummy: true, delay } });
        if (delay) dummyNote.textContent = T("{0} 秒後に送ります。Chrome 以外のアプリに切り替えて待ってください。", delay);
        else dummyNote.textContent = res.ok ? T("{0} が受け付けました。画面右上に出るはずです。", res.service) : T("送れませんでした: ") + res.error;
      } catch (e) { dummyNote.textContent = T("送れませんでした: ") + e.message; }
    };
    const dummyBox = h("div", { class: "diag-dummy" },
      h("h2", {}, T("ダミー通知を送る")),
      h("p", { class: "muted small" }, T("本物の「要対応」通知と同じ経路・同じ形で送ります。")),
      h("div", { class: "row" },
        h("button", { type: "button", class: "btn", onclick: dummy(0) }, T("今すぐ")),
        h("button", { type: "button", class: "btn", onclick: dummy(10) }, T("10 秒後")),
        h("button", { type: "button", class: "btn", onclick: dummy(30) }, T("30 秒後"))),
      dummyNote,
      h("details", { class: "small" },
        h("summary", {}, T("テストは通るのに画面に出ないとき（macOS）")),
        h("ul", {},
          h("li", {}, T("システム設定 → 通知 → Google Chrome:「通知を許可」を ON、通知のスタイルを「バナー」か「通知パネル」に（「なし」だと通知センターにしか入りません）")),
          h("li", {}, T("集中モード（おやすみモード）が ON だと出ません。コントロールセンターで確認")),
          h("li", {}, T("画面右上の時計をクリックして通知センターを開き、ccdash の通知が溜まっていないか確認")),
          h("li", {}, T("Chrome の設定 → プライバシーとセキュリティ → サイトの設定 → 通知 で、このサイト（127.0.0.1）が「許可」か")))));
    body.append(h("h1", {}, T("通知のテスト")), rows, dummyBox,
      h("div", { class: "actions" }, h("button", { class: "btn primary" }, T("閉じる"))));
    run().catch((e) => toast(e.message, 5000));

    async function run() {
      const perm = step(T("ブラウザの通知許可"));
      if (!("serviceWorker" in navigator) || !("PushManager" in window)) { perm.bad(T("このブラウザは Web Push に対応していません")); return; }
      if (Notification.permission === "default") await Notification.requestPermission();
      if (Notification.permission !== "granted") {
        perm.bad(T("このサイトの通知がブロックされています。アドレスバー左のアイコン → 通知 を「許可」にして、もう一度試してください"));
        return;
      }
      perm.ok(T("許可されています"));

      const reg = await navigator.serviceWorker.ready;
      const local = step(T("ブラウザだけで通知を表示"));
      try {
        await reg.showNotification(T("ccdash（ブラウザ内テスト）"), { body: T("ハブを通さずに表示しています"), tag: "test-local", icon: "icon-192.png" });
        local.ok(T("ブラウザが OS に表示を頼みました（画面に出たかはブラウザには分かりません。出ていなければ下の「画面に出ないとき」を）"));
      } catch (e) { local.bad(T("表示できませんでした: ") + e.message); }

      const subStep = step(T("このブラウザの購読"));
      let sub = await reg.pushManager.getSubscription();
      try {
        if (!sub) {
          const { publicKey } = await api("/api/push/key");
          sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64urlToBytes(publicKey) });
        }
        // Register again: harmless, and repairs a hub that lost it.
        await api("/api/push/subscribe", { method: "POST", json: subJSON(sub) });
        subStep.ok(T("登録済み（") + new URL(sub.endpoint).host + T("）"));
      } catch (e) {
        subStep.bad(T("購読できませんでした: ") + e.message + T("（ブラウザがプッシュサービスに接続できていない可能性があります）"));
        return;
      }

      const send = step(T("ハブ → プッシュサービス"));
      const recv = step(T("プッシュサービス → このブラウザ"));
      recv.wait(T("待っています…"));
      const got = new Promise((resolve) => {
        const on = (e) => {
          if (e.data?.type !== "push-received") return;
          navigator.serviceWorker.removeEventListener("message", on);
          resolve(e.data);
        };
        navigator.serviceWorker.addEventListener("message", on);
        setTimeout(() => { navigator.serviceWorker.removeEventListener("message", on); resolve(null); }, 20000);
      });
      let res;
      try { res = await api("/api/push/test", { method: "POST", json: { endpoint: sub.endpoint } }); } catch (e) {
        send.bad(e.message);
        recv.bad("");
        return;
      }
      if (!res.ok) {
        send.bad(res.status
          ? T("{0} が拒否しました: {1}。🔔 を OFF にしてから ON にし直すと直ることがあります", res.service, res.error)
          : T("{0} に届きませんでした: {1}。プロキシのある環境では ccdash（collector / ccdash web）に HTTPS_PROXY を渡してください（launchd なら plist の EnvironmentVariables）", res.service, res.error));
        recv.bad("");
        return;
      }
      send.ok(T("{0} が受け付けました（HTTP {1}）", res.service, res.status));
      const r = await got;
      if (!r) recv.bad(T("20 秒待っても届きません。ブラウザがプッシュサービスに接続できていない可能性があります（ネットワークで遮断されている、ブラウザが省電力で止まっている など）"));
      else if (!r.shown) recv.bad(T("届きましたが表示できませんでした: ") + r.error);
      else recv.ok(T("届きました。ブラウザは OS に表示を頼んでいます（画面に出ていなければ OS 側の設定です）"));
    }
  });
}

// updateBadge mirrors the board onto the installed app's icon badge, the
// tab title ("(3) ccdash hub") and a header chip: how many sessions need
// the operator (+ unread finishes). The hub's push carries the same count
// for the service worker (notify.go badgeCount).
let BASE_TITLE = document.title;
//
// With a View picked, the chip and the tabs count that View; the waits it
// hides stand beside the View's name and after a "+" in the title, and the
// app icon adds them up — a hidden wait is never uncounted.
let lastBoard = null;
function updateBadge(b = lastBoard) {
  lastBoard = b;
  const needs = (b?.needs_you || []).filter(cardInView).length, done = (b?.done || []).filter(cardInView).length;
  const hidden = (b?.needs_you || []).length - needs;
  const vb = $("#viewbtn"), hb = $("#viewhidden");
  if (vb) {
    const sig = viewName() + "\t" + (currentView()?.color || "");
    if (vb.dataset.sig !== sig) {
      vb.dataset.sig = sig;
      vb.replaceChildren(...[currentView() ? viewDot(currentView().color) : null, h("span", { class: "view-name" }, viewName()), icon("down")].filter(Boolean));
    }
    hb.hidden = !hidden;
    hb.replaceChildren(T("ほか"), h("span", { class: "hide-sm" }, " " + T("要対応")), " " + hidden);
  }
  try {
    if (needs + done + hidden > 0) navigator.setAppBadge?.(needs + done + hidden)?.catch?.(() => {});
    else navigator.clearAppBadge?.()?.catch?.(() => {});
  } catch {}
  const base = viewNarrows() ? `${viewName()} · ccdash` : BASE_TITLE;
  document.title = needs + done + hidden > 0 ? `(${needs + done}${hidden ? "+" + hidden : ""}) ${base}` : base;
  // The phone's tab bar carries the same count on セッション.
  const tabA = document.querySelector('#tabbar a[data-tab="sessions"]');
  if (tabA) {
    let bd = tabA.querySelector(".tb-badge");
    if (!bd) { bd = h("span", { class: "tb-badge" }); tabA.append(bd); }
    bd.hidden = needs + done === 0;
    bd.textContent = needs + done > 99 ? "99+" : String(needs + done);
    bd.classList.toggle("needs", needs > 0);
  }
  // 判断待ち carries how many wait on the operator: its tab on a phone, and
  // the header chip leads there while any does.
  const inboxA = document.querySelector('#tabbar a[data-tab="inbox"]');
  if (inboxA) {
    let bd = inboxA.querySelector(".tb-badge");
    if (!bd) { bd = h("span", { class: "tb-badge needs" }); inboxA.append(bd); }
    bd.hidden = needs === 0;
    bd.textContent = needs > 99 ? "99+" : String(needs);
  }
  const el = $("#att");
  if (!el) return;
  el.href = needs ? "#/inbox" : "#/";
  el.title = needs ? T("判断待ちのセッションにまとめて答える") : "";
  el.hidden = needs + done === 0;
  el.textContent = needs ? T("要対応 {0}", needs) : T("未確認 {0}", done);
  el.classList.toggle("needs", needs > 0);
}

// ---------- tasks (docs/decisions/0006-tasks.md) ----------

// The to-do list each device's collector keeps. Claude edits it through
// ccdash mcp; here the operator ticks things off, picks the day and reads
// the progress. Buckets and their headings come from the device, so the
// date rules live in Go only. Inside a device the list is that device's;
// on the home page and the grid it is every online device's, merged.
const TASK_STATUS = { todo: T("未着手"), doing: T("進行中"), waiting: T("待ち"), done: T("完了"), cancelled: T("中止") };
const TASK_PLAN = [["today", T("今日")], ["tomorrow", T("明日")], ["week", T("今週")], ["nextweek", T("来週")], ["none", T("未定")]];
const taskFinished = (t) => t.status === "done" || t.status === "cancelled";
const shortDay = (d) => { const m = /^\d{4}-(\d\d)-(\d\d)$/.exec(d || ""); return m ? `${+m[1]}/${+m[2]}` : d; };
// taskRef names a task across hosts: the device's letter + "#11" ("B#11"),
// as ccdash mcp takes it; "#11" while the device has no letter.
const taskRef = (d, t) => (d.letter || deviceCache.get(d.id)?.letter || "") + "#" + t.id;

// taskScope: the device the current page is about, "" for all of them.
function taskScope() {
  const p = location.hash.replace(/^#\/?/, "").split("/").map(decodeURIComponent);
  return p[0] === "d" && p[1] ? p[1] : p[0] === "tasks" && p[1] ? p[1] : "";
}

// loadTaskLists fetches the lists ({dev, list}) of one device or of every
// online one; a device whose collector has no task routes is left out.
async function loadTaskLists(only) {
  let devs;
  if (only) devs = [{ id: only, name: deviceCache.get(only)?.name || "", letter: deviceCache.get(only)?.letter || "" }];
  else {
    const ds = await api("/api/devices");
    ds.forEach((d) => deviceCache.set(d.id, d));
    devs = ds.filter((d) => d.online);
  }
  const got = await Promise.all(devs.map((d) => dev(d.id).get("/api/tasks").then((list) => ({ dev: d, list })).catch(() => null)));
  return got.filter(Boolean);
}

// mergeTasks lays several devices' lists out by bucket. One device keeps
// its own order (manual order first); across devices a bucket is ordered
// by priority, then due date.
function mergeTasks(lists, buckets) {
  const out = [];
  const keys = lists[0]?.list.buckets.map((b) => b.key) || [];
  for (const k of keys) {
    if (buckets && !buckets.includes(k)) continue;
    if (k === "finished") continue;
    const heading = trHeading(lists[0].list.buckets.find((b) => b.key === k)?.heading || k);
    let rows = [];
    for (const { dev: d, list } of lists) for (const t of list.tasks || []) if (t.bucket === k) rows.push({ dev: d, t, today: list.today });
    if (lists.length > 1) rows.sort((a, b) => (a.t.priority || 4) - (b.t.priority || 4) || (a.t.due || "9999").localeCompare(b.t.due || "9999"));
    if (rows.length) out.push({ key: k, heading, rows });
  }
  return out;
}

async function editTask(d, t, patch, done) {
  try {
    await dev(d.id).post(`/api/tasks/${t.id}`, patch);
    haptic();
    if (done) toast(done);
  } catch (e) { toast(e.message); }
}

// taskNewSession opens the new-session sheet in the task's project
// directory with "#N について、" as the first message.
async function taskNewSession(d, t) {
  let cwd = "";
  if (t.project) {
    try {
      const ss = await dev(d.id).get("/api/sessions?archived=0");
      cwd = ss.filter((s) => s.project === t.project && s.cwd).sort((a, b) => (b.last_seen || "").localeCompare(a.last_seen || "")).map(homeDir)[0] || "";
    } catch {}
  }
  newSession(d.id, { cwd, project: t.project || "", prompt: T("{0} について、", taskRef(d, t)) });
}

function taskRow({ dev: d, t, today }, ctx) {
  const key = d.id + ":" + t.id;
  const open = ctx.open.has(key);
  const fin = taskFinished(t);
  const meta = [];
  if (t.status === "doing" || t.status === "waiting") meta.push(h("span", { class: "tstat " + t.status }, TASK_STATUS[t.status]));
  if (!fin && t.plan && t.plan < today) meta.push(h("span", { class: "tcarried" }, shortDay(t.plan) + T(" から持ち越し")));
  else if (!fin && t.plan && ["week", "nextweek", "later"].includes(t.bucket)) meta.push(h("span", {}, shortDay(t.plan)));
  if (!fin && t.due) meta.push(h("span", { class: t.due <= today ? "tdue over" : "tdue" }, T("期限 ") + shortDay(t.due)));
  if (t.project) meta.push(h("span", { class: "tproj" }, h("i", { style: `background:${projectColorOf(t.project)}` }), t.project));
  if (ctx.multi) meta.push(h("span", { class: "chip" }, d.name || d.id));
  const check = h("button", { class: "task-check" + (fin ? " on" : ""), title: fin ? T("未着手に戻す") : T("完了にする"), "aria-label": fin ? T("未着手に戻す") : T("完了にする"),
    onclick: async (e) => { e.stopPropagation(); await editTask(d, t, { status: fin ? "todo" : "done" }); ctx.refresh(); } }, fin ? icon("check") : null);
  const head = h("div", { class: "task-main", role: "button", tabindex: "0",
    onclick: () => { open ? ctx.open.delete(key) : ctx.open.add(key); ctx.paint(); },
    onkeydown: (e) => { if (e.key === "Enter") e.currentTarget.click(); } },
    h("div", { class: "task-title" + (fin ? " fin" : "") + (t.priority === 1 && !fin ? " p1" : "") }, h("span", { class: "num mono" }, taskRef(d, t)), " ", t.title),
    meta.length ? h("div", { class: "task-meta" }, ...meta) : null);
  return h("div", { class: "task" + (open ? " open" : "") }, check, head, open ? taskDetail(d, t, ctx) : null);
}

function taskDetail(d, t, ctx) {
  const act = (patch, msg) => async () => { await editTask(d, t, patch, msg); ctx.refresh(); };
  const plans = h("div", { class: "seg" }, ...TASK_PLAN.map(([v, label]) => {
    const on = v === "none" ? !t.plan : t.bucket === v || (v === "today" && t.bucket === "today");
    return h("button", { class: "btn small" + (on ? " on" : ""), onclick: act({ plan: v }, T("{0} のやる日: {1}", taskRef(d, t), label)) }, label);
  }));
  const statuses = h("div", { class: "seg" }, ...["todo", "doing", "waiting", "cancelled"].map((s) =>
    h("button", { class: "btn small" + (t.status === s ? " on" : ""), onclick: act({ status: s }) }, TASK_STATUS[s])));
  const links = (t.links || []).map((l) => /^https?:\/\//.test(l)
    ? h("a", { href: l, target: "_blank", rel: "noopener noreferrer", class: "tlink" }, l.replace(/^https?:\/\//, ""))
    : h("span", { class: "tlink mono" }, l));
  const tl = [...(t.timeline || [])].reverse().slice(0, ctx.compact ? 5 : 20);
  const fmt = (at) => { const x = new Date(at); return isNaN(x) ? at : `${x.getMonth() + 1}/${x.getDate()} ${String(x.getHours()).padStart(2, "0")}:${String(x.getMinutes()).padStart(2, "0")}`; };
  const SRC = { slack: "Slack", jira: "Jira", github: "GitHub", manual: T("手書き"), auto: T("自動"), claude: "Claude" };
  return h("div", { class: "task-detail" },
    h("div", { class: "row wrap" }, h("span", { class: "muted small" }, T("やる日")), plans),
    h("div", { class: "row wrap" }, h("span", { class: "muted small" }, T("状態")), statuses),
    t.note ? h("div", { class: "task-note" }, t.note) : null,
    links.length ? h("div", { class: "task-links" }, ...links) : null,
    h("div", { class: "row wrap" },
      h("button", { class: "btn small", onclick: () => copy(T("{0} について、", taskRef(d, t))) }, T("「{0} について、」をコピー", taskRef(d, t))),
      h("button", { class: "btn small", onclick: () => taskNewSession(d, t) }, icon("plus"), T("このタスクで新規セッション")),
      taskFinished(t) ? h("button", { class: "btn small", onclick: act({ archived: true }, T("{0} をアーカイブしました", taskRef(d, t))) }, T("アーカイブ")) : null),
    h("div", { class: "task-tl" },
      tl.length ? null : h("div", { class: "muted small" }, T("進捗はまだありません")),
      ...tl.map((e) => h("div", { class: "tl-row" },
        h("span", { class: "muted small mono" }, fmt(e.at)), h("span", { class: "muted small" }, SRC[e.source] || e.source),
        h("div", { class: "tl-text" }, trTimeline(e.text), e.link ? h("a", { href: e.link, target: "_blank", rel: "noopener noreferrer", class: "small" }, T(" リンク")) : null)))));
}

// taskList renders a list into el and keeps it fresh. opts: only (device
// id, "" = all), pick (a function giving the device to narrow the loaded
// lists to, "" = all), onLists (called with every loaded list), buckets
// (keys to show), compact, bucket (cleanup list).
function taskList(el, opts = {}) {
  const ctx = { open: new Set(), multi: false, compact: !!opts.compact, lists: [], all: [] };
  ctx.paint = () => {
    if (deferWhileSelecting(el, ctx.paint)) return;
    const pick = opts.pick?.() || "";
    ctx.lists = pick ? ctx.all.filter((l) => l.dev.id === pick) : ctx.all;
    if (pick && !ctx.lists.length) ctx.lists = ctx.all;
    if (viewNarrows()) {
      const vix = viewIndex(viewDefs);
      ctx.lists = ctx.lists.map((l) => ({ ...l, list: { ...l.list, tasks: (l.list.tasks || []).filter((t) => vix.hasProject(viewSel, t.project || "")) } }));
    }
    const groups = mergeTasks(ctx.lists, opts.buckets);
    ctx.multi = ctx.lists.length > 1;
    if (!ctx.lists.length) { el.replaceChildren(h("div", { class: "muted small task-empty" }, T("タスクを返す端末がありません（ccdash を更新すると使えます）"))); return; }
    if (!groups.length) opts.onCount?.(0);
    if (!groups.length && viewNarrows()) { el.replaceChildren(h("div", { class: "muted small task-empty" }, T("この View のタスクはありません"))); return; }
    if (!groups.length) { el.replaceChildren(h("div", { class: "muted small task-empty" }, opts.buckets ? T("今日・明日のタスクはありません") : T("タスクはありません。Claude に「タスクにして」と頼むと増えます"))); return; }
    el.replaceChildren(...groups.map((g) => h("section", { class: "task-group" },
      h("h3", {}, g.heading, h("span", { class: "count" }, g.rows.length)),
      ...g.rows.map((r) => taskRow(r, ctx)))));
    opts.onCount?.(groups.reduce((n, g) => n + g.rows.filter((r) => !taskFinished(r.t)).length, 0));
  };
  ctx.refresh = async () => {
    try { ctx.all = await loadTaskLists(opts.only ?? taskScope()); } catch (e) { if (e.status !== 401) console.warn(e); return; }
    opts.onLists?.(ctx.all);
    ctx.paint();
  };
  el.replaceChildren(h("div", { class: "muted small task-empty" }, T("読み込み中…")));
  onView(() => { if (ctx.all.length) ctx.paint(); }, opts.bucket || cleanup);
  every(5000, ctx.refresh, opts.bucket || cleanup);
  return ctx;
}

// The side pane (wide screens): docked right like the preview sidebar, on
// every page including the grid; the header button opens / closes it and
// the choice is kept per browser. It lists every online host's tasks
// whatever the page (a session's work crosses hosts); the host chips
// narrow it, kept per browser.
let taskPane = null;
const tasksOpenKey = "ccdash.tasksOpen";
const taskHostKey = "ccdash.taskHost";
let taskHost = (() => { try { return localStorage.getItem(taskHostKey) || ""; } catch { return ""; } })();
function setTaskPane(on) {
  try { localStorage.setItem(tasksOpenKey, on ? "1" : "0"); } catch {}
  $("#taskstoggle")?.classList.toggle("on", on);
  if (!on) {
    taskPane?.stop.forEach((f) => f());
    taskPane?.el.remove();
    taskPane = null;
    document.body.classList.remove("tasks-open");
    requestAnimationFrame(() => window.dispatchEvent(new Event("resize")));
    return;
  }
  if (taskPane) return taskPane.list.refresh();
  const body = h("div", { class: "task-body" });
  const title = h("span", { class: "grow" }, T("タスク"));
  const chips = h("div", { class: "tabs hosts task-hosts", hidden: true });
  const el = h("aside", { id: "taskpane", "aria-label": T("タスク") }, taskHandle(),
    h("div", { class: "task-bar" }, title,
      h("button", { class: "btn small icon", title: T("更新"), "aria-label": T("更新"), onclick: () => taskPane?.list.refresh() }, icon("restart")),
      h("button", { class: "btn small icon", title: T("閉じる"), "aria-label": T("閉じる"), onclick: () => setTaskPane(false) }, icon("x"))),
    chips, body);
  document.body.append(el);
  document.body.classList.add("tasks-open");
  const stop = [];
  taskPane = { el, stop, titleEl: title, list: null };
  const paintChips = (lists) => {
    chips.hidden = lists.length < 2;
    if (chips.hidden) return chips.replaceChildren();
    if (taskHost && !lists.some((l) => l.dev.id === taskHost)) taskHost = ""; // that host went offline
    const open = (l) => (l.list.tasks || []).filter((t) => !taskFinished(t)).length;
    const chip = (v, label, n) => h("button", {
      class: "tab" + (taskHost === v ? " on" : ""),
      onclick: () => {
        if (taskHost === v) return;
        taskHost = v;
        try { localStorage.setItem(taskHostKey, v); } catch {}
        paintChips(lists);
        taskPane?.list.paint();
      },
    }, label, h("span", { class: "count" }, n));
    chips.replaceChildren(chip("", T("すべて"), lists.reduce((n, l) => n + open(l), 0)),
      ...lists.map((l) => chip(l.dev.id, (l.dev.letter ? l.dev.letter + " " : "") + (l.dev.name || l.dev.id), open(l))));
  };
  taskPane.list = taskList(body, { only: "", pick: () => taskHost, onLists: paintChips, bucket: stop, onCount: (n) => { title.textContent = T("タスク {0}", n); } });
  paintTaskScope();
  requestAnimationFrame(() => window.dispatchEvent(new Event("resize")));
}

// The task pane's width: dragged on its left edge, kept per browser in
// localStorage like the list width (ccdash.listWidth) — it suits this
// screen, not the person's phone or another monitor, so it isn't a hub
// pref. Stored in percent of the window (10–50; pane_ratio keeps each
// column ≥ 10%); the CSS adds the pixel minimums. Without a stored width
// it is the tasks share of the device's pane_ratio — the route's device,
// or the local portal's one — else the CSS default (the TUI's 28%).
const tasksWidthKey = "ccdash.tasksWidth";
let tasksDefault = null; // pane_ratio's tasks %, when known
function setTasksPick(pct) {
  if (pct == null) document.documentElement.style.removeProperty("--tasks-pick");
  else document.documentElement.style.setProperty("--tasks-pick", Math.min(50, Math.max(10, pct)).toFixed(1) + "vw");
}
function loadTasksPick() {
  let v = null;
  try { v = +localStorage.getItem(tasksWidthKey) || null; } catch {}
  setTasksPick(v ?? tasksDefault);
}
function followTasksRatio() {
  const id = taskScope() || (me?.local ? "local" : "");
  if (!id) return;
  paneRatio(id).then((r) => {
    if (!r || r.tasks === tasksDefault) return;
    tasksDefault = r.tasks;
    loadTasksPick();
    window.dispatchEvent(new Event("resize"));
  });
}
function taskHandle() {
  const handle = h("div", { class: "split-handle task-handle", title: T("ドラッグで幅を変更（ダブルクリックで初期値、← → キーでも調整）"), tabindex: "0", role: "separator", "aria-orientation": "vertical" });
  const cur = () => (parseFloat(getComputedStyle(handle.parentElement).width) / innerWidth) * 100;
  const save = () => { try { localStorage.setItem(tasksWidthKey, cur().toFixed(1)); } catch {} };
  let frame = 0;
  const relayout = () => { if (!frame) frame = requestAnimationFrame(() => { frame = 0; window.dispatchEvent(new Event("resize")); }); };
  handle.addEventListener("pointerdown", (e) => {
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    document.body.classList.add("tasks-resizing");
    const move = (ev) => { setTasksPick(((innerWidth - ev.clientX) / innerWidth) * 100); relayout(); };
    const up = () => {
      document.body.classList.remove("tasks-resizing");
      handle.removeEventListener("pointermove", move);
      handle.removeEventListener("pointerup", up);
      handle.removeEventListener("pointercancel", up);
      save();
    };
    handle.addEventListener("pointermove", move);
    handle.addEventListener("pointerup", up);
    handle.addEventListener("pointercancel", up);
  });
  handle.addEventListener("dblclick", () => {
    try { localStorage.removeItem(tasksWidthKey); } catch {}
    setTasksPick(tasksDefault);
    relayout();
  });
  handle.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    setTasksPick(cur() + (e.key === "ArrowLeft" ? 1 : -1));
    save();
    relayout();
  });
  return handle;
}

// paintTaskScope follows the route for the pane's width only: the list is
// every host's on every page.
function paintTaskScope() {
  if (!taskPane) return;
  followTasksRatio();
}

function installTaskPane() {
  const btn = $("#taskstoggle");
  if (!btn) return;
  btn.prepend(icon("tasks"));
  loadTasksPick();
  btn.addEventListener("click", () => {
    if (!wideQuery.matches) { location.hash = "#/tasks"; return; }
    setTaskPane(!taskPane);
  });
  let on = true;
  try { on = localStorage.getItem(tasksOpenKey) !== "0"; } catch {}
  if (on && wideQuery.matches) setTaskPane(true);
  wideQuery.addEventListener("change", () => { if (!wideQuery.matches) setTaskPane(false); else if (localStorage.getItem(tasksOpenKey) !== "0") setTaskPane(true); });
}

// tasksPage is the full-page list (phones: the タスク tab).
function tasksPage(only) {
  crumbs({ text: T("ホーム"), href: "#/" }, { text: T("タスク") });
  const list = h("div", { class: "task-body" });
  view.append(h("div", { class: "page" }, h("h1", {}, T("タスク")), list));
  taskList(list, { only: only || "" });
}

// ---------- quick request (#/intake) ----------
//
// A page the operator was looking at becomes a new session: its URL, title
// and selected text (from the bookmarklet or the phone's share sheet), a
// screenshot (pasted, picked, shared or grabbed with getDisplayMedia) and a
// line of request. /api/intake holds where each URL goes (routes: the
// longest prefix wins; host by device id or name) and a footer appended to every request. Screenshots
// go to the chosen host's upload dir (/hub/upload) like chat attachments,
// so they never leave the operator's machines.

// The entry points arrive as a query (/?intake=1&url=…) rather than a hash:
// a login round trip keeps the query (next=) and drops the fragment.
// Share targets: GET (title / text / url) and POST with files, which the
// service worker parks in Cache Storage under ?share=<id>.
function intakeFromQuery() {
  const q = new URLSearchParams(location.search);
  if (!q.has("intake") && !q.has("share")) return;
  const out = new URLSearchParams();
  let url = q.get("url") || "", text = q.get("text") || "";
  // Android's share sheet often puts the link in text, not url.
  if (!url) {
    const m = text.match(/https?:\/\/\S+/);
    if (m) { url = m[0]; text = text.replace(m[0], "").trim(); }
  }
  for (const [k, v] of [["url", url], ["title", q.get("title") || ""], ["sel", q.get("sel") || text], ["share", q.get("share") || ""]]) if (v) out.set(k, v);
  history.replaceState(null, "", "/#/intake?" + out);
}

const firstLineOf = (s, n = 60) => { const l = String(s || "").split("\n")[0]; return l.length > n ? l.slice(0, n) + "…" : l; };

// intakeRoute picks the route for url: the longest match that prefixes it.
function intakeRoute(routes, url) {
  let best = null;
  for (const r of routes || []) if (url && url.startsWith(r.match) && (!best || r.match.length > best.match.length)) best = r;
  return best;
}

// intakeMatch is what "remember" saves for url: its origin and first path
// segment (https://app.example/admin/…), or the origin alone.
function intakeMatch(url) {
  try {
    const u = new URL(url);
    const seg = u.pathname.split("/").filter(Boolean)[0];
    return u.origin + "/" + (seg && u.pathname.split("/").length > 2 ? seg + "/" : "");
  } catch { return ""; }
}

// intakePrompt is the first message of the new session.
function intakePrompt({ url, title, sel, text, paths, notes, app, footer }) {
  const lines = [T("【クイック依頼】{0}", (title || url || "") + (app ? T("（{0} から）", app) : ""))];
  if (url) lines.push(T("画面の URL: {0}", url));
  if (sel) lines.push("", T("選択していた文字:"), ...sel.split("\n").map((l) => "> " + l));
  if (paths.length) lines.push("", T("添付した画面（Read で開いて見ること）:"), ...paths.map((p) => "- " + p));
  if (notes) lines.push("", T("アプリが添えた状態とエラー（Read で開くこと）: {0}", notes));
  lines.push("", T("依頼:"), text);
  if (footer?.trim()) lines.push("", footer.trim());
  return lines.join("\n");
}

// grabScreen asks the browser for one frame of a tab / window / screen the
// operator picks (desktop browsers; phones have no getDisplayMedia).
async function grabScreen() {
  const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false, selfBrowserSurface: "exclude", surfaceSwitching: "exclude" });
  try {
    const v = document.createElement("video");
    v.muted = true;
    v.srcObject = stream;
    await v.play();
    await new Promise((r) => setTimeout(r, 250)); // the first frame can be black
    const c = document.createElement("canvas");
    c.width = v.videoWidth;
    c.height = v.videoHeight;
    c.getContext("2d").drawImage(v, 0, 0);
    return await new Promise((res, rej) => c.toBlob((b) => (b ? res(b) : rej(new Error("encode failed"))), "image/png"));
  } finally { stream.getTracks().forEach((t) => t.stop()); }
}

// sharedFiles takes the files the service worker parked for a share.
async function sharedFiles(id) {
  if (!id || !("caches" in window)) return [];
  const out = [];
  try {
    const cache = await caches.open("ccdash-share");
    for (const req of await cache.keys()) {
      if (!new URL(req.url).pathname.startsWith(`/__share/${id}/`)) continue;
      const r = await cache.match(req);
      if (r) out.push(new File([await r.blob()], decodeURIComponent(r.headers.get("X-Filename") || "shared"), { type: r.headers.get("Content-Type") || "" }));
      await cache.delete(req);
    }
  } catch {}
  return out;
}

async function intakePage() {
  crumbs({ text: T("ホーム"), href: "#/" }, { text: T("クイック依頼") });
  const q = new URLSearchParams(location.hash.split("?")[1] || "");
  const bucket = cleanup;
  const page = h("div", { class: "page intake" });
  view.append(page);
  const [ds, cfg0, drafts] = await Promise.all([onlineDevices().catch(() => []), api("/api/intake").catch(() => ({ routes: [], footer: "" })),
    api("/api/intake/drafts").catch(() => [])]);
  let cfg = cfg0;
  // A draft an app handed in (POST /api/intake/requests): its target and
  // files are fixed by the app's token; the images are already on its host.
  const draft = q.get("draft") ? (drafts || []).find((d) => d.id === q.get("draft")) : null;
  if (q.get("draft") && !draft) toast(T("下書きが見つかりません（起動済みか、捨てられています）"), 5000);
  if (draft) for (const [k, v] of [["url", draft.url], ["title", draft.title], ["sel", draft.sel]]) if (v) q.set(k, v);

  const url = h("input", { class: "grow mono", value: q.get("url") || "", placeholder: "https://…", "aria-label": T("画面の URL") });
  const title = h("input", { class: "grow", value: q.get("title") || "", placeholder: T("画面の名前（任意）"), "aria-label": T("画面の名前") });
  const sel = h("textarea", { rows: 2, class: "grow", placeholder: T("選択していた文字（任意）"), "aria-label": T("選択していた文字") });
  sel.value = q.get("sel") || "";
  const text = h("textarea", { rows: 4, class: "grow", placeholder: T("何をしてほしいか（例: この一覧に並べ替えを足して）"), "aria-label": T("依頼") });
  if (draft) text.value = draft.text || "";

  // Attachments, as in the chat composer: picked, pasted or dropped.
  let attachments = [];
  let previewBox = null, paintPreview = () => {};
  const thumbs = h("div", { class: "thumbs" });
  const renderThumbs = () => thumbs.replaceChildren(...attachments.map((a, i) => h("div", { class: "thumb", title: a.name },
    h("img", { src: a.url, alt: "" }),
    h("button", { type: "button", title: T("外す"), "aria-label": T("外す"), onclick: () => { URL.revokeObjectURL(a.url); attachments.splice(i, 1); renderThumbs(); } }, icon("x")))));
  const addFiles = async (files) => {
    for (const f of files) {
      if (!f.type.startsWith("image/") || f.type === "image/svg+xml") { toast(T("{0} は画像ではないので外しました", f.name || T("ファイル"))); continue; }
      try {
        const blob = await prepareImage(f);
        attachments.push({ blob, url: URL.createObjectURL(blob), name: f.name || "screen.png" });
      } catch (e) { toast(T("画像を読み込めませんでした: ") + e.message); }
    }
    renderThumbs();
    if (previewBox?.open) paintPreview();
  };
  bucket.push(() => attachments.forEach((a) => URL.revokeObjectURL(a.url)));
  const fileInput = h("input", { type: "file", accept: "image/*", multiple: true, hidden: true });
  fileInput.addEventListener("change", () => { addFiles([...fileInput.files]); fileInput.value = ""; });
  const onPaste = (e) => {
    const files = [...(e.clipboardData?.files || [])];
    if (files.length) { e.preventDefault(); addFiles(files); }
  };
  document.addEventListener("paste", onPaste);
  bucket.push(() => document.removeEventListener("paste", onPaste));
  page.addEventListener("dragover", (e) => e.preventDefault());
  page.addEventListener("drop", (e) => { e.preventDefault(); addFiles([...(e.dataTransfer?.files || [])]); });
  const grabBtn = navigator.mediaDevices?.getDisplayMedia && !matchMedia("(pointer: coarse)").matches
    ? h("button", { type: "button", class: "btn", title: T("開いているタブやウィンドウを 1 枚撮る"), onclick: async () => {
      try { await addFiles([new File([await grabScreen()], "screen.png", { type: "image/png" })]); }
      catch (e) { if (e.name !== "NotAllowedError") toast(T("画面を撮れませんでした: ") + e.message); }
    } }, icon("image"), T("画面を撮る")) : null;
  const pickBtn = h("button", { type: "button", class: "btn", onclick: () => fileInput.click() }, icon("clip"), T("画像を選ぶ"));
  addFiles(await sharedFiles(q.get("share")));

  // Where it goes: the route for the URL, else the last host's default dir.
  const hostSel = h("select", { class: "grow mode", "aria-label": T("起動するホスト") },
    ...ds.map((d) => h("option", { value: d.id, disabled: !d.online }, d.name + (d.online ? "" : T(" — オフライン")))));
  const cwd = h("input", { class: "grow mono", "aria-label": T("ディレクトリ") });
  const project = h("input", { class: "grow", placeholder: T("プロジェクト（任意）"), "aria-label": T("プロジェクト") });
  const mode = h("select", { class: "mode", "aria-label": T("権限モード") },
    h("option", { value: "" }, T("権限モード: 既定")),
    h("option", { value: "manual" }, T("manual（毎回確認）")),
    h("option", { value: "acceptEdits" }, T("acceptEdits（編集は自動許可）")),
    h("option", { value: "auto" }, T("auto（自動判断）")),
    h("option", { value: "plan" }, T("plan（計画だけ立てる）")));
  const routeNote = h("p", { class: "muted small" });
  const remember = h("input", { type: "checkbox" });
  const rememberRow = h("label", { class: "row small" }, remember, h("span", {}, ""));
  let routed = null;
  const applyRoute = async () => {
    routed = intakeRoute(cfg.routes, url.value.trim());
    const r = routed;
    // host is a device id; a device name works too (easier to write by hand).
    const target = r && (ds.find((d) => d.id === r.host) || ds.find((d) => d.name === r.host));
    if (target) {
      hostSel.value = target.id;
      cwd.value = r.cwd;
      project.value = r.project || "";
      mode.value = r.mode || "";
      routeNote.textContent = T("行き先の表の「{0}」に合いました", r.match);
    } else {
      const id = lastHost();
      if (id) hostSel.value = id;
      const info = await deviceInfo(hostSel.value).catch(() => null);
      cwd.value = info?.newSessionDir || "";
      project.value = "";
      mode.value = "auto";
      routeNote.textContent = r ? T("行き先の表のホスト {0} がありません。既定の場所に出します", r.host) : T("行き先の表に合う URL がありません。既定の場所に出します");
    }
    const m = intakeMatch(url.value.trim());
    remember.checked = false;
    rememberRow.hidden = !m;
    rememberRow.lastChild.textContent = T("{0} の行き先として覚える", m);
  };
  url.addEventListener("change", applyRoute);
  hostSel.addEventListener("change", async () => {
    const info = await deviceInfo(hostSel.value).catch(() => null);
    if (!routed || routed.host !== hostSel.value) cwd.value = info?.newSessionDir || cwd.value;
  });
  await applyRoute();
  if (draft) {
    if (ds.some((d) => d.id === draft.host)) hostSel.value = draft.host;
    cwd.value = draft.cwd;
    project.value = draft.project || "";
    mode.value = draft.mode || "";
    routeNote.textContent = T("アプリ {0} からの下書きです。行き先はアプリの設定で決まっています", draft.app);
    rememberRow.hidden = true;
  }
  const draftPaths = draft?.paths || [];
  const draftFiles = draft && (draftPaths.length || draft.notes)
    ? h("p", { class: "muted small" }, T("アプリが送った画像 {0} 枚と状態のメモは、起動先の端末に置いてあります", draftPaths.length)) : null;

  const preview = h("pre", { class: "intake-preview mono small" });
  paintPreview = () => {
    preview.textContent = intakePrompt({ url: url.value.trim(), title: title.value.trim(), sel: sel.value.trim(), text: text.value.trim() || T("（依頼を書いてください）"),
      paths: [...draftPaths, ...attachments.map((a, i) => T("（送るときに決まるパス {0}）", i + 1))], notes: draft?.notes, app: draft?.app, footer: cfg.footer });
  };
  previewBox = h("details", { class: "intake-more" }, h("summary", {}, T("送る文面を見る")), preview);
  previewBox.addEventListener("toggle", paintPreview);
  for (const el of [url, title, sel, text]) el.addEventListener("input", () => { if (previewBox.open) paintPreview(); });

  const sendBtn = h("button", { class: "btn primary" }, T("新しいセッションで依頼"));
  sendBtn.addEventListener("click", async () => {
    const body = text.value.trim();
    if (!body) { toast(T("依頼を書いてください")); text.focus(); return; }
    const id = hostSel.value;
    if (!id) { toast(T("接続中のホストがありません。")); return; }
    sendBtn.disabled = true;
    haptic();
    try {
      const info = await deviceInfo(id).catch(() => null);
      if (info && !info.attachEnabled) throw new Error(T("このホストは attach が OFF のため、新規セッションを起動できません。"));
      const paths = [];
      for (const a of attachments) {
        const r = await fetch(`/api/d/${id}/hub/upload`, { method: "POST", credentials: "same-origin",
          headers: { "Content-Type": a.blob.type || "application/octet-stream", "X-Filename": encodeURIComponent(a.name || "") }, body: a.blob });
        if (!r.ok) throw new Error(T("{0} のアップロードに失敗: ", a.name || T("ファイル")) + ((await r.text()).trim() || r.status));
        paths.push((await r.json()).path);
      }
      if (remember.checked) {
        const match = intakeMatch(url.value.trim());
        const routes = cfg.routes.filter((r) => r.match !== match);
        routes.push({ match, host: id, cwd: cwd.value.trim(), project: project.value.trim(), mode: mode.value });
        cfg = await api("/api/intake", { method: "PUT", json: { ...cfg, routes } });
      }
      if (draft && id !== draft.host && (draftPaths.length || draft.notes)) throw new Error(T("アプリの画像は {0} にあります。ホストを戻してください", deviceCache.get(draft.host)?.name || draft.host));
      const prompt = intakePrompt({ url: url.value.trim(), title: title.value.trim(), sel: sel.value.trim(), text: body, paths: [...draftPaths, ...paths], notes: draft?.notes, app: draft?.app, footer: cfg.footer });
      const r = await dev(id).post("/pty/start", { cwd: cwd.value.trim(), cols: 120, rows: 36, prompt, permissionMode: mode.value, project: project.value.trim() });
      try { localStorage.setItem("ccdash.newSessionHost", id); } catch {}
      if (draft) await api(`/api/intake/drafts/${encodeURIComponent(draft.id)}`, { method: "DELETE" }).catch(() => {});
      location.hash = `#/d/${id}/p/${encodeURIComponent(r.ptyKey)}`;
    } catch (e) { toast(e.message, 5000); sendBtn.disabled = false; }
  });

  const others = (drafts || []).filter((d) => d.id !== draft?.id);
  const draftList = others.length ? h("div", { class: "card col intake-drafts" },
    h("span", { class: "muted small" }, T("アプリからの下書き（{0} 件）", others.length)),
    ...others.map((d) => h("div", { class: "row" },
      h("a", { class: "grow", href: "#/intake?draft=" + encodeURIComponent(d.id) }, h("b", {}, d.app), " ", firstLineOf(d.text)),
      h("span", { class: "muted small" }, new Date(d.created).toLocaleString()),
      h("button", { type: "button", class: "btn small", title: T("捨てる"), "aria-label": T("捨てる"), onclick: async (e) => {
        await api(`/api/intake/drafts/${encodeURIComponent(d.id)}`, { method: "DELETE" }).catch((err) => toast(err.message));
        e.target.closest(".row")?.remove();
      } }, icon("x"))))) : null;
  page.append(...[
    h("h1", {}, draft ? T("アプリからの依頼") : T("クイック依頼")),
    draftList,
    h("div", { class: "col" },
      h("label", { class: "col" }, h("span", { class: "muted small" }, T("依頼")), text),
      h("div", { class: "row wrap" }, pickBtn, grabBtn, h("span", { class: "muted small" }, T("画像は貼り付け・ドロップでも足せます"))),
      draftFiles, thumbs, fileInput,
      h("label", { class: "col" }, h("span", { class: "muted small" }, T("画面")), url, title),
      sel.value ? h("label", { class: "col" }, h("span", { class: "muted small" }, T("選択していた文字")), sel) : null,
      h("div", { class: "card col" },
        h("div", { class: "row" }, h("span", { class: "muted small" }, T("ホスト")), hostSel),
        cwd, h("div", { class: "row" }, project, mode), routeNote, rememberRow),
      previewBox,
      h("div", { class: "actions" },
        draft ? h("button", { type: "button", class: "btn", onclick: async () => {
          await api(`/api/intake/drafts/${encodeURIComponent(draft.id)}`, { method: "DELETE" }).catch((e) => toast(e.message));
          location.hash = "#/intake";
        } }, T("捨てる")) : null,
        sendBtn)),
    intakeSetup(() => cfg, (c) => { cfg = c; applyRoute(); })].filter(Boolean)); // Element.append prints null
  text.focus();
}

// intakeSetup: the bookmarklet, the routes and the footer.
function intakeSetup(get, set) {
  const origin = location.origin;
  // The bookmarklet opens the portal in a new tab with the page's URL,
  // title and selection; it reads nothing else from the page.
  const js = `javascript:(()=>{const q=new URLSearchParams({intake:1,url:location.href,title:document.title,sel:String(getSelection()).slice(0,4000)});window.open(${JSON.stringify(origin + "/?")}+q,"_blank")})()`;
  const routes = h("textarea", { rows: 8, class: "grow mono small", spellcheck: false, "aria-label": T("行き先の表（JSON）") });
  const footer = h("textarea", { rows: 6, class: "grow small", "aria-label": T("毎回添える文") });
  const fill = () => { const c = get(); routes.value = JSON.stringify(c.routes, null, 2); footer.value = c.footer || ""; };
  const save = h("button", { class: "btn", onclick: async () => {
    let rs;
    try { rs = JSON.parse(routes.value || "[]"); } catch (e) { toast(T("行き先の表が JSON として読めません: ") + e.message, 5000); return; }
    try { set(await api("/api/intake", { method: "PUT", json: { routes: rs, footer: footer.value } })); fill(); toast(T("保存しました")); }
    catch (e) { toast(e.message, 5000); }
  } }, T("保存"));
  const box = h("details", { class: "intake-more" }, h("summary", {}, T("入口と設定")),
    h("div", { class: "col" },
      h("p", { class: "small" }, T("PC のブラウザ: 次のリンクをブックマークバーへドラッグし、見ている画面で押すと、この画面が URL・タイトル・選択した文字を入れて開きます。")),
      h("p", {}, h("a", { href: js, class: "btn", onclick: (e) => { e.preventDefault(); toast(T("ブックマークバーへドラッグしてください")); } }, T("ccdash に依頼"))),
      h("p", { class: "small" }, T("スマホ: このポータルをアプリとして入れると、共有シートに ccdash が出ます。スクリーンショットや URL を共有すると、この画面が開きます。")),
      h("span", { class: "muted small" }, T("行き先の表: match（URL の先頭）・host（端末 ID か名前）・cwd・project・mode。長く合うものが勝ちます")),
      routes,
      h("span", { class: "muted small" }, T("毎回添える文（依頼の最後に付きます）")),
      footer,
      h("div", { class: "actions" }, save)));
  box.addEventListener("toggle", () => { if (box.open) fill(); });
  return box;
}

// The session list folds away on wide screens (the header's sidebar
// button), leaving the session and the tasks.
const listFoldKey = "ccdash.listFolded";
function paintListFold() {
  let folded = false;
  try { folded = localStorage.getItem(listFoldKey) === "1"; } catch {}
  document.querySelector(".split")?.classList.toggle("folded", folded);
  const b = $("#listtoggle");
  if (b) { b.hidden = !split; b.classList.toggle("on", !folded); b.title = folded ? T("セッション一覧を出す") : T("セッション一覧をたたむ"); }
}
function installListFold() {
  const b = $("#listtoggle");
  if (!b) return;
  b.append(icon("sidebar"));
  b.addEventListener("click", () => {
    let folded = false;
    try { folded = localStorage.getItem(listFoldKey) === "1"; localStorage.setItem(listFoldKey, folded ? "0" : "1"); } catch {}
    paintListFold();
    requestAnimationFrame(() => window.dispatchEvent(new Event("resize")));
  });
}

// ---------- boot ----------

(async function boot() {
  try {
    const next = sessionStorage.getItem("ccdash.next");
    if (next) { sessionStorage.removeItem("ccdash.next"); if (!location.hash || location.hash === "#/") location.hash = next; }
  } catch {}
  try {
    me = await api("/api/me");
    if (me.local) {
      // The local portal (ccdash web): this machine only — no devices to
      // add, no logout (ADR 0005).
      document.body.classList.add("local");
      BASE_TITLE = document.title = "ccdash web";
      const b = document.querySelector(".brand span");
      if (b) b.textContent = "web";
    }
    loadLook();
    $("#me").replaceChildren(h("span", {}, lookButton(), notifyButton(), h("span", { class: "email" }, me.email), me.noAuth ? null : h("a", { href: "/auth/logout", onclick: logoutDialog }, T("ログアウト"))));
  } catch {}
  // Reload into a new hub build: a single-page app otherwise keeps running
  // the JS it loaded, however long the tab stays open. Wait while the user
  // is mid-message so nothing typed is lost.
  const checkUpdate = async () => {
    try {
      const m = await api("/api/me");
      if (!me?.assets || !m.assets || m.assets === me.assets) return;
      const busy = [...document.querySelectorAll("textarea, input")].some((x) => x.value) || document.querySelector(".thumb");
      if (!busy) location.reload();
      else toast(T("ポータルが更新されました。入力を送ったら再読み込みしてください"), 6000);
    } catch {}
  };
  setInterval(checkUpdate, 30000);
  // Keep the badge / header chip current on every page.
  $("#viewbtn").addEventListener("click", viewDialog);
  $("#viewhidden").addEventListener("click", viewDialog);
  await loadViews();
  writeViewURL();
  updateBadge();
  const badgeTick = () => Promise.all([loadViews(), api("/api/board").then((b) => updateBadge(b)).catch(() => {})]);
  badgeTick();
  setInterval(badgeTick, 15000);
  pollRestartMark();
  setInterval(pollRestartMark, 5000);
  // Installable as an app (PWA); the worker caches nothing.
  if ("serviceWorker" in navigator) navigator.serviceWorker.register("sw.js").catch(() => {});
  // A tapped notification asks an open window to show its session.
  navigator.serviceWorker?.addEventListener("message", (e) => {
    if (e.data?.type !== "open" || !e.data.url) return;
    const u = new URL(e.data.url, location.href);
    if (u.origin === location.origin && u.pathname === "/" && u.hash) {
      linkView(u);
      location.hash = u.hash; // keeps the View in the URL
    } else location.href = e.data.url;
  });
  document.addEventListener("visibilitychange", () => { if (!document.hidden) { checkUpdate(); badgeTick(); pollRestartMark(); } });
  window.addEventListener("hashchange", () => { noteHash(); navigate(); });
  // On the 統括 page a link to a session's chat (the 子セッション pane, a
  // ccdash URL in a reply, a dialog) opens it here, not in the session list.
  document.addEventListener("click", (e) => {
    if (!location.hash.startsWith("#/o") || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    const a = e.target.closest?.("a[href]");
    if (!a) return;
    const to = orchLinkTarget(a.getAttribute("href"), location.href);
    if (!to) return;
    e.preventDefault();
    if (location.hash !== to) location.hash = to;
  }, true);
  for (const sp of document.querySelectorAll("[data-icon]")) sp.replaceWith(icon(sp.dataset.icon));
  installSheet();
  $("#navback").append(icon("chevron"));
  $("#tabbar").addEventListener("click", () => haptic());
  document.addEventListener("click", followPortalLink);
  installSwipeBack();
  installTaskPane();
  installListFold();
  wideQuery.addEventListener("change", () => { closeSplit(); route(); });
  intakeFromQuery();
  writeViewURL(); // the quick request rewrote the address
  route();
})();
