import { diagnoseConnection } from '../../connectionDiagnostics'
import { advanceAuthGeneration, authContextIsCurrent, currentAuthGeneration } from './authContext'
import { isSessionLost, publishSessionLost, readBoundedSession, type CurrentSession, type SessionReader } from './sessionCheck'

export interface AuthTransitionTicket { id: number; generation: number; challengeID: number }
export type AuthTransitionSettlement =
  | { status: 'settled'; current?: CurrentSession }
  | { status: 'session-lost' | 'unavailable' | 'superseded' }
export interface AuthTransitionOptions { rotationConfirmed?: boolean; verifyCurrent?: boolean }
type Transition = { ticket: AuthTransitionTicket; sawUnauthorized: boolean; settlement?: Promise<AuthTransitionSettlement> }
type Decision = 'started' | 'deferred' | 'superseded' | 'rotated' | 'settled' | 'session_lost' | 'unavailable' | 'canceled'
let nextID = 0
let active: Transition | null = null

function observe(ticket: AuthTransitionTicket, decision: Decision) {
  diagnoseConnection('auth_transition', { auth_transition_id: ticket.id, auth_generation: ticket.generation,
    auth_challenge_id: ticket.challengeID, auth_decision: decision })
}
function owns(transition: Transition) {
  return active === transition && authContextIsCurrent(transition.ticket.generation)
}
export function beginAuthTransition(challengeID: number): AuthTransitionTicket {
  if (active) observe(active.ticket, 'superseded')
  const ticket = { id: ++nextID, generation: currentAuthGeneration(), challengeID }
  active = { ticket, sawUnauthorized: false }
  observe(ticket, 'started')
  return ticket
}
export function deferUnauthorized(generation: number) {
  if (!active || !owns(active) || active.ticket.generation !== generation) return false
  active.sawUnauthorized = true
  observe(active.ticket, 'deferred')
  return true
}
export function settleTransition(ticket: AuthTransitionTicket, options: AuthTransitionOptions, reader: SessionReader): Promise<AuthTransitionSettlement> {
  const transition = active
  if (!transition || transition.ticket.id !== ticket.id || !owns(transition)) {
    observe(ticket, 'superseded')
    return Promise.resolve({ status: 'superseded' })
  }
  transition.settlement ??= resolveTransition(transition, options, reader)
  return transition.settlement
}
async function resolveTransition(transition: Transition, options: AuthTransitionOptions, reader: SessionReader): Promise<AuthTransitionSettlement> {
  const result = transition.sawUnauthorized || options.verifyCurrent
    ? await verifyTransition(transition, reader) : { status: 'settled' } as const
  if (!owns(transition)) {
    observe(transition.ticket, 'superseded')
    return { status: 'superseded' }
  }
  finishTransition(transition, options, result)
  return result
}
async function verifyTransition(transition: Transition, reader: SessionReader): Promise<AuthTransitionSettlement> {
  try {
    const current = await readBoundedSession(reader)
    return { status: 'settled', current }
  } catch (reason) {
    if (!owns(transition)) return { status: 'superseded' }
    return { status: isSessionLost(reason) ? 'session-lost' : 'unavailable' }
  }
}
function finishTransition(transition: Transition, options: AuthTransitionOptions, result: AuthTransitionSettlement) {
  observe(transition.ticket, result.status === 'session-lost' ? 'session_lost' : result.status)
  if (options.rotationConfirmed || (result.status === 'settled' && result.current)) {
    advanceAuthGeneration()
    observe(transition.ticket, 'rotated')
  }
  active = null
  if (result.status === 'session-lost') publishSessionLost()
}
export function cancelAuthTransition(ticket: AuthTransitionTicket) {
  if (active?.ticket.id !== ticket.id) return
  observe(ticket, 'canceled')
  active = null
}
