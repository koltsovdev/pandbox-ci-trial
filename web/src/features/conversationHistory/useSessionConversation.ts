import { useEffect, useRef, useState } from "react";
import { api } from "../../api";
import { useProtectedRead } from "../auth/useProtectedRead";
import type { ConversationSummary } from "./types";

type Resolution = {
  current: ConversationSummary | null;
  hasHistory: boolean;
  archiveAvailable: boolean;
};

export function useSessionConversation(sandbox: string, historyId: string | undefined, onHistoryAvailable?: (sandbox: string) => void,
  listVersion?: number, workspaceGeneration?: number) {
  const [view, setView] = useState<{ sandbox: string; historyId?: string; resolution?: Resolution; problem: boolean }>();
  const version = `${workspaceGeneration ?? 0}/${listVersion ?? 0}`;
  const currentVersion = useRef(version);
  currentVersion.current = version;
  const invalidate = useRef<(value: string) => void>(undefined);
  const matches = (value: typeof view) => value?.sandbox === sandbox && value.historyId === historyId;

  useProtectedRead(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    let failures = 0;
    let inFlight = false;
    let requested = currentVersion.current;

    async function read() {
      timer = undefined;
      inFlight = true;
      try {
        do {
          const attempt = requested;
          const reply = await api.sessionConversations(sandbox, controller.signal);
          if (controller.signal.aborted) return;
          // If a durable change arrived while this read was in flight, skip
          // the older projection and read once more at the newest version.
          if (attempt !== requested) continue;
          const resolution = {
            current: reply.current,
            hasHistory: Boolean(reply.current || reply.conversations.length),
            archiveAvailable: reply.conversations.some(item => item.id === historyId),
          };
          setView({ sandbox, historyId, resolution, problem: false });
          if (historyId === undefined ? resolution.hasHistory : resolution.archiveAvailable) onHistoryAvailable?.(sandbox);
          failures = 0;
          break;
        } while (!controller.signal.aborted);
      } catch {
        if (controller.signal.aborted) return;
        setView(previous => ({ sandbox, historyId, resolution: matches(previous) ? previous?.resolution : undefined, problem: true }));
        timer = window.setTimeout(() => void read(), 1000 * 2 ** Math.min(failures++, 3));
      } finally {
        inFlight = false;
      }
    }

    invalidate.current = value => {
      if (value === requested) return;
      requested = value;
      if (!inFlight && timer === undefined) void read();
    };
    void read();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
      invalidate.current = undefined;
    };
  }, [sandbox, historyId, onHistoryAvailable]);

  useEffect(() => { invalidate.current?.(version); }, [version]);

  return matches(view) ? view : undefined;
}
