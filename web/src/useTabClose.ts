import { useCallback, useEffect, useRef, useState } from "react";
import { api, APIError, CloseState, type CloseAnswer, type TabCloseOperation, type TerminalResource } from "./api";

const closeBudgetMs = 30_000;
const maxCloseRequests = 6;

export function useTabClose(
  onTerminal: (terminal: TerminalResource) => void,
  onQuestion: (operation: TabCloseOperation) => void,
  onPending: () => void,
  onDeletion?: (sandboxID: string) => void,
) {
  const requests = useRef(new Map<string, AbortController>());
  useEffect(() => () => {
    for (const controller of requests.current.values()) controller.abort();
    requests.current.clear();
  }, []);

  return useCallback(async (terminal: TerminalResource, key: string, force: boolean) => {
    requests.current.get(terminal.id)?.abort();
    const controller = new AbortController();
    requests.current.set(terminal.id, controller);
    let expired = false;
    const deadline = setTimeout(() => {
      expired = true;
      controller.abort();
    }, closeBudgetMs);
    try {
      for (let attempt = 0; attempt < maxCloseRequests; attempt++) {
        if (controller.signal.aborted) return;
        const result = await api.closeTerminal(terminal.id, key, force, controller.signal);
        if (controller.signal.aborted) return;
        onTerminal(result.terminal);
        if (result.close.state !== CloseState.Closing) {
          if (result.close.state === CloseState.Question) onQuestion(result.close);
          else if (isDeletion(result.close)) onDeletion?.(result.close.session_id);
          return;
        }
        if (attempt + 1 < maxCloseRequests) {
          await closePollDelay(Math.min(1000 * 2 ** attempt, 8000), controller.signal);
        }
      }
      onPending();
    } catch (error) {
      if (!controller.signal.aborted) throw error;
    } finally {
      clearTimeout(deadline);
      if (requests.current.get(terminal.id) === controller) requests.current.delete(terminal.id);
      if (expired) onPending();
    }
  }, [onTerminal, onQuestion, onPending, onDeletion]);
}

function isDeletion({ state }: TabCloseOperation) {
  return state === CloseState.Deleting || state === CloseState.Deleted;
}

function closePollDelay(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const finish = () => {
      clearTimeout(timer);
      signal.removeEventListener("abort", finish);
      resolve();
    };
    const timer = setTimeout(finish, ms);
    signal.addEventListener("abort", finish, { once: true });
    if (signal.aborted) finish();
  });
}

export function useCloseQuestion(onConflict: () => void, onError: (reason: unknown) => void,
  onDeletion?: (sandboxID: string) => void) {
  const [question, setQuestion] = useState<TabCloseOperation | null>(null);
  const current = useRef<TabCloseOperation | null>(null);
  const showQuestion = useCallback((value: TabCloseOperation | null) => {
    current.current = value;
    setQuestion(value);
  }, []);
  const dismiss = useCallback(() => showQuestion(null), [showQuestion]);
  const complete = useCallback((operation: TabCloseOperation) => {
    if (current.current?.operation_id !== operation.operation_id) return false;
    showQuestion(null);
    return true;
  }, [showQuestion]);
  const answer = useCallback(async (value: CloseAnswer) => {
    if (!question) return;
    try {
      const result = await api.answerTabClose(question, value);
      if (result.close.state !== CloseState.Question) complete(question);
      if (isDeletion(result.close)) onDeletion?.(question.session_id);
    } catch (error) {
      if (error instanceof APIError && [404, 409].includes(error.status)) {
        if (complete(question)) onConflict();
      } else if (current.current?.operation_id !== question.operation_id) {
        onError(error);
      } else {
        throw error;
      }
    }
  }, [question, complete, onConflict, onError, onDeletion]);
  return { question, showQuestion, dismiss, answer };
}
