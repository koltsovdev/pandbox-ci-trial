// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { AuthGate } from './AuthGate'

afterEach(() => { cleanup(); vi.unstubAllGlobals() })

it('completes a persisted login MFA challenge through the login endpoint', async () => {
  const fetch = vi.fn(async (url: string) => {
    if (url === '/api/v1/auth/me') return response({ owner: { id: 'owner', username: 'alice' }, auth: { credential_type: 'login_mfa', mfa_enabled: true, mfa_required: true } })
    return response({ error: { code: 'unauthorized', message: 'Authentication required' } }, 401)
  })
  vi.stubGlobal('fetch', fetch)
  render(<AuthGate>{() => <p>Authenticated</p>}</AuthGate>)
  await screen.findByRole('heading', { name: 'Verify your identity' })
  const verify = screen.getByRole('button', { name: 'Verify' })
  const recovery = screen.getByRole('button', { name: 'use recovery code' })
  expect(verify).toHaveClass('auth-verify')
  expect(recovery).toHaveClass('auth-factor-toggle')
  expect(verify.compareDocumentPosition(recovery) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  fireEvent.change(screen.getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(verify)
  await waitFor(() => expect(fetch.mock.calls.some(([url]) => url === '/api/v1/auth/two-factor')).toBe(true))
})

function response(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
}

it('returns an expired login MFA challenge to an actionable sign-in screen', async () => {
  let login = false;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/api/v1/auth/me') return response({ owner: { id: 'owner', username: 'alice' }, auth: { credential_type: 'login_mfa', mfa_enabled: true, mfa_required: true } });
    if (url === '/api/v1/auth/login') { login = true; return response({ error: { code: 'invalid_credentials', message: 'Check credentials' } }, 401); }
    return response({ error: { code: 'mfa_required', message: 'Two-factor challenge is required' } }, 401);
  }));
  render(<AuthGate>{() => <p>Authenticated</p>}</AuthGate>);
  await screen.findByRole('heading', { name: 'Verify your identity' });
  fireEvent.change(screen.getByLabelText('Authentication code'), { target: { value: '123456' } });
  fireEvent.click(screen.getByRole('button', { name: 'Verify' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Sign-in verification expired. Sign in again');
  expect(screen.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  expect(screen.queryByRole('button', { name: 'Verify' })).not.toBeInTheDocument();
  fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'alice' } });
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'new-password' } });
  fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
  await waitFor(() => expect(login).toBe(true));
});

it.each(['authentication', 'recovery'] as const)('keeps a rejected %s factor retryable with the production invalid_credentials protocol', async mode => {
  let verified = false, attempts = 0;
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/api/v1/auth/me') return response({ owner: { id: 'owner', username: 'alice' }, auth: { credential_type: verified ? 'browser' : 'login_mfa', mfa_enabled: true, mfa_required: !verified } });
    if (url === '/api/v1/auth/two-factor') {
      attempts++;
      if (attempts === 1) return response({ error: { code: 'invalid_credentials', message: 'Authentication credential is invalid' } }, 401);
      verified = true;
      return response({});
    }
    return new Response(null, { status: 204 });
  }));
  const { MantineProvider } = await import('@mantine/core');
  render(<MantineProvider><AuthGate>{() => <p>Authenticated</p>}</AuthGate></MantineProvider>);
  await screen.findByRole('heading', { name: 'Verify your identity' });
  if (mode === 'recovery') fireEvent.click(screen.getByRole('button', { name: 'use recovery code' }));
  const label = mode === 'recovery' ? 'Recovery code' : 'Authentication code';
  fireEvent.change(screen.getByLabelText(label), { target: { value: mode === 'recovery' ? 'wrong-code' : '000000' } });
  fireEvent.click(screen.getByRole('button', { name: 'Verify' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Authentication credential is invalid');
  expect(screen.getByRole('heading', { name: 'Verify your identity' })).toBeVisible();
  fireEvent.change(screen.getByLabelText(label), { target: { value: mode === 'recovery' ? 'valid-code' : '123456' } });
  fireEvent.click(screen.getByRole('button', { name: 'Verify' }));
  expect(await screen.findByText('Authenticated')).toBeVisible();
  expect(attempts).toBe(2);
});
