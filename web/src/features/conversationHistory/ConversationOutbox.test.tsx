// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, configure, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, expect, it, vi } from "vitest";
import { api, type Session } from "../../api";
import { APIError } from "../../httpError";
import { HeadlessSandboxView } from "../../HeadlessSandboxView";
import type { HistoryEvent } from "./types";

const sandbox: Session = { id: "api", display_title: "Codex @ task-tracker", status: "ready", launch_mode: "headless", ready_for_work: true, runtime_reachable: true, active_executions: 1,
  capabilities: [], created_at: "2026-10-08", repository_path: "group/task-tracker", agent_selection: { kind: "codex", model: "gpt-6-sol", effort: "high" },
  display_identity: { name: "Titan", background: "#ca0", foreground: "#111", color_key: "amber", palette_version: 1 } };
const conversation = { id: "c1", status: "active", created_at: "2026-10-08" };

// These tests render the whole sandbox view; a loaded CI machine can take
// seconds per step, which is slowness, not a failure.
vi.setConfig({ testTimeout: 30_000 });
configure({ asyncUtilTimeout: 5000 });

// The feed is a lazy chunk: load it once up front, so a busy worker does not
// spend the first test's wait on compiling it.
beforeAll(async () => { await import("./ConversationFeed"); }, 30_000);

let stored: HistoryEvent[] = [];
let streams: EventTarget[] = [];

// jsdom has no layout: give the feed's viewport a size so its virtual list
// renders rows.
beforeEach(() => {
  vi.spyOn(Element.prototype, "clientHeight", "get").mockReturnValue(600);
  vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(800);
});

