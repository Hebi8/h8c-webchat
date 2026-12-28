export const isConvID = (v) => typeof v === "string" && /^c_[0-9a-f]+$/i.test(v);
export const isChildConvID = (v) => typeof v === "string" && /^c_[0-9a-f]{16}$/i.test(v);

export function parseTimestampMs(stamp) {
  if (!Array.isArray(stamp) || typeof stamp[0] !== "number") return 0;
  return Math.floor(stamp[0] * 1000 + (typeof stamp[1] === "number" ? stamp[1] / 1e6 : 0));
}

export function decodeBatch(raw, rpcID) {
  for (const line of raw.split("\n")) {
    const trimmed = line.trimStart();
    if (!trimmed.startsWith("[")) continue;
    let frame;
    try {
      frame = JSON.parse(trimmed);
    } catch {
      continue;
    }
    if (!Array.isArray(frame)) continue;
    for (const row of frame) {
      if (!Array.isArray(row) || row[0] !== "wrb.fr" || row[1] !== rpcID) continue;
      if (row[2] == null) {
        const code = Array.isArray(row[5]) ? row[5][0] : row[5];
        if (code === 5) throw new Error("not_found");
        if (code === 8 || code === 429) throw new Error("rate_limited");
        if (code === 16 || code === 401) throw new Error("auth_required");
        throw new Error(`${rpcID}_empty_response`);
      }
      return JSON.parse(row[2]);
    }
  }
  throw new Error(`${rpcID}_missing_response`);
}

function mapRemyStatus(code) {
  if (code === 2) return "running";
  if (code === 3) return "completed";
  if (code === 8) return "cancelled";
  if (typeof code === "number" && code >= 4 && code <= 7) return "failed";
  return "";
}

// MaZiqc combined list response: data[1] = nextCursor, data[2] = conversation rows.
// Task rows expose slot[19] === true and/or slot[16] === [null, "c_<hex>"].
export function parseMaZiqcList(data) {
  const rows = Array.isArray(data?.[2]) ? data[2] : [];
  const items = [];
  for (const row of rows) {
    if (!Array.isArray(row)) continue;
    const taskSlotID = Array.isArray(row[16]) && isConvID(row[16][1]) ? row[16][1] : "";
    const convID = isConvID(row[0]) ? row[0] : taskSlotID;
    if (!convID) continue;

    const isTask = row[19] === true || Boolean(taskSlotID);
    const badgeCode = typeof row[22] === "number" ? row[22] : typeof row[24] === "number" ? row[24] : 0;
    items.push({
      conv_id: convID,
      title: typeof row[1] === "string" ? row[1] : "",
      updated_at_ms: parseTimestampMs(row[5]),
      kind: isTask ? "task" : "chat",
      status: mapRemyStatus(badgeCode),
    });
  }
  const nextCursor = typeof data?.[1] === "string" && data[1] ? data[1] : null;
  return { items, nextCursor };
}

// GS7W1 (ListRemyGoals): payload [[2,3,4,5,6,7,8], 50] -> goal rows in data[0] (or top-level array).
// Positional fields: [0]/[13] = CID, [1] = title, [2] = status (2 running, 3 completed, 8 cancelled), [16] = timestamp.
export function parseRemyGoals(data) {
  const rows = Array.isArray(data?.[0])
    ? isConvID(data[0][0]) || isConvID(data[0][13])
      ? data
      : data[0]
    : [];
  const byID = new Map();
  for (const row of rows) {
    if (!Array.isArray(row) || typeof row[2] !== "number") continue;
    const convID = isConvID(row[0]) ? row[0] : isConvID(row[13]) ? row[13] : "";
    if (!convID) continue;
    const updated = Math.max(parseTimestampMs(row[16]), parseTimestampMs(row[5]));
    const prev = byID.get(convID);
    if (prev && prev.updated_at_ms > updated) continue;
    byID.set(convID, {
      conv_id: convID,
      title: typeof row[1] === "string" && row[1] ? row[1] : prev?.title || "",
      updated_at_ms: updated,
      kind: "task",
      status: mapRemyStatus(row[2]) || prev?.status || "",
    });
  }
  return [...byID.values()];
}

