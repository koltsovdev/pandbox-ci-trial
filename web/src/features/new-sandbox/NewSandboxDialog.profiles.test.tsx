// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { api, type APIConnection, type EnvironmentProfile } from '../../api'
import { invalidateIdentity, setAccessPhase } from '../auth/authContext'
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

const open = async () => {
  render(<MantineProvider><NewSandboxDialog ownerID="owner" opened integrations={{ gitlab: false, codex_connection: { can_launch: false, state: 'not_connected' } }} onCreate={vi.fn()} onCancel={vi.fn()} /></MantineProvider>)
  return within(await screen.findByTestId('environment-profiles'))
}
const cards = (picker: Awaited<ReturnType<typeof open>>) => picker.getAllByRole('radio').map(card => card.getAttribute('aria-label'))

it('puts Default first with the System mark in both picker views', async () => {
  const picker = await open()
  await waitFor(() => expect(cards(picker)).toEqual(['Default', 'Alpha']))
  expect(within(picker.getByRole('radio', { name: 'Default' })).getByText('System')).toBeInTheDocument()
  expect(picker.getByRole('radio', { name: 'Default' })).toHaveAccessibleDescription('System')
  expect(picker.getByRole('radio', { name: 'Alpha' })).not.toHaveAccessibleDescription()
  expect(within(picker.getByRole('radio', { name: 'Alpha' })).queryByText('System')).not.toBeInTheDocument()
  fireEvent.click(picker.getByRole('button', { name: 'All profiles (4)' }))
  expect(cards(picker)).toEqual(['Default', 'Alpha', 'beta', 'Zeta'])
  fireEvent.click(picker.getByRole('button', { name: 'Show fewer' }))
  expect(cards(picker)).toEqual(['Default', 'Alpha'])
})

it('opens Default from the picker as the system profile view', async () => {
  const picker = await open()
  await waitFor(() => expect(picker.getByRole('radio', { name: 'Default' })).toBeChecked())
  fireEvent.click(picker.getByRole('button', { name: 'Edit' }))
  const dialog = await screen.findByRole('dialog', { name: 'Default' })
  expect(within(dialog).getByRole('list', { name: 'Default components' })).toHaveTextContent('Codex')
  expect(within(dialog).getByRole('button', { name: 'Create a profile based on Default' })).toBeEnabled()
  expect(within(dialog).queryByRole('textbox', { name: 'Profile name' })).not.toBeInTheDocument()
  expect(await within(dialog).findByRole('checkbox', { name: 'Private API' })).toBeEnabled()
  expect(within(dialog).queryByRole('button', { name: 'Delete this profile' })).not.toBeInTheDocument()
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
