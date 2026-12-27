const GEMINI_DNR_RULE_ID = 1;

export function generateInstallID() {
  const bytes = new Uint8Array(12);
  crypto.getRandomValues(bytes);
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
  return `swci_${hex}`;
}

export async function ensureInstallID(storage) {
  const existing = (await storage.get("install_id"))?.install_id;
  if (typeof existing === "string" && existing.trim()) {
    return existing.trim();
  }
  const id = generateInstallID();
  await storage.set({ install_id: id });
  return id;
}

export function detectBrowserIdentity(installMeta, loc = globalThis.location, nav = globalThis.navigator) {
  if (installMeta?.browser_id) {
    return {
      browser_id: String(installMeta.browser_id),
      browser_label: String(installMeta.browser_label || installMeta.browser_id),
    };
  }
  if (loc?.protocol === "safari-web-extension:") {
    return { browser_id: "safari", browser_label: "Safari" };
  }
  const ua = String(nav?.userAgent || "");
  if (ua.includes("Edg/")) return { browser_id: "edge", browser_label: "Microsoft Edge" };
  if (ua.includes("Firefox/")) return { browser_id: "firefox", browser_label: "Firefox" };
  if (ua.includes("Chrome/")) return { browser_id: "chrome", browser_label: "Google Chrome" };
  if (ua.includes("Safari/")) return { browser_id: "safari", browser_label: "Safari" };
  return { browser_id: "", browser_label: "" };
}

const SIMPLE_HOST_ID_RE = /^[a-z0-9.-]+$/;

export async function ensureGeminiSessionDNR(extAPI, loc = globalThis.location) {
  if (!extAPI?.declarativeNetRequest?.updateSessionRules) return;
  const isSafari = loc?.protocol === "safari-web-extension:";
  const runtimeID = String(extAPI.runtime?.id || "");
  const canRestrictInitiator = !isSafari && SIMPLE_HOST_ID_RE.test(runtimeID);

  const baseCondition = {
    urlFilter: "|https://gemini.google.com/_/BardChatUi/data/",
    resourceTypes: ["xmlhttprequest", "other"],
  };
  const makeRule = (condition) => ({
    id: GEMINI_DNR_RULE_ID,
    priority: 1,
    action: {
      type: "modifyHeaders",
      requestHeaders: [
        { header: "Origin", operation: "set", value: "https://gemini.google.com" },
        { header: "Referer", operation: "set", value: "https://gemini.google.com/app" },
      ],
    },
    condition,
  });

  const primaryCondition = canRestrictInitiator
    ? {
        ...baseCondition,
        initiatorDomains: [runtimeID],
        tabIds: [extAPI.tabs?.TAB_ID_NONE ?? -1],
      }
    : baseCondition;

  try {
    await extAPI.declarativeNetRequest.updateSessionRules({
      removeRuleIds: [GEMINI_DNR_RULE_ID],
      addRules: [makeRule(primaryCondition)],
    });
  } catch {
    if (!canRestrictInitiator) return;
    try {
      await extAPI.declarativeNetRequest.updateSessionRules({
        removeRuleIds: [GEMINI_DNR_RULE_ID],
        addRules: [makeRule(baseCondition)],
      });
    } catch {
      // Swallow browser DNR quirks so bootstrapWorker and triggerPull never crash.
    }
  }
}

function abortReasonError(sig) {
  if (sig?.reason instanceof Error) return sig.reason;
  if (typeof sig?.reason === "string" && sig.reason) return new Error(sig.reason);
  return new Error("pairing_changed");
}

export async function callDaemon(pair, path, method = "GET", body, timeoutMs = 3000, extSignal, installID = "") {
  if (!pair?.token) throw new Error("未配对");
  if (extSignal?.aborted) throw abortReasonError(extSignal);
  const headers = { Authorization: `Bearer ${pair.token}` };
  if (installID) headers["X-Spine-Install-ID"] = installID;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const timeoutSignal = AbortSignal.timeout(timeoutMs);
  const signal = extSignal && AbortSignal.any ? AbortSignal.any([extSignal, timeoutSignal]) : timeoutSignal;

  let res;
  try {
    res = await fetch(`${Spine.endpoint(pair.endpoint)}/api/v1/${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal,
      cache: "no-store",
      credentials: "omit",
      redirect: "error",
    });
  } catch {
    if (extSignal?.aborted) throw abortReasonError(extSignal);
    throw new Error("离线");
  }
  if (res.status === 401) throw new Error("令牌无效");
  if (res.status === 403) throw new Error("权限不足 (403)");
  if (!res.ok) throw new Error(`服务错误 (${res.status})`);
  return res.json();
}

function hashPairScope(sig) {
  if (!sig) return "";
  let h = 0x811c9dc5;
  for (let i = 0; i < sig.length; i++) {
    h = Math.imul(h ^ sig.charCodeAt(i), 0x01000193);
  }
  return (h >>> 0).toString(16).padStart(8, "0");
}

export function createPairingTracker() {
  let epoch = 0;
  let signature = "";
  let pairScope = "";
  let installID = "";
  let enabled = true;
  let controller = new AbortController();
  const accountCache = new Map();

  const pairSignature = (pair) => (pair?.token ? `${pair.endpoint || ""}|${pair.token}` : "");

  return {
    getEpoch: () => epoch,
    getPairScope: () => pairScope,
    getSignal: () => controller.signal,
    getInstallID: () => installID,
    setInstallID(id) {
      if (typeof id === "string" && id.trim()) installID = id.trim();
    },
    isEnabled: () => enabled,
    setEnabled(val) {
      const next = Boolean(val);
      if (enabled && !next) {
        // Immediately abort any in-flight sync so paused sessions never advance cursors.
        controller.abort(new Error("install_paused"));
        controller = new AbortController();
      }
      enabled = next;
    },
    syncPair(pair) {
      const next = pairSignature(pair);
      if (next !== signature) {
        signature = next;
        pairScope = hashPairScope(next);
        epoch += 1;
        controller.abort(new Error("pairing_changed"));
        controller = new AbortController();
        accountCache.clear();
        return true;
      }
      return false;
    },
    clearAccountCache() {
      accountCache.clear();
    },
    invalidateAccountCache(topic) {
      if (!topic || topic === "accounts") accountCache.clear();
    },
    getCachedAccount(provider, accountKey, label) {
      const hit = accountCache.get(`${epoch}|${provider}|${accountKey}`);
      return hit && hit.label === label ? hit.route : null;
    },
    setCachedAccount(provider, accountKey, label, route, reqEpoch = epoch) {
      if (reqEpoch !== epoch) return;
      accountCache.set(`${epoch}|${provider}|${accountKey}`, { label, route });
    },
    createDaemonCall(pair, boundEpoch, timeoutMs = 30000) {
      const sig = controller.signal;
      return (path, method, data) => {
        if (!enabled) throw new Error("install_paused");
        if (sig.aborted) throw abortReasonError(sig);
        if (boundEpoch !== epoch) throw new Error("pairing_changed");
        return callDaemon(pair, path, method, data, timeoutMs, sig, installID).catch((err) => {
          if (boundEpoch === epoch && (err?.message === "令牌无效" || err?.message === "权限不足 (403)")) {
            accountCache.clear();
          }
          throw err;
        });
      };
    },
  };
}
