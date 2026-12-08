import { useEffect, useSyncExternalStore, type DependencyList, type EffectCallback } from 'react'
import { accessSnapshot, subscribeAccess, diagnoseAuth } from './authContext'

export function useAccess() { return useSyncExternalStore(subscribeAccess, accessSnapshot) }

// Each mounted owner retains one effect, not a backlog of rejected requests.
// Cleanup retires its old work before a successful resume starts fresh reads.
export function useProtectedRead(effect: EffectCallback, dependencies: DependencyList) {
  const access = useAccess()
  useEffect(() => {
    if (access.phase !== 'ready') return
    if (access.resume) diagnoseAuth('read_resumed')
    return effect()
  }, [access.phase, access.resume, ...dependencies])
}
