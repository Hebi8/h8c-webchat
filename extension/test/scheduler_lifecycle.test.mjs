import test from "node:test";
import assert from "node:assert/strict";

import { createPairingTracker } from "../background/daemon_client.mjs";
import {
  createMemoryWatermarkTracker,
  createSiteLimiter,
  syncSingleStream,
} from "../background/sync_scheduler.mjs";
import { createWsClient } from "../background/ws_client.mjs";
import { createMemoryStorage } from "./helpers.mjs";

test("watermark tracker skips already-synced === sinceMs item, fetches same-second sibling, refreshes running, and respects 404 clamp", async () => {
  const watermarkTracker = createMemoryWatermarkTracker();
  const fetched = [];
  const cursors = [];

  const runSync = async (items, cursorWatermark, runningKeys = new Set(), failID = "") => {
    const saved = [];
    await syncSingleStream({
      daemonCall: async (p, _m, body) => {
        if (p === "sync/cursors") saved.push(body);
        return {};
      },
      provider: "chatgpt",
      stream: "history",
      connectSource: async () => ({
        identity: "a@example.org",
        label: "a",
        async list() {
          return items;
        },
        async read(meta) {
          fetched.push(meta.conv_id);
          if (meta.conv_id === failID) throw new Error("not_found");
          return { ...meta, messages: [] };
        },
      }),
      identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
      cursors: cursorWatermark
        ? [{ provider: "chatgpt", account_key: "chatgpt:acct1", stream: "history", watermark_ms: cursorWatermark, cooldown_until_ms: 0, status: "idle" }]
        : cursors,
      runningKeys,
      limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
      watermarkTracker,
    });
    return saved.at(-1);
  };

  // Cycle 1: syncs c_a at 5000ms
  const c1 = await runSync([{ conv_id: "c_a", updated_at_ms: 5000 }], 0);
  assert.equal(c1.watermark_ms, 5000);
  assert.deepEqual(fetched, ["c_a"]);

  // Cycle 2: c_a unchanged at === sinceMs (5000) -> MUST skip!
  fetched.length = 0;
  const c2 = await runSync([{ conv_id: "c_a", updated_at_ms: 5000 }], 5000);
  assert.equal(c2.watermark_ms, 5000);
  assert.deepEqual(fetched, []);

  // Cycle 3: same-second sibling c_b at 5000 -> fetches c_b only, skips c_a
  fetched.length = 0;
  const c3 = await runSync([
    { conv_id: "c_a", updated_at_ms: 5000 },
    { conv_id: "c_b", updated_at_ms: 5000 },
  ], 5000);
  assert.equal(c3.watermark_ms, 5000);
  assert.deepEqual(fetched, ["c_b"]);

  // Cycle 4: c_a is now running at 5000 -> MUST still refresh c_a
  fetched.length = 0;
  await runSync(
    [
      { conv_id: "c_a", updated_at_ms: 5000 },
      { conv_id: "c_b", updated_at_ms: 5000 },
    ],
    5000,
    new Set(["chatgpt:acct1/chatgpt:c_a"]),
  );
  assert.deepEqual(fetched, ["c_a"]);

  // Cycle 5: 404 item at 6000 with newer completed item at 7000 clamps watermark to 5999
  fetched.length = 0;
  const c5 = await runSync([
    { conv_id: "c_404", updated_at_ms: 6000 },
    { conv_id: "c_7000", updated_at_ms: 7000 },
  ], 5000, new Set(), "c_404");
  assert.equal(c5.watermark_ms, 5999);
  assert.equal(c5.last_error, "1_not_found");

  // Cycle 6: same c_404 item is retried on next cycle
  fetched.length = 0;
  const c6 = await runSync([{ conv_id: "c_404", updated_at_ms: 6000 }], 5999);
  assert.equal(c6.watermark_ms, 6000);
  assert.deepEqual(fetched, ["c_404"]);
});

