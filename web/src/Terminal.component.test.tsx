// @vitest-environment jsdom
import React from "react";
import {
  act,
  cleanup,
  fireEvent,
  render,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { TerminalResource } from "./api";
import { APIError, api } from "./api";

const fixtures = vi.hoisted(() => ({
  terminals: [] as any[],
  sockets: [] as any[],
  frames: new Map<number, FrameRequestCallback>(),
  nextFrame: 0,
  resize: null as null | (() => void),
}));
vi.mock("@xterm/xterm", () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    options: any;
    resize = vi.fn((columns: number, rows: number) => {
      this.cols = columns;
      this.rows = rows;
    });
    reset = vi.fn();
    setPresentationTheme = vi.fn();
    setExplicitVTColors = vi.fn();
    write = vi.fn((_data: unknown, done?: () => void) => done?.());
    paste = vi.fn();
    constructor(options: unknown) {
      this.options = options;
      fixtures.terminals.push(this);
    }
    open() {}
    focus() {}
    loadAddon(addon: any) {
      addon.activate?.(this);
    }
    dispose() {}
    userData?: (event: { data: string; encoding: "utf8" | "binary" }) => void;
    onUserData(
      listener: (event: { data: string; encoding: "utf8" | "binary" }) => void,
    ) {
      this.userData = listener;
      return { dispose() {} };
    }
    onFocus() {
      return { dispose() {} };
    }
    onBlur() {
      return { dispose() {} };
    }
  },
}));
vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class {
    terminal: any;
    activate(terminal: any) {
      this.terminal = terminal;
    }
    fit() {
      this.terminal.resize(80, 24);
    }
  },
}));
vi.mock("@xterm/addon-search", () => ({ SearchAddon: class {} }));
vi.mock("@xterm/addon-web-links", () => ({ WebLinksAddon: class {} }));
vi.mock("@xterm/addon-webgl", () => ({
  WebglAddon: class {
    onContextLoss() {}
  },
}));

import { Terminal, terminalOptions } from "./Terminal";
import { resetAutomaticNetworkBudgetForTests } from "./workspaceStream";

const palette = Array.from(
  { length: 256 },
  (_, index) => `#${index.toString(16).padStart(2, "0")}0000`,
);
const vtState = {
  profile: "pandbox.vt.v1" as const,
  foreground: "#ffffff",
  background: "#030303",
  cursor: "#ffffff",
  ansi: palette,
  focused: true,
  send_focus_mode: false,
};
const liveResource: TerminalResource = {
  id: "terminal",
  session_id: "sandbox",
  generation: 2,
  title: "Codex",
  argv: ["codex"],
  working_dir: "/workspace/repo",
  environment: [],
  state: "running",
  controller_epoch: 7,
  display_state: "live",
  runtime_incarnation: "runtime-1",
};
function snapshot(values: Record<string, unknown> = {}) {
  return {
    type: "terminal.snapshot.begin",
    snapshot_revision: 1,
    snapshot_format: "pandbox.xterm.snapshot.v3",
    xterm_version: "6.0.0+pandbox.6",
    vt_profile: "pandbox.vt.v1",
    vt_state: vtState,
    vt_defaults: vtState,
    ...values,
  };
}
class Socket extends EventTarget {
  static OPEN = 1;
  static CONNECTING = 0;
  readyState = 1;
  send = vi.fn();
  constructor(..._args: unknown[]) {
    super();
    fixtures.sockets.push(this);
  }
  close = vi.fn(() => {
    this.readyState = 3;
  });
}

beforeEach(() => {
  resetAutomaticNetworkBudgetForTests();
  fixtures.terminals.length = 0;
  fixtures.sockets.length = 0;
  fixtures.frames.clear();
  fixtures.resize = null;
  vi.stubGlobal("WebSocket", Socket);
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(callback: () => void) {
        fixtures.resize = callback;
      }
      observe() {}
      disconnect() {}
    },
  );
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => {
    const id = ++fixtures.nextFrame;
    fixtures.frames.set(id, callback);
    return id;
  });
  vi.stubGlobal("cancelAnimationFrame", (id: number) =>
    fixtures.frames.delete(id),
  );
  vi.spyOn(api, "prepareTerminalAttachment").mockImplementation(
    (terminal) =>
      ({
        attachment: {
          id: "control-operation",
          terminal_id: terminal.id,
          generation: terminal.generation,
          runtime_incarnation: terminal.runtime_incarnation,
          client_session_id: "browser",
          desired_access: "acquire_or_resume",
          expected_controller_epoch: terminal.controller_epoch,
          expires_in: 60,
        },
      }) as any,
  );
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("restores snapshot geometry before parsing bytes", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() =>
    socket.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify(snapshot({ cols: 120, rows: 32, cursor: 10 })),
      }),
    ),
  );
  expect(terminal.resize).toHaveBeenCalledWith(120, 32);
  expect(terminal.resize.mock.invocationCallOrder[0]).toBeLessThan(
    terminal.reset.mock.invocationCallOrder[0],
  );
});