function walkValues(value, fn) {
  if (value == null) return;
  fn(value);
  if (Array.isArray(value)) {
    for (const item of value) walkValues(item, fn);
  } else if (typeof value === "object") {
    for (const item of Object.values(value)) walkValues(item, fn);
  }
}

function extractPromptText(turnInput) {
  const head = turnInput?.[0];
  if (typeof head === "string") return head;
  if (Array.isArray(head)) {
    return head.filter((part) => typeof part === "string" && part.length > 0).join("\n");
  }
  return "";
}

function extractCandidateMarkdown(slot) {
  if (typeof slot === "string") return slot;
  if (Array.isArray(slot)) {
    if (typeof slot[0] === "string") return slot[0];
    return slot
      .map((item) =>
        typeof item === "string" ? item : Array.isArray(item) && typeof item[0] === "string" ? item[0] : "",
      )
      .filter(Boolean)
      .join("\n");
  }
  return "";
}

// Strict structural detection for action_card_content approval echoes so user prose mentioning
// the token `action_card_content` is never hidden or misclassified.
function detectApprovalEcho(turnInput, promptText) {
  const trimmed = promptText.trim();
  if (/^<action_card_content(?:\s[^>]*)?(?:\/>|>[\s\S]*<\/action_card_content>)$/i.test(trimmed)) {
    return true;
  }
  if (trimmed.startsWith("{") && trimmed.endsWith("}")) {
    try {
      const parsed = JSON.parse(trimmed);
      if (
        parsed &&
        typeof parsed === "object" &&
        !Array.isArray(parsed) &&
        Object.keys(parsed).length === 1 &&
        parsed.action_card_content &&
        typeof parsed.action_card_content === "object"
      ) {
        return true;
      }
    } catch {
      // Normal code/JSON snippet in prompt.
    }
  }
  let structural = false;
  walkValues(turnInput?.slice?.(1), (item) => {
    if (
      Array.isArray(item) &&
      item[0] === "action_card_content" &&
      item[1] != null &&
      typeof item[1] === "object"
    ) {
      structural = true;
    } else if (
      item &&
      typeof item === "object" &&
      !Array.isArray(item) &&
      item.action_card_content &&
      typeof item.action_card_content === "object"
    ) {
      structural = true;
    }
  });
  return structural;
}

// Positional TaskProgress decoder for conv_turn[3][4] (unlocked by extension mask [4, 52, 12]):
// Container entry[12]: [0] = tool calls, [2] = steps [[id, kind, title]], [3] = summary, [8] = title,
// [10] = spawned subagents, [12] = shell execution [cmd, stdout], [13] = completed.
function extractTaskProgressCalls(turnID, progressSlot) {
  if (!Array.isArray(progressSlot)) return [];
  const calls = [];
  let seq = 0;
  for (const entry of progressSlot) {
    if (!Array.isArray(entry)) continue;
    const box = Array.isArray(entry[12]) ? entry[12] : null;
    if (!box) {
      const ext = Array.isArray(entry[1]) ? entry[1] : null;
      const extLabel = typeof ext?.[1]?.[2] === "string" ? ext[1][2] : typeof ext?.[0] === "string" ? ext[0] : "";
      if (extLabel) {
        calls.push({ call: `${turnID}:progress:${seq++}`, tool: extLabel, input: "", output: "" });
      }
      continue;
    }
    const groupTitle = typeof box[8] === "string" ? box[8] : "";
    const summary = typeof box[3] === "string" ? box[3] : "";
    const completed = box[13] === true;
    const steps = Array.isArray(box[2]) ? box[2] : [];

    if (Array.isArray(box[0])) {
      for (const tc of box[0]) {
        if (!Array.isArray(tc)) continue;
        const explanation = typeof tc[0] === "string" ? tc[0] : "";
        const appLabel = typeof tc[4] === "string" ? tc[4] : "";
        const fnPair = Array.isArray(tc[7]?.[0]) ? tc[7][0].filter((x) => typeof x === "string" && x) : [];
        const toolName =
          fnPair.length === 2 && fnPair[0] === fnPair[1]
            ? fnPair[0]
            : fnPair.join(":") || appLabel || "ToolCall";
        if (toolName || explanation) {
          calls.push({
            call: typeof tc[9] === "string" && tc[9] ? tc[9] : `${turnID}:progress:${seq++}`,
            tool: toolName,
            input: explanation,
            output: "",
          });
        }
      }
    }

    if (Array.isArray(box[12]) && typeof box[12][0] === "string" && box[12][0].trim()) {
      calls.push({
        call: `${turnID}:progress:${seq++}`,
        tool: "execute_bash",
        input: box[12][0],
        output: typeof box[12][1] === "string" ? box[12][1] : "",
      });
    }

    if (steps.length > 0) {
      for (const step of steps) {
        if (!Array.isArray(step)) continue;
        const stepTitle = typeof step[2] === "string" ? step[2] : typeof step[1] === "string" ? step[1] : "";
        if (!stepTitle && !summary) continue;
        calls.push({
          call: `${turnID}:progress:${seq++}`,
          tool: "TaskProgress",
          input: groupTitle,
          output: stepTitle || summary,
        });
      }
      if (summary && completed) {
        calls.push({
          call: `${turnID}:progress:${seq++}`,
          tool: "TaskProgressSummary",
          input: groupTitle,
          output: summary,
        });
      }
    } else if (groupTitle || summary) {
      calls.push({
        call: `${turnID}:progress:${seq++}`,
        tool: "TaskProgress",
        input: groupTitle,
        output: summary || groupTitle,
      });
    }
  }
  return calls;
}

