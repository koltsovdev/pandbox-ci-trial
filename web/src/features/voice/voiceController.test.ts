// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { APIError } from "../../httpError";
import { MAX_RECORDING_BYTES, MAX_RECORDING_MS } from "./voiceController";
import { voiceDrafts, type VoiceDraft } from "./voiceDrafts";
import { harness } from "./voice.test.fixtures";

afterEach(() => vi.useRealTimers());

describe("voice controller", () => {
  beforeEach(() => vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] }));

  it("records, transcribes and pastes the sanitized text into the captured target", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/webm;codecs=opus");
    expect(h.controller.getSnapshot().phase).toBe("permission");
    expect(h.holds()).toBe(1);
    h.grant();
    await h.flush();
    expect(h.holds()).toBe(0);
    expect(h.controller.getSnapshot().phase).toBe("recording");
    h.recorders[0].emit(10);
    h.controller.stop();
    expect(h.controller.getSnapshot().phase).toBe("transcribing");
    await h.flush();
    const [audio, name] = h.transcribe.mock.calls[0];
    expect(audio.size).toBe(14);
    expect(audio.type).toBe("audio/webm;codecs=opus");
    expect(name).toBe("voice.webm");
    expect(h.streams[0].every((track) => track.stopped)).toBe(true);
    expect(h.pasted).toEqual(["hello world"]);
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "idle", results: [] });
    expect(h.controller.getSnapshot().notice).toMatch(/Inserted/);
    vi.advanceTimersByTime(4000);
    expect(h.controller.getSnapshot().notice).toBe("");
  });

  it("keeps the original text for Insert and Copy when the target changed", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.blockPaste();
    h.controller.stop();
    await h.flush();
    const [result] = h.controller.getSnapshot().results;
    expect(result).toMatchObject({ terminalId: "tab-codex", text: "hello\nworld" });
    const inserted: string[] = [];
    expect(h.controller.insert(result.id, (text) => { inserted.push(text); return true; })).toBe(true);
    expect(inserted).toEqual(["hello world"]);
    await h.flush();
    expect(h.controller.getSnapshot().results).toEqual([]);
  });

  it("keeps transcript newlines for the captured conversation draft and later Insert", async () => {
    const h = harness();
    const draft = { ...h.target, terminalId: "conversation:one", resource: "one", conversation: true };
    h.controller.start(draft, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    expect(h.pasted).toEqual(["hello\nworld"]);
    expect(h.controller.getSnapshot().notice).toContain("Review it before sending");

    h.controller.start(draft, "audio/mp4");
    h.grant();
    await h.flush();
    h.blockPaste();
    h.controller.stop();
    await h.flush();
    const [result] = h.controller.getSnapshot().results;
    expect(result).toMatchObject({ terminalId: "conversation:one", resource: "one", conversation: true });
    const insert = vi.fn(() => true);
    expect(h.controller.insert(result.id, insert)).toBe(true);
    expect(insert).toHaveBeenCalledExactlyOnceWith("hello\nworld");
  });

  it.each([
    ["terminal", "stop"], ["composer", "stop"], ["composer", "cancel"], ["composer", "suspend"], ["composer", "dispose"],
  ] as const)("samples a %s recording and closes its analyser exactly once on %s", async (origin, exit) => {
    const close = vi.fn();
    const attach = vi.fn();
    const openLevel = vi.fn(() => ({ attach, read: () => .35, close }));
    const h = harness({ openLevel });
    const target = origin === "terminal" ? h.target : { ...h.target, terminalId: "conversation:one", resource: "one", conversation: true };
    h.controller.start(target, "audio/mp4");
    expect(openLevel).toHaveBeenCalledOnce();
    expect(attach).not.toHaveBeenCalled();
    h.grant();
    await h.flush();
    expect(openLevel).toHaveBeenCalledOnce();
    expect(attach).toHaveBeenCalledOnce();
    expect(h.controller.readLevel()).toBe(.35);

    h.controller[exit]();
    expect(close).toHaveBeenCalledOnce();
    expect(h.controller.readLevel()).toBe(0);
    await h.flush();
    expect(close).toHaveBeenCalledOnce();
  });

  it("stops recording when access is suspended", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.suspend();
    expect(h.streams[0].every((track) => track.stopped)).toBe(true);
    expect(h.holds()).toBe(0);
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", message: expect.stringMatching(/verify your identity/) });
    expect(h.transcribe).not.toHaveBeenCalled();
  });

  it("keeps audio when the text cannot be inserted and only frees it after use", async () => {
    const h = harness();
    h.blockPaste();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    const [result] = h.controller.getSnapshot().results;
    expect(h.controller.getSnapshot().hasDraft).toBe(true);
    h.controller.start(h.target, "audio/mp4");
    expect(h.getUserMedia).toHaveBeenCalledTimes(1);
    h.controller.usedResult(result.id);
    await h.flush();
    expect(h.controller.getSnapshot()).toMatchObject({ hasDraft: false, results: [] });
  });

  it("does not paste empty speech", async () => {
    const h = harness({ transcribe: async () => ({ text: " \r\n " }) });
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    expect(h.pasted).toEqual([]);
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", message: "No speech was recognized." });
  });

  it("does not upload an empty recording", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.recorders[0].emit = () => {};
    h.controller.stop();
    await h.flush();
    expect(h.transcribe).not.toHaveBeenCalled();
    expect(h.controller.getSnapshot().phase).toBe("error");
  });

  it("explains a denied microphone and releases the focus hold", async () => {
    const attach = vi.fn();
    const close = vi.fn();
    const h = harness({ openLevel: () => ({ attach, read: () => 0, close }) });
    h.controller.start(h.target, "audio/mp4");
    h.deny("NotAllowedError");
    await h.flush();
    expect(h.holds()).toBe(0);
    expect(attach).not.toHaveBeenCalled();
    expect(close).toHaveBeenCalledOnce();
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", message: expect.stringMatching(/Microphone access was denied/) });
  });

  it("cancels an unanswered permission prompt and closes a stream granted afterwards", async () => {
    const attach = vi.fn();
    const close = vi.fn();
    const h = harness({ openLevel: () => ({ attach, read: () => 0, close }) });
    h.controller.start(h.target, "audio/mp4");
    h.controller.cancel();
    expect(h.controller.getSnapshot().phase).toBe("idle");
    expect(h.holds()).toBe(0);
    h.grant();
    await h.flush();
    expect(h.streams[0].every((track) => track.stopped)).toBe(true);
    expect(h.recorders).toHaveLength(0);
    expect(attach).not.toHaveBeenCalled();
    expect(close).toHaveBeenCalledOnce();
  });

  it("cancel keeps the recording and ignores a late transcription", async () => {
    let resolve: (value: { text: string }) => void = () => {};
    const h = harness({ transcribe: () => new Promise((done) => { resolve = done; }) });
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    const signal = h.transcribe.mock.calls[0][2];
    h.controller.cancel();
    expect(signal.aborted).toBe(true);
    resolve({ text: "late" });
    await h.flush();
    expect(h.pasted).toEqual([]);
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", hasDraft: true, results: [] });
  });

  it("Escape cancels a recording before the terminal sees it", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    const terminalKey = vi.fn();
    const input = document.createElement("textarea");
    document.body.append(input);
    input.addEventListener("keydown", terminalKey);
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    input.remove();
    expect(terminalKey).not.toHaveBeenCalled();
    expect(h.controller.getSnapshot().phase).toBe("idle");
    expect(h.streams[0].every((track) => track.stopped)).toBe(true);
    expect(h.transcribe).not.toHaveBeenCalled();
  });

  it("stops automatically at the time and byte limits", async () => {
    const h = harness();
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    vi.advanceTimersByTime(MAX_RECORDING_MS);
    expect(h.controller.getSnapshot().phase).toBe("transcribing");
    await h.flush();
    expect(h.transcribe).toHaveBeenCalledTimes(1);
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.recorders[1].emit(MAX_RECORDING_BYTES);
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "transcribing", message: "Recording limit reached. Transcribing…" });
    await h.flush();
    vi.advanceTimersByTime(14_999);
    expect(h.controller.getSnapshot().notice).toBe("Recording limit reached. Text added. Record again to continue.");
    vi.advanceTimersByTime(1);
    expect(h.controller.getSnapshot().notice).toBe("");
  });

  it("keeps audio in memory and retries it when browser storage fails", async () => {
    let requests = 0;
    const drafts = { first: vi.fn(), save: vi.fn().mockRejectedValue(new Error("Quota exceeded")), remove: vi.fn() };
    const h = harness({ drafts, transcribe: async () => {
      if (++requests === 1) throw new TypeError("Offline");
      return { text: "hello" };
    } });
    h.controller.start(h.target, "audio/webm");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    expect(h.controller.getSnapshot()).toMatchObject({ hasDraft: true, message: expect.stringContaining("Download it") });

    h.controller.retry();
    await h.flush();
    expect(h.transcribe.mock.calls[1][0]).toBe(h.transcribe.mock.calls[0][0]);
    expect(h.pasted).toEqual(["hello"]);
    expect(h.controller.getSnapshot().hasDraft).toBe(false);
    expect(drafts.remove).not.toHaveBeenCalled();
  });

  it("shows the server's own error message", async () => {
    const h = harness({ transcribe: async () => { throw new APIError({ status: 502, code: "openai_key_rejected", body: {}, message: "OpenAI rejected your API key. Reconnect OpenAI in Settings" }); } });
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.controller.stop();
    await h.flush();
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", message: "OpenAI rejected your API key. Reconnect OpenAI in Settings" });
  });

  it("releases the microphone and reports an error when the recorder cannot start", async () => {
    const h = harness({ startFails: true });
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    expect(h.controller.getSnapshot()).toMatchObject({ phase: "error", message: "This browser could not start recording. Try again." });
    expect(h.streams[0].every((track) => track.stopped)).toBe(true);
    expect(h.holds()).toBe(0);
    h.controller.start(h.target, "audio/mp4");
    expect(h.controller.getSnapshot().phase).toBe("permission");
    expect(h.getUserMedia).toHaveBeenCalledTimes(2);
  });
});

