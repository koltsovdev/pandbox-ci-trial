// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import './App.test.fixtures'
import { authenticatedFetch, jsonResponse, ownerWithMFA } from './App.test.fixtures'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { App } from './App'
import { api } from './api'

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
