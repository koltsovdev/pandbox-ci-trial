import type { RefObject } from 'react'
import { advanceAuthContext, beginAuthTransition, cancelAuthTransition, settleAuthTransition, type AuthTransitionOptions, type AuthTransitionTicket } from '../../api'
import { FACTOR_CONFIRMATION_TIMEOUT_MS } from './sessionCheck'

export type AuthAttempt = { ticket: AuthTransitionTicket; controller: AbortController; timeout: number; cancelled: boolean }
type AttemptRef = RefObject<AuthAttempt | null>
export function startAuthAttempt(ref: AttemptRef, challengeID: number) {
  const controller = new AbortController()
  const ticket = beginAuthTransition(challengeID)
  const timeout = window.setTimeout(() => controller.abort(), FACTOR_CONFIRMATION_TIMEOUT_MS)
  ref.current = { ticket, controller, timeout, cancelled: false }
  return { ticket, controller }
}
export async function finishAuthAttempt(ref: AttemptRef, ticket: AuthTransitionTicket, options: AuthTransitionOptions = {}) {
  const attempt = ref.current?.ticket.id === ticket.id ? ref.current : null
  if (attempt) window.clearTimeout(attempt.timeout)
  const result = await settleAuthTransition(ticket, { ...options, verifyCurrent: options.verifyCurrent || attempt?.cancelled })
  if (ref.current?.ticket.id === ticket.id) ref.current = null
  return result
}
export function cancelAuthAttempt(ref: AttemptRef) {
  if (!ref.current) { advanceAuthContext(); return }
  ref.current.cancelled = true
  ref.current.controller.abort()
}
export function retireAuthAttempt(ref: AttemptRef) {
  if (!ref.current) return
  window.clearTimeout(ref.current.timeout)
  ref.current.controller.abort()
  cancelAuthTransition(ref.current.ticket)
  ref.current = null
}
