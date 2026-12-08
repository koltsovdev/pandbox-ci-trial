import type { HistoryEvent, HistoryPageEdges } from "./types";

type InheritedRoot = { seq: number } | { group: string };

export function inheritedRoots(pages: ReadonlyMap<number, HistoryPageEdges>) {
  const resolved = new Map<string, InheritedRoot>();
  return (event: HistoryEvent) => inheritedRoot(event, pages, resolved);
}

function inheritedRoot(event: HistoryEvent, pages: ReadonlyMap<number, HistoryPageEdges>, resolved: Map<string, InheritedRoot>): InheritedRoot | undefined {
  const placement = event.placement;
  if (!placement?.inherited || !placement.child_part || !event.role) return;
  let before = placement.inherited_before ?? 0;
  let kind = placement.inherited;
  if (placement.child_part === "tool_result" && (placement.tool_start_seq ?? 0) <= before) {
    // The tool may belong to an earlier root within the same turn. Its
    // invocation proves the attachment once the start arrives.
    return;
  }

  const path: string[] = [];
  let result: InheritedRoot;
  for (;;) {
    const group = JSON.stringify([before, kind, event.role, event.turn_id, event.execution_id, event.generation]);
    const known = resolved.get(group);
    if (known) { result = known; break; }
    path.push(group);
    const page = pages.get(before);
    const edge = page?.edges.find(candidate => candidate.role === event.role && candidate.kind === kind &&
      (!candidate.scope || (candidate.scope.turn_id === event.turn_id &&
        candidate.scope.execution_id === event.execution_id && candidate.scope.generation === event.generation)));
    if (edge?.anchor_seq && edge.anchor_kind) { result = { seq: edge.anchor_seq }; break; }
    if (!page || !edge?.inherited || page.before >= before) { result = { group }; break; }
    before = page.before;
    kind = edge.inherited;
  }

  for (const group of path) resolved.set(group, result);
  return result;
}
