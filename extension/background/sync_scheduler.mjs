import { createGeminiSource } from "./fetchers/gemini.mjs";
import { createChatGPTSource } from "./fetchers/chatgpt.mjs";
import { createClaudeSources } from "./fetchers/claude.mjs";
import { SITE_BLOCKING_ERRORS, cooldownDurationMs, createLimiterGroup, createSiteLimiter } from "./limiter.mjs";
import { backfillSubsessions, collectAccountRunningConvIDs, verifiedRead } from "./subsessions.mjs";
import { createMemoryWatermarkTracker, watermarkKey } from "./watermark.mjs";

export { createLimiterGroup, createMemoryWatermarkTracker, createSiteLimiter };

const defaultLimiters = createLimiterGroup();
const defaultWatermarkTracker = createMemoryWatermarkTracker();
const KNOWN_ERRORS = new Set([
  ...SITE_BLOCKING_ERRORS,
  "auth_required",
  "account_changed",
  "login_required",
  "not_found",
  "conversation_mismatch",
  "unverified_gemini_conversation",
  "incomplete_chatgpt_tree",
  "incomplete_claude_tree",
]);

export async function syncSingleStream({
  daemonCall,
  provider,
  stream,
  connectSource,
  identifyAccount,
  cursors,
  runningKeys,
  runningSessions = [],
  limiter,
  watermarkTracker = defaultWatermarkTracker,
  pairScope = "",
  ignoreCfCooldown = false,
  force = false,
  signal,
}) {
  const now = limiter.now();
  const isBlockedCursor = (c) => {
    if (c.cooldown_until_ms <= now) return false;
    if (ignoreCfCooldown && c.status === "waiting_cf_clearance") return false;
    if (force && !SITE_BLOCKING_ERRORS.has(c.status)) return false;
    return true;
  };

  if (
    limiter.cooldownUntilMs > now ||
    cursors.some((c) => c.provider === provider && (c.stream === stream || SITE_BLOCKING_ERRORS.has(c.status)) && isBlockedCursor(c))
  ) {
    return;
  }

  let accountInfo = { provider, account_key: `${provider}:default`, label: "" };
  const findCursor = () =>
    cursors.find((c) => c.provider === provider && c.account_key === accountInfo.account_key && c.stream === stream);
  const saveCursor = (status, watermarkMs, cooldownUntilMs = 0, lastError = "") =>
    daemonCall("sync/cursors", "PUT", {
      provider,
      account_key: accountInfo.account_key,
      stream,
      status,
      watermark_ms: watermarkMs,
      cooldown_until_ms: cooldownUntilMs,
      last_error: lastError,
    });

  let safeWatermarkMs = 0;
  let wmKey = "";
  let prevNotFound = {};
  const nextNotFound = {};
  const uploadedIDs = new Set();
  const seenByTs = new Map();
  const commitWatermark = (wm, nf = nextNotFound) =>
    wmKey ? watermarkTracker.set(wmKey, { ms: wm, ids: seenByTs.get(wm) || new Set(), notFound: nf }) : undefined;

  const isPausedAbort = (err) =>
    err?.message === "install_paused" || signal?.reason?.message === "install_paused";

  try {
    if (signal?.aborted) throw isPausedAbort(null) ? new Error("install_paused") : new Error("pairing_changed");
    const source = await connectSource((url, opts) => limiter.request(url, opts, signal));
    const resolved = await identifyAccount(provider, source);
    accountInfo = { provider, account_key: resolved.account_key, label: resolved.label || "" };

    const existingCursor = findCursor();
    if (existingCursor && isBlockedCursor(existingCursor)) return;

    await daemonCall("accounts", "PUT", {
      provider,
      account_key: accountInfo.account_key,
      label: accountInfo.label,
      discovered: true,
    });

    const accountRunningIDs = collectAccountRunningConvIDs(runningKeys, runningSessions, provider, accountInfo.account_key);
    const sinceMs = existingCursor?.watermark_ms || 0;
    wmKey = watermarkKey(provider, accountInfo.account_key, stream, pairScope);
    const prevTracked = watermarkTracker.get(wmKey);
    prevNotFound = prevTracked?.notFound || {};
    const knownAtSince = sinceMs > 0 && prevTracked?.ms === sinceMs ? prevTracked.ids : new Set();
    if (sinceMs > 0 && knownAtSince.size > 0) seenByTs.set(sinceMs, new Set(knownAtSince));

    safeWatermarkMs = sinceMs;
    let maxCompletedMs = sinceMs;
    let oldestSkippedMs = Infinity;
    let skippedNotFound = 0;
    const recordWatermarkProgress = (ts, id) => {
      if (ts > 0) {
        let bucket = seenByTs.get(ts);
        if (!bucket) { bucket = new Set(); seenByTs.set(ts, bucket); }
        bucket.add(id);
      }
      if (ts > maxCompletedMs) maxCompletedMs = ts;
      safeWatermarkMs =
        oldestSkippedMs === Infinity
          ? maxCompletedMs
          : Math.max(sinceMs, Math.min(maxCompletedMs, oldestSkippedMs - 1));
    };

    const syncingCursorRes = await saveCursor("syncing", sinceMs);
    if (syncingCursorRes?.paused) throw new Error("install_paused");

    const listedItems = [];
    for await (const item of await source.list(sinceMs)) listedItems.push(item);
    const topLevelIDs = new Set(listedItems.map((m) => String(m.conv_id).toLowerCase()));
    listedItems.sort((a, b) => (a.updated_at_ms || 0) - (b.updated_at_ms || 0));

    const seenConvIDs = new Set();
    let nfEntries = 0;
    for (const meta of listedItems) {
      if (signal?.aborted) throw isPausedAbort(null) ? new Error("install_paused") : new Error("pairing_changed");
      seenConvIDs.add(meta.conv_id);
      const ts = meta.updated_at_ms || 0;
      const wasRunning = accountRunningIDs.has(meta.conv_id) || meta.status === "running";
      if (!wasRunning && sinceMs > 0 && ts > 0) {
        if (ts < sinceMs || (ts === sinceMs && knownAtSince.has(meta.conv_id))) continue;
      }

      let chat;
      try {
        chat = await verifiedRead(source, meta);
      } catch (err) {
        if (err.message === "not_found") {
          const exactKey = `${meta.conv_id}@${ts}`;
          const bucketKey = `*@${ts}`;
          const nfKey = exactKey in nextNotFound || nfEntries < 48 ? exactKey : bucketKey;
          if (!(nfKey in nextNotFound)) nfEntries++;
          const tries = Math.max(prevNotFound[exactKey] || 0, prevNotFound[bucketKey] || 0) + 1;
          nextNotFound[nfKey] = tries;
          if (tries < 3) {
            skippedNotFound++;
            if (ts > 0 && ts >= sinceMs) oldestSkippedMs = Math.min(oldestSkippedMs, ts);
          } else {
            recordWatermarkProgress(ts, meta.conv_id);
          }
          continue;
        }
        throw err;
      }

      const upsertRes = await daemonCall("sessions", "POST", { ...chat, provider, account_key: accountInfo.account_key });
      if (upsertRes?.paused) throw new Error("install_paused");
      uploadedIDs.add(meta.conv_id);
      recordWatermarkProgress(ts, meta.conv_id);
    }
    for (const k of Object.keys(nextNotFound)) {
      if (Number(k.slice(k.lastIndexOf("@") + 1)) < safeWatermarkMs) delete nextNotFound[k];
    }

    for (const convID of accountRunningIDs) {
      if (signal?.aborted) throw isPausedAbort(null) ? new Error("install_paused") : new Error("pairing_changed");
      if (seenConvIDs.has(convID)) continue;
      try {
        const refreshed = await verifiedRead(source, { conv_id: convID, kind: provider === "gemini" ? "task" : "chat" });
        const refreshRes = await daemonCall("sessions", "POST", { ...refreshed, provider, account_key: accountInfo.account_key });
        if (refreshRes?.paused) throw new Error("install_paused");
        uploadedIDs.add(convID);
      } catch (err) {
        if (err.message === "not_found") continue;
        throw err;
      }
    }

    if (provider === "gemini") await backfillSubsessions(daemonCall, source, accountInfo, topLevelIDs, signal);

    if (signal?.aborted) throw isPausedAbort(null) ? new Error("install_paused") : new Error("pairing_changed");
    await commitWatermark(safeWatermarkMs);
    const doneCursorRes = await saveCursor("idle", safeWatermarkMs, 0, skippedNotFound > 0 ? `${skippedNotFound}_not_found` : "");
    if (doneCursorRes?.paused) throw new Error("install_paused");
  } catch (err) {
    if (err?.message === "site_in_cooldown") return;
    if (isPausedAbort(err)) throw new Error("install_paused");
    if (err?.message === "pairing_changed" || signal?.aborted) throw new Error("pairing_changed");

    const status = KNOWN_ERRORS.has(err.message) ? err.message : "sync_error";
    const baseWatermark = Math.max(findCursor()?.watermark_ms || 0, safeWatermarkMs);
    const mergedNF = {};
    for (const [k, v] of Object.entries({ ...prevNotFound, ...nextNotFound })) {
      const convID = k.slice(0, k.lastIndexOf("@"));
      if (!uploadedIDs.has(convID)) mergedNF[k] = v;
    }
    await commitWatermark(baseWatermark, mergedNF);
    if (status === "account_changed") {
      await saveCursor("idle", baseWatermark, 0, "account_changed");
      return;
    }
    const rawReason =
      String(err?.message || status)
        .replace(/[\r\n]+/g, " ")
        .trim()
        .slice(0, 160) || status;
    const until = limiter.now() + cooldownDurationMs(provider, status);
    if (SITE_BLOCKING_ERRORS.has(status)) {
      limiter.cooldownUntilMs = Math.max(limiter.cooldownUntilMs, until);
      limiter.cooldownReason = status;
    }
    await saveCursor(status, baseWatermark, until, rawReason);
  }
}

