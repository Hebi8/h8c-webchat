import { webcrypto } from "node:crypto";
globalThis.crypto ??= webcrypto;

import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import {
  decodeBatch,
  parseGeminiDetail,
  parseMaZiqcList,
  parseRemyGoals,
} from "../background/parsers/gemini.mjs";
import {
  buildMaZiqcArgs,
  buildRemyGoalsArgs,
  buildSourcePath,
  buildTurnDetailArgs,
  clearGeminiBootstrapCache,
  createGeminiSource,
} from "../background/fetchers/gemini.mjs";
import { parseChatGPTConversation } from "../background/parsers/chatgpt.mjs";
import { createChatGPTSource } from "../background/fetchers/chatgpt.mjs";
import { parseClaudeConversation } from "../background/parsers/claude.mjs";
import { createClaudeSources } from "../background/fetchers/claude.mjs";
import {
  aliasStorageKey,
  rememberBackgroundAccount,
  resolveCapsuleAccount,
  sanitizeLabel,
} from "../background/accounts.mjs";
import {
  createLimiterGroup,
  createSiteLimiter,
  syncAllProviders,
  syncSingleStream,
} from "../background/sync_scheduler.mjs";

import { createMemoryStorage } from "./helpers.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const extRoot = path.resolve(__dirname, "..");

function wrapBatch(rpcID, payload, errCode = null) {
  const row =
    errCode != null
      ? ["wrb.fr", rpcID, null, null, null, [errCode]]
      : ["wrb.fr", rpcID, JSON.stringify(payload), null, null, null, "generic"];
  return `)]}'\n\n123\n${JSON.stringify([row])}\n`;
}

test("manifest.json stays zero-window and references existing assets", () => {
  const manifest = JSON.parse(fs.readFileSync(path.join(extRoot, "manifest.json"), "utf8"));
  assert.equal(manifest.manifest_version, 3);
  assert.ok(!manifest.permissions.includes("tabs"));
  assert.ok(!manifest.permissions.includes("scripting"));
  assert.equal(manifest.declarative_net_request, undefined);

  const filesToCheck = [
    manifest.background.service_worker,
    manifest.action.default_popup,
    ...manifest.content_scripts.flatMap((cs) => cs.js),
  ];
  for (const rel of filesToCheck) {
    assert.ok(fs.existsSync(path.join(extRoot, rel)), `missing extension asset: ${rel}`);
  }
});

