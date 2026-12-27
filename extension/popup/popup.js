"use strict";

const $ = (selector) => document.querySelector(selector);
const token = $("#token");
const endpoint = $("#endpoint");
const saveBtn = $("#save");
const syncBtn = $("#sync");
const forgetBtn = $("#forget");
let generation = 0;

function status(text, online = false) {
  const el = $("#state");
  el.textContent = text;
  el.classList.toggle("online", online);
}

async function connect(save) {
  const id = ++generation;
  status("检测中");
  saveBtn.disabled = true;
  try {
    let wsConnected = false;
    if (!save) {
      const settings = await Spine.message("settings");
      endpoint.value = settings.endpoint;
      wsConnected = Boolean(settings.ws_connected);
      forgetBtn.hidden = !settings.paired;
      syncBtn.hidden = !settings.paired;
      if (!settings.paired) return status("未配对");
      token.placeholder = "已保存，留空沿用";
    }
    const rev = save
      ? await Spine.message("pair", { endpoint: endpoint.value, token: token.value })
      : await Spine.message("status");
    if (id !== generation) return;
    if (save) {
      const refreshed = await Spine.message("settings");
      wsConnected = Boolean(refreshed.ws_connected);
    }
    token.value = "";
    token.placeholder = "已保存，留空沿用";
    forgetBtn.hidden = false;
    syncBtn.hidden = false;
    const suffix = wsConnected ? " · WS 在线" : "";
    status(`已连接 · rev ${rev}${suffix}`, true);
  } catch (error) {
    if (id === generation) status(error.message);
  } finally {
    if (id === generation) saveBtn.disabled = false;
  }
}

token.onpaste = (event) => {
  const text = event.clipboardData.getData("text").trim();
  if (!text.startsWith("{")) return;
  event.preventDefault();
  try {
    const pair = JSON.parse(text);
    endpoint.value = Spine.endpoint(pair.endpoint);
    token.value = pair.token || "";
  } catch {
    status("配对信息无效");
  }
};

$("form").onsubmit = (event) => {
  event.preventDefault();
  connect(true);
};

const inspectBtn = $("#inspect");
if (inspectBtn) {
  inspectBtn.onclick = () => {
    Spine.message("inspect").catch((err) => status(err.message));
  };
}

syncBtn.onclick = async () => {
  syncBtn.disabled = true;
  status("同步中…", true);
  try {
    await Spine.message("pull_now");
    await connect(false);
  } catch (error) {
    status(error.message);
  } finally {
    syncBtn.disabled = false;
  }
};

forgetBtn.onclick = async () => {
  ++generation;
  await Spine.message("forget");
  location.reload();
};

connect(false);
