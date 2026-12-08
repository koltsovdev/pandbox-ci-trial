import {flushDiagnosticBatch} from "../../diagnosticBatch.test.fixtures";
// @vitest-environment jsdom
import { act, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { deferred, openConfirmation, renderAuth, response, session, submitFactor } from './verification.test.fixtures'

it('retains queued arbitration decisions across a successful same-owner MFA rotation', async () => {
  const firstDelivery = deferred<Response>()
  const events: Record<string, unknown>[] = []
  vi.stubGlobal('fetch', vi.fn((path: string, init?: RequestInit) => {
    if (path === '/api/v1/diagnostics/codex-connection') {
      events.push(...JSON.parse(init!.body as string).events)
      return events.length === 1 ? firstDelivery.promise : Promise.resolve(new Response(null, { status: 204 }))
    }
    if (path === '/api/v1/auth/me') return Promise.resolve(response(session))
    if (path === '/api/v1/service-tokens') return Promise.resolve(response({ token: 'retained-safe-disclosure' }))
    return Promise.resolve(response({}))
  }))
  await renderAuth()
  submitFactor(await openConfirmation())
  expect(await screen.findByText('retained-safe-disclosure')).toBeVisible()
  expect(events).toHaveLength(0)
  await flushDiagnosticBatch()
  await act(async () => firstDelivery.resolve(new Response(null, { status: 204 })))
  await vi.waitFor(() => expect(events.filter(event=>event.event==="auth_transition").map(event => event.auth_decision)).toEqual(['bootstrapping', 'ready', 'started', 'verification_confirmed', 'settled', 'rotated', 'access_resumed']))
  expect(JSON.stringify(events)).not.toContain('retained-safe-disclosure')
})