it("keeps one xterm and WebSocket when parent callbacks change at display-ready", () => {
  const firstReady = vi.fn();
  const view = render(
    <Terminal
      terminalId="terminal"
      resource={liveResource}
      onDisplayReady={firstReady}
      onResource={() => {}}
    />,
  );
  const socket = fixtures.sockets[0];
  act(() => readyController(socket));
  expect(firstReady).toHaveBeenCalledOnce();
  view.rerender(
    <Terminal
      terminalId="terminal"
      resource={liveResource}
      onDisplayReady={() => {}}
      onResource={() => {}}
    />,
  );
  expect(fixtures.sockets).toHaveLength(1);
  expect(fixtures.terminals).toHaveLength(1);
  expect(socket.close).not.toHaveBeenCalled();
});

it("follows controlling terminal resize frames", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() =>
    socket.dispatchEvent(
      new MessageEvent("message", {
        data: JSON.stringify({
          type: "terminal.resize",
          cols: 100,
          rows: 30,
          cursor: 11,
        }),
      }),
    ),
  );
  expect(terminal.resize).toHaveBeenCalledWith(100, 30);
});

it("applies the existing runtime scrollback before parsing its snapshot", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const terminal = fixtures.terminals[0];
  act(() => message(snapshot({ cols: 120, rows: 32, scrollback: 20_000 })));
  expect(terminal.options.scrollback).toBe(20_000);
  expect(terminal.reset).toHaveBeenCalledOnce();
});

it("rejects a contradictory v3 snapshot without terminating the terminal", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  act(() =>
    message({
      type: "terminal.snapshot.begin",
      snapshot_revision: 1,
      snapshot_format: "pandbox.xterm.snapshot.v3",
      xterm_version: "wrong",
      vt_profile: "pandbox.vt.v1",
      vt_state: {},
    }),
  );
  expect(socket.close).toHaveBeenCalledWith(1003, "invalid terminal VT state");
});



it("rejects a revisionless snapshot from the current producer", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const malformed = snapshot();
  delete (malformed as { snapshot_revision?: number }).snapshot_revision;
  act(() => message(malformed));
  expect(socket.close).toHaveBeenCalledWith(
    1003,
    "invalid terminal snapshot revision",
  );
});

function message(value: object, socket = fixtures.sockets[0]) {
  socket.dispatchEvent(
    new MessageEvent("message", { data: JSON.stringify(value) }),
  );
}

function renderFrames() {
  const callbacks = [...fixtures.frames.values()];
  fixtures.frames.clear();
  callbacks.forEach((callback) => callback(0));
}

it("keeps authoritative geometry after a viewer finishes attaching", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  act(() => {
    message(snapshot({ cols: 120, rows: 32 }));
    message({ type: "terminal.attach.result", control: externalControl() });
    renderFrames();
  });
  expect([fixtures.terminals[0].cols, fixtures.terminals[0].rows]).toEqual([
    120, 32,
  ]);
});

it("keeps authoritative geometry when a viewer resizes its browser", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  act(() => {
    message({ type: "terminal.state", control: externalControl() });
    message({ type: "terminal.resize", cols: 120, rows: 32 });
    fixtures.resize?.();
    renderFrames();
  });
  expect([fixtures.terminals[0].cols, fixtures.terminals[0].rows]).toEqual([
    120, 32,
  ]);
});

function ownControl() {return {state:"held",owner_relation:"self",control_revision:1,controller_epoch:3,grant:true};}

function readyController(socket = fixtures.sockets[0]) {
  message(snapshot({ cols: 80, rows: 24 }), socket);
  message({ type: "terminal.snapshot.end", snapshot_revision: 1 }, socket);
  message(
    {
      type: "terminal.snapshot.ready",
      snapshot_revision: 1,
      display_state: "live",
      control: ownControl(),
    },
    socket,
  );
  message({ type: "terminal.attach.result", control: ownControl() }, socket);
  renderFrames();
}

