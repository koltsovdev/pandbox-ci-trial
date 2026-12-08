import { APIError } from '../../httpError'

export type Interruption = 'required' | 'blocked' | 'superseded' | 'session_lost'
export class AuthInterruption extends APIError {
  constructor(readonly interruption: Interruption, source?: APIError) {
    super({ status: source?.status ?? 0, code: source?.code, requestID: source?.requestID, body: {}, message: '' })
    this.name = 'AuthInterruption'
  }
}
export const isAuthInterruption = (reason: unknown): reason is AuthInterruption => reason instanceof AuthInterruption
export function resourceError(reason: unknown, fallback = 'Request failed') {
  return isAuthInterruption(reason) ? '' : reason instanceof Error ? reason.message : fallback
}

export function isMFARejection(reason: unknown) {
  return reason instanceof AuthInterruption && reason.interruption === 'required'
}

export function reportResourceError(report: (message: string) => void, reason: unknown) {
  if (!isAuthInterruption(reason)) report(resourceError(reason))
}