test("pairingTracker isolates pairingEpoch from WS reconnects and caches discovered accounts per epoch", () => {
  const tracker = createPairingTracker();
  const pairA = { endpoint: "http://127.0.0.1:17890", token: "tok_a" };
  const pairB = { endpoint: "http://127.0.0.1:17890", token: "tok_b" };

  assert.equal(tracker.syncPair(pairA), true);
  const epochA = tracker.getEpoch();
  assert.equal(tracker.syncPair({ ...pairA }), false);
  assert.equal(tracker.getEpoch(), epochA);

  tracker.setCachedAccount("chatgpt", "chatgpt:acct1", "alice", { account_key: "chatgpt:acct1", inject_mode: "auto" });
  assert.deepEqual(tracker.getCachedAccount("chatgpt", "chatgpt:acct1", "alice"), {
    account_key: "chatgpt:acct1",
    inject_mode: "auto",
  });
  assert.equal(tracker.getCachedAccount("chatgpt", "chatgpt:acct1", "alice2"), null);

  const staleCall = tracker.createDaemonCall(pairA, epochA);
  assert.equal(tracker.syncPair(pairB), true);
  assert.ok(tracker.getEpoch() > epochA);
  assert.equal(tracker.getCachedAccount("chatgpt", "chatgpt:acct1", "alice"), null);
  assert.throws(() => staleCall("sync/state"), /pairing_changed/);
});

test("wsClient reconnect is single-flight and clears leaked heartbeat timers on ready/close/error", async () => {
  await import("../content/shared.js");
  const sockets = [];
  let intervalSeq = 0;
  const activeIntervals = new Set();

  class FakeWebSocket {
    static CONNECTING = 0;
    static OPEN = 1;
    static CLOSED = 3;
    constructor(url) {
      this.url = url;
      this.readyState = FakeWebSocket.CONNECTING;
      this.closed = false;
      this.sent = [];
      sockets.push(this);
    }
    send(data) {
      this.sent.push(data);
    }
    close() {
      this.closed = true;
      this.readyState = FakeWebSocket.CLOSED;
    }
  }

  let readyCount = 0;
  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_1" },
  });
  const pairingTracker = createPairingTracker();
  const client = createWsClient({
    storage,
    pairingTracker,
    WebSocketImpl: FakeWebSocket,
    logWarn: () => {},
    onReady: () => { readyCount++; },
    setIntervalImpl: () => {
      const id = ++intervalSeq;
      activeIntervals.add(id);
      return id;
    },
    clearIntervalImpl: (id) => {
      activeIntervals.delete(id);
    },
  });

  // Concurrent reconnects must be single-flight and never close the CONNECTING socket.
  await Promise.all([client.reconnect(), client.reconnect()]);
  assert.equal(sockets.length, 1);
  assert.equal(sockets[0].closed, false);

  // Subsequent reconnect while CONNECTING reuses the existing socket.
  await client.reconnect();
  assert.equal(sockets.length, 1);

  // Double ready must clear the previous heartbeat timer.
  sockets[0].readyState = FakeWebSocket.OPEN;
  sockets[0].onmessage({ data: JSON.stringify({ type: "ready" }) });
  assert.equal(activeIntervals.size, 1);
  sockets[0].onmessage({ data: JSON.stringify({ type: "ready" }) });
  assert.equal(activeIntervals.size, 1);
  assert.equal(readyCount, 2);

  // onerror cleans up heartbeatTimer.
  sockets[0].onerror();
  assert.equal(activeIntervals.size, 0);
});

test("syncSingleStream rethrows pairing_changed without overwriting cursor with sync_error", async () => {
  const saved = [];
  await assert.rejects(
    () =>
      syncSingleStream({
        daemonCall: async (p, _m, body) => {
          if (p === "sync/cursors") {
            saved.push(body);
            throw new Error("pairing_changed");
          }
          return {};
        },
        provider: "chatgpt",
        stream: "history",
        connectSource: async () => ({
          identity: "a@example.org",
          label: "a",
          async list() { return []; },
          async read(m) { return m; },
        }),
        identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
        cursors: [],
        runningKeys: new Set(),
        limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
      }),
    /pairing_changed/,
  );
  assert.equal(saved.length, 1);
  assert.equal(saved[0].status, "syncing");
});