it("blocks input synchronously while a replacement snapshot waits to render", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() => readyController());
  socket.send.mockClear();
  let release: (() => void) | undefined;
  terminal.write.mockImplementationOnce((_data: unknown, done?: () => void) => {
    release = done;
  });
  act(() => {
    message({ type: "terminal.output", data: btoa("old queued display work") });
    message(snapshot({ cols: 80, rows: 24 }));
    terminal.userData?.({ data: "must-not-pass", encoding: "utf8" });
  });
  expect(release).toBeTypeOf("function");
  expect(socket.send).not.toHaveBeenCalledWith(expect.any(Uint8Array));
});

it("closes every browser input path when the runtime pauses display recovery", () => {
  const view = render(
    <Terminal terminalId="terminal" resource={liveResource} />,
  );
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() => readyController());
  socket.send.mockClear();
  act(() => {
    message({
      type: "terminal.state",
      terminal: {
        display_state: "paused",
        display_reason: "snapshot_capture_failed",
      },
    });
    terminal.userData?.({ data: "must-not-pass", encoding: "utf8" });
    fixtures.resize?.();
    renderFrames();
    view
      .getByLabelText("Sandbox terminal")
      .dispatchEvent(new FocusEvent("focusin", { bubbles: true }));
  });
  expect(terminal.options.disableStdin).toBe(true);
  expect(socket.send).not.toHaveBeenCalled();
  expect(view.getByRole("status").textContent).toMatch(/recovering/i);

  act(() => {
    message(
      snapshot({ snapshot_revision: 2, terminal: { display_state: "live" } }),
    );
    message({ type: "terminal.state", terminal: { display_state: "live" } });
    terminal.userData?.({ data: "still-blocked", encoding: "utf8" });
  });
  expect(socket.send).not.toHaveBeenCalled();
  act(() => {
    message({ type: "terminal.snapshot.end", snapshot_revision: 2 });
    message({
      type: "terminal.snapshot.ready",
      snapshot_revision: 2,
      display_state: "live",
      control: ownControl(),
    });
    terminal.userData?.({ data: "ready-again", encoding: "utf8" });
  });
  expect(terminal.options.disableStdin).toBe(false);
  expect(socket.send).toHaveBeenCalledWith(
    new TextEncoder().encode("ready-again"),
  );
  expect(view.queryByRole("status")).toBeNull();
});

it("treats a display_paused rejection as an authoritative closed input gate", () => {
  const view = render(
    <Terminal terminalId="terminal" resource={liveResource} />,
  );
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() => readyController());
  socket.send.mockClear();
  act(() => {
    message({ type: "error", code: "display_paused" });
    terminal.userData?.({ data: "must-not-pass", encoding: "utf8" });
  });
  expect(socket.send).not.toHaveBeenCalled();
  expect(terminal.options.disableStdin).toBe(true);
  expect(view.getByRole("status")).toBeTruthy();
});

it("opens input only for the server-ready revision after replacement recovery", () => {
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() => readyController());
  socket.send.mockClear();
  act(() => {
    message({
      type: "terminal.state",
      terminal: {
        display_state: "paused",
        display_reason: "snapshot_capture_failed",
      },
    });
    message(
      snapshot({ snapshot_revision: 2, terminal: { display_state: "live" } }),
    );
    message({ type: "terminal.snapshot.end", snapshot_revision: 2 });
    message({ type: "terminal.state", terminal: { display_state: "live" } });
    terminal.userData?.({ data: "before-server-ready", encoding: "utf8" });
  });
  expect(socket.send).not.toHaveBeenCalled();
  expect(terminal.options.disableStdin).toBe(true);

  // A rejection from work attempted during the old synchronization phase
  // cannot invalidate the snapshot once this exact revision becomes ready.
  act(() => {
    message({ type: "error", code: "display_paused" });
    message({
      type: "terminal.snapshot.ready",
      snapshot_revision: 2,
      display_state: "live",
      control: ownControl(),
    });
    terminal.userData?.({ data: "after-server-ready", encoding: "utf8" });
  });
  expect(terminal.options.disableStdin).toBe(false);
  expect(socket.send).toHaveBeenCalledWith(
    new TextEncoder().encode("after-server-ready"),
  );
});

it("does not inherit input readiness on a replacement transport", async () => {
  vi.useFakeTimers();
  vi.stubGlobal(
    "fetch",
    vi.fn(
      async () =>
        new Response(
          JSON.stringify({ terminal: { id: "terminal", state: "running" } }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
    ),
  );
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const first = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  act(() => readyController(first));
  first.readyState = 3;
  act(() => first.dispatchEvent(new Event("close")));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_000);
  });
  const second = fixtures.sockets[1];
  act(() => terminal.userData?.({ data: "must-not-pass", encoding: "utf8" }));
  expect(second.send).not.toHaveBeenCalledWith(expect.any(Uint8Array));
  act(() => {
    readyController(second);
    terminal.userData?.({ data: "now-ready", encoding: "utf8" });
  });
  expect(second.send).toHaveBeenCalledWith(
    new TextEncoder().encode("now-ready"),
  );
});