test("Gemini RPC builders, latest-turn status precedence, and strict subagent extraction", async () => {
  const maziqcArgs = buildMaZiqcArgs(0, "cur_next");
  assert.equal(maziqcArgs[0], 29);
  assert.equal(maziqcArgs[1], "cur_next");
  assert.equal(maziqcArgs[2][9], 1);

  assert.deepEqual(buildRemyGoalsArgs(), []);
  assert.deepEqual(buildTurnDetailArgs("c_4c0ef8223635c561", null), [
    "c_4c0ef8223635c561",
    100,
    null,
    1,
    [0],
    [4, 52, 12],
    null,
    1,
  ]);
  assert.equal(buildSourcePath("0", "c_4c0ef8223635c561"), "/app/4c0ef8223635c561");
  assert.equal(buildSourcePath("2", "c_4c0ef8223635c561"), "/u/2/app/4c0ef8223635c561");

  const chatRow = [];
  chatRow[0] = "c_aaaa1111bbbb2222";
  chatRow[1] = "Normal Chat";
  chatRow[5] = [1766000010, 500000000];

  const taskRow = [];
  taskRow[1] = "Background Audit Task";
  taskRow[5] = [1766000020, 0];
  taskRow[16] = [null, "c_bbbb2222cccc3333"];
  taskRow[19] = true;
  taskRow[22] = 2;

  const listParsed = parseMaZiqcList(
    decodeBatch(wrapBatch("MaZiqc", [null, "c2", [chatRow, taskRow]]), "MaZiqc"),
  );
  assert.equal(listParsed.nextCursor, "c2");
  assert.equal(listParsed.items[1].kind, "task");
  assert.equal(listParsed.items[1].status, "running");

  const goalOlder = [];
  goalOlder[0] = "c_bbbb2222cccc3333";
  goalOlder[1] = "Background Audit Task";
  goalOlder[2] = 2;
  goalOlder[16] = [1766000020, 0];
  const goalNewer = [];
  goalNewer[0] = "c_bbbb2222cccc3333";
  goalNewer[1] = "Background Audit Task";
  goalNewer[2] = 3;
  goalNewer[16] = [1766000099, 0];
  const goals = parseRemyGoals([[goalNewer, goalOlder]]);
  assert.equal(goals.length, 1);
  assert.equal(goals[0].status, "completed");

  const cand1 = [];
  cand1[1] = ["We audited `action_card_content` and c_9999888877776666 in text."];
  cand1[8] = [2];
  cand1[12] = [["inspect /working_dir/c_7f9aba402fd88b48/refs"]];
  cand1[30] = [["doc_01", "Audit Architecture Report", "2026-12-21"]];
  cand1[37] = [["Checking positional RPC slots carefully."]];

  const progressBox = [];
  progressBox[2] = [["s1", "search", "Inspecting MaZiqc slot 10"]];
  progressBox[3] = "Completed protocol check";
  progressBox[8] = "Protocol Audit";
  progressBox[13] = true;
  const progressEntry = [];
  progressEntry[12] = progressBox;

  const turn1 = [];
  turn1[0] = ["c_bbbb2222cccc3333", "r_turn1"];
  turn1[2] = ["Why did action_card_content and c_1234567890abcdef fail earlier?"];
  turn1[3] = [[cand1], null, null, null, [progressEntry]];
  turn1[4] = [1766000030, 0];

  const cand2 = [];
  cand2[1] = ["Subagent still executing..."];
  cand2[8] = [1];
  const turn2 = [];
  turn2[0] = ["c_bbbb2222cccc3333", "r_turn2"];
  turn2[2] = ["<action_card_content>approved</action_card_content>"];
  turn2[3] = [[cand2]];
  turn2[4] = [1766000040, 0];
  turn2[13] = ["<Automated subagent execution update>\nSubagent ID: c_0123456789abcdef"];

  const detail = parseGeminiDetail(
    { conv_id: "c_bbbb2222cccc3333", kind: "chat", title: "Task" },
    [turn2, turn1],
  );
  assert.equal(detail.kind, "task");
  assert.equal(detail.status, "running");
  assert.deepEqual(detail.children, ["c_0123456789abcdef"]);
  assert.equal(detail.messages[1].artifacts[0].title, "Audit Architecture Report");
  assert.equal(detail.messages[1].artifacts[0].content, "2026-12-21");

  assert.throws(
    () => parseGeminiDetail({ conv_id: "c_bbbb2222cccc3333" }, [[null, null, ["unverified"]]]),
    /unverified_gemini_conversation/,
  );

  clearGeminiBootstrapCache();
  let activeUser = "alice";
  let firstRPC = true;
  const src = await createGeminiSource(async (url) => {
    if (!url.includes("batchexecute")) {
      return new Response(`"SNlM0e":"at_${activeUser}","oPEP7c":"${activeUser}@example.org"`);
    }
    if (firstRPC) {
      firstRPC = false;
      activeUser = "bob";
      return new Response(wrapBatch("GS7W1", null, 16));
    }
    return new Response(wrapBatch("GS7W1", [[]]));
  }, "1");
  await assert.rejects(() => src.list(), /account_changed/);
});

