import { createContext, useContext, useState, type ReactNode } from "react";
import { api, type IntegrationIcon, type IntegrationIconService } from "../../api";
import { useProtectedRead } from "../auth/useProtectedRead";

type Slots = Partial<Record<IntegrationIconService, IntegrationIcon>>;

const IntegrationIcons = createContext<{
  slots: Slots;
  error: string;
  reload: () => void;
  update: (icon: IntegrationIcon) => void;
} | null>(null);

export function IntegrationIconsProvider({ children }: { children: ReactNode }) {
  const [slots, setSlots] = useState<Slots>({});
  const [error, setError] = useState("");
  const [revision, setRevision] = useState(0);
  useProtectedRead(() => {
    const request = new AbortController();
    setError("");
    setSlots({});
    void api.integrationIcons(request.signal).then(icons => {
      if (!request.signal.aborted) {
        setSlots(Object.fromEntries(icons.map(icon => [icon.service, icon])));
      }
    }).catch(() => {
      if (!request.signal.aborted) setError("Could not load icon settings.");
    });
    return () => request.abort();
  }, [revision]);
  return <IntegrationIcons.Provider value={{
    slots,
    error,
    reload: () => setRevision(current => current + 1),
    update: icon => setSlots(current => ({ ...current, [icon.service]: icon })),
  }}>{children}</IntegrationIcons.Provider>;
}

export function useIntegrationIcons() { return useContext(IntegrationIcons); }
