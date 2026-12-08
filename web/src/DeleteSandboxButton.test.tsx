// @vitest-environment jsdom
import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DeleteSandboxButton } from './DeleteSandboxButton';
import type { Session } from './api';

const sandbox = { id:'deleting', status:'checking_close', deletion_phase:'close_admission', operation_id:'delete-1' } as Session;
beforeEach(()=>vi.useFakeTimers());
afterEach(()=>{cleanup();vi.useRealTimers();});
describe('Force delete escape',()=>{
  it('waits at most 15 seconds across phase changes and page reload',()=>{
    const requested=new Date().toISOString();
    const props={onDelete:vi.fn(),sandbox:{...sandbox,deletion_requested_at:requested}};
    const view=render(<DeleteSandboxButton {...props}/>);
    expect((screen.getByRole('button') as HTMLButtonElement).disabled).toBe(true);
    act(()=>vi.advanceTimersByTime(10_000));
    view.rerender(<DeleteSandboxButton {...props} sandbox={{...props.sandbox,deletion_phase:'reopen_admission'}}/>);
    act(()=>vi.advanceTimersByTime(5_000));
    expect((screen.getByRole('button',{name:'Force delete'}) as HTMLButtonElement).disabled).toBe(false);
    view.unmount();
    render(<DeleteSandboxButton {...props}/>);
    expect((screen.getByRole('button',{name:'Force delete'}) as HTMLButtonElement).disabled).toBe(false);
  });
  it('offers force immediately on an error and gives legacy records a bounded wait',()=>{
    const view=render(<DeleteSandboxButton sandbox={{...sandbox,deletion_error:'runtime_unavailable'}} onDelete={()=>{}}/>);
    expect((screen.getByRole('button',{name:'Force delete'}) as HTMLButtonElement).disabled).toBe(false);
    view.rerender(<DeleteSandboxButton sandbox={{...sandbox,id:'old'}} onDelete={()=>{}}/>);
    act(()=>vi.advanceTimersByTime(15_000));
    expect((screen.getByRole('button',{name:'Force delete'}) as HTMLButtonElement).disabled).toBe(false);
  });
});
