import { useId, useLayoutEffect, useRef, type FormEvent, type ReactNode } from 'react'
import { Dialog } from '../../ui/Dialog'
import { useFocusTrap } from '@mantine/hooks'
import { Button } from '../../ui/Button'
import { CodeField } from '../../ui/CodeField'
import { DialogActions } from '../../ui/DialogActions'
import { Field } from '../../ui/Field'
import { Input } from '../../ui/Input'
import { advanceAuthContext, api, APIError, Owner } from '../../api'
import { enableFeedOpens } from '../../connectionDiagnostics'

import { voiceDrafts } from "../voice/voiceDrafts"
import { cancelAuthAttempt, retireAuthAttempt } from './authAttempt'
import { readCurrentSession as readSession, publishSessionLost, type CurrentSession } from './sessionCheck'
import { useAuthGateState } from './useAuthGateState'
import { useAccess } from './useProtectedRead'
import { useMFASettings } from './useMFASettings'
import { useAuthLifecycle } from './useAuthLifecycle'
import { normalizeAuth } from './authState'
import { useIdentityVerification } from './useIdentityVerification'
import { freshSessionProblem, MFA_STILL_REQUIRED, type VerificationOwner } from './identityVerification'

import { AuthControlsContext, type AuthControls } from './AuthControls'
export { useAuthControls, type AuthControls } from './AuthControls'
import { setAccessPhase, confirmAccessReady, invalidateIdentity } from './authContext'
import { advanceAuthGeneration } from './authContext'
import './auth.css'

