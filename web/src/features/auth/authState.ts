import type { AuthState } from '../../api'
export function normalizeAuth(value: AuthState | undefined): AuthState {
  return value ?? { credential_type: 'browser', mfa_enabled: false, mfa_required: false }
}
