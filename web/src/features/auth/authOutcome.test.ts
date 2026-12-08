// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { api, advanceAuthContext } from '../../api'
import { currentReadGeneration, invalidateIdentity, setAccessPhase } from './authContext'
import { clearConnectionDiagnostics } from '../../connectionDiagnostics'
import { AuthInterruption, resourceError } from './authOutcome'

const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
function deferred() {
  let resolve!: (value: Response) => void
  const promise = new Promise<Response>(done => { resolve = done })
  return { resolve, promise }
}
function stubFetch(request: (path: string, init?: RequestInit) => unknown) {
  vi.stubGlobal('fetch', (path: string, init?: RequestInit) => path === '/api/v1/diagnostics/codex-connection'
    ? Promise.resolve(new Response(null, { status: 204 })) : request(path, init))
}
afterEach(() => { clearConnectionDiagnostics(); setAccessPhase('ready'); advanceAuthContext(); vi.unstubAllGlobals() })

it('settles protected reads while suspended without sending or queueing requests', async () => {
  const fetch = vi.fn()
  stubFetch(fetch)
  setAccessPhase('recheck_required')
  await expect(api.integrations()).rejects.toMatchObject({ interruption: 'blocked' })
  expect(fetch).not.toHaveBeenCalled()
  setAccessPhase('ready')
  expect(fetch).not.toHaveBeenCalled()
})

it('rejects an obsolete successful read after resumed work has completed', async () => {
  const old = deferred()
  stubFetch(vi.fn().mockReturnValueOnce(old.promise).mockResolvedValue(response({ integrations: { gitlab: true } })))
  const before = api.integrations()
  const rejected = expect(before).rejects.toMatchObject({ interruption: 'superseded' })
  setAccessPhase('recheck_required'); setAccessPhase('ready')
  expect((await api.integrations()).integrations.gitlab).toBe(true)
  old.resolve(response({ integrations: { gitlab: false } }))
  await rejected
})

it('retains an admitted mutation across same-user recheck but fences actual identity loss', async () => {
  const accepted = deferred()
  stubFetch(vi.fn().mockReturnValue(accepted.promise))
  const result = api.createServiceToken('accepted', ['sessions:read'])
  setAccessPhase('recheck_required'); advanceAuthContext(); setAccessPhase('ready')
  accepted.resolve(response({ token: 'canary-accepted-secret', service_token: { id: 'accepted' } }, 201))
  expect((await result).token).toBe('canary-accepted-secret')
  const late = deferred()
  stubFetch(vi.fn().mockReturnValue(late.promise))
  const lost = api.createServiceToken('late', ['sessions:read'])
  const rejected = expect(lost).rejects.toMatchObject({ interruption: 'superseded' })
  invalidateIdentity()
  late.resolve(response({ token: 'canary-retired-secret' }, 201))
  await rejected
})

it('keeps operation-specific authentication separate and does not replay unknown mutations', async () => {
  const generation = currentReadGeneration()
  stubFetch(vi.fn().mockResolvedValue(response({ error: { code: 'recent_auth_required', message: 'Confirm this action' } }, 403)))
  await expect(api.createServiceToken('fresh', [])).rejects.toMatchObject({ code: 'recent_auth_required', message: 'Confirm this action' })
  expect(currentReadGeneration()).toBe(generation)
  const fetch = vi.fn().mockRejectedValue(new TypeError('Unknown network outcome'))
  stubFetch(fetch)
  await expect(api.createServiceToken('unknown', [])).rejects.toThrow('Unknown network outcome')
  setAccessPhase('recheck_required'); setAccessPhase('ready')
  expect(fetch).toHaveBeenCalledTimes(1)
})

it.each([403, 500])('preserves ordinary HTTP %s errors and hides only typed auth control outcomes', async status => {
  stubFetch(vi.fn().mockResolvedValue(response({ error: { code: 'resource_failed', message: 'Resource unavailable' } }, status)))
  const error = await api.integrations().catch(reason => reason)
  expect(resourceError(error)).toBe('Resource unavailable')
  expect(resourceError(new AuthInterruption('blocked'))).toBe('')
})

it.each(['login_challenge_expired', 'mfa_required', 'unauthorized'])('keeps expired login challenge %s actionable without suspending a browser session', async code => {
  const requireMFA = vi.fn();
  window.addEventListener('pandbox-auth-required', requireMFA);
  try {
    stubFetch(vi.fn().mockResolvedValue(response({ error: { code, message: 'Expired challenge' } }, 401)));
    await expect(api.completeTwoFactor('123456', '')).rejects.toMatchObject({ code: 'login_challenge_expired', message: expect.stringContaining('Sign in again') });
    expect(requireMFA).not.toHaveBeenCalled();
  } finally { window.removeEventListener('pandbox-auth-required', requireMFA); }
});

it('preserves invalid-factor errors within an existing login challenge', async () => {
  stubFetch(vi.fn().mockResolvedValue(response({ error: { code: 'invalid_credentials', message: 'Authentication credential is invalid' } }, 401)));
  await expect(api.completeTwoFactor('000000', '')).rejects.toMatchObject({ code: 'invalid_credentials', message: 'Authentication credential is invalid' });
});

it('suppresses a late login-challenge expiry after a newer authentication context wins', async () => {
  const late = deferred();
  stubFetch(vi.fn().mockReturnValueOnce(late.promise));
  const old = api.completeTwoFactor('123456', '');
  const rejected = expect(old).rejects.toMatchObject({ interruption: 'superseded' });
  advanceAuthContext();
  late.resolve(response({ error: { code: 'login_challenge_expired', message: 'Expired challenge' } }, 401));
  await rejected;
});
