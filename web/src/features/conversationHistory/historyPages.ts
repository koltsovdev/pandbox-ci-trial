import type { HistoryAnchor, HistoryEvent, HistoryPage, HistoryPageEdges } from "./types";

export type History = {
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
