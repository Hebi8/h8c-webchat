"use strict";

(() => {
  if (window.location.pathname !== "/ext/pair") return;

  const extAPI = globalThis.browser || globalThis.chrome;
  if (!extAPI?.runtime?.sendMessage) return;

  document.documentElement.dataset.bridgeReady = "1";

  let inFlight = false;
  let completed = false;

  function parseTicket() {
    const hash = window.location.hash.startsWith("#")
      ? window.location.hash.slice(1)
      : window.location.hash;
    const params = new URLSearchParams(hash);
    return (params.get("ticket") || "").trim();
  }

  function updateDom(state, title, detail) {
    document.documentElement.dataset.pairState = state;
    const statusEl = document.getElementById("pair-status");
    const detailEl = document.getElementById("pair-detail");
    if (statusEl && title) statusEl.textContent = title;
    if (detailEl && detail !== undefined) detailEl.textContent = detail;
  }

  async function tryPair() {
    if (completed || inFlight) return;
    const ticket = parseTicket();
    if (!ticket) return;

    const search = new URLSearchParams(window.location.search);
    const browserID = (search.get("browser") || "").trim();

    inFlight = true;
    try {
      const res = await extAPI.runtime.sendMessage({
        type: "auto_pair",
        endpoint: window.location.origin,
        ticket,
        browser_id: browserID,
      });
      if (res?.error) {
        updateDom("error", "配对失败", String(res.error));
        window.dispatchEvent(
          new CustomEvent("spine-pair-error", { detail: { message: String(res.error) } }),
        );
        return;
      }
      const value = res?.value || {};
      completed = true;
      window.history.replaceState(null, "", window.location.pathname + window.location.search);
      const label = value.browser_label || browserID || "浏览器";
      updateDom(
        "paired",
        `✅ ${label} 已完成配对并连接 H8C WebChat`,
        "可以关闭此标签页，扩展已在后台开始同步 WebChat 会话。",
      );
      window.dispatchEvent(new CustomEvent("spine-pair-complete", { detail: value }));
    } catch (err) {
      const msg = err instanceof Error ? err.message : "配对请求失败";
      updateDom("error", "配对失败", msg);
      window.dispatchEvent(new CustomEvent("spine-pair-error", { detail: { message: msg } }));
    } finally {
      inFlight = false;
    }
  }

  window.addEventListener("spine-pair-retry", () => {
    tryPair();
  });
  window.addEventListener("hashchange", () => {
    tryPair();
  });

  tryPair();
})();
