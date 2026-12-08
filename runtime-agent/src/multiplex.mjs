import { frameByteLength } from "./framing.mjs";
// Logical channels reuse the existing authenticated transport, bounded writer
// and per-resource route queues. There is no second process or payload journal.
// Mirrors MaxLogicalChannels in internal/runtime/api_relay.go.
export const MAX_LOGICAL_CHANNELS = 10;
export function createMultiplexer({
  createClient,
  dispatch,
  detach,
  maxBytes,
  maxItems,
  maxChannels = 9,
  // Called with the request and the error of a failed logical operation.
  onError = () => {},
}) {
  const parents = new Map();
  const validID = (id) =>
    typeof id === "string" && /^[A-Za-z0-9_.:-]{1,128}$/.test(id);
  const state = (parent) => {
    if (!parents.has(parent))
      parents.set(parent, { channels: new Map(), bytes: 0, items: 0 });
    return parents.get(parent);
  };
  const close = (parent, id) => {
    const owner = parents.get(parent),
      child = owner?.channels.get(id);
    if (child) {
      child.closed = true;
      owner.channels.delete(id);
      detach(child.client);
    }
    if (!parent.writer.closed)
      parent.writer.send({ type: "channel.closed", channel_id: id });
  };
  const child = (parent, id, owner) => {
    let entry = owner.channels.get(id);
    if (entry) return entry;
    if (owner.channels.size >= maxChannels)
      throw Object.assign(new Error("Logical channel capacity exceeded"), {
        code: "channel_capacity",
        retryable: true,
      });
    entry = { closed: false, tail: Promise.resolve(), bytes: 0, items: 0 };
    const writer = {
      get closed() {
        return entry.closed || parent.writer.closed;
      },
      get limitBytes() {
        return Math.max(0, parent.writer.limitBytes - 512);
      },
      get pendingBytes() {
        return parent.writer.pendingBytes;
      },
      // The physical frame of payload: its channel wrapping and length prefix.
      frameBytes(payload) {
        return frameByteLength({ type: "channel.message", channel_id: id, payload });
      },
      send(payload) {
        return (
          !this.closed &&
          parent.writer.send({
            type: "channel.message",
            channel_id: id,
            payload,
          })
        );
      },
      async sendAndWait(payload) {
        if (!this.send(payload)) throw new Error("Logical writer closed");
        await parent.writer.onIdle();
        if (this.closed) throw new Error("Logical writer closed");
      },
      close() {
        close(parent, id);
      },
      onIdle() {
        return entry.tail;
      },
    };
    entry.client = createClient(writer);
    entry.client.authenticated = true;
    entry.client.logical = true;
    entry.client.queue = {
      onIdle: () => entry.tail,
      get pendingBytes() {
        return entry.bytes;
      },
      get pendingItems() {
        return entry.items;
      },
    };
    owner.channels.set(id, entry);
    return entry;
  };
  const handle = (parent, message) => {
    const id = message.channel_id;
    if (!validID(id))
      throw Object.assign(new Error("Invalid channel identity"), {
        code: "invalid_channel",
      });
    if (message.type === "channel.close") {
      close(parent, id);
      return;
    }
    const payload = message.payload;
    if (
      !payload ||
      typeof payload !== "object" ||
      typeof payload.type !== "string" ||
      payload.type.startsWith("channel.")
    )
      throw Object.assign(new Error("Invalid channel payload"), {
        code: "invalid_channel",
      });
    const owner = state(parent);
    let entry;
    try {
      entry = child(parent, id, owner);
    } catch (error) {
      parent.writer.send({
        type: "channel.message",
        channel_id: id,
        payload: {
          type: "error",
          request_id: payload.request_id,
          code: error.code,
          retryable: true,
          acceptance: "rejected_before_acceptance",
        },
      });
      return;
    }
    const bytes = Buffer.byteLength(JSON.stringify(payload));
    if (owner.bytes + bytes > maxBytes || owner.items >= maxItems) {
      entry.client.writer.send({
        type: "error",
        request_id: payload.request_id,
        code: "runtime_capacity",
        retryable: true,
        acceptance: "rejected_before_acceptance",
      });
      close(parent, id);
      return;
    }
    owner.bytes += bytes;
    owner.items++;
    entry.bytes += bytes;
    entry.items++;
    // Authority is stamped by the physical writer at its wire boundary.
    const request = {
      ...payload,
      manager_generation: message.manager_generation,
      manager_revision: message.manager_revision,
      manager_not_after_unix_ms: message.manager_not_after_unix_ms,
    };
    entry.tail = entry.tail
      .then(async () => {
        if (entry.closed) return;
        try {
          await dispatch(entry.client, request);
        } catch (error) {
          // Reporting must never take the place of the reply.
          try { onError(request, error); } catch {}
          entry.client.writer.send({
            type: "error",
            request_id: request.request_id,
            code: error.code ?? "runtime_error",
            message: error.safeMessage ?? "Runtime operation failed.",
            ...(error.retryable ? { retryable: true } : {}),
            ...(error.acceptance ? { acceptance: error.acceptance } : {}),
          });
        }
      })
      .finally(() => {
        owner.bytes -= bytes;
        owner.items--;
        entry.bytes -= bytes;
        entry.items--;
      });
  };
  const closeParent = (parent) => {
    const owner = parents.get(parent);
    if (!owner) return;
    for (const id of [...owner.channels.keys()]) close(parent, id);
    parents.delete(parent);
  };
  return { handle, closeParent };
}
