// @vitest-environment jsdom
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import { api } from '../../api'
import { deferred, expired, mockAuth, openConfirmation, renderAuth, response, session, submitFactor, unavailable } from './verification.test.fixtures'

it('ignores a retired retry-session 401 after session expiry and a complete new MFA sign-in', async () => {
  const factor = deferred<Response>(), oldRead = deferred<Response>()
  let reads = 0, retryReadStarted = false
  mockAuth(path => {
    if (path === '/api/v1/auth/me') {
      reads++
      if (reads === 2) return unavailable()
      if (reads === 3) { retryReadStarted = true; return oldRead.promise }
      return response(session)
    }
    if (path === '/api/v1/auth/recheck') return factor.promise
    if (path === '/api/v1/integrations') return expired()
    if (path === '/api/v1/auth/login') return response({ owner: session.owner, next_action: 'verify_two_factor' })
  })
  await renderAuth()
  const dialog = await openConfirmation()
  submitFactor(dialog)
  await expect(api.integrations()).rejects.toMatchObject({ status: 401 })
  await act(async () => factor.resolve(response({})))
  fireEvent.click(await within(dialog).findByRole('button', { name: 'Retry session check' }))
  await waitFor(() => expect(retryReadStarted).toBe(true))
  expect(within(dialog).getByRole('button', { name: 'Cancel' })).toBeDisabled()
  await act(async () => window.dispatchEvent(new Event('pandbox-session-lost')))
  await screen.findByRole('heading', { name: 'Sign in' })
  fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'owner' } })
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'password' } })
  fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
  await screen.findByRole('heading', { name: 'Verify your identity' })
  fireEvent.change(screen.getByLabelText('Authentication code'), { target: { value: '654321' } })
  fireEvent.click(screen.getByRole('button', { name: 'Verify' }))
  expect(await screen.findByText('Signed in')).toBeVisible()
  await act(async () => oldRead.resolve(expired()))
  expect(screen.getByText('Signed in')).toBeVisible()
  expect(screen.queryByRole('heading', { name: 'Sign in' })).not.toBeInTheDocument()
})

it('offers a session retry on the browser MFA page without consuming another factor', async () => {
  let reads = 0, factors = 0
  mockAuth(path => {
    if (path === '/api/v1/auth/me') { reads++; return reads === 2 ? unavailable() : response(session) }
    if (path === '/api/v1/auth/recheck') { factors++; return response({}) }
    if (path === '/api/v1/service-tokens') return response({ token: 'resumed-after-session-check' })
  })
  await renderAuth()
  fireEvent.click(screen.getByRole('button', { name: 'Resume after MFA' }))
  const challenge = await screen.findByRole('main', { name: 'Verify your identity' })
  submitFactor(challenge, 'Verify')
  const retry = await within(challenge).findByRole('button', { name: 'Retry session check' })
  expect(within(challenge).queryByLabelText('Authentication code')).not.toBeInTheDocument()
  fireEvent.click(retry)
  await waitFor(() => expect(challenge).not.toBeInTheDocument())
  expect(screen.getByText('Signed in')).toBeVisible()
  expect(await screen.findByText('resumed-after-session-check')).toBeVisible()
  expect(factors).toBe(1)
})
