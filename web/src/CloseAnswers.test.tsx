// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import './App.test.fixtures';
import { authenticatedFetch, jsonResponse, terminal } from './App.test.fixtures';
import { MantineProvider } from '@mantine/core';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import { App } from './App';
import { TabCloseDialog } from './TabCloseDialog';
import type { TabCloseOperation } from './api';

const question: TabCloseOperation = { operation_id: 'server-operation-distinct-from-request', session_id: 'sandbox-1', state: 'question', question: 'V1 deletion question', answers: ['delete','keep','delete_and_remember'], inspection_unavailable: true };
beforeEach(() => vi.stubGlobal('confirm', vi.fn(() => true)));

async function closeLastTab(handler: (path:string, init?:RequestInit) => Promise<ReturnType<typeof jsonResponse> | undefined>) {
 const tab = terminal('last-tab','Last tab');
 vi.stubGlobal('fetch', authenticatedFetch(async (path,init) => {
  if(path==='/v1/terminals/last-tab' && init?.method==='DELETE') return jsonResponse({terminal:{...tab,state:'ended',closed_at:new Date().toISOString()},close:question});
  return handler(path,init);
 },[tab]));
 render(<App/>);
 fireEvent.click(await screen.findByRole('button',{name:/Last tab/}));
 fireEvent.click(await screen.findByRole('button',{name:'Close tab'}));
 return screen.findByRole('dialog',{name:question.question});
}

it.each([['Delete','delete'],['Delete and remember','delete_and_remember']])('forwards V1 operation identity and %s, retrying a temporary failure',async(label,answer)=>{
 const bodies: unknown[]=[];
 let status=503;
 const dialog=await closeLastTab(async(path,init)=>{
  if(path.endsWith('/close-answers')) {
   bodies.push(JSON.parse(String(init?.body)));
   return status===503 ? jsonResponse({error:{code:'close_unavailable',message:'Temporarily unavailable'}},503) : jsonResponse({close:{...question,state:'deleting'}},status);
  }
 });
 fireEvent.click(within(dialog).getByRole('button',{name:label}));
 expect(await within(dialog).findByRole('alert')).toHaveTextContent('Temporarily unavailable');
 // Retry the same answer after the server becomes available.
 expect(screen.getByRole('dialog')).toBeVisible();
 status=202;
 fireEvent.click(within(dialog).getByRole('button',{name:label}));
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
 expect(bodies).toEqual(Array(2).fill({operation_id:question.operation_id,answer}));
});

it.each([404,409])('releases a stale question after HTTP %s with explicit deletion guidance',async(status)=>{
 const dialog=await closeLastTab(async(path)=>path.endsWith('/close-answers') ? jsonResponse({error:{code:'close_conflict',message:'Changed'}},status):undefined);
 fireEvent.click(within(dialog).getByRole('button',{name:'Delete'}));
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
 expect(screen.getByText(/The sandbox changed\. Check its status and use Delete sandbox/)).toBeVisible();
});

it('dismisses an unanswered question locally without silently choosing Keep',async()=>{
 const answers: unknown[]=[];
 const dialog=await closeLastTab(async(path,init)=>{
  if(path.endsWith('/close-answers')) {answers.push(init?.body);return jsonResponse({close:{...question,state:'kept'}})}
 });
 fireEvent.click(within(dialog).getByRole('button',{name:'Close'}));
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
 expect(answers).toEqual([]);
 expect(screen.getByRole('button',{name:/No open tabs/})).toBeVisible();
});

it('renders inspection failure and only the answers offered by V1',async()=>{
 const onAnswer=vi.fn().mockResolvedValue(undefined);
 render(<MantineProvider><TabCloseDialog operation={{...question,answers:['keep']}} onAnswer={onAnswer} onDismiss={vi.fn()}/></MantineProvider>);
 expect(screen.getByText('Unsaved work could not be inspected.')).toBeVisible();
 expect(screen.queryByRole('button',{name:'Delete'})).not.toBeInTheDocument();
 expect(screen.queryByRole('button',{name:'Delete and remember'})).not.toBeInTheDocument();
 fireEvent.click(screen.getByRole('button',{name:'Keep'}));
 await waitFor(()=>expect(onAnswer).toHaveBeenCalledWith('keep'));
});

it('does not invent a question when V1 automatically starts deletion',async()=>{
 const tab=terminal('auto-tab','Automatic tab');
 const requests: string[]=[];
 vi.stubGlobal('fetch',authenticatedFetch(async(path,init)=>{
  if(path==='/v1/terminals/auto-tab' && init?.method==='DELETE') {requests.push(path);return jsonResponse({terminal:{...tab,title:'Deletion accepted',state:'stopping'},close:{...question,state:'deleting',question:undefined,answers:undefined}},202)}
 },[tab]));
 render(<App/>);
 fireEvent.click(await screen.findByRole('button',{name:/Automatic tab/}));
 fireEvent.click(await screen.findByRole('button',{name:'Close tab'}));
 await within(screen.getByRole('navigation',{name:'Sessions'})).findByRole('button',{name:/Deletion accepted/});
 expect(requests).toHaveLength(1);
 expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
});

it('blocks dismissal while answering, then shows a network failure and permits dismissal',async()=>{
 let reject!: (error: unknown) => void;
 const response=new Promise<never>((_,fail)=>{reject=fail});
 const dialog=await closeLastTab(async(path)=>path.endsWith('/close-answers')?response:undefined);
 fireEvent.click(within(dialog).getByRole('button',{name:'Delete'}));
 expect(within(dialog).getByRole('button',{name:'Close'})).toBeDisabled();
 const scrim = dialog.closest('[data-dialog-layer]')!.querySelector('.mantine-Modal-overlay')!;
 fireEvent.click(scrim);
 expect(screen.getByRole('dialog')).toBeVisible();
 reject(new Error('Network offline'));
 expect(await within(dialog).findByRole('alert')).toHaveTextContent('Network offline');
 fireEvent.click(scrim);
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
});

it('retries an unchanged answer after a network failure',async()=>{
 const bodies:unknown[]=[];
 let fail=true;
 const dialog=await closeLastTab(async(path,init)=>{
  if(!path.endsWith('/close-answers'))return;
  bodies.push(JSON.parse(String(init?.body)));
  if(fail)throw new Error('Network offline');
  return jsonResponse({close:{...question,state:'deleted'}},200);
 });
 fireEvent.click(within(dialog).getByRole('button',{name:'Delete'}));
 expect(await within(dialog).findByRole('alert')).toHaveTextContent('Network offline');
 fail=false;
 fireEvent.click(within(dialog).getByRole('button',{name:'Delete'}));
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
 expect(bodies).toEqual(Array(2).fill({operation_id:question.operation_id,answer:'delete'}));
});
