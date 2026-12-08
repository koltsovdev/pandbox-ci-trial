import { describe, expect, it } from "vitest";
import {
  initialAttachmentControlState,
  terminalControlBanner,
  terminalControlReducer,
  terminalInputEnabled,
} from "./terminalControl";

const view = (overrides = {}) => ({
  state: "held" as const,
  owner_relation: "self" as const,
  control_revision: 3,
  controller_epoch: 2,
  grant: true,
  ...overrides,
});

describe("terminal control state", () => {
  it("requires transport, display, and the attachment grant before input", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "connecting",
    });
    state = terminalControlReducer(state, { type: "snapshot", view: view() });
    expect(terminalInputEnabled(state)).toBe(false);
    state = terminalControlReducer(state, { type: "ready", view: view() });
    expect(terminalInputEnabled(state)).toBe(true);
    state = terminalControlReducer(state, { type: "disconnected" });
    expect(terminalInputEnabled(state)).toBe(false);
  });

  it("ignores stale control revisions", () => {
    const current = terminalControlReducer(initialAttachmentControlState, {
      type: "control",
      view: view(),
    });
    const stale = terminalControlReducer(current, {
      type: "control",
      view: view({ control_revision: 2, grant: false }),
    });
    expect(stale).toBe(current);
  });

  it("maps held, reconnecting, unknown, and restoring to the agreed banner", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "takeover-error", message: "Control could not be confirmed", invalidateGrant: true,
    });
    expect(terminalControlBanner(state)?.message).toBe(
      "Control could not be confirmed",
    );
    state = terminalControlReducer(state, {
      type: "ready",
      view: view({ grant: false, owner_relation: "other" }),
    });
    expect(terminalControlBanner(state)?.message).toBe(
      "Another connection controls this terminal",
    );
    state = terminalControlReducer(state, {
      type: "control",
      view: view({
        state: "reconnecting",
        grant: false,
        owner_relation: "other",
        control_revision: 4,
      }),
    });
    expect(terminalControlBanner(state)?.message).toBe(
      "Waiting for the previous connection to reconnect",
    );
    state = terminalControlReducer(state, { type: "snapshot", view: view() });
    expect(terminalControlBanner(state)?.message).toBe("Restoring terminal…");
  });

  it("keeps takeover single-flight and exposes a retry after errors", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "ready",
      view: view({ grant: false, owner_relation: "other" }),
    });
    state = terminalControlReducer(state, { type: "takeover-start" });
    expect(state.takeover).toBe("pending");
    state = terminalControlReducer(state, {
      type: "takeover-error",
      message: "Runtime unavailable",
    });
    expect(terminalControlBanner(state)?.message).toBe("Runtime unavailable");
    expect(terminalControlBanner(state)?.takeControl).toBe(true);

    state = terminalControlReducer(state, {
      type: "control", view: view({control_revision:5,controller_epoch:5}),
    });
    expect(state.takeover).toBe("idle");
    expect(terminalInputEnabled(state)).toBe(true);
  });

  it("replaces an obsolete takeover error with newer authoritative control state", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "ready",
      view: view({ grant: false, owner_relation: "other" }),
    });
    state = terminalControlReducer(state, {
      type: "takeover-error",
      message: "Terminal control changed. Review the current owner and try again.",
    });
    state = terminalControlReducer(state, {
      type: "control",
      view: view({
        state: "reconnecting",
        grant: false,
        owner_relation: "other",
        control_revision: 4,
        controller_epoch: 3,
      }),
    });

    expect(state.takeover).toBe("idle");
    expect(terminalControlBanner(state)?.message).toBe(
      "Waiting for the previous connection to reconnect",
    );
  });

  it("does not let stale snapshot readiness replace newer control", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "control",
      view: view({ control_revision: 10, grant: false, owner_relation: "other" }),
    });
    state = terminalControlReducer(state, {
      type: "ready",
      view: view({ control_revision: 8, controller_epoch: 1, grant: true }),
    });
    expect(state.view?.control_revision).toBe(10);
    expect(terminalInputEnabled(state)).toBe(false);
  });

  it("keeps control unconfirmed without an authoritative grant", () => {
    const state = terminalControlReducer(initialAttachmentControlState, {
      type: "takeover-error", message: "Control could not be confirmed", invalidateGrant: true,
    });
    expect(state.knowledge).toBe("unconfirmed");
    expect(terminalControlBanner(state)).toEqual({
      message: "Control could not be confirmed",
      takeControl: true,
    });
  });

  it("releases a superseded pending takeover on a newer revision", () => {
    let state = terminalControlReducer(initialAttachmentControlState, {
      type: "control",
      view: view({ grant: false, owner_relation: "other" }),
    });
    state = terminalControlReducer(state, { type: "takeover-start" });
    state = terminalControlReducer(state, {
      type: "control",
      view: view({ control_revision: 4, controller_epoch: 3, grant: false }),
    });
    expect(state.takeover).toBe("idle");
    expect(terminalControlBanner(state)?.takeControl).toBe(true);
  });
});