test("404 clamping and partial-error commit retain exact watermark ID sets from seenByTs", async () => {
  const watermarkTracker = createMemoryWatermarkTracker();
  const saved = [];

  // Run 1: c_a (5000) succeeds, c_b (5000) succeeds, c_404 (6000) returns not_found, c_7000 (7000) succeeds.
  // Watermark clamps to 5999 (empty ID set for 5999).
  await syncSingleStream({
    daemonCall: async (p, _m, body) => {
      if (p === "sync/cursors") saved.push(body);
      return {};
    },
    provider: "chatgpt",
    stream: "history",
    connectSource: async () => ({
      identity: "a@example.org",
      label: "a",
      async list() {
        return [
          { conv_id: "c_a", updated_at_ms: 5000 },
          { conv_id: "c_b", updated_at_ms: 5000 },
          { conv_id: "c_404", updated_at_ms: 6000 },
          { conv_id: "c_7000", updated_at_ms: 7000 },
        ];
      },
      async read(meta) {
        if (meta.conv_id === "c_404") throw new Error("not_found");
        return { ...meta, messages: [] };
      },
    }),
    identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
    cursors: [],
    runningKeys: new Set(),
    limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    watermarkTracker,
  });
  assert.equal(saved.at(-1).watermark_ms, 5999);
  assert.deepEqual([...(watermarkTracker.get("chatgpt|chatgpt:acct1|history")?.ids || [])], []);

  // Run 2: starting at 5999, c_p1 (6000) succeeds, then c_boom (6000) throws transient error ->
  // partial-error commit persists watermark 6000 WITH c_p1 retained!
  const saved2 = [];
  await syncSingleStream({
    daemonCall: async (p, _m, body) => {
      if (p === "sync/cursors") saved2.push(body);
      return {};
    },
    provider: "chatgpt",
    stream: "history",
    connectSource: async () => ({
      identity: "a@example.org",
      label: "a",
      async list() {
        return [
          { conv_id: "c_p1", updated_at_ms: 6000 },
          { conv_id: "c_boom", updated_at_ms: 6000 },
        ];
      },
      async read(meta) {
        if (meta.conv_id === "c_boom") throw new Error("provider_failure");
        return { ...meta, messages: [] };
      },
    }),
    identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
    cursors: [{ provider: "chatgpt", account_key: "chatgpt:acct1", stream: "history", watermark_ms: 5999, cooldown_until_ms: 0, status: "idle" }],
    runningKeys: new Set(),
    limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    watermarkTracker,
  });
  assert.equal(saved2.at(-1).watermark_ms, 6000);
  assert.equal(saved2.at(-1).status, "sync_error");
  assert.deepEqual([...(watermarkTracker.get("chatgpt|chatgpt:acct1|history")?.ids || [])], ["c_p1"]);

  // Run 3: c_p1 at 6000 is skipped while c_boom at 6000 is retried.
  const fetched3 = [];
  await syncSingleStream({
    daemonCall: async () => ({}),
    provider: "chatgpt",
    stream: "history",
    connectSource: async () => ({
      identity: "a@example.org",
      label: "a",
      async list() {
        return [
          { conv_id: "c_p1", updated_at_ms: 6000 },
          { conv_id: "c_boom", updated_at_ms: 6000 },
        ];
      },
      async read(meta) {
        fetched3.push(meta.conv_id);
        return { ...meta, messages: [] };
      },
    }),
    identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
    cursors: [{ provider: "chatgpt", account_key: "chatgpt:acct1", stream: "history", watermark_ms: 6000, cooldown_until_ms: 0, status: "idle" }],
    runningKeys: new Set(),
    limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    watermarkTracker,
  });
  assert.deepEqual(fetched3, ["c_boom"]);
});

test("invalidate('accounts') clears route cache and stale reqEpoch writes are ignored", () => {
  const tracker = createPairingTracker();
  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_a" });
  const epoch1 = tracker.getEpoch();
  tracker.setCachedAccount("gemini", "gemini:u0", "alice", { account_key: "gemini:u0", inject_mode: "auto" }, epoch1);

  tracker.invalidateAccountCache("sessions");
  assert.ok(tracker.getCachedAccount("gemini", "gemini:u0", "alice"));
  tracker.invalidateAccountCache("accounts");
  assert.equal(tracker.getCachedAccount("gemini", "gemini:u0", "alice"), null);

  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_b" });
  tracker.setCachedAccount("gemini", "gemini:u0", "alice", { account_key: "gemini:u0", inject_mode: "off" }, epoch1);
  assert.equal(tracker.getCachedAccount("gemini", "gemini:u0", "alice"), null);
});

