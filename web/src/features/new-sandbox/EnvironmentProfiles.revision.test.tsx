// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type EnvironmentProfile } from '../../api'
import { EnvironmentProfiles } from './EnvironmentProfiles'
import { loadedEnvironmentAction } from "./wizard.test-utils";

vi.mock("../auth/AuthGate", () => ({useAuthControls:()=>({requestFresh:vi.fn()})}));
beforeEach(()=>{vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]})});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

it('reviewer: editing retains the original revision when another browser publishes an update', async () => {
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const original: EnvironmentProfile = {id:'profile-a',name:'Original',revision:1,status:'ready',definition:{tools:[{id:'go',selector:{kind:'exact',version:'1.19.13'}}],services:[]}}
  const newer: EnvironmentProfile = {...original,name:'Changed in browser B',revision:2,definition:{tools:[{id:'go',selector:{kind:'exact',version:'1.26.0'}}],services:[]}}
  const list = vi.spyOn(api,'environmentProfiles').mockResolvedValue({profiles:[original], server_time: new Date().toISOString()})
  vi.spyOn(api,'miseTools').mockResolvedValue({tools:[],next_page:null})

  const update = vi.spyOn(api,'updateEnvironmentProfile').mockImplementation(async (profile,name,definition)=>({profile:{...profile,name,definition,revision:3}}))
  let poll: (()=>void)|undefined
  const realInterval = window.setTimeout.bind(window)
  vi.spyOn(window,'setTimeout').mockImplementation(((callback: ()=>void, delay?: number, ...args: unknown[]) => { if (delay === 2500) {poll=callback;return 12345}; return realInterval(callback,delay,...args) }) as typeof window.setTimeout)
  render(<MantineProvider><EnvironmentProfiles opened selectedID="profile-a" onSelect={()=>{}} /></MantineProvider>)
  await loadedEnvironmentAction(`Edit profile ${original.name}`)
  fireEvent.change(screen.getByRole('textbox',{name:'Profile name'}),{target:{value:'My renamed profile'}})
  list.mockResolvedValue({profiles:[newer], server_time: new Date().toISOString()})
  await act(async()=>{poll!(); await Promise.resolve()})
  await screen.findByRole('button', { name: 'Reload current profile' })
  fireEvent.click(screen.getByRole('button',{name: "Save changes"}))
  await waitFor(()=>expect(update).toHaveBeenCalledTimes(1))
  expect(update.mock.calls[0][2].tools[0].selector).toEqual({kind:'exact',version:'1.19.13'})
  expect(update.mock.calls[0][0].revision,'must submit original revision 1 so Mongo rejects overwriting browser B').toBe(1)
})

it('expires Latest while editing and keeps it expired after selection changes until the server renews it', async () => {
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const expires = new Date(Date.now() + 400).toISOString()
  const resolution = { environment_fingerprint: 'same', workspace_image: 'sha256:' + 'a'.repeat(64), local_image: { engine_id: 'fixture-engine', image_id: 'sha256:' + 'a'.repeat(64), platform: 'linux/amd64' as const }, valid_until: expires, tools: [{ id: 'go', version: '1.19.13' }], services: [] }
  const latest: EnvironmentProfile = { id: 'profile-a', name: 'Latest Go', revision: 1, status: 'ready', definition: { tools: [{ id: 'go', selector: { kind: 'latest' } }], services: [] }, desired: resolution, ready: resolution }
  const exact: EnvironmentProfile = { id: 'default', name: 'Exact Go', revision: 1, status: 'ready', definition: { tools: [{ id: 'go', selector: { kind: 'exact', version: '1.19.13' } }], services: [] }, desired: resolution, ready: resolution }
  const list = vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ profiles: [exact, latest], server_time: new Date().toISOString() })
  vi.spyOn(api, 'miseTools').mockResolvedValue({ tools: [], next_page: null })

  const onSelect = vi.fn()
  let poll: (() => void) | undefined
  const realInterval = window.setTimeout.bind(window)
  vi.spyOn(window, 'setTimeout').mockImplementation(((callback: () => void, delay?: number, ...args: unknown[]) => { if (delay === 2500) { poll = callback; return 12345 }; return realInterval(callback, delay, ...args) }) as typeof window.setTimeout)
  const view = render(<MantineProvider><EnvironmentProfiles opened selectedID="profile-a" onSelect={onSelect} /></MantineProvider>)
  await loadedEnvironmentAction(`Edit profile ${latest.name}`)
  await waitFor(() => expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'preparing'})), { timeout: 2000 })
  fireEvent.click(screen.getByRole('button', { name: 'Back to New sandbox' }))
  view.rerender(<MantineProvider><EnvironmentProfiles opened selectedID="default" onSelect={onSelect} /></MantineProvider>)
  await waitFor(() => expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'ready'})))
  view.rerender(<MantineProvider><EnvironmentProfiles opened selectedID="profile-a" onSelect={onSelect} /></MantineProvider>)
  expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'preparing'}))
  list.mockRejectedValueOnce(new Error('temporary'))
  await act(async () => { poll!(); await Promise.resolve() })
  expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'preparing'}))
  const renewed = { ...resolution, valid_until: new Date(Date.now() + 60_000).toISOString() }
  list.mockResolvedValue({ profiles: [exact, { ...latest, desired: renewed, ready: renewed }], server_time: new Date().toISOString() })
  await act(async () => { poll!(); await Promise.resolve() })
  await waitFor(() => expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'ready'})))
  let releaseStale!: (value: { profiles: EnvironmentProfile[]; server_time: string }) => void
  list.mockImplementationOnce(() => new Promise(resolve => { releaseStale = resolve }))
  await act(async () => { poll!(); await Promise.resolve() })
  list.mockResolvedValueOnce({ profiles: [exact, { ...latest, desired: renewed, ready: renewed }], server_time: new Date().toISOString() })
  await act(async () => { poll!(); await Promise.resolve() })
  await act(async () => { releaseStale({ profiles: [exact, latest], server_time: new Date().toISOString() }); await Promise.resolve() })
  expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({status:'ready'}))
})
