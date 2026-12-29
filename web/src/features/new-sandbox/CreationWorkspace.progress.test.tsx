// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MantineProvider } from '@mantine/core';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { Session } from '../../api';
import { CreationWorkspace, creationProgress, creationStage } from './CreationWorkspace';
import { mergeSessionProjection } from '../../sessionProjection';
const mounted = vi.hoisted(() => ({count: 0, ready: undefined as undefined | (()=>void)}));
vi.mock('../../Terminal', () => ({Terminal: ({onDisplayReady}: {onDisplayReady:()=>void}) => {mounted.count++;mounted.ready=onDisplayReady;return <div data-testid="normal-terminal"/>}}));
const creation:any={key:'key',owner:'owner',sessionId:'session',state:'accepted',draft:{launch:'terminal',repository:'',profile:{id:'default',revision:1}}};
const session:any={id:'session',status:'provisioning',ready_for_work:false,provisioning:{operation_id:'provision-session',revision:5,state:'running',stage:'preparing_services',substage:'ensure_service_network',service_id:'mongo',request_accepted:true,attempt:2,max_attempts:3}};
const props={creation,repositories:[],onResource:vi.fn(),onDisplayReady:vi.fn(),onCancel:vi.fn(),onOpenResources:vi.fn()};
beforeEach(()=>{mounted.count=0;mounted.ready=undefined;vi.stubGlobal('matchMedia',vi.fn().mockReturnValue({matches:false,addEventListener:vi.fn(),removeEventListener:vi.fn()}))});
afterEach(()=>{cleanup();vi.unstubAllGlobals();vi.clearAllMocks()});
function show(value:Session, extra={}){return render(<MantineProvider><CreationWorkspace {...props} session={value} {...extra}/></MantineProvider>)}
it.each([['preparing_services','Starting MongoDB…'],['cloning_repository','Cloning repository…'],['project_preparation','Installing project dependencies…'],['finishing_setup','Finishing setup…'],['starting_terminal','Starting terminal…'],['starting_codex','Starting Codex…']])('has one progress, stage and Cancel for %s', (stage,label)=>{
 show({...session,provisioning:{...session.provisioning,stage}});
 expect(screen.getByRole('heading',{name:label})).toBeVisible();expect(screen.getAllByRole('progressbar')).toHaveLength(1);expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuemin','0');expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuemax','100');expect(Number(screen.getByRole('progressbar').getAttribute('aria-valuenow'))).toBeLessThan(100);expect(screen.getAllByRole('button')).toHaveLength(1);fireEvent.click(screen.getByRole('button',{name:'Cancel'}));expect(props.onCancel).toHaveBeenCalledOnce();
 expect(screen.queryByText(/Open terminal|Show.*output|Retry setup|Cancel setup|Edit settings|Delete sandbox|attempt \d/)).toBeNull();
});
it('stops animation and shows only a sanitized failure line',()=>{
 show({...session,status:'ready',project_preparation:{state:'failed'} as any,provisioning:{...session.provisioning,state:'failed',stage:'failed',reason_code:'npm_registry_unauthorized',message:'token=private',cleanup_pending:true}});
 expect(screen.getByRole('heading',{name:'Could not install project dependencies: the npm registry rejected access.'})).toBeVisible();expect(screen.getByRole('progressbar')).not.toHaveAttribute('data-animated');expect(screen.getAllByRole('button')).toHaveLength(1);expect(screen.queryByText(/token=|cleanup|failed$/i)).toBeNull();
});
it('names the maximum that refused a creation and opens Resources',()=>{
 const refused={...creation,state:'failed',sessionId:undefined,error:'Sandbox limit reached',sandboxLimit:32};
 const view=render(<MantineProvider><CreationWorkspace {...props} creation={refused}/></MantineProvider>);
 expect(screen.getByRole('heading',{name:'No room for a new sandbox: the maximum of 32 is reached.'})).toBeVisible();
 fireEvent.click(screen.getByRole('button',{name:'Open Resources'}));expect(props.onOpenResources).toHaveBeenCalledOnce();
 view.rerender(<MantineProvider><CreationWorkspace {...props} creation={{...refused,sandboxLimit:100}}/></MantineProvider>);
 expect(screen.getByText('Delete a sandbox you no longer need.')).toBeVisible();expect(screen.queryByRole('button',{name:'Open Resources'})).toBeNull();
 view.rerender(<MantineProvider><CreationWorkspace {...props} creation={{...refused,sandboxLimit:undefined}}/></MantineProvider>);
 expect(screen.getByRole('heading',{name:'Sandbox creation failed.'})).toBeVisible();expect(screen.queryByRole('button',{name:'Open Resources'})).toBeNull();
});
it('keeps cancellation above a late Ready and never attaches its terminal',()=>{
 show({...session,status:'ready',ready_for_work:true,provisioning:{...session.provisioning,state:'ready',stage:'ready'}},{creation:{...creation,cancelRequested:true},terminal:{id:'initial'}});
 expect(screen.getByRole('heading',{name:'Canceling…'})).toBeVisible();expect(screen.getByRole('button',{name:'Cancel'})).toBeDisabled();expect(screen.queryByTestId('normal-terminal')).toBeNull();
});
it('mounts the normal Terminal only after preparation and retains it through display readiness',async()=>{
 const terminal:any={id:'initial',title:'Terminal'}, view=show({...session,status:'ready'}, {terminal});
 expect(screen.queryByTestId('normal-terminal')).toBeNull();
 view.rerender(<MantineProvider><CreationWorkspace {...props} session={{...session,status:'ready',ready_for_work:true}} terminal={terminal}/></MantineProvider>);
 await waitFor(()=>expect(screen.getByTestId('normal-terminal')).toBeVisible());expect(screen.getByRole('heading',{name:'Connecting to terminal…'})).toBeVisible();expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuenow','95');
 fireEvent.click(document.createElement('button'));mounted.ready!();await waitFor(()=>expect(screen.queryByRole('progressbar')).toBeNull());expect(props.onDisplayReady).toHaveBeenCalledOnce();expect(screen.getByTestId('normal-terminal')).toBeVisible();
});
it('keeps failed and deletion lifecycles through late Workspace and isolates accepted operations',()=>{
 const failed:Session={...session,status:'failed',provisioning:{...session.provisioning,revision:8,stage:'failed',state:'failed'}};
 expect(mergeSessionProjection(failed,session)).toBe(failed);expect(mergeSessionProjection(failed,{...session,provisioning:{...session.provisioning,revision:99,operation_id:'another-operation'}})).toBe(failed);expect(mergeSessionProjection(failed,{...session,id:'another-session'}).id).toBe('another-session');
 const deleting:Session={...failed,status:'deleting',provisioning:{...failed.provisioning!,revision:9,state:'canceling'}};
 expect(mergeSessionProjection(deleting,{...session,status:'ready',provisioning:{...session.provisioning,revision:9}})).toBe(deleting);
});

