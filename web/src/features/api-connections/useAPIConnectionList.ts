import { useState } from "react";
import { api, type APIConnection } from "../../api";
import { resourceError } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

type ConnectionList = {
  phase: "loading" | "ready" | "failed";
  connections: APIConnection[];
  error: string;
};

export function useAPIConnectionList(enabled = true) {
  const [list, setList] = useState<ConnectionList>({ phase: "loading", connections: [], error: "" });
  const [reloadVersion, setReloadVersion] = useState(0);
  useProtectedRead(() => {
    if (!enabled) return;
    const controller = new AbortController();
    setList({ phase: "loading", connections: [], error: "" });
    void api.apiConnections(controller.signal).then(result => {
      if (!controller.signal.aborted) setList({ phase: "ready", connections: result.api_connections, error: "" });
    }).catch(reason => {
      if (!controller.signal.aborted) setList({ phase: "failed", connections: [], error: resourceError(reason) });
    });
    return () => controller.abort();
  }, [reloadVersion, enabled]);
  return { ...list, reload: () => setReloadVersion(current => current + 1) };
}
