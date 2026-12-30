// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { useState } from 'react'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type EnvironmentProfile } from '../../api'
import { EnvironmentProfiles } from './EnvironmentProfiles'
import { loadedEnvironmentAction } from "./wizard.test-utils";

vi.mock("../auth/AuthGate", () => ({useAuthControls:()=>({requestFresh:vi.fn()})}));
beforeEach(()=>{vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]})});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

function fixture(id: string, name: string, revision = 1): EnvironmentProfile {
  const resolution = { environment_fingerprint: id + revision, workspace_image: 'sha256:' + 'a'.repeat(64), local_image: { engine_id: 'fixture-engine', image_id: 'sha256:' + 'a'.repeat(64), platform: 'linux/amd64' as const }, tools: [{ id: 'go', version: '1.19.13' }], services: [] }
  return { id, name, revision, status: 'ready', definition: { tools: [{ id: 'go', selector: { kind: 'exact', version: '1.19.13' } }], services: [] }, desired: resolution, ready: resolution }
}

it.each(['create', 'update'] as const)('a list started before %s cannot replace the saved profile or its selected revision', async action => {
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const fallback = fixture('default', 'Default')
  const original = fixture('profile-a', 'Chat Wars')
  const saved = fixture('profile-a', 'My Go workspace', action === 'create' ? 1 : 2)
  const initial = action === 'create' ? [fallback] : [fallback, original]
  const list = vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ profiles: initial, server_time: new Date().toISOString() })
  vi.spyOn(api, 'miseTools').mockResolvedValue({ tools: [], next_page: null })

  vi.spyOn(api, 'createEnvironmentProfile').mockResolvedValue({ profile: saved })
  vi.spyOn(api, 'updateEnvironmentProfile').mockResolvedValue({ profile: saved })
  let poll!: () => void
  const realInterval = window.setTimeout.bind(window)
  vi.spyOn(window, 'setTimeout').mockImplementation(((callback: () => void, delay?: number, ...args: unknown[]) => {
    if (delay === 2500) { poll = callback; return 12345 }
    return realInterval(callback, delay, ...args)
  }) as typeof window.setTimeout)
  function Parent() {
    const [selected, setSelected] = useState<EnvironmentProfile | null>(null)
    const [id, setID] = useState(action === 'create' ? 'default' : 'profile-a')
    return <><EnvironmentProfiles opened selectedID={id} onSelect={profile => { setSelected(profile); if (profile) setID(profile.id) }} /><output data-testid="selection">{selected?.id}:{selected?.revision}</output></>
  }
  render(<MantineProvider><Parent /></MantineProvider>)
  await waitFor(() => expect(screen.getByTestId('selection')).toHaveTextContent(action === 'create' ? 'default:1' : 'profile-a:1'))
  await loadedEnvironmentAction(action === 'create' ? '+ Create profile' : `Edit profile ${original.name}`)
  fireEvent.change(screen.getByRole('textbox', { name: 'Profile name' }), { target: { value: saved.name } })
  let releaseStale!: (value: { profiles: EnvironmentProfile[], server_time: string }) => void
  list.mockImplementationOnce(() => new Promise(resolve => { releaseStale = resolve }))
  await act(async () => { poll(); await Promise.resolve() })
  fireEvent.click(screen.getByRole('button', { name: action === 'create' ? "Save and prepare" : "Save changes" }))
  await waitFor(() => expect(screen.getByTestId('selection')).toHaveTextContent(`profile-a:${saved.revision}`))
  await act(async () => { releaseStale({ profiles: initial, server_time: new Date().toISOString() }); await Promise.resolve() })
  expect(screen.getByTestId('selection'), 'the stale pre-mutation list must not undo a confirmed save').toHaveTextContent(`profile-a:${saved.revision}`)
})

it.each(['retry'] as const)('a list started before %s cannot restore the old profile state', async action => {
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const fallback = fixture('default', 'Default')
  const original: EnvironmentProfile = { ...fixture('profile-a', 'Chat Wars'), status: 'failed', failure: 'build failed', preparation:{identity:'retry-observed',profile_revision:1,desired_fingerprint:'profile-a1',state:'failed',stage:'failed',artifact_generation:1,progress_revision:1,attempt:3,max_attempts:3,infrastructure_retries:0,can_retry:true,observed_at:new Date().toISOString(),percentage:null} }
  const prepared: EnvironmentProfile = { ...original, status: 'preparing', failure: undefined }
  const list = vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ profiles: [fallback, original], server_time: new Date().toISOString() })
  vi.spyOn(api, 'retryEnvironmentProfile').mockResolvedValue({ profile: prepared })
  vi.spyOn(api, 'archiveEnvironmentProfile').mockResolvedValue(undefined)
  let poll!: () => void
  const realInterval = window.setTimeout.bind(window)
  vi.spyOn(window, 'setTimeout').mockImplementation(((callback: () => void, delay?: number, ...args: unknown[]) => {
    if (delay === 2500) { poll = callback; return 12345 }
    return realInterval(callback, delay, ...args)
  }) as typeof window.setTimeout)
  function Parent() {
    const [selected, setSelected] = useState<EnvironmentProfile | null>(null)
    const [id, setID] = useState('profile-a')
    return <><EnvironmentProfiles opened selectedID={id} onSelect={profile => { setSelected(profile); if (profile) setID(profile.id) }} /><output data-testid="selection">{selected?.id}:{selected?.status}</output></>
  }
  render(<MantineProvider><Parent /></MantineProvider>)
  await waitFor(() => expect(screen.getByTestId('selection')).toHaveTextContent('profile-a:failed'))
  let releaseStale!: (value: { profiles: EnvironmentProfile[], server_time: string }) => void
  list.mockImplementationOnce(() => new Promise(resolve => { releaseStale = resolve }))
  await act(async () => { poll(); await Promise.resolve() })
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  const expected = 'profile-a:preparing'
  await waitFor(() => expect(screen.getByTestId('selection')).toHaveTextContent(expected))
  await act(async () => { releaseStale({ profiles: [fallback, original], server_time: new Date().toISOString() }); await Promise.resolve() })
  expect(screen.getByTestId('selection')).toHaveTextContent(expected)
})
