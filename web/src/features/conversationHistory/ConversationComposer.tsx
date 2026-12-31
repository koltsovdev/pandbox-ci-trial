import { useCallback, useLayoutEffect, useRef, useSyncExternalStore } from "react";
import type { VoiceController, VoiceResult } from "../voice/voiceController";
import { voiceAvailability } from "../voice/voiceSupport";
import { ComposerField } from "./ComposerField";
import { useSendAvailability, type ConversationOutbox } from "./outbox";

type Props = {
  id: string;
  outbox: ConversationOutbox;
  // ready: the feed can show the pending row a send makes.
  ready: boolean;
  voice?: { controller: VoiceController; openai: boolean; openIntegrations?: () => void };
};

// The field never waits for the server: Send moves the text into a pending
// row of the feed (outbox.ts) and the field is free at once.
export function ConversationComposer({ id, outbox, ready, voice }: Props) {
  const { draft, draftAttachments, attachmentError } = useSyncExternalStore(outbox.subscribe, outbox.getSnapshot);
  const { canSend, waitingForFiles } = useSendAvailability(draftAttachments);
  const acceptsSend = useRef(false);
  const acceptsInput = useRef(false);
  useLayoutEffect(() => {
    acceptsInput.current = ready;
    acceptsSend.current = canSend;
    return () => { acceptsInput.current = false; };
  }, [ready, canSend]);
  const paste = useCallback((transcript: string) => {
    if (!acceptsInput.current) return false;
    const current = outbox.getSnapshot().draft;
    outbox.edit(current ? current + "\n" + transcript : transcript);
    return true;
  }, [outbox]);
  const captureSend = useCallback(() => {
    const revision = outbox.draftRevision;
    return (transcript: string, onTextUsed: () => void) => {
      if (!acceptsSend.current || revision !== outbox.draftRevision || !paste(transcript)) return false;
      outbox.send(onTextUsed);
      return true;
    };
  }, [outbox, paste]);
  const pinSend = canSend ? captureSend : undefined;
  const voiceTarget = `conversation:${id}`;
  const canInsert = (result: VoiceResult) =>
    ready && result.conversation === true && result.terminalId === voiceTarget && result.resource === id;

  return <ComposerField value={draft} onChange={text => outbox.edit(text)} onSend={() => outbox.send()}
    canSend={ready && canSend && Boolean(draft.trim() || draftAttachments.length)} label="Message" placeholder="Write a message"
    attachments={{ selected: draftAttachments, add: files => outbox.attach(files),
      remove: id => outbox.removeAttachment(id), file: id => outbox.draftFile(id) }}
    status={(attachmentError || waitingForFiles) && <small className="composer-attachment-status" role={attachmentError ? "alert" : "status"}>
      {attachmentError || waitingForFiles}
    </small>}
    voice={voice && {
      controller: voice.controller,
      availability: voiceAvailability(voice.openai),
      openIntegrations: voice.openIntegrations,
      capture: () => ready ? { terminalId: voiceTarget, resource: id, conversation: true, paste, pinSend, holdFocus: () => () => {} } : null,
      pinSend,
      canInsert,
      insert: result => transcript => canInsert(result) && paste(transcript),
    }} />;
}
