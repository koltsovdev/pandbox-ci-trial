import { useCallback, useEffect, useEffectEvent, useMemo, useRef } from "react";
import { api, APIError, type QuestionList, type Session } from "../../api";
import type { WorkspaceProjection } from "../../workspaceStream";
import { isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

export type QuestionSignals = Pick<WorkspaceProjection, "conversationListVersions" | "snapshotGeneration">;

// A stream burst asks for one more read, never a restart of the current one.
// Only a completed write makes an already running read unsafe to publish.
export function useQuestionReads(sessions: readonly Session[], workspace: QuestionSignals | undefined,
  receive: (list: QuestionList) => void, fail: () => void) {
  const publish = useEffectEvent(receive);
  const failed = useEffectEvent(fail);
  const revision = useRef(0);
  const request = useRef<() => void>(undefined);
  const reload = useCallback(() => { request.current?.(); }, []);
  const invalidate = useCallback(() => { revision.current++; }, []);
  const changes = useMemo(() => sessions.flatMap(session => session.open_questions?.length
    ? [`${session.id}:${session.open_questions.join()}`] : []).sort().join("|"), [sessions]);

  useEffect(reload, [changes, workspace?.conversationListVersions, workspace?.snapshotGeneration, reload]);

  useProtectedRead(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let reading = false;
    let again = false;
    async function read() {
      if (reading) {
        again = true;
        return;
      }
      reading = true;
      do {
        again = false;
        const started = revision.current;
        try {
          const list = await api.questions(signal);
          if (!signal.aborted && started === revision.current) publish(list);
        } catch (reason) {
          if (signal.aborted || isAuthInterruption(reason)) break;
          if (started !== revision.current) continue;
          if (reason instanceof APIError && reason.status === 404) publish({ open: [], closed: [] });
          else failed();
        } finally {
          // A discarded read may also have been the only signal for another card.
          if (started !== revision.current) again = true;
        }
      } while (again && !signal.aborted);
      reading = false;
    }
    request.current = read;
    void read();
    window.addEventListener("focus", reload);
    return () => {
      request.current = undefined;
      controller.abort();
      window.removeEventListener("focus", reload);
    };
  }, [reload]);

  return { reload, invalidate };
}
