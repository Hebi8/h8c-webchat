"use strict";

(() => {
  const provider = Spine.providers[location.hostname];
  if (!provider) return;

  const send = Spine.message;
  const currentRoute = () => location.pathname + location.search;

  let signal = null;
  let account = null;
  let path = "";
  let routeURL = "";
  let override;
  let generation = 0;
  let sent = false;
  let pending = false;
  let resumeSubmit = null;
  let composing = null;
  let lastCompositionEnd = -Infinity;
  let offline = "连接中";
  let schedule = null;
  let lastInjected = null; // { key, xml }

  const capsule = Spine.capsule({
    preview: () => configure("route", { force: true }, true),
    change: (mode, scope) => configure("change", { mode, scope, key: account?.route?.account_key }, true),
    alias: (label) => configure("alias", { label }, true),
    inspect: () => send("inspect").catch((err) => capsule.status(err.message)),
    toggle: (nextArmed) => {
      override = nextArmed;
      updateRound();
      capsule.close();
    },
  });

  function armed(mode) {
    return mode === "auto" ? override !== false : mode === "manual" && override === true;
  }

  function updateRound() {
    const first = Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent);
    const mode = account?.route?.inject_mode;
    capsule.round(first, first && armed(mode), mode);
  }

  function sameSignal(a, b) {
    return Boolean(a && b && a.fallback === b.fallback && a.kind === b.kind && a.raw === b.raw);
  }

  function compatibleLiveSignal(live) {
    if (!signal) return false;
    if (live.fallback !== signal.fallback) return false;
    if (live.raw && signal.raw && live.raw !== signal.raw) return false;
    return true;
  }

  function rollbackUncommittedOpening(target) {
    if (!lastInjected || !target) return;
    Spine.removeOpeningPrefix(target, lastInjected.xml);
    lastInjected = null;
  }

  async function configure(type, fields = {}, preview = false) {
    const hint = signal || Spine.accountSignal(provider, location.pathname);
    signal = hint;
    const id = ++generation;
    if (type !== "route") override = undefined;
    if (type === "alias") {
      account = null;
      capsule.render(null, "切换中");
      updateRound();
    }
    try {
      const current = await send(type, { hint, ...fields });
      if (id !== generation) return;
      const old = account?.route;
      const route = current?.route;
      if (!route) {
        account = null;
        offline = "等待账号";
        capsule.render(current, offline, type === "route");
        updateRound();
        return;
      }
      const changed =
        !old || ["account_key", "inject_mode", "scope", "domain"].some((k) => old[k] !== route[k]);
      if (changed) override = undefined;
      if (lastInjected && lastInjected.key !== route.account_key) {
        rollbackUncommittedOpening(Spine.editor(provider));
      }
      account = current;
      resumeSubmit?.();
      capsule.render(account, offline, type === "route" && !changed);
      updateRound();
      if (!pending && (changed || preview) && route.inject_mode !== "off") {
        const result = await send("open", { key: route.account_key, hint });
        if (id === generation && result?.account?.account_key === route.account_key && result.xml) {
          capsule.lens(result);
        }
      }
    } catch (error) {
      if (id !== generation) return;
      if (type === "route" || type === "alias") {
        account = null;
        resumeSubmit?.();
        offline = error.message;
        capsule.render(null, offline);
        updateRound();
      }
      capsule.status(error.message);
    }
  }

  function identify(next) {
    rollbackUncommittedOpening(Spine.editor(provider));
    signal = next;
    override = undefined;
    account = null;
    capsule.render(null, "连接中");
    updateRound();
    configure("route");
  }

  // Re-fetches authorized `<spine_context>` at send time, rolls back any uncommitted XML on mid-flight account change,
  // and never blocks message submission if the local daemon is offline.
  async function submit(event) {
    if (!event.isTrusted || event.isComposing || event.keyCode === 229) return;
    const target = Spine.editor(provider);
    if (!target || target === composing) return;

    let button;
    if (event.type === "keydown") {
      if (
        event.shiftKey ||
        event.altKey ||
        event.ctrlKey ||
        event.metaKey ||
        event.repeat ||
        performance.now() - lastCompositionEnd < 80 ||
        !target.contains(event.target) ||
        Spine.completionOpen(target)
      ) {
        return;
      }
      button = Spine.sendButton(provider);
    } else {
      button = event.target.closest?.(Spine.sendSelector(provider));
    }
    if (!button || button.disabled || button.getAttribute("aria-disabled") === "true") return;

    if (pending) {
      event.preventDefault();
      event.stopImmediatePropagation();
      return;
    }

    const start = currentRoute();
    const liveAtStart = Spine.accountSignal(provider, location.pathname);
    if (start !== routeURL || (!account && !sameSignal(signal, liveAtStart))) scan();

    // Never allow a leftover extension-injected opening from Account A to pass through after switching to Account B!
    if (
      lastInjected &&
      (!compatibleLiveSignal(liveAtStart) || lastInjected.key !== account?.route?.account_key)
    ) {
      event.preventDefault();
      event.stopImmediatePropagation();
      rollbackUncommittedOpening(target);
      scan();
      return capsule.status("账号已切换，请重新发送");
    }

    const original = Spine.readEditor(target);
    if (!original.trim() || !Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent)) {
      return;
    }
    if (
      Spine.hasOpening(original) ||
      (account && !armed(account.route.inject_mode) && compatibleLiveSignal(liveAtStart))
    ) {
      lastInjected = null;
      sent = true;
      updateRound();
      return;
    }

    event.preventDefault();
    event.stopImmediatePropagation();
    pending = true;
    const stillCurrent = () =>
      target.isConnected &&
      start === currentRoute() &&
      target !== composing &&
      !Spine.firstMessage(provider);

    let key = "";
    let timeout = null;
    let accountSwitched = false;
    let prependedHere = false;

    try {
      if (!account) {
        const initialRaw = signal?.raw || "";
        const initialFallback = signal?.fallback || "";
        await new Promise((resolve) => {
          resumeSubmit = resolve;
          timeout = setTimeout(resolve, 500);
        });
        clearTimeout(timeout);
        resumeSubmit = null;
        if (!stillCurrent() || original !== Spine.readEditor(target)) return;
        const afterWait = Spine.accountSignal(provider, location.pathname);
        if (
          (initialFallback && initialFallback !== afterWait.fallback) ||
          (initialRaw && afterWait.raw && initialRaw !== afterWait.raw)
        ) {
          accountSwitched = true;
          scan();
          return capsule.status("账号已切换，请重新发送");
        }
      }

      const route = account?.route;
      key = route?.account_key || "";
      const liveHint = Spine.accountSignal(provider, location.pathname);
      if (account && !compatibleLiveSignal(liveHint)) {
        accountSwitched = true;
        scan();
        return capsule.status("账号已切换，请重新发送");
      }

      if (armed(route?.inject_mode) && key) {
        const id = generation;
        const result = await Promise.race([
          send("open", { key, hint: liveHint }),
          new Promise((_, reject) => {
            timeout = setTimeout(() => reject(new Error("离线")), 950);
          }),
        ]);
        if (
          id === generation &&
          armed(route.inject_mode) &&
          result?.account?.inject_mode === route.inject_mode &&
          result?.account?.scope === route.scope &&
          result?.account?.domain === route.domain &&
          result?.account?.account_key === key &&
          stillCurrent() &&
          compatibleLiveSignal(Spine.accountSignal(provider, location.pathname)) &&
          original === Spine.readEditor(target)
        ) {
          if (Spine.prepend(target, result.xml)) {
            prependedHere = true;
            lastInjected = { key, xml: result.xml };
            await Promise.resolve();
          }
        }
      } else if (!account) {
        capsule.status(`${offline}，本轮未挂载`);
      }
    } catch (error) {
      if ((error?.message || "").includes("账号已切换")) {
        accountSwitched = true;
        if (prependedHere) rollbackUncommittedOpening(target);
        scan();
        return capsule.status("账号已切换，请重新发送");
      }
      capsule.status(error?.message || "离线");
    } finally {
      clearTimeout(timeout);
      pending = false;
    }

    if (accountSwitched || !stillCurrent()) {
      if (prependedHere) rollbackUncommittedOpening(target);
      return;
    }
    if (
      account &&
      (!compatibleLiveSignal(Spine.accountSignal(provider, location.pathname)) ||
        key !== account.route.account_key)
    ) {
      if (prependedHere) rollbackUncommittedOpening(target);
      scan();
      return capsule.status("账号已切换，请重新发送");
    }
    const draft = Spine.readEditor(target);
    if (draft !== original && !Spine.hasOpening(draft)) return;
    lastInjected = null;
    sent = true;
    updateRound();
    const submitter = button.isConnected ? button : Spine.sendButton(provider);
    submitter?.click();
  }

  function scan() {
    if (!document.body) return;
    const first = Spine.firstMessage(provider);
    const next = Spine.accountSignal(provider, location.pathname);
    const navigated = routeURL !== currentRoute();
    const identityChanged =
      !signal ||
      signal.fallback !== next.fallback ||
      Boolean(signal.raw) !== Boolean(next.raw) ||
      (next.raw && signal.raw !== next.raw);

    if (navigated) {
      path = location.pathname;
      routeURL = currentRoute();
      sent = Boolean(Spine.conversation(provider, path));
      override = undefined;
      lastInjected = null;
      capsule.close();
    }

    const editor = Spine.editor(provider);
    capsule.bind(editor);
    updateRound();
    Spine.foldOpenings(provider);

    if (!editor && !first) return false;
    if (identityChanged || (!signal?.label && next.label)) {
      identify(next);
      return true;
    } else if (navigated && !sent) {
      configure("route");
      return true;
    }
    return false;
  }

  const observer = new MutationObserver((records) => {
    Spine.foldChanges(provider, records);
    if (schedule || records.every((r) => r.target.id === "swc-capsule")) return;
    schedule = setTimeout(() => {
      schedule = null;
      scan();
    }, 120);
  });
  observer.observe(document, {
    childList: true,
    subtree: true,
    characterData: true,
    attributes: true,
    attributeFilter: [
      "class",
      "style",
      "data-theme",
      "aria-label",
      "aria-busy",
      "data-user-id",
      "data-account-id",
      "data-accepted-prompt-id",
      "data-user-message-bubble",
    ],
  });

  window.addEventListener(
    "compositionstart",
    (event) => {
      const target = Spine.editor(provider);
      if (target?.contains(event.target)) composing = target;
    },
    true,
  );
  window.addEventListener(
    "compositionend",
    (event) => {
      if (!composing?.contains(event.target) && !Spine.editor(provider)?.contains(event.target)) return;
      composing = null;
      lastCompositionEnd = performance.now();
    },
    true,
  );
  window.addEventListener(
    "keydown",
    (event) => {
      if (event.key === "Enter") submit(event);
    },
    true,
  );
  window.addEventListener("click", submit, true);
  window.addEventListener("resize", scan);
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", scan);
  window.addEventListener("scroll", capsule.position, true);
  window.addEventListener("popstate", scan);
  window.addEventListener("focus", () => {
    if (account) configure("route");
  });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && !scan()) {
      configure("route");
    }
  });
  setInterval(() => {
    if (document.hidden) return;
    scan();
    if (signal && !account) configure("route");
  }, 5000);
  scan();
})();