test("invalid endpoint reconnect() rejects cleanly without unhandledRejection and isHealthy requires ready", async () => {
  await import("../content/shared.js");
  let unhandled = null;
  const onUnhandled = (err) => { unhandled = err; };
  process.once("unhandledRejection", onUnhandled);
  try {
    const storage = createMemoryStorage({
      pair: { endpoint: "https://example.com:17890", token: "tok_bad" },
    });
    const pairingTracker = createPairingTracker();
    const client = createWsClient({ storage, pairingTracker, logWarn: () => {} });
    await assert.rejects(() => client.reconnect(), /127\.0\.0\.1/);
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(unhandled, null);
    assert.equal(client.isHealthy(), false);
  } finally {
    process.removeListener("unhandledRejection", onUnhandled);
  }
});

test("service_worker triggerPull drains queued pull after an old-epoch failure", async () => {
  const prevChrome = globalThis.chrome;
  const prevFetch = globalThis.fetch;
  const prevWS = globalThis.WebSocket;
  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_1" },
  });
  let stateCalls = 0;

  globalThis.chrome = {
    runtime: { id: "test-ext", getURL: (p) => `chrome-extension://test-ext/${p}`, onMessage: { addListener: () => {} } },
    storage: { local: storage, onChanged: { addListener: () => {} } },
    alarms: { get: async () => ({}), create: async () => {}, onAlarm: { addListener: () => {} } },
  };
  globalThis.WebSocket = class FakeWS {
    static CONNECTING = 0;
    static OPEN = 1;
    constructor() { this.readyState = 0; }
    close() { this.readyState = 3; }
    send() {}
  };
  globalThis.fetch = async (url) => {
    if (String(url).includes("/api/v1/sync/state")) {
      stateCalls++;
      if (stateCalls === 1) throw new Error("network_blip");
      return Response.json({ cursors: [], running_keys: [], running_sessions: [] });
    }
    return Response.json({});
  };

  try {
    await import("../content/shared.js");
    const mod = await import(`../background/service_worker.js?t=${Date.now()}`);
    const p1 = mod.triggerPull("chatgpt");
    const p2 = mod.triggerPull("gemini");
    await Promise.allSettled([p1, p2]);
    assert.equal(stateCalls, 2);
  } finally {
    globalThis.chrome = prevChrome;
    globalThis.fetch = prevFetch;
    globalThis.WebSocket = prevWS;
  }
});

test("watermarkKey isolates wm_seen across distinct pairScope hashes without async clear races", () => {
  const tracker = createPairingTracker();
  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_one" });
  const scope1 = tracker.getPairScope();
  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_two" });
  const scope2 = tracker.getPairScope();

  assert.match(scope1, /^[0-9a-f]{8}$/);
  assert.match(scope2, /^[0-9a-f]{8}$/);
  assert.notEqual(scope1, scope2);
  assert.ok(!scope1.includes("tok_one"));
  assert.ok(!scope2.includes("tok_two"));
});

test("message_handler clears account cache on 401/403 from spine/open and guards reqEpoch captured at entry", async () => {
  const { createMessageHandler } = await import("../background/message_handler.mjs");
  const prevFetch = globalThis.fetch;
  const storage = createMemoryStorage({ pair: { endpoint: "http://127.0.0.1:17890", token: "tok_a" } });
  const tracker = createPairingTracker();
  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_a" });
  const { rememberBackgroundAccount } = await import("../background/accounts.mjs");
  const acct = await rememberBackgroundAccount(storage, "chatgpt", {
    slot: "default",
    identity: "alice@example.org",
    label: "alice",
  });
  tracker.setCachedAccount("chatgpt", acct.account_key, "alice", { account_key: acct.account_key });

  const extAPI = {
    runtime: { id: "ext-test", getURL: (p) => `chrome-extension://ext-test/${p}` },
  };
  const handler = createMessageHandler({
    extAPI,
    storage,
    pairingTracker: tracker,
    wsClient: { isConnected: () => false, close: () => {}, reconnect: async () => {} },
    limiters: { chatgpt: { clearCooldownReason: () => {} }, claude: { clearCooldownReason: () => {} } },
    cfClearedProviders: new Set(),
    triggerPull: async () => {},
    logWarn: () => {},
  });

  globalThis.fetch = async () => new Response("unauthorized", { status: 401 });
  try {
    await assert.rejects(
      () => handler(
        { type: "open", key: acct.account_key, hint: { fallback: "default", kind: "email", raw: "alice@example.org", label: "alice" } },
        { url: "https://chatgpt.com/", frameId: 0 },
      ),
      /令牌无效/,
    );
    assert.equal(tracker.getCachedAccount("chatgpt", acct.account_key, "alice"), null);
  } finally {
    globalThis.fetch = prevFetch;
  }
});

