// The server sends every file as application/octet-stream, so the group comes
// from the name and, for images, from the first bytes of the content.
export type AttachmentKind = "image" | "text" | "page" | "file";

const imageExtensions = new Set(["png", "jpg", "jpeg", "gif", "webp"]);
// Pages run only inside the closed frame of AttachmentPage.
const pageExtensions = new Set(["html", "htm"]);
// Text is shown as text in a <pre>, never as markup. SVG is not here: it is
// downloaded only.
const textExtensions = new Set([
  "txt", "text", "log", "out", "err", "md", "markdown", "rst", "adoc",
  "json", "jsonl", "ndjson", "csv", "tsv", "yaml", "yml", "toml", "ini", "cfg", "conf", "properties", "env",
  "diff", "patch", "sql", "graphql", "proto",
  "go", "mod", "sum", "py", "rb", "rs", "java", "kt", "swift", "c", "h", "cc", "cpp", "hpp", "cs",
  "js", "mjs", "cjs", "jsx", "ts", "tsx", "css", "scss", "sh", "bash", "zsh", "ps1", "lua", "pl", "php", "r",
]);
const textNames = new Set(["dockerfile", "makefile", "license", "readme", "changelog", "procfile"]);

function extension(name: string) {
  const dot = name.lastIndexOf(".");
  return dot > 0 && dot < name.length - 1 ? name.slice(dot + 1).toLowerCase() : "";
}

export function attachmentKind(name: string): AttachmentKind {
  const type = extension(name);
  if (imageExtensions.has(type)) return "image";
  if (pageExtensions.has(type)) return "page";
  return textExtensions.has(type) || (!type && textNames.has(name.toLowerCase())) ? "text" : "file";
}

export function attachmentTypeLabel(name: string) {
  const type = extension(name);
  return type && type.length <= 8 ? type.toUpperCase() : "File";
}

function startsWith(bytes: Uint8Array, signature: readonly number[], offset = 0) {
  return signature.every((value, index) => bytes[offset + index] === value);
}

const ascii = (value: string) => [...value].map(char => char.charCodeAt(0));

// Only these raster formats reach an <img>. A file named .png whose bytes are
// SVG, HTML or anything else is not shown.
export function rasterImageType(bytes: Uint8Array): string | undefined {
  if (startsWith(bytes, [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])) return "image/png";
  if (startsWith(bytes, [0xff, 0xd8, 0xff])) return "image/jpeg";
  if (startsWith(bytes, ascii("GIF87a")) || startsWith(bytes, ascii("GIF89a"))) return "image/gif";
  if (startsWith(bytes, ascii("RIFF")) && startsWith(bytes, ascii("WEBP"), 8)) return "image/webp";
}

export const textPreviewBytes = 1024 * 1024;

// A NUL byte near the start means the file is not text, whatever its name.
export function looksBinary(bytes: Uint8Array) {
  return bytes.subarray(0, 8192).includes(0);
}

export type UploadState = "waiting" | "uploading" | "failed";

export type AttachmentFile = {
  key: string;
  name: string;
  size?: number;
  caption?: string;
  // Sent by the owner, not by an agent.
  own?: boolean;
  // Not uploaded yet from this browser: shown, not opened. "uploading" is in
  // progress; "waiting" and "failed" are not.
  upload?: UploadState;
  // The sandbox or the conversation can no longer serve it.
  unavailable?: boolean;
  fetch: (signal: AbortSignal) => Promise<Blob>;
};

export type Preview =
  | { state: "loading" }
  | { state: "image"; blob: Blob; url: string }
  | { state: "text"; blob: Blob; text: string; truncated: boolean }
  | { state: "page"; blob: Blob; html: string }
  // Loaded, but its bytes are not a raster image or not text.
  | { state: "none"; blob: Blob }
  // Fetched for a thumbnail but too large to keep: only its size is kept, and
  // the viewer fetches it again.
  | { state: "large"; size: number }
  | { state: "missing" }
  | { state: "failed" };