it("reconnects through a new attachment intent without a REST readiness probe", async () => {
  vi.useFakeTimers();
  const terminalProbe = vi.spyOn(api, "terminal");
  const preparations = vi.spyOn(api, "prepareTerminalAttachment");
  const view = render(
    <Terminal terminalId="terminal" resource={liveResource} />,
  );
  const socket = fixtures.sockets[0];
  socket.readyState = 3;
  act(() => socket.dispatchEvent(new Event("close")));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_000);
  });
  expect(fixtures.sockets).toHaveLength(2);
  expect(preparations).toHaveBeenCalledTimes(2);
  expect(terminalProbe).not.toHaveBeenCalled();
  view.unmount();
});


it("uploads dropped image bytes and pastes only the confined returned path without Enter", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const fetch = vi.fn(
    async (_path: string, init?: RequestInit) =>
      new Response(
        JSON.stringify({ path: "/workspace/attachments/image-fixed.png" }),
        { status: 201, headers: { "Content-Type": "application/json" } },
      ),
  );
  vi.stubGlobal("fetch", fetch);
  vi.stubGlobal("crypto", {
    randomUUID: () => "fixed",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  const view = render(
    <Terminal terminalId="terminal" resource={liveResource} />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const file = tinyPNG();
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => file }],
      files: [file],
      dropEffect: "",
    },
  });
  await waitFor(() => expect(fetch).toHaveBeenCalledOnce());
  expect(fetch.mock.calls[0][0]).toBe(
    "/v1/sessions/sandbox/files/image-fixed.png",
  );
  expect(fetch.mock.calls[0][1]).toMatchObject({
    method: "PUT",
    body: file,
    credentials: "same-origin",
  });
  await waitFor(() =>
    expect(fixtures.terminals[0].paste).toHaveBeenCalledWith(
      "/workspace/attachments/image-fixed.png",
    ),
  );
  expect(
    fixtures.terminals[0].paste.mock.calls
      .flat()
      .some((value: string) => value.includes("\r") || value.includes("\n")),
  ).toBe(false);
});