test("ChatGPT ISO/sec timestamps, overlap pagination, multi-tool nodeID correlation, and broken tree guard", async () => {
  const serverRows = Array.from({ length: 30 }, (_, i) => ({
    id: `conv_${i}`,
    title: `Thread ${i}`,
    update_time: new Date((1766001000 - i * 10) * 1000).toISOString(),
  }));
  let pageCalls = 0;
  const cgptSource = await createChatGPTSource(async (url) => {
    if (url.endsWith("/api/auth/session")) {
      return Response.json({ accessToken: "tok", user: { email: "a@example.org", id: "user-123" } });
    }
    const u = new URL(url);
    const offset = Number(u.searchParams.get("offset"));
    const limit = Number(u.searchParams.get("limit"));
    if (pageCalls++ === 1) {
      serverRows.shift();
    }
    return Response.json({ items: serverRows.slice(offset, offset + limit) });
  });
  const listed = await cgptSource.list(0);
  const listedIDs = new Set(listed.map((x) => x.conv_id));
  assert.ok(listedIDs.has("conv_28"));
  assert.ok(listed.every((x) => Number.isFinite(x.updated_at_ms) && x.updated_at_ms > 0));

  const raw = {
    conversation_id: "cgpt-conv-1",
    title: "Deep Analysis",
    default_model_slug: "gpt-5.4-thinking",
    create_time: 1766000000,
    update_time: "2026-12-21T01:02:00Z",
    current_node: "n_final",
    mapping: {
      root: { id: "root", parent: null, message: null },
      n_user: {
        id: "n_user",
        parent: "root",
        message: {
          id: "m_user",
          author: { role: "user" },
          content: { content_type: "text", parts: ["Analyze and plot."] },
        },
      },
      n_recap: {
        id: "n_recap",
        parent: "n_user",
        message: {
          id: "m_recap",
          author: { role: "assistant" },
          content: { content_type: "reasoning_recap", content: "Thought for 12s" },
        },
      },
      n_call0: {
        id: "n_call0",
        parent: "n_recap",
        message: {
          id: "m_call0",
          author: { role: "assistant" },
          recipient: "canmore.create_textdoc",
          content: {
            content_type: "text",
            text: JSON.stringify({ name: "Spec Doc", type: "document", content: "# Clean Spec" }),
          },
        },
      },
      n_call1: {
        id: "n_call1",
        parent: "n_call0",
        message: {
          id: "m_call1",
          author: { role: "assistant" },
          recipient: "python",
          content: { content_type: "code", text: "print(42)" },
        },
      },
      n_out0: {
        id: "n_out0",
        parent: "n_call1",
        message: {
          id: "m_out0",
          author: { role: "tool" },
          metadata: { parent_id: "n_call0" },
          content: { text: "Created Spec Doc" },
        },
      },
      n_out1: {
        id: "n_out1",
        parent: "n_out0",
        message: {
          id: "m_out1",
          author: { role: "tool" },
          metadata: { parent_id: "n_call1" },
          content: { text: "42" },
        },
      },
      n_final: {
        id: "n_final",
        parent: "n_out1",
        message: {
          id: "m_final",
          author: { role: "assistant" },
          recipient: "all",
          content: { content_type: "text", parts: ["Final answer prose."] },
        },
      },
    },
  };

  const conv = parseChatGPTConversation(raw);
  const assistant = conv.messages[1];
  assert.equal(assistant.text, "Final answer prose.");
  assert.equal(assistant.thinking, "Thought for 12s");
  assert.equal(assistant.calls[0].output, "Created Spec Doc");
  assert.equal(assistant.calls[1].output, "42");
  assert.equal(assistant.artifacts[0].title, "Spec Doc");
  assert.equal(assistant.artifacts[0].content, "# Clean Spec");

  assert.throws(
    () => parseChatGPTConversation({ mapping: {}, current_node: "missing" }),
    /incomplete_chatgpt_tree/,
  );
});

test("Claude multi-org discovery, sidebar org Capsule matching, active leaf branch linearization, and type-safe artifacts", async () => {
  const storage = createMemoryStorage();
  const sources = await createClaudeSources(async (url) => {
    if (url.endsWith("/api/organizations")) {
      return Response.json([
        { uuid: "org-personal", name: "me@example.org", capabilities: ["chat"] },
        { uuid: "org-team", name: "Hebi8 Team", capabilities: ["chat"] },
      ]);
    }
    return Response.json([]);
  });
  assert.equal(sources.length, 2);
  assert.equal(sources[0].label, "me");
  assert.equal(sources[1].stream, "history:org-team");

  const personalAcct = await rememberBackgroundAccount(storage, "claude", sources[0]);
  const teamAcct = await rememberBackgroundAccount(storage, "claude", sources[1]);
  assert.notEqual(personalAcct.account_key, teamAcct.account_key);

  // Switching sidebar organization in Claude UI matches `Hebi8 Team` directly to `teamAcct.account_key`!
  const capsuleTeam = await resolveCapsuleAccount(storage, "claude", "/new", {
    fallback: "default",
    kind: "name",
    raw: "Hebi8 Team",
    label: "Hebi8 Team",
  });
  assert.equal(capsuleTeam.base.account_key, teamAcct.account_key);

  const conv = parseClaudeConversation({
    uuid: "claude-uuid-1",
    name: "Claude Branching",
    current_leaf_message_uuid: "a_new",
    chat_messages: [
      {
        uuid: "u1",
        parent_message_uuid: "00000000-0000-4000-8000-000000000000",
        sender: "human",
        content: [{ type: "text", text: "Search docs" }],
      },
      {
        uuid: "a_abandoned",
        parent_message_uuid: "u1",
        sender: "assistant",
        content: [{ type: "text", text: "Old abandoned answer" }],
      },
      {
        uuid: "a_new",
        parent_message_uuid: "u1",
        sender: "assistant",
        content: [
          {
            type: "tool_use",
            id: "t1",
            name: "create_file",
            input: { title: ["non-string-array"], content: "const x = 1;" },
          },
          {
            type: "tool_result",
            tool_use_id: "t1",
            content: [{ type: "knowledge", title: "Spec", url: "https://example.org" }],
          },
          { type: "text", text: "Active branch answer" },
        ],
      },
    ],
  });

  assert.equal(conv.messages.length, 2);
  assert.equal(conv.messages[1].text, "Active branch answer");
  assert.equal(typeof conv.messages[1].artifacts[0].title, "string");
  assert.match(conv.messages[1].calls[0].output, /Spec — https:\/\/example\.org/);
});

