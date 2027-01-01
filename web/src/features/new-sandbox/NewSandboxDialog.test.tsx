// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api'
import { loadDraft, saveAccepted, warningAcknowledged } from './preferences'
import { NewSandboxDialog } from './NewSandboxDialog'
import { publishProfile } from './profileSource'
import { createButton, environmentAction, openAs, pick, setting } from './wizard.test-utils'

const codexLeaseMS = 5_000;
const enableFullAccess = async () => {
  pick('Permissions', 'Full access');
  await act(async () => { await vi.advanceTimersByTimeAsync(500); });
};

async function renderUntouchedCodexDefault() {
  const integrations = {gitlab: false, codex_connection: {can_launch: true, state: 'connected' as const, generation: 'g', revision: 1, fresh_for_ms: codexLeaseMS, client_observed_at: performance.now()}};
  const props = {ownerID: 'owner', opened: true, integrations, onCancel: vi.fn(), onCreate: vi.fn(), onCodexAction: vi.fn()};
  const view = render(<MantineProvider><NewSandboxDialog {...props}/></MantineProvider>);
  await act(async () => { await vi.advanceTimersByTimeAsync(0); });
  expect(setting('Open as')).toHaveTextContent('Chat');
  expect(createButton()).toBeEnabled();
  return {view, props};
}

function expectCodexSelectionBlocked(onCreate: ReturnType<typeof vi.fn>) {
  expect(setting('Open as')).toHaveTextContent('Chat');
  const create = createButton();
  expect(create).toBeDisabled();
  fireEvent.click(create);
  expect(onCreate).not.toHaveBeenCalled();
}

