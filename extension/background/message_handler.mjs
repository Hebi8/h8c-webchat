import { isPlaceholderKey, resolveCapsuleAccount, sanitizeLabel, sha256Hex16 } from "./accounts.mjs";
import { callDaemon, detectBrowserIdentity, ensureInstallID, generateInstallID } from "./daemon_client.mjs";

export function createMessageHandler({
  extAPI,
  storage,
  pairingTracker,
  wsClient,
  limiters,
  cfClearedProviders,
  triggerPull,
  logWarn,
}) {
  async function getInstallID() {
    const cached = pairingTracker.getInstallID?.();
    if (cached) return cached;
    const stored = (await storage.get("install_id"))?.install_id || "";
    if (stored) pairingTracker.setInstallID?.(stored);
    return stored;
  }

  async function runDaemon(pair, path, method = "GET", body, timeoutMs = 3000) {
    const installID = await getInstallID();
    try {
      return await callDaemon(pair, path, method, body, timeoutMs, undefined, installID);
    } catch (err) {
      if (err?.message === "令牌无效" || err?.message === "权限不足 (403)") {
        pairingTracker.clearAccountCache();
      }
      throw err;
    }
  }

  async function handleAutoPair(msg, sender) {
    const senderURL = new URL(sender?.url || "about:blank");
    if (
      sender?.frameId !== 0 ||
      senderURL.protocol !== "http:" ||
      senderURL.hostname !== "127.0.0.1" ||
      senderURL.pathname !== "/ext/pair"
    ) {
      throw new Error("非法配对来源");
    }
    const endpoint = Spine.endpoint(msg.endpoint || senderURL.origin);
    const ticket = String(msg.ticket || "").trim();
    if (!ticket) throw new Error("缺少配对票据");

    const installID = await ensureInstallID(storage);
    const version = extAPI?.runtime?.getManifest?.()?.version || "";
    const browserHint = detectBrowserIdentity(
      msg.browser_id ? { browser_id: String(msg.browser_id) } : null,
    );

    let res;
    try {
      res = await fetch(`${endpoint}/api/v1/ext/pair/exchange`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          ticket,
          install_id: installID,
          version,
          browser_id: String(msg.browser_id || browserHint.browser_id || ""),
          browser_label: browserHint.browser_label || "",
        }),
        cache: "no-store",
        credentials: "omit",
        redirect: "error",
      });
    } catch {
      throw new Error("无法连接本机 H8C WebChat 服务");
    }
    const payload = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(payload?.error || `配对失败 (${res.status})`);
    }
    const nextPair = {
      endpoint: Spine.endpoint(payload.endpoint || endpoint),
      token: String(payload.token || "").trim(),
    };
    if (!nextPair.token) throw new Error("服务端未返回有效配对令牌");

    const enabled = payload.enabled !== false;
    const installMeta = {
      browser_id: String(payload.browser_id || msg.browser_id || browserHint.browser_id || ""),
      browser_label: String(payload.browser_label || browserHint.browser_label || ""),
      enabled,
    };
    await storage.set({
      pair: nextPair,
      install_id: installID,
      install_meta: installMeta,
    });
    pairingTracker.setInstallID?.(installID);
    pairingTracker.setEnabled?.(enabled);
    pairingTracker.syncPair(nextPair);
    await wsClient.reconnect({ newlyPaired: true });

    return {
      install_id: installID,
      browser_id: installMeta.browser_id,
      browser_label: installMeta.browser_label,
      enabled,
    };
  }

  async function handlePopupMessage(msg, pair) {
    switch (msg.type) {
      case "settings":
        return {
          endpoint: pair?.endpoint || Spine.defaultEndpoint,
          paired: Boolean(pair?.token),
          ws_connected: wsClient.isConnected(),
        };
      case "pair": {
        const endpoint = Spine.endpoint(msg.endpoint);
        const token = (msg.token || "").trim() || (pair?.endpoint === endpoint ? pair.token : "");
        if (!token || /\s/.test(token)) throw new Error("请填写配对令牌");
        const nextPair = { endpoint, token };
        let installID = await ensureInstallID(storage);
        if (!pair?.token) {
          installID = generateInstallID();
        }
        const view = await callDaemon(nextPair, "spine/view", "GET", undefined, 3000, undefined, installID);
        await storage.set({ pair: nextPair, install_id: installID });
        pairingTracker.setInstallID?.(installID);
        pairingTracker.setEnabled?.(true);
        pairingTracker.syncPair(nextPair);
        await wsClient.reconnect({ newlyPaired: true });
        return view.snapshot_rev ?? 0;
      }
      case "status": {
        const view = await runDaemon(pair, "spine/view");
        return view.snapshot_rev ?? 0;
      }
      case "pull_now":
        await triggerPull(msg.provider || "", { force: true });
        return true;
      case "forget":
        await storage.remove("pair");
        pairingTracker.syncPair(null);
        wsClient.close();
        return true;
      default:
        throw new Error("未知弹窗操作");
    }
  }

  return async function handleRuntimeMessage(msg, sender) {
    if (msg.type === "auto_pair") {
      return handleAutoPair(msg, sender);
    }

    const { pair } = await storage.get("pair");
    pairingTracker.syncPair(pair);
    const reqEpoch = pairingTracker.getEpoch();

    if (sender.url === extAPI.runtime.getURL("popup/popup.html")) {
      return handlePopupMessage(msg, pair);
    }

    const pageURL = new URL(sender.url || "about:blank");
    const provider = Spine.providers[pageURL.hostname];
    if (!provider || pageURL.protocol !== "https:" || sender.frameId !== 0) {
      throw new Error("当前页面不受支持");
    }

    if (provider === "gemini") {
      const slotID = pageURL.pathname.match(/^\/u\/(\d+)(?:\/|$)/)?.[1];
      if (slotID && slotID !== "0") {
        const sKey = `gemini_slot:${slotID}`;
        if (!(await storage.get(sKey))[sKey]) {
          await storage.set({ [sKey]: true });
          if (pair?.token && pairingTracker.isEnabled()) triggerPull("gemini").catch(logWarn);
        }
      }
    }
    if (provider === "claude" || provider === "chatgpt") {
      limiters[provider].clearCooldownReason("waiting_cf_clearance");
      cfClearedProviders.add(provider);
    }

    const { aliasSlot, base, alias } = await resolveCapsuleAccount(
      storage,
      provider,
      pageURL.pathname,
      msg.hint,
    );
    let activeAccount = alias || base;

    if (msg.type === "open") {
      if (msg.key !== activeAccount.account_key) throw new Error("账号已切换，请重新打开");
      const rawQuery = typeof msg.query === "string" ? msg.query.replace(/\0/g, "").trim() : "";
      const query = rawQuery.length > 8192 ? Array.from(rawQuery).slice(0, 8192).join("") : rawQuery;
      if (query) {
        return runDaemon(
          pair,
          "spine/open",
          "POST",
          { provider, account_key: activeAccount.account_key, query },
          900,
        );
      }
      const q = new URLSearchParams({ provider, account_key: activeAccount.account_key });
      return runDaemon(pair, `spine/open?${q}`, "GET", undefined, 900);
    }

    const aliasListKey = `alias_names:${provider}`;
    const aliases = (await storage.get(aliasListKey))[aliasListKey] || [];

    if (msg.type === "alias") {
      const cleanLabel = sanitizeLabel(msg.label);
      if (cleanLabel) {
        activeAccount = {
          account_key: `${provider}:alias:${await sha256Hex16(cleanLabel)}`,
          label: cleanLabel,
        };
        if (!aliases.includes(cleanLabel)) aliases.push(cleanLabel);
        await storage.set({ [aliasSlot]: activeAccount, [aliasListKey]: aliases });
      } else {
        await storage.remove(aliasSlot);
        activeAccount = base;
      }
    }

    if (isPlaceholderKey(provider, activeAccount.account_key)) {
      return { route: null, aliases, alias: "" };
    }

    const cleanLabel = sanitizeLabel(activeAccount.label);
    const sameEpoch = () => pairingTracker.getEpoch() === reqEpoch;
    const canUseCache = msg.type === "route" && !msg.force && sameEpoch();
    let route = canUseCache
      ? pairingTracker.getCachedAccount(provider, activeAccount.account_key, cleanLabel)
      : null;

    if (!route && msg.type === "route" && !pairingTracker.isEnabled()) {
      return { route: null, aliases, alias: activeAccount === base ? "" : activeAccount.label };
    }

    if (!route) {
      route = await runDaemon(pair, "accounts", "PUT", {
        provider,
        account_key: activeAccount.account_key,
        label: cleanLabel,
        discovered: true,
      });
      if (sameEpoch()) pairingTracker.setCachedAccount(provider, activeAccount.account_key, cleanLabel, route, reqEpoch);
    }

    if (msg.type === "change") {
      if (route.account_key !== msg.key) throw new Error("账号已切换，请重新打开");
      route = await runDaemon(pair, "accounts", "PUT", {
        provider,
        account_key: route.account_key,
        label: sanitizeLabel(route.label || activeAccount.label),
        scope: msg.scope,
        domain: route.discovered ? "" : route.domain || "",
        inject_mode: msg.mode,
        compile_policy: route.discovered ? "" : route.compile_policy || "",
        discovered: false,
      });
      if (sameEpoch()) pairingTracker.setCachedAccount(provider, activeAccount.account_key, cleanLabel, route, reqEpoch);
    }

    return { route, aliases, alias: activeAccount === base ? "" : activeAccount.label };
  };
}
