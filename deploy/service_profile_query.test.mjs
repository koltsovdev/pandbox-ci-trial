// The in-sandbox MongoDB query of service_profile_smoke.py must pass only on
// a complete buildInfo reply with the requested version: never on a closed
// socket or a partial frame.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { readFileSync } from "node:fs";
import net from "node:net";
import test from "node:test";

// Sent exactly as the smoke sends it: node -e <program> <version>.
const program = readFileSync(new URL("./service_profile_query.js", import.meta.url), "utf8");

const int32 = (value) => { const bytes = Buffer.alloc(4); bytes.writeInt32LE(value); return bytes; };
const cstring = (value) => Buffer.from(value + "\0");

function buildInfoReply(version) {
  const text = cstring(version);
  const ok = Buffer.alloc(8); ok.writeDoubleLE(1);
  const body = Buffer.concat([Buffer.from([0x02]), cstring("version"), int32(text.length), text,
    Buffer.from([0x01]), cstring("ok"), ok, Buffer.from([0])]);
  const document = Buffer.concat([int32(body.length + 4), body]);
  return Buffer.concat([int32(21 + document.length), int32(2), int32(1), int32(2013), int32(0), Buffer.from([0]), document]);
}

// Run the exact program against a server that answers each request
// with `respond(socket)`.
async function query(respond, version = "7.0.29") {
  const server = net.createServer((socket) => socket.once("data", () => respond(socket)));
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const url = `mongodb://127.0.0.1:${server.address().port}/pandbox`;
  try {
    return await new Promise((resolve) => {
      execFile(process.execPath, ["-e", program, version], { env: { MONGO_URL: url }, timeout: 15000 },
        (error, stdout) => resolve({ code: error ? error.code : 0, stdout }));
    });
  } finally {
    server.close();
  }
}

test("the query program exists", () => assert.ok(program.includes("buildInfo")));

test("a closed connection fails", async () => {
  const result = await query((socket) => socket.end());
  assert.notEqual(result.code, 0);
  assert.equal(result.stdout, "");
});

test("a partial frame fails", async () => {
  const result = await query((socket) => socket.end(int32(100)));
  assert.notEqual(result.code, 0);
  assert.equal(result.stdout, "");
});

test("another version fails", async () => {
  const result = await query((socket) => socket.end(buildInfoReply("8.0.29")));
  assert.equal(result.code, 1);
  assert.deepEqual(JSON.parse(result.stdout), { mongodb_version: "8.0.29" });
});

test("a complete reply with the requested version passes and prints only the version", async () => {
  const result = await query((socket) => socket.end(buildInfoReply("7.0.29")));
  assert.equal(result.code, 0);
  assert.deepEqual(JSON.parse(result.stdout), { mongodb_version: "7.0.29" });
});
