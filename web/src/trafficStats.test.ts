import { describe, expect, it } from "vitest";
import { utf8ByteLength } from "./trafficStats";

describe("UTF-8 traffic lengths", () => {
  it.each([
    ["", 0],
    ["plain", 5],
    ["é", 2],
    ["Привет", 12],
    ["🙂", 4],
    ["a🙂é", 7],
    ["\ud800", 3],
    ["\udc00", 3],
    ["\ud800x", 4],
  ])("counts %j without a byte buffer", (text, bytes) => {
    expect(utf8ByteLength(text as string)).toBe(bytes);
  });
});
