import '@testing-library/jest-dom/vitest'
import '../../App.test.fixtures'
import { MantineProvider } from '@mantine/core'
import { useState } from 'react'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { vi } from 'vitest'
import { api } from '../../api'
import { AuthGate, type AuthControls } from './AuthGate'

export const session = { owner: { id: 'owner', username: 'owner', setup_state: 'active', mfa_enabled: true },
  auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: false, token_action_until: '2099-01-01T00:00:00Z' } }
export const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
export const unavailable = () => response({ error: { code: 'temporarily_unavailable', message: 'Session read unavailable' } }, 503)
export const expired = () => response({ error: { code: 'unauthorized', message: 'Retired cookie' } }, 401)
export function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(done => { resolve = done })
  return { promise, resolve }
}
export function mockAuth(handler: (path: string, init?: RequestInit) => Response | Promise<Response> | undefined) {
  vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (path === '/api/v1/diagnostics/codex-connection') return Promise.resolve(new Response(null, { status: 204 }))
    return Promise.resolve(handler(path, init) ?? response({}))
  }))
}
function Actions({ controls }: { controls: AuthControls }) {
  const [secret, setSecret] = useState('')
  const issue = async () => { const token = await api.createServiceToken('regression', ['sessions:read']); setSecret(token.token) }
  return <><p>Signed in</p><p>{secret}</p><button onClick={() => controls.requestFresh(issue, undefined, 'token')}>Sensitive action</button><button onClick={() => controls.resumeAfterMFA(issue, () => {})}>Resume after MFA</button><button onClick={() => void controls.logout()}>Sign out</button></>
}
export function renderAuth() {
  render(<MantineProvider><AuthGate>{(_owner, controls) => <Actions controls={controls} />}</AuthGate></MantineProvider>)
  return screen.findByText('Signed in')
}
export async function openConfirmation() {
  fireEvent.click(screen.getByRole('button', { name: 'Sensitive action' }))
  return screen.findByRole('dialog', { name: 'Confirm this sensitive action' })
}
export function submitFactor(dialog: HTMLElement, button = 'Continue') {
  fireEvent.change(within(dialog).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(dialog).getByRole('button', { name: button }))
}
