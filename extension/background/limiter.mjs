export const SITE_BLOCKING_ERRORS = new Set(["rate_limited", "challenge", "waiting_cf_clearance"]);

export function cooldownDurationMs(provider, status) {
  if (status === "challenge" || (provider === "gemini" && status === "rate_limited")) {
    return 30 * 60 * 1000; // 30m Gemini anti-abuse circuit breaker
  }
  if (status === "waiting_cf_clearance") {
    return provider === "claude" ? 60 * 60 * 1000 : 15 * 60 * 1000;
  }
  if (status === "rate_limited") {
    return 15 * 60 * 1000;
  }
  return 10 * 60 * 1000;
}

export async function siteRequest(url, options = {}) {
  const response = await fetch(url, {
    ...options,
    credentials: "include",
    redirect: "manual",
    cache: "no-store",
    signal: options.signal && AbortSignal.any
      ? AbortSignal.any([options.signal, AbortSignal.timeout(30000)])
      : AbortSignal.timeout(30000),
  });

  if (response.status === 429) throw new Error("rate_limited");

  const location = response.headers.get("location") || "";
  const isOpaqueRedirect = response.type === "opaqueredirect";
  if (
    url.startsWith("https://gemini.google.com/") &&
    (/\/sorry(?:\/|\?|$)/i.test(response.url) || /\/sorry(?:\/|\?|$)/i.test(location))
  ) {
    throw new Error("challenge");
  }

  if (response.status === 403 || response.headers.get("cf-mitigated") === "challenge") {
    throw new Error("waiting_cf_clearance");
  }
  if (response.status === 401 || isOpaqueRedirect || (response.status >= 300 && response.status < 400)) {
    throw new Error("login_required");
  }
  if (response.status === 404) throw new Error("not_found");
  if (!response.ok) throw new Error("provider_failure");
  return response;
}

function abortErr(signal) {
  if (signal?.reason instanceof Error) return signal.reason;
  if (typeof signal?.reason === "string" && signal.reason) return new Error(signal.reason);
  return new Error("pairing_changed");
}

function abortableSleep(sleep, ms, signal) {
  if (!signal) return sleep(ms);
  if (signal.aborted) return Promise.reject(abortErr(signal));
  return new Promise((resolve, reject) => {
    const onAbort = () => reject(abortErr(signal));
    signal.addEventListener("abort", onAbort, { once: true });
    Promise.resolve(sleep(ms)).then(
      (v) => { signal.removeEventListener("abort", onAbort); resolve(v); },
      (e) => { signal.removeEventListener("abort", onAbort); reject(e); },
    );
  });
}

export function createSiteLimiter(
  provider,
  {
    now = Date.now,
    sleep = (ms) => new Promise((r) => setTimeout(r, ms)),
    request = siteRequest,
  } = {},
) {
  const isChatGPT = provider === "chatgpt";
  const maxPerMinute = isChatGPT ? 10 : 6;
  const minSpacingMs = isChatGPT ? 1500 : 2200;
  const timestamps = [];
  let chain = Promise.resolve();

  return {
    now,
    cooldownUntilMs: 0,
    cooldownReason: "",
    clearCooldownReason(reason) {
      if (this.cooldownReason === reason) {
        this.cooldownUntilMs = 0;
        this.cooldownReason = "";
      }
    },
    request(url, options, signal) {
      const next = chain.then(async () => {
        if (signal?.aborted) throw abortErr(signal);
        if (this.cooldownUntilMs > now()) throw new Error("site_in_cooldown");
        while (timestamps.length > 0 && now() - timestamps[0] >= 60000) timestamps.shift();
        let waitMs = 0;
        if (timestamps.length > 0) waitMs = Math.max(waitMs, timestamps.at(-1) + minSpacingMs - now());
        if (timestamps.length >= maxPerMinute) waitMs = Math.max(waitMs, timestamps[0] + 60000 - now());
        if (waitMs > 0) await abortableSleep(sleep, waitMs, signal);
        if (signal?.aborted) throw abortErr(signal);
        if (this.cooldownUntilMs > now()) throw new Error("site_in_cooldown");
        timestamps.push(now());
        try {
          return await request(url, signal ? { ...options, signal } : options);
        } catch (err) {
          if (signal?.aborted) throw abortErr(signal);
          if (SITE_BLOCKING_ERRORS.has(err?.message)) {
            this.cooldownUntilMs = now() + cooldownDurationMs(provider, err.message);
            this.cooldownReason = err.message;
          }
          throw err;
        }
      });
      chain = next.catch(() => {});
      return next;
    },
  };
}

export function createLimiterGroup(options) {
  return {
    gemini: createSiteLimiter("gemini", options),
    chatgpt: createSiteLimiter("chatgpt", options),
    claude: createSiteLimiter("claude", options),
  };
}
