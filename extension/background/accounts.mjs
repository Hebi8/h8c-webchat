// Unified account identity binding across Background Service Worker and Content Script Capsule.
// Never sends raw email/user IDs outside the browser: digests canonical lowercase identity to 16-byte hex (32 hex chars).

export function sanitizeLabel(raw) {
  const trimmed = String(raw || "").trim();
  if (!trimmed) return "";
  const withoutDomain = trimmed.includes("@") ? trimmed.split("@")[0].trim() : trimmed;
  return withoutDomain.slice(0, 64);
}

export async function sha256Hex16(input) {
  const bytes = await globalThis.crypto.subtle.digest("SHA-256", new TextEncoder().encode(input));
  return Array.from(new Uint8Array(bytes).slice(0, 16), (b) => b.toString(16).padStart(2, "0")).join("");
}

export function resolveProviderSlot(provider, pathname = "/") {
  if (provider === "gemini") {
    const m = pathname.match(/^\/u\/(\d+)(?:\/|$)/);
    return m ? `u${m[1]}` : "u0";
  }
  return "default";
}

function resolvedSlotKey(provider, slot) {
  return `resolved_slot:${provider}:${slot}`;
}

export function aliasStorageKey(accountKey) {
  return `alias:${accountKey}`;
}

export function isPlaceholderKey(provider, accountKey) {
  return accountKey === `${provider}:default` || /^gemini:u\d+$/.test(accountKey);
}

export async function rememberBackgroundAccount(storage, provider, source) {
  const slot = source.slot || "default";
  const rawID = String(source.identity || "").trim().toLowerCase();
  const baseKey = rawID ? `${provider}:${await sha256Hex16(rawID)}` : `${provider}:${slot}`;

  const altInputs = [rawID, ...(Array.isArray(source.altIdentities) ? source.altIdentities : [])]
    .map((v) => String(v || "").trim().toLowerCase())
    .filter(Boolean);
  const altHashes = [...new Set(await Promise.all(altInputs.map((v) => sha256Hex16(v))))];

  const baseEntry = {
    account_key: baseKey,
    label: sanitizeLabel(source.label),
    alt_hashes: altHashes,
  };
  if (rawID) {
    await storage.set({ [resolvedSlotKey(provider, slot)]: baseEntry });
  }

  const aKey = aliasStorageKey(baseKey);
  const slotAliasKey = aliasStorageKey(`${provider}:${slot}`);
  const stored = await storage.get([aKey, slotAliasKey]);
  if (stored[aKey]?.account_key) {
    return stored[aKey];
  }
  if (!rawID && stored[slotAliasKey]?.account_key) {
    return stored[slotAliasKey];
  }
  return { account_key: baseEntry.account_key, label: baseEntry.label };
}

export async function resolveCapsuleAccount(storage, provider, pathname, domHint = {}) {
  const slot = resolveProviderSlot(provider, pathname);
  const rKey = resolvedSlotKey(provider, slot);
  const allStored = provider === "claude" ? await storage.get(null) : await storage.get(rKey);
  let cachedSW = allStored[rKey] || null;

  const rawHint = String(domHint.raw || "").trim().toLowerCase();
  const cleanLabel = sanitizeLabel(domHint.label);
  const strongKind = domHint.kind === "email" || domHint.kind === "id";
  const hintHash = rawHint ? await sha256Hex16(rawHint) : "";

  // On Claude multi-org accounts, match active sidebar org name/id against any discovered `resolved_slot:claude:*`.
  if (provider === "claude" && hintHash) {
    const matchedOrg = Object.entries(allStored).find(
      ([k, v]) =>
        k.startsWith("resolved_slot:claude:") &&
        Array.isArray(v?.alt_hashes) &&
        v.alt_hashes.includes(hintHash),
    )?.[1];
    if (matchedOrg?.account_key) {
      cachedSW = matchedOrg;
    }
  }

  let base = null;
  if (strongKind && hintHash) {
    if (cachedSW?.account_key && Array.isArray(cachedSW.alt_hashes) && cachedSW.alt_hashes.includes(hintHash)) {
      base = {
        account_key: cachedSW.account_key,
        label: sanitizeLabel(cleanLabel || cachedSW.label),
      };
    } else {
      base = {
        account_key: `${provider}:${hintHash}`,
        label: cleanLabel,
      };
    }
  } else if (cachedSW?.account_key) {
    base = {
      account_key: cachedSW.account_key,
      label: sanitizeLabel(cachedSW.label || cleanLabel),
    };
  } else if (hintHash) {
    base = {
      account_key: `${provider}:${hintHash}`,
      label: cleanLabel,
    };
  } else {
    base = {
      account_key: `${provider}:${slot}`,
      label: cleanLabel,
    };
  }

  const primaryAliasKey = aliasStorageKey(base.account_key);
  const slotAliasKey = aliasStorageKey(`${provider}:${slot}`);
  const aliasStored = await storage.get([primaryAliasKey]);
  const alias = aliasStored[primaryAliasKey] || null;

  return {
    slot,
    aliasSlot: isPlaceholderKey(provider, base.account_key) ? slotAliasKey : primaryAliasKey,
    base,
    alias,
  };
}