it("keeps file selection valid while the native picker blurs the window", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const fetch = vi.fn(
    async () =>
      new Response(
        JSON.stringify({ path: "/workspace/attachments/image-picker.png" }),
        { status: 201, headers: { "Content-Type": "application/json" } },
      ),
  );
  vi.stubGlobal("fetch", fetch);
  vi.stubGlobal("crypto", {
    randomUUID: () => "picker",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  const view = render(
    <Terminal
      terminalId="terminal-picker"
      resource={{ ...liveResource, id: "terminal-picker" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  fireEvent.click(view.getByRole("button", { name: "Attach image" }));
  fireEvent.click(view.getByRole("button", { name: "Choose image" }));
  act(() => window.dispatchEvent(new Event("blur")));
  const file = tinyPNG("selected.png");
  fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [file] },
  });
  await waitFor(() => expect(fetch).toHaveBeenCalledOnce());
  await waitFor(() =>
    expect(fixtures.terminals[0].paste).toHaveBeenCalledWith(
      "/workspace/attachments/image-picker.png",
    ),
  );
  expect(
    view.queryByText("This terminal is not ready for attachments."),
  ).toBeNull();
});

it("keeps the original picker capture until change and rejects a replacement snapshot", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  vi.stubGlobal("crypto", {
    randomUUID: () => "picker-snapshot",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  const view = render(
    <Terminal
      terminalId="terminal-picker-snapshot"
      resource={{ ...liveResource, id: "terminal-picker-snapshot" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  fireEvent.click(view.getByRole("button", { name: "Attach image" }));
  fireEvent.click(view.getByRole("button", { name: "Choose image" }));
  act(() => {
    window.dispatchEvent(new Event("blur"));
    window.dispatchEvent(new Event("focus"));
    readyController();
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
  fireEvent.change(view.container.querySelector('input[type="file"]')!, {
    target: { files: [tinyPNG("stale.png")] },
  });
  expect(
    await view.findByText("This terminal is not ready for attachments."),
  ).toBeTruthy();
  expect(fetch).not.toHaveBeenCalled();
  expect(fixtures.terminals[0].paste).not.toHaveBeenCalled();
});

it("ends picker suppression on cancel even when window focus does not fire", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let finish!: () => void;
  vi.stubGlobal("crypto", {
    randomUUID: () => "picker-cancel",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      (path: string) =>
        new Promise<Response>((resolve) => {
          finish = () =>
            resolve(
              new Response(
                JSON.stringify({
                  path: `/workspace/attachments/${path.split("/").at(-1)}`,
                }),
                {
                  status: 201,
                  headers: { "Content-Type": "application/json" },
                },
              ),
            );
        }),
    ),
  );
  const view = render(
    <Terminal
      terminalId="terminal-picker-cancel"
      resource={{ ...liveResource, id: "terminal-picker-cancel" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const input = view.container.querySelector('input[type="file"]')!;
  fireEvent.click(view.getByRole("button", { name: "Attach image" }));
  fireEvent.click(view.getByRole("button", { name: "Choose image" }));
  fireEvent(input, new Event("cancel", { bubbles: true }));
  const target = view.getByLabelText("Sandbox terminal").parentElement!;
  fireEvent.drop(target, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => tinyPNG("after-cancel.png") }],
      files: [],
    },
  });
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  act(() => window.dispatchEvent(new Event("blur")));
  await act(async () => finish());
  expect(await view.findByRole("button", { name: "Insert" })).toBeTruthy();
  expect(fixtures.terminals[0].paste).not.toHaveBeenCalled();
});

it("does not auto-paste after user input changes while upload is pending", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let finish!: () => void;
  vi.stubGlobal("crypto", {
    randomUUID: () => "fixed",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = () =>
            resolve(
              new Response(
                JSON.stringify({
                  path: "/workspace/attachments/image-fixed.png",
                }),
                {
                  status: 201,
                  headers: { "Content-Type": "application/json" },
                },
              ),
            );
        }),
    ),
  );
  const secondResource = { ...liveResource, id: "terminal-delayed" };
  const view = render(
    <Terminal terminalId="terminal-delayed" resource={secondResource} />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const file = tinyPNG();
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => file }],
      files: [file],
    },
  });
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  act(() =>
    fixtures.terminals[0].userData?.({ data: "new prompt", encoding: "utf8" }),
  );
  await act(async () => finish());
  await waitFor(() =>
    expect(view.getByText("Uploaded — insert when ready")).toBeTruthy(),
  );
  expect(fixtures.terminals[0].paste).not.toHaveBeenCalled();
});

it("keeps auto-paste valid when the current controller epoch is projected during upload", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let finish!: () => void;
  vi.stubGlobal("crypto", {
    randomUUID: () => "epoch",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = () =>
            resolve(
              new Response(
                JSON.stringify({
                  path: "/workspace/attachments/image-epoch.png",
                }),
                {
                  status: 201,
                  headers: { "Content-Type": "application/json" },
                },
              ),
            );
        }),
    ),
  );
  const resource = { ...liveResource, id: "terminal-epoch" };
  const view = render(
    <Terminal terminalId="terminal-epoch" resource={resource} />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const file = tinyPNG("epoch.png");
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => file }],
      files: [file],
    },
  });
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  view.rerender(
    <Terminal
      terminalId="terminal-epoch"
      resource={{
        ...resource,
        controller_epoch: resource.controller_epoch + 1,
      }}
    />,
  );
  await act(async () => finish());
  await waitFor(() =>
    expect(fixtures.terminals[0].paste).toHaveBeenCalledWith(
      "/workspace/attachments/image-epoch.png",
    ),
  );
});

it("does not auto-paste after control is lost and regained during upload", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let finish!: () => void;
  vi.stubGlobal("crypto", {
    randomUUID: () => "control-cycle",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = () =>
            resolve(
              new Response(
                JSON.stringify({
                  path: "/workspace/attachments/image-controlcycle.png",
                }),
                {
                  status: 201,
                  headers: { "Content-Type": "application/json" },
                },
              ),
            );
        }),
    ),
  );
  const view = render(
    <Terminal
      terminalId="terminal-control-cycle"
      resource={{ ...liveResource, id: "terminal-control-cycle" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const file = tinyPNG("control-cycle.png");
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => file }],
      files: [file],
    },
  });
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  act(() => {
    message({ type: "terminal.state", control: externalControl() });
    message({ type: "terminal.state", control: { ...ownControl(), control_revision: 10, controller_epoch: 10, grant: true } });
  });
  expect(fixtures.terminals[0].options.disableStdin).toBe(false);
  await act(async () => finish());
  await waitFor(() =>
    expect(view.getByText("Uploaded — insert when ready")).toBeTruthy(),
  );
  expect(fixtures.terminals[0].paste).not.toHaveBeenCalled();
  act(() => fixtures.terminals[0].userData?.({ data: "x", encoding: "utf8" }));
  expect(fixtures.sockets[0].send).toHaveBeenCalledWith(new TextEncoder().encode("x"));
});

