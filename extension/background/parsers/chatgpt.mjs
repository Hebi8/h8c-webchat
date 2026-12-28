function extractPartsText(parts) {
  if (!Array.isArray(parts)) return "";
  return parts
    .map((p) => (typeof p === "string" ? p : typeof p?.text === "string" ? p.text : ""))
    .filter(Boolean)
    .join("\n");
}

export function parseChatGPTTimeMs(value) {
  if (typeof value === "number" && Number.isFinite(value) && value > 0) {
    return value > 1e12 ? Math.round(value) : Math.round(value * 1000);
  }
  if (typeof value === "string" && value.trim()) {
    const asNum = Number(value);
    if (Number.isFinite(asNum) && asNum > 0) {
      return asNum > 1e12 ? Math.round(asNum) : Math.round(asNum * 1000);
    }
    return Date.parse(value) || 0;
  }
  return 0;
}

function decodeCanmoreArtifact(recipient, rawInput) {
  if (!rawInput) return null;
  try {
    const parsed = JSON.parse(rawInput);
    if (parsed && typeof parsed === "object") {
      if (typeof parsed.content === "string" && parsed.content) {
        return {
          kind: "canvas",
          title: typeof parsed.name === "string" && parsed.name ? parsed.name : recipient,
          content: parsed.content,
        };
      }
      if (Array.isArray(parsed.updates)) {
        const replacements = parsed.updates
          .map((u) => (typeof u?.replacement === "string" ? u.replacement : ""))
          .filter(Boolean)
          .join("\n\n");
        if (replacements) {
          return { kind: "canvas", title: recipient, content: replacements };
        }
      }
    }
  } catch {
    // Plain text / markdown payload.
  }
  return { kind: "canvas", title: recipient, content: rawInput };
}

// Linearizes ChatGPT's active branch from current_node backward via parent,
// rejecting broken/incomplete trees so truncated responses never wipe stored transcripts,
// and merging sequential assistant thought / tool / final-prose nodes within one assistant turn.
export function parseChatGPTConversation(raw) {
  if (!raw || typeof raw !== "object" || !raw.mapping) {
    throw new Error("invalid_chatgpt_payload");
  }
  if (!raw.current_node || !raw.mapping[raw.current_node]) {
    throw new Error("incomplete_chatgpt_tree");
  }

  const branch = [];
  const visited = new Set();
  for (let nodeID = raw.current_node; nodeID; ) {
    if (visited.has(nodeID)) throw new Error("cyclic_chatgpt_branch");
    visited.add(nodeID);
    const node = raw.mapping[nodeID];
    if (!node) {
      throw new Error("incomplete_chatgpt_tree");
    }
    if (node.message) {
      branch.push({ nodeID, message: node.message, parent: node.parent });
    }
    nodeID = node.parent;
  }
  branch.reverse();

  const messages = [];
  const callsByID = new Map();
  let pendingAssistant = null;

  const flushAssistant = () => {
    if (!pendingAssistant) return;
    if (
      pendingAssistant.text ||
      pendingAssistant.thinking ||
      pendingAssistant.calls.length > 0 ||
      pendingAssistant.artifacts.length > 0
    ) {
      messages.push(pendingAssistant);
    }
    pendingAssistant = null;
  };

  for (const { nodeID, message: m, parent } of branch) {
    const role = m?.author?.role;
    const content = m?.content || {};
    if (!role || role === "system") continue;
    if (role === "user" && m.metadata?.is_visually_hidden_from_conversation) continue;

    const contentType = content.content_type || "text";
    const bodyText =
      extractPartsText(content.parts) ||
      (typeof content.text === "string" ? content.text : "") ||
      (typeof content.content === "string" ? content.content : "") ||
      (typeof content.result === "string" ? content.result : "");
    const createdAtMs = parseChatGPTTimeMs(m.create_time);
    const model = m.metadata?.model_slug || "";

    if (role === "user") {
      flushAssistant();
      if (!bodyText) continue;
      messages.push({
        turn_key: m.id,
        role: "user",
        text: bodyText,
        calls: [],
        artifacts: [],
        model,
        created_at_ms: createdAtMs,
      });
      continue;
    }

    if (role === "tool") {
      const targetID = m.metadata?.call_id || m.metadata?.parent_id || parent;
      const existingCall = targetID ? callsByID.get(targetID) : null;
      if (existingCall) {
        existingCall.output = bodyText;
        existingCall.error = m.status === "failed";
      } else if (pendingAssistant?.calls.length === 1 && pendingAssistant.calls[0].output === undefined) {
        pendingAssistant.calls[0].output = bodyText;
        pendingAssistant.calls[0].error = m.status === "failed";
      }
      continue;
    }

    if (role === "assistant") {
      if (!pendingAssistant) {
        pendingAssistant = {
          turn_key: m.id,
          role: "assistant",
          text: "",
          thinking: "",
          calls: [],
          artifacts: [],
          model,
          created_at_ms: createdAtMs,
        };
      } else {
        if (!pendingAssistant.model && model) pendingAssistant.model = model;
        if (!pendingAssistant.created_at_ms && createdAtMs) pendingAssistant.created_at_ms = createdAtMs;
      }

      const explicitThoughts = Array.isArray(content.thoughts)
        ? content.thoughts
            .map((t) => t?.content || t?.summary || "")
            .filter(Boolean)
            .join("\n")
        : "";
      const isThoughtNode = contentType === "thoughts" || contentType === "reasoning_recap";
      const isToolCall = Boolean(m.recipient && m.recipient !== "all");

      if (explicitThoughts) {
        pendingAssistant.thinking = [pendingAssistant.thinking, explicitThoughts].filter(Boolean).join("\n");
      }
      if (isThoughtNode && bodyText) {
        pendingAssistant.thinking = [pendingAssistant.thinking, bodyText].filter(Boolean).join("\n");
      } else if (isToolCall) {
        const callKey = m.metadata?.call_id || m.id || nodeID;
        const call = {
          call: callKey,
          tool: m.recipient,
          input: bodyText,
        };
        pendingAssistant.calls.push(call);
        callsByID.set(callKey, call);
        if (m.id) callsByID.set(m.id, call);
        if (nodeID) callsByID.set(nodeID, call);
        if (/^(?:canmore|canvas)\./i.test(m.recipient) && bodyText) {
          const art = decodeCanmoreArtifact(m.recipient, bodyText);
          if (art) pendingAssistant.artifacts.push(art);
        }
      } else if (bodyText) {
        if (!pendingAssistant.turn_key && m.id) pendingAssistant.turn_key = m.id;
        pendingAssistant.text = [pendingAssistant.text, bodyText].filter(Boolean).join("\n\n");
      }
    }
  }
  flushAssistant();

  return {
    conv_id: raw.conversation_id || raw.id,
    title: raw.title || "",
    kind: "chat",
    model: raw.default_model_slug || "",
    created_at_ms: parseChatGPTTimeMs(raw.create_time),
    updated_at_ms: parseChatGPTTimeMs(raw.update_time),
    messages,
  };
}