test("onReady same-epoch dedup never fires duplicate pull even when WS transitions from empty memory", async () => {
  const prevChrome = globalThis.chrome;
  const prevFetch = globalThis.fetch;
  const prevWS = globalThis.WebSocket;
  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_dedup" },
  });
  let stateCalls = 0;
  let lastWS = null;

  globalThis.chrome = {
    runtime: { id: "test-ext", getURL: (p) => `chrome-extension://test-ext/${p}`, onMessage: { addListener: () => {} } },
    storage: { local: storage, onChanged: { addListener: () => {} } },
    alarms: { get: async () => ({}), create: async () => {}, onAlarm: { addListener: () => {} } },
  };
  globalThis.WebSocket = class FakeWS {
    static CONNECTING = 0;
    static OPEN = 1;
    constructor() { this.readyState = 1; lastWS = this; }
    close() { this.readyState = 3; }
    send() {}
  };
  globalThis.fetch = async (url) => {
    if (String(url).includes("/api/v1/sync/state")) {
      stateCalls++;
      return Response.json({ cursors: [], running_keys: [], running_sessions: [] });
    }
    return Response.json({});
  };

  try {
    await import("../content/shared.js");
    const mod = await import(`../background/service_worker.js?dedup=${Date.now()}`);
    await mod.triggerPull("chatgpt");
    assert.equal(stateCalls, 1);
    lastWS?.onmessage?.({ data: JSON.stringify({ type: "ready" }) });
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(stateCalls, 1);
  } finally {
    lastWS?.onclose?.();
    globalThis.chrome = prevChrome;
    globalThis.fetch = prevFetch;
    globalThis.WebSocket = prevWS;
  }
});

test("wsClient sends install_id/version/browser metadata and handles reload_extension, install_state, unpair", async () => {
  await import("../content/shared.js");
  const sockets = [];
  class FakeWS {
    static CONNECTING = 0;
    static OPEN = 1;
    static CLOSED = 3;
    constructor(url) {
      this.url = url;
      this.readyState = FakeWS.OPEN;
      this.sent = [];
      sockets.push(this);
    }
    send(data) { this.sent.push(JSON.parse(data)); }
    close() { this.readyState = FakeWS.CLOSED; }
  }

  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_meta" },
    install_id: "swci_fixed01",
    install_meta: { browser_id: "safari", browser_label: "Safari", enabled: true },
  });
  const tracker = createPairingTracker();
  let reloaded = 0;
  let lastEnabled = null;
  let unpaired = 0;

  const client = createWsClient({
    extAPI: { runtime: { getManifest: () => ({ version: "0.2.0" }), reload: () => { reloaded++; } } },
    storage,
    pairingTracker: tracker,
    WebSocketImpl: FakeWS,
    logWarn: () => {},
    onInstallState: (en) => { lastEnabled = en; },
    onUnpair: () => { unpaired++; },
  });

  await client.reconnect();
  sockets[0].onopen();
  assert.equal(sockets[0].sent.length, 1);
  assert.deepEqual(sockets[0].sent[0], {
    type: "auth",
    token: "tok_meta",
    client: "extension",
    install_id: "swci_fixed01",
    version: "0.2.0",
    browser_id: "safari",
    browser_label: "Safari",
  });

  sockets[0].onmessage({ data: JSON.stringify({ type: "install_state", enabled: false }) });
  sockets[0].onmessage({ data: JSON.stringify({ type: "reload_extension" }) });
  sockets[0].onmessage({ data: JSON.stringify({ type: "unpair" }) });
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(lastEnabled, false);
  assert.equal(reloaded, 1);
  assert.equal(unpaired, 1);
  client.close();
});

