// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type AgentSelection, type IntegrationStatus, type RecentConversationConfiguration } from '../../api'
import { NewSandboxDialog, type SandboxLaunchSelection } from './NewSandboxDialog'
import { saveAccepted } from './preferences'
import { createButton, openAs, pick, setting } from './wizard.test-utils'

const opus: AgentSelection = {kind: 'claude', model: 'opus', effort: 'high'};
const sonnet: AgentSelection = {kind: 'claude', model: 'sonnet', effort: 'medium'};
const sol: AgentSelection = {kind: 'codex', model: 'sol', effort: 'medium'};
const configuration = (primary: AgentSelection, peer?: AgentSelection): RecentConversationConfiguration => ({succeeded_at: '2026-12-08T10:00:00Z',
  participants: [{role: 'primary', agent: primary}, ...(peer ? [{role: 'peer' as const, agent: peer}] : [])]});
const connected = (): IntegrationStatus => ({gitlab: false, claude_connection: {can_launch: true, state: 'configured', revision: 1, published: true},
  codex_connection: {can_launch: true, state: 'connected', generation: 'g', revision: 1, fresh_for_ms: 120_000, client_observed_at: performance.now()}});

// Label and text lookups: a role lookup over the whole form is slow in jsdom.
const addButton = () => screen.queryByText('+ Add peer', {selector: 'button'});
const addPeer = () => fireEvent.click(addButton()!);
const create = () => fireEvent.click(createButton());
const peerGroup = () => screen.queryByLabelText('Peer', {selector: '[role="group"]'});
const model = (role: 'Primary' | 'Peer') =>
  within(screen.getByLabelText(role, {selector: '[role="group"]'})).getByRole('combobox', {name: 'Model'});
async function openDialog({configurations = [], models, ...props}: { configurations?: RecentConversationConfiguration[];
  models?: AgentSelection[]; retryLaunch?: SandboxLaunchSelection; integrations?: IntegrationStatus; onCodexAction?: () => void } = {}) {
  vi.mocked(api.recentConversationConfigurations).mockResolvedValue({configurations,
    models: models?.map(model => ({...model, succeeded_at: '2026-12-08T10:00:00Z'}))});
  const onCreate = vi.fn();
  const dialog = (opened: boolean, integrations = props.integrations ?? connected()) => <MantineProvider>
    <NewSandboxDialog ownerID="owner" opened={opened} onCancel={vi.fn()} onCreate={onCreate} {...props} integrations={integrations} /></MantineProvider>;
  const view = render(dialog(true));
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  return {onCreate, show: (opened: boolean, integrations?: IntegrationStatus) => view.rerender(dialog(opened, integrations))};
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
  HTMLElement.prototype.scrollIntoView = vi.fn();
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn()}));
  vi.spyOn(api, 'recentRepositories').mockResolvedValue({repositories: []});
  vi.spyOn(api, 'recentConversationConfigurations');
  const efforts = [{id: 'medium', label: 'Medium'}, {id: 'high', label: 'High'}];
  vi.spyOn(api, 'agents').mockResolvedValue({agents: {
    codex: {can_launch: true, reason: '', label: 'Codex', models: [{id: 'sol', label: 'Sol', supports_effort: true}], efforts},
    claude: {can_launch: true, reason: '', label: 'Claude Code', efforts,
      models: [{id: 'opus', label: 'Opus', supports_effort: true}, {id: 'sonnet', label: 'Sonnet', supports_effort: true}]},
  }});
  const resolution = {environment_fingerprint: 'fixture', workspace_image: 'fixture', services: []};
  const ready = {...resolution, valid_until: new Date(Date.now() + 120_000).toISOString(), tools: [{id: 'codex', version: '1'}, {id: 'claude', version: '1'}]};
  vi.spyOn(api, 'environmentProfiles').mockResolvedValue({server_time: new Date().toISOString(), profiles: [
    {id: 'default', name: 'Default', revision: 1, status: 'ready', desired: ready, ready,
      definition: {tools: [{id: 'codex', selector: {kind: 'latest'}}, {id: 'claude', selector: {kind: 'latest'}}], services: []}},
    {id: 'claude-only', name: 'Claude only', revision: 1, status: 'ready', desired: {...ready, tools: [ready.tools[1]]}, ready: {...ready, tools: [ready.tools[1]]},
      definition: {tools: [{id: 'claude', selector: {kind: 'latest'}}], services: []}},
  ]});
  saveAccepted('owner', {repository: '', launch: 'claude', profile: {id: 'default', revision: 1}, agentFullAccess: false});
});
afterEach(() => { cleanup(); localStorage.clear(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

it('starts with one agent every time and submits both agents of a pair', async () => {
  const {onCreate, show} = await openDialog({configurations: [configuration(opus, sol)]});
  expect(screen.getByText('Agent', {selector: 'h2'})).toBeVisible();
  expect(addButton()).toBeEnabled();
  create();
  expect(onCreate.mock.lastCall![0]).not.toHaveProperty('peer');
  addPeer();
  expect(screen.getByText('Agents', {selector: 'h2'})).toBeVisible();
  expect(model('Peer')).toHaveFocus();
  expect(screen.getByText(/^You message the primary\. The peer is told to review only\./)).toHaveTextContent(
    'Both have full access and work without asking for approval.');
  expect(model('Primary')).toHaveTextContent('Opus');
  create();
  expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: opus, peer: sol, draft: expect.objectContaining({agentFullAccess: true})}));
  show(false);
  show(true);
  expect(addButton()).toBeInTheDocument();
});

