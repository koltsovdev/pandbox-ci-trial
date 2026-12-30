import { useEffect, useEffectEvent } from "react";
import { diagnoseConnection } from "../../connectionDiagnostics";
import type { HistoryReason } from "../../connectionDiagnosticPolicy";

// Automatic pagination and virtual row measurement settle within this quiet
// period. A new pagination point restarts it.
export const historySettleDelayMs = 400;

export type OlderControl = {
  hasOlder: boolean;
  nearTop: boolean;
  failed: boolean;
  stalled: boolean;
  exhausted: boolean;
};

// The same order as the feed's own control: why "Load earlier messages" is
// shown, hidden or replaced by automatic loading.
export function historyReason({ hasOlder, nearTop, failed, stalled, exhausted }: OlderControl): HistoryReason {
  if (!hasOlder) return "no_older";
  if (!nearTop) return "away_from_top";
  if (failed) return "retry";
  if (stalled) return "stalled";
  return exhausted ? "batch_limit" : "auto_load";
}

// The points that change what history the feed can reach. Live posts and
// other height changes are read when the observation is sent and never
// start one: only the two size booleans below can.
export type HistoryPagination = {
  conversationID: string;
  sandbox: string;
  pages?: number;
  before?: number;
  floor?: number;
  older: boolean;
  loading: boolean;
  button: boolean;
  reason: HistoryReason;
  firstContinuation: boolean;
  // The feed's own viewport measurement has a size. A feed opened in the
  // background has none until it is laid out.
  measured: boolean;
  // The measured content is taller than the viewport.
  fills: boolean;
};

// Observes the feed only. It never scrolls, fetches or changes the control.
// An unmeasured feed is observed once its real size appears.
export function useHistorySettledObservation(pagination: HistoryPagination, posts: number) {
  const { conversationID, sandbox, pages, before, floor, older, loading, button, reason, firstContinuation, measured, fills } = pagination;
  const send = useEffectEvent(() => {
    diagnoseConnection("history_settled", {
      conversation_id: conversationID, sandbox_id: sandbox,
      history_pages: pages, history_posts: posts, history_before: before, history_floor: floor,
      history_older: older, history_fills: fills,
      history_button: button, history_reason: reason, history_first_continuation: firstContinuation,
    });
  });
  useEffect(() => {
    if (!pages || loading || !measured) return;
    const timer = window.setTimeout(() => send(), historySettleDelayMs);
    return () => window.clearTimeout(timer);
  }, [conversationID, sandbox, pages, before, floor, older, loading, button, reason, firstContinuation, measured, fills]);
}
