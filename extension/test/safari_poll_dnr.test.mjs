import test from "node:test";
import assert from "node:assert/strict";

import { createPairingTracker, ensureGeminiSessionDNR } from "../background/daemon_client.mjs";
import { createWsClient } from "../background/ws_client.mjs";
import { createMemoryStorage } from "./helpers.mjs";

test("wsClient uses HTTP long-poll immediately on safari-web-extension: and resolves reconnect after handshake", async () => {
  await import("../content/shared.js");
  let wsConstructed = 0;
  class ForbiddenWS {
    constructor() {
      wsConstructed++;
      throw new Error("ws should not be used in Safari");
    }
  }

  const calls = [];
  let secondPollRelease = null;
  let secondPollAborted = false;
  let readySignals = [];
  let pullProviders = [];
  let installStates = [];
  let invalidated = [];
  let reloaded = 0;
  let unpaired = 0;

  const fetchImpl = async (url, init) => {
    const body = JSON.parse(init.body);
    calls.push({ url: String(url), headers: init.headers, body });
    if (calls.length === 1) {
      return Response.json({
        events: [{ type: "ready", enabled: true }],
      });
    }
    if (calls.length === 2) {
      return Response.json({
        events: [
          { type: "pull", provider: "gemini" },
          { type: "invalidate", topic: "accounts" },
          { type: "install_state", enabled: false },
          { type: "reload_extension" },
        ],
      });
    }
    return new Promise((resolve, reject) => {
      secondPollRelease = resolve;
      init.signal?.addEventListener("abort", () => {
        secondPollAborted = true;
        reject(new Error("aborted"));
      });
    });
  };

  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_safari" },
    install_id: "swci_safari_01",
  });
  const tracker = createPairingTracker();
  const client = createWsClient({
    extAPI: { runtime: { getManifest: () => ({ version: "0.2.1" }), reload: () => { reloaded++; } } },
    storage,
    pairingTracker: tracker,
    WebSocketImpl: ForbiddenWS,
    fetchImpl,
    loc: { protocol: "safari-web-extension:" },
    pollWaitMs: 25000,
    pollRetryMs: 50,
    logWarn: () => {},
    onReady: (info) => { readySignals.push(info); },
    onPull: (p) => { pullProviders.push(p); },
    onInvalidate: (t) => { invalidated.push(t); },
    onInstallState: (en) => { installStates.push(en); },
    onUnpair: () => { unpaired++; },
  });

  await client.reconnect({ newlyPaired: true });
  assert.equal(wsConstructed, 0);
  assert.equal(client.isConnected(), true);
  assert.equal(client.isHealthy(), true);
  assert.equal(calls[0].url, "http://127.0.0.1:17890/api/v1/ext/poll");
  assert.equal(calls[0].headers.Authorization, "Bearer tok_safari");
  assert.equal(calls[0].headers["X-Spine-Install-ID"], "swci_safari_01");
  assert.deepEqual(calls[0].body, {
    install_id: "swci_safari_01",
    version: "0.2.1",
    browser_id: "safari",
    browser_label: "Safari",
    handshake: true,
    wait_ms: 0,
  });

  await new Promise((r) => setTimeout(r, 25));
  assert.equal(calls.length >= 2, true);
  assert.equal(calls[1].body.handshake, false);
  assert.equal(calls[1].body.wait_ms, 25000);
  assert.deepEqual(readySignals, [{ newlyPaired: true }]);
  assert.deepEqual(pullProviders, ["gemini"]);
  assert.deepEqual(invalidated, ["accounts"]);
  assert.deepEqual(installStates, [true, false]);
  assert.equal(reloaded, 1);

  client.close();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(client.isConnected(), false);
  assert.equal(client.isHealthy(), false);
  assert.equal(secondPollAborted, true);
  assert.equal(unpaired, 0);
  if (secondPollRelease) secondPollRelease(Response.json({ events: [] }));
});