export function AuthGate({ children }: { children: (owner: Owner, controls: AuthControls) => ReactNode }) {
  const state = useAuthGateState()
  const access = useAccess()
  const suspended = access.phase !== 'ready'
  const {
    screen, setScreen, owner, setOwner, authState, setAuthState, username,
    setUsername, password, setPassword, confirmation, setConfirmation, factor, setFactor,
    useRecovery, setUseRecovery, setup, setSetup, recoveryCodes, setRecoveryCodes, freshPolicy,
    setFreshPolicy, freshAction, setFreshAction, enrollmentReturn, setEnrollmentReturn, pendingFreshAction, pendingFreshCancel,
    authPhase, mfaChallengeActive, freshChallenge, mfaConfirmation, authTransition, enrollmentSubmitting, mfaOperationBusy,
    mfaOperationError, error, errorCode, setError
  } = state
  const {
    invalidateEnrollmentConfirmation, cancelMFAOperation, beginEnrollment, beginDisable, startEnrollment, startDisable, cancelEnrollment,
    confirmEnrollment, regenerateRecoveryCodes
  } = useMFASettings(state, { enterApp: (...args) => enterApp(...args), openFreshChallenge: (...args) => openFreshChallenge(...args), clearSecrets: () => clearSecrets() })
  useAuthLifecycle({ state, clearSecrets: () => clearSecrets(), cancelMFAOperation, invalidateFreshChallenge: () => invalidateFreshChallenge(), invalidateEnrollmentConfirmation, resetMFASubmitting: () => resetMFASubmitting() })
  const { submit: verifyFresh, submitting: freshSubmitting, reset: resetFreshSubmitting } = useIdentityVerification(() => freshVerification())
  const { submit: verifyMFA, submitting: mfaSubmitting, reset: resetMFASubmitting } = useIdentityVerification(() => mfaVerification())

  const factorInput: [string, string] = useRecovery ? ['', factor] : [factor, '']
  const readCurrentSession = (isCurrent: () => boolean) => readSession(api.me, isCurrent)

  const clearSecrets = () => { setPassword(''); setConfirmation(''); setFactor(''); setSetup(null); setRecoveryCodes([]) }
  const invalidateFreshChallenge = () => {
    freshChallenge.current = { id: freshChallenge.current.id + 1, active: false, confirmed: false }
    pendingFreshAction.current = null
    pendingFreshCancel.current = null
    resetFreshSubmitting()
  }
  const openFreshChallenge = (action: 'enroll'|'disable'|'custom', pendingAction: (() => Promise<void>) | null = null, pendingCancel: (() => void) | null = null, policy: 'sensitive'|'token' = 'sensitive') => {
    if (authPhase.current !== 'active' || freshChallenge.current.active || pendingFreshAction.current) { pendingCancel?.(); return }
    freshChallenge.current = { id: freshChallenge.current.id + 1, active: true, confirmed: false }
    pendingFreshAction.current = pendingAction
    pendingFreshCancel.current = pendingCancel
    resetFreshSubmitting()
    setFreshAction(action)
    setFreshPolicy(policy)
    clearSecrets()
    setError('')
    setScreen('fresh')
  }
  const enterApp = async (nextOwner?: Owner, stillCurrent?: () => boolean, verified?: Awaited<ReturnType<typeof api.me>>) => {
    const result = verified ?? await readCurrentSession(() => authPhase.current === 'active' && (!stillCurrent || stillCurrent()))
	if (stillCurrent && !stillCurrent()) return false
    if (owner && result.owner.id !== owner.id) { publishSessionLost(); return false }
	const state = normalizeAuth(result.auth)
	const hydrated = { ...(nextOwner ?? result.owner), mfa_enabled: state.mfa_enabled }
	mfaChallengeActive.current = state.mfa_required
	setOwner(hydrated); setAuthState(state); clearSecrets()
    enableFeedOpens(result.diagnostics?.feed_open_timing === true)
    if (state.mfa_required) setAccessPhase('recheck_required')
    else confirmAccessReady()
	setScreen(state.mfa_required ? 'verify-mfa' : 'app')
    return true
  }

  const signIn = async (event: FormEvent) => {
    event.preventDefault(); setError('')
    try {
      const result = await api.login(username, password); advanceAuthContext(); authPhase.current = 'active'; setOwner(result.owner); setPassword('')
      if (result.next_action === 'set_password') setScreen('set-password')
      else if (result.next_action === 'verify_two_factor') { mfaChallengeActive.current = true; mfaConfirmation.current = { challengeID: freshChallenge.current.id, confirmed: false }; setAuthState({ credential_type: 'login_mfa', mfa_enabled: true, mfa_required: true }); setScreen('verify-mfa') }
      else await enterApp(result.owner)
    } catch (reason) { setError(message(reason)) }
  }
  const setInitialPassword = async (event: FormEvent) => {
    event.preventDefault(); setError('')
    try { const result = await api.setPassword(password, confirmation); advanceAuthContext(); setOwner(result.owner); clearSecrets(); setScreen('secure-offer') }
    catch (reason) { setError(message(reason)) }
  }
  const mfaVerification = (): VerificationOwner | null => {
    if (authPhase.current !== 'active') return null
    const id = mfaConfirmation.current.challengeID < 0 ? freshChallenge.current.id : mfaConfirmation.current.challengeID
    mfaConfirmation.current.challengeID = id
    return {
      id, confirmed: mfaConfirmation.current.confirmed, attempt: authTransition,
      isCurrent: () => authPhase.current === 'active' && mfaConfirmation.current.challengeID === id,
      confirm: signal => authState?.credential_type === 'login_mfa'
        ? api.completeTwoFactor(...factorInput, signal).catch(reason => {
          if (reason instanceof APIError && reason.code === 'login_challenge_expired' &&
              authPhase.current === 'active' && mfaConfirmation.current.challengeID === id) {
            publishSessionLost()
            setError(reason.message)
          }
          throw reason
        })
        : api.recheck(...factorInput, signal),
      markConfirmed: () => { mfaConfirmation.current.confirmed = true },
      acceptAmbiguous: current => Boolean(current && !current.auth.mfa_required && current.auth.credential_type === 'browser'),
      complete: current => completeMFA(id, current), setError,
    }
  }
  const completeMFA = async (id: number, current?: CurrentSession) => {
    if (current && owner && current.owner.id !== owner.id) { publishSessionLost(); return }
    if (current?.auth.mfa_required) {
      mfaConfirmation.current.confirmed = false
      setAccessPhase('recheck_required')
      setError(MFA_STILL_REQUIRED)
      return
    }
    advanceAuthGeneration()
    const ownsCompletion = () => authPhase.current === 'active' && mfaConfirmation.current.challengeID === id
    if (!await enterApp(undefined, ownsCompletion, current) || !ownsCompletion()) return
    const pending = pendingFreshAction.current
    invalidateFreshChallenge()
    mfaConfirmation.current = { challengeID: id, confirmed: false }
    await pending?.()
  }
  const applyFreshSession = (current?: CurrentSession) => {
    if (current && owner && current.owner.id !== owner.id) { publishSessionLost(); return false }
    if (current?.auth.mfa_required) {
      mfaChallengeActive.current = true
      setAuthState(normalizeAuth(current.auth))
      setAccessPhase('recheck_required')
    }
    const problem = freshSessionProblem(current, freshPolicy === 'token' && Boolean(owner?.mfa_enabled))
    if (problem) {
      freshChallenge.current.confirmed = false
      setError(problem)
      return false
    }
    advanceAuthGeneration()
    if (current) setAuthState(normalizeAuth(current.auth))
    mfaChallengeActive.current = false
    confirmAccessReady()
    return true
  }
  const dispatchFreshAction = async (kind: typeof freshAction, action: (() => Promise<void>) | null) => {
    if (kind === 'disable') { setScreen('app'); await beginDisable() }
    else if (kind === 'custom') { setScreen('app'); await action?.() }
    else { setScreen(enrollmentReturn === 'app' ? 'app' : 'secure-offer'); await beginEnrollment() }
  }
  const resumeFreshAction = async (challengeID: number, current?: CurrentSession) => {
    if (!freshChallenge.current.active || freshChallenge.current.id !== challengeID || authPhase.current !== 'active') return
    if (!applyFreshSession(current)) return
    const actionKind = freshAction
    const action = pendingFreshAction.current
    invalidateFreshChallenge()
    clearSecrets()
    await dispatchFreshAction(actionKind, action)
  }
  const freshVerification = (): VerificationOwner | null => {
    if (!freshChallenge.current.active || authPhase.current !== 'active') return null
    const id = freshChallenge.current.id
    return {
      id, confirmed: freshChallenge.current.confirmed, attempt: authTransition,
      isCurrent: () => freshChallenge.current.active && freshChallenge.current.id === id && authPhase.current === 'active',
      confirm: signal => freshPolicy === 'token' && owner?.mfa_enabled
        ? api.recheck(...factorInput, signal)
        : api.verifyFresh(password, ...factorInput, signal),
      acceptAmbiguous: current => Boolean(freshPolicy === 'token' && owner?.mfa_enabled && current?.auth.token_action_until && Date.parse(current.auth.token_action_until) > Date.now()),
      markConfirmed: () => { freshChallenge.current.confirmed = true },
      complete: current => resumeFreshAction(id, current), setError,
    }
  }
  const cancelFresh = () => {
    cancelAuthAttempt(authTransition)
    const cancel = pendingFreshCancel.current
    invalidateFreshChallenge()
    cancel?.()
    clearSecrets(); setError(''); setScreen(mfaChallengeActive.current ? 'verify-mfa' : 'app')
  }
  const logout = async () => {
    if (authPhase.current !== 'active') return
    invalidateIdentity()
    authPhase.current = 'signing-out'
    mfaChallengeActive.current = false
    retireAuthAttempt(authTransition)
    resetMFASubmitting()
    pendingFreshCancel.current?.()
    advanceAuthContext(); cancelMFAOperation(); invalidateFreshChallenge(); invalidateEnrollmentConfirmation()
    mfaConfirmation.current = { challengeID: -1, confirmed: false }
    setScreen('signing-out')
    try { await api.logout() }
    finally {
      try { await voiceDrafts.clear() }
      catch { setError('The browser could not delete saved recordings. Clear Pandbox site data to remove them.') }
      authPhase.current = 'anonymous'; setOwner(null); setAuthState(null); setUsername(''); clearSecrets(); setScreen('login')
    }
  }
  const controls: AuthControls = { logout, secureAccount: () => { setEnrollmentReturn('app'); clearSecrets(); startEnrollment() }, disableMFA: () => { clearSecrets(); startDisable() }, regenerateRecoveryCodes: () => { void regenerateRecoveryCodes() }, mfaOperationBusy, mfaOperationError, requestFresh: (action, onCancel, policy) => openFreshChallenge('custom', action, onCancel, policy), resumeAfterMFA: (action, onCancel) => {
    if (authPhase.current !== 'active' || pendingFreshAction.current) { onCancel(); return }
    const challengeID = freshChallenge.current.id + 1
    freshChallenge.current = { id: challengeID, active: false, confirmed: false }
    mfaConfirmation.current = { challengeID, confirmed: false }
    mfaChallengeActive.current = true
    setAccessPhase('recheck_required')
    pendingFreshAction.current = action
    pendingFreshCancel.current = onCancel
    clearSecrets(); setError(''); setScreen('verify-mfa')
  } }
  const invalidCredentials = errorCode === 'invalid_credentials'
  const editFactor = (value: string) => {
    setFactor(value)
    if (invalidCredentials) setError('')
  }
  const enrollmentFields = (inDialog: boolean) => {
    if (!setup) return null
    const submitLabel = enrollmentSubmitting ? 'Enabling…' : 'Enable two-factor authentication'
    return (
      <>
        {inDialog && <p>Scan this code with your authenticator app.</p>}
        <img className="mfa-qr" src={setup.qr_png} alt="TOTP setup QR code" />
        <p>Manual key: <code>{setup.manual_key}</code></p>
        <form className="auth-form" onSubmit={confirmEnrollment}>
          <CodeField
            label="Six-digit code"
            name="enrollment-code"
            value={factor}
            onChange={event => editFactor(event.target.value)}
            aria-describedby={error ? 'auth-enrollment-error' : undefined}
            aria-invalid={invalidCredentials || undefined}
            unstyled={!inDialog}
          />
          {inDialog ? (
            <>
              <AuthError value={error} id="auth-enrollment-error" />
              <DialogActions>
                <Button type="button" appearance="dialog" variant="secondary" disabled={enrollmentSubmitting} onClick={cancelEnrollment}>Back to settings</Button>
                <Button type="submit" appearance="dialog" disabled={enrollmentSubmitting}>{submitLabel}</Button>
              </DialogActions>
            </>
          ) : <Button type="submit" disabled={enrollmentSubmitting}>{submitLabel}</Button>}
        </form>
        {!inDialog && (
          <>
            <Button variant="secondary" onClick={cancelEnrollment}>Back</Button>
            <AuthError value={error} id="auth-enrollment-error" />
          </>
        )}
      </>
    )
  }

  if (screen === 'loading') return <AuthShell><p>Connecting to Pandbox…</p></AuthShell>
  if (screen === 'login') {
    return (
      <AuthShell title="Sign in">
        <form className="auth-form" onSubmit={signIn}>
          <Field label="Username" unstyled>
            <Input name="username" autoComplete="username" value={username} onChange={event => setUsername(event.target.value)} unstyled />
          </Field>
          <Field label="Password" unstyled>
            <Input name="password" autoComplete="current-password" type="password" value={password} onChange={event => setPassword(event.target.value)} unstyled />
          </Field>
          <Button type="submit">Sign in</Button>
        </form>
        <AuthError value={error} />
      </AuthShell>
    )
  }
  if (screen === 'signing-out') return <AuthShell><p role="status">Signing out…</p></AuthShell>
  if (screen === 'set-password') {
    return (
      <AuthShell title="Set your password" subtitle="The temporary password was accepted. Choose the permanent password only you know.">
        <form className="auth-form" onSubmit={setInitialPassword}>
          <Field label="New password" unstyled>
            <Input name="new-password" autoComplete="new-password" type="password" minLength={12} value={password} onChange={event => setPassword(event.target.value)} unstyled />
          </Field>
          <Field label="Confirm password" unstyled>
            <Input name="confirm-password" autoComplete="new-password" type="password" minLength={12} value={confirmation} onChange={event => setConfirmation(event.target.value)} unstyled />
          </Field>
          <Button type="submit">Continue</Button>
        </form>
        <AuthError value={error} />
      </AuthShell>
    )
  }
  const factorProps = { value: factor, recovery: useRecovery, setValue: editFactor, setRecovery: setUseRecovery }
  const browserRecheck = authState?.credential_type === 'browser'
  const factorConfirmed = mfaConfirmation.current.confirmed
  const identityCheck = screen === 'verify-mfa' && (
    <AuthShell title="Verify your identity" subtitle="Your tabs and running tasks keep running." keepFocus autoFocusHeading={!browserRecheck || factorConfirmed}>
      <FactorForm {...factorProps} onSubmit={verifyMFA} disabled={mfaSubmitting} confirmed={factorConfirmed} error={error} invalid={invalidCredentials} browserRecheck={browserRecheck} />
    </AuthShell>
  )
  if (identityCheck && !browserRecheck) return identityCheck
  if (screen === 'secure-offer') {
    return (
      <AuthShell title="Secure your account" subtitle="Add a second factor to protect this Pandbox installation.">
        <Button onClick={() => { setEnrollmentReturn('secure-offer'); void beginEnrollment() }}>Set up two-factor authentication</Button>
        <Button variant="secondary" onClick={() => void enterApp(owner ?? undefined)}>Later</Button>
        <AuthError value={error} />
      </AuthShell>
    )
  }
  const freshNeedsPassword = !(freshPolicy === 'token' && owner?.mfa_enabled)
  const freshNeedsFactor = owner?.mfa_enabled && !freshChallenge.current.confirmed
  const freshSubmitLabel = freshSubmitting ? 'Verifying…' : freshChallenge.current.confirmed ? 'Retry session check' : 'Continue'
  const freshErrorId = error ? 'fresh-auth-error' : undefined
  const freshFields = (inDialog: boolean) => (
    <>
      {freshNeedsPassword && (
        <Field label="Password" unstyled={!inDialog}>
          <Input name="password" data-autofocus autoComplete="current-password" type="password" value={password} unstyled={!inDialog}
            onChange={event => { setPassword(event.target.value); if (invalidCredentials) setError('') }}
            aria-describedby={freshErrorId} aria-invalid={(invalidCredentials && !freshNeedsFactor) || undefined} />
        </Field>
      )}
      {freshNeedsFactor && (
        <FactorInput {...factorProps} autoFocus={!freshNeedsPassword} describedBy={freshErrorId}
          invalid={invalidCredentials && !freshNeedsPassword} unstyled={!inDialog} />
      )}
    </>
  )
  if (screen === 'fresh' && freshAction !== 'custom' && enrollmentReturn !== 'app') {
    return (
      <AuthShell title="Confirm this sensitive action">
        <form className="auth-form" onSubmit={verifyFresh}>
          {freshFields(false)}
          <Button type="submit" disabled={freshSubmitting}>{freshSubmitLabel}</Button>
          {freshNeedsFactor && <FactorModeToggle {...factorProps} />}
        </form>
        <AuthError value={error} id={freshErrorId} />
      </AuthShell>
    )
  }
  if (screen === 'enroll' && setup && enrollmentReturn !== 'app') return <AuthShell centered title="Set up two-factor authentication" subtitle="Scan this code with your authenticator app.">{enrollmentFields(false)}</AuthShell>
  const finishRecovery = () => { if (enrollmentReturn === 'app') { setRecoveryCodes([]); setScreen('app') } else void enterApp(owner ?? undefined) }
  const recoveryList = <div className="recovery-codes">{recoveryCodes.map(code => <code key={code}>{code}</code>)}</div>
  if (screen === 'recovery' && enrollmentReturn !== 'app') {
    return (
      <AuthShell centered title="Save your recovery codes">
        <p>Each code works once. Store them somewhere safe.</p>
        {recoveryList}
        <div className="recovery-actions">
          <Button variant="secondary" onClick={() => downloadCodes(recoveryCodes)}>Download codes</Button>
          <Button data-autofocus onClick={finishRecovery}>I saved the codes</Button>
        </div>
      </AuthShell>
    )
  }

  return (
    <AuthControlsContext.Provider value={controls}>
      <div hidden={suspended} inert={suspended} aria-hidden={suspended || undefined} style={{ display: suspended ? 'none' : 'contents' }}>
        {children(owner!, controls)}
      </div>
      {identityCheck}
      <Dialog opened={screen === 'fresh'} onCancel={cancelFresh} busy={freshSubmitting} cancelOnEscape title="Confirm this sensitive action" centered withCloseButton={false} classNames={accountDialogClasses}>
        <form className="auth-form" onSubmit={verifyFresh}>
          {freshFields(true)}
          {freshNeedsFactor && <FactorModeToggle {...factorProps} dialog />}
          <AuthError value={error} id={freshErrorId} />
          <DialogActions>
            <Button type="button" appearance="dialog" variant="secondary" disabled={freshSubmitting} onClick={cancelFresh}>Cancel</Button>
            <Button type="submit" appearance="dialog" disabled={freshSubmitting}>{freshSubmitLabel}</Button>
          </DialogActions>
        </form>
      </Dialog>
      <Dialog opened={screen === 'enroll' && Boolean(setup)} onCancel={cancelEnrollment} busy={enrollmentSubmitting} cancelOnEscape title="Set up two-factor authentication" centered withCloseButton={false} classNames={accountDialogClasses}>
        {setup && <div className="mfa-enrollment">{enrollmentFields(true)}</div>}
      </Dialog>
      <Dialog opened={screen === 'recovery'} title="Save your recovery codes" centered classNames={accountDialogClasses}>
        <p>Each code works once. Store them somewhere safe.</p>
        {recoveryList}
        <DialogActions>
          <Button type="button" appearance="dialog" variant="secondary" onClick={() => downloadCodes(recoveryCodes)}>Download codes</Button>
          <Button type="button" appearance="dialog" data-autofocus onClick={finishRecovery}>I saved the codes</Button>
        </DialogActions>
      </Dialog>
    </AuthControlsContext.Provider>
  )
}

