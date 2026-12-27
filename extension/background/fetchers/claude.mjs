import { parseClaudeConversation } from "../parsers/claude.mjs";
import { sanitizeLabel } from "../accounts.mjs";

const HOST = "https://claude.ai";

export async function createClaudeSources(request) {
  const orgRes = await request(`${HOST}/api/organizations`);
  const orgs = await orgRes.json();
  if (!Array.isArray(orgs) || orgs.length === 0) {
    throw new Error("login_required");
  }
  const chatOrgs = orgs.filter(
    (o) => o?.uuid && (!Array.isArray(o.capabilities) || o.capabilities.includes("chat")),
  );
  const targets = chatOrgs.length > 0 ? chatOrgs : orgs.filter((o) => o?.uuid);
  if (targets.length === 0) throw new Error("login_required");

  return targets.map((org, idx) => {
    const email = String(org.email_address || "").trim().toLowerCase();
    const orgName = String(org.name || "").trim();
    return {
      slot: idx === 0 ? "default" : `org_${org.uuid}`,
      stream: idx === 0 ? "history" : `history:${org.uuid}`,
      identity: org.uuid,
      altIdentities: [
        org.uuid,
        orgName,
        ...(targets.length === 1 && email ? [email] : []),
      ].filter(Boolean),
      label: sanitizeLabel(orgName || email || "claude"),
      async list(sinceMs = 0) {
        const byID = new Map();
        let offset = 0;
        const limit = 30;
        while (true) {
          const res = await request(
            `${HOST}/api/organizations/${encodeURIComponent(org.uuid)}/chat_conversations?limit=${limit}&offset=${offset}`,
          );
          const items = await res.json();
          if (!Array.isArray(items) || items.length === 0) break;

          let allOlderThanWatermark = true;
          for (const item of items) {
            if (!item?.uuid) continue;
            const updatedMs = Date.parse(item.updated_at) || 0;
            if (sinceMs <= 0 || updatedMs === 0 || updatedMs >= sinceMs) {
              allOlderThanWatermark = false;
              byID.set(item.uuid, {
                conv_id: item.uuid,
                title: item.name || "",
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
        const url = `${HOST}/api/organizations/${encodeURIComponent(org.uuid)}/chat_conversations/${encodeURIComponent(meta.conv_id)}?tree=True&rendering_mode=messages&render_all_tools=true`;
        const res = await request(url);
        return parseClaudeConversation(await res.json());
      },
    };
  });
}

export async function createClaudeSource(request) {
  const sources = await createClaudeSources(request);
  return sources[0];
}
