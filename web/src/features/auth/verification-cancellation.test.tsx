// @vitest-environment jsdom
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import { deferred, mockAuth, openConfirmation, renderAuth, response, session, submitFactor } from './verification.test.fixtures'

it('does not let a retired confirmation settlement invalidate the next confirmation', async () => {
  const oldFactor = deferred<Response>()
  const nextFactor = deferred<Response>()
  let factors = 0, posts = 0, aborted = false
  mockAuth((path, init) => {
    if (path === '/api/v1/auth/me') return response(session)
    if (path === '/api/v1/auth/login') return response({ owner: session.owner })
    if (path === '/api/v1/auth/recheck') {
      factors++
      if (factors === 2) return nextFactor.promise
      init!.signal!.addEventListener('abort', () => { aborted = true }, { once: true })
      return oldFactor.promise
    }
    if (path === '/api/v1/service-tokens' && init?.method === 'POST') { posts++; return response({ token: 'one-authorized-secret' }) }
  })
  await renderAuth()
  const first = await openConfirmation()
  submitFactor(first)
  await waitFor(() => expect(factors).toBe(1))
  expect(within(first).getByRole('button', { name: 'Cancel' })).toBeDisabled()
  await act(async () => window.dispatchEvent(new Event('pandbox-session-lost')))
  expect(aborted).toBe(true)
  fireEvent.change(await screen.findByLabelText('Username'), { target: { value: 'owner' } })
  fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'password' } })
  fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
  await screen.findByText('Signed in')
  const second = await openConfirmation()
  submitFactor(second)
  await waitFor(() => expect(factors).toBe(2))
  await act(async () => oldFactor.resolve(response({})))
  expect(posts).toBe(0)
  expect(second).toBeVisible()
  await act(async () => nextFactor.resolve(response({})))
  expect(await screen.findByText('one-authorized-secret')).toBeVisible()
  expect(posts).toBe(1)
  expect(factors).toBe(2)
})
