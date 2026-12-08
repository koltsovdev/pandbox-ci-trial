import { createContext, useContext, useRef, useState, type ReactNode } from "react";
import { api, type ReleaseUpdateSettings } from "../../api";
import { accessSnapshot } from "../auth/authContext";
import { isAuthInterruption, resourceError } from "../auth/authOutcome";
import { useAccess, useProtectedRead } from "../auth/useProtectedRead";

const refreshInterval = 60_000;
const requestTimeout = 10_000;

type ReleaseUpdatesState = {
  settings?: ReleaseUpdateSettings;
  busy: boolean;
  error: string;
  setEnabled: (enabled: boolean) => void;
};

const ReleaseUpdatesContext = createContext<ReleaseUpdatesState>({ busy: false, error: "", setEnabled: () => {} });

export function useReleaseUpdates() { return useContext(ReleaseUpdatesContext); }

function valid(settings: ReleaseUpdateSettings) {
  return typeof settings?.supported === "boolean" && typeof settings.enabled === "boolean" &&
    Number.isSafeInteger(settings.revision) && settings.revision >= 0;
}

export function ReleaseUpdatesProvider({ children }: { children: ReactNode }) {
  const [settings, setSettings] = useState<ReleaseUpdateSettings>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const read = useRef<AbortController>(null);
  const writer = useRef<AbortController>(null);
  const refresh = useRef<() => void>(undefined);
  const ready = useAccess().phase === "ready";

  useProtectedRead(() => {
    let timer: number | undefined;
    let active = true;
    const poll = async () => {
      if (!active || read.current || writer.current) return;
      window.clearTimeout(timer);
      const controller = new AbortController();
      read.current = controller;
      try {
        const next = await api.releaseUpdateSettings(AbortSignal.any([controller.signal, AbortSignal.timeout(requestTimeout)]));
        if (!controller.signal.aborted) {
          setSettings(valid(next) ? next : undefined);
        }
      } catch {
        if (!controller.signal.aborted) setSettings(undefined);
      } finally {
        if (read.current === controller) {
          read.current = null;
          if (active && !writer.current) timer = window.setTimeout(() => void poll(), refreshInterval);
        }
      }
    };
    const onFocus = () => { void poll(); };
    refresh.current = onFocus;
    onFocus();
    window.addEventListener("focus", onFocus);
    return () => {
      active = false;
      refresh.current = undefined;
      window.clearTimeout(timer);
      window.removeEventListener("focus", onFocus);
      read.current?.abort();
      read.current = null;
      writer.current?.abort();
      writer.current = null;
      setSettings(undefined);
      setBusy(false);
      setError("");
    };
  }, []);

  async function save(enabled: boolean) {
    if (!settings?.supported || writer.current || accessSnapshot().phase !== "ready") return;
    const controller = new AbortController();
    writer.current = controller;
    read.current?.abort();
    read.current = null;
    setBusy(true);
    setError("");
    try {
      const saved = await api.saveReleaseUpdateSettings(settings.revision, enabled,
        AbortSignal.any([controller.signal, AbortSignal.timeout(requestTimeout)]));
      if (!controller.signal.aborted) setSettings(valid(saved) ? saved : undefined);
    } catch (reason) {
      if (!controller.signal.aborted && !isAuthInterruption(reason)) {
        setError(resourceError(reason, "Update check settings could not be saved."));
      }
    } finally {
      if (writer.current === controller) {
        writer.current = null;
        setBusy(false);
        refresh.current?.();
      }
    }
  }

  return <ReleaseUpdatesContext.Provider value={{ settings: ready ? settings : undefined, busy, error, setEnabled: enabled => void save(enabled) }}>
    {children}
  </ReleaseUpdatesContext.Provider>;
}