test("Account binding unifies email + userID and isolates aliases per authenticated identity", async () => {
  const storage = createMemoryStorage();
  assert.equal(sanitizeLabel("alice@example.org"), "alice");

  const swAccount = await rememberBackgroundAccount(storage, "chatgpt", {
    slot: "default",
    identity: "alice@example.org",
    altIdentities: ["alice@example.org", "user-alice-id"],
    label: "alice@example.org",
  });
  assert.equal(swAccount.label, "alice");

  const domByUserID = await resolveCapsuleAccount(storage, "chatgpt", "/", {
    fallback: "default",
    kind: "id",
    raw: "user-alice-id",
    label: "",
  });
  assert.equal(domByUserID.base.account_key, swAccount.account_key);

  await storage.set({
    [aliasStorageKey(swAccount.account_key)]: {
      account_key: "chatgpt:alias:1111",
      label: "AliceAlias",
    },
  });
  const aliceWithAlias = await resolveCapsuleAccount(storage, "chatgpt", "/", {
    fallback: "default",
    kind: "id",
    raw: "user-alice-id",
  });
  assert.equal(aliceWithAlias.alias?.account_key, "chatgpt:alias:1111");

  const bobCapsule = await resolveCapsuleAccount(storage, "chatgpt", "/", {
    fallback: "default",
    kind: "email",
    raw: "bob@example.org",
    label: "bob@example.org",
  });
  assert.equal(bobCapsule.alias, null);
  assert.notEqual(bobCapsule.base.account_key, swAccount.account_key);

  const bobSW = await rememberBackgroundAccount(storage, "chatgpt", {
    slot: "default",
    identity: "bob@example.org",
    label: "bob@example.org",
  });
  assert.equal(bobSW.account_key, bobCapsule.base.account_key);
});

