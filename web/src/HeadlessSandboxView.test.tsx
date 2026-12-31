// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from '@mantine/core';
import { act, cleanup, fireEvent, render as renderPlain, screen, waitFor } from '@testing-library/react';
import type { ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api } from './api';
import { HeadlessSandboxView } from './HeadlessSandboxView';
import type { ConversationSummary } from './features/conversationHistory/types';
import { initialTabTitle } from './sessionTitle';
import type { Session } from './api';
import { harness as voiceHarness } from './features/voice/voice.test.fixtures';

const render = (view: ReactElement) => renderPlain(view, { wrapper: MantineProvider });

afterEach(cleanup);
// Tests render before the V1 catalog arrives unless they provide one.
beforeEach(() => {
  vi.stubGlobal('matchMedia', () => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.spyOn(api, 'agents').mockReturnValue(new Promise(() => {}));
  vi.spyOn(api, 'sessionConversations').mockReturnValue(new Promise(() => {}));
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const now = Date.parse('2026-10-08T12:00:00Z');
const sandbox: Session = { id: 'api', display_title: 'Codex @ task-tracker', status: 'ready', launch_mode: 'headless', session_integration: 'api', ready_for_work: true, runtime_reachable: true, active_executions: 1, capabilities: [], created_at: '2026-10-08', repository_path: 'group/task-tracker', agent_selection: { kind: 'codex', model: 'gpt-6-sol', effort: 'high' }, display_identity: { name: 'Titan', background: '#ca0', foreground: '#111', color_key: 'amber', palette_version: 1 } };

it('keeps a web headless sandbox neutral without a messenger', async () => {
  await import('./features/conversationHistory/ConversationFeed');
  vi.mocked(api.sessionConversations).mockResolvedValue({ current: null, conversations: [] });
  render(<HeadlessSandboxView sandbox={{ ...sandbox, display_title: 'Sandbox', session_integration: 'none', agent_selection: undefined }} onDelete={vi.fn()} />);
  expect(await screen.findByText('This sandbox has no saved conversations.')).toBeVisible();
  expect(screen.getByRole('heading', { name: 'Sandbox' })).toBeVisible();
  expect(screen.queryByText('API', { exact: true })).not.toBeInTheDocument();
});

describe('launch conversation history', () => {
  const older: ConversationSummary = { id: 'older', status: 'stopped', created_at: '2026-10-07' };
  const current: ConversationSummary = { id: 'current', status: 'active', created_at: '2026-10-08' };
  const conversations = [older, current];

  function mockHistory(binding: ConversationSummary | null) {
    vi.mocked(api.sessionConversations).mockResolvedValue({ current: binding, conversations });
    const history = vi.spyOn(api, 'conversationEventsPage').mockResolvedValue({
      events: [], floor: 0, published_through: 0, next_before: 0, next_after: 0, has_more: false,
    });
    const snapshot = vi.spyOn(api, 'conversationSnapshot').mockReturnValue(new Promise(() => {}));
    const stream = vi.fn(function () {
      return Object.assign(new EventTarget(), { close: () => {} });
    });
    vi.stubGlobal('EventSource', stream);
    return { history, snapshot, stream };
  }

  it('opens the canonical conversation even when an older record sorts first', async () => {
    await import('./features/conversationHistory/ConversationFeed');
    const { history, snapshot, stream } = mockHistory(current);
    render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} />);
    await screen.findByRole('region', { name: 'Conversation events' });

    expect(history).toHaveBeenCalledExactlyOnceWith(current.id, undefined, expect.any(AbortSignal));
    expect(snapshot).toHaveBeenCalledExactlyOnceWith(current.id, expect.any(AbortSignal));
    expect(stream).toHaveBeenCalledExactlyOnceWith('/v1/conversations/current/events?after=0');
    expect(screen.queryByRole('combobox', { name: 'Conversation' })).not.toBeInTheDocument();
  });

  it('leaves the launch feed empty when the canonical binding is absent', async () => {
    const { history, stream } = mockHistory(null);
    render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} />);

    expect(await screen.findByText('This sandbox has no current conversation.')).toBeVisible();
    expect(history).not.toHaveBeenCalled();
    expect(stream).not.toHaveBeenCalled();
  });

  it('opens read-only history with the archived participants and no live context', async () => {
    const { history, snapshot, stream } = mockHistory(current);
    snapshot.mockResolvedValue({ conversation: {
      id: older.id, session_id: sandbox.id, status: 'stopped', state_seq: 4,
      participants: [
        { role: 'primary', agent: { kind: 'claude' }, generation: 1, context: { used: 50, limit: 100 } },
        { role: 'peer', agent: { kind: 'codex' }, generation: 1 },
      ],
    } });
    const onReturnToConversation = vi.fn();
    render(<HeadlessSandboxView sandbox={sandbox} historyId={older.id} onDelete={vi.fn()}
      onRecapChanged={vi.fn()} onReturnToConversation={onReturnToConversation} />);
    await screen.findByRole('region', { name: 'Conversation events' });

    expect(screen.getByText('Read-only history')).toBeVisible();
    expect(history).toHaveBeenCalledExactlyOnceWith(older.id, undefined, expect.any(AbortSignal));
    expect(snapshot).toHaveBeenCalledExactlyOnceWith(older.id, expect.any(AbortSignal));
    expect(stream).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('heading', { level: 1 }).querySelector('button')!);
    expect(await screen.findByRole('menuitemcheckbox', { name: 'Peer · Codex' })).toBeVisible();
    expect(screen.queryByRole('region', { name: 'Agents' })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitemcheckbox', { name: 'Recap' })).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Delete sandbox' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Back to conversation' }));
    expect(onReturnToConversation).toHaveBeenCalledOnce();
  });

  it('does not request history for a permalink outside the authorized sandbox list', async () => {
    const { history, snapshot, stream } = mockHistory(current);
    render(<HeadlessSandboxView sandbox={sandbox} historyId="another-sandbox" onDelete={vi.fn()} />);

    expect(await screen.findByText('This conversation is unavailable.')).toBeVisible();
    expect(history).not.toHaveBeenCalled();
    expect(snapshot).not.toHaveBeenCalled();
    expect(stream).not.toHaveBeenCalled();
  });

  it.each(['service-controlled', 'archive', 'stopped'] as const)('keeps %s conversations read-only', async kind => {
    const { snapshot } = mockHistory(current);
    snapshot.mockResolvedValue({ conversation: {
      id: kind === 'archive' ? older.id : current.id, session_id: sandbox.id, state_seq: 0,
      status: kind === 'stopped' ? 'stopped' : 'active', service_controlled: kind === 'service-controlled',
      participants: [{ role: 'primary', generation: 1, agent: { kind: 'codex', model: 'fixture' } }],
    } });
    render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()}
      historyId={kind === 'archive' ? older.id : undefined} />);
    await screen.findByRole('region', { name: 'Conversation events' });
    await waitFor(() => expect(snapshot).toHaveBeenCalled());
    await act(async () => {});
    expect(screen.queryByRole('textbox', { name: 'Message' })).not.toBeInTheDocument();
  });

  it.each([['stopped', 'Stopped'], ['failed', 'Failed']] as const)('shows the agents of a %s conversation beside its state', async (kind, state) => {
    const { snapshot } = mockHistory(current);
    snapshot.mockResolvedValue({ conversation: {
      id: current.id, session_id: sandbox.id, state_seq: 0, status: kind,
      participants: [
        { role: 'primary', generation: 1, agent: { kind: 'codex', model: 'GPT-6.2 Sol', effort: 'High' }, context: { used: 65_600, window: 200_000 } },
        { role: 'peer', generation: 1, agent: { kind: 'claude', model: 'Opus 5.6', effort: 'High' } },
      ],
    } });
    render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} />);
    expect(await screen.findByText('Peer')).toBeVisible();
    expect(screen.getByLabelText('Agents')).toHaveTextContent('PrimaryGPT-6.2 Sol· High66k / 200kPeerOpus 5.6· High');
    expect(screen.getByText(state, { exact: true })).toBeVisible();
  });

  it.each([['ready', 1], ['deleted', 0]] as const)('leads from an archive back to the conversation of a %s sandbox', async (status, buttons) => {
    mockHistory(current);
    render(<HeadlessSandboxView sandbox={{ ...sandbox, status }} onDelete={vi.fn()} historyId={older.id} />);
    expect(await screen.findByText('Read-only history')).toBeVisible();
    expect(screen.queryAllByRole('button', { name: 'Back to conversation' })).toHaveLength(buttons);
  });

  it('inserts a multiline transcript as editable text and waits for Send', async () => {
    const { snapshot } = mockHistory(current);
    snapshot.mockResolvedValue({ conversation: { id: current.id, session_id: sandbox.id, state_seq: 0, status: 'active',
      participants: [{ role: 'primary', generation: 1, agent: { kind: 'codex' } }] } });
    const send = vi.spyOn(api, 'sendConversationMessage').mockResolvedValue({ message: { id: 'admitted', state: 'accepted' } });
    const voice = voiceHarness();
    const media = Object.getOwnPropertyDescriptor(navigator, 'mediaDevices');
    Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: { getUserMedia: voice.getUserMedia } });
    vi.stubGlobal('MediaRecorder', { isTypeSupported: () => true });
    vi.stubGlobal('isSecureContext', true);
    try {
      const chat = (session: Session) => <HeadlessSandboxView sandbox={session} onDelete={vi.fn()} voice={{ controller: voice.controller, openai: true }} />;
      const { rerender } = render(chat(sandbox));
      await screen.findByRole('region', { name: 'Conversation events' });
      const draft = screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Message' });
      fireEvent.change(draft, { target: { value: 'Existing draft' } });
      draft.setSelectionRange(0, 0);
      fireEvent.click(await screen.findByRole('button', { name: 'Click to record' }));
      voice.grant();
      await voice.flush();
      expect(screen.getByRole('button', { name: 'Transcribe & Send' })).toBeVisible();
      rerender(chat({ ...sandbox, status: 'failed' }));
      expect(screen.queryByRole('button', { name: 'Transcribe & Send' })).toBeNull();
      fireEvent.click(screen.getByRole('button', { name: 'Transcribe' }));
      await voice.flush();
      const input = screen.getByRole('textbox', { name: 'Message' });
      expect(input).toHaveValue('Existing draft\nhello\nworld');
      expect(send).not.toHaveBeenCalled();
      rerender(chat(sandbox));
      fireEvent.change(input, { target: { value: 'hello\nedited' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send' }));
      await waitFor(() => expect(input).toHaveValue(''));
      expect(send).toHaveBeenCalledExactlyOnceWith(current.id, 'hello\nedited', expect.any(String), expect.any(String), expect.any(AbortSignal));
    } finally {
      act(() => voice.controller.dispose());
      if (media) Object.defineProperty(navigator, 'mediaDevices', media);
      else Reflect.deleteProperty(navigator, 'mediaDevices');
    }
  });
});

