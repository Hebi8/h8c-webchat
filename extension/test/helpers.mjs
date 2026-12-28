export function createMemoryStorage(initial = {}) {
  const data = { ...initial };
  return {
    data,
    async get(keys) {
      if (keys == null) return { ...data };
      if (typeof keys === "string") {
        return keys in data ? { [keys]: structuredClone(data[keys]) } : {};
      }
      if (Array.isArray(keys)) {
        const out = {};
        for (const k of keys) {
          if (k in data) out[k] = structuredClone(data[k]);
        }
        return out;
      }
      return {};
    },
    async set(items) {
      for (const [k, v] of Object.entries(items)) {
        data[k] = structuredClone(v);
      }
    },
    async remove(key) {
      delete data[key];
    },
  };
}
