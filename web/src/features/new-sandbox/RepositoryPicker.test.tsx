// @vitest-environment jsdom
import '@testing-library/jest-dom/vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { StrictMode, useState } from 'react'
import { MantineProvider } from '@mantine/core'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, APIError, type Repository } from '../../api'
import { RepositoryPicker } from './RepositoryPicker'

const repository = (id: number | string, path = `group/repository-${id}`, source: Repository['source'] = 'gitlab'): Repository => ({ id: String(id), source, name: path.split('/').at(-1)!, path_with_namespace: path, default_branch: 'main' })
const deferred = <T,>() => { let resolve!: (value: T) => void; let reject!: (reason?: unknown) => void; const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no }); return { promise, resolve, reject } }

function picker(props: Partial<Parameters<typeof RepositoryPicker>[0]> = {}) {
  const defaults = { value: '', recentIDs: [], enabled: true, opened: true, onChange: vi.fn(), onValidityChange: vi.fn() }
  return <MantineProvider><RepositoryPicker {...defaults} {...props} /></MantineProvider>
}

describe('RepositoryPicker request lifecycle', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    vi.spyOn(api, 'repository').mockResolvedValue({ repository: repository(1) })
  })
  afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

  it('loads only while open, makes one initial attempt, and finishes a local timeout', async () => {
    const pending = deferred<{ repositories: Repository[]; next_page: number | null }>()
    const list = vi.spyOn(api, 'repositories').mockReturnValue(pending.promise)
    const view = render(picker({ opened: false }))
    await vi.advanceTimersByTimeAsync(20_000)
    expect(list).not.toHaveBeenCalled()
    view.rerender(picker({ opened: true }))
    await vi.advanceTimersByTimeAsync(150)
    expect(list).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(20_000)
    expect(list).toHaveBeenCalledTimes(1)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    expect(screen.getByText('Repository list could not be loaded. Search by name or retry.')).toBeInTheDocument()
  })

  it('invalidates an unfiltered response as soon as a new query is typed', async () => {
    const initial = deferred<{ repositories: Repository[]; next_page: number | null }>()
    const search = deferred<{ repositories: Repository[]; next_page: number | null }>()
    const list = vi.spyOn(api, 'repositories').mockImplementation(query => query ? search.promise : initial.promise)
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    const input = screen.getByLabelText('Search repositories')
    expect([input.getAttribute('spellcheck'), input.getAttribute('autocorrect'), input.getAttribute('autocapitalize')]).toEqual(['false', 'off', 'none'])
    fireEvent.change(input, { target: { value: 'needle' } })
    initial.resolve({ repositories: [repository(1, 'stale/project')], next_page: null })
    await vi.advanceTimersByTimeAsync(150)
    expect(list).toHaveBeenCalledTimes(2)
    search.resolve({ repositories: [repository(2, 'needle/project')], next_page: null })
    await vi.runAllTimersAsync()
    expect(screen.getByText('needle/project')).toBeInTheDocument()
    expect(screen.queryByText('stale/project')).not.toBeInTheDocument()
  })

  it('keeps a selected repository across later search failure', async () => {
    vi.spyOn(api, 'repositories').mockImplementation(async query => {
      if (query === 'broken') throw new Error('unavailable')
      return { repositories: [repository(7, 'team/selected')], next_page: null }
    })
    const onChange = vi.fn()
    const view = render(picker({ onChange }))
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.click(screen.getByText('team/selected'))
    expect(onChange).toHaveBeenCalledWith('7', expect.objectContaining({ id: '7' }))
    view.rerender(picker({ value: '7', onChange }))
    fireEvent.click(screen.getByRole('button', { name: 'Change' }))
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: 'broken' } })
    await vi.advanceTimersByTimeAsync(150)
    await vi.runAllTimersAsync()
    expect(screen.getAllByText('team/selected').length).toBeGreaterThan(0)
    expect(screen.getByText('Repository list could not be loaded. Search by name or retry.')).toBeInTheDocument()
  })

  it('deduplicates draft and recent lookups and limits concurrency to three', async () => {
    let active = 0; let peak = 0
    const gates = new Map<string, ReturnType<typeof deferred<{ repository: Repository }>>>()
    const lookup = vi.spyOn(api, 'repository').mockImplementation(id => {
      active++; peak = Math.max(peak, active)
      const gate = deferred<{ repository: Repository }>(); gates.set(id, gate)
      return gate.promise.finally(() => { active-- })
    })
    render(picker({ value: '9', recentIDs: ['9', '1', '2', '3', '4'] }))
    await vi.advanceTimersByTimeAsync(0)
    expect(lookup.mock.calls.map(call => call[0])).toEqual(['9', '1', '2'])
    gates.get('9')!.resolve({ repository: repository(9, 'draft/repository') })
    gates.get('1')!.resolve({ repository: repository(1) })
    gates.get('2')!.resolve({ repository: repository(2) })
    await vi.advanceTimersByTimeAsync(0)
    expect(lookup).toHaveBeenCalledTimes(5)
    gates.get('3')!.resolve({ repository: repository(3) }); gates.get('4')!.resolve({ repository: repository(4) })
    await vi.advanceTimersByTimeAsync(0)
    expect(peak).toBe(3)
    expect(screen.getAllByText('draft/repository').length).toBeGreaterThan(0)
  })

  it('keeps successful recent lookups when another lookup times out without honoring abort', async () => {
    vi.spyOn(api, 'repository').mockImplementation(id => {
      if (id === '1') return new Promise(() => {})
      if (id === '3') return Promise.reject(new Error('not available'))
      return Promise.resolve({ repository: repository(Number(id)) })
    })
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    render(picker({ recentIDs: ['1', '2', '3', '4'] }))
    await vi.advanceTimersByTimeAsync(5_000)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    expect(screen.getByText('group/repository-2')).toBeInTheDocument()
    expect(screen.getByText('group/repository-4')).toBeInTheDocument()
    expect(screen.queryByText('group/repository-3')).not.toBeInTheDocument()
  })

  it('deduplicates pages and retries only the failed next page', async () => {
    let pageTwoAttempts = 0
    const list = vi.spyOn(api, 'repositories').mockImplementation(async (_query, page) => {
      if (page === 1) return { repositories: [repository(1)], next_page: 2 }
      pageTwoAttempts++
      if (pageTwoAttempts === 1) throw new Error('page failed')
      return { repositories: [repository(1), repository(2)], next_page: null }
    })
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    fireEvent.click(screen.getByRole('button', { name: 'Load more', hidden: true }))
    fireEvent.click(screen.getByRole('button', { name: 'Load more', hidden: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(list.mock.calls.filter(call => call[1] === 2)).toHaveLength(1)
    expect(screen.getByText('group/repository-1')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Retry', hidden: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(list.mock.calls.filter(call => call[1] === 2)).toHaveLength(2)
    expect(screen.getAllByRole('option', { hidden: true }).filter(option => option.getAttribute('value') === '1')).toHaveLength(1)
    expect(screen.getByText('group/repository-2')).toBeInTheDocument()
  })

  it('offers Retry for a transient selected lookup failure and treats 404 as unavailable', async () => {
    const lookup = vi.spyOn(api, 'repository')
      .mockRejectedValueOnce(new Error('temporary'))
      .mockRejectedValueOnce(new APIError({ status: 404, code: 'not_found', body: {}, message: 'Not found' }))
    const onValidityChange = vi.fn()
    render(picker({ value: '77', onValidityChange }))
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.click(screen.getByRole('button', { name: 'Retry lookup' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(lookup).toHaveBeenCalledTimes(2)
    expect(screen.queryByRole('button', { name: 'Retry lookup' })).not.toBeInTheDocument()
    expect(screen.getByText('Repository 77 is unavailable')).toBeInTheDocument()
    expect(onValidityChange).toHaveBeenLastCalledWith(false)
  })

  it('does not let an old selected lookup overwrite a newer choice or its validity', async () => {
    const old = deferred<{ repository: Repository }>()
    vi.spyOn(api, 'repository').mockImplementation(id => id === '9' ? old.promise : Promise.resolve({ repository: repository(Number(id)) }))
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [repository(2, 'team/new-choice')], next_page: null })
    const validity = vi.fn()
    function Controlled() {
      const [value, setValue] = useState('9')
      return picker({ value, onChange: setValue, onValidityChange: validity })
    }
    render(<Controlled />)
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    fireEvent.click(screen.getByText('team/new-choice'))
    old.resolve({ repository: repository(9, 'team/old-choice') })
    await vi.advanceTimersByTimeAsync(5_000)
    expect(screen.getAllByText('team/new-choice').length).toBeGreaterThan(0)
    expect(screen.queryByText('team/old-choice')).not.toBeInTheDocument()
    expect(validity).toHaveBeenLastCalledWith(true)
  })

  it('aborts the active list and retried lookup when unmounted', async () => {
    let listSignal: AbortSignal | undefined
    let retrySignal: AbortSignal | undefined
    vi.spyOn(api, 'repositories').mockImplementation((_query, _page, _size, signal) => { listSignal = signal; return new Promise(() => {}) })
    vi.spyOn(api, 'repository')
      .mockRejectedValueOnce(new Error('temporary'))
      .mockImplementationOnce((_id, signal) => { retrySignal = signal; return new Promise(() => {}) })
    const view = render(picker({ value: '77' }))
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.click(screen.getByRole('button', { name: 'Retry lookup' }))
    view.unmount()
    expect(listSignal?.aborted).toBe(true)
    expect(retrySignal?.aborted).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('ignores a retried lookup after choosing No repository', async () => {
    const retry = deferred<{ repository: Repository }>()
    vi.spyOn(api, 'repository').mockRejectedValueOnce(new Error('temporary')).mockReturnValueOnce(retry.promise)
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    const validity = vi.fn()
    function Controlled() {
      const [value, setValue] = useState('77')
      return picker({ value, onChange: setValue, onValidityChange: validity })
    }
    render(<Controlled />)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.click(screen.getByRole('button', { name: 'Retry lookup' }))
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    fireEvent.click(screen.getByText('No repository', { selector: '[role="option"]' }))
    retry.resolve({ repository: repository(77, 'team/old-retry') })
    await vi.advanceTimersByTimeAsync(5_000)
    expect(screen.queryByText('team/old-retry')).not.toBeInTheDocument()
    expect(screen.queryByText('Selected')).not.toBeInTheDocument()
    expect(validity).toHaveBeenLastCalledWith(true)
  })

  it('restores the failed initial result without repeating the empty query', async () => {
    const list = vi.spyOn(api, 'repositories').mockImplementation(async query => {
      if (!query) throw new Error('catalog unavailable')
      return { repositories: [repository(2, 'team/search-result')], next_page: null }
    })
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: 'team' } })
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    expect(screen.getByText('team/search-result')).toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: '' } })
    await vi.advanceTimersByTimeAsync(1_000)
    expect(list.mock.calls.filter(call => call[0] === '')).toHaveLength(1)
    expect(screen.getByText('Repository list could not be loaded. Search by name or retry.')).toBeInTheDocument()
  })

  it('does not search again after choosing a displayed result', async () => {
    const list = vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [repository(2, 'team/chosen')], next_page: null })
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    fireEvent.click(screen.getByText('team/chosen'))
    await vi.advanceTimersByTimeAsync(1_000)
    expect(list).toHaveBeenCalledTimes(1)
  })

  it('keeps a repository selected from Recent valid without looking it up again', async () => {
    const lookup = vi.spyOn(api, 'repository')
      .mockResolvedValueOnce({ repository: repository(2, 'team/recent-choice') })
      .mockRejectedValue(new Error('must not be called again'))
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    const validity = vi.fn()
    function Controlled() {
      const [value, setValue] = useState('')
      return picker({ value, recentIDs: ['2'], onChange: setValue, onValidityChange: validity })
    }
    render(<Controlled />)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    fireEvent.click(screen.getByText('team/recent-choice'))
    await vi.advanceTimersByTimeAsync(5_000)
    expect(lookup).toHaveBeenCalledTimes(1)
    expect(validity).toHaveBeenLastCalledWith(true)
    expect(screen.getAllByText('team/recent-choice').length).toBeGreaterThan(0)
  })

  it('offers Retry when the initial request is interrupted by search', async () => {
    const initial = deferred<{ repositories: Repository[]; next_page: number | null }>()
    vi.spyOn(api, 'repositories').mockImplementation(query => query ? Promise.resolve({ repositories: [], next_page: null }) : initial.promise)
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: 'team' } })
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: '' } })
    await vi.advanceTimersByTimeAsync(0)
    expect(screen.getByText('Repository list could not be loaded. Search by name or retry.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Retry', hidden: true })).toBeInTheDocument()
  })

  it('starts the initial request after clearing search typed before its debounce', async () => {
    const list = vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [], next_page: null })
    render(picker())
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: 'team' } })
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: '' } })
    await vi.advanceTimersByTimeAsync(150)
    expect(list.mock.calls.filter(call => call[0] === 'team')).toHaveLength(1)
    expect(list.mock.calls.filter(call => call[0] === '')).toHaveLength(1)
  })

  it('restarts its lifecycle during StrictMode effect replay', async () => {
    const list = vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [repository(4, 'team/strict-mode')], next_page: null })
    render(<StrictMode>{picker()}</StrictMode>)
    await vi.advanceTimersByTimeAsync(150)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    expect(list).toHaveBeenCalledTimes(1)
    expect(screen.getByText('team/strict-mode')).toBeInTheDocument()
  })

  it('keeps V1 order, shows each source as an icon and states incomplete sources', async () => {
    // V1 merged these by activity; a path match is not moved to the front.
    vi.spyOn(api, 'repositories').mockResolvedValue({ repositories: [repository('github:9', 'octo/x-alpha', 'github'), repository(9, 'alpha/project')], next_page: null, incomplete_sources: ['github'] })
    render(picker())
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.change(screen.getByLabelText('Search repositories'), { target: { value: 'alpha' } })
    await vi.advanceTimersByTimeAsync(150)
    fireEvent.focus(screen.getByLabelText('Search repositories'))
    await vi.advanceTimersByTimeAsync(0)
    const github = screen.getByText('octo/x-alpha'), gitlab = screen.getByText('alpha/project')
    expect(github.compareDocumentPosition(gitlab) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    // The option's name stays the path; the source is its description and icon.
    expect(screen.getByRole('option', { name: 'octo/x-alpha', hidden: true })).toHaveAttribute('aria-description', 'GitHub')
    expect(screen.getByRole('option', { name: 'alpha/project', hidden: true })).toHaveAttribute('aria-description', 'GitLab')
    expect(github.closest('[role="option"]')?.querySelector('.repository-source[data-source="github"]')).not.toBeNull()
    expect(gitlab.closest('[role="option"]')?.querySelector('.repository-source[data-source="gitlab"]')).not.toBeNull()
    expect(screen.getByText('GitHub repository results may be incomplete.')).toBeInTheDocument()
  })
})