const accountDialogClasses = { content: 'account-security-dialog' }

type FactorInputProps = { value: string; recovery: boolean; setValue: (value: string) => void }
type FactorModeProps = Pick<FactorInputProps, 'recovery' | 'setValue'> & { setRecovery: (value: boolean) => void }

function focusIdentityControl(form: HTMLFormElement | null) {
  form?.closest('main')?.querySelector<HTMLElement>('[data-autofocus]')?.focus({ preventScroll: true })
}

function FactorForm({ onSubmit, disabled, confirmed, error, invalid, browserRecheck, ...factor }: FactorInputProps & FactorModeProps & {
  onSubmit: (event: FormEvent) => void
  disabled: boolean
  confirmed: boolean
  error: string
  invalid: boolean
  browserRecheck: boolean
}) {
  const errorId = useId()
  const form = useRef<HTMLFormElement>(null)
  useLayoutEffect(() => {
    if (browserRecheck) focusIdentityControl(form.current)
  }, [browserRecheck, confirmed])
  return (
    <>
      <form ref={form} className="auth-form" onSubmit={event => {
        focusIdentityControl(event.currentTarget)
        onSubmit(event)
      }}>
        {!confirmed && <FactorInput {...factor} autoFocus={browserRecheck} describedBy={error ? errorId : undefined} invalid={invalid} unstyled />}
        <Button type="submit" className="auth-verify" disabled={disabled}>
          {disabled ? 'Verifying…' : confirmed ? 'Retry session check' : 'Verify'}
        </Button>
        {!confirmed && <FactorModeToggle {...factor} />}
      </form>
      <AuthError value={error} id={errorId} />
    </>
  )
}

