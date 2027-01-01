import { streamDisconnected } from "../../browserPerformance";
import { useCallback, useRef, useState } from "react";
import { api } from "../../api";
import { useProtectedRead } from "../auth/useProtectedRead";
import { failFeedHistory, markFeedHistory } from "./feedOpenTiming";
import type { HistoryAnchor, HistoryEvent, HistoryPage, HistoryPageEdges } from "./types";

type History = {
  pages: number;
  events: HistoryEvent[];
  anchors: HistoryAnchor[];
  edges?: Map<number, HistoryPageEdges>;
  floor: number;
  before: number;
  older: boolean;
  /** The published position loaded without a gap. Unset while newer pages remain. */
  through?: number;
};

type HistoryState = {
  history?: History;
  initialError?: boolean;
  forwardError?: boolean;
  olderFailures?: number;
  reconnecting?: boolean;
  streamClosed?: boolean;
  loadingOlder?: boolean;
  connections?: number;
  latestMessage?: number;
};

const noActions = { retryForward: () => {}, loadOlder: () => {} };

export function mergePage(previous: History | undefined, page: HistoryPage, older: boolean): History {
  const floor = Math.max(previous?.floor ?? 0, page.floor);
  const before = older ? page.next_before : previous?.before ?? 0;
  const entries = new Map<number, HistoryEvent>();
  for (const event of [...(previous?.events ?? []), ...page.events]) {
    if (event.seq <= floor) continue;
    const prior = entries.get(event.seq)?.placement;
    // A later fetch may have less lookbehind than the page that proved the anchor.
    const placement = prior?.anchor_seq && prior.anchor_seq > floor &&
      (!event.placement || event.placement.part === "continuation") ? prior : event.placement;
    if (!placement) {
      entries.set(event.seq, event);
      continue;
    }
    const toolStart = placement.tool_start_seq ??
      (placement.part === "continuation" ? prior?.tool_start_seq : undefined);
    const retainedStart = toolStart && toolStart > floor ? toolStart : undefined;
    const invocationRef = placement.tool_invocation_ref ?? event.placement?.tool_invocation_ref ?? prior?.tool_invocation_ref;
    const expired = placement.anchor_seq && placement.anchor_seq <= floor;
    const child = placement.part === "root" || placement.part === "continuation" ? placement.child_part : placement.part;
    const retainedPlacement: HistoryEvent["placement"] = expired
      ? { part: "continuation", child_part: child, tool_start_seq: retainedStart, tool_invocation_ref: invocationRef }
      : retainedStart === placement.tool_start_seq && invocationRef === placement.tool_invocation_ref
        ? placement
        : { ...placement, tool_start_seq: retainedStart, tool_invocation_ref: invocationRef };
    entries.set(event.seq, retainedPlacement === event.placement ? event : { ...event, placement: retainedPlacement });
  }
  const missingRoots = new Set<number>();
  for (const event of entries.values()) {
    const root = event.placement?.anchor_seq;
    if (root && !entries.has(root)) missingRoots.add(root);
  }
  const references = new Map<number, HistoryAnchor>();
  for (const anchor of [...(previous?.anchors ?? []), ...(page.anchors ?? [])]) {
    if (missingRoots.has(anchor.seq)) references.set(anchor.seq, anchor);
  }
  const edges = new Map(previous?.edges);
  const retainedEdges = (entries: HistoryPageEdges["edges"]) => entries.filter(edge => !edge.anchor_seq || edge.anchor_seq > floor);
  if (floor > (previous?.floor ?? 0)) {
    for (const [through, pageEdges] of edges) {
      if (through <= floor) edges.delete(through);
      else edges.set(through, { ...pageEdges, edges: retainedEdges(pageEdges.edges) });
    }
  }
  const first = page.events[0]?.seq;
  const last = page.events.at(-1)?.seq;
  if (first && last && last > floor) {
    edges.set(last, { before: first - 1, edges: retainedEdges(page.anchor_edges ?? []) });
  }
  return {
    // Count the initial page and pages loaded backwards, never live forward pages.
    floor, before, pages: (previous?.pages ?? 0) + (older ? 1 : 0),
    // Only a page read up to the published end moves the position, never an older one.
    through: older ? previous ? previous.through : page.published_through : page.has_more ? undefined : page.next_after,
    anchors: Array.from(references.values()),
    edges,
    events: Array.from(entries.values()).sort((a, b) => a.seq - b.seq),
    older: (older ? page.has_more : previous?.older ?? false) && before > floor + 1,
  };
}

