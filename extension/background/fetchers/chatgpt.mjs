import { parseChatGPTConversation, parseChatGPTTimeMs } from "../parsers/chatgpt.mjs";
import { sanitizeLabel } from "../accounts.mjs";
import { collectOverlapPages } from "./paginate.mjs";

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
    list(sinceMs = 0) {
      return collectOverlapPages({
        limit: 28,
        sinceMs,
        fetchPage: async (offset, limit) => {
          const res = await request(
            `${HOST}/backend-api/conversations?offset=${offset}&limit=${limit}&order=updated`,
            { headers },
          );
          const page = await res.json();
          return Array.isArray(page?.items) ? page.items : [];
        },
        mapItem: (item) =>
          item?.id && { conv_id: item.id, title: item.title || "", updated_at_ms: parseChatGPTTimeMs(item.update_time), kind: "chat" },
      });
    },
    async read(meta) {
      const res = await request(`${HOST}/backend-api/conversation/${encodeURIComponent(meta.conv_id)}`, {
        headers,
      });
      return parseChatGPTConversation(await res.json());
    },
  };
}