function FactorInput({ value, recovery, setValue, autoFocus, describedBy, invalid, unstyled }: FactorInputProps & {
  autoFocus?: boolean
  describedBy?: string
  invalid: boolean
  unstyled: boolean
}) {
  return (
    <CodeField label={recovery ? 'Recovery code' : 'Authentication code'} name={recovery ? 'recovery-code' : 'authentication-code'}
      value={value} onChange={event => setValue(event.target.value)} recovery={recovery} unstyled={unstyled}
      data-auth-factor data-autofocus={autoFocus || undefined} aria-describedby={describedBy} aria-invalid={invalid || undefined} />
  )
}

function FactorModeToggle({ recovery, setValue, setRecovery, dialog = false }: FactorModeProps & { dialog?: boolean }) {
  return (
    <Button appearance={dialog ? 'dialog' : 'regular'} variant="link" className={dialog ? undefined : 'auth-factor-toggle'} onClick={event => {
      setValue('')
      setRecovery(!recovery)
      event.currentTarget.form?.querySelector<HTMLInputElement>('[data-auth-factor]')?.focus()
    }}>
      {`${dialog ? 'Use' : 'use'} ${recovery ? 'an authentication code' : 'recovery code'}`}
    </Button>
  )
}

function AuthShell({ title, subtitle, centered = false, keepFocus = false, autoFocusHeading = true, children }: {
  title?: string
  subtitle?: string
  centered?: boolean
  keepFocus?: boolean
  autoFocusHeading?: boolean
  children: ReactNode
}) {
  const titleId = useId()
  const focusTrap = useFocusTrap(keepFocus)
  return (
    <main ref={focusTrap} className={`auth-shell${centered ? ' centered' : ''}`} aria-labelledby={title ? titleId : undefined}>
      <p className="eyebrow"><span className="brand-mark" aria-hidden="true" />Pandbox</p>
      {title && <h1 id={titleId} tabIndex={keepFocus ? -1 : undefined} data-autofocus={(keepFocus && autoFocusHeading) || undefined}>{title}</h1>}
      {subtitle && <p>{subtitle}</p>}
      {children}
    </main>
  )
}

function AuthError({ value, id }: { value: string; id?: string }) { return value ? <p className="error" role="alert" id={id}>{value}</p> : null }
function message(reason: unknown) { return reason instanceof Error ? reason.message : 'Request failed' }
function downloadCodes(codes: string[]) { const url = URL.createObjectURL(new Blob([codes.join('\n') + '\n'], { type: 'text/plain' })); const link = document.createElement('a'); link.href = url; link.download = 'pandbox-recovery-codes.txt'; link.click(); URL.revokeObjectURL(url) }
