import { createContext, useCallback, useContext, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api, APIError, type OwnerFeedSource, type OwnerView, type OwnerViewSettings } from "../../api";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";
import { messageFilterCategories } from "../conversationHistory/messageFilterCategories";

type SidebarEdit = Partial<Omit<OwnerView, "hidden_feed_sources">>;
type SourceEdits = Partial<Record<OwnerFeedSource, boolean>>;
type ViewEdit = { sidebar?: SidebarEdit; sources?: SourceEdits };
type ResolvedOwnerView = OwnerView & Required<Pick<OwnerView, "session_sort">>;

const sources: ReadonlySet<OwnerFeedSource> = new Set(messageFilterCategories.flatMap<OwnerFeedSource>(category => category.ownerSources));
const sessionSorts: ReadonlyArray<OwnerView["session_sort"]> = ["activity", "name"];
const sessionShows: ReadonlyArray<OwnerView["session_show"]> = ["all", "pairs", "solo"];
const cachePrefix = "pandbox-owner-view";
const requestTimeoutMs = 10_000;
const readRetryDelayMs = 250;
// Conflicts and uncertain writes each reread the saved view before retrying.
const maxSaveRecoveries = 3;
const unconfirmedMessage = "View changes could not be confirmed.";
const unavailableMessage = "View settings could not be loaded.";
const defaults: ResolvedOwnerView = {
  hidden_feed_sources: [], group_by_repository: true, session_sort: "activity", session_show: "all",
};

const OwnerViewContext = createContext({
  view: defaults, available: false, busy: false, error: "",
  refresh: (_revision?: number) => {},
  save: (_patch: SidebarEdit) => {}, setFeedSourcesHidden: (_sources: readonly OwnerFeedSource[], _hidden: boolean) => {},
});

function validView(view: OwnerView | undefined): view is OwnerView {
  return Boolean(view && typeof view.group_by_repository === "boolean" &&
    (view.session_sort === undefined || sessionSorts.includes(view.session_sort)) && sessionShows.includes(view.session_show) &&
    Array.isArray(view.hidden_feed_sources) && view.hidden_feed_sources.every(source => sources.has(source)) &&
    new Set(view.hidden_feed_sources).size === view.hidden_feed_sources.length);
}

function validated(settings: OwnerViewSettings) {
  if (!Number.isSafeInteger(settings?.revision) || settings.revision < 0 ||
    (settings.revision > 0 ? !validView(settings.view) : settings.view !== undefined)) {
    throw new Error("View settings response is invalid.");
  }
  return settings;
}

function withDefaults(view?: OwnerView): ResolvedOwnerView {
  return view ? { ...view, session_sort: view.session_sort ?? defaults.session_sort } : defaults;
}

function cachedView(key: string) {
  try {
    const cached = JSON.parse(window.localStorage.getItem(key) ?? "null");
    if (validView(cached)) return withDefaults(cached);
  } catch {
    // The owner settings read can still succeed with browser storage disabled.
  }
  return defaults;
}

function mergeEdits(earlier: ViewEdit | undefined, later: ViewEdit | undefined): ViewEdit {
  return {
    sidebar: { ...earlier?.sidebar, ...later?.sidebar },
    sources: { ...earlier?.sources, ...later?.sources },
  };
}

function applyEdit(view: ResolvedOwnerView, edit?: ViewEdit): ResolvedOwnerView {
  if (!edit) return view;
  return {
    ...view, ...edit.sidebar,
    hidden_feed_sources: [...sources].filter(source => edit.sources?.[source] ?? view.hidden_feed_sources.includes(source)),
  };
}

function sameView(a: OwnerView, b: OwnerView) {
  return a.group_by_repository === b.group_by_repository && a.session_sort === b.session_sort && a.session_show === b.session_show &&
    a.hidden_feed_sources.length === b.hidden_feed_sources.length &&
    a.hidden_feed_sources.every(source => b.hidden_feed_sources.includes(source));
}

function requestSignal(signal: AbortSignal) {
  return AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
}

function uncertainResult(reason: unknown) {
  return !isAuthInterruption(reason) && (!(reason instanceof APIError) || reason.status >= 500);
}

async function readViewWithRetry(signal: AbortSignal) {
  const read = async () => validated(await api.ownerViewSettings(requestSignal(signal)));
  try {
    return await read();
  } catch (reason) {
    if (signal.aborted || !uncertainResult(reason)) throw reason;
    await new Promise(resolve => window.setTimeout(resolve, readRetryDelayMs));
    signal.throwIfAborted();
    return read();
  }
}

