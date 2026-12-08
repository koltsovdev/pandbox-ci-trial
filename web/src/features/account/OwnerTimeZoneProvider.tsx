import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { api, type TimeZoneSettings } from "../../api";
import { DateTimeProvider, formatTimeZoneOffset } from "../../ui/DateTime";
import { isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

type ZoneState = {
  status: "loading" | "ready" | "unavailable";
  confirmed: TimeZoneSettings | null;
  refreshFailed?: boolean;
};

const OwnerTimeZoneContext = createContext<(ZoneState & {
  reload: () => void;
  save: (timeZone: string, revision: number) => Promise<TimeZoneSettings>;
}) | null>(null);

function validated(settings: TimeZoneSettings): TimeZoneSettings {
  if (typeof settings?.time_zone !== "string" || !settings.time_zone
    || !Number.isSafeInteger(settings.revision) || settings.revision < 0) {
    throw new Error("Time zone settings response is invalid");
  }
  return settings;
}

export function OwnerTimeZoneProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<ZoneState>({ status: "loading", confirmed: null });
  const [{ attempt, fromFocus }, setRead] = useState({ attempt: 0, fromFocus: false });
  const loadedAttempt = useRef<number | undefined>(undefined);
  const requestRead = useCallback((fromFocus: boolean) =>
    setRead(current => ({ attempt: current.attempt + 1, fromFocus })), []);
  const reload = useCallback(() => requestRead(false), [requestRead]);
  const apply = (confirmed: TimeZoneSettings) => setState(current => ({
    status: "ready",
    confirmed: current.confirmed && current.confirmed.revision > confirmed.revision ? current.confirmed : confirmed,
  }));
  useProtectedRead(() => {
    if (loadedAttempt.current === attempt) return;
    const controller = new AbortController();
    const confirmedRevision = state.confirmed?.revision;
    const background = fromFocus && state.status === "ready" && confirmedRevision !== undefined;
    if (!background) {
      setState(current => ({ ...current, status: "loading", refreshFailed: undefined }));
    }
    api.timeZoneSettings(controller.signal).then(validated).then(confirmed => {
      if (controller.signal.aborted) return;
      loadedAttempt.current = attempt;
      apply(confirmed);
    }).catch(error => {
      if (controller.signal.aborted || isAuthInterruption(error)) return;
      if (background) {
        setState(current => current.confirmed?.revision === confirmedRevision
          ? { ...current, refreshFailed: true }
          : current);
      } else {
        setState(current => ({ ...current, status: "unavailable" }));
      }
    });
    return () => controller.abort();
  }, [attempt]);

  useEffect(() => {
    // A focus can arrive before an in-flight read reports its failure.
    const refresh = () => requestRead(true);
    window.addEventListener("focus", refresh);
    return () => window.removeEventListener("focus", refresh);
  }, [requestRead]);

  const save = async (timeZone: string, revision: number) => {
    const confirmed = validated(await api.saveTimeZoneSettings(revision, timeZone));
    apply(confirmed);
    return confirmed;
  };
  const savedZone = state.confirmed?.time_zone ?? null;
  const displayZone = savedZone && formatTimeZoneOffset(savedZone) === null ? "UTC" : savedZone;
  return (
    <OwnerTimeZoneContext.Provider value={{ ...state, reload, save }}>
      <DateTimeProvider timeZone={displayZone}>{children}</DateTimeProvider>
    </OwnerTimeZoneContext.Provider>
  );
}

export function useOwnerTimeZone() {
  const context = useContext(OwnerTimeZoneContext);
  if (!context) throw new Error("OwnerTimeZoneProvider is required");
  return context;
}
