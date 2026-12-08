import { useMantineContext, type MantineColorSchemeManager } from "@mantine/core";
import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api, APIError, type OwnerTheme, type SandboxNameStyle, type ThemeSettings } from "../../api";
import { resourceError, isAuthInterruption } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

const themeStorageKey = "pandbox-account-theme";

function cachedAppearance(): Omit<ThemeSettings, "revision"> | null {
  try {
    const cached = window.localStorage.getItem(themeStorageKey);
    if (cached === "dark" || cached === "light") return { theme: cached };
    if (!cached) return null;
    const value: Partial<ThemeSettings> | null = JSON.parse(cached);
    if (value?.theme === "dark" || value?.theme === "light") {
      return { theme: value.theme, sandbox_name_style: value.sandbox_name_style === "text" ? "text" : "badge" };
    }
  } catch {
    // An unavailable or invalid device cache does not prevent an account read.
  }
  return null;
}

// The last confirmed account theme is also available before authentication.
export const accountColorSchemeManager: MantineColorSchemeManager = {
  get: initial => cachedAppearance()?.theme ?? initial,
  set: () => {},
  subscribe: () => {},
  unsubscribe: () => {},
  clear: () => {},
};

type ThemeContext = {
  theme: OwnerTheme;
  sandboxNameStyle: SandboxNameStyle;
  loaded: boolean;
  available: boolean;
  busy: boolean;
  error: string;
  save: (theme: OwnerTheme) => void;
  saveSandboxNameStyle: (style: SandboxNameStyle) => void;
};
const OwnerThemeContext = createContext<ThemeContext>({
  theme: "dark", sandboxNameStyle: "badge", loaded: false, available: false, busy: false, error: "",
  save: () => {}, saveSandboxNameStyle: () => {},
});

function validated(settings: ThemeSettings) {
  if ((settings?.theme !== "dark" && settings?.theme !== "light")
    || (settings.sandbox_name_style !== undefined && settings.sandbox_name_style !== "badge" && settings.sandbox_name_style !== "text")
    || !Number.isSafeInteger(settings.revision) || settings.revision < 0) {
    throw new Error("Theme settings response is invalid");
  }
  return settings;
}

type ThemeReadState = { status: "loading" | "unavailable" | "unsupported" }
  | { status: "ready"; confirmed: ThemeSettings };

async function saveAndReadTheme(revision: number, settings: Omit<ThemeSettings, "revision">, signal: AbortSignal) {
  try {
    return { confirmed: validated(await api.saveThemeSettings(revision, settings, signal)), message: "" };
  } catch (reason) {
    if (signal.aborted || !(reason instanceof APIError) || reason.status !== 409) throw reason;
    return {
      confirmed: validated(await api.themeSettings(signal)),
      message: "Appearance changed in another session. The saved settings have been reloaded.",
    };
  }
}

export function OwnerThemeProvider({ children }: { children: ReactNode }) {
  const { colorScheme, setColorScheme } = useMantineContext();
  const [cachedStyle] = useState(() => cachedAppearance()?.sandbox_name_style ?? "badge");
  const [state, setState] = useState<ThemeReadState>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const mutation = useRef<AbortController | null>(null);
  const confirmed = state.status === "ready" ? state.confirmed : null;
  const sandboxNameStyle = confirmed ? confirmed.sandbox_name_style ?? "badge" : cachedStyle;
  const settled = state.status === "ready" || state.status === "unsupported";
  const reload = useCallback(() => setAttempt(current => current + 1), []);

  const apply = (value: ThemeSettings) => {
    try {
      const { theme, sandbox_name_style } = value;
      window.localStorage.setItem(themeStorageKey, sandbox_name_style === "text"
        ? JSON.stringify({ theme, sandbox_name_style }) : theme);
    } catch {
      // Browser storage may be unavailable even when the account read succeeds.
    }
    // Mantine updates the root attribute synchronously. The workspace and its
    // portals first mount with the account's confirmed palette already applied.
    setColorScheme(value.theme);
    setState({ status: "ready", confirmed: value });
  };

  useLayoutEffect(() => () => mutation.current?.abort(), []);

  useProtectedRead(() => {
    if (settled) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(10_000)]);
    void Promise.resolve().then(() => api.themeSettings(signal)).then(validated).then(value => {
      if (!controller.signal.aborted) apply(value);
    }).catch(reason => {
      if (controller.signal.aborted || isAuthInterruption(reason)) return;
      setState({ status: reason instanceof APIError && reason.status === 404 ? "unsupported" : "unavailable" });
    });
    return () => controller.abort();
  }, [settled, attempt]);

  useEffect(() => {
    if (state.status !== "unavailable") return;
    window.addEventListener("focus", reload);
    return () => window.removeEventListener("focus", reload);
  }, [reload, state.status]);

  const save = (theme: OwnerTheme, style?: SandboxNameStyle) => {
    if (!confirmed || mutation.current || (confirmed.theme === theme && (style === undefined || style === sandboxNameStyle))) return;
    const controller = new AbortController();
    mutation.current = controller;
    const { signal } = controller;
    setBusy(true);
    setError("");
    void saveAndReadTheme(confirmed.revision, { theme, sandbox_name_style: style }, signal).then(result => {
      if (signal.aborted) return;
      apply(result.confirmed);
      setError(result.message);
    }).catch(reason => {
      if (!signal.aborted && !isAuthInterruption(reason)) setError(resourceError(reason));
    }).finally(() => {
      mutation.current = null;
      if (!signal.aborted) setBusy(false);
    });
  };

  return <OwnerThemeContext.Provider value={{
    theme: colorScheme === "light" ? "light" : "dark", sandboxNameStyle,
    loaded: state.status !== "loading", available: Boolean(confirmed), busy, error,
    save: theme => save(theme),
    saveSandboxNameStyle: style => { if (confirmed) save(confirmed.theme, style); },
  }}>{children}</OwnerThemeContext.Provider>;
}

export function useOwnerTheme() {
  return useContext(OwnerThemeContext);
}
