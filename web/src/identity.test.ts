import { afterEach, describe, expect, it, vi } from 'vitest'
import { newIdentity } from './identity'

describe('newIdentity', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('does not require randomUUID in plain HTTP browser contexts', () => {
    const getRandomValues = vi.fn((bytes: Uint8Array) => {
      bytes.forEach((_, index) => { bytes[index] = index })
      return bytes
    })
    vi.stubGlobal('crypto', { getRandomValues })

    expect(newIdentity()).toBe('00010203-0405-4607-8809-0a0b0c0d0e0f')
    expect(getRandomValues).toHaveBeenCalledOnce()
  })
})
