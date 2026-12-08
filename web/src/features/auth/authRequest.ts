import { APIError } from '../../httpError'
import { accessSnapshot, currentIdentity, currentReadGeneration, currentAuthGeneration, authContextIsCurrent, diagnoseAuth } from './authContext'
import { AuthInterruption } from './authOutcome'
import { deferUnauthorized } from './authTransition'

const sessionControl = new Set(['/api/v1/auth/me', '/api/v1/auth/login', '/api/v1/auth/two-factor'])

// A request always settles. Only its mounted read owner decides what to refresh;
// this boundary never queues or replays an application operation.
export function authRequest(path: string, method = 'GET') {
  const generation = currentAuthGeneration()
  const identity = currentIdentity()
  const reads = currentReadGeneration()
  const protectedRead = method === 'GET' && !path.startsWith('/api/v1/auth/')
  if (protectedRead && accessSnapshot().phase !== 'ready') throw new AuthInterruption('blocked')
  const fence = () => {
    if ((protectedRead && reads !== currentReadGeneration()) || identity !== currentIdentity()) {
      diagnoseAuth('stale_suppressed')
      throw new AuthInterruption('superseded')
    }
  }
  return {
    fence,
    failure: (error: APIError) => handleFailure({ generation, path, fence }, error),
    recovered: (requestID?: string) => { if (protectedRead && accessSnapshot().resume) diagnoseAuth('read_recovered', requestID) },
  }
}

type RequestOwner = { generation: number; path: string; fence: () => void }
function handleFailure(owner: RequestOwner, error: APIError) {
  const lost = error.status === 401 && error.code === 'unauthorized'
  const expiredLogin = owner.path === '/api/v1/auth/two-factor' && error.status === 401 &&
    ['login_challenge_expired', 'mfa_required', 'unauthorized'].includes(error.code ?? '')
  if ((error.code === 'mfa_required' || lost || expiredLogin) && !authContextIsCurrent(owner.generation)) {
    diagnoseAuth('stale_suppressed', error.requestID)
    throw new AuthInterruption('superseded', error)
  }
  // Login challenge cookies are separate from a browser session's daily MFA.
  // Their expiry needs a new login, not another global recheck/blank outcome.
  if (expiredLogin) {
    owner.fence()
    throw new APIError({ status: error.status, code: 'login_challenge_expired', requestID: error.requestID,
      body: {}, message: 'Sign-in verification expired. Sign in again to get a new verification challenge.' })
  }
  if (error.code === 'mfa_required') {
    diagnoseAuth('requirement_observed', error.requestID)
    window.dispatchEvent(new CustomEvent('pandbox-auth-required'))
    throw new AuthInterruption('required', error)
  }
  if (lost && !sessionControl.has(owner.path)) {
    if (!deferUnauthorized(owner.generation)) window.dispatchEvent(new CustomEvent('pandbox-session-lost'))
    throw new AuthInterruption('session_lost', error)
  }
  owner.fence()
}