it("keeps every unresolved attachment action visible beyond five results", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let sequence = 0;
  vi.stubGlobal("crypto", {
    randomUUID: () => `id${++sequence}`,
    getRandomValues: (bytes: Uint8Array) => bytes.fill(++sequence),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      async (path: string) =>
        new Response(
          JSON.stringify({
            path: `/workspace/attachments/${path.split("/").at(-1)}`,
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        ),
    ),
  );
  const view = render(
    <Terminal
      terminalId="terminal-six"
      resource={{ ...liveResource, id: "terminal-six" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const files = Array.from({ length: 6 }, (_, index) =>
    tinyPNG(`image-${index}.png`),
  );
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: files.map((file) => ({ kind: "file", getAsFile: () => file })),
      files,
    },
  });
  act(() =>
    fixtures.terminals[0].userData?.({ data: "keep manual", encoding: "utf8" }),
  );
  await waitFor(() =>
    expect(view.getAllByRole("button", { name: "Insert" })).toHaveLength(6),
  );
});

it("applies the ten-file queue limit across overlapping drops", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let sequence = 0;
  vi.stubGlobal("crypto", {
    randomUUID: () => `queue${++sequence}`,
    getRandomValues: (bytes: Uint8Array) => bytes.fill(++sequence),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(() => new Promise<Response>(() => {})),
  );
  const view = render(
    <Terminal
      terminalId="terminal-queue"
      resource={{ ...liveResource, id: "terminal-queue" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const target = view.getByLabelText("Sandbox terminal").parentElement!;
  const first = Array.from({ length: 10 }, (_, index) =>
    tinyPNG(`queued-${index}.png`),
  );
  fireEvent.drop(target, {
    dataTransfer: {
      types: ["Files"],
      items: first.map((file) => ({ kind: "file", getAsFile: () => file })),
      files: first,
    },
  });
  fireEvent.drop(target, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => tinyPNG("eleventh.png") }],
      files: [],
    },
  });
  expect(
    await view.findByText(
      "Add at most 10 images and keep queued uploads under 50 MiB.",
    ),
  ).toBeTruthy();
});

it("routes retries through the same bounded upload queue", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let sequence = 0;
  const fetch = vi
    .fn()
    .mockResolvedValueOnce(new Response("failed", { status: 503 }))
    .mockImplementation(() => new Promise<Response>(() => {}));
  vi.stubGlobal("crypto", {
    randomUUID: () => `retry${++sequence}`,
    getRandomValues: (bytes: Uint8Array) => bytes.fill(++sequence),
  });
  vi.stubGlobal("fetch", fetch);
  const view = render(
    <Terminal
      terminalId="terminal-retry"
      resource={{ ...liveResource, id: "terminal-retry" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const target = view.getByLabelText("Sandbox terminal").parentElement!;
  fireEvent.drop(target, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => tinyPNG("retry.png") }],
      files: [],
    },
  });
  const retry = await view.findByRole("button", { name: "Retry" });
  const queued = Array.from({ length: 10 }, (_, index) =>
    tinyPNG(`busy-${index}.png`),
  );
  fireEvent.drop(target, {
    dataTransfer: {
      types: ["Files"],
      items: queued.map((file) => ({ kind: "file", getAsFile: () => file })),
      files: queued,
    },
  });
  fireEvent.click(retry);
  expect(
    await view.findByText(
      "Wait until the upload queue has room (10 images and 50 MiB maximum).",
    ),
  ).toBeTruthy();
  expect(fetch).toHaveBeenCalledTimes(2);
});

