import { useRef, useState, type FormEvent } from 'react'
import { authErrorMessage, SESSION_CHECK_RETRY_MESSAGE, verifyIdentity, type VerificationOwner } from './identityVerification'
import { SupersededAuthCheck } from './sessionCheck'

export function useIdentityVerification(createOwner: () => VerificationOwner | null) {
  const active = useRef<VerificationOwner | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const reset = () => { active.current = null; setSubmitting(false) }
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    const owner = createOwner()
    if (!owner || active.current?.isCurrent()) return
    active.current = owner
    setSubmitting(true)
    owner.setError('')
    try { await verifyIdentity(owner) }
    catch (reason) { reportFailure(owner, reason) }
    finally { if (active.current === owner) reset() }
  }
  return { submit, submitting, reset }
}
function reportFailure(owner: VerificationOwner, reason: unknown) {
  if (reason instanceof SupersededAuthCheck || !owner.isCurrent()) return
  owner.setError(owner.confirmed ? SESSION_CHECK_RETRY_MESSAGE : authErrorMessage(reason))
}
