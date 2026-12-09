import {flushDiagnosticBatch} from "../../diagnosticBatch.test.fixtures";
// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { advanceAuthContext, api, beginAuthTransition, settleAuthTransition } from '../../api'
import { clearConnectionDiagnostics } from '../../connectionDiagnostics'
import { deferred, response, session } from './verification.test.fixtures'

const endpoint = '/api/v1/diagnostics/codex-connection'
afterEach(() => { advanceAuthContext(); vi.unstubAllGlobals() })
it('delivers bounded safe auth decisions through the existing diagnostics transport', async () => {
  clearConnectionDiagnostics()
  const events: Record<string, unknown>[] = []
  vi.stubGlobal('fetch', vi.fn(async (path, init) => {
    if (path === endpoint) { events.push(...JSON.parse(init.body).events); return new Response(null, { status: 204 }) }
    if (path === '/api/v1/auth/me') return response(session)
    return response({ error: { code: 'unauthorized', message: 'SECRET_COOKIE_PASSWORD_FACTOR_RECOVERY_TOKEN' } }, 401)
  }))
  const ticket = beginAuthTransition(18)
  await api.integrations().catch(() => undefined)
  await settleAuthTransition(ticket, { rotationConfirmed: true })
  await flushDiagnosticBatch();
  await vi.waitFor(() => expect(events.some(event => event.auth_decision === 'rotated')).toBe(true))
  for (const decision of ['started', 'deferred', 'settled', 'rotated']) {
    expect(events).toContainEqual(expect.objectContaining({ event: 'auth_transition', auth_transition_id: ticket.id,
      auth_generation: ticket.generation, auth_challenge_id: 18, auth_decision: decision }))
  }
  expect(JSON.stringify(events)).not.toMatch(/SECRET|cookie|password|recovery|token_action|username/)
  expect(events.filter(event => event.event === 'auth_transition')).toHaveLength(4)
})

it('does not let an older settlement in the same generation settle or expire the new ticket', async () => {
  const oldRead = deferred<Response>()
  const lost = vi.fn()
  window.addEventListener('pandbox-session-lost', lost)
  vi.stubGlobal('fetch', vi.fn((path) => path === endpoint ? Promise.resolve(new Response(null, { status: 204 })) : oldRead.promise))
  const old = beginAuthTransition(1)
  const settling = settleAuthTransition(old, { verifyCurrent: true })
  const next = beginAuthTransition(2)
  oldRead.resolve(response({ error: { code: 'unauthorized' } }, 401))
  expect(await settling).toEqual({ status: 'superseded' })
  expect(await settleAuthTransition(next, { rotationConfirmed: true })).toEqual({ status: 'settled' })
  expect(lost).not.toHaveBeenCalled()
  window.removeEventListener('pandbox-session-lost', lost)
})

it.each([[503, 'unavailable'], [401, 'session_lost']] as const)('reports session-check status %s through safe decision metadata', async (status, decision) => {
  const events: Record<string, unknown>[] = []
  vi.stubGlobal('fetch', vi.fn(async (path, init) => {
    if (path === endpoint) { events.push(...JSON.parse(init.body).events); return new Response(null, { status: 204 }) }
    return response({ error: { code: status === 401 ? 'unauthorized' : 'dependency_unavailable', message: 'PRIVATE_FACTOR' } }, status)
  }))
  const ticket = beginAuthTransition(19)
  await settleAuthTransition(ticket, { verifyCurrent: true })
  await flushDiagnosticBatch();
  await vi.waitFor(() => expect(events).toContainEqual(expect.objectContaining({ auth_decision: decision, auth_transition_id: ticket.id })))
  expect(JSON.stringify(events)).not.toContain('PRIVATE_FACTOR')
})
