import { useEffect, useState } from 'react';
import { useProtectedRead } from '../auth/useProtectedRead';
import { SandboxDeletionOwner, type PendingDeletion, type SandboxDeletionCallbacks } from './sandboxDeletion';

export function useSandboxDeletion(callbacks: SandboxDeletionCallbacks) {
  const [pending, setPending] = useState<PendingDeletion[]>([]);
  const [owner] = useState(() => new SandboxDeletionOwner(callbacks, setPending));
  owner.callbacks = callbacks;
  useEffect(() => owner.mount(), [owner]);
  useProtectedRead(() => owner.observe(pending), [owner, pending]);
  return owner.remove;
}
