import { VisuallyHidden } from "@mantine/core";
import { useLayoutEffect, useRef, type ReactNode, type Ref } from "react";
import { PaperclipIcon, SendIcon } from "../../WorkspaceIcons";
import { filesFromTransfer } from "../../attachmentFiles";
import { Button } from "../../ui/Button";
import { TextArea } from "../../ui/Input";
import { Tooltip } from "../../ui/Tooltip";
import { ComposerAttachments, type ComposerAttachmentControls } from "./ComposerAttachments";
import { useComposerVoice, type ComposerVoiceControls } from "./ComposerVoice";
import "./ComposerField.css";

export type ComposerFieldProps = {
  value: string;
  onChange: (text: string) => void;
  onSend: () => void;
  canSend: boolean;
  label: string;
  placeholder?: string;
  inputRef?: Ref<HTMLTextAreaElement>;
  attachments?: ComposerAttachmentControls;
  voice?: ComposerVoiceControls;
  status?: ReactNode;
};

export function ComposerField({ value, onChange, onSend, canSend, label, placeholder, inputRef, attachments, voice, status }: ComposerFieldProps) {
  const picker = useRef<HTMLInputElement>(null);
  const form = useRef<HTMLFormElement>(null);
  const wasRecording = useRef(false);
  const focusInput = () => form.current?.querySelector("textarea")?.focus();
  const recording = useComposerVoice(voice, focusInput);
  useLayoutEffect(() => {
    if (recording.active && (!wasRecording.current || !form.current?.contains(document.activeElement))) {
      recording.cancelButton.current?.focus();
    } else if (!recording.active && wasRecording.current) {
      focusInput();
    }
    wasRecording.current = recording.active;
  }, [recording.active, recording.phase, recording.cancelButton]);

  const mac = navigator.platform.startsWith("Mac");
  return <form className="conversation-composer" ref={form} onSubmit={event => {
    event.preventDefault();
    if (!canSend || recording.active) return;
    focusInput();
    onSend();
  }} onKeyDown={event => {
    const modifier = mac ? event.metaKey && !event.ctrlKey : event.ctrlKey && !event.metaKey;
    const uploadKey = /^\p{Script=Latin}$/u.test(event.key)
      ? event.key === "u" || event.key === "U" : event.code === "KeyU";
    if (!picker.current || event.defaultPrevented || !modifier || event.altKey || event.shiftKey ||
        !uploadKey || event.nativeEvent.isComposing || event.keyCode === 229 ||
        !event.currentTarget.contains(event.currentTarget.ownerDocument.activeElement)) return;
    event.preventDefault();
    if (!event.repeat) picker.current.click();
  }}>
    <div className="conversation-composer-field">
      {voice && <VisuallyHidden role="status" aria-atomic="true">{recording.announcement}</VisuallyHidden>}
      {attachments && <ComposerAttachments {...attachments} remove={id => {
        attachments.remove(id);
        if (recording.active) recording.cancelButton.current?.focus();
        else focusInput();
      }} />}
      {recording.active ? recording.field : <div className="conversation-composer-row">
        {attachments && <>
          <input type="file" ref={picker} multiple hidden onChange={event => {
            attachments.add(Array.from(event.currentTarget.files ?? []));
            event.currentTarget.value = "";
          }} />
          <Tooltip label="Attach files" shortcut={[mac ? "⌘" : "Ctrl", "U"]} variant="action">
            <Button appearance="icon" touchTarget aria-label="Attach files" aria-keyshortcuts={mac ? "Meta+U" : "Control+U"}
              onClick={() => picker.current?.click()}>
              <PaperclipIcon className="icon" aria-hidden="true" />
            </Button>
          </Tooltip>
        </>}
        <div className="conversation-composer-text">
          <TextArea autoGrow ref={inputRef} aria-label={label} placeholder={placeholder} enterKeyHint="send"
            autoCorrect="off" autoCapitalize="off" autoComplete="off" spellCheck={false}
            value={value} onChange={event => onChange(event.currentTarget.value)}
            onPaste={event => {
              if (!attachments) return;
              const { files } = filesFromTransfer(event.clipboardData);
              if (!files.length) return;
              if (!event.clipboardData.getData("text/plain")) event.preventDefault();
              attachments.add(files);
            }}
            onKeyDown={event => {
              if (event.key !== "Enter" || event.nativeEvent.isComposing || event.keyCode === 229) return;
              if (event.altKey) {
                // Chromium does not insert a newline for Alt+Enter in a textarea.
                event.preventDefault();
                const field = event.currentTarget;
                field.setRangeText("\n", field.selectionStart, field.selectionEnd, "end");
                onChange(field.value);
                return;
              }
              if (event.shiftKey) return;
              event.preventDefault();
              event.currentTarget.form?.requestSubmit();
            }} />
        </div>
        {recording.microphone}
        <Tooltip label="Send" shortcut={["Enter"]} variant="action">
          <Button type="submit" appearance="icon" touchTarget aria-label="Send" disabled={!canSend}>
            <SendIcon className="icon" aria-hidden="true" />
          </Button>
        </Tooltip>
      </div>}
    </div>
    {(status || recording.status || recording.recovery) && <div className="conversation-composer-actions">
      {(status || recording.status) && <div className="conversation-composer-notices">{status}{recording.status}</div>}
      {recording.recovery}
    </div>}
  </form>;
}
