// Collects all incremental list pages first (with 1-row overlap & dedup by ID) so slow per-conversation
// detail reads never suffer offset pagination drift when threads update or delete mid-sync.
export async function collectOverlapPages({ limit, sinceMs = 0, fetchPage, mapItem }) {
  const byID = new Map();
  let offset = 0;
  while (true) {
    const items = await fetchPage(offset, limit);
    if (!Array.isArray(items) || items.length === 0) break;

    let allOlderThanWatermark = true;
    for (const item of items) {
      const mapped = mapItem(item);
      if (!mapped?.conv_id) continue;
      if (sinceMs <= 0 || mapped.updated_at_ms === 0 || mapped.updated_at_ms >= sinceMs) {
        allOlderThanWatermark = false;
        byID.set(mapped.conv_id, mapped);
      }
    }
    if ((sinceMs > 0 && allOlderThanWatermark) || items.length < limit) break;
    offset += Math.max(1, items.length - 1);
  }
  return [...byID.values()];
}