it("pastes each path separately with a shell-safe separator", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let sequence = 0;
  vi.stubGlobal("crypto", {
    randomUUID: () => `path${++sequence}`,
    getRandomValues: (bytes: Uint8Array) => bytes.fill(++sequence),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      async (path: string) =>
        new Response(
          JSON.stringify({
            path: `/workspace/attachments/${path.split("/").at(-1)}`,
          }),
          { status: 201, headers: { "Content-Type": "application/json" } },
        ),
    ),
  );
  const view = render(
    <Terminal
      terminalId="terminal-pair"
      resource={{ ...liveResource, id: "terminal-pair" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const files = [tinyPNG("first.png"), tinyPNG("second.png")];
  fireEvent.drop(view.getByLabelText("Sandbox terminal").parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: files.map((file) => ({ kind: "file", getAsFile: () => file })),
      files,
    },
  });
  await waitFor(() =>
    expect(fixtures.terminals[0].paste).toHaveBeenCalledTimes(3),
  );
  const pasted = fixtures.terminals[0].paste.mock.calls.map(
    (call: string[]) => call[0],
  );
  expect(pasted[1]).toBe(" ");
  expect(pasted[0]).toMatch(/^\/workspace\/attachments\/image-path\d+\.png$/);
  expect(pasted[2]).toMatch(/^\/workspace\/attachments\/image-path\d+\.png$/);
  expect(pasted[0]).not.toBe(pasted[2]);
});

it("leaves an explicit Insert action when focus is lost during upload", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let finish!: () => void;
  vi.stubGlobal("crypto", {
    randomUUID: () => "blurred",
    getRandomValues: (bytes: Uint8Array) => bytes.fill(1),
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          finish = () =>
            resolve(
              new Response(
                JSON.stringify({
                  path: "/workspace/attachments/image-blurred.png",
                }),
                {
                  status: 201,
                  headers: { "Content-Type": "application/json" },
                },
              ),
            );
        }),
    ),
  );
  const view = render(
    <Terminal
      terminalId="terminal-blur"
      resource={{ ...liveResource, id: "terminal-blur" }}
    />,
  );
  act(() => readyController());
  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });
  const terminalView = view.getByLabelText("Sandbox terminal");
  fireEvent.drop(terminalView.parentElement!, {
    dataTransfer: {
      types: ["Files"],
      items: [{ kind: "file", getAsFile: () => tinyPNG() }],
      files: [],
    },
  });
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  fireEvent.focusOut(terminalView);
  await act(async () => finish());
  await waitFor(() =>
    expect(view.getByRole("button", { name: "Insert" })).toBeTruthy(),
  );
  expect(fixtures.terminals[0].paste).not.toHaveBeenCalled();
});

const externalControl = (overrides = {}) => ({
  state: "held" as const,
  owner_relation: "other" as const,
  control_revision: 8,
  controller_epoch: 8,
  grant: false,
  ...overrides,
});

function readyWithControl(socket: Socket, control: ReturnType<typeof externalControl>) {
  message(snapshot({ cols: 80, rows: 24, control }), socket);
  message({ type: "terminal.snapshot.end", snapshot_revision: 1 }, socket);
  message({ type: "terminal.snapshot.ready", snapshot_revision: 1, display_state: "live", control }, socket);
  message({ type: "terminal.attach.result", control }, socket);
  renderFrames();
}

it("rejects snapshots from a retired producer", () => {
 render(<Terminal terminalId="terminal" resource={liveResource}/>);
 act(()=>message({...snapshot(),snapshot_revision:undefined,xterm_version:"6.0.0+pandbox.4"}));
 expect(fixtures.sockets[0].close).toHaveBeenCalledWith(1003,"invalid terminal VT state");
});

it("allows another takeover after a pending attempt is superseded", async () => {
  vi.useFakeTimers();
  const preparations = vi.spyOn(api, "prepareTerminalAttachment");
  const view = render(<Terminal terminalId="terminal" resource={liveResource} />);
  act(() => readyWithControl(fixtures.sockets[0], externalControl()));
  fireEvent.click(view.getByRole("button", { name: "Take control" }));
  const first = fixtures.sockets[0];
  act(() => first.dispatchEvent(new Event("close")));
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  act(() => readyWithControl(fixtures.sockets[1], externalControl({ control_revision: 10, controller_epoch: 9 })));
  const button = view.getByRole("button", { name: "Take control" });
  expect(button.hasAttribute("disabled")).toBe(false);
  fireEvent.click(button);
  expect(fixtures.sockets[1].close).toHaveBeenCalled();
  expect(preparations).toHaveBeenCalledTimes(2);
});

it("uses the observed control epoch when the terminal projection lags", async () => {
  vi.useFakeTimers();
  const preparations = vi.spyOn(api, "prepareTerminalAttachment");
  const view = render(<Terminal terminalId="terminal" resource={liveResource} />);
  act(() => readyWithControl(fixtures.sockets[0], externalControl({ control_revision: 10, controller_epoch: 9 })));
  fireEvent.click(view.getByRole("button", { name: "Take control" }));
  act(() => fixtures.sockets[0].dispatchEvent(new Event("close")));
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  expect(preparations).toHaveBeenCalledTimes(2);
  expect(preparations.mock.calls[1][2]).toBe("takeover");
  expect(preparations.mock.calls[1][4]).toBe(9);
});

