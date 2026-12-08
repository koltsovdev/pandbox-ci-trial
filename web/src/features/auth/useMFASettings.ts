import type { FormEvent } from 'react'
import { api, APIError, advanceAuthContext, type Owner } from '../../api'
import type { CurrentSession } from './sessionCheck'
import type { AuthGateState } from './useAuthGateState'
import { authErrorMessage as message } from './identityVerification'

type SettingsActions = {
 enterApp: (owner?: Owner, stillCurrent?: () => boolean, current?: CurrentSession) => Promise<boolean>
 openFreshChallenge: (action: 'enroll'|'disable'|'custom', pending?: (() => Promise<void>) | null, cancel?: (()=>void)|null, policy?:'sensitive'|'token') => void
 clearSecrets: () => void
}

export function useMFASettings(state: AuthGateState, actions: SettingsActions) {
  const { setScreen, setOwner, setAuthState, factor, setFactor, setSetup, setRecoveryCodes, enrollmentReturn, setEnrollmentReturn, authPhase, enrollmentConfirmation, setEnrollmentSubmitting, mfaOperation, setMFAOperationBusy, setMFAOperationError, setError } = state
  const { enterApp, openFreshChallenge, clearSecrets } = actions
  const invalidateEnrollmentConfirmation = () => {
    enrollmentConfirmation.current = { id: enrollmentConfirmation.current.id + 1, active: false, submitting: false }
    setEnrollmentSubmitting(false)
  }
  const openEnrollmentConfirmation = (nextSetup: { otpauth_uri: string; manual_key: string; qr_png: string }) => {
    enrollmentConfirmation.current = { id: enrollmentConfirmation.current.id + 1, active: true, submitting: false }
    setEnrollmentSubmitting(false)
    setSetup(nextSetup)
    setScreen('enroll')
  }
  const cancelMFAOperation = () => {
    mfaOperation.current = { id: mfaOperation.current.id + 1, active: false }
    setMFAOperationBusy(false)
    setMFAOperationError('')
  }
  const ownsMFAOperation = (id: number) => mfaOperation.current.id === id && mfaOperation.current.active
  const finishMFAOperation = (id: number) => {
    if (!ownsMFAOperation(id)) return
    mfaOperation.current.active = false
    setMFAOperationBusy(false)
  }
  const startMFAOperation = () => {
    if (authPhase.current !== 'active' || mfaOperation.current.active) return null
    const id = mfaOperation.current.id + 1
    mfaOperation.current = { id, active: true }
    setMFAOperationBusy(true)
    setMFAOperationError('')
    return id
  }
  const beginEnrollment = async (operationID?: number) => {
    invalidateEnrollmentConfirmation()
    if (authPhase.current !== 'active') return
    const setupID = enrollmentConfirmation.current.id
    setSetup(null)
    setError('')
    try {
      const nextSetup = await api.beginMFA()
      if (authPhase.current !== 'active' || enrollmentConfirmation.current.id !== setupID) return
      if (operationID !== undefined && !ownsMFAOperation(operationID)) return
      if (operationID !== undefined) finishMFAOperation(operationID)
      openEnrollmentConfirmation(nextSetup)
    } catch (reason) {
      if (authPhase.current !== 'active' || enrollmentConfirmation.current.id !== setupID) return
      if (operationID !== undefined && !ownsMFAOperation(operationID)) return
      if (reason instanceof APIError && reason.code === 'recent_auth_required') {
        if (operationID === undefined) openFreshChallenge('enroll')
        else openFreshChallenge('custom', () => beginEnrollment(operationID), () => finishMFAOperation(operationID))
      } else if (operationID === undefined) setError(message(reason))
      else { setMFAOperationError(message(reason)); finishMFAOperation(operationID); setScreen('app') }
    }
  }
  const beginDisable = async (operationID?: number) => {
    setError('')
    try {
      await api.disableMFA()
      if (operationID !== undefined && !ownsMFAOperation(operationID)) return
      await enterApp(undefined, operationID === undefined ? undefined : () => ownsMFAOperation(operationID))
      if (operationID !== undefined) finishMFAOperation(operationID)
    } catch (reason) {
      if (operationID !== undefined && !ownsMFAOperation(operationID)) return
      if (reason instanceof APIError && reason.code === 'recent_auth_required') {
        if (operationID === undefined) openFreshChallenge('disable')
        else openFreshChallenge('custom', () => beginDisable(operationID), () => finishMFAOperation(operationID))
      } else if (operationID === undefined) setError(message(reason))
      else { setMFAOperationError(message(reason)); finishMFAOperation(operationID); setScreen('app') }
    }
  }
  const startEnrollment = () => { const id = startMFAOperation(); if (id !== null) void beginEnrollment(id) }
  const startDisable = () => { const id = startMFAOperation(); if (id !== null) void beginDisable(id) }
  const cancelEnrollment = () => { invalidateEnrollmentConfirmation(); clearSecrets(); setError(''); setScreen(enrollmentReturn) }
  const confirmEnrollment = async (event: FormEvent) => {
    event.preventDefault()
    if (authPhase.current !== 'active' || !enrollmentConfirmation.current.active || enrollmentConfirmation.current.submitting) return
    const confirmationID = enrollmentConfirmation.current.id
    enrollmentConfirmation.current.submitting = true
    setEnrollmentSubmitting(true)
    setError('')
    try {
      const result = await api.confirmMFA(factor)
      if (authPhase.current !== 'active' || !enrollmentConfirmation.current.active || enrollmentConfirmation.current.id !== confirmationID) return
      advanceAuthContext()
      invalidateEnrollmentConfirmation()
      setRecoveryCodes(result.recovery_codes); setOwner({ ...result.owner, mfa_enabled: true }); setAuthState(current => current ? { ...current, mfa_enabled: true } : current); setFactor(''); setSetup(null); setScreen('recovery')
    } catch (reason) {
      if (authPhase.current === 'active' && enrollmentConfirmation.current.active && enrollmentConfirmation.current.id === confirmationID) {
        setError(message(reason), reason instanceof APIError ? reason.code : undefined)
      }
    } finally {
      if (enrollmentConfirmation.current.active && enrollmentConfirmation.current.id === confirmationID) {
        enrollmentConfirmation.current.submitting = false
        setEnrollmentSubmitting(false)
      }
    }
  }
  const acceptRecoveryCodes = (id: number, result: Awaited<ReturnType<typeof api.regenerateRecoveryCodes>>) => {
    if (mfaOperation.current.id !== id || !mfaOperation.current.active) return
    setOwner({ ...result.owner, mfa_enabled: true })
    setRecoveryCodes(result.recovery_codes)
    setScreen('recovery')
  }
  const retryRecoveryCodes = async (id: number) => {
    try { acceptRecoveryCodes(id, await api.regenerateRecoveryCodes()) }
    catch (reason) { if (mfaOperation.current.id === id) setMFAOperationError(message(reason)) }
    finally { finishMFAOperation(id) }
  }
  const regenerateRecoveryCodes = async () => {
    const id = startMFAOperation()
    if (id === null) return
    setEnrollmentReturn('app')
    let waitingForFresh = false
    try { acceptRecoveryCodes(id, await api.regenerateRecoveryCodes()) }
    catch (reason) {
      if (mfaOperation.current.id !== id || !mfaOperation.current.active) return
      if (reason instanceof APIError && reason.code === 'recent_auth_required') {
        waitingForFresh = true
        openFreshChallenge('custom', () => retryRecoveryCodes(id), () => finishMFAOperation(id))
      } else setMFAOperationError(message(reason))
    } finally { if (!waitingForFresh) finishMFAOperation(id) }
  }
  return { invalidateEnrollmentConfirmation, cancelMFAOperation, beginEnrollment, beginDisable, startEnrollment, startDisable, cancelEnrollment, confirmEnrollment, regenerateRecoveryCodes }
}
