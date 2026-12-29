import { lazySection } from '../../lazySection'
import { Suspense, useCallback, useEffect, useRef, useState } from 'react'
import { Button, Group, Text, Title } from '@mantine/core'
import type { Repository, Session, TerminalResource } from '../../api'
import type { PendingCreation } from './preferences'
import { HIGHEST_SANDBOX_LIMIT } from './creation'
import type { TerminalVoice } from '../../Terminal'

const Terminal = lazySection('Terminal', async () => (await import('../../Terminal')).Terminal)

export function CreationWorkspace({ creation, session, terminal, repositories, onResource, onDisplayReady, onCancel, onOpenResources, voice }: { creation: PendingCreation; session?: Session; terminal?: TerminalResource; repositories: Repository[]; onResource: (value: TerminalResource) => void; onDisplayReady: () => void; onCancel: () => void; onOpenResources: () => void; voice?: TerminalVoice }) {
  const [displayReady, setDisplayReady] = useState(false)
  const notified = useRef(false)
  const latest = useRef({creation, session, onDisplayReady})
  latest.current = {creation, session, onDisplayReady}
  useEffect(() => { notified.current = false; setDisplayReady(false) }, [creation.key])
  const canceling = Boolean(creation.cancelRequested || session?.status === 'deleting' || session?.status === 'deleted' || session?.provisioning?.stage === 'canceling' || session?.provisioning?.state === 'canceling')
  const cleanupBlocked = Boolean(session?.provisioning?.cleanup_pending && session.provisioning.cleanup_blocked_reason)
  const failed = creation.state === 'failed' || session?.status === 'failed' || session?.provisioning?.state === 'failed'
  const full = failed && !canceling && creation.sandboxLimit !== undefined
  const canRaise = full && creation.sandboxLimit! < HIGHEST_SANDBOX_LIMIT
  const canAttach = Boolean(session && session.ready_for_work !== false && session.status === 'ready' && !canceling && !failed)
  const ready = canAttach && Boolean(terminal) && displayReady
  const onReady = useCallback(() => {
    const value = latest.current
    if (value.creation.cancelRequested || value.session?.status !== 'ready' || value.session.ready_for_work === false || value.session.provisioning?.state === 'failed' || value.session.provisioning?.stage === 'canceling' || value.session.provisioning?.state === 'canceling') return
    setDisplayReady(true)
    if (notified.current) return
    notified.current = true
    value.onDisplayReady()
  }, [])
  const stage = creationStage(creation, session, Boolean(canAttach && terminal), displayReady)
  const progress = creationProgress(creation, session, Boolean(canAttach && terminal), displayReady)
  return <div className="creation-workspace">
    {canAttach && terminal && <div className="creation-terminal"><Suspense fallback={null}><Terminal key={terminal.id} terminalId={terminal.id} resource={terminal} onResource={onResource} onDisplayReady={onReady} ariaLabel={`${terminal.title} terminal`} voice={voice} /></Suspense></div>}
    {!ready && <section className="creation-overlay">
      <Text className="eyebrow">Sandbox</Text>
      <Title order={1}>{creationName(creation, repositories)}</Title>
      <div className="creation-progress" role="progressbar" aria-label="Sandbox creation progress" aria-valuetext={stage} aria-valuemin={0} aria-valuemax={100} aria-valuenow={progress}><span style={{width: `${progress}%`}} /></div>
      <Title order={2} className="creation-stage" aria-live="polite">{stage}</Title>
      {full && <Text mt="sm" c="dimmed">Delete a sandbox you no longer need{canRaise && ', or raise the maximum in Settings → Resources'}.</Text>}
      {(creation.state !== 'ready' || canceling) && <Group mt="xl">{canRaise && <Button onClick={onOpenResources}>Open Resources</Button>}<Button variant="default" disabled={canceling && !creation.error && !cleanupBlocked} onClick={onCancel}>Cancel</Button></Group>}
    </section>}
  </div>
}