it.each([
  ['the last available one', [configuration(sol, {...opus, model: 'retired'}), configuration(opus, sonnet)], 'Sonnet'],
  ['another provider', [configuration(opus)], 'Sol'],
])('defaults the peer to %s', async (_, configurations, label) => {
  await openDialog({configurations});
  addPeer();
  expect(model('Peer')).toHaveTextContent(label);
});

it('defaults the peer to the primary itself when no other provider is connected', async () => {
  const {onCreate} = await openDialog({configurations: [configuration(opus)], integrations: {...connected(), codex_connection: {can_launch: false, state: 'not_connected'}}});
  addPeer();
  create();
  expect(onCreate).toHaveBeenLastCalledWith(expect.objectContaining({headless: opus, peer: opus}));
});

it('keeps a peer model out of the solo default of the same conversation', async () => {
  // The server records both agents of a pair with one time.
  await openDialog({configurations: [configuration(sonnet, opus)], models: [opus, sonnet]});
  expect(setting('Model')).toHaveTextContent('Sonnet');
});

it('needs both agents in the environment', async () => {
  const {onCreate} = await openDialog({configurations: [configuration(opus)], retryLaunch: {mode: 'headless', agent: opus, peer: sol}});
  expect(model('Peer')).toHaveTextContent('Sol');
  expect(createButton()).toBeEnabled();
  pick('Environment', 'Claude only');
  expect(createButton()).toBeDisabled();
  expect(screen.getByText('Choose a peer model from a connected agent in this environment.')).toBeVisible();
  fireEvent.click(screen.getByLabelText('Remove peer'));
  expect(peerGroup()).toBeNull();
  expect(addButton()).toHaveFocus();
  create();
  expect(onCreate.mock.lastCall![0]).not.toHaveProperty('peer');
});

it('offers a pair only for a conversation', async () => {
  const {onCreate} = await openDialog();
  addPeer();
  openAs('Agent in terminal');
  expect(addButton()).toBeNull();
  expect(peerGroup()).toBeNull();
  create();
  expect(onCreate.mock.lastCall![0]).not.toHaveProperty('peer');
  openAs('Shell only');
  expect(addButton()).toBeNull();
  expect(peerGroup()).toBeNull();
});

it('carries the peer through a Codex sign-in', async () => {
  const onCodexAction = vi.fn();
  await openDialog({onCodexAction, retryLaunch: {mode: 'headless', agent: opus, peer: sol},
    integrations: {...connected(), codex_connection: {can_launch: false, state: 'not_connected'}}});
  expect(createButton()).toBeDisabled();
  fireEvent.click(screen.getByText('Connect Codex'));
  expect(onCodexAction).toHaveBeenCalledWith('connect', expect.objectContaining({agent: opus, peer: sol}));
});
