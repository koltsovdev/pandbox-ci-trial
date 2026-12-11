// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type RecentConversationConfiguration } from '../../api'
import { saveAccepted } from './preferences'
import { NewSandboxDialog, type SandboxLaunchSelection } from './NewSandboxDialog'

const agent = {kind: 'codex' as const, model: 'model', effort: 'low'};
const recent = (fields: Partial<RecentConversationConfiguration>): RecentConversationConfiguration =>
  ({participants: [{role: 'primary', agent}], succeeded_at: '2026-12-08T10:00:00Z', ...fields});

async function openDialog(configurations: RecentConversationConfiguration[], retryLaunch?: SandboxLaunchSelection) {
  vi.mocked(api.recentConversationConfigurations).mockResolvedValue({configurations});
  const onCreate = vi.fn();
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened onCancel={vi.fn()} onCreate={onCreate} retryLaunch={retryLaunch}
    integrations={{gitlab: false, codex_connection: {can_launch: true, state: 'connected', generation: 'g', revision: 1,
      fresh_for_ms: 120_000, client_observed_at: performance.now()}}} /></MantineProvider>);
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  const group = screen.getByRole('radiogroup', {name: 'Messenger'});
  const position = (name: string) => screen.getByRole('radio', {name});
  return {onCreate, group, position, create: () => fireEvent.click(screen.getByRole('button', {name: 'Create sandbox'}))};
}

describe('NewSandboxDialog messenger', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
    HTMLElement.prototype.scrollIntoView = vi.fn();
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    vi.spyOn(api, 'recentRepositories').mockResolvedValue({repositories: []});
    vi.spyOn(api, 'recentConversationConfigurations').mockResolvedValue({configurations: []});
    vi.spyOn(api, 'agents').mockResolvedValue({agents: {
      codex: {can_launch: true, reason: '', label: 'Codex', models: [{id: 'model', label: 'Model', supports_effort: true}], efforts: [{id: 'low', label: 'Low'}]},
    }});
    vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ server_time: new Date().toISOString(), profiles: [{ id: 'default', name: 'Default', revision: 1, definition: { tools: [{ id: 'codex', selector: { kind: 'latest' } }], services: [] }, status: 'ready', desired: { environment_fingerprint: 'fixture', workspace_image: 'fixture', tools: [], services: [] }, ready: { environment_fingerprint: 'fixture', workspace_image: 'fixture', valid_until: new Date(Date.now() + 120_000).toISOString(), tools: [{ id: 'codex', version: '0.155.0' }], services: [] } }] })
  })
  afterEach(() => { cleanup(); localStorage.clear(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

  it('defaults to Off without an earlier sandbox and sends the chosen position', async () => {
    const {onCreate, position, create} = await openDialog([]);
    expect(screen.getByText('Lets the agent message other sandboxes.')).toBeVisible();
    expect(position('Off')).toHaveAttribute('aria-checked', 'true');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: agent, messenger: 'off'}));
    fireEvent.click(position('All'));
    expect(position('All')).toHaveAttribute('aria-checked', 'true');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: agent, messenger: 'all'}));
  });

  it('takes the newest create as the default', async () => {
    const {onCreate, position, create} = await openDialog([recent({messenger: true}), recent({messenger: false})]);
    expect(position('All')).toHaveAttribute('aria-checked', 'true');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'all'}));
  });

  it('never widens This project to All without a repository', async () => {
    const {onCreate, group, position, create} = await openDialog([recent({messenger: false, messenger_scope: 'project'})]);
    expect(within(group).queryByRole('radio', {name: 'This project'})).toBeNull();
    expect(position('Off')).toHaveAttribute('aria-checked', 'true');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'off'}));
  });

  it('offers This project with the draft repository', async () => {
    saveAccepted('owner', {repository: '42', launch: 'codex', profile: {id: 'default', revision: 1}, agentFullAccess: false});
    const {position} = await openDialog([recent({messenger: false, messenger_scope: 'project'})]);
    expect(position('This project')).toBeEnabled();
    expect(position('This project')).toHaveAttribute('aria-checked', 'true');
  });

  it('keeps the position of a create that returned to the draft', async () => {
    const {onCreate, position, create} = await openDialog([recent({messenger: true})], {mode: 'headless', agent, messenger: 'off'});
    expect(position('Off')).toHaveAttribute('aria-checked', 'true');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'off'}));
  });

  it('is part of the conversation mode only', async () => {
    const {onCreate, create} = await openDialog([recent({messenger: true})]);
    fireEvent.click(screen.getByRole('button', {name: 'Switch to classic terminal'}));
    expect(screen.queryByRole('radiogroup', {name: 'Messenger'})).toBeNull();
    create();
    expect(onCreate.mock.lastCall![0]).not.toHaveProperty('messenger');
    fireEvent.click(screen.getByRole('radio', {name: 'Terminal'}));
    expect(screen.queryByRole('radiogroup', {name: 'Messenger'})).toBeNull();
  });
});
