// @vitest-environment jsdom
import { fireEvent, render as renderComponent, screen, waitFor, cleanup, within } from '@testing-library/react';
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import type { ReactElement } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ClaudeConnection } from './ClaudeConnection';
import { api, APIError, type IntegrationStatus } from '../../api';
import { DateTimeProvider } from '../../ui/DateTime';

beforeEach(() => { vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })); });

const render = (view: ReactElement) => renderComponent(view, {
  wrapper: ({ children }) => <MantineProvider><DateTimeProvider timeZone="Europe/Berlin">{children}</DateTimeProvider></MantineProvider>,
});

afterEach(()=>{cleanup();vi.unstubAllGlobals();vi.restoreAllMocks();});
const status=(state:string,extra={})=>({gitlab:false,codex_connection:{can_launch: false, state:'not_connected'},claude_connection:{can_launch: false, state,revision:1,...extra}} as IntegrationStatus);

describe('Claude connection facts and explicit check',()=>{
 it('offers the check after delivery and uses the manual endpoint once',async()=>{
  const check=vi.spyOn(api,'checkClaudeConnection').mockResolvedValue(undefined);
  const changed=vi.fn().mockResolvedValue(undefined);
  render(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
  fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
  expect(within(screen.getByRole('dialog', {name: 'Claude Code'})).getByText('Token saved and delivered')).toBeVisible();
  expect(check).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button',{name:'Check connection'}));
  await waitFor(()=>expect(changed).toHaveBeenCalledOnce());
  expect(check).toHaveBeenCalledOnce();
 });
 it('keeps the saved credential and explains failed delivery',()=>{
  render(<ClaudeConnection status={status('publication_failed',{reason:'publication_failed'})} onChanged={async()=>{}}/>);
  fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
  expect(screen.queryByRole('button',{name:'Check connection'})).toBeNull();
  expect(screen.queryByLabelText('Subscription token')).toBeNull();
  expect(screen.getByText('Credentials saved')).toBeVisible();
  expect(screen.queryByText(/Last checked/)).toBeNull();
  expect(screen.getByRole('status').textContent).toContain('retry automatically');
 });
 it('receives progress and final result through parent stream projections',()=>{
  const {rerender}=render(<ClaudeConnection status={status('saved',{published:true,check_running:true,check_stage:'request'})} onChanged={async()=>{}}/>);
  fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
  expect((screen.getByRole('button',{name:'Check connection'}) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByRole('status').textContent).toContain('Checking');
  rerender(<ClaudeConnection status={status('verified',{published:true,checked_at:'2026-10-27T12:00:00Z'})} onChanged={async()=>{}}/>);
  expect(within(screen.getByRole('dialog', {name: 'Claude Code'})).getByText('Connected')).toBeVisible();
  expect(screen.getByText(/Last checked/)).toBeTruthy();
  expect(screen.getByText("2026-10-27 13:00")).toBeVisible();
 });
 it('allows retry after rejection and distinguishes quota failure',()=>{
  const {rerender}=render(<ClaudeConnection status={status('reconnect_required',{published:true})} onChanged={async()=>{}}/>);
  fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
  expect((screen.getByRole('button',{name:'Check connection'}) as HTMLButtonElement).disabled).toBe(false);
  expect(screen.getByText('Credentials saved')).toBeVisible();
  expect(screen.queryByLabelText('Subscription token')).toBeNull();
  rerender(<ClaudeConnection status={status('check_failed',{published:true,reason:'rate_limited'})} onChanged={async()=>{}}/>);
  expect(screen.getByRole('status').textContent).toContain('subscription usage limit');
  expect(screen.queryByText('Token rejected')).toBeNull();
 });
});

it('saves context defaults and keeps the selected base when auto compact is disabled',async()=>{
 const save=vi.spyOn(api,'setClaudeContext').mockResolvedValue(undefined);
 render(<ClaudeConnection status={status('not_connected')} onChanged={async()=>{}}/>);
 fireEvent.click(screen.getByRole("button", { name: "Connect Claude Code" }));
 expect((screen.getByLabelText('Threshold (tokens)') as HTMLInputElement).value).toBe('400000');
 fireEvent.click(screen.getByRole('button',{name:'Save context settings'}));
 await waitFor(()=>expect(save).toHaveBeenCalledWith({auto_compact:true,threshold:400000,percentage_base:'threshold'}));
 await waitFor(()=>expect((screen.getByRole('button',{name:'Save context settings'}) as HTMLButtonElement).disabled).toBe(false));
 fireEvent.click(screen.getByRole('radio', {name:'Model context window'}));
 fireEvent.click(screen.getByLabelText('Automatic compact threshold'));
 expect((screen.getByRole('radio', {name:'Model context window'}) as HTMLInputElement).checked).toBe(true);
 expect((screen.getByLabelText('Threshold (tokens)') as HTMLInputElement).disabled).toBe(true);
 fireEvent.click(screen.getByRole('button',{name:'Save context settings'}));
 await waitFor(()=>expect(save).toHaveBeenLastCalledWith({auto_compact:false,threshold:400000,percentage_base:'window'}));
});

it('keeps unsaved context edits across unrelated status updates and adopts newly saved values otherwise',()=>{
 const saved={auto_compact:true,threshold:400000,percentage_base:'threshold' as const};
 const view=(context_settings:typeof saved,state='saved')=><ClaudeConnection status={status(state,{published:true,context_settings})} onChanged={async()=>{}}/>;
 const {rerender}=render(view(saved));
 fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
 const threshold=()=>(screen.getByLabelText('Threshold (tokens)') as HTMLInputElement).value;
 rerender(view({...saved,threshold:500000}));
 expect(threshold()).toBe('500000');
 fireEvent.change(screen.getByLabelText('Threshold (tokens)'),{target:{value:'600000'}});
 rerender(view({...saved,threshold:500000},'verified'));
 expect(threshold()).toBe('600000');
 rerender(view({...saved,threshold:700000},'verified'));
 expect(threshold()).toBe('600000');
});

it('reports saved settings with pending delivery on 503 and refreshes the status',async()=>{
 vi.spyOn(api,'setClaudeContext').mockRejectedValue(new APIError({status:503,code:'delivery_pending',body:{},message:'saved'}));
 const changed=vi.fn().mockResolvedValue(undefined);
 render(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
 fireEvent.click(screen.getByRole('button',{name:'Save context settings'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Context settings saved. Delivery is pending and retries automatically.'));
 expect(changed).toHaveBeenCalledOnce();
});

it('reports an unconfirmed context save and reads it again',async()=>{
 vi.spyOn(api,'setClaudeContext').mockRejectedValue(new APIError({status:503,code:'dependency_unavailable',body:{},message:'unavailable'}));
 const changed=vi.fn().mockResolvedValue(undefined);
 render(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
 fireEvent.click(screen.getByRole('button',{name:'Save context settings'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Could not confirm that the context settings were saved. Check them and try again.'));
 expect(changed).toHaveBeenCalledOnce();
});

it('reports a refused context save without reading it again',async()=>{
 vi.spyOn(api,'setClaudeContext').mockRejectedValue(new APIError({status:400,code:'invalid_claude_context',body:{},message:'invalid'}));
 const changed=vi.fn().mockResolvedValue(undefined);
 render(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
 fireEvent.click(screen.getByRole('button',{name:'Save context settings'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Could not save context settings. Try again.'));
 expect(changed).not.toHaveBeenCalled();
});

it('tells an unconfirmed token save from a refused one and settles it by the state',async()=>{
 const save=vi.spyOn(api,'connectClaude').mockRejectedValueOnce(new APIError({status:400,code:'invalid_claude_token',body:{},message:'invalid'}))
  .mockRejectedValue(new APIError({status:503,code:'dependency_unavailable',body:{},message:'unavailable'}));
 const changed=vi.fn().mockResolvedValue(undefined);
 const {rerender}=render(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Connect Claude Code" }));
 fireEvent.change(screen.getByLabelText('Subscription token'),{target:{value:'secret'}});
 fireEvent.click(screen.getByRole('button',{name:'Save token'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Could not update Claude connection. Try again.'));
 expect(changed).not.toHaveBeenCalled();
 await waitFor(()=>expect(screen.getByRole('button',{name:'Save token'})).toBeEnabled());
 fireEvent.click(screen.getByRole('button',{name:'Save token'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Could not confirm that the Claude token was saved. Check the status and try again.'));
 expect(changed).toHaveBeenCalledOnce();
 expect(save).toHaveBeenCalledTimes(2);
 rerender(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 expect(screen.queryByRole('alert')).toBeNull();
 rerender(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 expect(screen.getByLabelText('Subscription token')).toHaveValue('');
 expect(screen.queryByRole('alert')).toBeNull();
});

it('drops the doubt when the token shows as saved before the answer fails',async()=>{
 let fail!:(reason:unknown)=>void;
 vi.spyOn(api,'connectClaude').mockReturnValue(new Promise((_,reject)=>{fail=reject;}));
 const changed=vi.fn().mockResolvedValue(undefined);
 const {rerender}=render(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Connect Claude Code" }));
 fireEvent.change(screen.getByLabelText('Subscription token'),{target:{value:'secret'}});
 fireEvent.click(screen.getByRole('button',{name:'Save token'}));
 rerender(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 fail(new TypeError('Failed to fetch'));
 await waitFor(()=>expect(changed).toHaveBeenCalledOnce());
 await waitFor(()=>expect(screen.getByRole('button',{name:'Check connection'})).toBeEnabled());
 expect(screen.queryByRole('alert')).toBeNull();
 // Disconnected in another tab: the old doubt is not news again.
 rerender(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 expect(screen.getByLabelText('Subscription token')).toBeVisible();
 expect(screen.queryByRole('alert')).toBeNull();
});

it('drops the doubt about a disconnect for good once the state shows it',async()=>{
 vi.spyOn(api,'disconnectIntegration').mockRejectedValue(new TypeError('Failed to fetch'));
 const changed=vi.fn().mockResolvedValue(undefined);
 const {rerender}=render(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Manage Claude Code" }));
 fireEvent.click(screen.getByRole('button',{name:'Disconnect'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toContain('Could not confirm that Claude was disconnected.'));
 rerender(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 rerender(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 expect(screen.queryByRole('alert')).toBeNull();
});

it('keeps a refused token in view when another tab saves one meanwhile, until the next action',async()=>{
 vi.spyOn(api,'connectClaude').mockRejectedValue(new APIError({status:400,code:'invalid_claude_token',body:{},message:'invalid'}));
 vi.spyOn(api,'checkClaudeConnection').mockResolvedValue(undefined);
 const changed=vi.fn().mockResolvedValue(undefined);
 const {rerender}=render(<ClaudeConnection status={status('not_connected')} onChanged={changed}/>);
 fireEvent.click(screen.getByRole("button", { name: "Connect Claude Code" }));
 fireEvent.change(screen.getByLabelText('Subscription token'),{target:{value:'refused'}});
 fireEvent.click(screen.getByRole('button',{name:'Save token'}));
 await waitFor(()=>expect(screen.getByRole('alert').textContent).toBe('Could not update Claude connection. Try again.'));
 await waitFor(()=>expect(screen.getByRole('button',{name:'Save token'})).toBeEnabled());
 rerender(<ClaudeConnection status={status('saved',{published:true})} onChanged={changed}/>);
 expect(screen.getByRole('alert').textContent).toBe('Could not update Claude connection. Try again.');
 fireEvent.click(screen.getByRole('button',{name:'Check connection'}));
 await waitFor(()=>expect(screen.queryByRole('alert')).toBeNull());
});

it('reveals the subscription token input only after an uncertain disconnect is read back', async () => {
  vi.spyOn(api, 'disconnectIntegration').mockRejectedValue(new TypeError('Failed to fetch'));
  let finishReadBack!: () => void;
  const readBack = new Promise<void>(resolve => { finishReadBack = resolve; });
  const changed = vi.fn().mockReturnValue(readBack);
  const { rerender } = render(<ClaudeConnection status={status('reconnect_required', { published: true })} onChanged={changed} />);
  fireEvent.click(screen.getByRole('button', { name: 'Manage Claude Code' }));
  fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }));
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(screen.getByText('Credentials saved')).toBeVisible();
  expect(screen.queryByLabelText('Subscription token')).toBeNull();
  rerender(<ClaudeConnection status={status('not_connected')} onChanged={changed} />);
  finishReadBack();
  expect(await screen.findByLabelText('Subscription token')).toBeVisible();
  expect(screen.queryByText('Credentials saved')).toBeNull();
});
