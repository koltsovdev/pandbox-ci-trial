// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type EnvironmentProfile } from '../../api'
import { EnvironmentProfiles } from './EnvironmentProfiles'
import { loadedEnvironmentAction, setting } from "./wizard.test-utils";
import { ProfileEditor, startEditor } from './ProfileEditor'

vi.mock("../auth/AuthGate", () => ({useAuthControls:()=>({requestFresh:vi.fn()})}));
beforeEach(()=>{
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]})
  vi.spyOn(api,'miseTools').mockResolvedValue({tools:[],next_page:null})
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

const live = {tools:[{id:'go',selector:{kind:'exact' as const,version:'1.19.13'}}],services:[]}
const pending = {tools:[{id:'go',selector:{kind:'exact' as const,version:'1.26.0'}}],services:[]}
const profile = (candidate: EnvironmentProfile['candidate']): EnvironmentProfile => ({id:'profile-a',name:'Backend',revision:4,status:'ready',definition:live,candidate})

async function edit(p: EnvironmentProfile) {
  vi.spyOn(api,'environmentProfiles').mockResolvedValue({profiles:[p], server_time: new Date().toISOString()})
  render(<MantineProvider><EnvironmentProfiles opened selectedID="profile-a" onSelect={()=>{}} /></MantineProvider>)
  await loadedEnvironmentAction(`Edit profile ${p.name}`)
}

it('opens the pending candidate and reports that it is being verified', async () => {
  await edit(profile({definition:pending,state:'verifying'}))
  expect(screen.getByRole('button',{name:/^Version for .*: 1\.26\.0$/})).toBeInTheDocument()
  expect(screen.getByText('Change is being verified; sandboxes keep using the current environment.')).toBeInTheDocument()
})

it('shows why a candidate was not applied', async () => {
  await edit(profile({definition:pending,state:'failed',reason:'Versions could not be resolved for go'}))
  expect(screen.getByText('Change was not applied: Versions could not be resolved for go')).toBeInTheDocument()
})

it('saving the unchanged candidate sends no definition edit', async () => {
  const update = vi.spyOn(api,'updateEnvironmentProfile')
  await edit(profile({definition:pending,state:'verifying'}))
  fireEvent.click(screen.getByRole('button',{name:'Save changes'}))
  await waitFor(()=>expect(setting('Environment')).toHaveTextContent('Backend'))
  expect(update).not.toHaveBeenCalled()
})

it('Discard change discards the candidate at the observed revision', async () => {
  const update = vi.spyOn(api,'updateEnvironmentProfile')
  const discard = vi.spyOn(api,'discardEnvironmentCandidate').mockImplementation(async base=>({profile:{...base,revision:5,candidate:undefined}}))
  await edit(profile({definition:pending,state:'failed'}))
  expect(screen.getByText('Change was not applied: verification failed.')).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button',{name:'Discard change'}))
  await waitFor(()=>expect(discard).toHaveBeenCalledTimes(1))
  expect(discard.mock.calls[0][0].revision).toBe(4)
  expect(update).not.toHaveBeenCalled()
})

it('offers no discard for the system-owned Default candidate', () => {
  const p = {...profile({definition:pending,state:'verifying'}), id:'default', name:'Default'}
  const discard = vi.fn()
  render(<MantineProvider><ProfileEditor editor={startEditor(p, true)} current={p} onChange={()=>{}} onSave={()=>{}} onDiscardCandidate={discard} saving={false} onReload={()=>{}} /></MantineProvider>)
  expect(screen.getByText('Change is being verified; sandboxes keep using the current environment.')).toBeInTheDocument()
  expect(screen.queryByRole('button',{name:'Discard change'})).not.toBeInTheDocument()
})

it('candidate status follows the current observation at the same revision', () => {
  const verifying = profile({definition:pending,state:'verifying'})
  const editor = startEditor(verifying, true)
  const props = {editor, onChange:()=>{}, onSave:()=>{}, saving:false, onReload:()=>{}}
  const view = render(<MantineProvider><ProfileEditor {...props} current={verifying} /></MantineProvider>)
  expect(screen.getByText('Change is being verified; sandboxes keep using the current environment.')).toBeInTheDocument()
  view.rerender(<MantineProvider><ProfileEditor {...props} current={profile({definition:pending,state:'failed',reason:'Candidate verification failed'})} /></MantineProvider>)
  expect(screen.getByText('Change was not applied: Candidate verification failed')).toBeInTheDocument()
  view.rerender(<MantineProvider><ProfileEditor {...props} current={{...verifying,candidate:undefined}} /></MantineProvider>)
  expect(screen.queryByText(/Change (is being verified|was not applied)/)).not.toBeInTheDocument()
})
