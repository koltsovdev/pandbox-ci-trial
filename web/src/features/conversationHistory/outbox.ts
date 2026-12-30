import { createContext, useContext } from "react";
import { api, type Session } from "../../api";
import { attachmentPath, MAX_UPLOAD_BYTES } from "../../attachmentFiles";
import { APIError } from "../../httpError";
import { newIdentity } from "../../identity";
import { SnapshotStore } from "../../snapshotStore";
import { binarySize } from "../../ui/formatNumber";
import { attachmentName, maxMessageAttachments, uploadName } from "./attachmentNames";
import type { HistoryEvent } from "./types";

// A send the server has not shown in the history yet.
// - queued: waits for the sends before it (admissions go one at a time, in
//   click order);
// - sending: its POST is out;
// - admitted: the 202 came back (one tick); the row waits for its event;
// - unconfirmed: the outcome of the POST is unknown (lost answer, timeout,
//   server error). It may be admitted already or later, so the sends after
//   it wait; Retry repeats the same request with the same key.
// - refused: the server refused it; Retry repeats it. Edit puts the text
//   back into the field, only when no attempt of it had an unknown outcome
//   (an earlier attempt could still be admitted under its key).
export type SendPhase = "queued" | "sending" | "admitted" | "unconfirmed" | "refused";

export type PendingSend = {
  // localKey is the row's render key, kept when the stored row takes over.
  localKey: string;
  key: string;
  ref: string;
  text: string;
  at: string;
  phase: SendPhase;
  onTextUsed?: () => void;
  attachments?: PendingAttachment[];
  messageID?: string;
  problem?: string;
  // uncertain: an attempt had an unknown outcome; a later refusal does not
  // prove the message was never admitted.
  uncertain?: boolean;
};

export type DraftAttachment = { id: string; name: string; size: number; image: boolean };
export type PendingAttachment = DraftAttachment & {
  file: string;
  state: "waiting" | "uploading" | "uploaded" | "failed";
};

export function sendAvailability(sandbox: Session) {
  const failed = sandbox.status === "failed" || sandbox.provisioning?.state === "failed";
  const filesAvailable = !sandbox.deletion_phase && ["ready", "running"].includes(sandbox.status);
  return { failed, filesAvailable, blocked: failed || Boolean(sandbox.deletion_phase) };
}

const available = { failed: false, blocked: false, filesAvailable: true };
export const SendAvailability = createContext(available);

function sendProblem(state: typeof available, attachments?: readonly DraftAttachment[]) {
  if (state.failed) return "Sandbox creation failed.";
  if (state.blocked) return "The sandbox is being deleted.";
  if (!state.filesAvailable && attachments?.length) return "You can send files once the sandbox is ready.";
}

export function useSendAvailability(attachments?: readonly DraftAttachment[]) {
  const state = useContext(SendAvailability);
  const problem = sendProblem(state, attachments);
  return { canSend: !problem, waitingForFiles: !state.blocked && problem };
}

type Outbox = {
  draft: string;
  draftAttachments: readonly DraftAttachment[];
  attachmentError?: string;
  sends: PendingSend[];
  // aliases: the render key of a stored message that replaced a pending row.
  aliases: ReadonlyMap<string, string>;
};

const sendTimeoutMs = 15_000;
const uploadTimeoutMs = 60_000;
// Kept aliases: enough for the rows a feed shows near its end.
const aliasLimit = 200;

export class ConversationOutbox extends SnapshotStore<Outbox> {
  private posting = false;
  availability = available;
  private readonly files = new Map<string, File>();
  private revision = 0;

  constructor(private readonly id: string, readonly sandbox: string) {
    super({ draft: "", draftAttachments: [], sends: [], aliases: new Map() });
  }

  get draftRevision() {
    return this.revision;
  }

  protected override update(patch: Partial<Outbox>) {
    // Track content edits even when a later edit restores the original draft.
    const { draft, draftAttachments } = this.getSnapshot();
    const files = patch.draftAttachments;
    if ((patch.draft !== undefined && patch.draft !== draft) ||
        (files && (files.length !== draftAttachments.length ||
          files.some((file, index) => file.id !== draftAttachments[index].id)))) this.revision++;
    super.update(patch);
  }

  edit(draft: string) {
    this.update({ draft });
  }

