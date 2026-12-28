// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type RecentConversationConfiguration } from '../../api'
import { saveAccepted } from './preferences'
import { NewSandboxDialog, type SandboxLaunchSelection } from './NewSandboxDialog'
import { createButton, openAs, options, pick, setting } from './wizard.test-utils'

const list = 'Message other sandboxes';
const questions = 'Ask you questions';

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
  return {onCreate, position: () => setting(list), create: () => fireEvent.click(createButton())};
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
    expect(position()).toHaveTextContent('Off');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: agent, messenger: 'off'}));
    pick(list, 'All');
    expect(position()).toHaveTextContent('All');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: agent, messenger: 'all'}));
  });

  it('takes the newest create as the default', async () => {
    const {onCreate, position, create} = await openDialog([recent({messenger: true}), recent({messenger: false})]);
    expect(position()).toHaveTextContent('All');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'all'}));
  });

  it('never widens This project to All without a repository', async () => {
    const {onCreate, position, create} = await openDialog([recent({messenger: false, messenger_scope: 'project'})]);
    fireEvent.click(position());
    expect(options().map(option => option.textContent)).toEqual(['Off', 'All']);
    fireEvent.click(position());
    expect(position()).toHaveTextContent('Off');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'off'}));
  });

  it('offers This project with the draft repository', async () => {
    saveAccepted('owner', {repository: '42', launch: 'codex', profile: {id: 'default', revision: 1}, agentFullAccess: false});
    const {position} = await openDialog([recent({messenger: false, messenger_scope: 'project'})]);
    expect(position()).toBeEnabled();
    fireEvent.click(position());
    expect(options().map(option => option.textContent)).toEqual(['Off', 'This project', 'All']);
    expect(position()).toHaveTextContent('This project');
  });

  it('keeps the position of a create that returned to the draft', async () => {
    const {onCreate, position, create} = await openDialog([recent({messenger: true})], {mode: 'headless', agent, messenger: 'off'});
    expect(position()).toHaveTextContent('Off');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({messenger: 'off'}));
  });

  it('asks questions only when chosen, and keeps the last choice', async () => {
    const first = await openDialog([]);
    expect(setting(questions)).toHaveTextContent('Off');
    first.create();
    expect(first.onCreate).toHaveBeenLastCalledWith(expect.objectContaining({askQuestions: false}));
    pick(questions, 'On');
    first.create();
    expect(first.onCreate).toHaveBeenLastCalledWith(expect.objectContaining({askQuestions: true}));
    cleanup();
    const next = await openDialog([recent({ask_questions: true}), recent({})]);
    expect(setting(questions)).toHaveTextContent('On');
    pick(questions, 'Off');
    next.create();
    expect(next.onCreate).toHaveBeenLastCalledWith(expect.objectContaining({askQuestions: false}));
  });

  it('does not turn a returned Off into the last On', async () => {
    const {onCreate, create} = await openDialog([recent({ask_questions: true})], {mode: 'headless', agent, askQuestions: false});
    expect(setting(questions)).toHaveTextContent('Off');
    create();
    expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({askQuestions: false}));
  });

  it('is part of the conversation mode only', async () => {
    const {onCreate, create} = await openDialog([recent({messenger: true, ask_questions: true})]);
    openAs('Agent in terminal');
    expect(screen.queryByRole('combobox', {name: list})).toBeNull();
    expect(screen.queryByRole('combobox', {name: questions})).toBeNull();
    create();
    expect(onCreate.mock.lastCall![0]).not.toHaveProperty('messenger');
    expect(onCreate.mock.lastCall![0]).not.toHaveProperty('askQuestions');
    openAs('Shell only');
    expect(screen.queryByRole('combobox', {name: list})).toBeNull();
  });
});