export function OwnerViewProvider({ ownerID, children }: { ownerID: string; children: ReactNode }) {
  const cacheKey = `${cachePrefix}:${window.location.origin}:${ownerID}`;
  const [view, setView] = useState(() => cachedView(cacheKey));
  const [status, setStatus] = useState<"loading" | "ready" | "unavailable" | "unsupported">("loading");
  const [retry, setRetry] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const confirmed = useRef<OwnerViewSettings>(undefined);
  const initialReadFailed = useRef(false);
  const pending = useRef<ViewEdit>(undefined);
  const needsRead = useRef(false);
  const requiredRevision = useRef(0);
  const uncertainRevision = useRef<number>(undefined);
  const writer = useRef<AbortController>(null);

  const apply = (saved: OwnerViewSettings) => {
    confirmed.current = saved;
    if (uncertainRevision.current !== undefined && saved.revision > uncertainRevision.current) {
      uncertainRevision.current = undefined;
    }
    const persisted = withDefaults(saved.view);
    try { window.localStorage.setItem(cacheKey, JSON.stringify(persisted)); } catch { /* Storage is optional. */ }
    setView(applyEdit(persisted, pending.current));
    setStatus("ready");
  };

  useLayoutEffect(() => () => writer.current?.abort(), []);
  const settled = status === "ready" || status === "unsupported";
  useProtectedRead(() => {
    if (settled) {
      startFlush();
      return;
    }
    const controller = new AbortController();
    initialReadFailed.current = false;
    needsRead.current = false;
    void readViewWithRetry(controller.signal).then(saved => {
      if (!controller.signal.aborted) apply(saved);
    }).catch(reason => {
      if (controller.signal.aborted || isAuthInterruption(reason)) return;
      const unsupported = reason instanceof APIError && reason.status === 404;
      initialReadFailed.current = !unsupported;
      setStatus(unsupported ? "unsupported" : "unavailable");
    });
    return () => controller.abort();
  }, [settled, retry]);

  const reload = useCallback(() => {
    if (initialReadFailed.current) {
      initialReadFailed.current = false;
      setRetry(value => value + 1);
      return;
    }
    startFlush();
  }, [cacheKey]);

  useLayoutEffect(() => {
    window.addEventListener("focus", reload);
    return () => window.removeEventListener("focus", reload);
  }, [reload]);

  async function flush(controller: AbortController) {
    const { signal } = controller;
    try {
      let recoveries = 0;
      while (confirmed.current && !signal.aborted) {
        const current = confirmed.current;
        if (needsRead.current || requiredRevision.current > current.revision) {
          // Consume only requests known before this read. A snapshot or a
          // newer revision arriving during the read may require another.
          const minimum = Math.max(current.revision, requiredRevision.current);
          needsRead.current = false;
          const saved = await readViewWithRetry(signal);
          if (signal.aborted) return;
          if (saved.revision < minimum) throw new Error(unavailableMessage);
          apply(saved);
          continue;
        }
        const edit = pending.current;
        if (!edit) return;
        const persisted = withDefaults(current.view);
        const next = applyEdit(persisted, edit);
        // A late PUT can still land while its expected revision is current.
        // A matching view only settles the intent after that revision advances.
        if (uncertainRevision.current === undefined && sameView(persisted, next)) {
          pending.current = undefined;
          setView(persisted);
          return;
        }
        if (recoveries >= maxSaveRecoveries) throw new Error(unconfirmedMessage);
        pending.current = undefined;
        try {
          const saved = validated(await api.saveOwnerViewSettings(current.revision, next, requestSignal(signal)));
          if (!signal.aborted) apply(saved);
          recoveries = 0;
        } catch (reason) {
          if (signal.aborted) return;
          const uncertain = uncertainResult(reason);
          if (uncertain) uncertainRevision.current = Math.max(uncertainRevision.current ?? 0, current.revision);
          if (uncertain || (reason instanceof APIError && reason.status === 409)) {
            pending.current = mergeEdits(edit, pending.current);
            needsRead.current = true;
            recoveries++;
            continue;
          }
          if (uncertainRevision.current !== undefined) {
            pending.current = mergeEdits(edit, pending.current);
            needsRead.current = true;
            throw reason;
          }
          if (!isAuthInterruption(reason)) setError(resourceError(reason));
          setView(applyEdit(persisted, pending.current));
          recoveries = 0;
        }
      }
    } catch (reason) {
      needsRead.current = true;
      if (!signal.aborted && !isAuthInterruption(reason)) setError(pending.current ? unconfirmedMessage : unavailableMessage);
    } finally {
      writer.current = null;
      if (!signal.aborted) setBusy(false);
    }
  }

  function startFlush() {
    if (!confirmed.current || writer.current) return;
    if (!pending.current && !needsRead.current && requiredRevision.current <= confirmed.current.revision) return;
    const controller = new AbortController();
    writer.current = controller;
    setError("");
    setBusy(true);
    void flush(controller);
  }

  // Keep the workspace subscription stable. The queue and its confirmed
  // revision live in refs, so edits do not change the callback.
  const refresh = useCallback((revision?: number) => {
    if (revision === undefined) needsRead.current = true;
    else requiredRevision.current = Math.max(requiredRevision.current, revision);
    reload();
  }, [reload]);

  function schedule(edit: ViewEdit) {
    pending.current = mergeEdits(pending.current, edit);
    setView(current => applyEdit(current, edit));
    startFlush();
  }

  return <OwnerViewContext.Provider value={{
    view, available: status === "ready", busy, refresh,
    error: status === "unavailable" || status === "unsupported" ? unavailableMessage : error,
    save: sidebar => schedule({ sidebar }),
    setFeedSourcesHidden: (sources, hidden) => schedule({ sources: Object.fromEntries(sources.map(source => [source, hidden])) }),
  }}>{children}</OwnerViewContext.Provider>;
}

export function useOwnerView() {
  return useContext(OwnerViewContext);
}
