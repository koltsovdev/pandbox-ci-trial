import {expect,it} from 'vitest';
import {headlessPresentation} from './headlessPresentation';
import {mergeSessionProjection} from './sessionProjection';
import {apiSessionActivity} from './headlessPresentation';
import type {Session} from './api';
const now = Date.parse('2026-10-07T12:00:00Z');
const sandbox:Session = {id:'headless',display_title:'Sandbox',launch_mode:'headless',status:'ready',ready_for_work:true,runtime_reachable:true,active_executions:1,capabilities:[],created_at:'2026-10-07',view_revision:8,agent_selection_revision:3,agent_selection:{kind:'codex',model:'gpt-6-sol',effort:'high'}};
it('preserves runtime freshness at disconnect without hiding other unavailable causes',()=>{
 const disconnectedAt={wall:now,monotonic:performance.now()};
 const source={connected:false,health:'healthy',observedAt:new Date(now).toISOString(),disconnectedAt};
 expect(headlessPresentation(sandbox,source,now+60_000,'UTC')).toMatchObject({label:'Working',stale:true});
 expect(apiSessionActivity(sandbox,source,now+60_000,'UTC')).toMatchObject({label:'Working',kind:'working',stale:true});
 expect(headlessPresentation({...sandbox,active_executions:0},source,now+60_000,'UTC')).toMatchObject({label:'Idle',stale:true});
 for(const unavailable of [undefined,{...source,health:'degraded'},{...source,observedAt:new Date(now-15_001).toISOString()},{...source,freshUntil:disconnectedAt.monotonic-1}])
  expect(headlessPresentation(sandbox,unavailable,now+60_000,'UTC').label).toBe('Status unavailable');
 expect(headlessPresentation({...sandbox,runtime_reachable:false},source,now,'UTC').label).toBe('Status unavailable');
 expect(headlessPresentation(sandbox,{...source,freshUntil:disconnectedAt.monotonic+1},now+60_000,'UTC')).toMatchObject({label:'Working',stale:true});
});
it('expires headless activity without heartbeat extending runtime evidence',()=>{
 const source={connected:true,health:'healthy',observedAt:new Date(now).toISOString()};
 expect(headlessPresentation(sandbox,source,now,'UTC').label).toBe('Working');
 expect(headlessPresentation(sandbox,source,now+15_001,'UTC').label).toBe('Status unavailable');
 expect(headlessPresentation({...sandbox,active_executions:0},source,now,'UTC').label).toBe('Idle');
 expect(headlessPresentation(sandbox,{...source,health:'degraded'},now,'UTC').label).toBe('Status unavailable');
 expect(headlessPresentation(sandbox,{...source,connected:false},now,'UTC')).toMatchObject({label:'Working',stale:true});
 expect(headlessPresentation({...sandbox,status:'provisioning',ready_for_work:false},undefined,now,'UTC').label).toBe('Preparing');
 expect(headlessPresentation({...sandbox,status:'failed'},source,now,'UTC').label).toBe('Failed');
});
it('orders headless lifecycle and selection revisions without undoing deletion',()=>{
 expect(mergeSessionProjection(sandbox,{...sandbox,view_revision:7,active_executions:0})).toBe(sandbox);
 const current={...sandbox,view_revision:9,display_title:"Old label",agent_selection_revision:2,agent_selection:{kind:'codex' as const,model:'old',effort:'low'}};
 expect(mergeSessionProjection(sandbox,current)).toMatchObject({agent_selection:sandbox.agent_selection,display_title:sandbox.display_title});
 expect(mergeSessionProjection({...sandbox,status:'deleting'},sandbox).status).toBe('deleting');
});

it('separates progress warnings and unconfirmed termination from observer freshness',()=>{
 const source={connected:true,health:'healthy',observedAt:new Date(now).toISOString()};
 const withObservation=(state:string)=>({...sandbox,execution_observation:{observation_state:state,last_progress_at:new Date(now-300001).toISOString()}});
 expect(headlessPresentation(withObservation('no_recent_progress'),source,now,'UTC').hint).toBe('No agent events for 5 min (last confirmed 11:54:59 UTC)');
 expect(headlessPresentation(withObservation('no_recent_progress'),source,now,'Europe/Berlin').hint).toBe('No agent events for 5 min (last confirmed 13:54:59 Europe/Berlin UTC+02:00)');
 for(const last_progress_at of [undefined, 'invalid']) {
  const unknown={...sandbox,execution_observation:{observation_state:'no_recent_progress',last_progress_at}};
  expect(headlessPresentation(unknown,source,now,'UTC').hint).toBe('No recent agent events (last confirmed event unavailable)');
 }
 expect(headlessPresentation(withObservation('termination_unconfirmed'),source,now,'UTC').label).toBe('Termination unconfirmed');
 expect(headlessPresentation(withObservation('stopping'),source,now,'UTC').label).toBe('Stopping');
 expect(headlessPresentation(withObservation('progressing'),source,now,'UTC').hint).toBe('Working · last event 5m 0s ago');
 expect(headlessPresentation(withObservation('no_recent_progress'),{...source,connected:false},now,'UTC')).toMatchObject({stale:true,label:headlessPresentation(withObservation('no_recent_progress'),source,now,'UTC').label});
});

