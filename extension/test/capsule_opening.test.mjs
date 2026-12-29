import { webcrypto } from "node:crypto";
globalThis.crypto ??= webcrypto;

import { createRequire } from "node:module";
import test from "node:test";
import assert from "node:assert/strict";

import { rememberBackgroundAccount } from "../background/accounts.mjs";
import { createPairingTracker } from "../background/daemon_client.mjs";
import { createMessageHandler } from "../background/message_handler.mjs";
import { createMemoryStorage } from "./helpers.mjs";

const require = createRequire(import.meta.url);
function requireFresh(relPaths) {
  for (const rel of relPaths) {
    const resolved = require.resolve(rel);
    delete require.cache[resolved];
    require(resolved);
  }
}

// --- Lightweight selector matcher & DOM fixture for real content scripts ---

function readBalanced(str, start, openCh, closeCh) {
  let depth = 0, quote = "";
  for (let i = start; i < str.length; i++) {
    const ch = str[i];
    if (quote) { if (ch === quote) quote = ""; }
    else if (ch === '"' || ch === "'") quote = ch;
    else if (ch === openCh) depth++;
    else if (ch === closeCh && --depth === 0) return i;
  }
  return str.length - 1;
}

function splitTop(str, delimRe) {
  const out = [];
  let p = 0, b = 0, q = "", start = 0;
  for (let i = 0; i < str.length; i++) {
    const ch = str[i];
    if (q) { if (ch === q) q = ""; }
    else if (ch === '"' || ch === "'") q = ch;
    else if (ch === "(") p++;
    else if (ch === ")") p--;
    else if (ch === "[") b++;
    else if (ch === "]") b--;
    else if (p === 0 && b === 0 && delimRe.test(ch)) {
      const part = str.slice(start, i).trim();
      if (part) out.push(part);
      start = i + 1;
    }
  }
  const tail = str.slice(start).trim();
  if (tail) out.push(tail);
  return out;
}

