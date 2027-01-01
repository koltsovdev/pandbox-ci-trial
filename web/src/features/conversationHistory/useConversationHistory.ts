import { streamDisconnected } from "../../browserPerformance";
import { useCallback, useLayoutEffect, useRef, useState } from "react";
import { api } from "../../api";
import { useProtectedRead } from "../auth/useProtectedRead";
import { failFeedHistory, markFeedHistory } from "./feedOpenTiming";
import type { HistoryAnchor, HistoryEvent, HistoryPage, HistoryPageEdges } from "./types";

type History = {
  pages: number;
  events: HistoryEvent[];
  /** Receipt times for live tool results, separate from the server's events. */
  receivedAt?: ReadonlyMap<number, number>;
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
  /** The unread message these pages were opened at. Unset when they were opened at the end. */
  openedAt?: number;
  /** The pages end before the published end: newer ones load on demand, and nothing is streamed yet. */
  newer?: boolean;
  loadingNewer?: boolean;
  initialError?: boolean;
  forwardError?: boolean;
  olderFailures?: number;
  reconnecting?: boolean;
  streamClosed?: boolean;
  loadingOlder?: boolean;
  connections?: number;
  latestMessage?: number;
};

const noActions = { retryForward: () => {}, loadOlder: () => {}, loadNewer: () => {}, open: async (_from?: number): Promise<boolean | undefined> => undefined };

export function mergePage(previous: History | undefined, page: HistoryPage, older: boolean, receivedAt?: number): History {
  const floor = Math.max(previous?.floor ?? 0, page.floor);
  const before = older ? page.next_before : previous?.before ?? 0;
  const entries = new Map<number, HistoryEvent>();
  const receipts = new Map<number, number>();
  const loadedThrough = previous?.through ?? previous?.events.at(-1)?.seq ?? 0;
  for (const event of [...(previous?.events ?? []), ...page.events]) {
    if (event.seq <= floor) continue;
    if (event.type === "agent.tool" && event.data?.phase === "completed") {
      const first = event.seq > loadedThrough ? receivedAt : previous?.receivedAt?.get(event.seq);
      if (first !== undefined) receipts.set(event.seq, first);
    }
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
    receivedAt: receipts,
    edges,
    events: Array.from(entries.values()).sort((a, b) => a.seq - b.seq),
    older: (older ? page.has_more : previous?.older ?? false) && before > floor + 1,
  };
}

/** The first page of a chat opened at a message: older pages are read before it, newer ones after it. */
export function openPage(page: HistoryPage): History {
  const history = mergePage(undefined, page, false);
  const before = page.events[0].seq;
  return { ...history, pages: 1, before, older: before > page.floor + 1 };
}