export async function syncAllProviders(
  daemonCall,
  identifyAccount,
  {
    cursors = [],
    runningKeys = new Set(),
    runningSessions = [],
    geminiSlots = ["0"],
    onlyProvider = "",
    ignoreCfProviders = new Set(),
    force = false,
    watermarkTracker = defaultWatermarkTracker,
    pairScope = "",
    signal,
  } = {},
  limiters = defaultLimiters,
) {
  const tasks = [];
  const baseArgs = { daemonCall, identifyAccount, cursors, runningKeys, runningSessions, force, watermarkTracker, pairScope, signal };

  if (!onlyProvider || onlyProvider === "gemini") {
    tasks.push((async () => {
      for (const slot of geminiSlots) {
        await syncSingleStream({
          ...baseArgs,
          provider: "gemini",
          stream: `history:u${slot}`,
          connectSource: (req) => createGeminiSource(req, slot, { now: limiters.gemini.now }),
          limiter: limiters.gemini,
        });
      }
    })());
  }

  if (!onlyProvider || onlyProvider === "chatgpt") {
    tasks.push(syncSingleStream({
      ...baseArgs,
      provider: "chatgpt",
      stream: "history",
      connectSource: (req) => createChatGPTSource(req),
      limiter: limiters.chatgpt,
      ignoreCfCooldown: ignoreCfProviders.has("chatgpt"),
    }));
  }

  if (!onlyProvider || onlyProvider === "claude") {
    tasks.push((async () => {
      let sources;
      try {
        sources = await createClaudeSources((url, opts) => limiters.claude.request(url, opts, signal));
      } catch (err) {
        await syncSingleStream({
          ...baseArgs,
          provider: "claude",
          stream: "history",
          connectSource: async () => { throw err; },
          limiter: limiters.claude,
          ignoreCfCooldown: ignoreCfProviders.has("claude"),
        });
        return;
      }
      for (const src of sources) {
        await syncSingleStream({
          ...baseArgs,
          provider: "claude",
          stream: src.stream,
          connectSource: async () => src,
          limiter: limiters.claude,
          ignoreCfCooldown: ignoreCfProviders.has("claude"),
        });
      }
    })());
  }

  const results = await Promise.allSettled(tasks);
  for (const r of results) {
    if (r.status === "rejected") throw r.reason;
  }
}
