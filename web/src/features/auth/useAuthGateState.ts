import { useRef, useState } from 'react'
import type { AuthState, Owner } from '../../api'
import type { AuthAttempt } from './authAttempt'
type Screen = 'loading'|'login'|'signing-out'|'set-password'|'verify-mfa'|'secure-offer'|'fresh'|'enroll'|'recovery'|'app'

export function useAuthGateState() {
  return { ...useSessionState(), ...useFactorInput(), ...useFreshAction(), ...useMFAState(), ...useEnrollmentState() }
}
export type AuthGateState = ReturnType<typeof useAuthGateState>

function useSessionState() {
  const [screen, setScreen] = useState<Screen>('loading')
  const [owner, setOwner] = useState<Owner | null>(null)
  const [authState, setAuthState] = useState<AuthState | null>(null)
  const authPhase = useRef<'active'|'signing-out'|'anonymous'>('active')
  const mfaChallengeActive = useRef(false)
  const [failure, setFailure] = useState<{ message: string; code?: string }>({ message: '' })
  const setError = (message: string, code?: string) => setFailure({ message, code })
  return { screen, setScreen, owner, setOwner, authState, setAuthState, authPhase, mfaChallengeActive, error: failure.message, errorCode: failure.code, setError }
}

function useFactorInput() {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [confirmation, setConfirmation] = useState('')
  const [factor, setFactor] = useState('')
  const [useRecovery, setUseRecovery] = useState(false)
  return { username, setUsername, password, setPassword, confirmation, setConfirmation, factor, setFactor, useRecovery, setUseRecovery }
}

function useFreshAction() {
  const [freshPolicy, setFreshPolicy] = useState<'sensitive'|'token'>('sensitive')
  const [freshAction, setFreshAction] = useState<'enroll'|'disable'|'custom'>('enroll')
  const pendingFreshAction = useRef<(() => Promise<void>) | null>(null)
  const pendingFreshCancel = useRef<(() => void) | null>(null)
  const freshChallenge = useRef({ id: 0, active: false, confirmed: false })
  return { freshPolicy, setFreshPolicy, freshAction, setFreshAction, pendingFreshAction, pendingFreshCancel, freshChallenge }
}

function useMFAState() {
  const mfaConfirmation = useRef({ challengeID: -1, confirmed: false })
  const authTransition = useRef<AuthAttempt | null>(null)
  const mfaOperation = useRef({ id: 0, active: false })
  const [mfaOperationBusy, setMFAOperationBusy] = useState(false)
  const [mfaOperationError, setMFAOperationError] = useState('')
  return { mfaConfirmation, authTransition, mfaOperation, mfaOperationBusy, setMFAOperationBusy, mfaOperationError, setMFAOperationError }
}

function useEnrollmentState() {
  const [setup, setSetup] = useState<{ otpauth_uri: string; manual_key: string; qr_png: string } | null>(null)
  const [recoveryCodes, setRecoveryCodes] = useState<string[]>([])
  const [enrollmentReturn, setEnrollmentReturn] = useState<'app'|'secure-offer'>('secure-offer')
  const enrollmentConfirmation = useRef({ id: 0, active: false, submitting: false })
  const [enrollmentSubmitting, setEnrollmentSubmitting] = useState(false)
  return { setup, setSetup, recoveryCodes, setRecoveryCodes, enrollmentReturn, setEnrollmentReturn, enrollmentConfirmation, enrollmentSubmitting, setEnrollmentSubmitting }
}
