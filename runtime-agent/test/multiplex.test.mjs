import test from "node:test";
import assert from "node:assert/strict";
import { createMultiplexer } from "../src/multiplex.mjs";

function fixture(overrides = {}) {
  const frames = [],
    detached = [],
    clients = [];
  const parent = {
    writer: {
      closed: false,
      limitBytes: 1 << 20,
      pendingBytes: 0,
      send(frame) {
        frames.push(frame);
        return true;
      },
      async onIdle() {},
    },
  };
  const mux = createMultiplexer({
    maxBytes: 4096,
    maxItems: 8,
    createClient(writer) {
      const c = { writer };
      clients.push(c);
      return c;
    },
    async dispatch(client, message) {
      client.writer.send({
        type: message.type + ".result",
        request_id: message.request_id,
        authority: message.manager_revision,
      });
    },
    detach(client) {
      detached.push(client);
    },
    ...overrides,
  });
  const send = (id, payload) =>
    mux.handle(parent, {
      type: "channel.message",
      channel_id: id,
      manager_generation: 7,
      manager_revision: 9,
      manager_not_after_unix_ms: 12345,
      payload,
    });
  const idle = () => Promise.all(clients.map((c) => c.queue.onIdle()));
  return { mux, parent, frames, detached, clients, send, idle };
}
test("routes replies by channel and inherits authority at physical wire boundary", async () => {
  const f = fixture();
  f.send("one", {
    type: "runtime.inspect",
    request_id: "a",
    manager_revision: 1,
  });
  f.send("two", { type: "runtime.inspect", request_id: "b" });
  await f.idle();
  assert.deepEqual(
    f.frames.map((x) => [
      x.channel_id,
      x.payload.request_id,
      x.payload.authority,
    ]),
    [
      ["one", "a", 9],
      ["two", "b", 9],
    ],
  );
  f.mux.handle(f.parent, { type: "channel.close", channel_id: "one" });
  assert.equal(f.detached.length, 1);
  assert.equal(f.parent.writer.closed, false);
  f.send("two", { type: "runtime.inspect", request_id: "c" });
  await f.idle();
  assert.equal(f.frames.at(-1).payload.request_id, "c");
  f.mux.closeParent(f.parent);
  assert.equal(f.detached.length, 2);
});
test("a failed logical request is reported to onError and answered with its code", async () => {
  const reported = [];
  const f = fixture({
    async dispatch(client, message) {
      if (message.request_id === "coded")
        throw Object.assign(new Error("runtime frame exceeds limit"), { code: "frame_too_large" });
      throw new TypeError("no code");
    },
    onError(request, error) {
      reported.push([request.type, request.request_id, error.message]);
      throw new Error("logger failed");
    },
  });
  f.send("one", { type: "runtime.diagnostics", request_id: "coded", after_sequence: 0 });
  f.send("two", { type: "runtime.diagnostics", request_id: "plain", after_sequence: 0 });
  await f.idle();
  assert.deepEqual(reported, [
    ["runtime.diagnostics", "coded", "runtime frame exceeds limit"],
    ["runtime.diagnostics", "plain", "no code"],
  ]);
  assert.deepEqual(
    f.frames.map((x) => [x.channel_id, x.payload.type, x.payload.code, "acceptance" in x.payload]),
    [
      ["one", "error", "frame_too_large", false],
      ["two", "error", "runtime_error", false],
    ],
  );
  f.mux.closeParent(f.parent);
});
test("blocked logical request does not stall another channel", async () => {
  let release;
  const blocked = new Promise((r) => (release = r));
  const observed = [];
  const f = fixture({
    async dispatch(client, message) {
      if (message.request_id === "blocked") await blocked;
      observed.push(message.request_id);
    },
  });
  f.send("slow", { type: "execution.read", request_id: "blocked" });
  f.send("fast", { type: "runtime.inspect", request_id: "fast" });
  await f.clients[1].queue.onIdle();
  assert.deepEqual(observed, ["fast"]);
  release();
  await f.idle();
  assert.deepEqual(observed, ["fast", "blocked"]);
  f.mux.closeParent(f.parent);
});
test("bounds pending work and channel count independently of producer", async () => {
  let release;
  const blocked = new Promise((r) => (release = r));
  const f = fixture({
    maxItems: 1,
    maxChannels: 2,
    async dispatch() {
      await blocked;
    },
  });
  f.send("one", { type: "execution.read", request_id: "pending" });
  await Promise.resolve();
  f.send("two", { type: "execution.read", request_id: "overflow" });
  assert.equal(f.detached.length, 1);
  assert.equal(
    f.frames.find((x) => x.payload?.request_id === "overflow").payload
      .acceptance,
    "rejected_before_acceptance",
  );
  release();
  await f.idle();
  f.send("three", { type: "runtime.inspect", request_id: "third" });
  f.send("four", { type: "runtime.inspect", request_id: "fourth" });
  await f.idle();
  assert.ok(f.frames.some((x) => x.payload?.code === "channel_capacity"));
  f.mux.closeParent(f.parent);
});
test("rejects recursive channel payloads before dispatch", () => {
  const f = fixture();
  assert.throws(() => f.send("one", { type: "channel.message" }));
  assert.equal(f.clients.length, 0);
});

test('production transport diagnostics count one physical writer and separate logical work',async()=>{
 const {transportMetrics}=await import('../src/transport-metrics.mjs');
 let release;const blocked=new Promise(r=>{release=r});const f=fixture({async dispatch(){await blocked}});
 f.parent.authenticated=true;f.parent.writer.pendingBytes=100;
 f.send('one',{type:'runtime.inspect',request_id:'one'});f.send('two',{type:'runtime.inspect',request_id:'two'});
 const metrics=transportMetrics([f.parent,...f.clients]);
 assert.equal(metrics.bridge_connections,1);assert.equal(metrics.physical_writer_queue_bytes,100);assert.equal(metrics.logical_channels,2);
 assert.equal(metrics.logical_queue_items,2);assert.ok(metrics.logical_queue_bytes>0);
 release();await f.idle();const drained=transportMetrics([f.parent,...f.clients]);assert.equal(drained.logical_queue_items,0);assert.equal(drained.logical_queue_bytes,0);
});
