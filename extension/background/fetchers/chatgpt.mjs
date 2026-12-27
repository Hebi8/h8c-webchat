import { parseChatGPTConversation, parseChatGPTTimeMs } from "../parsers/chatgpt.mjs";
import { sanitizeLabel } from "../accounts.mjs";

const HOST = "https://chatgpt.com";

export async function createChatGPTSource(request) {
  const sessionRes = await request(`${HOST}/api/auth/session`);
  const session = await sessionRes.json();
  const token = session?.accessToken;
  if (!token) throw new Error("login_required");

  const email = (session.user?.email || "").toLowerCase();
  const userID = session.user?.id || "";
  const headers = { Authorization: `Bearer ${token}` };

  return {
    slot: "default",
    identity: email || userID,
    altIdentities: [email, userID].filter(Boolean),
    label: sanitizeLabel(email || session.user?.name || ""),
    // Collects all incremental list pages first (with 1-row overlap & dedup by ID) so slow per-conversation
    // detail reads never suffer offset pagination drift when threads update or delete mid-sync.
    async list(sinceMs = 0) {
      const byID = new Map();
      let offset = 0;
      const limit = 28;
      while (true) {
        const res = await request(
          `${HOST}/backend-api/conversations?offset=${offset}&limit=${limit}&order=updated`,
          { headers },
        );
        const page = await res.json();
        const items = Array.isArray(page?.items) ? page.items : [];
        if (items.length === 0) break;

        let allOlderThanWatermark = true;
        for (const item of items) {
          if (!item?.id) continue;
          const updatedMs = parseChatGPTTimeMs(item.update_time);
          if (sinceMs <= 0 || updatedMs === 0 || updatedMs >= sinceMs) {
            allOlderThanWatermark = false;
            byID.set(item.id, {
              conv_id: item.id,
              title: item.title || "",
              updated_at_ms: updatedMs,
              kind: "chat",
            });
          }
        }
        if ((sinceMs > 0 && allOlderThanWatermark) || items.length < limit) break;
        offset += Math.max(1, items.length - 1);
      }
      return [...byID.values()];
    },
    async read(meta) {
      const res = await request(`${HOST}/backend-api/conversation/${encodeURIComponent(meta.conv_id)}`, {
        headers,
      });
      return parseChatGPTConversation(await res.json());
    },
  };
}
