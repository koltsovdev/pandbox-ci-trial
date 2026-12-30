// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { advanceAuthContext, api, beginAuthTransition, retryAfterMilliseconds, settleAuthTransition } from "./api";

afterEach(() => vi.unstubAllGlobals());

describe("HTTP failure contract", () => {
  it("parses Retry-After seconds and dates", () => {
    expect(retryAfterMilliseconds("3", 1_000)).toBe(3_000);
    expect(retryAfterMilliseconds("Thu, 01 Jan 1970 00:00:05 GMT", 1_000)).toBe(
      4_000,
    );
    expect(retryAfterMilliseconds("invalid", 1_000)).toBe(0);
  });

  it("preserves status and Retry-After when a proxy returns HTML", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response("<h1>busy</h1>", {
          status: 429,
          headers: { "Content-Type": "text/html", "Retry-After": "7" },
        }),
      ),
    );
    await expect(api.sessions()).rejects.toMatchObject({
      status: 429,
      retryAfterMs: 7_000,
    });
  });
});

describe("MFA response arbitration", () => {
  const response = (body: unknown, status = 200) =>
    new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

  it("coalesces concurrent background 401s into one current-session read", async () => {
    advanceAuthContext();
    let reads = 0;
    const lost = vi.fn();
    window.addEventListener("pandbox-session-lost", lost);
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === "/api/v1/auth/me") {
        reads++;
        return response({ owner: { id: "owner", username: "owner", setup_state: "active" }, auth: { credential_type: "browser", mfa_enabled: true, mfa_required: false } });
      }
      return response({ error: { code: "unauthorized", message: "Old cookie" } }, 401);
    }));
    const ticket = beginAuthTransition(7);
    const results = await Promise.allSettled([api.integrations(), api.serviceTokens()]);
    const settlement = await settleAuthTransition(ticket, { rotationConfirmed: true });
    window.removeEventListener("pandbox-session-lost", lost);
    expect(results.every(result => result.status === "rejected")).toBe(true);
    expect(settlement.status).toBe("settled");
    expect(reads).toBe(1);
    expect(lost).not.toHaveBeenCalled();
  });

  it("ignores a late old-generation 401 after a confirmed cookie rotation", async () => {
    advanceAuthContext();
    let rejectOld!: (value: Response) => void;
    const oldResponse = new Promise<Response>(resolve => { rejectOld = resolve; });
    const lost = vi.fn();
    window.addEventListener("pandbox-session-lost", lost);
    vi.stubGlobal("fetch", vi.fn((input: RequestInfo | URL) =>
      String(input) === "/api/v1/integrations" ? oldResponse : Promise.resolve(response({})),
    ));
    const oldRequest = api.integrations();
    const ticket = beginAuthTransition(8);
    await settleAuthTransition(ticket, { rotationConfirmed: true });
    rejectOld(response({ error: { code: "unauthorized", message: "Old cookie" } }, 401));
    await expect(oldRequest).rejects.toMatchObject({ status: 401 });
    window.removeEventListener("pandbox-session-lost", lost);
    expect(lost).not.toHaveBeenCalled();
  });

  it("lets a confirmed current-session expiry reach the existing auth owner", async () => {
    advanceAuthContext();
    const lost = vi.fn();
    window.addEventListener("pandbox-session-lost", lost);
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) =>
      String(input) === "/api/v1/auth/me"
        ? response({ error: { code: "unauthorized", message: "Expired" } }, 401)
        : response({ error: { code: "unauthorized", message: "Old cookie" } }, 401),
    ));
    const ticket = beginAuthTransition(9);
    await api.integrations().catch(() => undefined);
    const settlement = await settleAuthTransition(ticket, { rotationConfirmed: true });
    window.removeEventListener("pandbox-session-lost", lost);
    expect(settlement.status).toBe("session-lost");
    expect(lost).toHaveBeenCalledTimes(1);
  });
});

describe("voice transcription request", () => {
  it("sends FormData without its own Content-Type and keeps JSON bodies typed", async () => {
    advanceAuthContext();
    const calls: RequestInit[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      calls.push(init ?? {});
      return new Response(JSON.stringify({ text: "hello", connected: true, check: "verified" }), { status: 200, headers: { "Content-Type": "application/json" } });
    }));
    const audio = new Blob(["opus"], { type: "audio/webm;codecs=opus" });
    await expect(api.transcribe(audio, "voice.webm")).resolves.toMatchObject({ text: "hello" });
    const upload = calls[0];
    expect(upload.method).toBe("POST");
    expect(upload.body).toBeInstanceOf(FormData);
    expect(new Headers(upload.headers).has("Content-Type")).toBe(false);
    const part = (upload.body as FormData).get("audio") as File;
    expect(part.name).toBe("voice.webm");
    expect(part.type).toBe("audio/webm;codecs=opus");
    await api.connectOpenAI("sk-test");
    expect(new Headers(calls[1].headers).get("Content-Type")).toBe("application/json");
    expect(calls[1].body).toBe(JSON.stringify({ key: "sk-test" }));
  });

  it("only sends recording_ms when the capture duration is known", async () => {
    advanceAuthContext();
    const request = vi.fn().mockImplementation(async () => Response.json({ text: "hello" }));
    vi.stubGlobal("fetch", request);
    const audio = new Blob(["opus"]);
    await api.transcribe(audio, "voice.webm", undefined, 84567);
    await api.transcribe(audio, "voice.webm");
    expect(request.mock.calls.map(([url]) => url)).toEqual([
      "/api/v1/voice/transcriptions?recording_ms=84567", "/api/v1/voice/transcriptions",
    ]);
  });

  it("does not end the Pandbox session when OpenAI rejects the key", async () => {
    advanceAuthContext();
    const lost = vi.fn();
    window.addEventListener("pandbox-session-lost", lost);
    vi.stubGlobal("fetch", vi.fn(async () => new Response(
      JSON.stringify({ error: { code: "openai_key_rejected", message: "OpenAI rejected your API key. Reconnect OpenAI in Settings" } }),
      { status: 502, headers: { "Content-Type": "application/json" } },
    )));
    await expect(api.transcribe(new Blob(["a"], { type: "audio/mp4" }), "voice.mp4")).rejects.toMatchObject({ status: 502, code: "openai_key_rejected" });
    window.removeEventListener("pandbox-session-lost", lost);
    expect(lost).not.toHaveBeenCalled();
  });
});

describe("session rename", () => {
  const json = (body: unknown, status: number) =>
    new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

  it("adopts the stored session when a newer rename won", async () => {
    const stored = { id: "sandbox", title: "Newer rename", view_revision: 5 };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(json({ error: { code: "session_rename_superseded", message: "A newer rename replaced this name" }, session: stored }, 409)));
    await expect(api.renameSession("sandbox", "Release checks")).resolves.toEqual({ session: stored });
  });

  it("keeps an unconfirmed rename an error", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(json({ error: { code: "session_rename_unavailable", message: "The rename could not be confirmed" } }, 503)));
    await expect(api.renameSession("sandbox", "Release checks")).rejects.toMatchObject({ status: 503, code: "session_rename_unavailable" });
  });

  it("does not adopt a conflict without a session", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(json({ error: { code: "session_rename_unavailable", message: "This session cannot be renamed" } }, 409)));
    await expect(api.renameSession("sandbox", "Release checks")).rejects.toMatchObject({ status: 409 });
  });
});
