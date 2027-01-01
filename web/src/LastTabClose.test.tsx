// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import './App.test.fixtures';
import { authenticatedFetch, jsonResponse, terminal } from './App.test.fixtures';
import { MantineProvider } from '@mantine/core';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import { App } from './App';
import { TabCloseDialog } from './TabCloseDialog';
import { api, type TabCloseOperation } from './api';

beforeEach(() => vi.stubGlobal("confirm", vi.fn(() => true)));

const question:TabCloseOperation={operation_id:'v1-operation',session_id:'sandbox-1',state:'question',question:'V1 asks whether to delete this sandbox',answers:['delete','keep','delete_and_remember'],inspection_unavailable:true};

it.each([false, true])('confirms before stopping a tab (force=%s), without promising retained files', async force => {
 const tab={...terminal('confirm-tab','Confirm tab'),...(force?{state:'stopping',close_operation_id:'close-key',cleanup_status:'unconfirmed'}:{})};
 const confirm=vi.fn((_prompt:string)=>false);
 vi.stubGlobal('confirm',confirm);
 const deleted:string[]=[];
 vi.stubGlobal('fetch',authenticatedFetch(async(path,init)=>{
  if(path.startsWith('/v1/terminals/confirm-tab')&&init?.method==='DELETE'){
   deleted.push(path);
   return jsonResponse({terminal:{...tab,state:'ended',closed_at:new Date().toISOString()},close:question});
  }
 },[tab]));
 render(<App/>);
 fireEvent.click(await screen.findByRole('button',{name:/Confirm tab/}));
 const close=await screen.findByRole('button',{name:force?'Force close':'Close tab'});
 fireEvent.click(close);
 expect(confirm).toHaveBeenCalledTimes(1);
 expect(deleted).toEqual([]);
 expect(confirm.mock.calls[0][0]).toContain('Processes in this tab will');
 expect(confirm.mock.calls[0][0]).not.toMatch(/files.*kept/i);
 confirm.mockReturnValue(true);
 fireEvent.click(close);
 expect(await screen.findByRole('dialog',{name:question.question})).toBeVisible();
 expect(deleted).toEqual([`/v1/terminals/confirm-tab${force?'?force=true':''}`]);
});