function matchesCompound(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  for (let i = 0; i < sel.length; ) {
    const ch = sel[i];
    if (ch === "#" || ch === ".") {
      const m = sel.slice(i + 1).match(/^[A-Za-z0-9_-]+/);
      if (!m || (ch === "#" ? el.id !== m[0] : !el.classList.contains(m[0]))) return false;
      i += 1 + m[0].length;
    } else if (ch === "[") {
      const end = readBalanced(sel, i, "[", "]");
      const m = sel.slice(i + 1, end).trim()
        .match(/^([^\s=*]+)(?:\s*(\*?=)\s*(?:"([^"]*)"|'([^']*)'|([^\s\]]+))(?:\s+([iI]))?)?$/);
      if (!m) return false;
      const [, attr, op, v1, v2, v3, ci] = m;
      const val = el.getAttribute(attr);
      if (val === null) return false;
      if (op) {
        const exp = ci ? (v1 ?? v2 ?? v3 ?? "").toLowerCase() : (v1 ?? v2 ?? v3 ?? "");
        const hay = ci ? val.toLowerCase() : val;
        if (op === "=" ? hay !== exp : !hay.includes(exp)) return false;
      }
      i = end + 1;
    } else if (ch === ":") {
      const m = sel.slice(i + 1).match(/^([A-Za-z-]+)/);
      if (!m) return false;
      const pseudo = m[1];
      i += 1 + pseudo.length;
      if (sel[i] === "(") {
        const end = readBalanced(sel, i, "(", ")");
        const arg = sel.slice(i + 1, end).trim();
        i = end + 1;
        if (pseudo === "not") { if (matchesSelector(el, arg)) return false; }
        else if (pseudo === "has") { if (!el.querySelector(arg)) return false; }
        else return false;
      } else if (pseudo !== "scope") return false;
    } else {
      const m = sel.slice(i).match(/^[A-Za-z0-9_-]+/);
      if (!m || el.tagName !== m[0].toUpperCase()) return false;
      i += m[0].length;
    }
  }
  return true;
}

function matchesSelector(el, selector) {
  if (!selector || el?.nodeType !== 1) return false;
  return splitTop(selector, /,/).some((complex) => {
    const parts = splitTop(complex, /\s/);
    if (!parts.length || !matchesCompound(el, parts.at(-1))) return false;
    let cur = el;
    for (let i = parts.length - 2; i >= 0; i--) {
      if (parts[i] === ">") {
        cur = cur.parentElement;
        if (!cur || !matchesCompound(cur, parts[--i])) return false;
      } else {
        let anc = cur.parentElement;
        while (anc && !matchesCompound(anc, parts[i])) anc = anc.parentElement;
        if (!anc) return false;
        cur = anc;
      }
    }
    return true;
  });
}

function createFakeDOM({ hostname = "chatgpt.com", pathname = "/", search = "" } = {}) {
  const observers = [], winL = new Map(), docL = new Map(), timers = new Set(), intervals = new Set();
  const addL = (m, t, fn) => (m.get(t) || m.set(t, []).get(t)).push(fn);
  const remL = (m, t, fn) => { const l = m.get(t), idx = l ? l.indexOf(fn) : -1; if (idx >= 0) l.splice(idx, 1); };

  class TextNode {
    constructor(text) { this.nodeType = 3; this.textContent = String(text); this.parentElement = null; }
  }
  class Fragment {
    constructor() { this.nodeType = 11; this.childNodes = []; }
    append(...items) {
      for (const it of items) {
        if (typeof it === "string") this.childNodes.push(new TextNode(it));
        else if (it?.nodeType === 11) this.childNodes.push(...it.childNodes);
        else if (it) this.childNodes.push(it);
      }
    }
  }
  class El {
    constructor(tag, doc) {
      this.nodeType = 1; this.tagName = tag.toUpperCase(); this.ownerDocument = doc;
      this.parentElement = null; this.childNodes = []; this._attrs = new Map();
      this._classes = new Set(); this._listeners = new Map();
      this._hidden = this.disabled = false;
      this._rect = { top: 620, left: 300, width: 640, height: 96 };
      this._bg = "rgb(33, 33, 33)"; this._color = "rgb(236, 236, 236)";
      this.value = ""; this.onclick = this._onClick = null;
      this.style = { display: "", setProperty() {} };
      const syncClass = () => { const v = [...this._classes].join(" "); v ? this._attrs.set("class", v) : this._attrs.delete("class"); };
      this.classList = {
        add: (...ns) => { ns.forEach((n) => n && this._classes.add(n)); syncClass(); },
        remove: (...ns) => { ns.forEach((n) => this._classes.delete(n)); syncClass(); },
        toggle: (n, f) => { const on = f === undefined ? !this._classes.has(n) : Boolean(f); on ? this._classes.add(n) : this._classes.delete(n); syncClass(); return on; },
        contains: (n) => this._classes.has(n),
      };
    }
    get id() { return this._attrs.get("id") || ""; }
    set id(v) { v ? this._attrs.set("id", String(v)) : this._attrs.delete("id"); }
    get type() { return this._attrs.get("type") || ""; }
    set type(v) { this._attrs.set("type", String(v)); }
    set className(v) { this._classes = new Set(String(v || "").split(/\s+/).filter(Boolean)); this._attrs.set("class", [...this._classes].join(" ")); }
    get hidden() { return this._hidden; }
    set hidden(v) { this._hidden = Boolean(v); this._hidden ? this._attrs.set("hidden", "") : this._attrs.delete("hidden"); }
    getAttribute(n) { const k = String(n).toLowerCase(); return this._attrs.has(k) ? this._attrs.get(k) : null; }
    setAttribute(n, v) {
      const k = String(n).toLowerCase(), s = String(v);
      this._attrs.set(k, s);
      if (k === "class") this._classes = new Set(s.split(/\s+/).filter(Boolean));
      else if (k === "hidden") this._hidden = true;
    }
    removeAttribute(n) {
      const k = String(n).toLowerCase();
      this._attrs.delete(k);
      if (k === "class") this._classes.clear();
      else if (k === "hidden") this._hidden = false;
    }
    get children() { return this.childNodes.filter((n) => n.nodeType === 1); }
    get childElementCount() { return this.children.length; }
    get firstElementChild() { return this.children[0] || null; }
    get nextElementSibling() { const s = this.parentElement?.children; return s ? s[s.indexOf(this) + 1] || null : null; }
    get isConnected() {
      for (let c = this; c; c = c.parentElement) if (c === this.ownerDocument.body || c === this.ownerDocument.documentElement) return true;
      return false;
    }
    get textContent() { return this.childNodes.map((c) => c.textContent).join(""); }
    set textContent(v) {
      this.childNodes = [];
      const s = String(v ?? "");
      if (s) { const t = new TextNode(s); t.parentElement = this; this.childNodes.push(t); }
    }
    get innerText() {
      let out = "", afterBlk = false;
      for (const c of this.childNodes) {
        if (c.nodeType === 3) { if (afterBlk && out && !out.endsWith("\n")) out += "\n"; out += c.textContent; afterBlk = false; }
        else if (c.nodeType === 1) {
          if (c.tagName === "BR") { out += "\n"; afterBlk = false; continue; }
          const blk = /^(P|DIV|PRE|LI)$/.test(c.tagName);
          if ((blk || afterBlk) && out && !out.endsWith("\n")) out += "\n";
          out += c.innerText; afterBlk = blk;
        }
      }
      return out;
    }
    _expand(items) {
      const out = [];
      for (const it of items) {
        if (typeof it === "string") out.push(new TextNode(it));
        else if (it?.nodeType === 11) out.push(...it.childNodes);
        else if (it) out.push(it);
      }
      out.forEach((n) => { n.parentElement = this; });
      return out;
    }
    append(...items) { this.childNodes.push(...this._expand(items)); }
    prepend(...items) { this.childNodes.unshift(...this._expand(items)); }
    replaceChildren(...items) { this.childNodes = this._expand(items); }
    add(opt) { this.append(opt); }
    contains(o) { for (let c = o; c; c = c.parentElement) if (c === this) return true; return false; }
    matches(sel) { return matchesSelector(this, sel); }
    closest(sel) { for (let c = this; c; c = c.parentElement) if (matchesSelector(c, sel)) return c; return null; }
    querySelectorAll(sel) {
      const out = [];
      const walk = (n) => { for (const c of n.childNodes) { if (c.nodeType === 1) { if (matchesSelector(c, sel)) out.push(c); walk(c); } } };
      walk(this);
      return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    checkVisibility() { return !this._hidden && this.style.display !== "none"; }
    getBoundingClientRect() { return this._rect; }
    attachShadow() { const s = new El("#shadow", this.ownerDocument); s.adoptedStyleSheets = []; this._testShadow = s; return s; }
    addEventListener(t, fn) { addL(this._listeners, t, fn); }
    removeEventListener(t, fn) { remL(this._listeners, t, fn); }
    dispatchEvent(ev) { (this._listeners.get(ev.type) || []).forEach((fn) => fn(ev)); return true; }
    focus() {}
    click() {
      this._onClick?.();
      this.onclick?.({ type: "click", target: this, isTrusted: false, stopPropagation() {} });
      (winL.get("click") || []).forEach((fn) => fn({ type: "click", target: this, isTrusted: false, preventDefault() {}, stopImmediatePropagation() {} }));
    }
  }

  const document = {
    hidden: false, documentElement: null, body: null,
    createElement: (tag) => new El(tag, document),
    createDocumentFragment: () => new Fragment(),
    querySelectorAll: (sel) => document.documentElement.querySelectorAll(sel),
    querySelector: (sel) => document.documentElement.querySelector(sel),
    addEventListener: (t, fn) => addL(docL, t, fn),
    removeEventListener: (t, fn) => remL(docL, t, fn),
    getSelection: () => ({ collapse() {}, removeAllRanges() {}, addRange() {} }),
  };
  document.documentElement = new El("html", document);
  document.body = new El("body", document);
  document.documentElement.append(document.body);

  const locationObj = { hostname, pathname, search };
  const windowObj = {
    addEventListener: (t, fn) => addL(winL, t, fn),
    removeEventListener: (t, fn) => remL(winL, t, fn),
    dispatch: (t, ev) => (winL.get(t) || []).forEach((fn) => fn(ev)),
  };

  const origST = globalThis.setTimeout, origCT = globalThis.clearTimeout;
  const origSI = globalThis.setInterval, origCI = globalThis.clearInterval;
  const saved = Object.fromEntries([
    "Spine", "document", "window", "location", "innerWidth", "innerHeight", "getComputedStyle",
    "matchMedia", "MutationObserver", "ResizeObserver", "CSSStyleSheet", "Option", "InputEvent",
    "chrome", "browser", "setTimeout", "clearTimeout", "setInterval", "clearInterval",
  ].map((k) => [k, globalThis[k]]));

  function install(sendMessage) {
    Object.assign(globalThis, {
      document, window: windowObj, location: locationObj, innerWidth: 1280, innerHeight: 800,
      getComputedStyle: (el) => ({ backgroundColor: el?._bg || "transparent", color: el?._color || "rgb(236, 236, 236)", fontFamily: "system-ui", borderTopLeftRadius: "16px" }),
      matchMedia: () => ({ addEventListener() {} }),
      MutationObserver: class { constructor(cb) { this.cb = cb; this.options = null; observers.push(this); } observe(_t, o) { this.options = o; } disconnect() {} takeRecords() { return []; } },
      ResizeObserver: class { observe() {} disconnect() {} },
      CSSStyleSheet: class { replaceSync() {} },
      Option: class extends El { constructor(t = "", v = "") { super("option", document); this.textContent = t; this.value = v; } },
      InputEvent: class { constructor(type, init = {}) { this.type = type; Object.assign(this, init); } },
      browser: undefined,
      chrome: { runtime: { sendMessage } },
      setTimeout: (fn, ms, ...a) => { const id = origST(() => { timers.delete(id); fn(...a); }, ms); timers.add(id); return id; },
      clearTimeout: (id) => { timers.delete(id); return origCT(id); },
      setInterval: (fn, ms, ...a) => { const id = origSI(fn, ms, ...a); id.unref?.(); intervals.add(id); return id; },
      clearInterval: (id) => { intervals.delete(id); return origCI(id); },
    });
  }

  function restore() {
    timers.forEach((id) => origCT(id));
    intervals.forEach((id) => origCI(id));
    timers.clear(); intervals.clear();
    Object.assign(globalThis, saved);
  }

  function buildChatGPTComposer({ hydrated = true, draft = "", profileAria = "開啟個人資料選單", profileText = "Alice Chen\nPlus" } = {}) {
    const form = document.createElement("form");
    form.setAttribute("data-composer-placement", "bottom");
    form._bg = "transparent";
    const shell = document.createElement("div");
    shell._bg = "rgb(47, 47, 47)";
    shell._rect = { top: 640, left: 260, width: 680, height: 92 };
    const composerInput = document.createElement("div");
    composerInput.setAttribute("data-composer-input", "");
    const inner = document.createElement("div");
    const editor = document.createElement("div");
    editor.className = "ProseMirror";
    editor.setAttribute("data-composer-markdown", "");
    if (hydrated) editor.setAttribute("contenteditable", "true");
    const paragraph = document.createElement("p");
    paragraph.textContent = draft;
    editor.append(paragraph);
    inner.append(editor);
    composerInput.append(inner);

    const submitBtn = document.createElement("button");
    submitBtn.type = "submit";
    submitBtn.setAttribute("data-composer-primary-action", "");
    submitBtn.textContent = "Send";
    shell.append(composerInput, submitBtn);
    form.append(shell);

    const profileBtn = document.createElement("button");
    profileBtn.type = "button";
    profileBtn.setAttribute("aria-label", profileAria);
    profileBtn.textContent = profileText;
    document.body.append(profileBtn, form);
    return { form, shell, editor, paragraph, submitBtn, profileBtn };
  }

  function emitMutation(records) {
    for (const obs of observers) {
      const f = obs.options?.attributeFilter;
      const matched = records.filter((r) => r.type !== "attributes" || !f || f.includes(r.attributeName));
      if (matched.length) obs.cb(matched, obs);
    }
  }

  return { document, window: windowObj, location: locationObj, observers, install, restore, buildChatGPTComposer, emitMutation };
}

function loadContentScripts() {
  requireFresh(["../content/shared.js", "../content/bubbles.js", "../content/providers.js", "../content/capsule.js", "../content/content.js"]);
}

const CHATGPT_ROUTE = {
  account_key: "chatgpt:alice", label: "Alice Chen", scope: "repo:Hebi8/h8c-webchat", domain: "work", inject_mode: "auto",
};

// --- 1. message_handler tests ---

test("message_handler open sends POST JSON with sanitized/capped query, falls back to GET on empty query, and updates auto_pair error copy", async () => {
  requireFresh(["../content/shared.js"]);
  const prevFetch = globalThis.fetch;
  const storage = createMemoryStorage({ pair: { endpoint: "http://127.0.0.1:17890", token: "tok_open" }, install_id: "swci_open_01" });
  const tracker = createPairingTracker();
  tracker.syncPair(storage.data.pair);
  const acct = await rememberBackgroundAccount(storage, "chatgpt", { slot: "default", identity: "alice@example.org", label: "alice" });

  const calls = [];
  globalThis.fetch = async (url, init) => {
    if (String(url).endsWith("/api/v1/ext/pair/exchange")) throw new TypeError("Failed to fetch");
    calls.push({ url: String(url), method: init?.method || "GET", body: init?.body ? JSON.parse(init.body) : null });
    return Response.json({ xml: "<spine_context>ok</spine_context>", characters: 33, sections: {} });
  };

  const handler = createMessageHandler({
    extAPI: { runtime: { id: "ext-open", getManifest: () => ({ version: "0.1.0" }), getURL: (p) => `chrome-extension://ext-open/${p}` } },
    storage, pairingTracker: tracker,
    wsClient: { isConnected: () => true, close: () => {}, reconnect: async () => {} },
    limiters: { chatgpt: { clearCooldownReason: () => {} }, claude: { clearCooldownReason: () => {} } },
    cfClearedProviders: new Set(), triggerPull: async () => {}, logWarn: () => {},
  });

  const sender = { url: "https://chatgpt.com/", frameId: 0 };
  const hint = { fallback: "default", kind: "email", raw: "alice@example.org", label: "alice" };

  try {
    await handler({ type: "open", key: acct.account_key, hint, query: "  hello\0" + "🚀".repeat(8200) + "  " }, sender);
    assert.equal(calls.length, 1);
    assert.equal(calls[0].method, "POST");
    assert.equal(calls[0].url, "http://127.0.0.1:17890/api/v1/spine/open");
    assert.ok(!calls[0].url.includes("?"));
    assert.equal(calls[0].body.provider, "chatgpt");
    assert.equal(calls[0].body.account_key, acct.account_key);
    assert.equal(Array.from(calls[0].body.query).length, 8192);
    assert.equal(calls[0].body.query, "hello" + "🚀".repeat(8187));

    await handler({ type: "open", key: acct.account_key, hint, query: "  \0  " }, sender);
    assert.equal(calls[1].method, "GET");
    assert.match(calls[1].url, /\/api\/v1\/spine\/open\?provider=chatgpt&account_key=/);
    assert.equal(calls[1].body, null);

    await assert.rejects(
      () => handler(
        { type: "auto_pair", endpoint: "http://127.0.0.1:17890", ticket: "swcp_1" },
        { url: "http://127.0.0.1:17890/ext/pair#ticket=swcp_1", frameId: 0 },
      ),
      /无法连接本机 H8C WebChat 服务/,
    );
  } finally {
    globalThis.fetch = prevFetch;
  }
});

// --- 2. providers.js ChatGPT CSS-Modules DOM selector tests ---

test("providers.js matches ChatGPT CSS-Modules ProseMirror composer, primary submit button, and Traditional Chinese profile while ignoring stop button", () => {
  const env = createFakeDOM();
  env.install(async () => ({ value: {} }));
  try {
    requireFresh(["../content/shared.js", "../content/providers.js"]);
    const { editor, submitBtn } = env.buildChatGPTComposer({ hydrated: true, draft: "Check selectors" });

    assert.equal(globalThis.Spine.editor("chatgpt"), editor);
    assert.equal(globalThis.Spine.sendButton("chatgpt"), submitBtn);

    editor.removeAttribute("data-composer-markdown");
    assert.equal(globalThis.Spine.editor("chatgpt"), editor);

    submitBtn.setAttribute("data-testid", "stop-button");
    assert.equal(globalThis.Spine.sendButton("chatgpt"), undefined);

    const sig = globalThis.Spine.accountSignal("chatgpt", "/");
    assert.equal(sig.kind, "name");
    assert.equal(sig.raw, "Alice Chen");
  } finally {
    env.restore();
  }
});

// --- 3. content.js + capsule.js end-to-end tests ---

test("content.js binds #swc-capsule after contenteditable hydration, previews Turn-1 query, and injects on Enter after macrotask flush", async () => {
  const env = createFakeDOM();
  const openCalls = [];
  env.install(async (msg) => {
    if (msg.type === "route") return { value: { route: CHATGPT_ROUTE, aliases: [], alias: "" } };
    if (msg.type === "open") {
      openCalls.push(msg);
      const xml = `<spine_context query="${msg.query || "static"}">ctx</spine_context>`;
      return { value: { xml, characters: xml.length, sections: { trunk_included: 1 }, account: CHATGPT_ROUTE } };
    }
    return { value: {} };
  });

  try {
    const { editor, paragraph, submitBtn } = env.buildChatGPTComposer({ hydrated: false, draft: "" });
    loadContentScripts();

    assert.equal(env.document.querySelector("#swc-capsule"), null);
    const contentObserver = env.observers.find((o) => Array.isArray(o.options?.attributeFilter));
    assert.ok(contentObserver?.options.attributeFilter.includes("contenteditable"));
    assert.ok(contentObserver?.options.attributeFilter.includes("hidden"));

    editor.setAttribute("contenteditable", "true");
    env.emitMutation([{ type: "attributes", attributeName: "contenteditable", target: editor, addedNodes: [] }]);
    await new Promise((r) => setTimeout(r, 170));

    const host = env.document.querySelector("#swc-capsule");
    assert.ok(host?.isConnected);
    assert.equal(openCalls.length, 1);
    assert.equal(openCalls[0].query, "");

    paragraph.textContent = "  Preview my Turn 1 draft  ";
    host._testShadow.querySelector("#chip").onclick({ isTrusted: true });
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(openCalls[1].query, "Preview my Turn 1 draft");
    assert.match(host._testShadow.querySelector("#preview pre").textContent, /query="Preview my Turn 1 draft"/);

    paragraph.textContent = "  Fix ChatGPT capsule  ";
    const order = [];
    editor.addEventListener("input", () => {
      order.push("prepend_input");
      Promise.resolve().then(() => order.push("microtask_after_prepend"));
    });
    let clickCount = 0;
    const clickedPromise = new Promise((resolve) => {
      submitBtn._onClick = () => { clickCount++; order.push("submit_click"); resolve(); };
    });

    env.window.dispatch("keydown", { type: "keydown", key: "Enter", isTrusted: true, target: editor, preventDefault() {}, stopImmediatePropagation() {} });
    await clickedPromise;

    assert.equal(clickCount, 1);
    assert.equal(openCalls.at(-1).query, "Fix ChatGPT capsule");
    assert.match(editor.innerText, /^<spine_context query="Fix ChatGPT capsule">ctx<\/spine_context>\n\n  Fix ChatGPT capsule  $/);
    assert.match(host._testShadow.querySelector("#preview pre").textContent, /query="Fix ChatGPT capsule"/);
    assert.deepEqual(order, ["prepend_input", "microtask_after_prepend", "submit_click"]);
  } finally {
    env.restore();
  }
});

test("content.js injects dynamic query on click submit and degrades fail-open on offline/error/timeout", async () => {
  const runScenario = async ({ draft, trigger, routeReply, openReply }) => {
    const env = createFakeDOM();
    const openQueries = [];
    let openCount = 0;
    env.install(async (msg) => {
      if (msg.type === "route") return routeReply ? routeReply() : { value: { route: CHATGPT_ROUTE, aliases: [], alias: "" } };
      if (msg.type === "open") { openQueries.push(msg.query); return openReply(++openCount, msg); }
      return { value: {} };
    });
    try {
      const { editor, submitBtn } = env.buildChatGPTComposer({ hydrated: true, draft });
      loadContentScripts();
      await new Promise((r) => setTimeout(r, 20));
      let clicked = 0;
      const done = new Promise((resolve) => { submitBtn._onClick = () => { clicked++; resolve(); }; });
      if (trigger === "click") env.window.dispatch("click", { type: "click", isTrusted: true, target: submitBtn, preventDefault() {}, stopImmediatePropagation() {} });
      else env.window.dispatch("keydown", { type: "keydown", key: "Enter", isTrusted: true, target: editor, preventDefault() {}, stopImmediatePropagation() {} });
      await done;
      return { clicked, openQueries, text: editor.innerText };
    } finally {
      env.restore();
    }
  };

  const clickRes = await runScenario({
    draft: "  Click submit draft  ", trigger: "click",
    openReply: (_n, msg) => { const xml = `<spine_context q="${msg.query || "init"}">ok</spine_context>`; return { value: { xml, characters: xml.length, sections: {}, account: CHATGPT_ROUTE } }; },
  });
  assert.equal(clickRes.clicked, 1);
  assert.equal(clickRes.openQueries.at(-1), "Click submit draft");
  assert.match(clickRes.text, /^<spine_context q="Click submit draft">ok<\/spine_context>\n\n  Click submit draft  $/);

  const offlineRouteRes = await runScenario({
    draft: "Send when daemon offline", trigger: "enter",
    routeReply: () => ({ error: "离线" }),
    openReply: () => ({ error: "离线" }),
  });
  assert.equal(offlineRouteRes.clicked, 1);
  assert.equal(offlineRouteRes.text, "Send when daemon offline");

  const errRes = await runScenario({
    draft: "Send even if open errors", trigger: "click",
    openReply: (n) => (n > 1 ? { error: "离线" } : { value: { xml: "", characters: 0, sections: {}, account: CHATGPT_ROUTE } }),
  });
  assert.equal(errRes.clicked, 1);
  assert.equal(errRes.text, "Send even if open errors");

  const timeoutRes = await runScenario({
    draft: "Send even on timeout", trigger: "enter",
    openReply: (n) => (n > 1 ? new Promise(() => {}) : { value: { xml: "", characters: 0, sections: {}, account: CHATGPT_ROUTE } }),
  });
  assert.equal(timeoutRes.clicked, 1);
  assert.equal(timeoutRes.text, "Send even on timeout");
});

test("content.js aborts cross-account submit while new route is pending, rolls back XML on macrotask SPA navigation, and ignores stale static preview", async () => {
  // 1. Account switch A -> B while A's open is in flight and B's route is unresolved (account === null).
  {
    const env = createFakeDOM();
    let resolveAliceOpen = null;
    env.install(async (msg) => {
      if (msg.type === "route") {
        if (msg.hint?.raw === "Bob Wang") return new Promise(() => {});
        return { value: { route: CHATGPT_ROUTE, aliases: [], alias: "" } };
      }
      if (msg.type === "open") {
        if (msg.query) return new Promise((r) => { resolveAliceOpen = r; });
        return { value: { xml: "<spine_context>init</spine_context>", characters: 35, sections: {}, account: CHATGPT_ROUTE } };
      }
      return { value: {} };
    });
    try {
      const { editor, submitBtn, profileBtn } = env.buildChatGPTComposer({ hydrated: true, draft: "Alice private draft" });
      loadContentScripts();
      await new Promise((r) => setTimeout(r, 20));

      let clicked = 0;
      submitBtn._onClick = () => { clicked++; };
      env.window.dispatch("keydown", { type: "keydown", key: "Enter", isTrusted: true, target: editor, preventDefault() {}, stopImmediatePropagation() {} });
      await new Promise((r) => setTimeout(r, 10));

      // Switch to Bob; resize triggers scan() -> identify(Bob) which clears account while Bob's route stays pending.
      profileBtn.textContent = "Bob Wang\nPlus";
      env.window.dispatch("resize", {});
      resolveAliceOpen({ value: { xml: "<spine_context>alice</spine_context>", characters: 36, sections: {}, account: CHATGPT_ROUTE } });
      await new Promise((r) => setTimeout(r, 30));

      assert.equal(clicked, 0, "must never submit Alice draft into Bob account while Bob route is pending");
      assert.equal(editor.innerText, "Alice private draft");
      const statusText = env.document.querySelector("#swc-capsule")._testShadow.querySelector("output").textContent;
      assert.equal(statusText, "账号已切换，请重新发送");
    } finally {
      env.restore();
    }
  }

  // 2. SPA navigation (popstate -> scan()) during the post-prepend setTimeout(0) yield rolls back only the original target
  // and never strips an unrelated <spine_context> draft from a newly mounted editor on the destination route.
  {
    const env = createFakeDOM();
    env.install(async (msg) => {
      if (msg.type === "route") return { value: { route: CHATGPT_ROUTE, aliases: [], alias: "" } };
      if (msg.type === "open") {
        const xml = `<spine_context q="${msg.query || "init"}">nav-test</spine_context>`;
        return { value: { xml, characters: xml.length, sections: {}, account: CHATGPT_ROUTE } };
      }
      return { value: {} };
    });
    try {
      const { form, editor, submitBtn } = env.buildChatGPTComposer({ hydrated: true, draft: "Navigate during yield" });
      loadContentScripts();
      await new Promise((r) => setTimeout(r, 20));

      let clicked = 0;
      submitBtn._onClick = () => { clicked++; };
      let nextEditor = null;
      const existingDraftOnDest = "<spine_context>user-saved-draft</spine_context>\n\nKeep me intact";
      editor.addEventListener("input", () => {
        if (nextEditor) return;
        // Simulate SPA route transition mounting a distinct editor carrying its own <spine_context> prefix.
        Promise.resolve().then(() => {
          form.hidden = true;
          const dest = env.buildChatGPTComposer({ hydrated: true, draft: existingDraftOnDest });
          nextEditor = dest.editor;
          env.location.pathname = "/g/g-other";
          env.window.dispatch("popstate", {});
        });
      });

      env.window.dispatch("keydown", { type: "keydown", key: "Enter", isTrusted: true, target: editor, preventDefault() {}, stopImmediatePropagation() {} });
      await new Promise((r) => setTimeout(r, 40));

      assert.equal(clicked, 0, "must cancel submit after SPA navigation during macrotask yield");
      assert.equal(editor.innerText, "Navigate during yield", "must roll back uncommitted <spine_context> on original target");
      assert.equal(nextEditor?.innerText, existingDraftOnDest, "must never strip <spine_context> from newly mounted destination editor");
    } finally {
      env.restore();
    }
  }

  // 3. Stale static preview returning after dynamic submit open must not overwrite capsule lens,
  // while an in-flight configure('change') response must still be applied (not dropped by openGeneration).
  {
    const env = createFakeDOM();
    let resolveStaticOpen = null;
    let resolveChangeOff = null;
    env.install(async (msg) => {
      if (msg.type === "route") return { value: { route: CHATGPT_ROUTE, aliases: [], alias: "" } };
      if (msg.type === "change") {
        return new Promise((r) => {
          resolveChangeOff = () => r({ value: { route: { ...CHATGPT_ROUTE, inject_mode: "off" }, aliases: [], alias: "" } });
        });
      }
      if (msg.type === "open") {
        if (!msg.query) return new Promise((r) => { resolveStaticOpen = r; });
        const xml = `<spine_context q="${msg.query}">dynamic-ranked</spine_context>`;
        return { value: { xml, characters: xml.length, sections: { trunk_included: 1 }, account: CHATGPT_ROUTE } };
      }
      return { value: {} };
    });
    try {
      const { editor, paragraph, submitBtn } = env.buildChatGPTComposer({ hydrated: true, draft: "" });
      loadContentScripts();
      await new Promise((r) => setTimeout(r, 20));
      assert.ok(resolveStaticOpen, "initial static preview open should be in flight");

      const shadow = env.document.querySelector("#swc-capsule")._testShadow;
      const modeSelect = shadow.querySelector('select[aria-label="注入模式"]');
      modeSelect.value = "off";
      const applyBtn = shadow.querySelectorAll("section button").find((b) => b.textContent === "应用");
      applyBtn.onclick({ isTrusted: true });
      await new Promise((r) => setTimeout(r, 5));
      assert.ok(resolveChangeOff, "configure('change') should be in flight");

      paragraph.textContent = "Dynamic question";
      const done = new Promise((resolve) => { submitBtn._onClick = resolve; });
      env.window.dispatch("keydown", { type: "keydown", key: "Enter", isTrusted: true, target: editor, preventDefault() {}, stopImmediatePropagation() {} });
      await done;

      resolveStaticOpen({ value: { xml: "<spine_context>stale-static</spine_context>", characters: 43, sections: {}, account: CHATGPT_ROUTE } });
      await new Promise((r) => setTimeout(r, 15));

      const previewEl = shadow.querySelector("#preview pre");
      assert.match(previewEl.textContent, /dynamic-ranked/);
      assert.doesNotMatch(previewEl.textContent, /stale-static/);

      resolveChangeOff();
      await new Promise((r) => setTimeout(r, 15));
      assert.equal(shadow.querySelector("#chip strong").textContent, "off", "in-flight configure('change') must not be dropped by submit openGeneration");
      assert.equal(previewEl.textContent, "");
    } finally {
      env.restore();
    }
  }
});