it("does not reopen input for stale control or late snapshot readiness", () => {
  const view = render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  act(() => {
    message(snapshot({ cols: 80, rows: 24, control: externalControl({ control_revision: 7, owner_relation: "self" }) }), socket);
    message({ type: "terminal.snapshot.end", snapshot_revision: 1 }, socket);
    renderFrames();
    message({ type: "terminal.state", control: externalControl({ control_revision: 10, controller_epoch: 9 }) }, socket);
    message({ type: "terminal.snapshot.ready", snapshot_revision: 1, display_state: "live", control: externalControl({ control_revision: 8, controller_epoch: 8, owner_relation: "self", grant: true }) }, socket);
  });
  socket.send.mockClear();
  act(() => fixtures.terminals[0].userData?.({ data: "must-not-be-written", encoding: "utf8" }));
  expect(socket.send.mock.calls.filter(([value]: [unknown]) => typeof value !== "string")).toHaveLength(0);
  expect(view.getByText("Another connection controls this terminal")).toBeTruthy();
});

it("replaces an expired automatic acquire intent before reconnecting", async () => {
  vi.useFakeTimers();
  const preparations = vi.spyOn(api, "prepareTerminalAttachment");
  render(<Terminal terminalId="terminal" resource={liveResource} />);
  const firstOperation = preparations.mock.calls[0][3];
  const first = fixtures.sockets[0];
  act(() => message({ type: "error", code: "control_intent_expired", message: "expired" }, first));
  act(() => first.dispatchEvent(new Event("close")));
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  expect(preparations).toHaveBeenCalledTimes(2);
  expect(preparations.mock.calls[1][2]).toBe("acquire_or_resume");
  expect(preparations.mock.calls[1][3]).not.toBe(firstOperation);
});



it("keeps the login readiness banner until the granted snapshot has rendered", () => {
  const view = render(<Terminal terminalId="terminal" resource={liveResource} />);
  const socket = fixtures.sockets[0];
  const terminal = fixtures.terminals[0];
  const wire = { output: "", controlReady: 0 };
  const loginInputReady = () => {
    const shell = view.container.querySelector(".terminal-shell");
    return wire.controlReady > 0 && shell !== null && !shell.querySelector(".terminal-control-banner");
  };
  socket.addEventListener("message", (event: MessageEvent) => {
    const frame = JSON.parse(event.data);
    if (frame.type === "terminal.snapshot.ready" && frame.control?.grant === true) wire.controlReady++;
    if (frame.type === "terminal.snapshot.chunk" && frame.data) wire.output += atob(frame.data);
  });
  let finishRender: (() => void) | undefined;
  terminal.write.mockImplementationOnce((_data: unknown, done?: () => void) => { finishRender = done; });
  act(() => {
    message(snapshot({ cols: 80, rows: 24 }));
    message({ type: "terminal.snapshot.chunk", snapshot_revision: 1, data: btoa("Type continue to confirm: ") });
    message({ type: "terminal.snapshot.end", snapshot_revision: 1 });
    message({ type: "terminal.snapshot.ready", snapshot_revision: 1, display_state: "live", control: ownControl() });
    terminal.userData?.({ data: "browser-input\r", encoding: "utf8" });
  });
  expect(wire.output).toContain("Type continue to confirm:");
  expect(wire.controlReady).toBe(1);
  expect(loginInputReady()).toBe(false);
  expect(terminal.options.disableStdin).toBe(true);
  expect(socket.send).not.toHaveBeenCalledWith(expect.any(Uint8Array));
  expect(finishRender).toBeTypeOf("function");
  act(() => { finishRender!(); });
  expect(loginInputReady()).toBe(true);
  expect(terminal.options.disableStdin).toBe(false);
  act(() => { terminal.userData?.({ data: "browser-input\r", encoding: "utf8" }); });
  expect(socket.send).toHaveBeenCalledWith(new TextEncoder().encode("browser-input\r"));
});



function tinyPNG(name = "screen shot.png") {
  const bytes = new Uint8Array(24);
  bytes.set([137, 80, 78, 71, 13, 10, 26, 10], 0);
  bytes.set([73, 72, 68, 82], 12);
  new DataView(bytes.buffer).setUint32(16, 2);
  new DataView(bytes.buffer).setUint32(20, 3);
  return new File([bytes], name, { type: "image/png" });
}