test("wsClient falls back to HTTP long-poll when WebSocket constructor throws or fails before ready", async () => {
  await import("../content/shared.js");

  // Case 1: synchronous WebSocket constructor failure falls back before reconnect() resolves.
  {
    const pollBodies = [];
    class ThrowingWS {
      constructor() {
        throw new Error("SecurityError: blocked ws://");
      }
    }
    const fetchImpl = async (_url, init) => {
      pollBodies.push(JSON.parse(init.body));
      if (pollBodies.length === 1) {
        return Response.json({ events: [{ type: "ready", enabled: true }] });
      }
      return new Promise((_, reject) => {
        init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
      });
    };
    const storage = createMemoryStorage({
      pair: { endpoint: "http://127.0.0.1:17890", token: "tok_fb1" },
      install_id: "swci_fb1",
    });
    const client = createWsClient({
      storage,
      pairingTracker: createPairingTracker(),
      WebSocketImpl: ThrowingWS,
      fetchImpl,
      loc: { protocol: "chrome-extension:" },
      logWarn: () => {},
    });
    await client.reconnect();
    assert.equal(client.isConnected(), true);
    assert.equal(client.isHealthy(), true);
    assert.equal(pollBodies[0].handshake, true);
    client.close();
  }

  // Case 2: WebSocket fires onerror/onclose before ready -> falls back to HTTP long-poll and dispatches unpair.
  {
    let createdWS = null;
    class FailingWS {
      static CONNECTING = 0;
      static OPEN = 1;
      static CLOSED = 3;
      constructor() {
        this.readyState = FailingWS.CONNECTING;
        createdWS = this;
      }
      send() {}
      close() { this.readyState = FailingWS.CLOSED; }
    }
    let pollCalls = 0;
    let unpaired = 0;
    const fetchImpl = async (_url, init) => {
      pollCalls++;
      if (pollCalls === 1) {
        return Response.json({ events: [{ type: "ready", enabled: true }] });
      }
      if (pollCalls === 2) {
        return Response.json({ events: [{ type: "unpair" }] });
      }
      return new Promise((_, reject) => {
        init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
      });
    };
    const storage = createMemoryStorage({
      pair: { endpoint: "http://127.0.0.1:17890", token: "tok_fb2" },
      install_id: "swci_fb2",
    });
    const client = createWsClient({
      storage,
      pairingTracker: createPairingTracker(),
      WebSocketImpl: FailingWS,
      fetchImpl,
      loc: { protocol: "chrome-extension:" },
      logWarn: () => {},
      onUnpair: () => { unpaired++; },
    });
    await client.reconnect();
    createdWS.onerror();
    createdWS.onclose();
    await new Promise((r) => setTimeout(r, 30));
    assert.equal(pollCalls, 2);
    assert.equal(unpaired, 1);
    assert.equal(client.isConnected(), false);
  }
});

test("ensureGeminiSessionDNR omits initiatorDomains/tabIds for Safari and retries minimal condition on DNR error", async () => {
  // 1. Safari runtime.id with spaces/parens omits initiatorDomains and tabIds immediately.
  const safariCalls = [];
  await ensureGeminiSessionDNR(
    {
      runtime: { id: "com.hebi8.spine-client.Extension (TEAMID1234)" },
      tabs: { TAB_ID_NONE: -1 },
      declarativeNetRequest: {
        updateSessionRules: async (req) => {
          safariCalls.push(req);
        },
      },
    },
    { protocol: "safari-web-extension:" },
  );
  assert.equal(safariCalls.length, 1);
  assert.deepEqual(safariCalls[0].addRules[0].condition, {
    urlFilter: "|https://gemini.google.com/_/BardChatUi/data/",
    resourceTypes: ["xmlhttprequest", "other"],
  });

  // 2. Chromium runtime.id retries with minimal condition when updateSessionRules rejects tabIds.
  const retryCalls = [];
  await ensureGeminiSessionDNR(
    {
      runtime: { id: "abcdefghijklmnopabcdefghijklmnop" },
      tabs: { TAB_ID_NONE: -1 },
      declarativeNetRequest: {
        updateSessionRules: async (req) => {
          retryCalls.push(req);
          if (req.addRules[0].condition.tabIds) {
            throw new Error("tabIds is unsupported");
          }
        },
      },
    },
    { protocol: "chrome-extension:" },
  );
  assert.equal(retryCalls.length, 2);
  assert.deepEqual(retryCalls[0].addRules[0].condition.initiatorDomains, ["abcdefghijklmnopabcdefghijklmnop"]);
  assert.deepEqual(retryCalls[0].addRules[0].condition.tabIds, [-1]);
  assert.deepEqual(retryCalls[1].addRules[0].condition, {
    urlFilter: "|https://gemini.google.com/_/BardChatUi/data/",
    resourceTypes: ["xmlhttprequest", "other"],
  });

  // 3. Persistent DNR errors are swallowed so worker bootstrap never crashes.
  await assert.doesNotReject(() =>
    ensureGeminiSessionDNR(
      {
        runtime: { id: "abcdefghijklmnopabcdefghijklmnop" },
        declarativeNetRequest: {
          updateSessionRules: async () => {
            throw new Error("DNR disabled");
          },
        },
      },
      { protocol: "chrome-extension:" },
    ),
  );
});

