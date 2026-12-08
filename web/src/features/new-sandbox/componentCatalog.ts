import { api, type CatalogRequest, type ComponentKind, type ComponentVersions } from "../../api";

function pause(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const finish = () => { window.clearTimeout(timer); signal.removeEventListener("abort", finish); resolve(); };
    const timer = window.setTimeout(finish, ms);
    signal.addEventListener("abort", finish, { once: true });
    if (signal.aborted) finish();
  });
}

// Observation has a time budget; exceeding it leaves durable work pending.
// Closing a picker cancels only these reads, never the worker operation.
async function observe(
  kind: ComponentKind, id: string, query: string, signal: AbortSignal,
  publish: (result: ComponentVersions) => void, command?: CatalogRequest,
): Promise<void> {
  const deadline = performance.now() + 30_000;
  let state = await api.componentVersions(kind, id, query, 1, signal);
  if (signal.aborted) return;
  publish(state);
  let ensuredGeneration: number | undefined;
  const request = async (intent: CatalogRequest) => {
    try {
      await api.refreshComponentVersions(kind, id, intent, signal);
    } catch (reason) {
      if (signal.aborted) return;
      // Resolve a lost response through the same durable identity.
      state = await api.componentVersions(kind, id, query, 1, signal);
      if (signal.aborted) return;
      publish(state);
      if (state.refresh.phase === "idle") throw reason;
    }
    state = await api.componentVersions(kind, id, query, 1, signal);
    if (!signal.aborted) publish(state);
  };
  if (command) await request(command);
  while (!signal.aborted && performance.now() < deadline) {
    // An Exact lookup may have owned the catalog when the picker opened. Its
    // completion does not fulfill general discovery. Ensure that goal once per
    // observed idle generation; never automatically Retry a failed discovery.
    if (!state.fresh && state.refresh.phase === "idle" &&
        ensuredGeneration !== state.refresh.generation) {
      ensuredGeneration = state.refresh.generation;
      await request({action: "ensure"});
      continue;
    }
    if (!["queued", "running", "retry_wait"].includes(state.refresh.phase)) return;
    const remaining = deadline - performance.now();
    await pause(Math.min(remaining, Math.max(500, Math.min(state.retry_after_ms, 5000))), signal);
    if (signal.aborted || performance.now() >= deadline) return;
    state = await api.componentVersions(kind, id, query, 1, signal);
    if (signal.aborted) return;
    publish(state);
  }
}

export function catalogNotice(result: ComponentVersions, query = ""): string {
  const hasSearch = query.trim().length > 0;
  if (result.refresh.phase === "failed") {
    const reason = result.refresh.failure?.message ?? (result.saved_release_count > 0
      ? "Versions could not be refreshed. Previously saved versions remain available."
      : "Versions could not be refreshed. No saved versions are available.");
    if (hasSearch && result.versions.length === 0 && result.saved_release_count > 0) {
      return result.complete && result.total_count === 0
        ? `No saved versions match this search. ${reason}`
        : `No matching versions appear in this page. ${reason}`;
    }
    return reason;
  }
  if (["queued", "running", "retry_wait"].includes(result.refresh.phase)) {
    if (hasSearch && result.versions.length === 0 && result.saved_release_count > 0) {
      return result.complete && result.total_count === 0
        ? "No saved versions match this search. Saved versions are available while the catalog refreshes."
        : "No matching versions appear in this page. Saved versions are available while the catalog refreshes.";
    }
    return result.saved_release_count > 0 ? "Saved versions are available while the catalog refreshes." : "Versions are being prepared. You can close this picker and return later.";
  }
  if (!result.complete) return "This version history is incomplete; a missing match does not confirm that the version is unavailable.";
  if (!result.fresh) return "Showing saved versions. Latest is being refreshed.";
  return "";
}

export async function observeComponentCatalog(kind:ComponentKind,id:string,query:string,parent:AbortSignal,publish:(result:ComponentVersions)=>void,command?:CatalogRequest):Promise<void> {
 const controller=new AbortController();
 const stop=()=>controller.abort();parent.addEventListener("abort",stop,{once:true});if(parent.aborted)stop();
 const timer=window.setTimeout(stop,30_000);
 try {await observe(kind,id,query,controller.signal,publish,command)}
 finally {window.clearTimeout(timer);parent.removeEventListener("abort",stop)}
}
