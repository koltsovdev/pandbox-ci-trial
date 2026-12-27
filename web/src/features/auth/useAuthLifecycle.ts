import { setAccessPhase, invalidateIdentity } from './authContext'
import { useEffect } from 'react'
import { api, advanceAuthContext } from '../../api'
import { enableFeedOpens } from '../../connectionDiagnostics'
import { authContextIsCurrent, currentAuthGeneration, advanceAuthGeneration } from './authContext'
import { retireAuthAttempt } from './authAttempt'
import { normalizeAuth } from './authState'
import type { CurrentSession } from './sessionCheck'
import type { AuthGateState } from './useAuthGateState'

type Lifecycle = {
  state: AuthGateState
  clearSecrets: () => void
  cancelMFAOperation: () => void
  invalidateFreshChallenge: () => void
  invalidateEnrollmentConfirmation: () => void
  resetMFASubmitting: () => void
}
export function useAuthLifecycle(owner: Lifecycle) {
  useEffect(() => {
    setAccessPhase('bootstrapping')
    const stopLoading = loadSession(owner)
    const requireMFA = () => requireFactor(owner)
    const sessionLost = () => loseSession(owner)
    window.addEventListener('pandbox-auth-required', requireMFA)
    window.addEventListener('pandbox-session-lost', sessionLost)
    return () => {
      stopLoading(); invalidateIdentity(); retireAuthAttempt(owner.state.authTransition); advanceAuthContext()
      window.removeEventListener('pandbox-auth-required', requireMFA)
      window.removeEventListener('pandbox-session-lost', sessionLost)
    }
  }, [])
}
function loadSession(owner: Lifecycle) {
  const generation = currentAuthGeneration()
  let disposed = false
  const isCurrent = () => !disposed && authContextIsCurrent(generation)
  void api.me().then(result => { if (isCurrent()) hydrate(owner.state, result) }).catch(() => {
    if (!isCurrent()) return
    invalidateIdentity()
    owner.state.authPhase.current = 'anonymous'
    owner.state.setScreen('login')
  })
  return () => { disposed = true }
}
function hydrate(state: AuthGateState, result: CurrentSession) {
  const auth = normalizeAuth(result.auth)
  state.authPhase.current = 'active'
  state.mfaChallengeActive.current = auth.mfa_required
  state.setOwner({ ...result.owner, mfa_enabled: auth.mfa_enabled })
  state.setAuthState(auth)
  enableFeedOpens(result.diagnostics?.feed_open_timing === true)
  setAccessPhase(auth.credential_type === 'browser' && !auth.mfa_required ? 'ready' : 'recheck_required')
  if (auth.credential_type === 'password_setup') state.setScreen('set-password')
  else state.setScreen(auth.credential_type === 'login_mfa' || auth.mfa_required ? 'verify-mfa' : 'app')
}
function requireFactor(owner: Lifecycle) {
  const state = owner.state
  if (state.authPhase.current !== 'active' || state.mfaChallengeActive.current) return
  state.mfaChallengeActive.current = true
  setAccessPhase('recheck_required')
  if (state.freshChallenge.current.active) {
    state.setAuthState(current => current ? { ...current, mfa_required: true } : current)
    return
  }
  state.mfaConfirmation.current = { challengeID: state.freshChallenge.current.id, confirmed: false }
  advanceAuthGeneration()
  owner.cancelMFAOperation(); owner.invalidateEnrollmentConfirmation()
  owner.clearSecrets()
  state.setAuthState(current => current ? { ...current, mfa_required: true } : current)
  state.setScreen('verify-mfa')
}
function loseSession(owner: Lifecycle) {
  const state = owner.state
  if (state.authPhase.current !== 'active') return
  invalidateIdentity()
  state.authPhase.current = 'anonymous'
  state.mfaChallengeActive.current = false
  retireAuthAttempt(state.authTransition); owner.resetMFASubmitting(); advanceAuthContext()
  state.pendingFreshCancel.current?.()
  owner.cancelMFAOperation(); owner.invalidateFreshChallenge(); owner.invalidateEnrollmentConfirmation()
  state.setOwner(null); state.setAuthState(null); owner.clearSecrets()
  state.setError('Your session expired. Sign in again, then open Settings → Integrations → Pandbox API to revoke or reissue a token.')
  state.setScreen('login')
}
