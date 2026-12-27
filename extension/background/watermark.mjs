const MAX_WATERMARK_IDS = 200;
export const WATERMARK_STORAGE_PREFIX = "wm_seen:";

export function watermarkKey(provider, accountKey, stream, pairScope = "") {
  return pairScope ? `${pairScope}|${provider}|${accountKey}|${stream}` : `${provider}|${accountKey}|${stream}`;
}

export function createMemoryWatermarkTracker() {
  const entries = new Map();
  return {
    get(key) {
      const val = entries.get(key);
      return val ? { ms: val.ms, ids: new Set(val.ids) } : null;
    },
    set(key, record) {
      if (!record || !(record.ms > 0)) return;
      const ids = [...new Set(record.ids || [])].slice(-MAX_WATERMARK_IDS);
      entries.set(key, { ms: record.ms, ids });
    },
  };
}

export function createStorageWatermarkTracker(storage, allStored) {
  return {
    get(key) {
      const val = allStored[`${WATERMARK_STORAGE_PREFIX}${key}`];
      return val?.ms > 0 ? { ms: val.ms, ids: new Set(Array.isArray(val.ids) ? val.ids : []) } : null;
    },
    async set(key, record) {
      if (!record || !(record.ms > 0)) return;
      const value = { ms: record.ms, ids: [...new Set(record.ids || [])].slice(-MAX_WATERMARK_IDS) };
      const sKey = `${WATERMARK_STORAGE_PREFIX}${key}`;
      allStored[sKey] = value;
      await storage.set({ [sKey]: value });
    },
  };
}
