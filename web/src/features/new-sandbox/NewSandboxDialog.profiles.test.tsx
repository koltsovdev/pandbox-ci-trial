// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type APIConnection, type EnvironmentProfile } from '../../api'
import { invalidateIdentity, setAccessPhase } from '../auth/authContext'
import { loadDraft, saveDraft } from './preferences'
import { NewSandboxDialog } from './NewSandboxDialog'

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
afterEach(() => { cleanup(); localStorage.clear(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

const open = async (onCreate = vi.fn()) => {
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: { can_launch: false, state: 'not_connected' } }} onCreate={onCreate} onCancel={vi.fn()} /></MantineProvider>)
  return within(await screen.findByTestId('environment-profiles'))
}
const cards = (picker: Awaited<ReturnType<typeof open>>) => picker.getAllByRole('radio').map(card => card.getAttribute('aria-label'))
// Focus returns after the editor's exit transition.
const waitForFocusReturn = (button: HTMLElement) => waitFor(() => expect(button).toHaveFocus(), { timeout: 3000 })

it('puts Default first with the System mark in both picker views', async () => {
  const picker = await open()
  await waitFor(() => expect(cards(picker)).toEqual(['Default', 'Alpha']))
  expect(picker.getByText('System')).toBeVisible()
  expect(picker.queryByRole('button', { name: /^(Details|Edit)$/ })).not.toBeInTheDocument()
  expect(picker.queryByRole('list', { name: 'Environment components', hidden: true })).not.toBeInTheDocument()
  expect(picker.getByRole('radio', { name: 'Default' })).toHaveAccessibleDescription('System')
  expect(picker.getByRole('radio', { name: 'Alpha' })).not.toHaveAccessibleDescription()
  for (const name of cards(picker)) {
    const pencil = picker.getByRole('button', { name: `Edit profile ${name}` })
    expect(pencil).toBeVisible()
    expect(pencil.parentElement?.closest('button, [role="radio"]')).toBeNull()
  }
  fireEvent.click(picker.getByRole('button', { name: 'All profiles (4)' }))
  expect(cards(picker)).toEqual(['Default', 'Alpha', 'beta', 'Zeta'])
  fireEvent.click(picker.getByRole('button', { name: 'Show fewer' }))
  expect(cards(picker)).toEqual(['Default', 'Alpha'])
})

it('opens Default from the picker as the system profile view', async () => {
  const picker = await open()
  await waitFor(() => expect(picker.getByRole('radio', { name: 'Default' })).toBeChecked())
  const selected = picker.getByRole('radio', { name: 'Alpha' })
  fireEvent.click(selected)
  const pencil = picker.getByRole('button', { name: 'Edit profile Default' })
  fireEvent.click(pencil)
  const dialog = await screen.findByRole('dialog', { name: 'Default' })
  expect(within(dialog).getByRole('list', { name: 'Default components' })).toHaveTextContent('Codex')
  expect(within(dialog).getByRole('button', { name: 'Create a profile based on Default' })).toBeEnabled()
  expect(within(dialog).queryByRole('textbox', { name: 'Profile name' })).not.toBeInTheDocument()
  expect(await within(dialog).findByRole('checkbox', { name: 'Private API' })).toBeEnabled()
  expect(within(dialog).queryByRole('button', { name: 'Delete this profile' })).not.toBeInTheDocument()
  fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
  await waitForFocusReturn(pencil)
  expect(selected).toBeChecked()
})

it('creates a profile with API connections from New sandbox and selects it', async () => {
  const created = { ...named('backend', 'Backend'), status: 'preparing' as const }
  const create = vi.spyOn(api, 'createEnvironmentProfile').mockResolvedValue({ profile: created })
  const assign = vi.spyOn(api, 'assignAPIConnections').mockResolvedValue({ profile: { ...created, api_connection_ids: [connection.id], api_connections_revision: 1 } })
  const picker = await open()
  await waitFor(() => expect(picker.getByRole('radio', { name: 'Default' })).toBeChecked())
  fireEvent.click(picker.getByRole('button', { name: '+ Create profile' }))
  const dialog = await screen.findByRole('dialog', { name: 'Create profile' })
  fireEvent.change(within(dialog).getByRole('textbox', { name: 'Profile name' }), { target: { value: 'Backend' } })
  const connections = within(dialog).getByRole('region', { name: 'Backend: API connections' })
  fireEvent.click(await within(connections).findByRole('checkbox', { name: 'Private API' }))
  fireEvent.click(within(dialog).getByRole('button', { name: 'Save and prepare' }))
  await waitFor(() => expect(assign).toHaveBeenCalledWith('backend', 0, [connection.id]))
  expect(create).toHaveBeenCalledTimes(1)
  await waitFor(() => expect(picker.getByRole('radio', { name: 'Backend' })).toBeChecked())
})

