import {
  decodeBatch,
  parseGeminiDetail,
  parseMaZiqcList,
  parseRemyGoals,
} from "../parsers/gemini.mjs";
import { sanitizeLabel } from "../accounts.mjs";

const HOST = "https://gemini.google.com";
const BOOTSTRAP_TTL_MS = 10 * 60 * 1000;

// Filter slot 10 inside arg[2] (index 9, 0-based) MUST be 1 so MaZiqc includes Tasks.
export const buildMaZiqcArgs = (pinned, cursor = null) => [
  29,
  cursor,
  [pinned, null, 1, null, null, null, null, null, null, 1],
];

// GS7W1 (ListRemyGoals): empty args [] required by boq_gemini-web-uiserver_20261218+.
export const buildRemyGoalsArgs = () => [];

// hNvQHb detail payload: arg[4] = [0], arg[5] = [4, 52, 12] unlocking TaskProgress & Thoughts.
export const buildTurnDetailArgs = (convID, cursor = null) => [
  convID,
  100,
  cursor,
  1,
  [0],
  [4, 52, 12],
  null,
  1,
];

export function buildSourcePath(slot = "0", convID = "") {
  const base = slot === "0" ? "/app" : `/u/${slot}/app`;
  if (!convID) return base;
  const hex = convID.replace(/^c_/i, "");
  return `${base}/${hex}`;
}

async function readCheckedText(response) {
  const raw = await response.text();
  if (
    !raw.trimStart().startsWith(")]}'") &&
    /google\.com\/sorry|g-recaptcha|unusual traffic|\/sorry\//i.test(raw)
  ) {
    throw new Error("challenge");
  }
  return raw;
}

const bootstrapCache = new Map();

export function clearGeminiBootstrapCache() {
  bootstrapCache.clear();
}

async function loadBootstrap(request, slot, nowFn) {
  const now = nowFn();
  const cached = bootstrapCache.get(slot);
  if (cached && cached.expiresAt > now) return cached;

  const appPath = buildSourcePath(slot);
  const html = await readCheckedText(await request(HOST + appPath));
  const pick = (key) => html.match(new RegExp(`"${key}":"([^"]+)"`))?.[1] || "";
  const at = pick("SNlM0e");
  if (!at) throw new Error("login_required");

  const entry = {
    at,
    bl: pick("cfb2h"),
    sid: pick("FdrFJe"),
    email: pick("oPEP7c").toLowerCase(),
    expiresAt: now + BOOTSTRAP_TTL_MS,
  };
  bootstrapCache.set(slot, entry);
  return entry;
}

export async function createGeminiSource(request, slot = "0", { now = Date.now } = {}) {
  let boot = await loadBootstrap(request, slot, now);
  const boundEmail = boot.email;

  async function rpc(rpcID, args, convID = "") {
    const invoke = async () => {
      const q = new URLSearchParams({
        rpcids: rpcID,
        "source-path": buildSourcePath(slot, convID),
        authuser: String(slot),
        rt: "c",
      });
      if (boot.bl) q.set("bl", boot.bl);
      if (boot.sid) q.set("f.sid", boot.sid);

      const body = new URLSearchParams({
        at: boot.at,
        "f.req": JSON.stringify([[[rpcID, JSON.stringify(args), null, "generic"]]]),
      });
      const res = await request(`${HOST}/_/BardChatUi/data/batchexecute?${q}`, {
        method: "POST",
        body,
      });
      return decodeBatch(await readCheckedText(res), rpcID);
    };

    try {
      return await invoke();
    } catch (err) {
      if (err.message === "auth_required") {
        bootstrapCache.delete(slot);
        const refreshed = await loadBootstrap(request, slot, now);
        if (refreshed.email !== boundEmail) {
          // Slot account changed mid-stream: abort immediately so new account's data never writes to old account_key!
          throw new Error("account_changed");
        }
        boot = refreshed;
        return invoke();
      }
      throw err;
    }
  }

  return {
    slot: `u${slot}`,
    identity: boundEmail,
    label: boundEmail ? sanitizeLabel(boundEmail) : `u${slot}`,
    async list(sinceMs = 0) {
      const merged = new Map();

      // 1. Dedicated Remy Task list first so authoritative Task status (running/completed/cancelled) is known.
      // Non-auth schema errors degrade gracefully to MaZiqc (arg[2][9]=1), which also lists Tasks.
      try {
        const goals = parseRemyGoals(await rpc("GS7W1", buildRemyGoalsArgs()));
        for (const g of goals) {
          merged.set(g.conv_id, { ...g, authoritative_status: Boolean(g.status) });
        }
      } catch (err) {
        if (
          err?.message === "auth_required" ||
          err?.message === "account_changed" ||
          err?.message === "login_required" ||
          err?.message === "rate_limited" ||
          err?.message === "challenge"
        ) {
          throw err;
        }
      }

      // 2. Combined Chat + Task list (`MaZiqc` with arg[2][9]=1) across pinned & unpinned streams.
      for (const pinned of [1, 0]) {
        let cursor = null;
        while (true) {
          const data = await rpc("MaZiqc", buildMaZiqcArgs(pinned, cursor));
          const { items, nextCursor } = parseMaZiqcList(data);
          for (const item of items) {
            const prev = merged.get(item.conv_id);
            if (prev) {
              const itemIsNewer = (item.updated_at_ms || 0) > (prev.updated_at_ms || 0);
              merged.set(item.conv_id, {
                ...item,
                kind: prev.kind === "task" ? "task" : item.kind,
                status: prev.authoritative_status
                  ? prev.status
                  : itemIsNewer && item.status
                    ? item.status
                    : prev.status || item.status,
                authoritative_status: Boolean(prev.authoritative_status),
                title: prev.title || item.title,
                updated_at_ms: Math.max(prev.updated_at_ms || 0, item.updated_at_ms || 0),
              });
            } else {
              merged.set(item.conv_id, item);
            }
          }
          if (
            sinceMs > 0 &&
            items.length > 0 &&
            items.every((r) => r.updated_at_ms > 0 && r.updated_at_ms < sinceMs)
          ) {
            break;
          }
          if (!nextCursor || nextCursor === cursor) break;
          cursor = nextCursor;
        }
      }

      return [...merged.values()];
    },
    async read(meta) {
      const allTurns = [];
      let cursor = null;
      while (true) {
        const data = await rpc("hNvQHb", buildTurnDetailArgs(meta.conv_id, cursor), meta.conv_id);
        if (!Array.isArray(data?.[0])) {
          throw new Error("invalid_gemini_turns");
        }
        if (data[0].length === 0 && !cursor) {
          throw new Error("not_found");
        }
        allTurns.push(...data[0]);
        const nextCursor = typeof data[1] === "string" && data[1] ? data[1] : null;
        if (!nextCursor || nextCursor === cursor) break;
        cursor = nextCursor;
      }
      return parseGeminiDetail(meta, allTurns);
    },
  };
}
