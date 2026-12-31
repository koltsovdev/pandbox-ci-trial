// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type TerminalResource } from "./api";
import { useCloseQuestion, useTabClose } from "./useTabClose";

const terminal = { id: "tab", session_id: "sandbox", state: "stopping" } as TerminalResource;
const closing = { terminal, close: { operation_id: "operation", session_id: "sandbox", state: "closing" as const, inspection_unavailable: false } };
afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers(); });

it("bounds stuck close polling and keeps the same operation key", async () => {
  vi.useFakeTimers();
  const request = vi.spyOn(api, "closeTerminal").mockResolvedValue(closing);
  const pending = vi.fn();
  const { result } = renderHook(() => useTabClose(vi.fn(), vi.fn(), pending));
  const work = result.current(terminal, "same-key", true);
  await act(() => vi.advanceTimersByTimeAsync(60_000));
  await work;
  expect(request).toHaveBeenCalledTimes(6);
  expect(request.mock.calls.every(([id, key, force]) => id === "tab" && key === "same-key" && force)).toBe(true);
  expect(pending).toHaveBeenCalledTimes(1);
});

it("cancels polling when the workspace unmounts", async () => {
  vi.useFakeTimers();
  const request = vi.spyOn(api, "closeTerminal").mockResolvedValue(closing);
  const pending = vi.fn();
  const { result, unmount } = renderHook(() => useTabClose(vi.fn(), vi.fn(), pending));
  const work = result.current(terminal, "key", false);
  await act(() => vi.advanceTimersByTimeAsync(0));
  unmount();
  await act(() => vi.advanceTimersByTimeAsync(60_000));
  await work;
  expect(request).toHaveBeenCalledTimes(1);
  expect(request.mock.calls[0][3]?.aborted).toBe(true);
  expect(pending).not.toHaveBeenCalled();
});

it.each(["deleting", "deleted", "closed", "kept"] as const)("reports the deletion of the sandbox with its last tab: %s", async state => {
  const close = { ...closing.close, state };
  vi.spyOn(api, "closeTerminal").mockResolvedValue({ terminal, close });
  vi.spyOn(api, "answerTabClose").mockResolvedValue({ close });
  const deletion = vi.fn();
  const tab = renderHook(() => useTabClose(vi.fn(), vi.fn(), vi.fn(), deletion));
  await act(() => tab.result.current(terminal, "key", false));
  const question = renderHook(() => useCloseQuestion(vi.fn(), vi.fn(), deletion));
  act(() => question.result.current.showQuestion({ ...close, state: "question" }));
  await act(() => question.result.current.answer("delete"));
  expect(deletion.mock.calls).toEqual(state.startsWith("delet") ? [["sandbox"], ["sandbox"]] : []);
});

it("bounds an unresponsive DELETE request", async () => {
  vi.useFakeTimers();
  vi.spyOn(api, "closeTerminal").mockImplementation((_id, _key, _force, signal) => new Promise((_resolve, reject) => {
    signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")), { once: true });
  }));
  const pending = vi.fn();
  const { result } = renderHook(() => useTabClose(vi.fn(), vi.fn(), pending));
  const work = result.current(terminal, "key", false);
  await act(() => vi.advanceTimersByTimeAsync(30_000));
  await work;
  expect(pending).toHaveBeenCalledTimes(1);
});
