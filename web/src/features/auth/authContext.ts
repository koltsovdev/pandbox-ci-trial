import { clearConnectionDiagnostics } from '../../connectionDiagnostics'
import { diagnoseConnection } from '../../connectionDiagnostics'

let generation = 0
let identity = 0
let readGeneration = 0
let challengeStartedAt: number | undefined
export const currentReadGeneration = () => readGeneration
export type AccessPhase = 'bootstrapping' | 'ready' | 'recheck_required' | 'verifying' | 'signed_out'
let access = { phase: 'ready' as AccessPhase, resume: 0, challenge: 0 }
const listeners = new Set<() => void>()
export const accessSnapshot = () => access
export const currentIdentity = () => identity
export const subscribeAccess = (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener) } }
export function setAccessPhase(phase: AccessPhase) {
  if (access.phase === phase) return
  const resumed = phase === 'ready' && ['recheck_required', 'verifying'].includes(access.phase)
  const started = phase === 'recheck_required' && !['recheck_required', 'verifying'].includes(access.phase)
  if (started) challengeStartedAt = performance.now()
  if (started || phase === 'signed_out') readGeneration++
  publishAccess({ phase, resume: access.resume + Number(resumed), challenge: access.challenge + Number(started) }, resumed ? 'access_resumed' : started ? 'challenge_started' : phase)
}
export function confirmAccessReady() {
  if (access.phase !== 'ready') { setAccessPhase('ready'); return }
  readGeneration++
  publishAccess({ ...access, resume: access.resume + 1 }, 'access_resumed')
}
function publishAccess(next: typeof access, decision: string) {
  access = next
  diagnoseAuth(decision)
  for (const listener of listeners) listener()
}
export function invalidateIdentity() { identity++; setAccessPhase('signed_out') }
export function diagnoseAuth(decision: string, requestID?: string) {
  diagnoseConnection('auth_transition', { auth_generation: generation, auth_challenge_id: access.challenge,
    auth_decision: decision, http_request_id: requestID,
    elapsed_ms: challengeStartedAt === undefined ? undefined : performance.now() - challengeStartedAt })
}
export const currentAuthGeneration = () => generation
export const authContextIsCurrent = (observed: number) => observed === generation
export function advanceAuthGeneration() { generation++ }
export function advanceAuthContext() {
  advanceAuthGeneration()
  clearConnectionDiagnostics()
}
