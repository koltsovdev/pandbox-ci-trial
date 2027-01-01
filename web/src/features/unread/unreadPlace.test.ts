import { expect, it } from "vitest";
import { projectFeed } from "../conversationHistory/projectFeed";
import type { HistoryEvent } from "../conversationHistory/types";
import { countsAsUnread, messageFrom, messagesIn, stepTo, unreadBelow } from "./unreadPlace";

const event = (seq: number, type: string, data: HistoryEvent["data"] = {}, values: Partial<HistoryEvent> = {}): HistoryEvent =>
  ({ conversation_id: "chat", seq, type, role: "primary", at: "2026-10-08T12:00:00Z", data, ...values });
const text = (seq: number, values: Partial<HistoryEvent> = {}) => event(seq, "agent.text", { text: `Answer ${seq}` }, values);
const row = (value: HistoryEvent) => ({ key: String(value.seq), row: projectFeed([value])[0] });
const day = { key: "day" };

it.each<[string, HistoryEvent, boolean]>([
  ["a text", text(1), true],
  ["a file", event(1, "agent.file.export", { name: "report.pdf" }), true],
  ["a text of spaces", event(1, "agent.text", { text: " \n" }), false],
  ["a text of the peer", text(1, { role: "peer" }), false],
  ["the owner's own message", event(1, "user.input", { text: "Go on" }, { role: undefined }), false],
  ["a call", event(1, "agent.tool", { phase: "started", name: "Bash" }), false],
])("counts %s as the server does", (_name, value, counted) => {
  expect(countsAsUnread(value)).toBe(counted);
});

it("finds the messages a row holds besides its calls and thoughts", () => {
  const placed = (seq: number, type: string, part: string, data: HistoryEvent["data"]) =>
    event(seq, type, data, { placement: { anchor_seq: 1, anchor_kind: "thinking", part } as HistoryEvent["placement"] });
  const [post] = projectFeed([
    placed(1, "agent.reasoning", "root", { text: "Look at the log" }),
    placed(2, "agent.tool", "tool_start", { phase: "started", name: "Bash" }),
    placed(3, "agent.text", "text", { text: "The log is empty" }),
  ]);
  expect(messagesIn(post)).toEqual([3]);
  expect(messageFrom([day, { key: "1", row: post }], 2)).toEqual({ index: 1, seq: 3 });
  expect(messageFrom([day, { key: "1", row: post }], 4)).toBeUndefined();
});

const entries = [row(text(1)), row(text(2)), row(event(3, "user.input", { text: "Go on" }, { role: undefined })), row(text(4)), row(text(5))];
const rows = entries.map((_, index) => ({ start: index * 100, end: index * 100 + 100 }));

it("leads down to the first unread message and never back", () => {
  expect(unreadBelow(entries, 1, rows, { top: 0, bottom: 150 })).toEqual({ index: 1, seq: 2 });
  // The second message is unread too, but it is above.
  expect(unreadBelow(entries, 1, rows, { top: 200, bottom: 350 })).toEqual({ index: 3, seq: 4 });
  expect(unreadBelow(entries, 4, rows, { top: 0, bottom: 150 })).toEqual({ index: 4, seq: 5 });
  expect(unreadBelow(entries, 5, rows, { top: 0, bottom: 150 })).toBeUndefined();
});

it("passes a message longer than the screen once it is at the top", () => {
  const long = [{ start: 0, end: 100 }, { start: 100, end: 2000 }, ...rows.slice(2).map(({ start, end }) => ({ start: start + 1800, end: end + 1800 }))];
  expect(unreadBelow(entries, 1, long, { top: 88, bottom: 588 })).toEqual({ index: 3, seq: 4 });
});

const step = (values: Partial<Parameters<typeof stepTo>[0]>) => stepTo({
  entries, from: 2, start: index => index * 100, height: 300, total: 500, newer: false, older: false, loading: false, ...values,
});

it("reads on until the screen below the message is full or the chat ends", () => {
  expect(step({ total: 350, newer: true }).next).toBe("newer");
  expect(step({ total: 350, newer: true, loading: true }).next).toBe("wait");
  expect(step({ total: 350 })).toEqual({ place: { index: 1, seq: 2 }, next: "done" });
  expect(step({ newer: true }).next).toBe("done");
});

it("reads one older page when nothing stands above the message", () => {
  expect(step({ from: 1, older: true }).next).toBe("older");
  expect(step({ from: 1 })).toEqual({ place: { index: 0, seq: 1 }, next: "done" });
  expect(step({ older: true }).next).toBe("done");
});

it("looks for the message in newer pages, and ends without it", () => {
  expect(step({ from: 9, newer: true })).toEqual({ place: undefined, next: "newer" });
  expect(step({ from: 9 })).toEqual({ place: undefined, next: "done" });
  expect(step({ from: undefined, newer: true })).toEqual({ place: undefined, next: "done" });
});
