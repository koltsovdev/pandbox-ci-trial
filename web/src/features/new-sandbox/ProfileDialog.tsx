import { useEffect, useRef, useState, type ComponentProps } from "react";
import { Button } from "../../ui/Button";
import { Dialog } from "../../ui/Dialog";
import { DialogActions } from "../../ui/DialogActions";
import { useAccess } from "../auth/useProtectedRead";
import { editorDirty, ProfileEditor, startEditor, type Editor } from "./ProfileEditor";
import "../profiles/profiles.css";

type ProfileDialogProps = Omit<ComponentProps<typeof ProfileEditor>, "editor" | "dialogActions" | "discardConfirmation" | "onPickerChange" | "onKeepProfileChange" | "onCreateBasedOn"> & {
  editor: Editor | null;
  error?: string;
  onClose: () => void;
  onClosed?: () => void;
  returnFocus?: boolean;
};

export function ProfileDialog({ editor, saving, error, onClose, onClosed, returnFocus, ...actions }: ProfileDialogProps) {
  const suspended = useAccess().phase !== "ready";
  const [lastEditor, setLastEditor] = useState(editor);
  // Retain the editor while the dialog fades out, including when a save closes it.
  if ((editor || suspended) && editor !== lastEditor) setLastEditor(editor);
  const displayedEditor = editor ?? lastEditor;
  const [discard, setDiscard] = useState(false);
  // What "Discard changes" goes on to do: close, or start a profile based on Default.
  const afterDiscard = useRef<(() => void) | null>(null);
  const closePicker = useRef<((restoreFocus?: boolean) => void) | null>(null);
  const keepProfile = useRef<(() => void) | null>(null);
  const cancelButton = useRef<HTMLButtonElement>(null);
  const keepEditing = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (discard && !suspended) keepEditing.current?.focus({ preventScroll: true });
  }, [discard, suspended]);

  const close = () => { setDiscard(false); onClose(); };
  const discardThen = (next: () => void) => {
    if (saving) return;
    closePicker.current?.(false);
    if (editor && editorDirty(editor)) {
      afterDiscard.current = next;
      setDiscard(true);
    } else next();
  };
  const cancel = () => discardThen(close);
  const createBasedOn = () => {
    const base = editor?.base && (actions.current?.id === editor.base.id ? actions.current : editor.base);
    if (base) discardThen(() => { setDiscard(false); actions.onChange(startEditor(base)); });
  };
  const keep = () => {
    setDiscard(false);
    requestAnimationFrame(() => cancelButton.current?.focus({ preventScroll: true }));
  };
  const finishClose = () => {
    if (editor) return;
    setDiscard(false);
    setLastEditor(null);
    onClosed?.();
  };
  const cancelCurrent = () => {
    if (saving) return;
    if (keepProfile.current) keepProfile.current();
    else if (discard) keep();
    else cancel();
  };
  return <Dialog opened={!!editor && !suspended} onCancel={cancelCurrent} busy={saving}
    keepMounted={!!displayedEditor} centered size="44rem"
    title={displayedEditor?.base ? displayedEditor.base.id === "default" ? displayedEditor.base.name : "Edit profile" : "Create profile"}
    withCloseButton={false}
    classNames={{ content: "profiles-dialog", inner: "profiles-dialog-frame", overlay: "profiles-dialog-scrim" }}
    onExitTransitionEnd={finishClose} returnFocus={returnFocus}
    hidden={suspended && !!displayedEditor} inert={(suspended && !!displayedEditor) || undefined}
    onKeyDown={event => {
      if (event.key !== "Escape") return;
      event.preventDefault();
      event.stopPropagation();
      if (saving) return;
      if (discard) keep();
      else if (closePicker.current) closePicker.current();
      else cancel();
    }}>
    {displayedEditor && <>
      {error && <p className="profiles-dialog-error" role="alert">{error}</p>}
      <ProfileEditor {...actions} key={displayedEditor.base ? `${displayedEditor.base.id}:${displayedEditor.base.revision}` : "create"}
        editor={displayedEditor} saving={saving} onPickerChange={handler => { closePicker.current = handler; }}
        onKeepProfileChange={handler => { keepProfile.current = handler; }} onCreateBasedOn={createBasedOn}
        dialogActions={<Button ref={cancelButton} appearance="editor" variant="link" disabled={saving} onClick={cancelCurrent}>Cancel</Button>}
        discardConfirmation={discard && <div className="design-discard">
          <p role="alert">Discard your profile changes?</p>
          <DialogActions align="start">
            <Button ref={keepEditing} appearance="editor" variant="link" onClick={cancelCurrent}>Keep editing</Button>
            <Button appearance="editor" variant="danger-link" onClick={() => afterDiscard.current?.()}>Discard changes</Button>
          </DialogActions>
        </div>} />
    </>}
  </Dialog>;
}
