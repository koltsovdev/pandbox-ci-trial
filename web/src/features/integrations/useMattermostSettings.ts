import { useEffect, useRef, useState, type FormEvent } from "react";
import {
  api,
  type MattermostPresentationPatch,
  type MattermostBindingCode,
  type MattermostChannelHeaderMode,
  type MattermostSettings as Settings,
} from "../../api";
import { APIError } from "../../httpError";
import { isAuthInterruption, reportResourceError } from "../auth/authOutcome";
import { useProtectedRead } from "../auth/useProtectedRead";

function formDraft(settings?: Settings) {
  return {
    serverURL: settings?.server_url ?? "",
    publicURL: settings && settings.public_url !== settings.detected_public_url ? settings.public_url : "",
    token: "",
    channelHeaderMode: undefined as MattermostChannelHeaderMode | undefined,
  };
}

export function useMattermostSettings() {
  const [settings, setSettings] = useState<Settings | null>(null);
  const [invalidSavedSettings, setInvalidSavedSettings] = useState(false);
  const canDisconnect = Boolean(settings?.bot_id) || invalidSavedSettings;
  const [draft, setDraft] = useState(() => formDraft());
  const { serverURL, publicURL, token } = draft;
  const [code, setCode] = useState<MattermostBindingCode | null>(null);
  const [codeInvalid, setCodeInvalid] = useState(false);
  const [error, setError] = useState("");
  const [operation, setOperation] = useState<"save" | "code" | "disconnect" | "presentation" | "message-filter" | null>(null);
  const [disconnectError, setDisconnectError] = useState("");
  const [presentationError, setPresentationError] = useState<{ source: "presentation" | "message-filter"; text: string } | null>(null);
  const [notice, setNotice] = useState("");
  const [reload, setReload] = useState(0);
  const dirty = useRef(false);
  const settingsGeneration = useRef(0);

  function edit<K extends keyof typeof draft>(key: K, value: typeof draft[K]) {
    dirty.current = true;
    setDraft((current) => ({ ...current, [key]: value }));
  }

  useProtectedRead(() => {
    const controller = new AbortController();
    const observed = settingsGeneration.current;
    api.mattermostSettings(controller.signal).then((next) => {
      if (controller.signal.aborted || observed !== settingsGeneration.current) return;
      setInvalidSavedSettings(false);
      setSettings(next);
      // Keep unsaved connect or callback edits while refreshing settings.
      if (!dirty.current) setDraft(formDraft(next));
    }).catch((reason) => {
      if (controller.signal.aborted || observed !== settingsGeneration.current || isAuthInterruption(reason)) return;
      if (reason instanceof APIError && reason.code === "invalid_saved_mattermost_settings") {
        settingsGeneration.current++;
        setInvalidSavedSettings(true);
        setSettings(null);
        setCode(null);
        setCodeInvalid(false);
        setNotice("");
      }
      reportResourceError(setError, reason);
    });
    return () => controller.abort();
  }, [reload]);

  const disconnecting = operation === "disconnect";
  useEffect(() => {
    if (!code || disconnecting) return;
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    const check = async () => {
      const observed = settingsGeneration.current;
      try {
        const current = await api.mattermostSettings(controller.signal);
        if (controller.signal.aborted) return;
        if (observed === settingsGeneration.current && current.bound_user_id) {
          setSettings(current);
          setCode(null);
          setNotice("Mattermost owner connected.");
          return;
        }
        if (observed === settingsGeneration.current && current.binding_code_expires_at !== code.expires_at) {
          setCode(null);
          setCodeInvalid(true);
          setNotice("");
          return;
        }
      } catch {
        if (controller.signal.aborted) return;
      }
      timer = setTimeout(check, 2000);
    };
    timer = setTimeout(check, 2000);
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [code, disconnecting]);

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (operation) return;
    settingsGeneration.current++;
    setOperation("save");
    setCodeInvalid(false);
    setError("");
    setNotice("");
    try {
      const next = await api.saveMattermostSettings({
        server_url: settings?.bot_id ? settings.server_url : serverURL.trim(),
        public_url: publicURL.trim(),
        bot_token: settings?.bot_id ? undefined : token.trim() || undefined,
        ...(draft.channelHeaderMode === undefined ? {} : { channel_header_mode: draft.channelHeaderMode }),
      });
      settingsGeneration.current++;
      dirty.current = false;
      setInvalidSavedSettings(false);
      setSettings(current => ({ ...next, presentation: next.presentation ?? current?.presentation }));
      setDraft(formDraft(next));
      setCode((current) => current?.expires_at === next.binding_code_expires_at ? current : null);
      setNotice("Mattermost settings saved.");
    } catch (reason) {
      reportResourceError(setError, reason);
    } finally {
      setOperation(null);
    }
  }

  async function savePresentation(patch: MattermostPresentationPatch) {
    if (operation) return;
    settingsGeneration.current++;
    const source = patch.disabled_message_sources === undefined ? "presentation" : "message-filter";
    setOperation(source);
    setPresentationError(null);
    try {
      const presentation = await api.saveMattermostPresentation(patch);
      setSettings(current => current ? { ...current, presentation } : current);
    } catch (reason) {
      reportResourceError(text => setPresentationError({ source, text }), reason);
    } finally {
      setOperation(null);
      setReload(current => current + 1);
    }
  }

  async function issueCode() {
    if (operation) return;
    setOperation("code");
    setCodeInvalid(false);
    setError("");
    setNotice("");
    try {
      setCode(await api.issueMattermostBindingCode());
    } catch (reason) {
      reportResourceError(setError, reason);
    } finally {
      setOperation(null);
    }
  }

  async function disconnect() {
    if (operation || !canDisconnect) return false;
    settingsGeneration.current++;
    setOperation("disconnect");
    setDisconnectError("");
    setPresentationError(null);
    try {
      try {
        await api.disconnectMattermost();
      } catch (reason) {
        if (isAuthInterruption(reason)) throw reason;
        const current = await api.mattermostSettings().catch(() => null);
        if (!current || current.bot_id) throw reason;
      }
      settingsGeneration.current++;
      dirty.current = false;
      setInvalidSavedSettings(false);
      setSettings({
        server_url: "", public_url: "", detected_public_url: settings?.detected_public_url ?? "",
        bot_id: "", bot_username: "", bound_user_id: "", agent_identity_override: "not_checked_yet", channel_header_mode: "off",
      });
      setDraft(formDraft());
      setCode(null);
      setCodeInvalid(false);
      setError("");
      setNotice("");
      return true;
    } catch (reason) {
      if (!isAuthInterruption(reason)) setDisconnectError("Couldn't disconnect Mattermost. Try again.");
      return false;
    } finally {
      setOperation(null);
    }
  }

  const tokenRequired = !settings?.bot_id;
  const channelHeaderMode = draft.channelHeaderMode ?? (tokenRequired ? "off" : settings?.channel_header_mode ?? "off");

  function retry() {
    setError("");
    setReload((current) => current + 1);
  }

  return { settings, draft, tokenRequired, channelHeaderMode, code, codeInvalid, operation, notice, error, edit, save, issueCode, retry,
    canDisconnect, disconnect, disconnectError, savePresentation, presentationError, clearDisconnectError: () => setDisconnectError("") };
}