it('shows the last confirmed activity and how long it has lasted',()=>{
 const source={connected:true,health:'healthy',observedAt:new Date(now).toISOString()};
 const observed=(observation:NonNullable<Session['execution_observation']>)=>headlessPresentation({...sandbox,execution_observation:observation},source,now,'UTC').hint;
 const tool={observation_state:'progressing',pending_boundary:'provider_tool_pending',pending_since:new Date(now-252_000).toISOString(),last_progress_at:new Date(now-252_000).toISOString()};
 expect(observed(tool)).toBe('Running a command · 4m 12s');
 expect(headlessPresentation({...sandbox,execution_observation:tool},{...source,observedAt:new Date(now+60_000).toISOString()},now+60_000,'UTC').hint).toBe('Running a command · 5m 12s');
 expect(observed({...tool,pending_since:new Date(now-2*3600_000-60_000).toISOString()})).toBe('Running a command · 2h 1m');
 // A long model request keeps its boundary even after the no-events warning.
 expect(observed({observation_state:'no_recent_progress',pending_boundary:'provider_model_request_pending',pending_since:new Date(now-360_000).toISOString()})).toBe('Waiting for the model · 6m 0s');
 expect(observed({observation_state:'progressing',pending_boundary:'provider_model_request_pending',pending_since:new Date(now-12_000).toISOString()})).toBe('Waiting for the model · 12s');
 expect(observed({observation_state:'no_recent_progress',pending_boundary:'provider_boundary_unobservable',last_progress_at:'2026-10-07T11:53:56Z'})).toBe('No agent events for 6 min (last confirmed 11:53:56 UTC)');
 expect(observed({observation_state:'progress_unavailable',pending_boundary:'provider_boundary_unobservable',last_progress_at:'2026-10-07T11:58:00Z'})).toBe('Observation unavailable — last confirmed event 11:58:00 UTC');
 expect(observed({observation_state:'progress_unavailable'})).toBe('Observation unavailable — last confirmed event unavailable');
 // A runtime without pending_since reports the boundary but not its start.
 expect(observed({observation_state:'progressing',pending_boundary:'provider_tool_pending',last_progress_at:'2026-10-07T11:58:00Z'})).toBe('Working · activity unknown');
 expect(observed({observation_state:'progressing'})).toBe('Working · activity unknown');
 expect(observed({...tool,observation_state:'termination_unconfirmed'})).toBe('Termination unconfirmed');
 expect(observed({...tool,observation_state:'stopping'})).toBe('Stopping');
 expect(headlessPresentation({...sandbox,active_executions:0,execution_observation:tool},source,now,'UTC').label).toBe('Idle');
});

it('tells background work from a turn, after what matters more',()=>{
 const source={connected:true,health:'healthy',observedAt:new Date(now).toISOString()};
 const view=(conversation_activity:Session['conversation_activity'],more:Partial<Session>={})=>apiSessionActivity({...sandbox,active_executions:1,conversation_activity,...more},source,now,'UTC');
 const background={kind:'background',label:'Background work',hint:'Background work'};
 expect(view({working:true,background:true})).toMatchObject(background);
 expect(view({working:false,background:true})).toMatchObject(background);
 expect(view({working:true,uncertain:true})).toMatchObject({kind:'working',label:'Working',hint:'Activity uncertain'});
 expect(view({working:false})).toMatchObject({kind:'idle',label:'Idle'});
 const observation={observation_state:'stopping'};
 expect(view({working:true,background:true},{execution_observation:observation})).toMatchObject({kind:'working',label:'Stopping'});
 expect(view({working:true,background:true},{status:'failed'})).toMatchObject({kind:'error'});
 expect(view({working:true,background:true},{status:'deleting'})).toMatchObject({label:'Closing'});
 expect(apiSessionActivity({...sandbox,conversation_activity:{working:true,background:true}},{...source,connected:false},now,'UTC')).toMatchObject({...background,stale:true});
});

it('uses the three workspace activity cases and preserves an explicit clear',()=>{
 const source={connected:true,health:'healthy',observedAt:new Date(now).toISOString()};
 const room={...sandbox,conversation_activity:{working:false}};
 expect(apiSessionActivity(room,source,now,'UTC').label).toBe('Idle');
 expect(apiSessionActivity({...room,conversation_activity:{working:null}},source,now,'UTC').label).toBe('Status unavailable');
 expect(mergeSessionProjection(room,sandbox).conversation_activity).toEqual({working:false});
 const standalone=mergeSessionProjection(room,{...sandbox,conversation_activity:null,execution_observation:null});
 expect(standalone.conversation_activity).toBeNull();
 expect(apiSessionActivity(standalone,source,now,'UTC').label).toBe('Working');
});
