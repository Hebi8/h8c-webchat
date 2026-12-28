import "../content/shared.js";
import { rememberBackgroundAccount } from "./accounts.mjs";
import { createPairingTracker, ensureGeminiSessionDNR, ensureInstallID } from "./daemon_client.mjs";
import { createMessageHandler } from "./message_handler.mjs";
import { createLimiterGroup, syncAllProviders } from "./sync_scheduler.mjs";
import { createStorageWatermarkTracker } from "./watermark.mjs";
import { createWsClient } from "./ws_client.mjs";

const extAPI = globalThis.browser || chrome;
const storage = extAPI.storage.local;
try {
  Promise.resolve(storage.setAccessLevel?.({ accessLevel: "TRUSTED_CONTEXTS" })).catch(() => {});
} catch {
  // Safari and older runtimes may not support storage.setAccessLevel.
}

const READY_PULL_COOLDOWN_MS = 60000;
const limiters = createLimiterGroup();
const cfClearedProviders = new Set();
const pairingTracker = createPairingTracker();

let activeSyncJob = null;
let queuedPullScope = null;
let queuedPullForce = false;
let bootstrapPromise = null;
let lastPullAtMs = 0;
let lastPullEpoch = -1;

function logWarn(err) {
  console.warn("[swc]", String(err?.message || "sync_warn").slice(0, 64));
}

function mergePullScope(existing, incoming) {
  if (existing === null) return incoming;
  if (existing === "" || incoming === "" || existing !== incoming) return "";
  return existing;
}

const wsClient = createWsClient({
  extAPI,
  storage,
  pairingTracker,
  logWarn,
  onReady: () => {
    pairingTracker.clearAccountCache();
    if (!pairingTracker.isEnabled()) return;
    const epoch = pairingTracker.getEpoch();
    if (lastPullEpoch !== epoch || Date.now() - lastPullAtMs >= READY_PULL_COOLDOWN_MS) {
      return triggerPull();
    }
  },
  onPull: (provider) => {
    if (!pairingTracker.isEnabled()) return;
    return triggerPull(provider, { force: true });
  },
  onInvalidate: (topic) => pairingTracker.invalidateAccountCache(topic),
  onReload: () => extAPI.runtime?.reload?.(),
  onInstallState: async (enabled) => {
    const wasEnabled = pairingTracker.isEnabled();
    pairingTracker.setEnabled(enabled);
    const curMeta = (await storage.get("install_meta"))?.install_meta || {};
    await storage.set({ install_meta: { ...curMeta, enabled } });
    if (!wasEnabled && enabled) {
      lastPullAtMs = 0;
      triggerPull().catch(logWarn);
    }
  },
  onUnpair: async () => {
    await storage.remove("pair");
    pairingTracker.syncPair(null);
    wsClient.close();
  },
});

