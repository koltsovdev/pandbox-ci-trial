// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import './App.test.fixtures'
import { authenticatedFetch, jsonResponse, ownerWithMFA } from './App.test.fixtures'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { App } from './App'
import { api } from './api'
import { setAccessPhase } from './features/auth/authContext'

it('recovers interrupted reads without an auth toast, remount, or stale 403 regression', async () => {
  setAccessPhase('ready')
  let integrations = 0
  let tools = 0
  let rechecks = 0
  let releaseOld!: (value: ReturnType<typeof jsonResponse>) => void
  const old = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseOld = resolve })
  vi.stubGlobal('fetch', authenticatedFetch(async path => {
    if (path === '/api/v1/auth/me') return jsonResponse({ owner: ownerWithMFA(), auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: false } })
    if (path === '/api/v1/integrations') {
      integrations++
      if (integrations === 2) return jsonResponse({ error: { code: 'mfa_required', message: 'Verify your identity to continue' } }, 403)
      if (integrations === 1) return old
      return jsonResponse({ integrations: { gitlab: true, codex_connection: {can_launch: false,  state: 'not_connected' } } })
    }
    if (path === '/v1/tools') { tools++; return jsonResponse({ tools: [] }) }
    if (path === '/api/v1/auth/recheck') { rechecks++; return jsonResponse({}) }
  }))
  const oldRequest = api.integrations().catch(reason => reason)
  render(<App />)
  const dialog = await screen.findByRole('main', { name: 'Verify your identity' })
  const workspace = document.querySelector('.app-shell') ?? document.querySelector('[inert]')!.firstElementChild
  fireEvent.change(within(dialog).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(dialog).getByRole('button', { name: 'Verify' }))
  await waitFor(() => expect(screen.queryByRole('main', { name: 'Verify your identity' })).not.toBeInTheDocument())
  await waitFor(() => expect(tools).toBe(1))
  expect(screen.queryByText('Verify your identity to continue')).not.toBeInTheDocument()
  expect(workspace?.isConnected).toBe(true)
  await act(async () => { releaseOld(jsonResponse({ error: { code: 'mfa_required', message: 'Old identity warning' } }, 403)); await oldRequest })
  expect(screen.queryByRole('main', { name: 'Verify your identity' })).not.toBeInTheDocument()
  expect(screen.queryByText('Old identity warning')).not.toBeInTheDocument()
  expect(rechecks).toBe(1)
  expect(integrations).toBe(3)
})

it('waits for authoritative usable access before starting initial protected reads', async () => {
  let confirmed = false
  let reads = 0
  let rechecks = 0
  vi.stubGlobal('fetch', authenticatedFetch(async path => {
    if (path === '/api/v1/auth/me') return jsonResponse({ owner: ownerWithMFA(), auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: !confirmed } })
    if (path === '/api/v1/integrations') { reads++; return jsonResponse({ integrations: { gitlab: false, codex_connection: {can_launch: false,  state: 'not_connected' } } }) }
    if (path === '/api/v1/auth/recheck') { rechecks++; return jsonResponse({}) }
  }))
  render(<App />)
  let dialog = await screen.findByRole('main', { name: 'Verify your identity' })
  expect(reads).toBe(0)
  fireEvent.change(within(dialog).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(dialog).getByRole('button', { name: 'Verify' }))
  expect(await within(dialog).findByRole('alert')).toHaveTextContent('still requires identity verification')
  expect(reads).toBe(0)
  confirmed = true
  dialog = screen.getByRole('main', { name: 'Verify your identity' })
  fireEvent.click(within(dialog).getByRole('button', { name: 'Verify' }))
  await waitFor(() => expect(reads).toBe(1))
  expect(rechecks).toBe(2)
  await waitFor(() => expect(screen.queryByRole('main', { name: 'Verify your identity' })).not.toBeInTheDocument())
})

it('suspends reads when fresh-action session confirmation still requires global MFA', async () => {
  let rechecks = 0
  let posts = 0
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/api/v1/auth/me') return jsonResponse({ owner: ownerWithMFA(), auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: rechecks === 1, token_action_until: new Date(Date.now() + 300_000).toISOString() } })
    if (path === '/api/v1/auth/recheck') { rechecks++; return jsonResponse({}) }
    if (path === '/api/v1/service-tokens' && init?.method === 'POST') {
      posts++
      return posts === 1 ? jsonResponse({ error: { code: 'recent_auth_required', message: 'Confirm issuance' } }, 403)
        : jsonResponse({ service_token: { id: 'original', name: 'original', scopes: [] }, token: 'original-action-secret' }, 201)
    }
    if (path === '/api/v1/service-tokens') return jsonResponse({ service_tokens: [] })
  }))
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: /Settings/ }))
  fireEvent.click(screen.getByRole('tab', { name: "Integrations" }))
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(screen.getByLabelText('Token name'), { target: { value: 'original' } })
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }))
  const challenge = await screen.findByRole('dialog', { name: 'Confirm this sensitive action' })
  fireEvent.change(within(challenge).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(challenge).getByRole('button', { name: 'Continue' }))
  expect(await within(challenge).findByRole('alert')).toHaveTextContent('still requires identity verification')
  expect(document.querySelector('.app-shell')?.closest('[inert]')).not.toBeNull()
  expect(screen.queryByLabelText('Token name')).not.toBeInTheDocument()
  await expect(api.integrations()).rejects.toMatchObject({ interruption: 'blocked' })
  expect(posts).toBe(1)
  await waitFor(() => expect(within(challenge).getByRole('button', { name: 'Continue' })).toBeEnabled())
  fireEvent.click(within(challenge).getByRole('button', { name: 'Continue' }))
  expect(await screen.findByLabelText("Token secret")).toBeVisible()
  expect(screen.getByLabelText("Token secret")).toHaveValue("original-action-secret")
  expect(posts).toBe(2)
  expect(rechecks).toBe(2)
})

