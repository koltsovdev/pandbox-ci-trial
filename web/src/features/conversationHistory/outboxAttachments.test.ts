import { afterEach, expect, it, vi } from "vitest";
import { api } from "../../api";
import { MAX_UPLOAD_BYTES } from "../../attachmentFiles";
import { APIError } from "../../httpError";
import { attachmentDisplayName, attachmentName, maxMessageAttachments, uploadName } from "./attachmentNames";
import { ConversationOutbox } from "./outbox";

afterEach(() => vi.restoreAllMocks());

const file = (name: string) => new File(["payload"], name);
const files = (count: number) => Array.from({ length: count }, (_, index) => file(`draft-${index}.txt`));
const apiError = (message: string) => new APIError({ status: 409, body: {}, message });

it.each([false, true])("restores a refused send with files only when there is room (full draft: %s)", async full => {
  const outbox = new ConversationOutbox("conversation", "sandbox");
  const sentFile = file("sent.txt");
  vi.spyOn(api, "uploadFile").mockImplementation(async (_sandbox, name) => ({ path: `/workspace/attachments/${name}` }));
  vi.spyOn(api, "sendConversationMessage").mockRejectedValue(apiError("Message refused."));
  outbox.edit("Refused message");
  outbox.attach([sentFile]);
  outbox.send();
  await vi.waitFor(() => expect(outbox.getSnapshot().sends[0]?.phase).toBe("refused"));
  const [send] = outbox.getSnapshot().sends;
  const [attachment] = send.attachments!;
  outbox.edit("Current draft");
  outbox.attach(files(full ? maxMessageAttachments : maxMessageAttachments - 1));

  const before = outbox.getSnapshot();
  outbox.restore(send.localKey);
  const after = outbox.getSnapshot();
  if (full) {
    expect(after).toEqual({ ...before, attachmentError: "Remove files from the draft before editing this message." });
  } else {
    expect(after.draft).toBe("Current draft\nRefused message");
    expect(after.sends).toEqual([]);
    expect(after.draftAttachments).toHaveLength(maxMessageAttachments);
    expect(after.draftAttachments.at(-1)).toEqual({ id: attachment.id, name: "sent.txt", size: sentFile.size, image: false });
    expect(outbox.draftFile(attachment.id)).toBe(sentFile);
  }
});

it("retains the first ten acceptable files and reports size and capacity rejections together", () => {
  const outbox = new ConversationOutbox("conversation", "sandbox");
  const acceptable = files(maxMessageAttachments + 1);
  outbox.attach([new File([new Uint8Array(MAX_UPLOAD_BYTES + 1)], "oversize.txt"), ...acceptable]);
  expect(outbox.getSnapshot().draftAttachments.map(item => item.name)).toEqual(acceptable.slice(0, maxMessageAttachments).map(item => item.name));
  expect(outbox.getSnapshot().attachmentError).toBe("Files must be 10 MiB or smaller. A message can include up to 10 files.");
});

it.each([
  [apiError("File cannot be uploaded to this session."), "File cannot be uploaded to this session."],
  [new TypeError("Network failure"), "A file could not be uploaded. Retry to send it."],
])("keeps upload errors retryable and displays the safe reason", async (reason, problem) => {
  const outbox = new ConversationOutbox("conversation", "sandbox");
  vi.spyOn(api, "uploadFile").mockRejectedValue(reason);
  const post = vi.spyOn(api, "sendConversationMessage").mockResolvedValue({ message: { id: "sent", state: "accepted" } });
  outbox.attach([file("message.txt")]);
  outbox.send();
  await vi.waitFor(() => expect(outbox.getSnapshot().sends[0]).toMatchObject({ phase: "refused", problem }));
  expect(post).not.toHaveBeenCalled();
});

it("normalizes filenames and truncates the UTF-8 name to the upload limit", () => {
  expect(attachmentName("  report\\2026/part\u0000one.txt  ")).toBe("report_2026_part_one.txt");
  expect(attachmentName(" .. ")).toBe("attachment");
  const ref = "12345678-1234-1234-1234-123456789abc";
  const name = attachmentName("a" + "界".repeat(100));
  const stored = uploadName(ref, maxMessageAttachments - 1, name);
  expect(name).toBe("a" + "界".repeat(70));
  expect(new TextEncoder().encode(stored)).toHaveLength(255);
  expect(attachmentDisplayName(stored, ref)).toBe(name);
  expect(attachmentName("界".repeat(100))).toBe("界".repeat(70));
  const outsideRange = uploadName(ref, maxMessageAttachments, name);
  expect(attachmentDisplayName(outsideRange, ref)).toBe(outsideRange);
});