describe("recording recovery", () => {
  beforeEach(() => vi.useFakeTimers());

  function storage() {
    return { first: vi.fn(), save: vi.fn().mockResolvedValue("ok"), remove: vi.fn().mockResolvedValue(undefined),
      generation: vi.fn().mockReturnValue(0) };
  }

  it("keeps a single id, saves the complete prefix every ten seconds and retries with the capture duration", async () => {
    const drafts = storage();
    const h = harness({ drafts, transcribe: vi.fn().mockRejectedValueOnce(new TypeError()).mockResolvedValue({ text: "ok" }) });
    h.controller.start(h.target, "audio/webm");
    vi.advanceTimersByTime(3000);
    h.grant();
    await h.flush();
    const recorder = h.recorders[0];
    vi.advanceTimersByTime(9900);
    recorder.emit(1);
    expect(drafts.save).not.toHaveBeenCalled();
    vi.advanceTimersByTime(100);
    recorder.emit(2);
    await h.flush();
    vi.advanceTimersByTime(10_000);
    recorder.emit(3);
    await h.flush();
    expect(h.transcribe).not.toHaveBeenCalled();
    h.controller.stop();
    vi.advanceTimersByTime(500);
    await h.flush();
    const id = drafts.save.mock.calls[0][0].id;
    expect(drafts.save.mock.calls.map(([draft]) => draft.owner)).toEqual(["test-owner", "test-owner", "test-owner"]);
    expect(drafts.save.mock.calls.map(([d]) => [d.id, d.audio.size, d.recordingMs])).toEqual([
      [id, 3, undefined], [id, 6, undefined], [id, 10, 20_000],
    ]);
    expect(drafts.remove).not.toHaveBeenCalled();
    h.controller.retry();
    await h.flush();
    expect(h.transcribe.mock.calls.map(call => call[3])).toEqual([20_000, 20_000]);
    expect(drafts.remove).toHaveBeenCalledWith(id);
  });

  it("recovers a partial recording as unsent without guessing a duration or pasting automatically", async () => {
    const drafts = storage();
    drafts.first.mockResolvedValue({ id: "old", audio: new Blob(["audio"]) });
    const h = harness({ drafts });
    await h.controller.restore();
    expect(h.controller.getSnapshot()).toMatchObject({ message: "Unsent recording", hasDraft: true });
    h.controller.retry();
    await h.flush();
    expect(h.transcribe.mock.calls[0][3]).toBeUndefined();
    expect(h.controller.getSnapshot().results).toHaveLength(1);
    expect(h.pasted).toEqual([]);
    expect(drafts.remove).not.toHaveBeenCalled();
  });

  it.each(["cancel", "suspend", "logout"] as const)("handles a late checkpoint on %s", async exit => {
    const drafts = storage();
    let finish!: () => void;
    drafts.save.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve; }));
    const h = harness({ drafts });
    h.controller.start(h.target, "audio/webm");
    h.grant();
    await h.flush();
    vi.advanceTimersByTime(10_000);
    h.recorders[0].emit(3);
    if (exit === "logout") {
      h.controller.stop();
      h.controller.suspend();
      drafts.generation.mockReturnValue(1);
    } else h.controller[exit]();
    expect(drafts.remove).not.toHaveBeenCalled();
    finish();
    await h.flush();
    expect(drafts.save).toHaveBeenCalledOnce();
    expect(h.transcribe).not.toHaveBeenCalled();
    if (exit === "cancel") expect(drafts.remove).toHaveBeenCalledWith(drafts.save.mock.calls[0][0].id);
    else expect(drafts.remove).not.toHaveBeenCalled();
  });

  it("releases a stale restore before a repeated restore tries to claim the same draft", async () => {
    const drafts = storage();
    const h = harness({ drafts });
    const unlock = vi.fn();
    const draft = { id: "old", audio: new Blob(["audio"]), unlock };
    let finish!: () => void;
    drafts.first.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(draft); }))
      .mockImplementation(() => unlock.mock.calls.length ? draft : undefined);
    const first = h.controller.restore();
    await h.flush();
    h.controller.suspend();
    const second = h.controller.restore();
    finish();
    await Promise.all([first, second]);
    expect(unlock).toHaveBeenCalledOnce();
    expect(h.controller.getSnapshot().message).toBe("Unsent recording");
    await h.controller.deleteRecording();
    expect(unlock).toHaveBeenCalledTimes(2);
  });

  it("does not recreate a recording after another tab signs out between saves", async () => {
    const drafts = storage();
    drafts.generation.mockImplementation(voiceDrafts.generation);
    const recordings = new Map<string, Blob>();
    drafts.save.mockImplementation(async ({ id, audio }: VoiceDraft) => recordings.set(id, audio));
    const h = harness({ drafts });
    h.controller.start(h.target, "audio/webm");
    h.grant();
    await h.flush();
    vi.advanceTimersByTime(10_000);
    h.recorders[0].emit(12);
    await h.flush();
    expect(recordings.size).toBe(1);

    // The other tab clears the shared database and changes only shared storage here.
    recordings.clear();
    localStorage.setItem("pandbox.voice.generation", String(voiceDrafts.generation() + 1));
    try {
      vi.advanceTimersByTime(10_000);
      h.recorders[0].emit(8);
      await h.flush();
      h.controller.stop();
      await h.flush();
      expect(recordings.size).toBe(0);
      expect(drafts.save).toHaveBeenCalledOnce();
    } finally {
      localStorage.removeItem("pandbox.voice.generation");
    }
  });

  it("saves available audio when suspended before the first checkpoint", async () => {
    const drafts = storage();
    const h = harness({ drafts });
    h.controller.start(h.target, "audio/webm");
    h.grant();
    await h.flush();
    h.recorders[0].emit(12);
    h.controller.suspend();
    await h.flush();
    expect(drafts.save.mock.calls[0][0].audio.size).toBe(12);
    expect(h.transcribe).not.toHaveBeenCalled();
  });

  it("continues on storage errors and removes an earlier checkpoint if the final save failed", async () => {
    const drafts = storage();
    drafts.save.mockRejectedValueOnce(new Error("unavailable")).mockResolvedValueOnce("ok").mockRejectedValueOnce(new Error("full"));
    const h = harness({ drafts });
    h.controller.start(h.target, "audio/webm");
    h.grant();
    await h.flush();
    for (let i = 0; i < 2; i++) {
      vi.advanceTimersByTime(10_000);
      h.recorders[0].emit(3);
      await h.flush();
      expect(h.controller.getSnapshot().phase).toBe("recording");
    }
    h.controller.stop();
    await h.flush();
    expect(h.transcribe.mock.calls[0][0].size).toBe(10);
    expect(drafts.remove).toHaveBeenCalledWith(drafts.save.mock.calls[1][0].id);
  });

  it("keeps the limit from the start and offers Voice results without claiming insertion after a switch", async () => {
    const maxSeconds = vi.fn().mockReturnValue(900);
    const h = harness({ maxSeconds });
    h.controller.start(h.target, "audio/mp4");
    h.grant();
    await h.flush();
    h.blockPaste();
    maxSeconds.mockReturnValue(300);
    vi.advanceTimersByTime(899_999);
    expect(h.controller.getSnapshot().phase).toBe("recording");
    vi.advanceTimersByTime(1);
    await h.flush();
    expect(h.transcribe.mock.calls[0][3]).toBe(900_000);
    expect(h.controller.getSnapshot().results).toHaveLength(1);
    expect(h.controller.getSnapshot().notice).toBe("");
  });
});
