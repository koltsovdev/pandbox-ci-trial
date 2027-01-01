// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { harness } from "../voice/voice.test.fixtures";
import { ConversationComposer } from "./ConversationComposer";
import { ConversationOutbox } from "./outbox";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("counts down once, adds a full recording without sending and appends the next one", async () => {
  vi.useFakeTimers();
  vi.stubGlobal("isSecureContext", true);
  vi.stubGlobal("MediaRecorder", { isTypeSupported: () => true });
  vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
  Object.defineProperty(navigator, "mediaDevices", { configurable: true, value: { getUserMedia: vi.fn() } });
  const outbox = new ConversationOutbox("conversation", "sandbox");
  const send = vi.spyOn(outbox, "send");
  const h = harness({ maxSeconds: () => 900 });
  render(<MantineProvider env="test"><ConversationComposer id="conversation" ready outbox={outbox}
    voice={{ controller: h.controller, openai: true }} /></MantineProvider>);
  const start = async () => {
    fireEvent.click(screen.getByRole("button", { name: "Click to record" }));
    h.grant();
    await h.flush();
  };
  const advance = (ms: number) => act(() => { vi.advanceTimersByTime(ms); });
  await start();
  advance(84_000);
  expect(screen.getByRole("timer")).toHaveTextContent("1:24 / 15:00");
  const status = screen.getByRole("status");
  advance(785_000);
  expect(status).toHaveTextContent("Recording");
  advance(1000);
  expect(status).toHaveTextContent("30 seconds left.");
  advance(6000);
  expect(status).toHaveTextContent("30 seconds left.");
  expect(screen.getByRole("timer")).toHaveTextContent("0:24 left");
  advance(24_000);
  expect(status).toHaveTextContent("Recording limit reached. Transcribing…");
  await h.flush();
  expect(screen.getByText("Recording limit reached. Text added. Record again to continue.")).toBeVisible();
  expect(screen.getByLabelText("Message")).toHaveValue("hello\nworld");
  await start();
  expect(screen.queryByText(/Record again to continue/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Transcribe" }));
  await h.flush();
  expect(screen.getByLabelText("Message")).toHaveValue("hello\nworld\nhello\nworld");
  expect(send).not.toHaveBeenCalled();
});