export async function triggerPull(onlyProvider = "", { force = false } = {}) {
  if (pairingTracker.getEpoch() > 0) {
    lastPullAtMs = Date.now();
    lastPullEpoch = pairingTracker.getEpoch();
  }
  if (activeSyncJob) {
    queuedPullScope = mergePullScope(queuedPullScope, onlyProvider);
    if (force) queuedPullForce = true;
    return activeSyncJob;
  }

  activeSyncJob = (async () => {
    let nextScope = onlyProvider;
    let nextForce = force;
    let lastErr = null;
    while (nextScope !== null) {
      const currentScope = nextScope;
      const currentForce = nextForce;
      queuedPullScope = null;
      queuedPullForce = false;

      try {
        await ensureGeminiSessionDNR(extAPI);
        const allStored = await storage.get(null);
        pairingTracker.syncPair(allStored.pair);
        if (!allStored.pair?.token) break;
        if (allStored.install_meta?.enabled === false || !pairingTracker.isEnabled()) break;

        const installID = allStored.install_id || (await ensureInstallID(storage));
        pairingTracker.setInstallID(installID);

        const boundEpoch = pairingTracker.getEpoch();
        const signal = pairingTracker.getSignal();
        const daemonCall = pairingTracker.createDaemonCall(allStored.pair, boundEpoch, 30000);
        lastPullAtMs = Date.now();
        lastPullEpoch = boundEpoch;

        const syncState = await daemonCall("sync/state");
        const cursors = Array.isArray(syncState?.cursors) ? syncState.cursors : [];
        const runningKeys = new Set(Array.isArray(syncState?.running_keys) ? syncState.running_keys : []);
        const runningSessions = Array.isArray(syncState?.running_sessions) ? syncState.running_sessions : [];
        const extraSlots = Object.keys(allStored)
          .filter((k) => k.startsWith("gemini_slot:"))
          .map((k) => k.slice("gemini_slot:".length));
        const geminiSlots = [...new Set(["0", ...extraSlots])];

        const ignoreCfProviders = new Set(cfClearedProviders);
        cfClearedProviders.clear();

        await syncAllProviders(
          daemonCall,
          (provider, source) => rememberBackgroundAccount(storage, provider, source),
          {
            cursors,
            runningKeys,
            runningSessions,
            geminiSlots,
            onlyProvider: currentScope,
            ignoreCfProviders,
            force: currentForce,
            watermarkTracker: createStorageWatermarkTracker(storage, allStored),
            pairScope: pairingTracker.getPairScope(),
            signal,
          },
          limiters,
        );
        lastPullAtMs = Date.now();
        lastErr = null;
      } catch (err) {
        if (err?.message === "install_paused") {
          lastPullAtMs = 0;
        } else if (err?.message !== "pairing_changed") {
          lastErr = err;
        }
      }

      nextScope = queuedPullScope;
      nextForce = queuedPullForce;
    }
    if (lastErr) throw lastErr;
  })().finally(() => {
    activeSyncJob = null;
    queuedPullScope = null;
    queuedPullForce = false;
  });

  return activeSyncJob;
}

const handleRuntimeMessage = createMessageHandler({
  extAPI, storage, pairingTracker, wsClient, limiters, cfClearedProviders, triggerPull, logWarn,
});

extAPI.runtime?.onMessage?.addListener((msg, sender, sendResponse) => {
  handleRuntimeMessage(msg, sender).then(
    (value) => sendResponse({ value }),
    (err) => sendResponse({ error: err?.message || "操作失败" }),
  );
  return true;
});

extAPI.storage?.onChanged?.addListener((changes, area) => {
  if (area !== "local" || !changes.pair) return;
  if (pairingTracker.syncPair(changes.pair.newValue)) {
    wsClient.close();
    if (changes.pair.newValue?.token) wsClient.reconnect({ newlyPaired: true }).catch(logWarn);
  }
});

function bootstrapWorker() {
  if (!bootstrapPromise) {
    bootstrapPromise = (async () => {
      if (!extAPI.runtime?.id) return;
      const installID = await ensureInstallID(storage);
      pairingTracker.setInstallID(installID);
      const installMeta = (await storage.get("install_meta"))?.install_meta;
      if (typeof installMeta?.enabled === "boolean") {
        pairingTracker.setEnabled(installMeta.enabled);
      }
      await ensureGeminiSessionDNR(extAPI);
      if (extAPI.alarms) {
        for (const [name, periodInMinutes] of [["swc_heal", 1], ["swc_incremental", 10]]) {
          if (!(await extAPI.alarms.get(name))) await extAPI.alarms.create(name, { periodInMinutes });
        }
      }
      await wsClient.reconnect();
    })().catch((err) => {
      bootstrapPromise = null;
      throw err;
    });
  }
  return bootstrapPromise;
}

if (extAPI.alarms) {
  extAPI.alarms.onAlarm?.addListener(async ({ name }) => {
    await bootstrapWorker().catch(logWarn);
    if (name === "swc_heal" && !wsClient.isHealthy()) {
      wsClient.reconnect().catch(logWarn);
    } else if (name === "swc_incremental") {
      const { pair } = await storage.get("pair");
      if (pair?.token) {
        pairingTracker.syncPair(pair);
        if (pairingTracker.isEnabled()) triggerPull().catch(logWarn);
        if (!wsClient.isConnectedOrConnecting()) wsClient.reconnect().catch(logWarn);
      }
    }
  });
}

bootstrapWorker().catch(logWarn);
