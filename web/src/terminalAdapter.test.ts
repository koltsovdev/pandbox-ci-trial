import { describe, expect, it } from 'vitest'
import { Terminal } from '@xterm/xterm'
import { applyVTState, encodeUserData, subscribeUserInput, type VTState } from './terminalAdapter'

describe('terminal protocol adapter', () => {
  it('never turns parser replies into user input', async () => {
    const terminal = new Terminal({ allowProposedApi: true })
    const sent: Uint8Array[] = []
    const subscription = subscribeUserInput(terminal, data => sent.push(data))
    await new Promise<void>(resolve => terminal.write('\x1b[6n\x1b[c\x1b]11;?\x1b\\', resolve))
    expect(sent).toEqual([])
    terminal.input('typed \x1b[1;1R')
    expect(new TextDecoder().decode(sent[0])).toBe('typed \x1b[1;1R')
    subscription.dispose()
    terminal.dispose()
  })

  it('preserves binary user bytes', () => {
    expect([...encodeUserData({ data: '\x00\x80\xff', encoding: 'binary' })]).toEqual([0, 128, 255])
  })

  it('keeps immutable palette defaults across restored set/query/reset operations', async () => {
    const terminal = new Terminal()
    const defaults: VTState = { profile: 'pandbox.vt.v1', foreground: '#ffffff', background: '#030303', cursor: '#ffffff', ansi: Array.from({ length: 256 }, (_, index) => `#${index.toString(16).padStart(6, '0')}`), focused: false, send_focus_mode: false }
    const current = { ...defaults, foreground: '#112233', background: '#223344', cursor: '#334455', ansi: [...defaults.ansi] }
    current.ansi[4] = '#445566'
    current.ansi[42] = '#556677'
    const operations: Array<Array<{ type: number; index?: number; color?: [number, number, number] }>> = []
    terminal.onColor(requests => operations.push(requests))
    await new Promise<void>(resolve => applyVTState(terminal, current, defaults, resolve))
    expect(terminal.options.theme!.blue).toBe(defaults.ansi[4])
    expect(terminal.options.theme!.extendedAnsi?.[26]).toBe(defaults.ansi[42])
    expect(operations.flat()).toEqual(expect.arrayContaining([
      expect.objectContaining({ type: 1, index: 4, color: [0x44, 0x55, 0x66] }),
      expect.objectContaining({ type: 1, index: 42, color: [0x55, 0x66, 0x77] }),
      expect.objectContaining({ type: 1, index: 256, color: [0x11, 0x22, 0x33] }),
      expect.objectContaining({ type: 1, index: 257, color: [0x22, 0x33, 0x44] }),
      expect.objectContaining({ type: 1, index: 258, color: [0x33, 0x44, 0x55] }),
    ]))
    operations.length = 0
    await new Promise<void>(resolve => terminal.write('\x1b]104;4;42\x1b\\\x1b]110\x1b\\\x1b]111\x1b\\\x1b]112\x1b\\', resolve))
    expect(operations.flat()).toEqual(expect.arrayContaining([
      expect.objectContaining({ type: 2, index: 4 }),
      expect.objectContaining({ type: 2, index: 42 }),
      expect.objectContaining({ type: 2, index: 256 }),
      expect.objectContaining({ type: 2, index: 257 }),
      expect.objectContaining({ type: 2, index: 258 }),
    ]))
    terminal.dispose()
  })
})
