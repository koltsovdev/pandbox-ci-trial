// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type APIConnection, type EnvironmentProfile } from '../../api'
import { invalidateIdentity, setAccessPhase } from '../auth/authContext'
import { loadDraft, saveDraft } from './preferences'
import { NewSandboxDialog } from './NewSandboxDialog'
import { environmentAction, environmentButton, openAs, options, pick, setting } from './wizard.test-utils'

const connection: APIConnection = { id: 'api-' + '1'.repeat(32), name: 'Private API', base_url: 'https://api.example/', documentation: 'Docs', token_configured: true, revision: 1, created_at: '', updated_at: '' }
const resolution = { workspace_image: 'image', environment_fingerprint: 'ready', valid_until: '2099-01-01T00:00:00Z', tools: [], services: [] }
const named = (id: string, name: string): EnvironmentProfile => ({ id, name, revision: 1, status: 'ready', definition: { tools: [{ id: 'codex', selector: { kind: 'latest' } }], services: [] }, ready: resolution, desired: resolution, api_connection_ids: [], api_connections_revision: 0 })
const profiles = [named('z', 'Zeta'), named('b', 'beta'), named('default', 'Default'), named('a', 'Alpha')]

beforeEach(() => {
  invalidateIdentity(); setAccessPhase('ready')
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  HTMLElement.prototype.scrollIntoView = vi.fn()
  vi.spyOn(api, 'recentRepositories').mockResolvedValue({ repositories: [] })
  vi.spyOn(api, 'recentConversationConfigurations').mockResolvedValue({ configurations: [] })
  vi.spyOn(api, 'agents').mockResolvedValue({ agents: {} })
  vi.spyOn(api, 'apiConnections').mockResolvedValue({ api_connections: [connection] })
  vi.spyOn(api, 'environmentProfiles').mockResolvedValue({ server_time: new Date().toISOString(), profiles })
  vi.spyOn(api, 'preparationQueue').mockResolvedValue({ configured_concurrency: 2, effective_concurrency: 2, configured_revision: 1, effective_revision: 1, active_count: 0, available_count: 2, queued_count: 0, worker_state: 'ready', observed_at: new Date().toISOString(), revision: 1 })
})
afterEach(() => { cleanup(); onCancel.mockClear(); localStorage.clear(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

const onCancel = vi.fn()
const open = async (onCreate = vi.fn()) => {
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: { can_launch: false, state: 'not_connected' } }} onCreate={onCreate} onCancel={onCancel} /></MantineProvider>)
  return within(await screen.findByTestId('environment-profiles'))
}
const names = () => options().map(option => option.querySelector('strong')?.textContent)
// Focus returns after the editor's exit transition.
const waitForFocusReturn = () => waitFor(() =>
  expect(screen.getByTestId('environment-profiles').querySelector('.ui-select-trigger')).toHaveFocus(), { timeout: 3000 })
const selected = (name: string) => waitFor(() => expect(setting('Environment')).toHaveTextContent(name))

it('lists Default first with an Edit button outside every option', async () => {
  const picker = await open()
  await selected('Default')
  expect(setting('Environment')).toHaveTextContent(/^Default$/)
  fireEvent.click(setting('Environment'))
  expect(names()).toEqual(['Default', 'Alpha', 'beta', 'Zeta'])
  expect(options()[0]).toHaveTextContent('DefaultCodex')
  expect(options()[0]).toHaveAttribute('aria-selected', 'true')
  expect(picker.queryByLabelText('Search profiles')).toBeNull()
  for (const name of names()) {
    const edit = environmentButton(`Edit profile ${name}`)
    expect(edit).toHaveTextContent('Edit')
    expect(edit.closest('[role="option"], [role="listbox"]')).toBeNull()
  }
})

it.each(['+ Create profile', 'Edit profile Default'])('closes only the list with Escape on %s', async name => {
  await open()
  await selected('Default')
  const trigger = setting('Environment')
  fireEvent.click(trigger)
  const button = environmentButton(name)
  button.focus()
  fireEvent.keyDown(button, { key: 'Escape' })
  await waitFor(() => expect(trigger).toHaveFocus())
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  expect(onCancel).not.toHaveBeenCalled()
})

it('opens Default from the picker as the system profile view', async () => {
  await open()
  await selected('Default')
  pick('Environment', 'Alpha')
  environmentAction('Edit profile Default')
  const dialog = await screen.findByRole('dialog', { name: 'Default' })
  expect(within(dialog).getByRole('list', { name: 'Default components' })).toHaveTextContent('Codex')
  expect(within(dialog).getByRole('button', { name: 'Create a profile based on Default' })).toBeEnabled()
  expect(within(dialog).queryByRole('textbox', { name: 'Profile name' })).not.toBeInTheDocument()
  expect(await within(dialog).findByRole('checkbox', { name: 'Private API' })).toBeEnabled()
  expect(within(dialog).queryByRole('button', { name: 'Delete this profile' })).not.toBeInTheDocument()
  fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
  await waitForFocusReturn()
  await selected('Alpha')
})