it('fills from confirmed stages and restores the same value without a browser draft',()=>{
 expect(creationProgress({...creation,sessionId:undefined},undefined,false,false)).toBe(0);
 const stages=['resolving_tools','preparing_services','creating_workspace','preparing_workspace','cloning_repository','starting_initial_tab','project_preparation','finishing_setup'];
 const values=stages.map(stage=>creationProgress(creation,{...session,provisioning:{...session.provisioning,stage}},false,false));
 expect(values).toEqual([5,25,35,45,55,55,65,80]);
 const installing={...session,status:'ready',project_preparation:{state:'running',phase:'installing',context_confirmed:true},provisioning:{...session.provisioning,stage:'project_preparation'}} as Session;
 const value=creationProgress(creation,installing,false,false);
 expect(value).toBe(65);
 expect(creationProgress({...creation,key:'recovered'},structuredClone(installing),false,false)).toBe(value);
 expect(creationProgress(creation,{...installing,provisioning:{...installing.provisioning!,state:'retry_wait',attempt:3,next_retry_at:'2099-01-01T00:00:00Z'}},false,false)).toBe(value);
 const ready:Session={...installing,ready_for_work:true,provisioning:{...installing.provisioning!,state:'ready',stage:'ready'}};
 expect(creationProgress(creation,ready,false,false)).toBe(90);
 expect(creationProgress(creation,ready,true,false)).toBe(95);
 expect(creationProgress(creation,ready,true,true)).toBe(100);
 expect(creationProgress({...creation,cancelRequested:true},ready,true,true)).toBeLessThan(100);
 expect(creationProgress(creation,{...ready,status:'failed'},true,true)).toBeLessThan(100);
});
it('renders a stable left-anchored fill during waits, errors and cancellation',()=>{
 const installing={...session,status:'ready',project_preparation:{state:'running',phase:'installing',context_confirmed:true},provisioning:{...session.provisioning,stage:'project_preparation'}} as Session;
 const view=show(installing);
 const check=()=>{const bar=screen.getByRole('progressbar');expect(bar).toHaveAttribute('aria-valuenow','65');expect(bar).toHaveAttribute('aria-valuetext',screen.getByRole('heading',{level:2}).textContent);expect(bar.firstChild).toHaveStyle({width:'65%'});};
 check();
 view.rerender(<MantineProvider><CreationWorkspace {...props} session={{...installing,provisioning:{...installing.provisioning!,state:'retry_wait',attempt:3}}}/></MantineProvider>);check();
 view.rerender(<MantineProvider><CreationWorkspace {...props} session={{...installing,provisioning:{...installing.provisioning!,state:'failed'}}}/></MantineProvider>);check();
 view.rerender(<MantineProvider><CreationWorkspace {...props} creation={{...creation,cancelRequested:true}} session={{...installing,provisioning:{...installing.provisioning!,stage:'canceling'}}}/></MantineProvider>);check();
});