function extractCallbackText(callbackSlot) {
  if (!callbackSlot) return "";
  const lines = [];
  walkValues(callbackSlot, (v) => {
    if (typeof v === "string" && v.trim()) lines.push(v.trim());
  });
  return lines.join("\n");
}

// Extract hidden child subagent IDs (`c_<16hex>`) strictly from authoritative subagent slots:
// - `turn[13]` automated subagent callbacks
// - `turn[3][4][*][12][10]` spawned subagent descriptors
// - explicit `Subagent ID: c_<16hex>` markers
// Never match arbitrary `conversations:read` tool args or `/working_dir/c_<16hex>` paths referencing top-level sessions!
function collectStructuralChildren(turn, found) {
  const scanSubagentID = (v) => {
    if (typeof v !== "string") return;
    for (const m of v.matchAll(/\bSubagent ID:\s*(c_[0-9a-f]{16})\b/gi)) {
      found.add(m[1].toLowerCase());
    }
  };

  walkValues(turn[13], (v) => {
    scanSubagentID(v);
    if (isChildConvID(v)) found.add(v.toLowerCase());
  });
  if (Array.isArray(turn[3]?.[4])) {
    for (const entry of turn[3][4]) {
      walkValues(entry?.[12]?.[10], (v) => {
        scanSubagentID(v);
        if (isChildConvID(v)) found.add(v.toLowerCase());
      });
      walkValues(entry, scanSubagentID);
    }
  }
}

// Positional Canvas / Deep Research artifact decoder on cand0[30].
function extractPositionalCanvas(canvasSlot) {
  if (!Array.isArray(canvasSlot) || canvasSlot.length === 0) return [];
  const artifacts = [];
  const entries = Array.isArray(canvasSlot[0]) ? canvasSlot : [canvasSlot];

  for (const entry of entries) {
    if (!Array.isArray(entry)) continue;
    const directBody = typeof entry[14]?.[0] === "string" ? entry[14][0].trim() : "";
    if (directBody) {
      const directTitle =
        (typeof entry[2] === "string" && entry[2].trim()) ||
        (typeof entry[9] === "string" && entry[9].trim()) ||
        "Canvas";
      artifacts.push({ kind: "canvas", title: directTitle, content: entry[14][0] });
      continue;
    }
    const strings = [];
    walkValues(entry, (v) => {
      if (typeof v === "string" && v.trim()) strings.push(v);
    });
    const filtered = strings.filter(
      (s) => !(!/\s/.test(s) && /^(?:[a-z]+\/[a-z0-9.+-]+|(?:doc|canvas|c|id)_[a-z0-9_.-]+|[0-9a-f-]{16,64})$/i.test(s)),
    );
    if (filtered.length === 0) continue;
    if (filtered.length === 1) {
      artifacts.push({ kind: "canvas", title: "Canvas", content: filtered[0] });
    } else {
      artifacts.push({
        kind: "canvas",
        title: filtered[0].length <= 140 && !filtered[0].includes("\n") ? filtered[0] : "Canvas",
        content: filtered.slice(1).join("\n\n") || filtered[0],
      });
    }
  }
  return artifacts;
}