test("Scheduler caps watermark on 404, isolates runningSessions per account, keeps running subagents pending, and protects top-level sessions", async () => {
  clearGeminiBootstrapCache();
  let clockMs = 1_766_000_000_000;

  const saved404Cursors = [];
  await syncSingleStream({
    daemonCall: async (p, _m, body) => {
      if (p === "sync/cursors") saved404Cursors.push(body);
      return {};
    },
    provider: "chatgpt",
    stream: "history",
    connectSource: async () => ({
      identity: "a@example.org",
      label: "a",
      async list() {
        return [
          { conv_id: "c3000", updated_at_ms: 3000 },
          { conv_id: "c2000", updated_at_ms: 2000 },
          { conv_id: "c1000", updated_at_ms: 1000 },
        ];
      },
      async read(meta) {
        if (meta.conv_id === "c2000") throw new Error("not_found");
        return { ...meta, messages: [] };
      },
    }),
    identifyAccount: async () => ({ account_key: "chatgpt:acct1", label: "a" }),
    cursors: [],
    runningKeys: new Set(),
    limiter: createSiteLimiter("chatgpt", { now: () => clockMs, sleep: async () => {} }),
  });
  assert.equal(saved404Cursors.at(-1).watermark_ms, 1999);

  const storage = createMemoryStorage();
  const upsertedSessions = [];
  const requestedCIDs = [];
  const subsessionStates = new Map([
    ["c_f00d0001aaaa2222", { parent_key: "gemini:c_f00d999999999999", state: "pending" }],
  ]);

  const devAccount = await rememberBackgroundAccount(storage, "gemini", {
    slot: "u0",
    identity: "dev@example.com",
    label: "dev",
  });

  const daemonCall = async (endpoint, method = "GET", body) => {
    if (endpoint === "accounts" && method === "PUT") return body;
    if (endpoint === "sync/cursors" && method === "PUT") return body;
    if (endpoint === "sessions" && method === "POST") {
      upsertedSessions.push(body);
      for (const childID of body.children || []) {
        if (!subsessionStates.has(childID)) {
          subsessionStates.set(childID, {
            parent_key: `${body.provider}:${body.conv_id}`,
            state: "pending",
          });
        }
      }
      return { ok: true };
    }
    if (endpoint.startsWith("subsessions/pending?")) {
      return [...subsessionStates.entries()]
        .filter(([, v]) => v.state === "pending")
        .map(([child_id, v]) => ({ provider: "gemini", child_id, parent_key: v.parent_key }));
    }
    if (endpoint === "subsessions/state" && method === "PUT") {
      const cur = subsessionStates.get(body.child_id);
      if (cur) cur.state = body.state;
      return { ok: true };
    }
    throw new Error(`unexpected: ${method} ${endpoint}`);
  };

  const mockFetch = async (url, options = {}) => {
    if (url === "https://gemini.google.com/app") {
      return new Response('"SNlM0e":"tok","oPEP7c":"dev@example.com"');
    }
    const rpcID = new URL(url).searchParams.get("rpcids");
    const args = JSON.parse(JSON.parse(options.body.get("f.req"))[0][0][1]);
    if (rpcID === "GS7W1") {
      const g = [];
      g[0] = "c_f00d0001aaaa2222";
      g[1] = "Root Task";
      g[2] = 2;
      g[16] = [1766000100, 0];
      return new Response(wrapBatch("GS7W1", [[g]]));
    }
    if (rpcID === "MaZiqc") return new Response(wrapBatch("MaZiqc", [null, null, []]));
    if (rpcID === "hNvQHb") {
      const cid = args[0];
      requestedCIDs.push(cid);
      if (cid === "c_f00d0001aaaa2222") {
        const c0 = [];
        c0[1] = ["Root running"];
        c0[8] = [2];
        const t = [["c_f00d0001aaaa2222", "r1"], null, ["Prompt"], [[c0]], [1766000100, 0]];
        t[13] = ["Subagent ID: c_1111222233334444"];
        return new Response(wrapBatch("hNvQHb", [[t], null]));
      }
      if (cid === "c_1111222233334444") {
        const c0 = [];
        c0[1] = ["Still thinking"];
        c0[8] = [1];
        const t = [["c_1111222233334444", "rs1"], null, ["Sub"], [[c0]], [1766000105, 0]];
        return new Response(wrapBatch("hNvQHb", [[t], null]));
      }
      if (cid === "c_aaaa200000000002") {
        const c0 = [];
        c0[1] = ["Off-page running task refreshed!"];
        c0[8] = [2];
        const t = [["c_aaaa200000000002", "rp2"], null, ["Page 2"], [[c0]], [1766000010, 0]];
        return new Response(wrapBatch("hNvQHb", [[t], null]));
      }
    }
    throw new Error(`unhandled: ${url}`);
  };

  const limiters = createLimiterGroup({
    now: () => clockMs,
    sleep: async () => {},
    request: mockFetch,
  });

  await syncAllProviders(
    daemonCall,
    (p, s) => rememberBackgroundAccount(storage, p, s),
    {
      onlyProvider: "gemini",
      geminiSlots: ["0"],
      runningSessions: [
        { provider: "gemini", account_key: devAccount.account_key, conv_id: "c_aaaa200000000002" },
        { provider: "gemini", account_key: "gemini:other_slot_acct", conv_id: "c_bbbb999999999999" },
      ],
    },
    limiters,
  );

  const rootSaved = upsertedSessions.find((s) => s.conv_id === "c_f00d0001aaaa2222");
  assert.equal(rootSaved.status, "running");
  assert.equal(rootSaved.parent_key, undefined);
  assert.equal(subsessionStates.get("c_f00d0001aaaa2222").state, "done");
  assert.equal(subsessionStates.get("c_1111222233334444").state, "pending");
  assert.ok(upsertedSessions.some((s) => s.conv_id === "c_aaaa200000000002"));
  assert.ok(
    !requestedCIDs.includes("c_bbbb999999999999"),
    "must not poll running sessions belonging to another account_key",
  );
});

