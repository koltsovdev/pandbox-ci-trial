import { attachmentPath } from "../../attachmentFiles";

export const maxMessageAttachments = 10;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const fileNumbers = Array.from({ length: maxMessageAttachments }, (_, index) => index + 1).join("|");
const numberedName = new RegExp(`^(?:${fileNumbers})-(.+)$`, "u");
// The V1 attachment name is a single path element with at most 255 UTF-8 bytes.
// Reserve room for the web prefix, UUID, file number, and separators.
const displayNameBytes = 255 - uploadName("00000000-0000-0000-0000-000000000000", maxMessageAttachments - 1, "").length;

export function attachmentName(name: string) {
  const clean = name.replace(/[\/\\\p{Cc}]/gu, "_").trim();
  if (!clean || clean === "." || clean === "..") return "attachment";
  const bytes = encoder.encode(clean);
  if (bytes.length <= displayNameBytes) return clean;
  let end = displayNameBytes;
  while ((bytes[end] & 0xc0) === 0x80) end--;
  return decoder.decode(bytes.subarray(0, end)).trimEnd();
}

function uploadPrefix(ref: string) {
  return `web-${ref}-`;
}

export function uploadName(ref: string, index: number, name: string) {
  return `${uploadPrefix(ref)}${index + 1}-${name}`;
}

// History carries the same composed text as the agent input. Remove a copy
// of the server's attachment suffix only when all of its bytes match.
export function attachmentMessageBody(text: string | undefined, names: readonly string[]) {
  if (!text || !names.length) return text;
  const block = "\n\n[Attached files — read them to see the content]\n" +
    names.map(name => `- ${attachmentPath(name)}\n`).join("");
  return text.endsWith(block) ? text.slice(0, -block.length) : text;
}

// Keep the friendly name when history takes over from an optimistic web row.
// The original server name is still used for downloads.
export function attachmentDisplayName(file: string, ref?: string) {
  const prefix = ref && uploadPrefix(ref);
  if (!prefix || !file.startsWith(prefix)) return file;
  return numberedName.exec(file.slice(prefix.length))?.[1] ?? file;
}
