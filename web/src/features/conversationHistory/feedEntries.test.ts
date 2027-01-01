import { expect, it } from "vitest";
import { feedEntries } from "./feedEntries";
import type { FeedPost } from "./projectFeed";

function post(seq: number, type: string, data: FeedPost["event"]["data"]): FeedPost {
  return {
    key: `room:${seq}`, seq, updates: [], tools: [], thinking: [], replies: [],
    event: { conversation_id: "room", at: "2026-12-01T12:00:00Z", seq, type, data },
  };
}

const question = post(1, "user.question", { question_id: 2 });
const answer: FeedPost = {
  ...post(3, "user.input", { question_id: 2, from_web: true }),
  cell: { number: 2, update: false, original: "Yes" },
};
const live = { role: "primary", since: 0, lost: false } as const;
const day = (at: string) => at.slice(0, 10);

it("starts a new day without pairing across the divider", () => {
  const later = { ...answer, event: { ...answer.event, at: "2026-12-02T00:00:00Z" } };
  expect(feedEntries([question, later], "room", day)).toEqual([
    { key: "day:room:1", date: question.event.at },
    { key: question.key, row: question, position: 1 },
    { key: "day:room:3", date: later.event.at },
    { key: later.key, row: later, position: 2 },
  ]);
});

it("pairs across a standalone Thinking row without skipping its position", () => {
  const thinking = { ...post(2, "agent.turn", { phase: "started" }), key: "room:live:primary", hideBody: true, live };
  expect(feedEntries([question, thinking, answer], "room", day).slice(1)).toEqual([
    { key: question.key, row: question, position: 1, paired: true },
    { key: thinking.key, row: thinking, position: 2 },
    { key: answer.key, row: answer, position: 3, paired: true },
  ]);
});

const call = post(2, "agent.tool", { phase: "started", name: "Bash" });
it.each([
  { ...post(2, "agent.text", { text: "A reply" }), live },
  { ...call, tools: [call], hideBody: true, live },
])("breaks a pair at a live $event.type row", row => {
  const entries = feedEntries([question, row, answer], "room", day);
  expect(entries.filter(entry => "row" in entry && entry.paired)).toEqual([]);
});