test("Content Script shared helpers validate strict 127.0.0.1 loopback endpoints", async () => {
  await import("../content/shared.js");
  assert.equal(globalThis.Spine.endpoint("http://127.0.0.1:17890/"), "http://127.0.0.1:17890");
  assert.throws(() => globalThis.Spine.endpoint("http://localhost:17890"), /127\.0\.0\.1/);
  assert.throws(() => globalThis.Spine.endpoint("https://example.com:17890"), /127\.0\.0\.1/);
  assert.throws(() => globalThis.Spine.endpoint("http://127.0.0.1:70000"), /127\.0\.0\.1/);
});

test("GS7W1 fallback, slot-10 subagent isolation, Canvas slot-14 body, real last_error, and force retry", async () => {
  clearGeminiBootstrapCache();
  const taskRow = [];
  taskRow[0] = "c_aaaa111122223333";
  taskRow[1] = "Fallback Task";
  taskRow[5] = [1766000500, 0];
  taskRow[16] = [null, "c_aaaa111122223333"];
  taskRow[19] = true;
  taskRow[22] = 3;

  const src = await createGeminiSource(async (url) => {
    if (!url.includes("batchexecute")) {
      return new Response('"SNlM0e":"tok","oPEP7c":"dev@example.com"');
    }
    const rpcID = new URL(url).searchParams.get("rpcids");
    if (rpcID === "GS7W1") return new Response(wrapBatch("GS7W1", null, 3));
    if (rpcID === "MaZiqc") return new Response(wrapBatch("MaZiqc", [null, null, [taskRow]]));
    throw new Error(`unexpected rpc ${rpcID}`);
  }, "0");
  const fallbackList = await src.list();
  assert.equal(fallbackList.length, 1);
  assert.equal(fallbackList[0].conv_id, "c_aaaa111122223333");
  assert.equal(fallbackList[0].kind, "task");

  const toolBox = [];
  toolBox[0] = [["读取其他顶层会话", "", "", 1, "Conversations", "", 0, [["conversations", "read"]], "h1", "call_read_1"]];
  toolBox[4] = [4, "c_aaaa111122223333"];
  toolBox[7] = ["conversations:read", ["c_9999000011112222"]];
  toolBox[10] = [["Worker", "c_deadbeef01234567", [null, null, null, null, [4, "c_deadbeef01234567"]]]];
  toolBox[12] = ["git -C /working_dir/c_7777888899990000/repo status", "clean"];
  const pEntry = [];
  pEntry[12] = toolBox;

  const canvasEntry = [];
  canvasEntry[0] = "c_aaaa111122223333_preview.html";
  canvasEntry[2] = "Interactive Preview";
  canvasEntry[9] = "preview.html";
  canvasEntry[14] = ["<!DOCTYPE html><html><body>ok</body></html>"];

  const cand0 = [];
  cand0[1] = ["Canvas ready"];
  cand0[8] = [2];
  cand0[30] = [canvasEntry];

  const parsed = parseGeminiDetail(
    { conv_id: "c_aaaa111122223333", kind: "task" },
    [[["c_aaaa111122223333", "r_1"], null, ["Build preview"], [[cand0], null, null, null, [pEntry]], [1766000500, 0]]],
  );
  assert.deepEqual(parsed.children, ["c_deadbeef01234567"]);
  assert.equal(parsed.messages[1].artifacts[0].title, "Interactive Preview");
  assert.equal(parsed.messages[1].artifacts[0].content, "<!DOCTYPE html><html><body>ok</body></html>");
  assert.ok(parsed.messages[1].calls.some((c) => c.tool === "conversations:read"));
  assert.ok(parsed.messages[1].calls.some((c) => c.tool === "execute_bash" && c.output === "clean"));

  const savedCursors = [];
  let attempts = 0;
  const runOnce = (cursors, force = false) =>
    syncSingleStream({
      daemonCall: async (p, _m, body) => {
        if (p === "sync/cursors") savedCursors.push(body);
        return {};
      },
      provider: "gemini",
      stream: "history:u0",
      connectSource: async () => ({
        identity: "dev@example.com",
        label: "dev",
        async list() {
          attempts++;
          if (attempts === 1) throw new Error("GS7W1_empty_response");
          return [];
        },
        async read(m) { return m; },
      }),
      identifyAccount: async () => ({ account_key: "gemini:acct1", label: "dev" }),
      cursors,
      runningKeys: new Set(),
      force,
      limiter: createSiteLimiter("gemini", { now: () => 1_766_000_000_000, sleep: async () => {} }),
    });

  await runOnce([]);
  assert.equal(savedCursors.at(-1).status, "sync_error");
  assert.equal(savedCursors.at(-1).last_error, "GS7W1_empty_response");

  const blockedCursor = [savedCursors.at(-1)];
  await runOnce(blockedCursor, false);
  assert.equal(attempts, 1);
  await runOnce(blockedCursor, true);
  assert.equal(attempts, 2);
  assert.equal(savedCursors.at(-1).status, "idle");
  assert.equal(savedCursors.at(-1).last_error, "");
});

