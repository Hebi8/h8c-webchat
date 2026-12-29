"use strict";

(() => {
  const provider = Spine.providers[location.hostname];
  if (!provider) return;

  const send = Spine.message;
  const currentRoute = () => location.pathname + location.search;

  let signal = null;
  let account = null;
  let routeURL = "";
  let override;
  let generation = 0;
  let openGeneration = 0;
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

  function compatibleSignal(base, live) {
    if (!base) return false;
    if (live.fallback !== base.fallback) return false;
    if (live.raw && base.raw && live.raw !== base.raw) return false;
    return true;
  }

  function compatibleLiveSignal(live) {
    return compatibleSignal(signal, live);
  }

  function rollbackUncommittedOpening(target, xml = lastInjected?.xml) {
    if (!xml || !target) return;
    Spine.removeOpeningPrefix(target, xml);
    if (lastInjected?.xml === xml) lastInjected = null;
  }

  function currentTurnQuery(target = Spine.editor(provider)) {
    if (!target || !Spine.firstTurn(provider, location.pathname, Spine.firstMessage(provider), sent)) {
      return "";
    }
    const draft = Spine.readEditor(target) || "";
    const trimmed = draft.trim();
    if (!trimmed || Spine.hasOpening(draft)) return "";
    return trimmed;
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
        const openID = ++openGeneration;
        const result = await send("open", {
          key: route.account_key,
          hint,
          query: currentTurnQuery(),
        });
        if (
          id === generation &&
          openID === openGeneration &&
          result?.account?.account_key === route.account_key &&
          result.xml
        ) {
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
    let startSignal = signal?.raw ? signal : liveAtStart.raw ? liveAtStart : signal || liveAtStart;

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
    let prependedXML = "";

    try {
      if (!account) {
        await new Promise((resolve) => {
          resumeSubmit = resolve;
          timeout = setTimeout(resolve, 500);
        });
        clearTimeout(timeout);
        resumeSubmit = null;
        if (!stillCurrent() || original !== Spine.readEditor(target)) return;
        const afterWait = Spine.accountSignal(provider, location.pathname);
        if (
          !compatibleSignal(startSignal, afterWait) ||
          (signal && !compatibleSignal(startSignal, signal))
        ) {
          accountSwitched = true;
          scan();
          return capsule.status("账号已切换，请重新发送");
        }
        if (!startSignal.raw && (afterWait.raw || signal?.raw)) {
          startSignal = afterWait.raw ? afterWait : signal;
        }
      }

      const route = account?.route;
      key = route?.account_key || "";
      const liveHint = Spine.accountSignal(provider, location.pathname);
      if (
        !compatibleSignal(startSignal, liveHint) ||
        (signal && !compatibleSignal(startSignal, signal)) ||
        (account && !compatibleLiveSignal(liveHint))
      ) {
        accountSwitched = true;
        scan();
        return capsule.status("账号已切换，请重新发送");
      }

      if (armed(route?.inject_mode) && key) {
        const id = generation;
        const openID = ++openGeneration;
        const result = await Promise.race([
          send("open", { key, hint: liveHint, query: original.trim() }),
          new Promise((_, reject) => {
            timeout = setTimeout(() => reject(new Error("离线")), 950);
          }),
        ]);
        const liveAfterOpen = Spine.accountSignal(provider, location.pathname);
        const liveRoute = account?.route;
        if (
          id === generation &&
          openID === openGeneration &&
          liveRoute &&
          armed(liveRoute.inject_mode) &&
          liveRoute.inject_mode === route.inject_mode &&
          liveRoute.scope === route.scope &&
          liveRoute.domain === route.domain &&
          liveRoute.account_key === key &&
          result?.account?.inject_mode === route.inject_mode &&
          result?.account?.scope === route.scope &&
          result?.account?.domain === route.domain &&
          result?.account?.account_key === key &&
          stillCurrent() &&
          compatibleSignal(startSignal, liveAfterOpen) &&
          compatibleLiveSignal(liveAfterOpen) &&
          original === Spine.readEditor(target)
        ) {
          if (Spine.prepend(target, result.xml)) {
            prependedXML = result.xml;
            lastInjected = { key, xml: result.xml };
            capsule.lens(result);
            await new Promise((resolve) => setTimeout(resolve, 0));
          }
        }
      } else if (!account) {
        capsule.status(`${offline}，本轮未挂载`);
      }
    } catch (error) {
      if ((error?.message || "").includes("账号已切换")) {
        accountSwitched = true;
        if (prependedXML) rollbackUncommittedOpening(target, prependedXML);
        scan();
        return capsule.status("账号已切换，请重新发送");
      }
      capsule.status(error?.message || "离线");
    } finally {
      clearTimeout(timeout);
      pending = false;
    }

    if (accountSwitched || !stillCurrent()) {
      if (prependedXML) rollbackUncommittedOpening(target, prependedXML);
      return;
    }
    const liveAtEnd = Spine.accountSignal(provider, location.pathname);
    if (
      !compatibleSignal(startSignal, liveAtEnd) ||
      (signal && !compatibleSignal(startSignal, signal)) ||
      (account && (!compatibleLiveSignal(liveAtEnd) || (key && key !== account.route.account_key)))
    ) {
      if (prependedXML) rollbackUncommittedOpening(target, prependedXML);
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
      routeURL = currentRoute();
      sent = Boolean(Spine.conversation(provider, location.pathname));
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
      "hidden",
      "contenteditable",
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
