// @vitest-environment jsdom
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { diagnoseConnection } from "../../connectionDiagnostics";
import { ConversationFeed } from "./ConversationFeed";

vi.mock("../../connectionDiagnostics", async importOriginal => ({
  ...await importOriginal<typeof import("../../connectionDiagnostics")>(), diagnoseConnection: vi.fn(),
}));
beforeEach(() => { vi.mocked(diagnoseConnection).mockClear(); });
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); });

// jsdom has no layout. The viewport has its size before the feed mounts, so
// the virtualizer reads it once and no resize or scroll follow is simulated.
function sizeViewport(height: number) {
  vi.spyOn(Element.prototype, "clientHeight", "get").mockImplementation(function (this: Element) {
    return this.getAttribute("aria-label") === "Conversation events" ? height : 0;
  });
}

it("observes a settled short feed once, without fetching or logging the post", async () => {
  vi.useFakeTimers();
  sizeViewport(500);
  const loadOlder = vi.fn();
  const history = {
    pages: 1, floor: 10, before: 11, older: false, anchors: [],
    events: [{
      conversation_id: "room", seq: 11, role: "primary" as const, at: "2026-10-25T00:30:00Z",
      generation: 1, execution_id: "a", turn_id: "turn", type: "agent.text", data: { text: "PRIVATE" },
      placement: { part: "continuation" as const, child_part: "text" as const },
    }],
  };
  const feed = (loadingOlder: boolean) => <ConversationFeed active sandbox="sandbox" conversationID="room"
    state={{ history, loadingOlder, loadOlder, loadNewer: vi.fn(), open: vi.fn(), retryForward: vi.fn(), retryInitial: vi.fn() }}
    hidden={new Set()} composerOverlay={null} />;
  const view = render(feed(true));
  await act(async () => { await vi.advanceTimersByTimeAsync(800); });
  expect(diagnoseConnection).not.toHaveBeenCalled();
  view.rerender(feed(false));
  await act(async () => { await vi.advanceTimersByTimeAsync(800); });
  expect(diagnoseConnection).toHaveBeenCalledTimes(1);
  expect(diagnoseConnection).toHaveBeenCalledWith("history_settled", {
    sandbox_id: "sandbox", conversation_id: "room", history_pages: 1, history_posts: 1,
    history_before: 11, history_floor: 10, history_older: false, history_first_continuation: true,
    history_button: false, history_reason: "no_older", history_fills: false,
  });
  expect(loadOlder).not.toHaveBeenCalled();
});