test("wsClient poll loop re-handshakes after daemon outage to re-sync enabled state", async () => {
  await import("../content/shared.js");
  const bodies = [];
  const states = [];
  let callNum = 0;

  const fetchImpl = async (_url, init) => {
    const body = JSON.parse(init.body);
    bodies.push(body);
    callNum += 1;
    if (callNum === 1) {
      // Initial handshake: install is paused.
      return Response.json({ events: [{ type: "ready", enabled: false }] });
    }
    if (callNum === 2) {
      // Simulate daemon restart / network error while paused.
      throw new Error("ECONNREFUSED");
    }
    if (callNum === 3) {
      // Daemon is back with enabled=true -> must receive handshake:true and re-sync!
      return Response.json({ events: [{ type: "ready", enabled: true }] });
    }
    return new Promise((_, reject) => {
      init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
    });
  };

  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_rehs" },
    install_id: "swci_rehs",
  });
  const client = createWsClient({
    storage,
    pairingTracker: createPairingTracker(),
    fetchImpl,
    loc: { protocol: "safari-web-extension:" },
    pollWaitMs: 25000,
    pollRetryMs: 15,
    logWarn: () => {},
    onInstallState: (en) => { states.push(en); },
  });

  await client.reconnect();
  await new Promise((r) => setTimeout(r, 60));

  assert.equal(bodies.length >= 3, true);
  assert.equal(bodies[0].handshake, true);
  assert.equal(bodies[1].handshake, false);
  assert.equal(bodies[2].handshake, true, "recovery poll after outage must re-handshake");
  assert.equal(bodies[2].wait_ms, 0);
  assert.deepEqual(states, [false, true]);
  assert.equal(client.isConnected(), true);
  assert.equal(client.isHealthy(), true);
  client.close();
});

test("stale reconnect with delayed install_meta read never clobbers a newer newlyPaired connection", async () => {
  await import("../content/shared.js");
  let releaseOldMeta = null;
  let metaCalls = 0;
  const baseStorage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_old" },
    install_id: "swci_race",
    install_meta: { browser_id: "safari", browser_label: "Safari" },
  });
  const racingStorage = {
    async get(key) {
      if (key === "install_meta") {
        metaCalls += 1;
        if (metaCalls === 1) {
          await new Promise((resolve) => { releaseOldMeta = resolve; });
        }
      }
      return baseStorage.get(key);
    },
    set: (items) => baseStorage.set(items),
    remove: (key) => baseStorage.remove(key),
  };

  const seenTokens = [];
  const fetchImpl = async (_url, init) => {
    seenTokens.push(init.headers.Authorization);
    const body = JSON.parse(init.body);
    if (body.handshake) {
      return Response.json({ events: [{ type: "ready", enabled: true }] });
    }
    return new Promise((_, reject) => {
      init.signal?.addEventListener("abort", () => reject(new Error("aborted")));
    });
  };

  const tracker = createPairingTracker();
  const client = createWsClient({
    storage: racingStorage,
    pairingTracker: tracker,
    fetchImpl,
    loc: { protocol: "safari-web-extension:" },
    pollWaitMs: 25000,
    logWarn: () => {},
  });

  // Start old reconnect() which stalls on storage.get("install_meta").
  const oldReconnect = client.reconnect();
  await new Promise((r) => setTimeout(r, 10));
  assert.ok(releaseOldMeta, "expected old reconnect to be waiting on install_meta");

  // User completes a fresh pairing with tok_new while old reconnect is still pending.
  await baseStorage.set({ pair: { endpoint: "http://127.0.0.1:17890", token: "tok_new" } });
  await client.reconnect({ newlyPaired: true });
  assert.equal(client.isConnected(), true);
  assert.equal(client.isHealthy(), true);

  // Now let the stale reconnect's install_meta read resolve -> must be silently discarded!
  releaseOldMeta();
  await oldReconnect;
  await new Promise((r) => setTimeout(r, 20));

  assert.equal(client.isConnected(), true);
  assert.equal(client.isHealthy(), true);
  assert.equal(seenTokens.every((t) => t === "Bearer tok_new"), true, `unexpected tokens: ${seenTokens.join(",")}`);
  client.close();
});

test("wsClient suppresses same-epoch reconnect after poll 401 until newlyPaired or token changes", async () => {
  await import("../content/shared.js");
  const storage = createMemoryStorage({
    pair: { endpoint: "http://127.0.0.1:17890", token: "tok_bad" },
    install_id: "swci_auth_test",
  });
  let pollCalls = 0;
  let allowToken = "tok_good";
  const fetchImpl = async (_url, opts) => {
    pollCalls++;
    if (opts.headers.Authorization === `Bearer ${allowToken}`) {
      const body = JSON.parse(opts.body);
      if (body.handshake) {
        return { ok: true, status: 200, async json() { return { events: [{ type: "ready", enabled: true }] }; } };
      }
      return new Promise((_resolve, reject) => {
        opts?.signal?.addEventListener("abort", () => reject(opts.signal.reason || new Error("aborted")), { once: true });
      });
    }
    return { ok: false, status: 401, async json() { return { error: "unauthorized" }; } };
  };
  const client = createWsClient({
    storage,
    pairingTracker: createPairingTracker(),
    fetchImpl,
    loc: { protocol: "safari-web-extension:" },
    logWarn: () => {},
  });

  await client.reconnect();
  assert.equal(pollCalls, 1);
  await client.reconnect();
  assert.equal(pollCalls, 1, "same-epoch reconnect must be suppressed after 401");

  await storage.set({ pair: { endpoint: "http://127.0.0.1:17890", token: "tok_good" } });
  await client.reconnect();
  assert.equal(pollCalls >= 2, true);
  assert.equal(client.isConnected(), true);
  client.close();
});