it('displays the V1 question after the last tab disappears and keeps the sandbox visible in both sidebar modes',async()=>{
 const tab=terminal('last-tab','Last tab');
 const answers:unknown[]=[];
 vi.stubGlobal('fetch',authenticatedFetch(async(path,init)=>{
  if(path==='/v1/terminals/last-tab'&&init?.method==='DELETE')return jsonResponse({terminal:{...tab,state:'ended',closed_at:new Date().toISOString()},close:question});
  if(path==='/v1/sessions/sandbox-1/close-answers'){answers.push(JSON.parse(String(init?.body)));return jsonResponse({close:{...question,state:'kept'}})}
 },[tab]));
 render(<App/>);
 fireEvent.click(await screen.findByRole('button',{name:/Last tab/}));
 fireEvent.click(await screen.findByRole('button',{name:'Close tab'}));
 const dialog=await screen.findByRole('dialog',{name:question.question});
 expect(within(dialog).getByRole('button',{name:'Delete and remember'})).toBeVisible();
 fireEvent.click(within(dialog).getByRole('button',{name:'Keep'}));
 await waitFor(()=>expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
 expect(answers).toEqual([{operation_id:question.operation_id,answer:'keep'}]);
 const empty=screen.getByRole('button',{name:/No open tabs/});
 fireEvent.click(empty);
 expect(await screen.findByRole('button',{name:'Delete sandbox'})).toBeVisible();
 fireEvent.click(screen.getByRole('button',{name:'Group by sandbox'}));
 expect(document.querySelector('[data-sandbox-id="sandbox-1"]')).toBeVisible();
 expect(screen.getByRole('button',{name:'Delete sandbox'})).toBeVisible();
});

it('counts every unsaved entry and shows the first 10, commits and stashes first, all of 11 on request',()=>{
 const report=(files:number)=>({clean:false,modified_files:Array.from({length:files},(_,index)=>`src/${'deep/'.repeat(20)}file-${index}.ts`),
  untracked_files:[],ignored_files:[],local_commits:['abc123 Keep local work'],stashes:['stash@{0}: WIP'],ahead_by:1,has_upstream:true,active_terminal:false,active_executions:0,active_file_writes:0});
 const view=render(<MantineProvider><TabCloseDialog operation={{...question,close_check:report(8)}} onAnswer={vi.fn()} onDismiss={vi.fn()}/></MantineProvider>);
 let list=screen.getByRole('list',{name:'Unsaved work: 10 entries'});
 expect(within(list).getAllByRole('listitem').map(item=>item.textContent?.slice(0,12))).toEqual(['Local commit','Stash: stash',...Array(8).fill('src/deep/dee')]);
 expect(screen.queryByRole('button',{name:/^Show /})).toBeNull();
 view.rerender(<MantineProvider><TabCloseDialog operation={{...question,close_check:report(9)}} onAnswer={vi.fn()} onDismiss={vi.fn()}/></MantineProvider>);
 list=screen.getByRole('list',{name:'Unsaved work: 11 entries'});
 expect(within(list).getAllByRole('listitem')).toHaveLength(10);
 const toggle=screen.getByRole('button',{name:'Show all 11'});
 expect(toggle).toHaveAttribute('aria-expanded','false');
 expect(toggle).toHaveAttribute('aria-controls',list.id);
 expect(list).toHaveAttribute('tabindex','0');
 fireEvent.click(toggle);
 expect(within(list).getAllByRole('listitem')).toHaveLength(11);
 expect(within(list).getByText(`src/${'deep/'.repeat(20)}file-8.ts`)).toBeInTheDocument();
 expect(toggle).toHaveAccessibleName('Show first 10');
 expect(toggle).toHaveAttribute('aria-expanded','true');
 fireEvent.click(toggle);
 expect(within(list).getAllByRole('listitem')).toHaveLength(10);
 // Collapsed, the commit and the stash stay; the last file is hidden again.
 expect(within(list).getByText('Local commit: abc123 Keep local work')).toBeInTheDocument();
 expect(within(list).getByText('Stash: stash@{0}: WIP')).toBeInTheDocument();
 expect(within(list).queryByText(`src/${'deep/'.repeat(20)}file-8.ts`)).toBeNull();
 // The answers stay in the dialog whatever the list shows.
 expect(screen.getByRole('button',{name:'Keep'})).toBeInTheDocument();
});

it('names the sandbox and its repository, and keeps the server question without a name',()=>{
 const sandbox={id:'sandbox-1',display_title:'Work',status:'ready',capabilities:[],created_at:'2026-12-30T10:00:00Z',repository_path:'atlas/contacts',
  display_identity:{name:'dubai',color_key:'g01',palette_version:1,background:'#d60000',foreground:'#fff'}};
 const dialog=(named:boolean)=><MantineProvider><TabCloseDialog sandbox={named?sandbox:{...sandbox,display_identity:undefined}} operation={question} onAnswer={vi.fn()} onDismiss={vi.fn()}/></MantineProvider>;
 const view=render(dialog(true));
 expect(screen.getByRole('dialog',{name:'Delete sandbox dubai with its last tab?'})).toBeVisible();
 expect(screen.getByText('atlas/contacts')).toBeVisible();
 expect(screen.getByRole('button',{name:'Keep'})).toBeVisible();
 view.rerender(dialog(false));
 expect(screen.getByRole('dialog',{name:question.question})).toBeVisible();
});

it('retries the same answer after a temporary error',async()=>{
 const onAnswer=vi.fn().mockRejectedValueOnce(new Error('Deletion unavailable')).mockResolvedValue(undefined);
 render(<MantineProvider><TabCloseDialog operation={question} onAnswer={onAnswer} onDismiss={vi.fn()}/></MantineProvider>);
 fireEvent.click(screen.getByRole('button',{name:'Delete and remember'}));
 expect(await screen.findByRole('alert')).toHaveTextContent('Deletion unavailable');
 fireEvent.click(screen.getByRole('button',{name:'Delete and remember'}));
 await waitFor(()=>expect(onAnswer).toHaveBeenCalledTimes(2));
 expect(onAnswer.mock.calls).toEqual([['delete_and_remember'],['delete_and_remember']]);
});

it('loads and changes the server account preference beside sign out',async()=>{
 vi.spyOn(api,'closePreferences').mockResolvedValue({delete_sandbox_on_last_tab:true});
 const save=vi.spyOn(api,'saveClosePreferences').mockResolvedValue({delete_sandbox_on_last_tab:false});
 vi.stubGlobal('fetch',authenticatedFetch());
 render(<App/>);
 fireEvent.click(await screen.findByRole('button',{name:/Settings/}));
 expect(screen.getByRole('tab',{name:'Account',selected:true})).toBeVisible();
 const checkbox=await screen.findByRole('switch',{name:'Delete sandbox when its last tab closes'});
 await waitFor(()=>expect(checkbox).toBeChecked());
 fireEvent.click(checkbox);
 await waitFor(()=>expect(checkbox).not.toBeChecked());
 expect(save).toHaveBeenCalledWith(false);
 expect(screen.getByRole('button',{name:'Sign out'})).toBeVisible();
});
