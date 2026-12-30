import { describe, expect, it } from "vitest";
import { terminalSafeTranscript } from "./voiceText";

describe("terminal-safe transcript", () => {
  it("turns CR, LF and TAB into spaces and removes every control sequence", () => {
    expect(terminalSafeTranscript("line one\r\nline two\nthree\rfour\tfive")).toBe("line one line two three four five");
    expect(terminalSafeTranscript("a\x1b[201~b\x1b[31mred\x1b[0m\x1b]0;title\x07c\x1bPdcs\x1b\\d")).toBe("abredcd");
    expect(terminalSafeTranscript("x\x00\x03\x04\x7f\x85\x9by")).toBe("xy");
    expect(terminalSafeTranscript("\x80Ø\x9f")).toBe("Ø");
    expect(terminalSafeTranscript("  Hello ø, world ok  ")).toBe("Hello ø, world ok");
    expect(terminalSafeTranscript("\r\n\t")).toBe("");
  });
});
