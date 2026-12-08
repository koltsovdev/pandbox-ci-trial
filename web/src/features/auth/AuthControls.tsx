import { createContext, useContext } from 'react'
export interface AuthControls {
  logout: () => Promise<void>
  secureAccount: () => void
  disableMFA: () => void
  regenerateRecoveryCodes: () => void
  mfaOperationBusy: boolean
  mfaOperationError: string
  requestFresh: (action: () => Promise<void>, onCancel?: () => void, policy?: 'token') => void
  resumeAfterMFA: (action: () => Promise<void>, onCancel: () => void) => void
}
export const AuthControlsContext = createContext<AuthControls | null>(null)
export function useAuthControls() { const controls = useContext(AuthControlsContext); if (!controls) throw new Error('Auth controls are unavailable'); return controls }