it('opens the filtered profile without selecting it, then selects it on save', async () => {
  const picker = await open()
  fireEvent.click(await picker.findByRole('button', { name: 'All profiles (4)' }))
  const search = picker.getByRole('searchbox', { name: 'Search profiles' })
  fireEvent.change(search, { target: { value: 'zeta' } })
  const pencil = picker.getByRole('button', { name: 'Edit profile Zeta' })
  fireEvent.click(pencil)
  const dialog = await screen.findByRole('dialog', { name: 'Edit profile' })
  expect(within(dialog).getByRole('textbox', { name: 'Profile name' })).toHaveValue('Zeta')
  fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
  await waitForFocusReturn(pencil)
  expect(search).toHaveValue('zeta')
  expect(picker.getByRole('radio', { name: 'Zeta' })).not.toBeChecked()
  fireEvent.click(pencil)
  fireEvent.click(await screen.findByRole('button', { name: 'Save changes' }))
  await waitForFocusReturn(pencil)
  expect(picker.getByRole('radio', { name: 'Zeta' })).toBeChecked()
})

it.each(['a', 'b'])('deletes an unselected profile and preserves the choice with saved profile %s', async id => {
  const draft = { repository: '', launch: 'terminal' as const, profile: { id, revision: 1 }, agentFullAccess: false }
  saveDraft('owner', draft)
  const archive = vi.spyOn(api, 'archiveEnvironmentProfile').mockResolvedValue(undefined)
  const picker = await open()
  await waitFor(() => expect(picker.getByRole('radio', { name: id === 'a' ? 'Alpha' : 'beta' })).toBeChecked())
  fireEvent.click(picker.getByRole('button', { name: 'All profiles (4)' }))
  fireEvent.click(picker.getByRole('radio', { name: 'beta' }))
  const createProfile = picker.getByRole('button', { name: '+ Create profile' })
  fireEvent.click(picker.getByRole('button', { name: 'Edit profile Alpha' }))
  fireEvent.click(await screen.findByRole('button', { name: 'Delete this profile' }))
  fireEvent.click(await screen.findByRole('button', { name: 'Delete profile' }))
  await waitForFocusReturn(createProfile)
  expect(archive).toHaveBeenCalledWith(expect.objectContaining({ id: 'a' }), expect.any(AbortSignal))
  expect(picker.queryByRole('radio', { name: 'Alpha' })).not.toBeInTheDocument()
  expect(picker.getByRole('radio', { name: 'beta' })).toBeChecked()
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
  const picker = await open(onCreate)
  fireEvent.click(await picker.findByRole('button', { name: 'All profiles (4)' }))
  fireEvent.click(picker.getByRole('radio', { name }))
  const pencil = picker.getByRole('button', { name: 'Edit profile Alpha' })
  fireEvent.click(pencil)
  fireEvent.click(await screen.findByRole('button', { name: 'Discard change' }))
  await waitForFocusReturn(pencil)
  expect(discard).toHaveBeenCalledWith(expect.objectContaining({ id: 'a', revision: 1 }))
  expect(picker.getByRole('radio', { name })).toBeChecked()
  fireEvent.click(screen.getByRole('radio', { name: 'Terminal' }))
  fireEvent.click(screen.getByRole('button', { name: 'Create sandbox' }))
  expect(onCreate).toHaveBeenCalledTimes(1)
  expect(onCreate.mock.calls[0][0].draft.profile).toEqual(name === 'Alpha' ? { id: 'a', revision: 2 } : { id: 'b', revision: 1 })
})
