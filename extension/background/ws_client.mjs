import { detectBrowserIdentity, ensureInstallID } from "./daemon_client.mjs";

export function createWsClient({
  extAPI = globalThis.browser || globalThis.chrome,
  storage,
  pairingTracker,
  onReady,
  onPull,
  onInvalidate,
  onReload,
  onInstallState,
  onUnpair,
  logWarn,
  WebSocketImpl = globalThis.WebSocket,
  fetchImpl,
  loc = globalThis.location,
  now = Date.now,
  setIntervalImpl = globalThis.setInterval,
  clearIntervalImpl = globalThis.clearInterval,
  setTimeoutImpl = globalThis.setTimeout,
  clearTimeoutImpl = globalThis.clearTimeout,
  heartbeatIntervalMs = 20000,
  pongTimeoutMs = 55000,
  handshakeTimeoutMs = 10000,
  pollWaitMs = 25000,
  pollRetryMs = 2000,
}) {
  let socket = null;
  let transport = "none";
  let pollActive = false;
  let pollAbort = null;
  let pollRetryTimer = null;
  let pollRetryWake = null;
  let pollSessionID = 0;
  let heartbeatTimer = null;
  let handshakeTimer = null;
  let lastPongMs = 0;
  let isReady = false;
  let connectPromise = null;
  let connectEpoch = -1;
  let connectSeq = 0;
  let authFailedEpoch = -1;

  const getFetch = () => (fetchImpl !== undefined ? fetchImpl : globalThis.fetch);

  function clearTimers() {
    if (heartbeatTimer) {
      clearIntervalImpl(heartbeatTimer);
      heartbeatTimer = null;
    }
    if (handshakeTimer) {
      clearTimeoutImpl(handshakeTimer);
      handshakeTimer = null;
    }
    if (pollRetryTimer) {
      clearTimeoutImpl(pollRetryTimer);
      pollRetryTimer = null;
    }
    if (pollRetryWake) {
      const wake = pollRetryWake;
      pollRetryWake = null;
      wake(false);
    }
  }

  function resetTransport() {
    pollSessionID += 1;
    clearTimers();
    isReady = false;
    pollActive = false;
    transport = "none";
    if (pollAbort) {
      const ctrl = pollAbort;
      pollAbort = null;
      try {
        ctrl.abort(new Error("ws_closed"));
      } catch {
        // ignore abort errors
      }
    }
    if (socket) {
      const active = socket;
      socket = null;
      try {
        active.close();
      } catch {
        // ignore close errors
      }
    }
  }

  function close() {
    connectSeq += 1;
    resetTransport();
  }

  function isConnected() {
    if (transport === "poll") {
      return Boolean(pollActive && isReady);
    }
    const openState = WebSocketImpl?.OPEN ?? 1;
    return Boolean(socket && socket.readyState === openState);
  }

  function isConnectedOrConnecting() {
    if (transport === "poll") {
      return pollActive;
    }
    const openState = WebSocketImpl?.OPEN ?? 1;
    const connectingState = WebSocketImpl?.CONNECTING ?? 0;
    return Boolean(
      socket &&
      (socket.readyState === openState || socket.readyState === connectingState),
    );
  }

  function isHealthy() {
    if (transport === "poll") {
      return Boolean(
        pollActive &&
        isReady &&
        now() - lastPongMs <= Math.max(60000, pollWaitMs * 2 + 15000),
      );
    }
    const openState = WebSocketImpl?.OPEN ?? 1;
    return Boolean(
      socket &&
      isReady &&
      socket.readyState === openState &&
      now() - lastPongMs <= 60000,
    );
  }

  function handleFrame(frame, shouldSignalNewPair, onReadyExtra) {
    if (!frame || typeof frame !== "object") return;
    if (frame.type === "ready") {
      isReady = true;
      if (typeof frame.enabled === "boolean") {
        Promise.resolve(onInstallState?.(frame.enabled)).catch(logWarn);
      }
      onReadyExtra?.();
      Promise.resolve(onReady?.({ newlyPaired: shouldSignalNewPair })).catch(logWarn);
    } else if (frame.type === "pull") {
      Promise.resolve(onPull?.(frame.provider || "")).catch(logWarn);
    } else if (frame.type === "invalidate") {
      Promise.resolve(onInvalidate?.(frame.topic || "")).catch(logWarn);
    } else if (frame.type === "reload_extension") {
      Promise.resolve(onReload ? onReload() : extAPI?.runtime?.reload?.()).catch(logWarn);
    } else if (frame.type === "install_state") {
      if (typeof frame.enabled === "boolean") {
        Promise.resolve(onInstallState?.(frame.enabled)).catch(logWarn);
      }
    } else if (frame.type === "unpair") {
      Promise.resolve(onUnpair?.()).catch(logWarn);
    }
  }

  async function doPollOnce(ctx, isSessionAlive, { handshake, waitMs }) {
    if (!isSessionAlive()) return { stop: true };
    const activeFetch = getFetch();
    if (typeof activeFetch !== "function") {
      throw new Error("poll_fetch_unavailable");
    }

    const ctrl = new AbortController();
    pollAbort = ctrl;
    const timeoutMs = Math.max(5000, waitMs + 10000);
    const reqTimer = setTimeoutImpl(() => {
      try {
        ctrl.abort(new Error("poll_timeout"));
      } catch {
        // ignore abort errors
      }
    }, timeoutMs);

    let res;
    try {
      res = await activeFetch(`${ctx.endpoint}/api/v1/ext/poll`, {
        method: "POST",
        headers: {
          Authorization: `Bearer ${ctx.pair.token}`,
          "Content-Type": "application/json",
          "X-Spine-Install-ID": ctx.installID,
        },
        body: JSON.stringify({
          install_id: ctx.installID,
          version: ctx.version,
          browser_id: ctx.browserInfo.browser_id,
          browser_label: ctx.browserInfo.browser_label,
          handshake,
          wait_ms: waitMs,
        }),
        signal: ctrl.signal,
        cache: "no-store",
        credentials: "omit",
        redirect: "error",
      });
    } finally {
      clearTimeoutImpl(reqTimer);
      if (pollAbort === ctrl) pollAbort = null;
    }

    if (!isSessionAlive()) return { stop: true };
    if (res.status === 401 || res.status === 403) {
      authFailedEpoch = ctx.boundEpoch;
      close();
      return { stop: true, status: res.status };
    }
    if (!res.ok) {
      throw new Error(`poll_${res.status}`);
    }

    const payload = await res.json().catch(() => ({}));
    if (!isSessionAlive()) return { stop: true };
    lastPongMs = now();

    const events = Array.isArray(payload?.events) ? payload.events : [];
    for (const frame of events) {
      if (!isSessionAlive()) break;
      handleFrame(frame, ctx.shouldSignalNewPair);
      if (frame?.type === "unpair") {
        close();
        return { stop: true };
      }
    }
    return { stop: false };
  }

  async function runPollLoop(ctx, isSessionAlive) {
    let needHandshake = !isReady;
    while (isSessionAlive()) {
      try {
        const res = await doPollOnce(ctx, isSessionAlive, {
          handshake: needHandshake,
          waitMs: needHandshake ? 0 : pollWaitMs,
        });
        if (res.stop || !isSessionAlive()) return;
        if (isReady) needHandshake = false;
      } catch (err) {
        if (!isSessionAlive()) return;
        // Daemon may have restarted or the poll lease expired during an outage;
        // mark disconnected and force a fresh handshake on recovery so enabled state re-syncs.
        isReady = false;
        needHandshake = true;
        logWarn?.(err);
        const keepGoing = await new Promise((resolve) => {
          pollRetryWake = resolve;
          pollRetryTimer = setTimeoutImpl(() => {
            pollRetryTimer = null;
            pollRetryWake = null;
            resolve(true);
          }, pollRetryMs);
        });
        if (!keepGoing || !isSessionAlive()) return;
      }
    }
  }

  async function startPollTransport(ctx) {
    resetTransport();
    const sessionID = ++pollSessionID;
    transport = "poll";
    pollActive = true;
    isReady = false;
    lastPongMs = now();

    const isSessionAlive = () =>
      pollActive &&
      transport === "poll" &&
      pollSessionID === sessionID &&
      pairingTracker.getEpoch() === ctx.boundEpoch;

    try {
      const first = await doPollOnce(ctx, isSessionAlive, {
        handshake: true,
        waitMs: 0,
      });
      if (first.stop || !isSessionAlive()) return;
    } catch (err) {
      if (isSessionAlive()) {
        resetTransport();
      }
      throw err;
    }

    void runPollLoop(ctx, isSessionAlive);
  }

  function reconnect({ newlyPaired = false } = {}) {
    if (newlyPaired) authFailedEpoch = -1;
    if (connectPromise && !newlyPaired && connectEpoch === pairingTracker.getEpoch()) {
      return connectPromise;
    }

    const attemptID = ++connectSeq;
    connectEpoch = pairingTracker.getEpoch();
    const pending = (async () => {
      const { pair } = await storage.get("pair");
      if (attemptID !== connectSeq) return;
      const pairChanged = pairingTracker.syncPair(pair);
      const shouldSignalNewPair = newlyPaired || pairChanged;

      if (!pair?.token) {
        if (attemptID === connectSeq) resetTransport();
        return;
      }

      const boundEpoch = pairingTracker.getEpoch();
      connectEpoch = boundEpoch;
      if (shouldSignalNewPair) {
        authFailedEpoch = -1;
      } else if (authFailedEpoch === boundEpoch) {
        return;
      }
      if (!shouldSignalNewPair && isConnectedOrConnecting()) return;

      const installID = await ensureInstallID(storage);
      if (attemptID !== connectSeq || pairingTracker.getEpoch() !== boundEpoch) return;
      pairingTracker.setInstallID?.(installID);
      const installMeta = (await storage.get("install_meta"))?.install_meta || null;
      if (attemptID !== connectSeq || pairingTracker.getEpoch() !== boundEpoch) return;
      const browserInfo = detectBrowserIdentity(installMeta, loc);
      const version = extAPI?.runtime?.getManifest?.()?.version || "";

      if (!shouldSignalNewPair && isConnectedOrConnecting()) return;

      const endpoint = Spine.endpoint(pair.endpoint);
      const pollCtx = {
        endpoint,
        pair,
        installID,
        version,
        browserInfo,
        shouldSignalNewPair,
        boundEpoch,
      };

      if (attemptID !== connectSeq || pairingTracker.getEpoch() !== boundEpoch) return;
      if (loc?.protocol === "safari-web-extension:" || typeof WebSocketImpl !== "function") {
        await startPollTransport(pollCtx);
        return;
      }

      resetTransport();
      const wsURL = `${endpoint.replace(/^http:/, "ws:")}/api/v1/ws`;
      let ws;
      try {
        ws = new WebSocketImpl(wsURL);
      } catch (err) {
        if (attemptID !== connectSeq || pairingTracker.getEpoch() !== boundEpoch) return;
        if (typeof getFetch() === "function") {
          await startPollTransport(pollCtx);
          return;
        }
        throw err;
      }

      socket = ws;
      transport = "ws";
      isReady = false;
      lastPongMs = now();

      let fallbackTriggered = false;
      const handlePreReadyFailure = () => {
        if (socket !== ws) return;
        const wasReady = isReady;
        resetTransport();
        if (
          !wasReady &&
          !fallbackTriggered &&
          typeof getFetch() === "function" &&
          pairingTracker.getEpoch() === boundEpoch
        ) {
          fallbackTriggered = true;
          startPollTransport(pollCtx).catch(logWarn);
        }
      };

      handshakeTimer = setTimeoutImpl(() => {
        if (socket === ws && !isReady) resetTransport();
      }, handshakeTimeoutMs);

      ws.onopen = () => {
        if (socket !== ws) return;
        ws.send(JSON.stringify({
          type: "auth",
          token: pair.token,
          client: "extension",
          install_id: installID,
          version,
          browser_id: browserInfo.browser_id,
          browser_label: browserInfo.browser_label,
        }));
      };
      ws.onmessage = (ev) => {
        if (socket !== ws) return;
        lastPongMs = now();
        let frame;
        try {
          frame = JSON.parse(ev.data);
        } catch {
          return;
        }
        handleFrame(frame, shouldSignalNewPair, () => {
          clearTimers();
          heartbeatTimer = setIntervalImpl(() => {
            if (now() - lastPongMs > pongTimeoutMs) {
              resetTransport();
            } else {
              try {
                ws.send(JSON.stringify({ type: "heartbeat" }));
              } catch {
                resetTransport();
              }
            }
          }, heartbeatIntervalMs);
        });
      };
      ws.onerror = handlePreReadyFailure;
      ws.onclose = handlePreReadyFailure;
    })().finally(() => {
      if (connectPromise === pending) connectPromise = null;
    });

    connectPromise = pending;
    return pending;
  }

  return { close, reconnect, isConnected, isConnectedOrConnecting, isHealthy };
}
