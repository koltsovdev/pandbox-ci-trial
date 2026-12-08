import { normalizeAuth } from './authState'
import type { AuthState, Owner } from '../../api'
import { APIError } from '../../httpError'
import { authContextIsCurrent, currentAuthGeneration } from './authContext'

export const SESSION_CHECK_TIMEOUT_MS = 5_000
export const FACTOR_CONFIRMATION_TIMEOUT_MS = 15_000
export type CurrentSession = { owner: Owner; auth: AuthState }
export type SessionReader = (signal?: AbortSignal) => Promise<CurrentSession>
export class SupersededAuthCheck extends Error {}
export const isSessionLost = (reason: unknown) => reason instanceof APIError && reason.status === 401 && reason.code === 'unauthorized'
export const publishSessionLost = () => window.dispatchEvent(new CustomEvent('pandbox-session-lost'))

export async function readBoundedSession(reader: SessionReader) {
  const controller = new AbortController()
  const timeout = window.setTimeout(() => controller.abort(), SESSION_CHECK_TIMEOUT_MS)
  try { const result = await reader(controller.signal); return { ...result, auth: normalizeAuth(result.auth) } }
  finally { window.clearTimeout(timeout) }
}

export async function readCurrentSession(reader: SessionReader, isCurrent: () => boolean) {
  const generation = currentAuthGeneration()
  const ownsRead = () => authContextIsCurrent(generation) && isCurrent()
  try {
    const current = await readBoundedSession(reader)
    if (!ownsRead()) throw new SupersededAuthCheck()
    return current
  } catch (reason) {
    if (!ownsRead()) throw new SupersededAuthCheck()
    if (isSessionLost(reason)) publishSessionLost()
    throw reason
  }
}
