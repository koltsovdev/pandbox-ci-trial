// External Anthropic boundary shared by installed-CLI behavioral probes.
import http from 'node:http';
import { randomUUID } from 'node:crypto';
export async function startClaudeProviderFixture(onRequest=()=>{}){
  const server = http.createServer(async (req, res) => {
    let text = "";
    for await (const c of req) {
      text += c;
      if (text.length > 4 * 1024 * 1024) {
        res.writeHead(413);
        res.end();
        return;
      }
    }
    if (!req.url.includes("/messages")) {
      res.writeHead(200, { "content-type": "application/json" });
      res.end("{}");
      return;
    }
    onRequest();
    let request;
    try {
      request = JSON.parse(text);
    } catch {
      res.writeHead(400);
      res.end();
      return;
    }
    const schema = request.tools?.find(
      (tool) => tool.name === "StructuredOutput",
    );
    const block = schema
      ? {
          type: "tool_use",
          id: "tool_fixture",
          name: "StructuredOutput",
          input: { summary: "Pandbox fixture summary" },
        }
      : { type: "text", text: "Pandbox fixture response" };
    writeClaudeFixtureMessage(res,request,block);
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const provider = {
    ANTHROPIC_BASE_URL: `http://127.0.0.1:${server.address().port}`,
    ANTHROPIC_AUTH_TOKEN: "pandbox-fixture",
  };

return {server,provider};
}

export function writeClaudeFixtureMessage(res,request,block){
    const message = {
      id: "msg_" + randomUUID(),
      type: "message",
      role: "assistant",
      model: request.model,
      content: [block],
      stop_reason: block.type === "tool_use" ? "tool_use" : "end_turn",
      usage: { input_tokens: 12, output_tokens: 5 },
    };
    if (request.stream) {
      res.writeHead(200, { "content-type": "text/event-stream" });
      const events = [
        [
          "message_start",
          {
            type: "message_start",
            message: { ...message, content: [], stop_reason: null },
          },
        ],
        [
          "content_block_start",
          {
            type: "content_block_start",
            index: 0,
            content_block: block.type === "tool_use"
              ? { ...block, input: {} }
              : { type: "text", text: "" },
          },
        ],
        [
          "content_block_delta",
          {
            type: "content_block_delta",
            index: 0,
            delta: block.type === "tool_use"
              ? {
                  type: "input_json_delta",
                  partial_json: JSON.stringify(block.input),
                }
              : { type: "text_delta", text: block.text },
          },
        ],
        ["content_block_stop", { type: "content_block_stop", index: 0 }],
        [
          "message_delta",
          {
            type: "message_delta",
            delta: { stop_reason: message.stop_reason },
            usage: message.usage,
          },
        ],
        ["message_stop", { type: "message_stop" }],
      ];
      for (const [event, data] of events)
        res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
      res.end();
    } else {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify(message));
    }
}
