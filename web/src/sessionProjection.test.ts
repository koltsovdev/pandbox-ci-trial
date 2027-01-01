import { expect, it } from 'vitest';
import type { Session } from './api';
import { mergeSessionMetadata, mergeSessionProjection } from './sessionProjection';

it('fences late Ready and stop completion behind retained/deleting revisions', () => {
 const ready = { id:'one', status:'ready', provisioning:{revision:10,operation_id:'provision'} } as Session;
 const incompatible = {...ready,status:'incompatible',incompatibility:{revision:11,stage:'stopping'}} as Session;
 const deleting = {...incompatible,status:'deleting',incompatibility:{...incompatible.incompatibility,revision:15},provisioning:{...ready.provisioning,revision:15}} as Session;
 expect(mergeSessionProjection(incompatible,ready)).toBe(incompatible);
 expect(mergeSessionProjection(incompatible,{...ready,provisioning:undefined})).toBe(incompatible);
 expect(mergeSessionProjection(incompatible,deleting)).toBe(deleting);
 expect(mergeSessionProjection(deleting,incompatible)).toBe(deleting);
 expect(mergeSessionProjection(deleting,{...deleting,status:'deleted',incompatibility:undefined})).toMatchObject({status:'deleted'});
});

it('keeps sidebar conversation metadata across REST updates and accepts new workspace metadata', () => {
  const base = { id: 'one', display_title: 'Review', created_at: '2026-11-22T13:00:00Z', capabilities: [] };
  const existing: Session = { ...base, status: 'ready', session_mode: 'pair', session_integration: 'telegram',
    last_activity_at: '2026-11-22T14:00:00Z', conversation_activity: { working: true }, service_controlled: true };
  const rest: Session = { ...base, status: 'deleting', view_revision: 2 };
  const merged = mergeSessionProjection(existing, rest);
  expect(merged).toMatchObject({ session_mode: 'pair', session_integration: 'telegram', last_activity_at: existing.last_activity_at, view_revision: 2 });
  expect(merged).toMatchObject({ status: 'deleting', service_controlled: true });
  const solo = { ...rest, session_mode: 'solo', session_integration: 'unknown', conversation_activity: null } as const;
  const updated = mergeSessionProjection(merged, solo);
  expect(updated).toBe(solo);
  expect(updated.service_controlled).toBeUndefined();
});


it.each(["recap first", "rename first"])("keeps a confirmed rename and recap through stale workspace data: %s", order => {
  const initial = {
    id: "one", status: "ready", display_title: "API session", view_revision: 10, recap_setting_revision: 2, recap_enabled: true,
    session_mode: "pair", last_activity_at: "2026-11-20T10:00:00Z",
  } as Session;
  const renamed = { ...initial, title: "New name", display_title: "New name", view_revision: 11, session_mode: undefined, last_activity_at: undefined };
  const disabled = { ...renamed, view_revision: 12, recap_setting_revision: 3, recap_enabled: false };
  const responses = order === "recap first" ? [disabled, renamed] : [renamed, disabled];
  const current = responses.reduce(mergeSessionMetadata, initial);
  expect(mergeSessionProjection(current, initial)).toBe(current);
  expect(mergeSessionProjection(current, renamed)).toBe(current);
  expect(current).toMatchObject({
    title: "New name", display_title: "New name", recap_enabled: false, recap_setting_revision: 3, view_revision: 12,
    session_mode: "pair", last_activity_at: initial.last_activity_at,
  });
  const oldRecap = { ...initial, recap_enabled: true, recap_setting_revision: 2 };
  expect(mergeSessionMetadata(current, oldRecap)).toEqual(current);
});

it("keeps a newer title when an earlier recap acknowledgement follows the rename", () => {
  const initial = { id: "one", status: "ready", title: "Old name", display_title: "Old name", view_revision: 3, recap_setting_revision: 1 } as Session;
  const recap = { ...initial, recap_enabled: false, recap_setting_revision: 2, view_revision: 4 };
  const renamed = { ...recap, title: "Latest name", display_title: "Latest name", view_revision: 5 };
  expect(mergeSessionMetadata(mergeSessionMetadata(initial, renamed), recap)).toMatchObject({
    title: "Latest name", display_title: "Latest name", recap_enabled: false, recap_setting_revision: 2, view_revision: 5,
  });
});

it.each(["REST first", "stream first"])("keeps a reverted title across coalesced updates: %s", order => {
  const initial = {
    id: "one", status: "ready", ready_for_work: true, title: "A", display_title: "A", view_revision: 10,
    provisioning: { operation_id: "provision", revision: 5 },
  } as Session;
  const renamed = { ...initial, title: "B", display_title: "B", view_revision: 11 };
  // The stream read the session only after the title changed back.
  const reverted = { ...initial, view_revision: 12 };
  for (const applyREST of [mergeSessionProjection, mergeSessionMetadata]) {
    const current = order === "REST first"
      ? mergeSessionProjection(applyREST(initial, renamed), reverted)
      : applyREST(mergeSessionProjection(initial, reverted), renamed);
    expect(current).toMatchObject({ title: "A", display_title: "A", view_revision: 12 });
  }
});
