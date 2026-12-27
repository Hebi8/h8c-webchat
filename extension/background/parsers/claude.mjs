const isoToMs = (v) => (typeof v === "string" ? Date.parse(v) || 0 : 0);
const stringifyInput = (v) => (typeof v === "string" ? v : v == null ? "" : JSON.stringify(v));
const ROOT_SENTINEL = "00000000-0000-4000-8000-000000000000";

function selectActiveClaudeBranch(raw) {
  const all = raw.chat_messages;
  if (!raw.current_leaf_message_uuid) return all;

  const byUUID = new Map();
  for (const m of all) {
    if (m?.uuid) byUUID.set(m.uuid, m);
  }
  if (!byUUID.has(raw.current_leaf_message_uuid)) {
    throw new Error("incomplete_claude_tree");
  }

  const branch = [];
  const visited = new Set();
  for (let cur = raw.current_leaf_message_uuid; cur && cur !== ROOT_SENTINEL; ) {
    if (visited.has(cur)) throw new Error("cyclic_claude_branch");
    visited.add(cur);
    const node = byUUID.get(cur);
    if (!node) {
      throw new Error("incomplete_claude_tree");
    }
    branch.push(node);
    cur = node.parent_message_uuid;
  }
  return branch.reverse();
}

function formatToolResultContent(content) {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content
    .map((item) => {
      if (typeof item === "string") return item;
      if (!item || typeof item !== "object") return "";
      if (typeof item.text === "string" && item.text) return item.text;
      if (item.title || item.url) {
        return [item.title, item.url, item.snippet].filter((x) => typeof x === "string" && x).join(" — ");
      }
      return JSON.stringify(item);
    })
    .filter(Boolean)
    .join("\n");
}

export function parseClaudeConversation(raw) {
  if (!raw || !Array.isArray(raw.chat_messages)) {
    throw new Error("invalid_claude_payload");
  }
  const activeMessages = selectActiveClaudeBranch(raw);
  const messages = [];
  const callsByID = new Map();

  for (const m of activeMessages) {
    const texts = [];
    const thoughts = [];
    const calls = [];
    const artifacts = [];

    for (const part of m.content || []) {
      if (!part || typeof part !== "object") continue;
      switch (part.type) {
        case "text":
          if (part.text) texts.push(part.text);
          break;
        case "thinking":
          if (part.thinking || part.text) thoughts.push(part.thinking || part.text);
          break;
        case "tool_use": {
          const inputStr = stringifyInput(part.input);
          const call = {
            call: part.id || `${m.uuid}:tool:${calls.length}`,
            tool: part.name || "tool",
            input: inputStr,
          };
          calls.push(call);
          if (part.id) callsByID.set(part.id, call);
          if (/artifact|canvas|create_file|repl/i.test(part.name || "")) {
            const content =
              typeof part.input?.content === "string"
                ? part.input.content
                : typeof part.input?.file_text === "string"
                  ? part.input.file_text
                  : inputStr;
            if (content) {
              const rawTitle =
                typeof part.input?.title === "string" && part.input.title
                  ? part.input.title
                  : typeof part.input?.path === "string" && part.input.path
                    ? part.input.path
                    : typeof part.name === "string" && part.name
                      ? part.name
                      : "Artifact";
              artifacts.push({
                kind: "canvas",
                title: rawTitle,
                content,
              });
            }
          }
          break;
        }
        case "tool_result": {
          const out = formatToolResultContent(part.content);
          const target = callsByID.get(part.tool_use_id);
          if (target) {
            target.output = out;
            target.error = Boolean(part.is_error);
          } else {
            calls.push({
              call: part.tool_use_id || `${m.uuid}:result:${calls.length}`,
              tool: typeof part.name === "string" && part.name ? part.name : "tool_result",
              output: out,
              error: Boolean(part.is_error),
            });
          }
          break;
        }
      }
    }

    const text = texts.join("\n\n") || (typeof m.text === "string" ? m.text : "");
    const thinking = thoughts.join("\n");
    if (!text && !thinking && calls.length === 0 && artifacts.length === 0) continue;

    messages.push({
      turn_key: m.uuid,
      role: m.sender === "human" ? "user" : m.sender === "assistant" ? "assistant" : "system",
      text,
      thinking,
      calls,
      artifacts,
      model: m.model || raw.model || "",
      created_at_ms: isoToMs(m.created_at),
    });
  }

  return {
    conv_id: raw.uuid,
    title: raw.name || "",
    kind: "chat",
    model: raw.model || "",
    created_at_ms: isoToMs(raw.created_at),
    updated_at_ms: isoToMs(raw.updated_at),
    messages,
  };
}