export function parseGeminiDetail(meta, newestFirstTurns) {
  const messages = [];
  const children = new Set();
  let verifiedConvID = "";
  let kind = meta.kind || "chat";
  let latestPhase = 0;

  const chronological = newestFirstTurns.slice().reverse();
  for (let idx = 0; idx < chronological.length; idx++) {
    const turn = chronological[idx];
    if (!Array.isArray(turn)) continue;

    const turnConvID = turn[0]?.[0];
    if (isConvID(turnConvID)) {
      if (turnConvID !== meta.conv_id) {
        throw new Error("conversation_mismatch");
      }
      verifiedConvID = turnConvID;
    }

    const turnID = typeof turn[0]?.[1] === "string" && turn[0][1] ? turn[0][1] : `t${idx + 1}`;
    const createdAtMs = parseTimestampMs(turn[4]);
    const cand0 = turn[3]?.[0]?.[0];

    collectStructuralChildren(turn, children);

    const prompt = extractPromptText(turn[2]);
    const isApproval = detectApprovalEcho(turn[2], prompt);
    if (prompt || isApproval) {
      messages.push({
        turn_key: `${turnID}:user`,
        role: "user",
        text: prompt,
        is_approval_echo: isApproval,
        created_at_ms: createdAtMs,
      });
    }

    const calls = extractTaskProgressCalls(turnID, turn[3]?.[4]);
    const callbackText = extractCallbackText(turn[13]);
    if (callbackText) {
      calls.push({
        call: `${turnID}:callback`,
        tool: "AutomatedCallback",
        output: callbackText,
      });
    }

    if ((calls.length > 0 || isApproval || children.size > 0) && kind === "chat") {
      kind = "task";
    }

    const boxes = Array.isArray(turn[3]?.[4]) ? turn[3][4].map((e) => e?.[12]).filter(Array.isArray) : [];
    const hasIncomplete = boxes.some((b) => b[13] === false);
    const hasCompleted = !hasIncomplete && boxes.some((b) => b[13] === true);
    const candPhase = typeof cand0?.[8]?.[0] === "number" && cand0[8][0] > 0 ? cand0[8][0] : 0;
    const isTerminalMeta = meta.status === "completed" || meta.status === "failed" || meta.status === "cancelled";
    const turnPhase = hasIncomplete
      ? 1
      : candPhase || (hasCompleted || (!Array.isArray(cand0) && isTerminalMeta) ? 2 : !Array.isArray(cand0) && (calls.length > 0 || prompt || isApproval) ? 1 : 0);
    if (turnPhase > 0) {
      latestPhase = turnPhase;
    }

    if (Array.isArray(cand0) || calls.length > 0) {
      const assistantText = extractCandidateMarkdown(cand0?.[1]);
      const thinkingText = extractCandidateMarkdown(cand0?.[37]);
      const artifacts = extractPositionalCanvas(cand0?.[30]);

      if (assistantText || thinkingText || calls.length > 0 || artifacts.length > 0) {
        messages.push({
          turn_key: `${turnID}:assistant`,
          role: "assistant",
          text: assistantText,
          thinking: thinkingText,
          calls,
          artifacts,
          created_at_ms: createdAtMs,
        });
      }
    }
  }

  if (!verifiedConvID) {
    throw new Error("unverified_gemini_conversation");
  }

  // Respect authoritative GS7W1 status when present; otherwise derive strictly from the LATEST turn's candidate phase.
  let status = meta.status || "";
  if (!meta.authoritative_status) {
    if (latestPhase === 1) {
      status = "running";
    } else if (latestPhase === 2 && status !== "cancelled" && status !== "failed") {
      status = "completed";
    }
  }

  const selfLower = meta.conv_id.toLowerCase();
  const parentLower = (meta.parent_key?.split(":")[1] || "").toLowerCase();
  const childList = [...children].filter((id) => id !== selfLower && id !== parentLower);

  return {
    ...meta,
    conv_id: verifiedConvID,
    kind,
    status,
    messages,
    children: childList,
  };
}