  attach(files: readonly File[]) {
    if (!files.length) return;
    const current = this.getSnapshot().draftAttachments;
    const withinSize = files.filter(file => file.size <= MAX_UPLOAD_BYTES);
    const capacity = maxMessageAttachments - current.length;
    const additions = withinSize.slice(0, capacity).map(file => {
      const id = newIdentity();
      this.files.set(id, file);
      return { id, name: attachmentName(file.name), size: file.size, image: file.type.startsWith("image/") };
    });
    const errors = [];
    if (withinSize.length < files.length) errors.push(`Files must be ${binarySize(MAX_UPLOAD_BYTES)} or smaller.`);
    if (withinSize.length > capacity) errors.push(`A message can include up to ${maxMessageAttachments} files.`);
    this.update({ draftAttachments: [...current, ...additions], attachmentError: errors.join(" ") || undefined });
  }

  removeAttachment(id: string) {
    const draftAttachments = this.getSnapshot().draftAttachments;
    if (!draftAttachments.some(attachment => attachment.id === id)) return;
    this.files.delete(id);
    this.update({ draftAttachments: draftAttachments.filter(attachment => attachment.id !== id), attachmentError: undefined });
  }

  draftFile(id: string) {
    return this.files.get(id);
  }

  // Freeze the text and file identities in the same row and clear the field.
  send(onTextUsed?: () => void) {
    const { draft, draftAttachments, sends } = this.getSnapshot();
    if (!draft.trim() && !draftAttachments.length) return;
    const ref = newIdentity();
    const attachments = draftAttachments.map((attachment, index): PendingAttachment => ({
      ...attachment, file: uploadName(ref, index, attachment.name), state: "waiting",
    }));
    const send: PendingSend = {
      localKey: `${this.id}:local:${ref}`, key: newIdentity(), ref, text: draft,
      at: new Date().toISOString(), phase: "queued",
      ...(attachments.length ? { attachments } : {}),
      ...(onTextUsed ? { onTextUsed } : {}),
    };
    this.update({ draft: "", draftAttachments: [], attachmentError: undefined, sends: [...sends, send] });
    void this.pump();
  }

  retry(localKey: string) {
    const send = this.find(localKey);
    if (!send || (send.phase !== "unconfirmed" && send.phase !== "refused")) return;
    const attachments = send.attachments?.map(attachment =>
      attachment.state === "failed" ? { ...attachment, state: "waiting" as const } : attachment);
    this.change(localKey, { phase: "queued", problem: undefined, attachments });
    void this.pump();
  }

  // Restore both parts of a refused draft without replacing current work.
  restore(localKey: string) {
    const send = this.find(localKey);
    if (!send || send.phase !== "refused" || send.uncertain) return;
    const { draft, draftAttachments, sends } = this.getSnapshot();
    const restored = send.attachments?.map(({ id, name, size, image }) => ({ id, name, size, image })) ?? [];
    if (draftAttachments.length + restored.length > maxMessageAttachments) {
      this.update({ attachmentError: "Remove files from the draft before editing this message." });
      return;
    }
    this.update({
      draft: send.text ? (draft.trim() ? `${draft}\n${send.text}` : send.text) : draft,
      draftAttachments: [...draftAttachments, ...restored],
      attachmentError: undefined,
      sends: sends.filter(item => item.localKey !== localKey),
    });
    send.onTextUsed?.();
  }

  // reconcile hands pending rows over to their stored user.input events,
  // matched by the client's reference or by the message ID of the 202,
  // whichever arrives first. History is authoritative: a later answer or
  // failure of that POST changes nothing.
  reconcile(events: readonly HistoryEvent[]) {
    const { sends, aliases } = this.getSnapshot();
    if (!sends.length) return;
    const { waiting: remaining, aliases: next } = matchPendingSends(sends, events, aliases);
    if (remaining.length === sends.length) return;
    const pending = new Set(remaining);
    for (const send of sends) {
      if (!pending.has(send)) {
        this.releaseFiles(send);
        if (send.phase !== "admitted") send.onTextUsed?.();
      }
    }
    while (next.size > aliasLimit) next.delete(next.keys().next().value!);
    this.update({ sends: remaining, aliases: next });
    void this.pump();
  }

  private find(localKey: string) {
    return this.getSnapshot().sends.find(send => send.localKey === localKey);
  }

  private change(localKey: string, patch: Partial<PendingSend>) {
    const sends = this.getSnapshot().sends;
    if (!sends.some(send => send.localKey === localKey)) return false;
    this.update({ sends: sends.map(send => send.localKey === localKey ? { ...send, ...patch } : send) });
    return true;
  }

  private releaseFiles(send: PendingSend) {
    send.attachments?.forEach(attachment => this.files.delete(attachment.id));
  }

  private changeAttachment(send: PendingSend, id: string, state: PendingAttachment["state"]) {
    const attachments = this.find(send.localKey)?.attachments;
    if (attachments) this.change(send.localKey, {
      attachments: attachments.map(attachment => attachment.id === id ? { ...attachment, state } : attachment),
    });
  }

