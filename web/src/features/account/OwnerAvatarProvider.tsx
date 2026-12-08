import { createContext, useCallback, useContext, useEffect, useState, type ReactNode } from "react";
import { api, type IntegrationIcon } from "../../api";
import { isAuthInterruption } from "../auth/authOutcome";
import { useAccess, useProtectedRead } from "../auth/useProtectedRead";

type Avatar = IntegrationIcon<"owner">;

const OwnerAvatarContext = createContext<{
  avatar?: Avatar;
  ready: boolean;
  error: string;
  load: () => void;
  reload: () => void;
  update: (avatar: Avatar) => void;
} | null>(null);

export function OwnerAvatarProvider({ children }: { children: ReactNode }) {
  const ready = useAccess().phase === "ready";
  const [avatar, update] = useState<Avatar>();
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(-1);
  const load = useCallback(() => setAttempt(current => Math.max(0, current)), []);
  useProtectedRead(() => {
    if (attempt < 0) return;
    const request = new AbortController();
    setError("");
    update(undefined);
    void api.ownerAvatar(request.signal).then(icon => {
      if (icon?.service !== "owner") throw new Error("Invalid owner avatar metadata");
      if (!request.signal.aborted) update(icon);
    }).catch(reason => {
      if (!request.signal.aborted && !isAuthInterruption(reason)) setError("Could not load the owner avatar.");
    });
    return () => request.abort();
  }, [attempt]);
  return <OwnerAvatarContext.Provider value={{
    avatar: ready ? avatar : undefined,
    ready,
    error,
    load,
    reload: () => setAttempt(current => current + 1),
    update,
  }}>{children}</OwnerAvatarContext.Provider>;
}

export function useOwnerAvatarSettings(enabled = true) {
  const context = useContext(OwnerAvatarContext);
  const load = context?.load;
  useEffect(() => {
    if (enabled) load?.();
  }, [enabled, load]);
  return context;
}

export function useOwnerAvatar(enabled = true): string | undefined {
  const settings = useOwnerAvatarSettings(enabled);
  return enabled ? settings?.avatar?.url || undefined : undefined;
}