test("message_handler auto_pair exchanges ticket, persists pair+install_meta, and sends X-Spine-Install-ID", async () => {
  await import("../content/shared.js");
  const { createMessageHandler } = await import("../background/message_handler.mjs");
  const prevFetch = globalThis.fetch;
  const storage = createMemoryStorage();
  const tracker = createPairingTracker();
  let reconnected = 0;
  const seenHeaders = [];

  const extAPI = {
    runtime: {
      id: "ext-pair",
      getManifest: () => ({ version: "0.1.0" }),
      getURL: (p) => `chrome-extension://ext-pair/${p}`,
    },
  };
  const handler = createMessageHandler({
    extAPI,
    storage,
    pairingTracker: tracker,
    wsClient: { isConnected: () => true, close: () => {}, reconnect: async () => { reconnected++; } },
    limiters: { chatgpt: { clearCooldownReason: () => {} }, claude: { clearCooldownReason: () => {} } },
    cfClearedProviders: new Set(),
    triggerPull: async () => {},
    logWarn: () => {},
  });

  globalThis.fetch = async (url, init) => {
    seenHeaders.push({ url: String(url), headers: init?.headers || {}, body: init?.body ? JSON.parse(init.body) : null });
    if (String(url).endsWith("/api/v1/ext/pair/exchange")) {
      return Response.json({
        endpoint: "http://127.0.0.1:17890",
        token: "tok_exchanged",
        browser_id: "chrome",
        browser_label: "Google Chrome",
        enabled: true,
      });
    }
    return Response.json({ snapshot_rev: 7 });
  };

  try {
    // Reject non-/ext/pair origin.
    await assert.rejects(
      () => handler({ type: "auto_pair", endpoint: "http://127.0.0.1:17890", ticket: "swcp_1" }, { url: "https://evil.example/ext/pair", frameId: 0 }),
      /非法配对来源/,
    );

    const paired = await handler(
      { type: "auto_pair", endpoint: "http://127.0.0.1:17890", ticket: "swcp_valid", browser_id: "chrome" },
      { url: "http://127.0.0.1:17890/ext/pair?browser=chrome#ticket=swcp_valid", frameId: 0 },
    );
    assert.equal(paired.browser_id, "chrome");
    assert.equal(paired.browser_label, "Google Chrome");
    assert.match(paired.install_id, /^swci_[0-9a-f]{24}$/);
    assert.equal(reconnected, 1);
    assert.equal(storage.data.pair.token, "tok_exchanged");
    assert.equal(storage.data.install_meta.browser_label, "Google Chrome");

    // Subsequent daemon call includes X-Spine-Install-ID header.
    const rev = await handler({ type: "status" }, { url: "chrome-extension://ext-pair/popup/popup.html" });
    assert.equal(rev, 7);
    assert.equal(seenHeaders.at(-1).headers["X-Spine-Install-ID"], paired.install_id);
  } finally {
    globalThis.fetch = prevFetch;
  }
});

test("pausing mid-sync aborts in-flight work without advancing cursor or watermark, and resume retries both sessions", async () => {
  const watermarkTracker = createMemoryWatermarkTracker();
  const tracker = createPairingTracker();
  tracker.syncPair({ endpoint: "http://127.0.0.1:17890", token: "tok_pause" });
  tracker.setInstallID("swci_pause01");

  const ingested = [];
  const savedCursors = [];
  let pausedOnDaemon = false;

  const items = [
    { conv_id: "c_p1", updated_at_ms: 10000 },
    { conv_id: "c_p2", updated_at_ms: 12000 },
  ];

  // Run 1: daemon returns paused:true on POST sessions -> must abort with install_paused
  // without advancing watermark or writing idle cursor.
  pausedOnDaemon = true;
  await assert.rejects(
    () =>
      syncSingleStream({
        daemonCall: async (p, m, body) => {
          if (p === "sync/cursors" && m === "PUT") {
            if (pausedOnDaemon && body.status === "idle") {
              savedCursors.push(body);
            }
            return { ok: true };
          }
          if (p === "sessions" && m === "POST") {
            if (pausedOnDaemon) return { ok: true, paused: true };
            ingested.push(body.conv_id);
            return { ok: true };
          }
          return {};
        },
        provider: "chatgpt",
        stream: "history",
        connectSource: async () => ({
          identity: "u@example.org",
          label: "u",
          async list() { return items; },
          async read(meta) { return { ...meta, messages: [] }; },
        }),
        identifyAccount: async () => ({ account_key: "chatgpt:u1", label: "u" }),
        cursors: [],
        runningKeys: new Set(),
        limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
        watermarkTracker,
        signal: tracker.getSignal(),
      }),
    /install_paused/,
  );
  assert.deepEqual(ingested, []);
  assert.equal(savedCursors.length, 0, "must NOT save idle cursor when paused");
  assert.equal(watermarkTracker.get("chatgpt|chatgpt:u1|history"), null, "must NOT advance watermark when paused");

  // Run 2: mid-flight setEnabled(false) aborts signal immediately before sessions post.
  const midSignal = tracker.getSignal();
  tracker.setEnabled(false);
  assert.equal(midSignal.aborted, true);
  assert.equal(midSignal.reason?.message, "install_paused");

  // Run 3: resume (setEnabled(true) + daemon unpaused) retries BOTH sessions cleanly!
  tracker.setEnabled(true);
  pausedOnDaemon = false;
  await syncSingleStream({
    daemonCall: async (p, m, body) => {
      if (p === "sync/cursors" && m === "PUT") {
        savedCursors.push(body);
        return body;
      }
      if (p === "sessions" && m === "POST") {
        ingested.push(body.conv_id);
        return { ok: true };
      }
      return {};
    },
    provider: "chatgpt",
    stream: "history",
    connectSource: async () => ({
      identity: "u@example.org",
      label: "u",
      async list() { return items; },
      async read(meta) { return { ...meta, messages: [] }; },
    }),
    identifyAccount: async () => ({ account_key: "chatgpt:u1", label: "u" }),
    cursors: [],
    runningKeys: new Set(),
    limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    watermarkTracker,
    signal: tracker.getSignal(),
  });
  assert.deepEqual(ingested, ["c_p1", "c_p2"]);
  assert.equal(savedCursors.at(-1).status, "idle");
  assert.equal(savedCursors.at(-1).watermark_ms, 12000);
});