  private async uploadAttachments(send: PendingSend) {
    for (const attachment of send.attachments ?? []) {
      if (attachment.state === "uploaded") continue;
      const problem = sendProblem(this.availability, send.attachments);
      if (problem) return problem;
      const file = this.files.get(attachment.id);
      if (!file) throw new Error("Attachment is no longer available");
      this.changeAttachment(send, attachment.id, "uploading");
      try {
        const response = await api.uploadFile(this.sandbox, attachment.file, file, AbortSignal.timeout(uploadTimeoutMs));
        if (response.path !== attachmentPath(attachment.file)) throw new Error("Unexpected attachment location");
        this.changeAttachment(send, attachment.id, "uploaded");
      } catch (reason) {
        this.changeAttachment(send, attachment.id, "failed");
        return reason instanceof APIError && reason.message ? reason.message : "A file could not be uploaded. Retry to send it.";
      }
    }
  }

  // pump posts the first send that waits, one POST at a time. An unconfirmed
  // send holds the ones after it until it is resolved.
  private async pump() {
    if (this.posting) return;
    const head = this.getSnapshot().sends.find(send => send.phase !== "admitted" && send.phase !== "refused");
    if (!head || head.phase !== "queued") return;
    this.posting = true;
    this.change(head.localKey, { phase: "sending" });
    let patch: Partial<PendingSend>;
    try {
      const uploadProblem = head.attachments && await this.uploadAttachments(head);
      const problem = sendProblem(this.availability, head.attachments) || uploadProblem;
      if (problem) {
        patch = { phase: "refused", problem };
      } else if (this.find(head.localKey)) {
        const attachments = head.attachments?.map(({ file }) => ({ file }));
        const response = await api.sendConversationMessage(
          this.id, head.text, head.key, head.ref, AbortSignal.timeout(sendTimeoutMs), ...(attachments ? [attachments] : []),
        );
        const messageID = response?.message?.id;
        if (messageID) this.releaseFiles(head);
        patch = messageID ? { phase: "admitted", messageID } : unconfirmed;
      } else {
        patch = {};
      }
    } catch (reason) {
      patch = refusal(reason) ?? unconfirmed;
    } finally {
      this.posting = false;
    }
    // A row the history took over meanwhile is gone: nothing to change.
    if (this.change(head.localKey, patch) && patch.phase === "admitted") head.onTextUsed?.();
    void this.pump();
  }
}

const unconfirmed: Partial<PendingSend> = { phase: "unconfirmed", problem: "Not confirmed. It may still arrive.", uncertain: true };

// refusal: the server answered that it did not take the message. Capacity
// (429) is a refusal too: nothing was admitted, a retry may be. Anything
// else (a lost answer, a timeout, 408, 5xx, a sign-in or permission answer
// that never reached the conversation) leaves the outcome unknown.
function refusal(reason: unknown): Partial<PendingSend> | undefined {
  if (!(reason instanceof APIError) || reason.status < 400 || reason.status >= 500 ||
    [401, 403, 408].includes(reason.status)) return undefined;
  return { phase: "refused", problem: reason.message || "Not sent." };
}

// matchPendingSends pairs pending sends with their stored user.input events:
// by the client's reference, or by the message ID of the 202. A matched send
// becomes an alias (the stored message keeps the send's render key); the
// rest still wait. The text is never compared.
export function matchPendingSends(sends: readonly PendingSend[], events: readonly HistoryEvent[], aliases: ReadonlyMap<string, string>) {
  const byRef = new Map<string, string>();
  const stored = new Set<string>();
  for (const event of events) {
    if (event.type !== "user.input") continue;
    const messageID = typeof event.data?.message_id === "string" ? event.data.message_id : undefined;
    if (!messageID) continue;
    stored.add(messageID);
    if (typeof event.data?.client_ref === "string") byRef.set(event.data.client_ref, messageID);
  }
  const matched = new Map(aliases);
  const waiting = sends.filter(send => {
    const messageID = byRef.get(send.ref) ?? (send.messageID && stored.has(send.messageID) ? send.messageID : undefined);
    if (!messageID || matched.has(messageID)) return true;
    matched.set(messageID, send.localKey);
    return false;
  });
  return { waiting, aliases: matched };
}

export function outboxFor(outboxes: Map<string, ConversationOutbox>, id: string, sandbox: string) {
  let outbox = outboxes.get(id);
  if (!outbox) {
    outbox = new ConversationOutbox(id, sandbox);
    outboxes.set(id, outbox);
  }
  return outbox;
}
