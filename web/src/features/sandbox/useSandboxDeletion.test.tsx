// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { api, type Session } from '../../api';
import { setAccessPhase } from '../auth/authContext';
import { clearConnectionDiagnostics } from '../../connectionDiagnostics';
import { useSandboxDeletion } from './useSandboxDeletion';
import { SANDBOX_DELETE_READBACK_TIMEOUT_MS, type SandboxDeletionCallbacks } from './sandboxDeletion';

const target: Session = { id: 'target', display_title: 'Sandbox target', status: 'ready', capabilities: [], created_at: '2026-10-26T00:00:00Z' };
const closeCheck = { clean: true, active_terminal: false, active_executions: 0, modified_files: [], untracked_files: [], ignored_files: [], local_commits: [], stashes: [], ahead_by: 0, has_upstream: false, active_file_writes: 0 };
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { resolve, promise };
}
function setup() {
  const callbacks: SandboxDeletionCallbacks = { accepted: vi.fn(), observed: vi.fn(), closeReport: vi.fn(), notice: vi.fn() };
  return { ...renderHook(() => useSandboxDeletion(callbacks)), callbacks };
}
beforeEach(() => {
  setAccessPhase('ready');
  vi.spyOn(api, 'closeCheck').mockResolvedValue({ close_check: closeCheck });
  vi.spyOn(api, 'deleteSession').mockRejectedValue(new TypeError('lost acknowledgement'));
  vi.spyOn(api, 'session').mockResolvedValue({ session: { ...target, status: 'deleted' } });
});
afterEach(() => { cleanup(); setAccessPhase('ready'); clearConnectionDiagnostics(); vi.useRealTimers(); vi.restoreAllMocks(); });

it('confirms an unknown result through the exact resource without replaying DELETE', async () => {
  const { result, callbacks } = setup();
  await act(async () => { await result.current(target); });
  await waitFor(() => expect(callbacks.observed).toHaveBeenCalledWith(target.id, expect.objectContaining({ status: 'deleted' })));
  expect(api.session).toHaveBeenCalledWith(target.id, expect.any(AbortSignal));
  expect(callbacks.notice).toHaveBeenLastCalledWith('Sandbox deletion confirmed.');
  expect(callbacks.accepted).not.toHaveBeenCalled();
  expect(api.deleteSession).toHaveBeenCalledTimes(1);
});

it('retires the old observation when a newer explicit action is accepted', async () => {
  const old = deferred<Awaited<ReturnType<typeof api.session>>>();
  vi.mocked(api.session).mockReturnValueOnce(old.promise);
  const { result, callbacks } = setup();
  await act(async () => { await result.current(target); });
  await waitFor(() => expect(api.session).toHaveBeenCalledTimes(1));
  vi.mocked(api.deleteSession).mockResolvedValueOnce({ session: { ...target, status: 'deleting' } });
  await act(async () => { await result.current(target); });
  await act(async () => { old.resolve({ session: target }); });
  expect(callbacks.accepted).toHaveBeenCalledTimes(1);
  expect(callbacks.observed).not.toHaveBeenCalled();
  expect(api.deleteSession).toHaveBeenCalledTimes(2);
});

it('resumes only reads after MFA and fences old observations and stopped actions', async () => {
  const old = deferred<Awaited<ReturnType<typeof api.session>>>();
  vi.mocked(api.session).mockReturnValueOnce(old.promise).mockResolvedValueOnce({ session: target });
  const { result, callbacks, unmount } = setup();
  await act(async () => { await result.current(target); });
  await waitFor(() => expect(api.session).toHaveBeenCalledTimes(1));
  await act(async () => { setAccessPhase('recheck_required'); });
  await act(async () => { setAccessPhase('ready'); });
  await waitFor(() => expect(callbacks.observed).toHaveBeenCalledWith(target.id, target));
  await act(async () => { old.resolve({ session: { ...target, status: 'deleted' } }); });
  expect(callbacks.observed).toHaveBeenCalledTimes(1);
  const stoppedAction = result.current;
  unmount();
  await stoppedAction(target);
  expect(api.deleteSession).toHaveBeenCalledTimes(1);
});

it('bounds observation time and ignores a response delivered after its deadline', async () => {
  vi.useFakeTimers();
  const late = deferred<Awaited<ReturnType<typeof api.session>>>();
  vi.mocked(api.session).mockReturnValueOnce(late.promise);
  const { result, callbacks } = setup();
  await act(async () => { await result.current(target); });
  await act(async () => { await vi.advanceTimersByTimeAsync(SANDBOX_DELETE_READBACK_TIMEOUT_MS); });
  expect(vi.mocked(api.session).mock.calls[0][1]?.aborted).toBe(true);
  expect(callbacks.notice).toHaveBeenLastCalledWith('Sandbox deletion could not be confirmed. Check its current state before trying again.');
  await act(async () => { late.resolve({ session: { ...target, status: 'deleted' } }); });
  expect(callbacks.observed).not.toHaveBeenCalled();
  expect(api.deleteSession).toHaveBeenCalledTimes(1);
});

it.each([undefined, { session: { ...target, id: 'another' } }])('does not claim absence from malformed or mismatched evidence: %s', async response => {
  vi.mocked(api.session).mockResolvedValueOnce(response as Awaited<ReturnType<typeof api.session>>);
  const { result, callbacks } = setup();
  await act(async () => { await result.current(target); });
  await waitFor(() => expect(callbacks.notice).toHaveBeenLastCalledWith('Sandbox deletion could not be confirmed. Check its current state before trying again.'));
  expect(callbacks.observed).not.toHaveBeenCalled();
  expect(api.deleteSession).toHaveBeenCalledTimes(1);
});

it.each([
  { status: 'ready', deletion_phase: 'pending' },
  { status: 'checking_close', deletion_phase: 'inspect_close' },
])('recognizes an admitted deletion before deleting status: $status/$deletion_phase', async projection => {
  vi.mocked(api.session).mockResolvedValueOnce({ session: { ...target, ...projection, operation_id: 'owned-delete' } });
  const { result, callbacks } = setup();
  await act(async () => { await result.current(target); });
  await waitFor(() => expect(callbacks.observed).toHaveBeenCalledTimes(1));
  expect(callbacks.notice).toHaveBeenLastCalledWith('Sandbox deletion was accepted. Waiting for confirmed cleanup.');
  expect(api.deleteSession).toHaveBeenCalledTimes(1);
});
