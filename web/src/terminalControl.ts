import type { TerminalControlView } from "./api";

export type AttachmentControlState = {
  transport: "disconnected" | "connecting" | "connected";
  display: "restoring" | "ready" | "paused";
  displayReason: string;
  view: TerminalControlView | null;
  knowledge: "current" | "unconfirmed";
  takeover: "idle" | "pending" | "error";
  takeoverError: string;
};

export type AttachmentControlAction =
  | { type: "connecting" }
  | { type: "disconnected" }
  | { type: "snapshot"; view?: TerminalControlView }
  | { type: "ready"; view?: TerminalControlView }
  | { type: "paused"; reason: string; view?: TerminalControlView }
  | { type: "control"; view: TerminalControlView }
  | { type: "takeover-start" }
  | { type: "takeover-error"; message: string; invalidateGrant?: boolean }
  | { type: "takeover-finish" };

export const initialAttachmentControlState: AttachmentControlState = {
  transport: "disconnected",
  display: "restoring",
  displayReason: "",
  view: null,
  knowledge: "current",
  takeover: "idle",
  takeoverError: "",
};

export function terminalControlReducer(
  state: AttachmentControlState,
  action: AttachmentControlAction,
): AttachmentControlState {
  const acceptView = (view: TerminalControlView | undefined) =>
    !view ||
    !state.view ||
    view.control_revision >= state.view.control_revision;
  switch (action.type) {
    case "connecting":
      return {
        ...state,
        transport: "connecting",
        display: "restoring",
        view: null,
        takeoverError: "",
      };
    case "disconnected":
      return {
        ...state,
        transport: "disconnected",
        display: "restoring",
        view: null,
        takeover: state.takeover === "error" ? "error" : "idle",
      };
    case "snapshot":
      return {
        ...state,
        transport: "connected",
        display: "restoring",
        ...(action.view && acceptView(action.view)
          ? {
              view: action.view,
              knowledge: "current" as const,
            }
          : {}),
      };
    case "ready":
      return {
        ...state,
        transport: "connected",
        display: "ready",
        displayReason: "",
        ...(action.view && acceptView(action.view)
          ? {
              view: action.view,
              knowledge: "current" as const,
            }
          : {}),
        takeover: "idle",
        takeoverError: "",
      };
    case "paused":
      return {
        ...state,
        display: "paused",
        displayReason: action.reason,
        ...(action.view && acceptView(action.view)
          ? {
              view: action.view,
              knowledge: "current" as const,
            }
          : {}),
      };
    case "control":
      if (
        state.view &&
        action.view.control_revision < state.view.control_revision
      )
        return state;
      const advancesControl =
        !state.view ||
        action.view.control_revision > state.view.control_revision;
      return {
        ...state,
        view: action.view,
        knowledge: "current",
        ...(action.view.grant || (state.takeover !== "idle" && advancesControl)
          ? { takeover: "idle" as const, takeoverError: "" }
          : {}),
      };
    case "takeover-start":
      return {
        ...state,
        takeover: "pending",
        takeoverError: "",
      };
    case "takeover-error":
      return {
        ...state,
        ...(action.invalidateGrant
          ? { view: null, knowledge: "unconfirmed" as const }
          : {}),
        takeover: "error",
        takeoverError: action.message,
      };
    case "takeover-finish":
      return { ...state, takeover: "idle", takeoverError: "" };
  }
}

export function terminalInputEnabled(state: AttachmentControlState) {
  return (
    state.transport === "connected" &&
    state.display === "ready" &&
    state.view?.grant === true
  );
}

export function terminalControlBanner(
  state: AttachmentControlState,
  canTakeControl = true,
) {
  if (state.display === "paused")
    return {
      message:
        state.displayReason ||
        "The terminal display is recovering. Input is temporarily paused.",
      takeControl: false,
    };
  if (state.takeover === "error")
    return {
      message: state.takeoverError || "Control could not be transferred",
      takeControl: canTakeControl,
    };
  if (state.knowledge === "unconfirmed")
    return {
      message: "Control could not be confirmed",
      takeControl: canTakeControl,
    };
  if (state.display === "restoring" && state.transport !== "disconnected")
    return { message: "Restoring terminal…", takeControl: false };
  if (!state.view)
    return {
      message: "Control could not be confirmed",
      takeControl: canTakeControl,
    };
  if (state.view.grant) return null;
  if (state.view.state === "acquiring" && state.view.owner_relation !== "other")
    return { message: "Connecting to terminal…", takeControl: false };
  if (state.view.state === "reconnecting")
    return {
      message: "Waiting for the previous connection to reconnect",
      takeControl: canTakeControl,
    };
  if (state.view.state === "held")
    return {
      message: "Another connection controls this terminal",
      takeControl: canTakeControl,
    };
  return { message: "Connecting to terminal…", takeControl: false };
}
