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
