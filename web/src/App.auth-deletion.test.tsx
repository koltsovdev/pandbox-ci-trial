// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest';
import './App.test.fixtures';
import { authenticatedFetch, findButtonByText, jsonResponse } from './App.test.fixtures';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { App } from './App';

it('handles typed auth before adding a Sandbox deletion reference and never replays DELETE', async () => {
  let deletes = 0;
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/v1/sessions') return jsonResponse({ sessions: [{ id: 'sandbox-1', status: 'ready', capabilities: [], created_at: new Date().toISOString() }] });
    if (path === '/v1/sessions/sandbox-1/close-check') return jsonResponse({ close_check: { clean: true } });
    if (init?.method === 'DELETE') {
      deletes++;
      return { ...jsonResponse({ error: { code: 'mfa_required', message: 'Verify identity' } }, 403), headers: new Headers({ 'X-Request-ID': 'auth-delete-reference' }) };
    }
  }));
  render(<App />);
  fireEvent.click(await findButtonByText('Delete sandbox'));
  const challenge = await screen.findByRole('main', { name: 'Verify your identity' });
  fireEvent.change(within(challenge).getByLabelText('Authentication code'), { target: { value: '123456' } });
  fireEvent.click(within(challenge).getByRole('button', { name: 'Verify' }));
  await waitFor(() => expect(screen.queryByRole('main', { name: 'Verify your identity' })).not.toBeInTheDocument());
  expect(screen.queryByText(/Reference: auth-delete-reference/)).not.toBeInTheDocument();
  expect(screen.getByText(/Deletion was not submitted. Review the Sandbox and delete it again/)).toBeVisible();
  await act(async () => {});
  expect(deletes).toBe(1);
});

it('reads the exact Sandbox after a lost DELETE acknowledgement without replaying deletion', async () => {
  let deletes = 0, reads = 0;
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/v1/sessions') return jsonResponse({ sessions: [{ id: 'sandbox-1', status: 'ready', capabilities: [], created_at: new Date().toISOString() }] });
    if (path === '/v1/sessions/sandbox-1/close-check') return jsonResponse({ close_check: { clean: true } });
    if (path.startsWith('/v1/sessions/sandbox-1?') && init?.method === 'DELETE') { deletes++; throw new TypeError('lost acknowledgement'); }
    if (path === '/v1/sessions/sandbox-1') { reads++; return jsonResponse({ session: { id: 'sandbox-1', status: 'deleted', capabilities: [], created_at: new Date().toISOString() } }); }
  }));
  render(<App />);
  fireEvent.click(await findButtonByText('Delete sandbox'));
  expect(await screen.findByText('Sandbox deletion confirmed.')).toBeVisible();
  expect({ deletes, reads }).toEqual({ deletes: 1, reads: 1 });
});

it.each(['mfa', 'logout'] as const)('fences a late deletion read-back across %s and never repeats DELETE', async mode => {
  let deletes = 0, reads = 0;
  let release!: (value: ReturnType<typeof jsonResponse>) => void;
  const late = new Promise<ReturnType<typeof jsonResponse>>(resolve => { release = resolve; });
  const sandbox = { id: 'sandbox-1', status: 'ready', capabilities: [], created_at: new Date().toISOString() };
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/v1/sessions') return jsonResponse({ sessions: [sandbox] });
    if (path === '/v1/sessions/sandbox-1/close-check') return jsonResponse({ close_check: { clean: true } });
    if (path.startsWith('/v1/sessions/sandbox-1?') && init?.method === 'DELETE') { deletes++; throw new TypeError('lost acknowledgement'); }
    if (path === '/v1/sessions/sandbox-1') { reads++; return reads === 1 ? late : jsonResponse({ session: sandbox }); }
  }));
  render(<App />);
  fireEvent.click(await findButtonByText('Delete sandbox'));
  await waitFor(() => expect(reads).toBe(1));
  await act(async () => { window.dispatchEvent(new CustomEvent(mode === 'mfa' ? 'pandbox-auth-required' : 'pandbox-session-lost')); });
  if (mode === 'mfa') {
    const challenge = await screen.findByRole('main', { name: 'Verify your identity' });
    fireEvent.change(within(challenge).getByLabelText('Authentication code'), { target: { value: '123456' } });
    fireEvent.click(within(challenge).getByRole('button', { name: 'Verify' }));
    expect(await screen.findByText('The Sandbox is still present. Review it and delete it again if needed.')).toBeVisible();
  } else await screen.findByRole('heading', { name: 'Sign in' });
  await act(async () => { release(jsonResponse({ session: { ...sandbox, status: 'deleted' } })); });
  expect(screen.queryByText('Sandbox deletion confirmed.')).not.toBeInTheDocument();
  expect(deletes).toBe(1);
});

it('preserves an ordinary deletion error reference while read-back cannot resolve its outcome', async () => {
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/v1/sessions') return jsonResponse({ sessions: [{ id: 'sandbox-1', status: 'ready', capabilities: [], created_at: new Date().toISOString() }] });
    if (path === '/v1/sessions/sandbox-1/close-check') return jsonResponse({ close_check: { clean: true } });
    if (init?.method === 'DELETE') return { ...jsonResponse({ error: { code: 'delete_failed', message: 'Deletion unavailable' } }, 503), headers: new Headers({ 'X-Request-ID': 'ordinary-delete-reference' }) };
    if (path === '/v1/sessions/sandbox-1') throw new TypeError('read unavailable');
  }));
  render(<App />);
  fireEvent.click(await findButtonByText('Delete sandbox'));
  expect(await screen.findByText('Sandbox deletion could not be confirmed. Check its current state before trying again. (Reference: ordinary-delete-reference)')).toBeVisible();
});

it('does not let an old unknown-outcome read overwrite a newer explicit deletion result', async () => {
  let deletes = 0, reads = 0;
  let release!: (value: ReturnType<typeof jsonResponse>) => void;
  const late = new Promise<ReturnType<typeof jsonResponse>>(resolve => { release = resolve; });
  const sandbox = { id: 'sandbox-1', status: 'ready', capabilities: [], created_at: new Date().toISOString() };
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/v1/sessions') return jsonResponse({ sessions: [sandbox] });
    if (path === '/v1/sessions/sandbox-1/close-check') return jsonResponse({ close_check: { clean: true } });
    if (path.startsWith('/v1/sessions/sandbox-1?') && init?.method === 'DELETE') {
      deletes++;
      if (deletes === 1) throw new TypeError('lost acknowledgement');
      return jsonResponse({ session: { ...sandbox, status: 'deleting', ready_for_work: false, deletion_phase: 'delete_resources', operation_id: 'new-delete' } }, 202);
    }
    if (path === '/v1/sessions/sandbox-1') { reads++; return late; }
  }));
  render(<App />);
  fireEvent.click(await findButtonByText('Delete sandbox'));
  await waitFor(() => expect(reads).toBe(1));
  fireEvent.click(screen.getByRole('button', { name: 'Delete sandbox' }));
  await screen.findByRole('heading', { name: 'Deleting sandbox' });
  await act(async () => { release(jsonResponse({ session: sandbox })); });
  expect(screen.queryByText('The Sandbox is still present. Review it and delete it again if needed.')).not.toBeInTheDocument();
  expect(deletes).toBe(2);
});
