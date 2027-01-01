// @vitest-environment jsdom
import { MantineProvider } from '@mantine/core'
import { fireEvent, render, screen } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { ActivityIndicator, AgentMetadataLine, SessionActivityIndicator, tabPresentation } from './AgentStatus'
import type { TerminalResource } from './api'

const tab = (overrides: Partial<TerminalResource> = {}): TerminalResource => ({
  id: 'terminal', session_id: 'sandbox', generation: 1, title: 'Codex', launch_kind: 'codex',
  argv: ['codex'], working_dir: '/workspace/repo', environment: [], state: 'running',
  controller_epoch: 0, display_state: 'live', runtime_incarnation: 'runtime', ...overrides,
})

it.each(['idle','working','needs_input','error','unknown'] as const)('preserves stale %s text with a grey indicator', activity=>{
 const value=tab({agent:{kind:'codex',activity,revision:1,pending_input_count:0}});
 const current=tabPresentation(value);
 const stale={...value,transport_stale:true};
 expect(tabPresentation(stale)).toMatchObject({...current,stale:true});
 const {unmount}=render(<ActivityIndicator tab={stale}/>);
 expect(screen.getByRole('img',{name:current.label}).className).toBe('activity-indicator unknown');
 unmount();
});

it('names background work, shows its hint and greys it once the connection is stale',async()=>{
 vi.stubGlobal('matchMedia',()=>({matches:false,addEventListener:vi.fn(),removeEventListener:vi.fn()}));
 const view={kind:'background',label:'Background work',hint:'Background work'} as const;
 const {rerender}=render(<MantineProvider><SessionActivityIndicator view={view}/></MantineProvider>);
 const icon=screen.getByRole('img',{name:'Background work'});
 expect(icon.className).toBe('activity-indicator background');
 expect(icon.children).toHaveLength(9);
 fireEvent.mouseEnter(icon);
 expect((await screen.findByRole('tooltip')).textContent).toBe('Background work');
 rerender(<MantineProvider><SessionActivityIndicator view={{...view,stale:true}}/></MantineProvider>);
 expect(screen.getByRole('img',{name:'Background work'}).className).toBe('activity-indicator unknown');
 vi.unstubAllGlobals();
});

describe('Codex tab presentation', () => {
  it.each([
    ['idle', 'Idle', 'idle'], ['working', 'Working', 'working'],
    ['needs_input', 'Needs input', 'needs-input'], ['error', 'Codex error', 'error'],
  ] as const)('maps %s independently from terminal lifecycle', (activity, label, kind) => {
    expect(tabPresentation(tab({ agent: { kind: 'codex', activity, revision: 3, pending_input_count: activity === 'needs_input' ? 2 : 0, observed_at: new Date().toISOString() } }))).toMatchObject({ label, kind })
  })

  it('gives lifecycle and server observation state priority over activity', () => {
    expect(tabPresentation(tab({ state: 'stopping', agent: { kind: 'codex', activity: 'working', revision: 1, pending_input_count: 0 } })).label).toBe('Closing…')
	vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-09-12T00:00:10Z'))
    expect(tabPresentation(tab({ agent: { kind: 'codex', activity: 'unknown', revision: 1, pending_input_count: 0, status_reason: 'Agent observation is unavailable', status_reason_code: 'observer_stale' } })).label).toBe('Agent observation is unavailable')
    vi.useRealTimers()
  })

  it('renders an accessible stable indicator and visible model plus effort', () => {
    const value = tab({ agent: { kind: 'codex', activity: 'needs_input', model: 'gpt-6-astra', effort: 'high', revision: 4, pending_input_count: 1, observed_at: new Date().toISOString() } })
    render(<><ActivityIndicator tab={value} /><AgentMetadataLine tab={value} /></>)
    expect(screen.getByRole('img', { name: 'Needs input' }).textContent).toBe('!')
    expect(screen.getByText('gpt-6-astra')).toBeTruthy()
    expect(screen.getByText('high')).toBeTruthy()
  })

  it('labels the protocol default effort for people rather than exposing an empty value', () => {
    const value = tab({ agent: { kind: 'codex', activity: 'idle', model: 'gpt-6-astra', effort: 'default', revision: 4, pending_input_count: 0, observed_at: new Date().toISOString() } })
    render(<AgentMetadataLine tab={value} />)
    expect(screen.getByText('Default')).toBeTruthy()
  })

  it('shows an unavailable observer state directly without scanning', () => {
 const value=tab({agent:{kind:'codex',activity:'unknown',model:'gpt-5',effort:'high',revision:4,pending_input_count:0,observer_state:'degraded',status_reason:'Observer unavailable',status_reason_code:'observer_unavailable'}});
 expect(tabPresentation(value)).toMatchObject({label:'Observer unavailable',kind:'unknown'});
 render(<ActivityIndicator tab={value}/>);expect(screen.getByRole('img',{name:'Observer unavailable'})).toBeTruthy();
 })})

it('bounds Closing without pretending the process is gone',()=>{
 const now=Date.now();
 const view=tabPresentation(tab({state:'stopping',stop_requested_at:new Date(now-10_001).toISOString()}),now);
 expect(view.label).toBe('Cleanup unconfirmed');
 expect(view.kind).toBe('error');
});

it('uses Manager freshness for Claude instead of browser observation age',()=>{
 const before=Date.now();
 const value=tab({launch_kind:'claude',agent:{kind:'claude',activity:'idle',revision:7,pending_input_count:0,observed_at:new Date(before).toISOString()}});
 expect(tabPresentation(value,before).label).toBe('Idle');
 const refreshed={...value,agent:{...value.agent!,observed_at:new Date(before+10_000).toISOString()}};
 expect(refreshed.agent.revision).toBe(value.agent!.revision);
 expect(tabPresentation(refreshed,before+10_000).label).toBe('Idle');
 expect(tabPresentation(value,before+60_000).label).toBe('Idle');
 expect(tabPresentation({...value,transport_stale:true},before+60_000)).toMatchObject({label:'Idle',kind:'idle',stale:true});
 expect(tabPresentation({...value,agent:{...value.agent!,activity:'unknown',status_reason:'Agent observation is unavailable',status_reason_code:'observer_stale'}},before+60_000).label).toBe('Agent observation is unavailable');
});
