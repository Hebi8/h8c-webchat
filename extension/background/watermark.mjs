const MAX_WATERMARK_IDS = 200;
const MAX_NOT_FOUND_IDS = 64;
export const WATERMARK_STORAGE_PREFIX = "wm_seen:";

function parseRecord(val, asSet) {
  if (!val || typeof val !== "object") return null;
  const ms = val.ms > 0 ? val.ms : 0;
  const notFound = {};
  if (val.notFound && typeof val.notFound === "object") {
    for (const [k, v] of Object.entries(val.notFound).filter(([k, v]) => k && Number.isInteger(v) && v > 0).slice(0, MAX_NOT_FOUND_IDS)) {
      notFound[k] = v;
    }
  }
  const hasNF = Object.keys(notFound).length > 0;
  if (!ms && !hasNF) return null;
  if (asSet) return { ms, ids: new Set(Array.isArray(val.ids) ? val.ids : []), notFound };
  const ids = ms ? [...new Set(val.ids || [])].slice(-MAX_WATERMARK_IDS) : [];
  return hasNF ? { ms, ids, notFound } : { ms, ids };
}

export function watermarkKey(provider, accountKey, stream, pairScope = "") {
  return pairScope ? `${pairScope}|${provider}|${accountKey}|${stream}` : `${provider}|${accountKey}|${stream}`;
}

export function createMemoryWatermarkTracker() {
  const entries = new Map();
  return {
    get: (key) => parseRecord(entries.get(key), true),
    set(key, record) {
      const value = parseRecord(record, false);
      if (!value) entries.delete(key);
      else entries.set(key, value);
    },
  };
}

export function createStorageWatermarkTracker(storage, allStored) {
  return {
    get: (key) => parseRecord(allStored[`${WATERMARK_STORAGE_PREFIX}${key}`], true),
    async set(key, record) {
      const sKey = `${WATERMARK_STORAGE_PREFIX}${key}`;
      const value = parseRecord(record, false);
      if (!value) {
        delete allStored[sKey];
        await storage.remove?.(sKey);
        return;
      }
      allStored[sKey] = value;
      await storage.set({ [sKey]: value });
    },
  };
}
