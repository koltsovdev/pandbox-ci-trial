import { describe, expect, it } from 'vitest'
import { terminalOptions } from './Terminal'

describe('terminalOptions', () => {
  it('normalizes bare newlines in buffered command output', () => {
    const options = terminalOptions(true)
    expect(options.convertEol).toBe(true)
    expect(options.cursorBlink).toBe(false)
  })

  it('preserves PTY control semantics for interactive terminals', () => {
    const options = terminalOptions(false)
    expect(options.convertEol).toBe(false)
    expect(options.cursorBlink).toBe(true)
  })
})
