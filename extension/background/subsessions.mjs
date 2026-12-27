export async function verifiedRead(source, meta) {
  const chat = await source.read(meta);
  if (chat.conv_id !== meta.conv_id) {
    throw new Error("conversation_mismatch");
  }
  return chat;
}

// Normalizes running session descriptors (`{ provider, account_key, conv_id }` or `"<account_key>/<provider>:<conv_id>"` or `"<provider>:<conv_id>"`)
// so each stream only refreshes running conversations belonging to its own `(provider, account_key)`.
export function collectAccountRunningConvIDs(runningKeys, runningSessions, provider, accountKey) {
  const convIDs = new Set();
  if (Array.isArray(runningSessions)) {
    for (const item of runningSessions) {
      if (
        item?.provider === provider &&
        item?.conv_id &&
        (!item.account_key || item.account_key === accountKey)
      ) {
        convIDs.add(item.conv_id);
      }
    }
  }
  if (runningKeys) {
    const scopedPrefix = `${accountKey}/${provider}:`;
    const barePrefix = `${provider}:`;
    for (const raw of runningKeys) {
      if (typeof raw !== "string") continue;
      if (raw.startsWith(scopedPrefix)) {
        convIDs.add(raw.slice(scopedPrefix.length));
      } else if (!raw.includes("/") && raw.startsWith(barePrefix)) {
        convIDs.add(raw.slice(barePrefix.length));
      }
    }
  }
  return convIDs;
}

export async function backfillSubsessions(daemonCall, source, accountInfo, topLevelIDs = new Set(), signal = null) {
  const visited = new Set();
  for (let hop = 0; hop < 2; hop++) {
    if (signal?.aborted) {
      throw signal.reason instanceof Error ? signal.reason : new Error("pairing_changed");
    }
    const params = new URLSearchParams({
      provider: accountInfo.provider,
      account_key: accountInfo.account_key,
    });
    const pending = await daemonCall(`subsessions/pending?${params}`);
    if (!Array.isArray(pending) || pending.length === 0) return;

    let progressed = 0;
    for (const item of pending) {
      if (signal?.aborted) {
        throw signal.reason instanceof Error ? signal.reason : new Error("pairing_changed");
      }
      if (visited.has(item.child_id)) continue;
      visited.add(item.child_id);

      if (topLevelIDs.has(String(item.child_id).toLowerCase())) {
        const stRes = await daemonCall("subsessions/state", "PUT", {
          provider: accountInfo.provider,
          child_id: item.child_id,
          state: "done",
        });
        if (stRes?.paused) throw new Error("install_paused");
        continue;
      }

      try {
        const subChat = await verifiedRead(source, {
          conv_id: item.child_id,
          parent_key: item.parent_key,
          kind: "subagent",
        });
        const postRes = await daemonCall("sessions", "POST", {
          ...subChat,
          provider: accountInfo.provider,
          account_key: accountInfo.account_key,
          parent_key: item.parent_key,
          parent_confirmed: true,
          kind: "subagent",
        });
        if (postRes?.paused) throw new Error("install_paused");
        const nextState = subChat.status === "running" ? "pending" : "done";
        const stateRes = await daemonCall("subsessions/state", "PUT", {
          provider: accountInfo.provider,
          child_id: item.child_id,
          state: nextState,
        });
        if (stateRes?.paused) throw new Error("install_paused");
        progressed++;
      } catch (err) {
        if (err?.message === "install_paused" || err?.message === "pairing_changed" || signal?.aborted) {
          throw err;
        }
        const state = err.message === "not_found" ? "not_found" : "pending";
        const errStateRes = await daemonCall("subsessions/state", "PUT", {
          provider: accountInfo.provider,
          child_id: item.child_id,
          state,
        });
        if (errStateRes?.paused) throw new Error("install_paused");
        if (state === "pending") throw err;
      }
    }
    if (progressed === 0) return;
  }
}