export function creationStage(creation: PendingCreation | undefined, session: Session | undefined, terminalReady = false, displayReady = false): string {
  if (creation?.headless && creation.cancelRequested && creation.error) return creation.error
  if (creation && (creation.cancelRequested || session?.status === 'deleting' || session?.provisioning?.stage === 'canceling' || session?.provisioning?.state === 'canceling')) return creation.error || session?.provisioning?.cleanup_blocked_reason ? 'Could not confirm cancellation. Try Cancel again.' : 'Canceling…'
  const projection = session?.provisioning
  if (projection?.state === 'failed' || session?.status === 'failed' || creation?.state === 'failed') {
    switch (projection?.reason_code) {
      case 'npm_registry_unauthorized': return 'Could not install project dependencies: the npm registry rejected access.'
      case 'npm_unavailable': return 'Could not install project dependencies: this environment needs npm.'
      case 'npm_lock_inconsistent': return 'Could not install project dependencies: update the npm lockfile.'
      case 'package_manager_unsupported': case 'npm_manager_unsupported': case 'setup_method_unsupported': return 'Could not prepare this project: its package manager is not supported.'
      case 'setup_input_invalid': case 'npm_manifest_invalid': case 'setup_manifest_invalid': return 'Could not prepare this project: check package.json.'
      case 'setup_deadline_exceeded': return 'Could not prepare this project within the time limit.'
      case 'EACCES': return 'Could not prepare this project: permission denied.'
      case 'ENOSPC': return 'Could not prepare this project: disk space is unavailable.'
      case 'permission_denied': return 'Could not create this sandbox: Docker permission denied.'
      default: return !creation ? session?.failure || projection?.message || 'Sandbox creation failed.'
        : creation.sandboxLimit === undefined ? 'Sandbox creation failed.' : `No room for a new sandbox: the maximum of ${creation.sandboxLimit} is reached.`
    }
  }
  if (projection?.state === 'retry_wait' && projection.reason_code === 'gitlab_rate_limited') return 'Waiting for GitLab rate limit to reset…'
  if (creation && !creation.sessionId) return creation.state === 'checking' ? 'Checking creation status…' : 'Submitting request…'
  if (terminalReady && !displayReady) return 'Connecting to terminal…'
  if (session?.project_preparation?.state === 'running' && session.project_preparation.phase === 'accepted' || session?.project_preparation?.state === 'pending' && ['project_preparation', 'finishing_setup'].includes(projection?.stage ?? '')) return 'Preparing project…'
  switch (projection?.stage) {
    case 'resolving_tools': case 'preparing_tools': return 'Preparing environment…'
    case 'preparing_services': return `Starting ${projection.service_id === 'mongo' ? 'MongoDB' : projection.service_id === 'postgres' ? 'PostgreSQL' : projection.service_id === 'redis' ? 'Redis' : 'services'}…`
    case 'creating_workspace': case 'preparing_workspace': return 'Preparing workspace…'
    case 'cloning_repository': return 'Cloning repository…'
    case 'project_preparation': return 'Installing project dependencies…'
    case 'finishing_setup': return 'Finishing setup…'
    case 'starting_codex': return 'Starting Codex…'
    case 'starting_initial_tab': return 'Checking environment…'
    case 'starting_terminal': case 'ready': return !creation ? 'Preparing sandbox…' : creation.draft.launch === 'codex' ? 'Starting Codex…' : 'Starting terminal…'
    default: return 'Preparing sandbox…'
  }
}
function creationName(creation: PendingCreation, repositories: Repository[]) { if (!creation.draft.repository) return 'New sandbox'; return repositories.find(item => String(item.id) === creation.draft.repository)?.path_with_namespace ?? `Repository ${creation.draft.repository}` }


// Each value represents confirmed lifecycle milestones, never elapsed time.
// Context publication precedes npm installation and is deliberately not a milestone.
export function creationProgress(creation: PendingCreation, session: Session | undefined, terminalReady: boolean, displayReady: boolean): number {
  if (!session) return 0
  const projection = session.provisioning
  const preparation = session.project_preparation
  const canceling = creation.cancelRequested || session.status === 'deleting' || session.status === 'deleted' || projection?.stage === 'canceling' || projection?.state === 'canceling'
  const failed = creation.state === 'failed' || session.status === 'failed' || projection?.state === 'failed'
  if (!canceling && !failed && session.status === 'ready' && session.ready_for_work !== false && terminalReady && displayReady) return 100
  const stages: Record<string, number> = {
    submitting: 0, resolving_tools: 5, preparing_tools: 5, preparing_services: 25,
    creating_workspace: 35, preparing_workspace: 45, cloning_repository: 55,
    // starting_initial_tab is projected by StepVerifyRuntime, before project
    // preparation and context publication, including for an empty repository.
    project_preparation: 65, finishing_setup: 80, starting_initial_tab: 55,
    starting_terminal: 85, starting_codex: 85, ready: 85,
  }
  let progress = stages[projection?.stage ?? ''] ?? 0
  // The API also projects finishing_setup while accepting project preparation,
  // before dispatching npm. That phase confirms the repository, not installation.
  if (preparation?.state === 'pending' || preparation?.state === 'running' && preparation.phase === 'accepted') progress = Math.min(progress, 55)
  if (projection?.request_accepted) progress = Math.max(progress, 5)
  if (projection?.tools_ready) progress = Math.max(progress, 25)
  if (projection?.workspace_started) progress = Math.max(progress, 45)
  if (projection?.workspace_prepared) progress = Math.max(progress, 55)
  if ((preparation?.state === 'running' && preparation.phase === 'installing') || preparation?.state === 'failed') progress = Math.max(progress, 65)
  if (preparation && ['succeeded', 'not_applicable', 'not_configured'].includes(preparation.state) && preparation.context_confirmed) progress = Math.max(progress, 80)
  if (!canceling && !failed && session.ready_for_work === true) progress = Math.max(progress, terminalReady ? 95 : 90)
  return Math.min(progress, 95)
}