it('uses the ordinary header with selected metadata and an optional confirmed delete action', async () => {
  vi.spyOn(api, 'sessionConversations').mockResolvedValue({ current: null, conversations: [] });
  const onDelete = vi.fn();
  render(<HeadlessSandboxView sandbox={sandbox} onDelete={onDelete} />);
  const heading = screen.getByRole('heading', { name: initialTabTitle('codex', sandbox.repository_path) });
  const header = heading.closest('header');
  expect(header).toBeInTheDocument();
  expect(header).toContainElement(heading.closest('.terminal-header'));
  expect(screen.getByText('group/task-tracker')).toHaveClass('header-repository');
  expect(screen.queryByText('API', { exact: true })).not.toBeInTheDocument();
  expect(await screen.findByText('API', { exact: true })).toBeInTheDocument();
  expect(screen.getByText('Titan')).toHaveClass('header-sandbox-badge');
  expect(screen.getByRole('region', { name: 'Agents' })).toHaveTextContent('gpt-6-sol· high');
  expect(screen.queryByRole('img', { name: /Working|Idle/ })).not.toBeInTheDocument();
  expect(screen.queryByText('Sandbox details')).not.toBeInTheDocument();
  expect(screen.queryByRole('button', { name: /Rename|Close tab|Open terminal/i })).not.toBeInTheDocument();
  expect(onDelete).not.toHaveBeenCalled();
});