beforeEach(() => {
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  stored = [];
  streams = [];
  vi.spyOn(api, "agents").mockReturnValue(new Promise(() => {}));
  vi.spyOn(api, "sessionConversations").mockResolvedValue({ current: conversation, conversations: [conversation] });
  vi.spyOn(api, "conversationSnapshot").mockResolvedValue({ conversation: {
    id: conversation.id, session_id: sandbox.id, status: "active", state_seq: 0,
    participants: [{ role: "primary", generation: 1, agent: { kind: "codex" } }],
  } });
  vi.spyOn(api, "conversationEventsPage").mockImplementation(async (_id, cursor) => {
    const after = cursor && "after" in cursor && cursor.after !== undefined ? cursor.after : 0;
    const events = stored.filter(event => event.seq > after);
    const last = stored.at(-1)?.seq ?? 0;
    return { events, floor: 0, published_through: last, next_before: 0, next_after: last, has_more: false };
  });
  vi.stubGlobal("EventSource", vi.fn(function () {
    const stream = Object.assign(new EventTarget(), { close: () => {}, readyState: 1 });
    streams.push(stream);
    return stream;
  }));
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

// publish stores events and rings the stream, as V1 does.
async function publish(...events: Omit<HistoryEvent, "conversation_id" | "seq" | "at">[]) {
  for (const event of events) {
    stored.push({ conversation_id: conversation.id, seq: stored.length + 1, at: "2026-10-08T12:00:00Z", ...event });
  }
  await act(async () => { streams.at(-1)?.dispatchEvent(new Event("conversation")); });
}

function input(messageID: string, text: string, ref?: string) {
  return { type: "user.input", role: "primary" as const, data: { message_id: messageID, to: "primary", text, delivery: "steer", ...(ref ? { client_ref: ref } : {}) } };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
}

function view(version = 1, outboxes = new Map()) {
  return <MantineProvider><HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} conversationListVersion={version} outboxes={outboxes} /></MantineProvider>;
}

function rows() {
  return screen.queryAllByRole("article").filter(row => row.getAttribute("aria-label") === "User event");
}

async function open() {
  render(view());
  await screen.findByRole("region", { name: "Conversation events" });
  return await screen.findByRole("textbox", { name: "Message" });
}

it("shows the message at once, clears the field, and moves from no tick to one to two", async () => {
  const answer = deferred<{ message: { id: string; state: string } }>();
  const send = vi.spyOn(api, "sendConversationMessage").mockReturnValue(answer.promise);
  const field = await open();
  fireEvent.change(field, { target: { value: "hello there" } });
  fireEvent.keyDown(field, { key: "Enter" });

  expect(field).toHaveValue("");
  expect(field).not.toHaveAttribute("readonly");
  expect(rows()).toHaveLength(1);
  expect(within(rows()[0]).getByText("hello there")).toBeVisible();
  expect(within(rows()[0]).getByRole("button", { name: "Sending" })).toHaveAttribute("data-ticks", "0");
  const [, text, key, ref] = send.mock.calls[0];
  expect(text).toBe("hello there");
  expect(ref).not.toBe(key);

  await act(async () => answer.resolve({ message: { id: "m1", state: "accepted" } }));
  expect(within(rows()[0]).getByRole("button", { name: "Sent and accepted" })).toHaveAttribute("data-ticks", "1");

  await publish(input("m1", "hello there", ref));
  await waitFor(() => expect(within(rows()[0]).queryByRole("button", { name: "Sending" })).toBeNull());
  expect(rows()).toHaveLength(1);
  expect(within(rows()[0]).getByRole("button", { name: "Sent and accepted" })).toHaveAttribute("data-ticks", "1");

  await publish({ type: "message.delivered", role: "primary", data: { message_id: "m1", to: "primary" } });
  await waitFor(() => expect(within(rows()[0]).getByRole("button", { name: "Delivered" })).toHaveAttribute("data-ticks", "2"));
  expect(rows()).toHaveLength(1);
});

it("takes over the row when the event comes before the answer, without a duplicate", async () => {
  const answer = deferred<{ message: { id: string; state: string } }>();
  const send = vi.spyOn(api, "sendConversationMessage").mockReturnValue(answer.promise);
  const field = await open();
  fireEvent.change(field, { target: { value: "early" } });
  fireEvent.click(screen.getByRole("button", { name: "Send" }));
  const ref = send.mock.calls[0][3];

  const local = rows()[0].closest("li");
  await publish(input("m1", "early", ref));
  await waitFor(() => expect(within(rows()[0]).getByRole("button", { name: "Sent and accepted" })).toBeVisible());
  expect(rows()).toHaveLength(1);
  // The stored row took the local row's place: the same list item, not a new one.
  expect(rows()[0].closest("li")).toBe(local);
  await act(async () => answer.resolve({ message: { id: "m1", state: "accepted" } }));
  expect(rows()).toHaveLength(1);
});

it("keeps a send whose answer was lost, holds the later ones, and retries with the same key", async () => {
  const send = vi.spyOn(api, "sendConversationMessage")
    .mockRejectedValueOnce(new TypeError("network lost"))
    .mockResolvedValueOnce({ message: { id: "m1", state: "accepted" } })
    .mockResolvedValueOnce({ message: { id: "m2", state: "accepted" } });
  const field = await open();
  fireEvent.change(field, { target: { value: "first" } });
  fireEvent.keyDown(field, { key: "Enter" });
  expect(await screen.findByRole("alert")).toHaveTextContent("Not confirmed");
  fireEvent.change(field, { target: { value: "second" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await act(async () => {});
  expect(send).toHaveBeenCalledTimes(1);
  expect(rows().map(row => within(row).getByRole("button", { name: /Waiting to send|Sending|Not confirmed/ }).getAttribute("aria-label")))
    .toEqual(["Not confirmed", "Waiting to send"]);

  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(send).toHaveBeenCalledTimes(3));
  expect(send.mock.calls[1].slice(1)).toEqual(send.mock.calls[0].slice(1, 4).concat([expect.any(AbortSignal)]));
  expect(send.mock.calls[2][1]).toBe("second");
  await publish(input("m1", "first", send.mock.calls[0][3]), input("m2", "second", send.mock.calls[2][3]));
  await waitFor(() => expect(rows()).toHaveLength(2));
  expect(screen.queryByRole("alert")).toBeNull();
});

it("shows two rows for the same words sent twice", async () => {
  const send = vi.spyOn(api, "sendConversationMessage")
    .mockResolvedValueOnce({ message: { id: "m1", state: "accepted" } })
    .mockResolvedValueOnce({ message: { id: "m2", state: "accepted" } });
  const field = await open();
  for (let i = 0; i < 2; i++) {
    fireEvent.change(field, { target: { value: "again" } });
    fireEvent.keyDown(field, { key: "Enter" });
  }
  await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
  await publish(input("m1", "again", send.mock.calls[0][3]));
  await waitFor(() => expect(rows()).toHaveLength(2));
  await publish(input("m2", "again", send.mock.calls[1][3]));
  await waitFor(() => expect(rows()).toHaveLength(2));
});

it("marks a refused send, retries it with the same request, and gives its text back for editing", async () => {
  const send = vi.spyOn(api, "sendConversationMessage")
    .mockRejectedValue(new APIError({ status: 413, code: "message_too_large", body: {}, message: "Message is too large" }));
  const field = await open();
  fireEvent.change(field, { target: { value: "long draft" } });
  fireEvent.keyDown(field, { key: "Enter" });
  expect(await screen.findByRole("alert")).toHaveTextContent("Message is too large");
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
  expect(send.mock.calls[1].slice(0, 4)).toEqual(send.mock.calls[0].slice(0, 4));
  expect(await screen.findByRole("alert")).toHaveTextContent("Message is too large");
  fireEvent.change(field, { target: { value: "note" } });
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  expect(field).toHaveValue("note\nlong draft");
  expect(rows()).toHaveLength(0);
});

it("does not send with Shift+Enter or while composing, and never autocorrects", async () => {
  const send = vi.spyOn(api, "sendConversationMessage");
  const field = await open();
  expect(field).toHaveAttribute("autocorrect", "off");
  expect(field).toHaveAttribute("autocapitalize", "off");
  expect(field).toHaveAttribute("autocomplete", "off");
  expect(field).toHaveAttribute("spellcheck", "false");
  fireEvent.change(field, { target: { value: "draft" } });
  fireEvent.keyDown(field, { key: "Enter", shiftKey: true });
  fireEvent.keyDown(field, { key: "Enter", isComposing: true });
  fireEvent.keyDown(field, { key: "Enter", keyCode: 229 });
  expect(send).not.toHaveBeenCalled();
  expect(field).toHaveValue("draft");
});

it("keeps an unconfirmed send with its own conversation and retries the exact request there", async () => {
  const send = vi.spyOn(api, "sendConversationMessage").mockRejectedValueOnce(new TypeError("lost"))
    .mockResolvedValue({ message: { id: "m1", state: "accepted" } });
  const outboxes = new Map();
  const { rerender } = render(view(1, outboxes));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "first\nsecond" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await screen.findByRole("button", { name: "Retry" });
  const [id, text, key, ref] = send.mock.calls[0];
  expect([id, text]).toEqual([conversation.id, "first\nsecond"]);

  const other = { ...conversation, id: "c2" };
  vi.mocked(api.sessionConversations).mockResolvedValue({ current: other, conversations: [other] });
  vi.mocked(api.conversationSnapshot).mockResolvedValue({ conversation: {
    id: other.id, session_id: sandbox.id, status: "active", state_seq: 0, participants: [{ role: "primary", generation: 1, agent: { kind: "codex" } }] } });
  rerender(view(2, outboxes));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Retry" })).not.toBeInTheDocument());
  expect(rows()).toHaveLength(0);
  // The other conversation's composer appears once its snapshot is read;
  // its field starts empty, so Send is off.
  expect(await screen.findByRole("button", { name: "Send" })).toBeDisabled();

  vi.mocked(api.sessionConversations).mockResolvedValue({ current: conversation, conversations: [conversation] });
  vi.mocked(api.conversationSnapshot).mockResolvedValue({ conversation: {
    id: conversation.id, session_id: sandbox.id, status: "active", state_seq: 0, participants: [{ role: "primary", generation: 1, agent: { kind: "codex" } }] } });
  rerender(view(3, outboxes));
  fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
  await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
  expect(send.mock.calls.map(call => call.slice(0, 4))).toEqual([[conversation.id, text, key, ref], [conversation.id, text, key, ref]]);
});

it("never offers Edit once an attempt's outcome was unknown, so the text cannot go twice", async () => {
  vi.spyOn(api, "sendConversationMessage")
    .mockRejectedValueOnce(new TypeError("network lost"))
    .mockRejectedValueOnce(new APIError({ status: 401, code: "unauthorized", body: {}, message: "Sign in again" }))
    .mockRejectedValueOnce(new APIError({ status: 429, code: "inbox_full", body: {}, message: "Too many messages wait" }));
  const field = await open();
  fireEvent.change(field, { target: { value: "maybe sent" } });
  fireEvent.keyDown(field, { key: "Enter" });
  fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Not confirmed");
  fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
  expect(await screen.findByText("Too many messages wait")).toBeVisible();
  expect(screen.getByRole("button", { name: "Retry" })).toBeVisible();
  expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();
});

const preparing: Session = {
  ...sandbox, status: "provisioning", ready_for_work: false,
  provisioning: {
    operation_id: "create", revision: 1, request_accepted: true, stage: "cloning_repository", state: "running",
    tools_ready: true, workspace_started: true, workspace_prepared: false, initial_terminal_ready: false,
  },
};

function chat(session: Session) {
  return <MantineProvider><HeadlessSandboxView sandbox={session} onDelete={vi.fn()} /></MantineProvider>;
}

it("keeps files in the draft until uploads are available and checks again on Retry", async () => {
  const upload = vi.spyOn(api, "uploadFile").mockRejectedValue(new Error("offline"));
  const { rerender, container } = render(chat(preparing));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "Please check" } });
  const send = screen.getByRole("button", { name: "Send" });
  expect(send).toBeEnabled();
  fireEvent.change(container.querySelector('input[type="file"]')!, {
    target: { files: [new File(["test"], "sample.txt")] },
  });
  expect(screen.getByText("You can send files once the sandbox is ready.")).toHaveAttribute("role", "status");
  expect(send).toBeDisabled();
  fireEvent.keyDown(field, { key: "Enter" });
  expect(field).toHaveValue("Please check");
  expect(upload).not.toHaveBeenCalled();
  rerender(chat(sandbox));
  fireEvent.keyDown(field, { key: "Enter" });
  const retry = await screen.findByRole("button", { name: "Retry" });
  expect(upload).toHaveBeenCalledTimes(1);
  rerender(chat(preparing));
  expect(retry).toBeDisabled();
  fireEvent.click(retry);
  expect(upload).toHaveBeenCalledTimes(1);
  rerender(chat(sandbox));
  expect(retry).toBeEnabled();
});

