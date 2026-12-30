// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { VoiceController, VoiceTarget } from "./voiceController";
import { VoiceControl } from "./VoiceControl";
import { VoiceDock } from "./VoicePanel";
import { voiceAvailability } from "./voiceSupport";
import { harness } from "./voice.test.fixtures";

afterEach(() => cleanup());

describe("Voice control", () => {
  const ready = { enabled: true as const, mimeType: "audio/mp4", reason: "" as const };
  const props = (controller: VoiceController, capture: () => VoiceTarget | null) => ({
    controller, ready: true, terminalId: "tab-codex", capture,
    insert: () => () => true, onControlPointerDown: () => {}, onControlAction: () => {},
  });

  it("without a key is inactive, explains where to connect and never asks for the microphone", () => {
    const h = harness();
    const capture = vi.fn(() => h.target);
    render(<VoiceControl {...props(h.controller, capture)} availability={voiceAvailability(false)} />);
    const button = screen.getByRole("button", { name: "Connect OpenAI in Settings to use voice input" });
    expect(button).toBeDisabled();
    fireEvent.click(button);
    expect(capture).not.toHaveBeenCalled();
    expect(h.getUserMedia).not.toHaveBeenCalled();
  });

  it("captures the terminal at Start and shows Stop with a timer", async () => {
    const h = harness();
    const capture = vi.fn(() => h.target);
    render(<VoiceControl {...props(h.controller, capture)} availability={ready} />);
    fireEvent.click(screen.getByRole("button", { name: /Dictate into this terminal/ }));
    expect(capture).toHaveBeenCalledTimes(1);
    expect(screen.getByText("Allow microphone access to dictate.")).toBeTruthy();
    h.grant();
    await h.flush();
    expect(screen.getByRole("button", { name: "Stop and transcribe" }).textContent).toMatch(/Stop \d+:\d\d/);
    expect(screen.getByText(/Press Esc to cancel/)).toHaveTextContent(/Recording \d+:\d\d \/ 5:00/);
  });

  it("offers Insert only in the original terminal; the dock offers Copy", async () => {
    const h = harness();
    h.blockPaste();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    const other = render(<VoiceControl {...props(h.controller, () => null)} terminalId="tab-other" availability={ready} />);
    expect(screen.getByRole("button", { name: "Insert" })).toBeDisabled();
    expect(screen.getByRole("textbox", { name: "Transcribed text" })).toHaveValue("hello\nworld");
    other.unmount();
    render(<VoiceDock controller={h.controller} blocked={false} />);
    expect(screen.getByRole("button", { name: "Copy" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Insert" })).toBeDisabled();
    expect(screen.queryByText("Audio is sent to OpenAI with your API key.")).not.toBeInTheDocument();
  });

  it("keeps Stop and Cancel reachable in the dock while a dialog makes the terminal inert", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    const header = render(<VoiceControl {...props(h.controller, () => h.target)} availability={ready} />);
    const dock = render(<VoiceDock controller={h.controller} blocked={false} />);
    expect(dock.container).toBeEmptyDOMElement();
    dock.rerender(<VoiceDock controller={h.controller} blocked />);
    // The dock is portaled to the document body, outside both render containers.
    const panel = document.body.querySelector<HTMLElement>(":scope > .voice-dock");
    expect(panel).not.toBeNull();
    expect(dock.container).toBeEmptyDOMElement();
    fireEvent.click(within(panel!).getByRole("button", { name: "Stop" }));
    expect(h.controller.getSnapshot().phase).toBe("transcribing");
    await h.flush();
    expect(h.pasted).toEqual(["hello world"]);
    header.unmount();
  });

  it("shows nothing in the dock while access is suspended", async () => {
    const h = harness();
    h.blockPaste();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    const dock = render(<VoiceDock controller={h.controller} blocked={false} />);
    expect(document.body.querySelector(".voice-dock")).not.toBeNull();
    dock.rerender(<VoiceDock controller={h.controller} blocked concealed />);
    expect(document.body.querySelector(".voice-dock")).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Transcribed text" })).toBeNull();
  });
});
