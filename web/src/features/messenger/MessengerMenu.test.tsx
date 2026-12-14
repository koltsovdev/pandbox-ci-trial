// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api'
import { APIError } from '../../httpError'
import { SessionTitleMenu } from '../../ui/SessionTitleMenu'
import type { ConversationSnapshot } from '../conversationHistory/types'
import { MessengerMenu } from './MessengerMenu'
import { messengerMode } from './messenger'

const snapshot = (fields: Partial<ConversationSnapshot> = {}): ConversationSnapshot => ({
  id: 'conversation', session_id: 'sandbox', status: 'active', state_seq: 4, participants: [], ...fields,
});
const refusal = (code: string, status = 409, retryAfterMs = 0) =>
  new APIError({status, code, body: {error: {code}}, message: `server text for ${code}`, retryAfterMs});

function openMenu(value: ConversationSnapshot, repository = '42') {
  const view = render(<SessionTitleMenu id="sandbox" title="Release"
    messenger={<MessengerMenu snapshot={value} repository={repository} />} />);
  fireEvent.click(screen.getByRole('button', {name: /Release/}));
  const group = screen.getByRole('group', {name: 'Messenger'});
  const item = (name: string) => within(group).getByRole('menuitemradio', {name});
  return {view, group, item};
}

describe('MessengerMenu', () => {
  afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); });

  it('reads the position of a snapshot and of a recent configuration', () => {
    expect(messengerMode(snapshot())).toBe('off');
    expect(messengerMode(snapshot({messenger: 'on'}))).toBe('all');
    expect(messengerMode(snapshot({messenger_scope: 'project'}))).toBe('project');
    expect(messengerMode({messenger: true})).toBe('all');
    expect(messengerMode({messenger: false, messenger_scope: 'project'})).toBe('project');
    expect(messengerMode(undefined)).toBe('off');
  });

  it('marks the current position and switches it on and off', async () => {
    const change = vi.spyOn(api, 'changeMessenger').mockResolvedValueOnce({mode: 'all', changed: true})
      .mockResolvedValueOnce({mode: 'off', changed: true});
    const {item} = openMenu(snapshot());
    expect(item('Off')).toHaveAttribute('aria-checked', 'true');
    expect(item('All')).toHaveAttribute('aria-checked', 'false');
    await act(async () => { fireEvent.click(item('All')); });
    expect(change).toHaveBeenLastCalledWith('conversation', 'all', 'off');
    expect(item('All')).toHaveAttribute('aria-checked', 'true');
    expect(item('Off')).toHaveAttribute('aria-checked', 'false');
    await act(async () => { fireEvent.click(item('Off')); });
    expect(change).toHaveBeenLastCalledWith('conversation', 'off', 'all');
    expect(item('Off')).toHaveAttribute('aria-checked', 'true');
    fireEvent.click(item('Off'));
    expect(change).toHaveBeenCalledTimes(2);
  });

  it('follows the next snapshot once it arrives', async () => {
    vi.spyOn(api, 'changeMessenger').mockResolvedValue({mode: 'project', changed: true});
    const {view, item} = openMenu(snapshot({messenger: 'on'}));
    await act(async () => { fireEvent.click(item('This project')); });
    expect(item('This project')).toHaveAttribute('aria-checked', 'true');
    view.rerender(<SessionTitleMenu id="sandbox" title="Release"
      messenger={<MessengerMenu snapshot={snapshot({state_seq: 6})} repository="42" />} />);
    expect(item('Off')).toHaveAttribute('aria-checked', 'true');
  });

  it('shows a refusal in plain words and keeps the position', async () => {
    vi.spyOn(api, 'changeMessenger').mockRejectedValueOnce(refusal('participant_turn_running'))
      .mockRejectedValueOnce(refusal('messenger_sends_pending'))
      .mockRejectedValueOnce(refusal('conversation_unconfirmed', 503))
      .mockRejectedValueOnce(refusal('something_new'));
    const {group, item} = openMenu(snapshot({messenger: 'on'}));
    await act(async () => { fireEvent.click(item('Off')); });
    expect(within(group).getByRole('alert')).toHaveTextContent('Can be changed after the current turn.');
    expect(item('All')).toHaveAttribute('aria-checked', 'true');
    await act(async () => { fireEvent.click(item('Off')); });
    expect(within(group).getByRole('alert')).toHaveTextContent('Messages to other sandboxes are still on their way.');
    await act(async () => { fireEvent.click(item('Off')); });
    expect(within(group).getByRole('alert')).toHaveTextContent("The change couldn't be confirmed.");
    await act(async () => { fireEvent.click(item('Off')); });
    expect(within(group).getByRole('alert')).toHaveTextContent('server text for something_new');
    expect(item('All')).toHaveAttribute('aria-checked', 'true');
  });

  it('waits while V1 checks the background work, then switches', async () => {
    vi.useFakeTimers();
    const change = vi.spyOn(api, 'changeMessenger').mockRejectedValueOnce(refusal('checking_background_work', 409, 1000))
      .mockResolvedValueOnce({mode: 'all', changed: true});
    const {group, item} = openMenu(snapshot());
    await act(async () => { fireEvent.click(item('All')); });
    expect(within(group).getByRole('status')).toHaveTextContent('Switching the messenger…');
    expect(item('Off')).toHaveAttribute('aria-disabled', 'true');
    await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    expect(change).toHaveBeenCalledTimes(2);
    expect(item('All')).toHaveAttribute('aria-checked', 'true');
    expect(within(group).queryByRole('status')).toBeNull();
    expect(within(group).queryByRole('alert')).toBeNull();
  });

  it('gives up after a few background checks', async () => {
    vi.useFakeTimers();
    vi.spyOn(api, 'changeMessenger').mockRejectedValue(refusal('checking_background_work', 409, 1000));
    const {group, item} = openMenu(snapshot());
    await act(async () => { fireEvent.click(item('All')); });
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
    expect(api.changeMessenger).toHaveBeenCalledTimes(5);
    expect(within(group).getByRole('alert')).toHaveTextContent('The agent still has background work.');
    expect(item('Off')).toHaveAttribute('aria-checked', 'true');
  });

  it('needs a repository for This project and a runtime with the messenger', () => {
    const change = vi.spyOn(api, 'changeMessenger');
    const {view, item} = openMenu(snapshot(), '');
    expect(item('This project')).toBeDisabled();
    expect(within(screen.getByRole('group', {name: 'Messenger'})).getByRole('status')).toHaveTextContent('This project needs a repository.');
    expect(item('All')).toBeEnabled();
    view.unmount();
    const unsupported = openMenu(snapshot({messenger: 'unsupported'}));
    expect(unsupported.item('All')).toHaveAttribute('aria-checked', 'true');
    for (const name of ['Off', 'This project', 'All']) expect(unsupported.item(name)).toBeDisabled();
    expect(within(unsupported.group).getByRole('status')).toHaveTextContent("This sandbox doesn't support the messenger.");
    expect(change).not.toHaveBeenCalled();
  });
});
