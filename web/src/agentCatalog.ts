import { useEffect, useState } from "react";
import type { AgentKind } from "./agents";
import { api, type AgentCatalog } from "./api";

export function useAgentCatalog(enabled = true) {
  const [read, setRead] = useState<{ status: "loading" | "failed" | "ready"; catalog: AgentCatalog }>({ status: "loading", catalog: {} });
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    setRead({ status: "loading", catalog: {} });
    if (!enabled) return;
    const controller = new AbortController();
    api.agents(controller.signal).then(
      (response) => {
        if (!controller.signal.aborted) setRead(response?.agents
          ? { status: "ready", catalog: response.agents } : { status: "failed", catalog: {} });
      },
      () => { if (!controller.signal.aborted) setRead({ status: "failed", catalog: {} }); },
    );
    return () => controller.abort();
  }, [enabled, attempt]);
  return { ...read, retry: () => setAttempt(current => current + 1) };
}

/**
 * V1 owns model and effort names. A value the catalog does not list (a model
 * retired after the session started, or no catalog yet) is shown as is.
 */
export function selectionLabels(catalog: AgentCatalog, selection?: { kind: AgentKind; model: string; effort: string }) {
  const agent = selection ? catalog[selection.kind] : undefined;
  return {
    model: agent?.models?.find((model) => model.id === selection?.model)?.label ?? selection?.model ?? "",
    effort: agent?.efforts?.find((effort) => effort.id === selection?.effort)?.label ?? selection?.effort ?? "",
  };
}