/** `firstUnread` is taken once, when the conversation opens. */
export function useConversationHistory(id: string | undefined, live: boolean, firstUnread?: number) {
  const [selected, setSelected] = useState<{ id?: string; state: HistoryState }>({ state: {} });
  const [attempt, setAttempt] = useState(0);
  const actions = useRef(noActions);
  const checkpoint = useRef<{ id?: string; lastPage?: History; confirmedThrough: number; newer?: boolean }>({ confirmedThrough: 0 });
  const target = useRef(firstUnread);
  useLayoutEffect(() => { target.current = firstUnread; });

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
    let newerInFlight = false;
    // Opening the chat at another place replaces its pages. An answer to a
    // request for the earlier ones would leave a gap between them.
    let opening = 0;

    function accept(page: HistoryPage, kind: "older" | "newer" | "live") {
      const lastMessage = kind === "live" ? page.events.filter(event =>
        event.type === "user.input" || event.type === "agent.text" ||
        event.type === "message" || event.type === "sandbox.message").at(-1) : undefined;
      const merged = mergePage(history, page, kind === "older", kind === "live" ? Date.now() : undefined);
      history = current.lastPage = merged;
      setState(previous => ({ ...previous, history: merged, latestMessage: lastMessage?.seq ?? previous.latestMessage }));
    }

    async function fetchForward() {
      forwardPending = true;
      if (forwardInFlight || signal.aborted || current.newer) return;
      const mine = opening;
      forwardInFlight = true;
      try {
        while (forwardPending) {
          forwardPending = false;
          const page = await api.conversationEventsPage(conversationID, { after: published }, signal);
          if (signal.aborted || mine !== opening) return;
          accept(page, "live");
          published = current.confirmedThrough = page.next_after;
          forwardPending ||= page.has_more;
        }
        setState(previous => ({ ...previous, forwardError: false }));
      } catch {
        if (!signal.aborted && mine === opening) setState(previous => ({ ...previous, forwardError: true }));
      } finally {
        if (mine === opening) forwardInFlight = false;
      }
    }

    // One page towards the end. The stream starts only from the published end.
    async function loadNewer() {
      if (!current.newer || newerInFlight || signal.aborted) return;
      const mine = opening;
      newerInFlight = true;
      setState(previous => ({ ...previous, loadingNewer: true, forwardError: false }));
      try {
        const page = await api.conversationEventsPage(conversationID, { after: published }, signal);
        if (signal.aborted || mine !== opening) return;
        published = current.confirmedThrough = page.next_after;
        current.newer = page.has_more;
        accept(page, "newer");
        setState(previous => ({ ...previous, newer: page.has_more }));
        if (!page.has_more) connect();
      } catch {
        if (!signal.aborted && mine === opening) setState(previous => ({ ...previous, forwardError: true }));
      } finally {
        if (mine === opening) {
          newerInFlight = false;
          if (!signal.aborted) setState(previous => ({ ...previous, loadingNewer: false }));
        }
      }
    }

    async function loadOlder() {
      if (!history?.older || signal.aborted || olderInFlight) return;
      const mine = opening;
      olderInFlight = true;
      setState(previous => ({ ...previous, loadingOlder: true }));
      try {
        const page = await api.conversationEventsPage(conversationID, { before: history.before }, signal);
        if (signal.aborted || mine !== opening) return;
        accept(page, "older");
        setState(previous => ({ ...previous, olderFailures: 0 }));
      } catch {
        if (!signal.aborted && mine === opening) setState(previous => ({ ...previous, olderFailures: (previous.olderFailures ?? 0) + 1 }));
      } finally {
        if (mine === opening) {
          olderInFlight = false;
          if (!signal.aborted) setState(previous => ({ ...previous, loadingOlder: false }));
        }
      }
    }

    function connect() {
      if (!live || signal.aborted || ended || current.newer) return;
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

    function dropRequests() {
      opening++;
      forwardInFlight = olderInFlight = newerInFlight = false;
    }

    // Replaces the loaded pages with one that starts at the message, or with the last one.
    async function load(from?: number) {
      const mine = ++opening;
      let page = await api.conversationEventsPage(conversationID, from ? { after: from - 1 } : undefined, signal);
      // The message may have left the history since the list named it.
      const found = Boolean(from && page.events.length);
      if (from && !found && !signal.aborted && mine === opening) page = await api.conversationEventsPage(conversationID, undefined, signal);
      if (signal.aborted || mine !== opening) return false;
      dropRequests();
      published = current.confirmedThrough = found ? page.next_after : page.published_through;
      current.newer = found && page.has_more;
      const opened = history = current.lastPage = found ? openPage(page) : mergePage(undefined, page, true);
      setState(previous => ({ connections: previous.connections, latestMessage: previous.latestMessage,
        history: opened, openedAt: found ? from : undefined, newer: current.newer }));
      return true;
    }

    async function open(from?: number) {
      const mine = opening + 1;
      try {
        if (!await load(from)) return undefined;
        source?.close();
        source = undefined;
        connect();
        return true;
      } catch {
        if (signal.aborted || mine !== opening) return undefined;
        // The earlier pages stay. What was on its way for them was dropped.
        dropRequests();
        setState(previous => ({ ...previous, loadingOlder: false, loadingNewer: false }));
        if (source) void fetchForward();
        return false;
      }
    }

    async function start() {
      try {
        if (history) {
          setState(previous => ({ ...previous, history, loadingOlder: false, loadingNewer: false,
            reconnecting: live && !current.newer, forwardError: false, streamClosed: false }));
          connect();
          return;
        }
        markFeedHistory(conversationID, "history_request_ms");
        if (!await load(target.current)) return;
        markFeedHistory(conversationID, "history_ms");
        connect();
      } catch {
        if (signal.aborted) return;
        setState(() => ({ initialError: true }));
        failFeedHistory(conversationID);
      }
    }

    actions.current = {
      loadOlder, loadNewer, open,
      retryForward: () => {
        if (current.newer) void loadNewer();
        if (!live || current.newer) return;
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
    loadNewer: useCallback(() => actions.current.loadNewer(), []),
    /** Opens the conversation at a message, or at its end. False: it could not be loaded. Undefined: a later call took its place. */
    open: useCallback((from?: number) => actions.current.open(from), []),
  };
}