test("persistent 404: 3-cycle advance, >64 gaps, initial ms=0 recovery, and versioned timestamps", async () => {
  const run = async (wm, acct, sinceMs, items, failFn) => {
    const saved = [];
    await syncSingleStream({
      daemonCall: async (p, m, body) => (p === "sync/cursors" && m === "PUT" ? saved.push(body) : {}),
      provider: "chatgpt",
      stream: "history",
      connectSource: async () => ({
        identity: `${acct}@example.org`,
        label: acct,
        list: async () => items,
        read: async (m) => { if (failFn(m)) throw new Error("not_found"); return { ...m, messages: [] }; },
      }),
      identifyAccount: async () => ({ account_key: `chatgpt:${acct}`, label: acct }),
      cursors: sinceMs > 0 ? [{ provider: "chatgpt", account_key: `chatgpt:${acct}`, stream: "history", watermark_ms: sinceMs, cooldown_until_ms: 0 }] : [],
      runningKeys: new Set(),
      limiter: createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} }),
      watermarkTracker: wm,
    });
    return saved.at(-1);
  };

  // (1) Standard 3-cycle progression past 404 at 6000.
  const wm1 = createMemoryWatermarkTracker();
  const items1 = [{ conv_id: "c_404", updated_at_ms: 6000 }, { conv_id: "c_ok", updated_at_ms: 7000 }];
  assert.equal((await run(wm1, "u1", 5000, items1, (m) => m.conv_id === "c_404")).watermark_ms, 5999);
  assert.equal((await run(wm1, "u1", 5999, items1, (m) => m.conv_id === "c_404")).watermark_ms, 5999);
  const c3 = await run(wm1, "u1", 5999, items1, (m) => m.conv_id === "c_404");
  assert.equal(c3.watermark_ms, 7000);
  assert.equal(c3.last_error, "");

  // (2) >64 missing items advance cleanly under bounded 64-key storage (sliding window for distinct ts, 3-cycle bucket for ties).
  const wm65 = createMemoryWatermarkTracker();
  const items65 = [...Array.from({ length: 65 }, (_, i) => ({ conv_id: `m_${i}`, updated_at_ms: 1000 + i })), { conv_id: "ok", updated_at_ms: 2000 }];
  const fail65 = (m) => m.conv_id !== "ok";
  assert.equal((await run(wm65, "u65", 500, items65, fail65)).watermark_ms, 999);
  assert.equal((await run(wm65, "u65", 999, items65, fail65)).watermark_ms, 999);
  assert.equal((await run(wm65, "u65", 999, items65, fail65)).watermark_ms, 1063);
  assert.equal((await run(wm65, "u65", 1063, items65, fail65)).watermark_ms, 1063);
  assert.equal((await run(wm65, "u65", 1063, items65, fail65)).watermark_ms, 2000);

  const wmTie = createMemoryWatermarkTracker();
  const itemsTie = [...Array.from({ length: 65 }, (_, i) => ({ conv_id: `t_${i}`, updated_at_ms: 1000 })), { conv_id: "ok", updated_at_ms: 2000 }];
  assert.equal((await run(wmTie, "utie", 500, itemsTie, fail65)).watermark_ms, 999);
  assert.equal((await run(wmTie, "utie", 999, itemsTie, fail65)).watermark_ms, 999);
  assert.equal((await run(wmTie, "utie", 999, itemsTie, fail65)).watermark_ms, 2000);

  // (3) Initial ms=0 recovery clears stale notFound; updated timestamp (1000 -> 2000) starts at tries=1.
  const wmInit = createMemoryWatermarkTracker();
  assert.equal((await run(wmInit, "u0", 0, [{ conv_id: "c_404", updated_at_ms: 1000 }], () => true)).watermark_ms, 0);
  assert.equal((await run(wmInit, "u0", 0, [{ conv_id: "c_404", updated_at_ms: 1000 }], () => true)).watermark_ms, 0);
  assert.equal((await run(wmInit, "u0", 0, [{ conv_id: "c_404", updated_at_ms: 2000 }], () => true)).watermark_ms, 0);
  assert.equal((await run(wmInit, "u0", 0, [{ conv_id: "c_404", updated_at_ms: 1000 }], () => false)).watermark_ms, 1000);
  assert.equal(wmInit.get("chatgpt|chatgpt:u0|history")?.notFound?.["c_404@1000"], undefined);

  // (4) Running-session refresh recovery clears prior 404 strikes even when a later step fails.
  const wmRun = createMemoryWatermarkTracker();
  assert.equal((await run(wmRun, "ur", 0, [{ conv_id: "c_run", updated_at_ms: 1000 }], () => true)).watermark_ms, 0);
  assert.equal((await run(wmRun, "ur", 0, [{ conv_id: "c_run", updated_at_ms: 1000 }], () => true)).watermark_ms, 0);
  await syncSingleStream({
    daemonCall: async (p) => { if (p.startsWith("subsessions/pending")) throw new Error("boom"); return {}; },
    provider: "gemini",
    stream: "history:u0",
    connectSource: async () => ({ identity: "ur@example.org", label: "ur", list: async () => [], read: async (m) => ({ ...m, messages: [] }) }),
    identifyAccount: async () => ({ account_key: "gemini:ur", label: "ur" }),
    cursors: [],
    runningKeys: new Set(["gemini:ur/gemini:c_run"]),
    limiter: createSiteLimiter("gemini", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    watermarkTracker: wmRun,
  });
  assert.equal(wmRun.get("gemini|gemini:ur|history:u0"), null);
});