it('names the selection with V1 catalog labels and keeps values V1 no longer lists', async () => {
  vi.spyOn(api, 'agents').mockResolvedValue({ agents: { codex: { can_launch: true, reason: '', label: 'Codex', models: [{ id: 'gpt-6-sol', label: 'GPT-6 Sol', supports_effort: true }], efforts: [{ id: 'high', label: 'High' }] } } });
  render(<HeadlessSandboxView sandbox={sandbox} onDelete={vi.fn()} />);
  expect(await screen.findByText('GPT-6 Sol')).toBeInTheDocument();
  expect(screen.getByRole('region', { name: 'Agents' })).toHaveTextContent('GPT-6 Sol· High');
  cleanup();
  render(<HeadlessSandboxView sandbox={{ ...sandbox, agent_selection: { kind: 'codex', model: 'gpt-retired', effort: 'high' } }} onDelete={vi.fn()} />);
  expect(await screen.findByText('gpt-retired')).toBeInTheDocument();
});

it('has a neutral missing-data fallback without original bot metadata', () => {
  render(<HeadlessSandboxView sandbox={{ ...sandbox, display_title: 'API session', repository_path: undefined, agent_selection: undefined }} onDelete={vi.fn()} />);
  expect(screen.getByRole('heading', { name: 'API session' })).toBeInTheDocument();
  expect(screen.getByRole('region', { name: 'Agents' })).toHaveTextContent(/^Model unavailable$/);
});