describe('NewSandboxDialog repository validity', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
    HTMLElement.prototype.scrollIntoView = vi.fn();
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    vi.spyOn(api,'recentRepositories').mockResolvedValue({repositories:[]});
    vi.spyOn(api, 'recentConversationConfigurations').mockResolvedValue({configurations: []});
    vi.spyOn(api, 'agents').mockResolvedValue({agents: {
      codex: {can_launch: true, reason: '', label: 'Codex', models: [{id: 'model', label: 'Model', supports_effort: true}], efforts: [{id: 'low', label: 'Low'}]},
    }});
  vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ server_time: new Date().toISOString(), profiles: [{ id: 'default', name: 'Default', revision: 1, definition: { tools: [{ id: 'codex', selector: { kind: 'latest' } }, { id: 'gitlab-cli', selector: { kind: 'latest' } }], services: [] }, status: 'ready', desired: { environment_fingerprint: 'fixture', workspace_image: 'fixture', tools: [], services: [] }, ready: { environment_fingerprint: 'fixture', workspace_image: 'fixture', valid_until: new Date(Date.now() + 120_000).toISOString(), tools: [{ id: 'codex', version: '0.155.0' }, { id: 'gitlab-cli', version: '1.116.0' }], services: [] } }] })
  })
  afterEach(() => { cleanup(); localStorage.clear(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

  it('starts in API mode, uses catalog defaults, and resets classic mode on reopen', async () => {
    const {agents} = await api.agents();
    agents.codex!.efforts.push({id:'medium',label:'Medium'});
    const props = {ownerID: 'owner', onCancel: vi.fn(), onCreate: vi.fn(),
      integrations: {gitlab: false, codex_connection: {can_launch: true, state: 'connected' as const,
        generation: 'g', revision: 1, fresh_for_ms: 120_000, client_observed_at: performance.now()}}};
    const view = render(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(setting('Open as')).toHaveTextContent('Chat');
    fireEvent.click(createButton());
    expect(props.onCreate).toHaveBeenCalledWith(expect.objectContaining({headless: {kind: 'codex', model: 'model', effort: 'medium'},
      draft: expect.objectContaining({agentFullAccess: true})}));
    openAs('Agent in terminal');
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Model');
    expect(setting('Permissions')).toHaveTextContent('Ask for approval');
    fireEvent.click(createButton());
    expect(props.onCreate).toHaveBeenLastCalledWith({draft: {repository:'',launch:'codex',profile:{id:'default',revision:1},agentFullAccess:false}, classic:{kind:'codex',model:'model',effort:'medium'}});
    expect(setting('Open as')).toHaveTextContent('Agent in terminal');
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false} /></MantineProvider>);
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>);
    expect(setting('Open as')).toHaveTextContent('Chat');
  });

  it('distinguishes loading, catalog failure and a successful catalog with no eligible agent', async () => {
    saveAccepted('owner', {repository:'', launch:'codex', profile:{id:'default',revision:1}, agentFullAccess:false});
    let failCatalog!: (reason: Error) => void;
    vi.mocked(api.agents).mockReturnValueOnce(new Promise((_, reject) => { failCatalog = reject; }))
      .mockResolvedValueOnce({agents: {}});
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{gitlab:false,
      codex_connection:{can_launch:false,state:'not_connected'}}}
      onCreate={vi.fn()} onCancel={vi.fn()} /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByText('Loading agent settings…')).toBeVisible();
    expect(screen.queryByText(/Choose a model from a connected agent/)).not.toBeInTheDocument();
    await act(async () => { failCatalog(new Error('503')); });
    expect(screen.getByText('Agent catalog unavailable.')).toBeVisible();
    expect(screen.queryByText(/Choose a model from a connected agent/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', {name: 'Retry catalog'}));
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByText(/Choose a model from a connected agent/)).toBeVisible();
    expect(createButton()).toBeDisabled();
  });

  it.each(['catalog', 'ready', 'preparing'] as const)('chooses an eligible API agent after %s changes', async (scenario) => {
    const {profiles} = await api.environmentProfiles();
    const original = profiles[0];
    const claude = {id:'claude', selector:{kind:'latest' as const}};
    const preparedClaude = {id:'claude', version:'2.1.310'};
    original.definition.tools.push(claude);
    original.ready!.tools.push(preparedClaude);
    if (scenario !== 'catalog') {
      profiles.push({...original, id:'claude-work', name:'Claude work',
        definition:{...original.definition, tools:[claude]},
        ready:scenario === 'ready' ? {...original.ready!, tools:[preparedClaude]} : undefined});
    }
    const {agents} = await api.agents();
    if (scenario === 'catalog') agents.codex!.models = [];
    agents.claude = {can_launch:true, reason:'', label:'Claude Code',
      models:[{id:'opus',label:'Opus',supports_effort:true}], efforts:[{id:'medium',label:'Medium'}]};
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened onCancel={vi.fn()} onCreate={vi.fn()}
      integrations={{gitlab:false, codex_connection:{can_launch:true,state:'connected',generation:'g',revision:1,
        fresh_for_ms:120_000,client_observed_at:performance.now()},
        claude_connection:{can_launch:true,state:'configured',revision:1,published:true}}} /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    if (scenario !== 'catalog') {
      pick('Environment', 'Claude work');
    }
    expect(setting('Open as')).toHaveTextContent('Chat');
    if (scenario === 'preparing') {
      expect(createButton()).toBeDisabled();
      expect(setting('Model')).toHaveTextContent('Opus');
      expect(setting('Reasoning effort')).toBeEnabled();
      openAs('Agent in terminal');
      expect(setting('Permissions')).toBeEnabled();
      openAs('Chat');
      pick('Environment', 'Default');
      expect(setting('Open as')).toHaveTextContent('Chat');
      expect(createButton()).toBeEnabled();
      return;
    }
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Opus');
    expect(createButton()).toBeEnabled();
  });

  it('submits the newest configuration for the selected agent with an offered effort', async () => {
    const {agents} = await api.agents();
    agents.codex!.models.push({id: 'recent', label: 'Recent model', supports_effort: true});
    agents.codex!.efforts.push({id: 'medium', label: 'Medium'}, {id: 'high', label: 'High'});
    vi.mocked(api.recentConversationConfigurations).mockResolvedValue({configurations: [
      {participants: [{role: 'primary', agent: {kind: 'claude', model: 'other', effort: 'high'}}]},
      {participants: [{role: 'peer', agent: {kind: 'codex', model: 'recent', effort: 'retired'}}]},
      {participants: [{role: 'primary', agent: {kind: 'codex', model: 'model', effort: 'high'}}]},
    ]});
    const onCreate = vi.fn();
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened onCancel={vi.fn()} onCreate={onCreate}
      integrations={{gitlab:false, codex_connection:{can_launch:true,state:'connected',generation:'g',revision:1,
        fresh_for_ms:120_000,client_observed_at:performance.now()}}} /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByRole('combobox', {name: 'Model'})).toHaveTextContent('Recent model');
    expect(screen.getByRole('combobox', {name: 'Reasoning effort'})).toHaveTextContent('Medium');
    vi.mocked(api.recentConversationConfigurations).mockClear();
    openAs('Agent in terminal');
    openAs('Chat');
    expect(api.recentConversationConfigurations).not.toHaveBeenCalled();
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Recent model');
    fireEvent.click(createButton());
    expect(onCreate).toHaveBeenCalledWith(expect.objectContaining({headless: {kind:'codex', model:'recent', effort:'medium'}}));
  });

  it('keeps the submitted settings after newer recents arrive in a reopened draft', async () => {
    const {agents} = await api.agents();
    agents.codex!.models.push({id:'submitted',label:'Submitted model',supports_effort:true});
    agents.codex!.efforts.push({id:'high',label:'High'});
    let resolveRecents!: (value: Awaited<ReturnType<typeof api.recentConversationConfigurations>>) => void;
    vi.mocked(api.recentConversationConfigurations).mockReturnValue(new Promise(resolve => { resolveRecents = resolve; }));
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened onCancel={vi.fn()} onCreate={vi.fn()}
      retryLaunch={{mode:'headless',agent:{kind:'codex',model:'submitted',effort:'high'}}}
      integrations={{gitlab:false,codex_connection:{can_launch:true,state:'connected',generation:'g',revision:1,
        fresh_for_ms:120_000,client_observed_at:performance.now()}}} /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    await act(async () => resolveRecents({configurations:[{participants:[{role:'primary',
      agent:{kind:'codex',model:'model',effort:'low'}}]}]}));
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Submitted model');
    expect(screen.getByRole('combobox', {name:'Reasoning effort'})).toHaveTextContent('High');
  });

  it.each([false, true])('keeps the settings of the full-access dialog when recents and the profile change (profile changed: %s)', async (profileChanged) => {
    const {agents} = await api.agents();
    agents.codex!.models.push({id:'recent',label:'Recent model',supports_effort:true});
    const {profiles} = await api.environmentProfiles();
    let resolveRecents!: (value: Awaited<ReturnType<typeof api.recentConversationConfigurations>>) => void;
    vi.mocked(api.recentConversationConfigurations).mockReturnValue(new Promise(resolve => { resolveRecents = resolve; }));
    const {props} = await renderUntouchedCodexDefault();
    openAs('Agent in terminal');
    await enableFullAccess();
    // Without Codex in the environment there is no agent left to give access to.
    if (profileChanged) await act(async () => publishProfile({...profiles[0], revision: 2, definition: {tools: [], services: []}}));
    await act(async () => resolveRecents({configurations:[{participants:[{role:'primary',
      agent:{kind:'codex',model:'recent',effort:'low'}}]}]}));
    fireEvent.click(screen.getByRole('button', {name:'Enable full access'}));
    expect(setting('Model')).toHaveTextContent('Model');
    fireEvent.click(createButton());
    if (profileChanged) {
      expect(props.onCreate).not.toHaveBeenCalled();
      expect(screen.getByText('Choose a model from a connected agent in this environment.')).toBeVisible();
      return;
    }
    expect(props.onCreate).toHaveBeenCalledExactlyOnceWith({draft:{repository:'',launch:'codex',profile:{id:'default',revision:1},agentFullAccess:true},
      classic:{kind:'codex',model:'model',effort:'low'}});
  });

  it('keeps an untouched Codex selection blocked while its connection is checking', async () => {
    const {view, props} = await renderUntouchedCodexDefault();
    const integrations = {gitlab: false, codex_connection: {can_launch: false, state: 'checking' as const}};
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={integrations}/></MantineProvider>);
    expectCodexSelectionBlocked(props.onCreate);
    expect(screen.getByText('Checking the Codex connection…')).toBeVisible();
    expect(screen.getByRole('button', {name: 'Continue sign-in'})).toBeVisible();
  });

  it('carries a pinned classic selection to Codex sign-in after its connection is lost', async () => {
    const {agents} = await api.agents();
    agents.codex!.efforts.push({id:'medium',label:'Medium'});
    const {view, props} = await renderUntouchedCodexDefault();
    const onCodexAction = vi.fn();
    view.rerender(<MantineProvider><NewSandboxDialog {...props} onCodexAction={onCodexAction}/></MantineProvider>);
    openAs('Agent in terminal');
    const integrations = {gitlab:false, codex_connection:{can_launch:false, state:'reconnect_required' as const}};
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={integrations} onCodexAction={onCodexAction}/></MantineProvider>);
    fireEvent.click(screen.getByRole('button', {name:'Reconnect Codex'}));
    expect(onCodexAction).toHaveBeenCalledWith('reconnect', {mode:'classic',agent:{kind:'codex',model:'model',effort:'medium'}});
  });

  it('keeps classic mode through sign-in before the user can select a model', async () => {
    const onCodexAction = vi.fn();
    const props = {ownerID:'owner', opened:true, onCreate:vi.fn(), onCancel:vi.fn(), onCodexAction};
    const integrations = {gitlab:false, codex_connection:{can_launch:false, state:'reconnect_required' as const}};
    const view = render(<MantineProvider><NewSandboxDialog {...props} integrations={integrations}/></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    openAs('Agent in terminal');
    fireEvent.click(screen.getByRole('button', {name:'Reconnect Codex'}));
    expect(onCodexAction).toHaveBeenCalledWith('reconnect', {mode:'classic',agent:undefined});
    const retryLaunch = onCodexAction.mock.lastCall?.[1];
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false} integrations={integrations} retryLaunch={retryLaunch}/></MantineProvider>);
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={integrations} retryLaunch={retryLaunch}/></MantineProvider>);
    expect(setting('Open as')).toHaveTextContent('Agent in terminal');
  });

  it('uses current connection readiness when the catalog still reflects a disconnected Claude account', async () => {
    const {profiles} = await api.environmentProfiles();
    profiles[0].definition.tools = [{id:'claude', selector:{kind:'latest'}}];
    profiles[0].ready!.tools = [{id:'claude', version:'2.1.310'}];
    vi.mocked(api.agents).mockResolvedValue({agents: {
      claude: {can_launch:false, reason:'not_configured', label:'Claude Code',
        models:[{id:'opus', label:'Opus', supports_effort:true}], efforts:[{id:'medium', label:'Medium'}]},
    }});
    const props = {ownerID:'owner', opened:true, onCreate:vi.fn(), onCancel:vi.fn()};
    const integrations = {gitlab:false, codex_connection:{can_launch:false, state:'not_connected' as const}};
    const view = render(<MantineProvider><NewSandboxDialog {...props} integrations={integrations} /></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByText(/Connect Claude Code in Settings/)).toBeVisible();
    expect(createButton()).toBeDisabled();
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={{...integrations,
      claude_connection:{can_launch:true, state:'configured', revision:1, published:true}}} /></MantineProvider>);
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Opus');
    expect(createButton()).toBeEnabled();
    expect(screen.queryByText(/Connect Claude Code in Settings/)).toBeNull();
  });

  it('falls back to a ready provider and requires its own full-access confirmation', async () => {
    const response = await api.environmentProfiles();
    response.profiles[0].definition.tools.push({id:'claude', selector:{kind:'latest'}});
    response.profiles[0].ready!.tools.push({id:'claude', version:'2.1.310'});
    vi.mocked(api.agents).mockResolvedValue({agents: {
      claude: {can_launch: true, reason: '', label: 'Claude Code', models: [{id: 'opus', label: 'Opus', supports_effort: true}],
        efforts: [{id: 'medium', label: 'Medium'}]},
    }});
    saveAccepted('owner', {repository:'', launch:'codex', profile:{id:'default',revision:1}, agentFullAccess:true});
    const onCreate = vi.fn();
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened onCancel={vi.fn()} onCreate={onCreate}
      integrations={{gitlab:false, codex_connection:{can_launch:false,state:'not_connected'},
        claude_connection:{can_launch:true,state:'configured',revision:1,published:true}}}/></MantineProvider>);
    expect(setting('Open as')).toHaveTextContent('Chat');
    expect(createButton()).toBeDisabled();
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(createButton()).toBeEnabled();
    expect(screen.getByRole('combobox', {name:'Model'})).toHaveTextContent('Opus');
    openAs('Agent in terminal');
    expect(setting('Permissions')).toHaveTextContent('Ask for approval');
    await enableFullAccess();
    const title = screen.getByText('Enable Claude Code Full access?');
    expect(title).toBeVisible();
    fireEvent.click(screen.getByRole('button', {name:'Enable full access'}));
    expect(title).toHaveTextContent('Enable Claude Code Full access?');
    fireEvent.click(createButton());
    expect(onCreate).toHaveBeenCalledExactlyOnceWith({draft:{repository:'',launch:'claude',profile:{id:'default',revision:1},agentFullAccess:true},
      classic:{kind:'claude',model:'opus',effort:'medium'}});
  });

  it('keeps an untouched Codex selection blocked when its lease expires without a new status', async () => {
    const {props} = await renderUntouchedCodexDefault();
    await act(async () => { await vi.advanceTimersByTimeAsync(codexLeaseMS + 1_000); });
    expectCodexSelectionBlocked(props.onCreate);
    expect(screen.getByText('The last Codex verification expired.')).toBeVisible();
    expect(screen.getByRole('button', {name: 'Check connection'})).toBeVisible();
  });

  it.each(['automatic', 'click', 'saved shell'] as const)('handles delayed Codex status with %s launch selection', async (selection) => {
    if (selection === 'saved shell') saveAccepted('owner', {repository: '', launch: 'terminal', profile: {id: 'default', revision: 1}, agentFullAccess: false});
    const draft = loadDraft('owner');
    const props = {ownerID: 'owner', opened: true, onCancel: vi.fn(), onCreate: vi.fn()};
    const pending = {gitlab: false, codex_connection: {can_launch: false, state: 'checking' as const}};
    const view = render(<MantineProvider><NewSandboxDialog {...props} integrations={pending}/></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(setting('Open as')).toHaveTextContent('Chat');
    const shell = selection === 'click';
    if (shell) openAs('Shell only');
    const connected = {gitlab: false, codex_connection: {can_launch: true, state: 'connected' as const, generation: 'g', revision: 1, fresh_for_ms: 120_000, client_observed_at: performance.now()}};
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={connected}/></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(setting('Open as')).toHaveTextContent(shell ? 'Shell only' : 'Chat');
    expect(loadDraft('owner')).toEqual(draft);
    fireEvent.click(createButton());
    expect(props.onCreate).toHaveBeenCalledWith({draft: {repository: '', launch: shell ? 'terminal' : 'codex', profile: {id: 'default', revision: 1}, agentFullAccess: !shell}, ...(!shell && {headless: {kind:'codex',model:'model',effort:'low'}, messenger: 'off', askQuestions: false})});
  });

  it.each([true, false])('starts a terminal with Ask for approval after a full-access draft and submits full access=%s', async (full) => {
    const response = await api.environmentProfiles();
    const profile = response.profiles[0];
    profile.definition.tools.push({id:'claude', selector:{kind:'latest'}});
    profile.ready!.tools.push({id:'claude', version:'2.1.310'});
    vi.mocked(api.environmentProfiles).mockResolvedValue(response);
    const {agents} = await api.agents();
    agents.claude = {can_launch:true, reason:'', label:'Claude Code', models:[{id:'opus',label:'Opus',supports_effort:true}], efforts:[{id:'medium',label:'Medium'}]};
    saveAccepted('owner', {repository:'', launch:'claude', profile:{id:'default',revision:1}, agentFullAccess:true});
    const onCreate = vi.fn();
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{gitlab:false,codex_connection:{can_launch: false, state:'not_connected'},claude_connection:{can_launch: true, state:'configured',revision:1,published:true}}} onCancel={vi.fn()} onCreate={onCreate}/></MantineProvider>);
    await act(async()=>{await vi.advanceTimersByTimeAsync(0)});
    openAs('Agent in terminal');
    expect(setting('Permissions')).toHaveTextContent('Ask for approval');
    if (full) {
      await enableFullAccess();
      expect(screen.getByText('Enable Claude Code Full access?')).toBeInTheDocument();
      fireEvent.click(screen.getByRole('checkbox',{name:'Don’t show this warning again on this browser'}));
      fireEvent.click(screen.getByRole('button',{name:'Enable full access'}));
      expect(setting('Permissions')).toHaveTextContent('Full access');
      expect(warningAcknowledged('owner',1,'claude')).toBe(true);
      expect(warningAcknowledged('owner',1,'codex')).toBe(false);
    }
    fireEvent.click(createButton());
    expect(onCreate).toHaveBeenCalledWith({draft:{repository:'',launch:'claude',profile:{id:'default',revision:1},agentFullAccess:full}, classic:{kind:'claude',model:'opus',effort:'medium'}});
  });

  it.each([true, false])('creates from the last verified release with candidate present=%s', async (hasCandidate) => {
    const response = await api.environmentProfiles();
    const profile = response.profiles[0];
    profile.admission = { state: 'admitted', release_id: 'retained', metadata_fresh: false };
    profile.desired = hasCandidate ? { ...profile.ready!, environment_fingerprint: 'next-candidate' } : undefined;
    vi.mocked(api.environmentProfiles).mockResolvedValue(response);
    const onCreate = vi.fn();
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: {can_launch: false,  state: 'not_connected' } }} catalog={[]} onCancel={vi.fn()} onCreate={onCreate} /></MantineProvider>);
    await vi.advanceTimersByTimeAsync(0);
    openAs('Shell only');
    const create = createButton();
    expect(create).toBeEnabled();
    fireEvent.click(create);
    expect(onCreate).toHaveBeenCalledOnce();
    expect(onCreate.mock.calls[0][0].draft.profile).toEqual({ id: 'default', revision: 1 });
  });

  it('lets a GitHub-only owner choose repositories and asks to reconnect the selected source', async () => {
    saveAccepted('owner', { repository: 'github:9', launch: 'terminal', profile: { id: 'default', revision: 1 }, agentFullAccess: false })
    vi.spyOn(api, 'repository').mockResolvedValue({ repository: { id: 'github:9', source: 'github', name: 'app', path_with_namespace: 'octo/app', default_branch: 'main' } })
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    const props = { ownerID: 'owner', catalog: [], onCancel: vi.fn(), onCreate: vi.fn() }
    const githubOnly = { gitlab: false, github: true, codex_connection: { can_launch: false, state: 'not_connected' as const } }
    const view = render(<MantineProvider><NewSandboxDialog {...props} integrations={githubOnly} opened /></MantineProvider>)
    await vi.advanceTimersByTimeAsync(0)
    openAs('Shell only')
    expect(screen.getByRole('combobox', { name: 'Search repositories' })).toBeEnabled()
    expect(screen.getByRole('combobox', { name: 'Search repositories' })).toHaveValue('octo/app')
    expect(createButton()).toBeEnabled()
    // Only GitLab connected: the GitHub repository needs GitHub.
    view.rerender(<MantineProvider><NewSandboxDialog {...props} integrations={{ ...githubOnly, gitlab: true, github: false }} opened /></MantineProvider>)
    await vi.advanceTimersByTimeAsync(0)
    expect(screen.getByText('Reconnect GitHub, or clear the repository.')).toBeInTheDocument()
  })

  it('keeps Create enabled when a selected repository is restored during a fast reopen', async () => {
    saveAccepted('owner', { repository: '9', launch: 'terminal', profile: { id: 'default', revision: 1 }, agentFullAccess: false })
    vi.spyOn(api, 'repository').mockResolvedValue({ repository: { id: '9', source: 'gitlab', name: 'project', path_with_namespace: 'team/project', default_branch: 'main' } })
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    const props = { ownerID: 'owner', integrations: { gitlab: true, codex_connection: {can_launch: true, state: 'connected' as const,
      generation: 'g', revision: 1, fresh_for_ms: 120_000, client_observed_at: performance.now()} }, catalog: [], onCancel: vi.fn(), onCreate: vi.fn() }
    const view = render(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>)
    await vi.advanceTimersByTimeAsync(0)
    expect(createButton()).toBeEnabled()

    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false} /></MantineProvider>)
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened /></MantineProvider>)
    await vi.advanceTimersByTimeAsync(0)

    expect(screen.getByRole('combobox', { name: 'Search repositories' })).toHaveValue('team/project')
    expect(createButton()).toBeEnabled()
  })

  it('submits the selected profile revision and its exact displayed versions', async () => {
    const onCreate = vi.fn()
    render(<MantineProvider><NewSandboxDialog
      ownerID="owner"
      opened
      integrations={{ gitlab: false, codex_connection: {can_launch: true,  state: "connected", generation: "g", revision: 1, fresh_for_ms: 120_000, client_observed_at: performance.now() } }}
      catalog={[{
        name: 'codex',
        latest_version: '0.155.0',
        latest_releases: [],
        previously_used: [],
        checked_at: new Date().toISOString(),
        cached: false,
      }]}
      onCancel={vi.fn()}
      onCreate={onCreate}
    /></MantineProvider>)

    await act(async () => { await vi.advanceTimersByTimeAsync(0); })

    fireEvent.click(createButton())

    expect(onCreate).toHaveBeenCalledOnce()
    expect(onCreate.mock.calls[0][0].draft.profile).toEqual({ id: 'default', revision: 1 })
    environmentAction('Edit profile Default')
    await act(async () => { await vi.advanceTimersByTimeAsync(300) })
    expect(screen.getByRole('list', { name: 'Default components' })).toHaveTextContent(/Codex\s*Latest \(0\.155\.0\)/)
  })

  it('expires a selected Latest profile without a new server response', async () => {
    const observedAt = Date.parse('2026-01-01T00:00:00Z')
    vi.setSystemTime(observedAt)
    const resolution = { environment_fingerprint: 'same', workspace_image: 'image', valid_until: '2026-01-01T00:00:01Z', tools: [{ id: 'go', version: '1.19.13' }], services: [] }
    vi.spyOn(api, 'environmentProfiles').mockReset()
      .mockResolvedValueOnce({ server_time: '2026-01-01T00:00:00Z', profiles: [{ id: 'default', name: 'Default', revision: 1, status: 'ready', definition: { tools: [{ id: 'go', selector: { kind: 'latest' } }], services: [] }, desired: resolution, ready: resolution }] })
      .mockImplementation(() => new Promise(() => {}))
    render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: {can_launch: false,  state: 'not_connected' } }} onCancel={vi.fn()} onCreate={vi.fn()} /></MantineProvider>)
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    openAs('Shell only');
    expect(createButton()).toBeEnabled()
    await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    expect(createButton()).toBeDisabled()
  })

  it('preserves a Codex draft and offers reconnect without submitting', () => {
  saveAccepted('owner', { repository: '', launch: 'codex', profile: { id: 'default', revision: 1 }, agentFullAccess: false })
  const onCreate = vi.fn()
  const onCodexAction = vi.fn()
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: {can_launch: false,  state: 'reconnect_required', reason: 'migration_required' } }} catalog={[]} onCancel={vi.fn()} onCreate={onCreate} onCodexAction={onCodexAction} /></MantineProvider>)
  expect(setting('Open as')).toHaveTextContent('Chat')
  expect(createButton()).toBeDisabled()
  fireEvent.click(screen.getByRole('button', { name: 'Reconnect Codex' }))
  expect(onCodexAction).toHaveBeenCalledWith('reconnect', {mode:'headless',agent:undefined,askQuestions:false})
  expect(onCreate).not.toHaveBeenCalled()
  })

  it('does not carry the full access of a chat into the terminal of the next form', async () => {
    const {view, props} = await renderUntouchedCodexDefault();
    fireEvent.click(createButton());
    const [{draft}] = props.onCreate.mock.lastCall!;
    expect(draft).toMatchObject({agentFullAccess: true});
    saveAccepted('owner', draft);
    view.rerender(<MantineProvider><NewSandboxDialog {...props} opened={false}/></MantineProvider>);
    view.rerender(<MantineProvider><NewSandboxDialog {...props}/></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    openAs('Agent in terminal');
    expect(setting('Permissions')).toHaveTextContent('Ask for approval');
    fireEvent.click(createButton());
    expect(props.onCreate).toHaveBeenLastCalledWith(expect.objectContaining({draft: expect.objectContaining({agentFullAccess: false})}));
  });

  it('drops the full access of a terminal when the owner looks at a chat', async () => {
    await renderUntouchedCodexDefault();
    openAs('Agent in terminal');
    await enableFullAccess();
    fireEvent.click(screen.getByRole('button', {name: 'Enable full access'}));
    expect(setting('Permissions')).toHaveTextContent('Full access');
    openAs('Chat');
    expect(screen.queryByRole('combobox', {name: 'Permissions'})).toBeNull();
    expect(screen.getByText('Full access. Works without asking for approval.')).toBeVisible();
    openAs('Agent in terminal');
    expect(setting('Permissions')).toHaveTextContent('Ask for approval');
  });

  it('starts a shell while the agent catalog is unavailable', async () => {
    vi.mocked(api.agents).mockRejectedValue(new Error('503'));
    const props = {ownerID: 'owner', opened: true, onCancel: vi.fn(), onCreate: vi.fn(),
      integrations: {gitlab: false, codex_connection: {can_launch: false, state: 'not_connected' as const}}};
    render(<MantineProvider><NewSandboxDialog {...props}/></MantineProvider>);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(createButton()).toBeDisabled();
    expect(screen.getByText('Agent catalog unavailable.')).toBeVisible();
    openAs('Shell only');
    expect(screen.queryByText('Agent catalog unavailable.')).toBeNull();
    expect(screen.queryByRole('combobox', {name: 'Model'})).toBeNull();
    fireEvent.click(createButton());
    expect(props.onCreate).toHaveBeenCalledExactlyOnceWith({draft: {repository: '', launch: 'terminal', profile: {id: 'default', revision: 1}, agentFullAccess: false}});
  });
})