it('invalidates the pending action when session confirmation changes identity before usable assurance', async () => {
  let confirmed = false
  let posts = 0
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/api/v1/auth/me') return jsonResponse({ owner: { ...ownerWithMFA(), id: confirmed ? 'replacement-owner' : 'owner' }, auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: confirmed } })
    if (path === '/api/v1/auth/recheck') { confirmed = true; return jsonResponse({}) }
    if (path === '/api/v1/service-tokens' && init?.method === 'POST') { posts++; return jsonResponse({ error: { code: 'recent_auth_required', message: 'Confirm issuance' } }, 403) }
    if (path === '/api/v1/service-tokens') return jsonResponse({ service_tokens: [] })
  }))
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: /Settings/ }))
  fireEvent.click(screen.getByRole('tab', { name: "Integrations" }))
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(screen.getByLabelText('Token name'), { target: { value: 'retired owner draft' } })
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }))
  const challenge = await screen.findByRole('dialog', { name: 'Confirm this sensitive action' })
  fireEvent.change(within(challenge).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(challenge).getByRole('button', { name: 'Continue' }))
  expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeVisible()
  expect(screen.queryByLabelText('Token name')).not.toBeInTheDocument()
  await expect(api.integrations()).rejects.toMatchObject({ interruption: 'blocked' })
  expect(posts).toBe(1)
})

it('recovers an old interrupted initial read after same-user fresh authentication', async () => {
  let integrations = 0
  let tools = 0
  let posts = 0
  let verifying = false
  let releaseRead!: (value: ReturnType<typeof jsonResponse>) => void
  let releaseFactor!: (value: ReturnType<typeof jsonResponse>) => void
  const oldRead = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseRead = resolve })
  const factor = new Promise<ReturnType<typeof jsonResponse>>(resolve => { releaseFactor = resolve })
  vi.stubGlobal('fetch', authenticatedFetch(async (path, init) => {
    if (path === '/api/v1/auth/me') return jsonResponse({ owner: ownerWithMFA(), auth: { credential_type: 'browser', mfa_enabled: true, mfa_required: false, token_action_until: verifying ? new Date(Date.now() + 300_000).toISOString() : undefined } })
    if (path === '/api/v1/integrations') { integrations++; if (integrations === 1) return oldRead }
    if (path === '/v1/tools') { tools++; return jsonResponse({ tools: [] }) }
    if (path === '/api/v1/auth/recheck') { verifying = true; return factor }
    if (path === '/api/v1/service-tokens' && init?.method === 'POST') {
      posts++
      return posts === 1 ? jsonResponse({ error: { code: 'recent_auth_required', message: 'Confirm issuance' } }, 403)
        : jsonResponse({ service_token: { id: 'accepted', name: 'accepted', scopes: [] }, token: 'fresh-context-secret' }, 201)
    }
    if (path === '/api/v1/service-tokens') return jsonResponse({ service_tokens: [] })
  }))
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: /Settings/ }))
  fireEvent.click(screen.getByRole('tab', { name: "Integrations" }))
  fireEvent.click(await screen.findByRole("button", { name: "Create token" }));
  fireEvent.change(screen.getByLabelText('Token name'), { target: { value: 'accepted' } })
  fireEvent.click(within(screen.getByRole("dialog", { name: "Create token" })).getByRole("button", { name: "Create token" }))
  const challenge = await screen.findByRole('dialog', { name: 'Confirm this sensitive action' })
  fireEvent.change(within(challenge).getByLabelText('Authentication code'), { target: { value: '123456' } })
  fireEvent.click(within(challenge).getByRole('button', { name: 'Continue' }))
  await waitFor(() => expect(verifying).toBe(true))
  await act(async () => releaseRead(jsonResponse({ error: { code: 'unauthorized', message: 'Old cookie' } }, 401)))
  await act(async () => releaseFactor(jsonResponse({})))
  expect(await screen.findByLabelText("Token secret")).toBeVisible()
  expect(screen.getByLabelText("Token secret")).toHaveValue("fresh-context-secret")
  await waitFor(() => expect(tools).toBe(1))
  expect(integrations).toBe(2)
  expect(posts).toBe(2)
})
