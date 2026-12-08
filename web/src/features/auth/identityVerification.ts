import { setAccessPhase, accessSnapshot, diagnoseAuth } from './authContext'
import { advanceAuthGeneration } from './authContext'
import type { RefObject } from 'react'
import { APIError } from '../../api'
import { startAuthAttempt, finishAuthAttempt, type AuthAttempt } from './authAttempt'
import { readCurrentSession, type CurrentSession } from './sessionCheck'
import { api } from '../../api'
import type { AuthTransitionSettlement } from './authTransition'

export const SESSION_CHECK_RETRY_MESSAGE = 'Could not confirm the current session. Retry the session check.'
export const authErrorMessage = (reason: unknown) => reason instanceof Error ? reason.message : 'Request failed'
export interface VerificationOwner {
  id: number
  confirmed: boolean
  attempt: RefObject<AuthAttempt | null>
  isCurrent: () => boolean
  confirm: (signal: AbortSignal) => Promise<unknown>
  acceptAmbiguous: (current?: CurrentSession) => boolean
  markConfirmed: () => void
  complete: (current?: CurrentSession) => Promise<void>
  setError: (message: string, code?: string) => void
}
type Confirmation = { error?: unknown; confirmed: boolean; settlement: AuthTransitionSettlement }

export async function verifyIdentity(owner: VerificationOwner) {
  if (owner.confirmed) {
    const current = await readCurrentSession(api.me, owner.isCurrent)
    if (owner.isCurrent()) await owner.complete(current)
    return
  }
  const result = await confirmIdentity(owner)
  if (owner.isCurrent()) {
    await applyConfirmation(owner, result)
    if (accessSnapshot().phase === 'verifying') setAccessPhase('recheck_required')
  }
}
async function confirmIdentity(owner: VerificationOwner): Promise<Confirmation> {
  if (accessSnapshot().phase === 'recheck_required') setAccessPhase('verifying')
  advanceAuthGeneration()
  const { ticket, controller } = startAuthAttempt(owner.attempt, owner.id)
  const confirmation = await sendConfirmation(owner, controller.signal)
  const settlement = await finishAuthAttempt(owner.attempt, ticket, {
    rotationConfirmed: confirmation.confirmed,
    verifyCurrent: confirmation.confirmed || Boolean(confirmation.error && !(confirmation.error instanceof APIError)),
  })
  return { ...confirmation, settlement }
}
async function sendConfirmation(owner: VerificationOwner, signal: AbortSignal) {
  try { await owner.confirm(signal); diagnoseAuth('verification_confirmed'); return { confirmed: true, error: undefined } }
  catch (error) { diagnoseAuth('verification_rejected'); return { confirmed: false, error } }
}
async function applyConfirmation(owner: VerificationOwner, result: Confirmation) {
  if (result.settlement.status === 'superseded' || result.settlement.status === 'session-lost') return
  if (result.confirmed) owner.markConfirmed()
  if (result.settlement.status === 'unavailable') {
    if (result.error) reportConfirmationError(owner, result.error)
    else owner.setError(SESSION_CHECK_RETRY_MESSAGE)
    return
  }
  const current = result.settlement.status === 'settled' ? result.settlement.current : undefined
  if (result.error && !acceptConfirmation(owner, result.error, current)) return
  owner.markConfirmed()
  await owner.complete(current)
}
function acceptConfirmation(owner: VerificationOwner, error: unknown, current?: CurrentSession) {
  if (!(error instanceof APIError) && owner.acceptAmbiguous(current)) return true
  reportConfirmationError(owner, error)
  return false
}

function reportConfirmationError(owner: VerificationOwner, error: unknown) {
  owner.setError(authErrorMessage(error), error instanceof APIError ? error.code : undefined)
}

export const MFA_STILL_REQUIRED = 'The current session still requires identity verification. Try again.'
export function freshSessionProblem(current: CurrentSession | undefined, tokenAction: boolean) {
  if (current?.auth.mfa_required) return MFA_STILL_REQUIRED
  if (tokenAction && current && (!current.auth.token_action_until || Date.parse(current.auth.token_action_until) <= Date.now()))
    return 'The current session could not confirm recent factor verification. Try again.'
  return null
}