test("limiter preserves install_paused abort reason and paused route skips PUT accounts", async () => {
  const ac = new AbortController();
  ac.abort(new Error("install_paused"));
  const lim = createSiteLimiter("chatgpt", { now: () => 1_766_000_000_000, sleep: async () => {} });
  await assert.rejects(() => lim.request("https://chatgpt.com/x", {}, ac.signal), /install_paused/);

  await import("../content/shared.js");
  const { createMessageHandler } = await import("../background/message_handler.mjs");
  const origFetch = globalThis.fetch;
  let daemonWrites = 0;
  globalThis.fetch = async () => { daemonWrites++; return { ok: true, status: 200, json: async () => ({}) }; };
  try {
    const tracker = createPairingTracker();
    tracker.setEnabled(false);
    const handler = createMessageHandler({
      extAPI: { runtime: { getURL: (p) => `chrome-extension://id/${p}` } },
      storage: createMemoryStorage({ pair: { endpoint: "http://127.0.0.1:17890", token: "tok_p" } }),
      pairingTracker: tracker,
      wsClient: { isConnected: () => false, reconnect: async () => {}, close: () => {} },
      limiters: { chatgpt: lim, claude: lim, gemini: lim },
      cfClearedProviders: new Set(),
      triggerPull: async () => {},
      logWarn: () => {},
    });
    const res = await handler(
      { type: "route", hint: { kind: "email", raw: "a@example.org", label: "a" } },
      { url: "https://chatgpt.com/", frameId: 0 },
    );
    assert.equal(res.route, null);
    assert.equal(daemonWrites, 0);
  } finally {
    globalThis.fetch = origFetch;
  }
});