it('does not treat accepted project setup as completed installation',()=>{
 const accepted={...session,status:'ready',project_preparation:{state:'running',phase:'accepted',context_confirmed:true},provisioning:{...session.provisioning,stage:'finishing_setup',workspace_prepared:true}} as Session;
 show(accepted);
 expect(screen.getByRole('heading',{name:'Preparing project…'})).toBeVisible();
 expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuenow','55');
 expect(creationProgress(creation,{...accepted,project_preparation:{...accepted.project_preparation!,phase:'installing'},provisioning:{...accepted.provisioning!,stage:'project_preparation'}},false,false)).toBe(65);
 for (const [stage, label] of [['cloning_repository','Cloning repository…'],['preparing_tools','Preparing environment…']]) {
  expect(creationStage(creation,{...accepted,project_preparation:{state:'pending'} as any,provisioning:{...accepted.provisioning!,stage}},false,false)).toBe(label);
 }
});

it('keeps runtime verification below context publication for a new empty Sandbox',()=>{
 const verifying={...session,project_preparation:{state:'not_configured',context_confirmed:false},provisioning:{...session.provisioning,stage:'starting_initial_tab',tools_ready:true,workspace_started:true,workspace_prepared:true}} as Session;
 show(verifying);
 expect(screen.getByRole('heading',{name:'Checking environment…'})).toBeVisible();
 expect(screen.getByRole('progressbar')).toHaveAttribute('aria-valuenow','55');
 const publishing={...verifying,status:'ready',provisioning:{...verifying.provisioning!,stage:'finishing_setup'}} as Session;
 expect(creationProgress(creation,publishing,false,false)).toBe(80);
 expect(creationProgress(creation,{...publishing,ready_for_work:true},false,false)).toBe(90);
});