it('renders the recap under the header and keeps an explicit task as the heading', () => {
  const { rerender } = render(<HeadlessSandboxView sandbox={{ ...sandbox, recap: { summary: 'Fixing login.', updated_at: new Date(now).toISOString() } }} onDelete={vi.fn()} />);
  expect(screen.getByText('Fixing login.').closest('header')).toBeInTheDocument();
  const task = 'Update the sign-in flow · example/chat · milestone 123';
  rerender(<HeadlessSandboxView sandbox={{ ...sandbox, task_description: task, display_title: task, recap: { summary: 'Old recap', updated_at: new Date(now).toISOString() } }} onDelete={vi.fn()} />);
  const heading = screen.getByRole('heading', { name: task });
  expect(heading.closest('header')).toBeInTheDocument();
  expect(screen.getAllByText(task)).toHaveLength(1);
  expect(heading).toContainElement(screen.getByText(task));
  expect(screen.queryByText('Old recap')).not.toBeInTheDocument();
});

it('uses the headless recap action with the existing compare-and-swap', async () => {
  const initial = { ...sandbox, recap_enabled: false, recap_setting_revision: 4 };
  const confirmed = { ...initial, recap_enabled: true, recap_setting_revision: 5 };
  const patch = vi.spyOn(api, 'updateSessionRecap').mockResolvedValue({ session: confirmed });
  const onRecapChanged = vi.fn();
  const view = (value: Session) => <HeadlessSandboxView sandbox={value} onDelete={vi.fn()} onRecapChanged={onRecapChanged} />;
  const { rerender } = render(view(initial));
  fireEvent.click(screen.getByRole('heading', { level: 1 }).querySelector('button')!);
  const toggle = screen.getByRole('menuitemcheckbox', { name: 'Recap' });
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  await waitFor(() => expect(onRecapChanged).toHaveBeenCalledWith(confirmed));
  expect(patch).toHaveBeenCalledWith(sandbox.id, 4, true);
  const recap = { summary: 'Persisted recap', updated_at: new Date(now).toISOString() };
  rerender(view({ ...confirmed, recap }));
  expect(toggle).toBeChecked();
  expect(screen.getByText(recap.summary)).toBeVisible();
  rerender(view({ ...initial, recap }));
  expect(screen.queryByText(recap.summary)).not.toBeInTheDocument();
  rerender(view({ ...initial, task_description: 'Update the sign-in flow', display_title: 'Update the sign-in flow' }));
  expect(screen.queryByRole('menuitemcheckbox', { name: 'Recap' })).not.toBeInTheDocument();
});

it("uses the custom name and keeps the original task available with recap disabled for the task", () => {
  const task = "Check the result against the original task.";
  render(<HeadlessSandboxView sandbox={{ ...sandbox, title: "Release checks", display_title: "Release checks", task_description: task }}
    onDelete={vi.fn()} onRecapChanged={vi.fn()} />);
  expect(screen.getByRole("heading", { name: "Release checks" })).toBeVisible();
  expect(screen.getByText(task)).toBeVisible();
  expect(screen.getByText(task)).not.toHaveAttribute("aria-hidden");
  fireEvent.click(screen.getByRole("button", { name: "Release checks" }));
  expect(screen.queryByRole("menuitemcheckbox", { name: "Recap" })).not.toBeInTheDocument();
});