it('creates a profile with API connections from New sandbox and selects it', async () => {
  const created = { ...named('backend', 'Backend'), status: 'preparing' as const }
  const create = vi.spyOn(api, 'createEnvironmentProfile').mockResolvedValue({ profile: created })
  const assign = vi.spyOn(api, 'assignAPIConnections').mockResolvedValue({ profile: { ...created, api_connection_ids: [connection.id], api_connections_revision: 1 } })
  await open()
  await selected('Default')
  environmentAction('+ Create profile')
  const dialog = await screen.findByRole('dialog', { name: 'Create profile' })
  fireEvent.change(within(dialog).getByRole('textbox', { name: 'Profile name' }), { target: { value: 'Backend' } })
  const connections = within(dialog).getByRole('region', { name: 'Backend: API connections' })
  fireEvent.click(await within(connections).findByRole('checkbox', { name: 'Private API' }))
  fireEvent.click(within(dialog).getByRole('button', { name: 'Save and prepare' }))
  await waitFor(() => expect(assign).toHaveBeenCalledWith('backend', 0, [connection.id]))
  expect(create).toHaveBeenCalledTimes(1)
  await selected('Backend')
})

it('searches a long list and opens the found profile without selecting it, then selects it on save', async () => {
  vi.mocked(api.environmentProfiles).mockResolvedValue({ server_time: new Date().toISOString(),
    profiles: [...profiles, named('c', 'Gamma'), named('d', 'Delta'), named('e', 'Epsilon')] })
  const picker = await open()
  const trigger = picker.getByRole('button', { name: 'Environment' })
  await waitFor(() => expect(trigger).toHaveTextContent('Default'))
  const editZeta = () => {
    fireEvent.click(trigger)
    fireEvent.change(picker.getByLabelText('Search profiles'), { target: { value: 'zeta' } })
    expect(names()).toEqual(['Zeta'])
    fireEvent.click(environmentButton('Edit profile Zeta'))
  }
  editZeta()
  const dialog = await screen.findByRole('dialog', { name: 'Edit profile' })
  expect(within(dialog).getByRole('textbox', { name: 'Profile name' })).toHaveValue('Zeta')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
  await waitForFocusReturn()
  expect(trigger).toHaveTextContent('Default')
  editZeta()
  fireEvent.click(await screen.findByRole('button', { name: 'Save changes' }))
  await waitForFocusReturn()
  expect(trigger).toHaveTextContent('Zeta')
})

it.each(['a', 'b'])('deletes an unselected profile and preserves the choice with saved profile %s', async id => {
  const draft = { repository: '', launch: 'terminal' as const, profile: { id, revision: 1 }, agentFullAccess: false }
  saveDraft('owner', draft)
  const archive = vi.spyOn(api, 'archiveEnvironmentProfile').mockResolvedValue(undefined)
  await open()
  await selected(id === 'a' ? 'Alpha' : 'beta')
  pick('Environment', 'beta')
  environmentAction('Edit profile Alpha')
  fireEvent.click(await screen.findByRole('button', { name: 'Delete this profile' }))
  fireEvent.click(await screen.findByRole('button', { name: 'Delete profile' }))
  await waitForFocusReturn()
  expect(archive).toHaveBeenCalledWith(expect.objectContaining({ id: 'a' }), expect.any(AbortSignal))
  await selected('beta')
  fireEvent.click(setting('Environment'))
  expect(names()).toEqual(['Default', 'beta', 'Zeta'])
  expect(loadDraft('owner')).toEqual({ ...draft, profile: { id: 'b', revision: 1 } })
})

it.each(['Alpha', 'beta'])('keeps %s selected when discarding a failed change on Alpha', async name => {
  const alpha = named('a', 'Alpha')
  const failed: EnvironmentProfile = { ...alpha, candidate: { state: 'failed', definition: { tools: [], services: [] } } }
  vi.mocked(api.environmentProfiles).mockResolvedValue({
    server_time: new Date().toISOString(), profiles: profiles.map(profile => profile.id === alpha.id ? failed : profile),
  })
  const discard = vi.spyOn(api, 'discardEnvironmentCandidate').mockResolvedValue({ profile: { ...alpha, revision: 2 } })
  const onCreate = vi.fn()
  await open(onCreate)
  await selected('Default')
  pick('Environment', name)
  environmentAction('Edit profile Alpha')
  fireEvent.click(await screen.findByRole('button', { name: 'Discard change' }))
  await waitForFocusReturn()
  expect(discard).toHaveBeenCalledWith(expect.objectContaining({ id: 'a', revision: 1 }))
  await selected(name)
  openAs('Shell only')
  fireEvent.click(screen.getByRole('button', { name: 'Create sandbox' }))
  expect(onCreate).toHaveBeenCalledTimes(1)
  expect(onCreate.mock.calls[0][0].draft.profile).toEqual(name === 'Alpha' ? { id: 'a', revision: 2 } : { id: 'b', revision: 1 })
})