test("Gemini multi-turn running turn without cand0 stays running instead of leaking turn 1 phase", () => {
  const newestFirst = [
    [["c_0123456789abcdef", "r_2"], null, [["start task"]], null, [1766000002, 0]],
    [
      ["c_0123456789abcdef", "r_1"],
      null,
      [["hi"]],
      [[[null, ["done"], null, null, null, null, null, null, [2]]]],
      [1766000001, 0],
    ],
  ];
  const parsed = parseGeminiDetail({ conv_id: "c_0123456789abcdef", kind: "chat" }, newestFirst);
  assert.equal(parsed.status, "running");

  const withIncompleteProgress = parseGeminiDetail(
    { conv_id: "c_0123456789abcdef", kind: "task" },
    [
      [
        ["c_0123456789abcdef", "r_2"],
        null,
        [["run step"]],
        [
          [[null, ["partial"], null, null, null, null, null, null, [2]]],
          null,
          null,
          null,
          [[null, null, null, null, null, null, null, null, null, null, null, null, [[], null, [], "", null, null, null, null, "Step", null, [], null, null, false]]],
        ],
        [1766000002, 0],
      ],
    ],
  );
  assert.equal(withIncompleteProgress.status, "running");

  for (const terminal of ["completed", "failed", "cancelled"]) {
    const doneNoCand0 = parseGeminiDetail(
      { conv_id: "c_0123456789abcdef", kind: "task", status: terminal },
      [[
        ["c_0123456789abcdef", "r_2"],
        null,
        [["run step"]],
        [null, null, null, null, [[null, null, null, null, null, null, null, null, null, null, null, null, [[], null, [], "", null, null, null, null, "Step", null, [], null, null, true]]]],
        [1766000002, 0],
      ]],
    );
    assert.equal(doneNoCand0.status, terminal);
    const afterRunningTurn1 = parseGeminiDetail(
      { conv_id: "c_0123456789abcdef", kind: "task", status: terminal },
      [
        [["c_0123456789abcdef", "r_2"], null, [["final turn"]], null, [1766000002, 0]],
        [["c_0123456789abcdef", "r_1"], null, [["turn 1"]], [[[null, ["streaming"], null, null, null, null, null, null, [1]]]], [1766000001, 0]],
      ],
    );
    assert.equal(afterRunningTurn1.status, terminal);
  }
});

test("ChatGPT parser attaches single-call tool output under non-tool parent and preserves initial turn_key", () => {
  const raw = {
    conversation_id: "gpt_conv_1",
    title: "tool test",
    current_node: "a_final",
    mapping: {
      root: { id: "root", parent: null, message: null },
      u1: { id: "u1", parent: "root", message: { id: "u1", author: { role: "user" }, content: { parts: ["search"] } } },
      a_call: {
        id: "a_call",
        parent: "u1",
        message: { id: "a_call", author: { role: "assistant" }, recipient: "web.search", content: { text: "q" } },
      },
      a_thought: {
        id: "a_thought",
        parent: "a_call",
        message: { id: "a_thought", author: { role: "assistant" }, content: { content_type: "reasoning_recap", text: "thinking" } },
      },
      t1: {
        id: "t1",
        parent: "a_thought",
        message: { id: "t1", author: { role: "tool" }, status: "finished_successfully", content: { parts: ["result body"] } },
      },
      a_final: {
        id: "a_final",
        parent: "t1",
        message: { id: "a_final", author: { role: "assistant" }, content: { parts: ["final answer"] } },
      },
    },
  };
  const parsed = parseChatGPTConversation(raw);
  assert.equal(parsed.messages.length, 2);
  assert.equal(parsed.messages[1].turn_key, "a_call");
  assert.equal(parsed.messages[1].calls[0].output, "result body");
  assert.equal(parsed.messages[1].text, "final answer");
});
