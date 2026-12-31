import { createContext, lazy, useContext, useEffect, useRef, useState, useSyncExternalStore, type ComponentType } from "react";
import type { ConversationOutbox } from "./features/conversationHistory/outbox";
import type { VoiceController } from "./features/voice/voiceController";
import { Button } from "./ui/Button";
import { Notice } from "./ui/Notice";

type Recovery = {
  voice: Pick<VoiceController, "getSnapshot" | "subscribe">;
  outboxes: ReadonlyMap<string, ConversationOutbox>;
  hasDraft: () => boolean;
  blocked: boolean;
  reload: () => void;
};

export const SectionRecovery = createContext<Recovery | null>(null);

function hasUnsavedChanges(workspace: Recovery) {
  const voice = workspace.voice.getSnapshot();
  if (voice.hasDraft || voice.results.length || workspace.hasDraft()) return true;
  for (const outbox of workspace.outboxes.values()) {
    const { draft, draftAttachments, sends } = outbox.getSnapshot();
    if (draft || draftAttachments.length || sends.some(send => send.phase !== "admitted")) return true;
  }
  return false;
}

function voiceBusy(workspace: Recovery) {
  const { phase } = workspace.voice.getSnapshot();
  return phase === "permission" || phase === "recording" || phase === "transcribing";
}

function ReloadNotice({ workspace, storageKey }: { workspace: Recovery; storageKey: string }) {
  const busy = useSyncExternalStore(workspace.voice.subscribe, () => voiceBusy(workspace));
  const tried = useRef(false);
  useEffect(() => {
    // Never reload later just because a recording ended or a draft was sent.
    if (tried.current) return;
    tried.current = true;
    if (workspace.blocked || document.visibilityState !== "visible" || !navigator.onLine) return;
    if (voiceBusy(workspace) || hasUnsavedChanges(workspace)) return;
    try {
      if (sessionStorage.getItem(storageKey)) return;
      sessionStorage.setItem(storageKey, "1");
    } catch {
      // Without a durable loop guard, only allow an explicit reload.
      return;
    }
    workspace.reload();
  }, [workspace, storageKey]);

  function reload() {
    if (voiceBusy(workspace)) return;
    if (hasUnsavedChanges(workspace) && !window.confirm("Reload and discard unsaved changes?")) return;
    try { sessionStorage.setItem(storageKey, "1"); } catch { /* Explicit reload is still safe. */ }
    workspace.reload();
  }

  return <Notice action={<Button appearance="compact" variant="secondary" disabled={busy} onClick={reload}>Reload</Button>}>
    {busy ? "Finish voice input before reloading." : "Pandbox may have been updated. Reload the page to open this section."}
  </Notice>;
}

function SectionUnavailable({ storageKey, reachable, retry }: { storageKey: string; reachable: boolean; retry: () => void }) {
  const workspace = useContext(SectionRecovery);
  const offline = !navigator.onLine;
  if (offline || !reachable || !workspace) {
    return <Notice action={<Button appearance="compact" variant="secondary" onClick={retry}>Try again</Button>}>
      {offline ? "You’re offline. Reconnect and try again." : "Pandbox is unreachable. Try again in a moment."}
    </Notice>;
  }
  return <ReloadNotice workspace={workspace} storageKey={storageKey} />;
}

// Handle only the import rejection. Errors rendering the loaded component
// must still surface. A retry gets a fresh lazy component, even in this tab.
export function lazySection<Props extends object>(
  name: string,
  load: () => Promise<ComponentType<Props>>,
  Unavailable?: ComponentType<Props>,
) {
  const storageKey = `pandbox:section-reload:${name}`;
  type Attempt = { input: Props; retry: () => void };
  function attempt() {
    return lazy(async () => {
      try {
        const View = await load();
        try { sessionStorage.removeItem(storageKey); } catch { /* Storage is optional. */ }
        return { default: ({ input }: Attempt) => <View {...input} /> };
      } catch {
        // Optional content can keep its surrounding section usable without a page reload.
        if (Unavailable) {
          return { default: function Fallback({ input }: Attempt) {
            // Retry on the next mount, only after Suspense has committed this one.
            useEffect(() => { current = attempt(); }, []);
            return <Unavailable {...input} />;
          } };
        }
        // A disconnected network can still report navigator.onLine.
        const reachable = navigator.onLine && await fetch("/", { method: "HEAD", cache: "no-store", signal: AbortSignal.timeout(5000) })
          .then(response => response.ok, () => false);
        return { default: ({ retry }: Attempt) => <SectionUnavailable storageKey={storageKey} reachable={reachable} retry={retry} /> };
      }
    });
  }
  let current = attempt();
  return function Section(props: Props) {
    const [View, setView] = useState(() => current);
    function retry() {
      current = attempt();
      setView(current);
    }
    return <View input={props} retry={retry} />;
  };
}
