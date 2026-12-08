import type { Terminal } from '@xterm/xterm'

export type VTState = {
  profile: 'pandbox.vt.v1'
  foreground: string
  background: string
  cursor: string
  ansi: string[]
  focused: boolean
  send_focus_mode: boolean
}

export function encodeUserData(event: { data: string; encoding: 'utf8' | 'binary' }): Uint8Array {
  if (event.encoding === 'utf8') return new TextEncoder().encode(event.data)
  return Uint8Array.from(event.data, character => character.charCodeAt(0) & 0xff)
}

export function subscribeUserInput(terminal: Terminal, listener: (data: Uint8Array) => void) {
  if (typeof terminal.onUserData !== 'function') throw new Error('Patched xterm onUserData API is required')
  return terminal.onUserData(event => listener(encodeUserData(event)))
}

function validVTState(state: VTState): boolean {
  return state.profile === 'pandbox.vt.v1' && Array.isArray(state.ansi) && state.ansi.length === 256
}

function theme(state: VTState) {
  const ansi = state.ansi
  return {
    foreground: state.foreground,
    background: state.background,
    cursor: state.cursor,
    black: ansi[0], red: ansi[1], green: ansi[2], yellow: ansi[3],
    blue: ansi[4], magenta: ansi[5], cyan: ansi[6], white: ansi[7],
    brightBlack: ansi[8], brightRed: ansi[9], brightGreen: ansi[10], brightYellow: ansi[11],
    brightBlue: ansi[12], brightMagenta: ansi[13], brightCyan: ansi[14], brightWhite: ansi[15],
    extendedAnsi: ansi.slice(16),
  }
}

function colorRestoreSequence(state: VTState): string {
  const set = (identifier: string | number, color: string) => `\x1b]${identifier};${color}\x1b\\`
  return state.ansi.map((color, index) => set(`4;${index}`, color)).join('') +
    set(10, state.foreground) + set(11, state.background) + set(12, state.cursor)
}

function explicitColorSlots(state: VTState, defaults: VTState) {
  const slots = state.ansi.flatMap((color, index) =>
    color.toLowerCase() === defaults.ansi[index].toLowerCase() ? [] : [index]);
  const special = ["foreground", "background", "cursor"] as const;
  special.forEach((key, index) => {
    if (state[key].toLowerCase() !== defaults[key].toLowerCase()) slots.push(256 + index);
  });
  return slots;
}

/**
 * Restores mutable server-owned colors without redefining their reset values.
 * Defaults are installed once as xterm's immutable theme; the current palette
 * then travels through xterm's own OSC parser just like uninterrupted output.
 */
export function applyVTState(terminal: Terminal, state: VTState, defaults: VTState, done?: () => void): void {
  if (!validVTState(state) || !validVTState(defaults)) {
    throw new Error('Unsupported terminal VT state')
  }
  terminal.options.theme = theme(defaults)
  terminal.reset()
  terminal.write(colorRestoreSequence(state), () => {
    // v1 snapshots contain RGB only. A value equal to its default is treated
    // as a default on restore. Live OSC SET and RESET retain their identity.
    terminal.setExplicitVTColors(explicitColorSlots(state, defaults));
    done?.();
  })
}

export function supportedSnapshot(format: string | undefined): format is 'pandbox.xterm.snapshot.v3' {
  return format === 'pandbox.xterm.snapshot.v3'
}
