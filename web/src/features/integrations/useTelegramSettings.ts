import { useRef, useState } from "react";
import { api, type ChatBindingCode, type ChatPresentation, type TelegramSettings, type TelegramStatusCardMode } from "../../api";
import { isAuthInterruption, reportResourceError } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

const POLL_MS = 2000;
const STATUS_CARD_POLL_MS = 15000;
type Operation = "save" | "status-card" | "presentation" | "message-filter" | "code" | "disconnect" | "retry-polling";
type ErrorSource = Operation | "read";
type IssuedCode = ChatBindingCode & { botID: string };

function waitingForPoll(settings: TelegramSettings | null) {
  return Boolean(settings?.bot_id && !settings.polling && !settings.poll_problem);
}

export function useTelegramSettings(open: boolean) {
  const [settings, setSettings] = useState<TelegramSettings | null>(null);
  const [code, setCode] = useState<IssuedCode | null>(null);
  const [codeInvalid, setCodeInvalid] = useState(false);
  const [error, setError] = useState<{ source: ErrorSource; text: string } | null>(null);
  const [operation, setOperation] = useState<Operation | null>(null);
  const [reload, setReload] = useState(0);
  const inFlight = useRef(false);
  const generation = useRef(0);

  useProtectedRead(() => {
    const controller = new AbortController();
    const observed = generation.current;
    const expires = code ? Date.parse(code.expires_at) : 0;
    const stale = () => controller.signal.aborted || observed !== generation.current;
    let readinessPending = waitingForPoll(settings);
    let checkStatusCard = false;
    let misses = 0;
    let timer: ReturnType<typeof setTimeout>;

    function expire() {
      if (stale()) return;
      setCode(null);
      setCodeInvalid(true);
    }

    async function read() {
      let pollAgain = Boolean(code);
      try {
        const next = await api.telegramSettings(controller.signal);
        if (stale()) return;
        setSettings(next);
        setError(current => current?.source === "read" || (current?.source === "code" && next.bound_user_id) ? null : current);
        if (code && (next.bot_id !== code.botID || next.bound_user_id)) {
          setCode(null);
          setCodeInvalid(false);
          pollAgain = false;
        } else if (code) {
          // The POST is authoritative for the new code. Allow a stale settings
          // read while confirming that the manager still holds it.
          misses = Date.parse(next.binding_code_expires_at ?? "") === expires ? 0 : misses + 1;
          if (misses >= 2) {
            expire();
            pollAgain = false;
          }
        }
        readinessPending = waitingForPoll(next);
        checkStatusCard = Boolean(next.bound_user_id && next.status_card_mode !== "off");
      } catch (reason) {
        if (stale() || isAuthInterruption(reason)) return;
        if (!code) reportResourceError(text => setError(current => current ?? { source: "read", text }), reason);
      }
      if (open && (pollAgain || readinessPending || checkStatusCard)) {
        timer = setTimeout(read, pollAgain || readinessPending ? POLL_MS : STATUS_CARD_POLL_MS);
      }
    }

    const expiry = code ? setTimeout(expire, Math.max(0, expires - Date.now())) : undefined;
    if (open || !settings) void read();
    return () => {
      controller.abort();
      clearTimeout(timer);
      clearTimeout(expiry);
    };
  }, [reload, code, open]);

  function retry() {
    setError(null);
    setReload(value => value + 1);
  }

  async function run(kind: Operation, action: () => Promise<void>) {
    if (inFlight.current) return false;
    inFlight.current = true;
    generation.current++;
    setOperation(kind);
    setError(null);
    try {
      await action();
      return true;
    } catch (reason) {
      if (!isAuthInterruption(reason)) reportResourceError(text => setError({ source: kind, text }), reason);
      return false;
    } finally {
      inFlight.current = false;
      setOperation(null);
      setReload(value => value + 1);
    }
  }

  return {
    settings, code, codeInvalid, error, operation, retry,
    retryPolling: () => run("retry-polling", async () => {
      const next = await api.retryTelegramPolling();
      setSettings(current => ({ ...next, presentation: next.presentation ?? current?.presentation }));
    }),
    clearDisconnectError: () => setError(current => current?.source === "disconnect" ? null : current),
    save: (token: string) => run("save", async () => {
      setSettings(await api.saveTelegramSettings({ bot_token: token }));
      setCodeInvalid(false);
    }),
    saveMode: (mode: TelegramStatusCardMode) => run("status-card", async () => {
      const next = await api.saveTelegramSettings({ status_card_mode: mode });
      setSettings(current => ({ ...next, presentation: next.presentation ?? current?.presentation }));
    }),
    savePresentation: (patch: Partial<ChatPresentation>) => run(patch.disabled_message_sources === undefined ? "presentation" : "message-filter", async () => {
      const presentation = await api.saveTelegramPresentation(patch);
      setSettings(current => current ? { ...current, presentation } : current);
    }),
    issue: () => {
      if (!settings?.polling || settings.bound_user_id) return;
      void run("code", async () => {
        const issued = await api.issueTelegramBindingCode();
        setCode({ ...issued, botID: settings.bot_id });
        setCodeInvalid(false);
      });
    },
    disconnect: () => run("disconnect", async () => {
      try {
        await api.disconnectTelegram();
        setSettings(null);
      } catch (reason) {
        if (isAuthInterruption(reason)) throw reason;
        const current = await api.telegramSettings().catch(() => null);
        if (!current || current.bot_id) throw reason;
        setSettings(current);
      }
      setCode(null);
      setCodeInvalid(false);
    }),
  };
}
