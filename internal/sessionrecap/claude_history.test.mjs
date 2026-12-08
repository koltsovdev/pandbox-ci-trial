import test from "node:test";
import assert from "node:assert/strict";
import {parseClaudeHistory} from "./claude_history.mjs";
const id="a1234567-1234-4234-9234-123456789012";
test("Claude history counts one completed user turn, ignores tool outputs, subagents and partial rows", () => {
  const row = (type, content, extra = {}) =>
    JSON.stringify({
      type,
      sessionId: id,
      uuid: Math.random().toString(),
      timestamp: "2026-10-26T10:00:00Z",
      message: { role: type, content, stop_reason: extra.stop_reason },
      ...extra,
    });
  const lines = [
    row("user", "Fix the UI"),
    row("assistant", [{ type: "tool_use", name: "Read", id: "tool" }]),
    row("user", [{ type: "tool_result", content: "secret tool output" }]),
    row("assistant", [{ type: "text", text: "Done" }], {stop_reason:"end_turn"}),
    row("assistant", [{ type: "text", text: "Additional note" }]),
    row("assistant", [{ type: "text", text: "child" }], { isSidechain: true }),
  ];
  const source = parseClaudeHistory(lines.join("\n") + '\n{"partial":', id);
  assert.equal(source.completed.length, 1);
  assert.equal(source.state, "idle");
  assert.equal(source.first.text, "Fix the UI");
  assert.doesNotMatch(JSON.stringify(source.recent), /secret|child/);
  const busy = parseClaudeHistory(
    lines.join("\n") + "\n" + row("user", "Next change") + "\n",
    id,
  );
  assert.equal(busy.state, "busy");
  assert.equal(busy.completed.length, 1);
});

test("split assistant content proves one completion per visible final answer", () => {
  const row = (type, uuid, message) => ({type, uuid, sessionId:id, timestamp:"2026-11-24T12:00:00Z",
    message:{role:type, ...message}});
  const rows = [
    row("user", "input-1", {content:"First task"}),
    row("assistant", "tool-thinking", {id:"tool", stop_reason:"tool_use", content:[{type:"thinking",thinking:"private"}]}),
    row("assistant", "tool-row", {id:"tool", stop_reason:"tool_use", content:[{type:"tool_use",name:"Read"}]}),
    row("user", "tool-output", {content:[{type:"tool_result",content:"private"}]}),
    row("assistant", "first-thinking", {id:"final-1", stop_reason:"end_turn", content:[{type:"thinking",thinking:"private"}]}),
    row("assistant", "first-text", {id:"final-1", stop_reason:"end_turn", content:[{type:"text",text:"First reply"}]}),
    row("assistant", "more-text", {id:"final-1", stop_reason:"end_turn", content:[{type:"text",text:"More details"}]}),
    row("user", "input-2", {content:"Next task"}),
    row("assistant", "second-thinking", {id:"final-2", stop_reason:"end_turn", content:[{type:"thinking",thinking:"private"}]}),
    row("assistant", "second-text", {id:"final-2", stop_reason:"end_turn", content:[{type:"text",text:"Second reply"}]}),
  ];
  const source = parseClaudeHistory(rows.map(JSON.stringify).join("\n")+"\n", id);
  assert.equal(source.state,"idle");
  assert.equal(source.start_seen,true);
  assert.equal(source.end_seen,true);
  assert.equal(source.completed.length,2);
  assert.deepEqual(source.recent.map(message=>message.text),["First task","First reply","More details","Next task","Second reply"]);
});