it.each(["ready", "failed"])("keeps the draft and blocks Send and Retry when setup fails with sandbox status %s", async status => {
  const send = vi.spyOn(api, "sendConversationMessage").mockRejectedValue(new Error("offline"));
  const { rerender } = render(chat(preparing));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "first" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await screen.findByRole("button", { name: "Retry" });
  fireEvent.change(field, { target: { value: "still editing" } });
  rerender(chat({ ...preparing, status, provisioning: { ...preparing.provisioning!, state: "failed", reason_code: "npm_lock_inconsistent" } }));
  expect(screen.getByText("Failed")).toBeVisible();
  const reason = screen.getByText("Could not install project dependencies: update the npm lockfile.");
  expect(reason).toHaveClass("error");
  expect(reason.compareDocumentPosition(field) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(screen.getByRole("button", { name: "Retry" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
  expect(screen.getByText("first")).toBeVisible();
  fireEvent.keyDown(field, { key: "Enter" });
  expect(send).toHaveBeenCalledTimes(1);
  expect(field).toBeVisible();
  expect(field).toHaveValue("still editing");
});

it("only opens the field after a failed start when Edit restores a draft", async () => {
  vi.spyOn(api, "sendConversationMessage").mockRejectedValue(
    new APIError({ status: 413, code: "message_too_large", body: {}, message: "Message is too large" }));
  const { rerender } = render(chat(preparing));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "restore me" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await screen.findByRole("button", { name: "Edit" });
  rerender(chat({ ...preparing, status: "failed" }));
  expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();
  expect(screen.getByText("Sandbox creation failed.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  expect(screen.getByRole("textbox", { name: "Message" })).toHaveValue("restore me");
  expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
});

const installationFailed: Session = {
  ...preparing, status: "ready",
  provisioning: { ...preparing.provisioning!, state: "failed", reason_code: "npm_lock_inconsistent" },
};

it.each([1, 2])("stops before the next upload or POST if setup fails during the first of %i uploads", async count => {
  const first = deferred<{ path: string }>();
  const upload = vi.spyOn(api, "uploadFile").mockReturnValue(first.promise);
  const post = vi.spyOn(api, "sendConversationMessage");
  const { rerender, container } = render(chat(sandbox));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "read these" } });
  fireEvent.change(container.querySelector('input[type="file"]')!, {
    target: { files: Array.from({ length: count }, (_, i) => new File(["test"], "sample" + i + ".txt")) },
  });
  fireEvent.keyDown(field, { key: "Enter" });
  expect(upload).toHaveBeenCalledTimes(1);
  rerender(chat(installationFailed));
  await act(async () => first.resolve({ path: "/workspace/attachments/" + upload.mock.calls[0][1] }));
  expect(upload).toHaveBeenCalledTimes(1);
  expect(post).not.toHaveBeenCalled();
  expect(screen.getByText("Sandbox creation failed.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  expect(screen.getByRole("textbox", { name: "Message" })).toHaveValue("read these");
  expect(screen.getByText("sample0.txt")).toBeVisible();
});

it("does not start a queued send after the first is confirmed following a setup failure", async () => {
  const post = vi.spyOn(api, "sendConversationMessage").mockRejectedValueOnce(new TypeError("offline"));
  const { rerender } = render(chat(preparing));
  await screen.findByRole("region", { name: "Conversation events" });
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "first" } });
  fireEvent.keyDown(field, { key: "Enter" });
  await screen.findByRole("button", { name: "Retry" });
  fireEvent.change(field, { target: { value: "second" } });
  fireEvent.keyDown(field, { key: "Enter" });
  rerender(chat(installationFailed));
  await publish(input("m1", "first", post.mock.calls[0][3]));
  fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  expect(post).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("textbox", { name: "Message" })).toHaveValue("second");
});

it("keeps the failure and draft during automatic cleanup after cloning fails", async () => {
  const { rerender } = render(chat(preparing));
  const field = await screen.findByRole("textbox", { name: "Message" });
  fireEvent.change(field, { target: { value: "work in progress" } });
  const cleanup: Session = {
    ...preparing, status: "failed", failure: "Could not clone the repository.", deletion_phase: "delete_resources",
    provisioning: { ...preparing.provisioning!, stage: "canceling", state: "running" },
  };
  rerender(chat(cleanup));
  expect(screen.getByText(cleanup.failure!)).toBeVisible();
  expect(screen.queryByText("Deleting sandbox")).toBeNull();
  expect(field).toHaveValue("work in progress");
  expect(field).toBeVisible();
  rerender(chat({ ...cleanup, deletion_requested_at: "2026-10-08T12:00:00Z" }));
  expect(screen.getByText("Deleting sandbox")).toBeVisible();
  expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull();
});