export function useConversationHistory(id: string | undefined, live: boolean) {
  const [selected, setSelected] = useState<{ id?: string; state: HistoryState }>({ state: {} });
  const [attempt, setAttempt] = useState(0);
  const actions = useRef(noActions);
  const checkpoint = useRef<{ id?: string; lastPage?: History; confirmedThrough: number }>({ confirmedThrough: 0 });

  useProtectedRead(() => {
    if (!id) return;
    const conversationID = id;
    if (checkpoint.current.id !== id) checkpoint.current = { id, confirmedThrough: 0 };
    const current = checkpoint.current;
    const setState = (update: (previous: HistoryState) => HistoryState) =>
      setSelected(previous => ({ id, state: update(previous.id === id ? previous.state : {}) }));
    const controller = new AbortController();
    const { signal } = controller;
    let source: EventSource | undefined;
    let ended = false;
    let history = current.lastPage;
    let published = current.confirmedThrough;
    let forwardInFlight = false;
    let forwardPending = false;
    let olderInFlight = false;

    function accept(page: HistoryPage, older: boolean) {
      const lastMessage = older ? undefined : page.events.filter(event =>
        event.type === "user.input" || event.type === "agent.text" ||
        event.type === "message" || event.type === "sandbox.message").at(-1);
      const merged = mergePage(history, page, older);
      history = current.lastPage = merged;
      setState(previous => ({ ...previous, history: merged, latestMessage: lastMessage?.seq ?? previous.latestMessage }));
    }

    async function fetchForward() {
      forwardPending = true;
      if (forwardInFlight || signal.aborted) return;
      forwardInFlight = true;
      try {
        while (forwardPending) {
          forwardPending = false;
          const page = await api.conversationEventsPage(conversationID, { after: published }, signal);
          if (signal.aborted) return;
          accept(page, false);
          published = current.confirmedThrough = page.next_after;
          forwardPending ||= page.has_more;
        }
        setState(previous => ({ ...previous, forwardError: false }));
      } catch {
        if (!signal.aborted) setState(previous => ({ ...previous, forwardError: true }));
      } finally {
        forwardInFlight = false;
      }
    }

    async function loadOlder() {
      if (!history?.older || signal.aborted || olderInFlight) return;
      olderInFlight = true;
      setState(previous => ({ ...previous, loadingOlder: true }));
      try {
        const page = await api.conversationEventsPage(conversationID, { before: history.before }, signal);
        if (signal.aborted) return;
        accept(page, true);
        setState(previous => ({ ...previous, olderFailures: 0 }));
      } catch {
        if (!signal.aborted) setState(previous => ({ ...previous, olderFailures: (previous.olderFailures ?? 0) + 1 }));
      } finally {
        olderInFlight = false;
        if (!signal.aborted) setState(previous => ({ ...previous, loadingOlder: false }));
      }
    }

    function connect() {
      if (!live || signal.aborted || ended) return;
      source?.close();
      const stream = new EventSource(`/v1/conversations/${encodeURIComponent(conversationID)}/events?after=${published}`);
      source = stream;
      const read = () => { void fetchForward(); };
      for (const name of ["conversation", "gap", "caught_up"]) stream.addEventListener(name, read);
      stream.addEventListener("open", () => {
        setState(previous => ({ ...previous, reconnecting: false, streamClosed: false, connections: (previous.connections ?? 0) + 1 }));
        read();
      });
      stream.addEventListener("error", () => {
        if (source === stream && !signal.aborted && !ended) streamDisconnected("events");
        const closed = stream.readyState === EventSource.CLOSED;
        setState(previous => ({ ...previous, reconnecting: !closed, streamClosed: closed }));
        if (closed) read();
      });
      stream.addEventListener("end", () => {
        ended = true;
        stream.close();
        setState(previous => ({ ...previous, reconnecting: false, streamClosed: false }));
        read();
      });
    }

    async function start() {
      try {
        if (history) {
          setState(previous => ({ ...previous, history, reconnecting: live, forwardError: false, streamClosed: false }));
          connect();
          return;
        }
        markFeedHistory(conversationID, "history_request_ms");
        const page = await api.conversationEventsPage(conversationID, undefined, signal);
        if (signal.aborted) return;
        published = current.confirmedThrough = page.published_through;
        accept(page, true);
        markFeedHistory(conversationID, "history_ms");
        connect();
      } catch {
        if (signal.aborted) return;
        setState(() => ({ initialError: true }));
        failFeedHistory(conversationID);
      }
    }

    actions.current = {
      loadOlder,
      retryForward: () => {
        if (!live) return;
        if (source?.readyState === EventSource.CLOSED) connect();
        void fetchForward();
      },
    };
    void start();
    return () => {
      controller.abort();
      source?.close();
      actions.current = noActions;
    };
  }, [id, live, attempt]);

  return {
    ...(selected.id === id ? selected.state : {}),
    retryInitial: () => {
      checkpoint.current = { id, confirmedThrough: 0 };
      setSelected({ id, state: {} });
      setAttempt(value => value + 1);
    },
    retryForward: useCallback(() => actions.current.retryForward(), []),
    loadOlder: useCallback(() => actions.current.loadOlder(), []),
  };
}
