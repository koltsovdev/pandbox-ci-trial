const ESC = '\x1b';

export const VT_PROFILE = 'pandbox.vt.v1';
export const XTERM_PATCH_VERSION = '6.0.0+pandbox.6';

const BASE_ANSI = [
  '#2e3436', '#cc0000', '#4e9a06', '#c4a000', '#3465a4', '#75507b', '#06989a', '#d3d7cf',
  '#555753', '#ef2929', '#8ae234', '#fce94f', '#729fcf', '#ad7fa8', '#34e2e2', '#eeeeec',
];

function ansiDefaults() {
  const colors = [...BASE_ANSI];
  const levels = [0x00, 0x5f, 0x87, 0xaf, 0xd7, 0xff];
  for (let index = 0; index < 216; index++) {
    colors.push(rgbHex(levels[Math.floor(index / 36) % 6], levels[Math.floor(index / 6) % 6], levels[index % 6]));
  }
  for (let index = 0; index < 24; index++) {
    const channel = 8 + index * 10;
    colors.push(rgbHex(channel, channel, channel));
  }
  return colors;
}

function rgbHex(red, green, blue) {
  return `#${[red, green, blue].map(value => value.toString(16).padStart(2, '0')).join('')}`;
}

function rgbReport(color) {
  const hex = color.slice(1);
  return `rgb:${hex.slice(0, 2).repeat(2)}/${hex.slice(2, 4).repeat(2)}/${hex.slice(4, 6).repeat(2)}`;
}

export function defaultVTState() {
  return {
    profile: VT_PROFILE,
    foreground: '#ffffff',
    background: '#030303',
    cursor: '#ffffff',
    ansi: ansiDefaults(),
    focused: false,
    send_focus_mode: false,
  };
}

/**
 * Owns xterm parsing and every protocol-generated write to the PTY. Callers
 * serialize all methods through terminalQueue.
 */
export function createTerminalEngine({ Terminal, SerializeAddon, cols, rows, scrollback, writePTY, state = defaultVTState() }) {
  const terminal = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  const serializer = new SerializeAddon();
  terminal.loadAddon(serializer);
  const defaults = defaultVTState();
  const vt = {
    ...defaults,
    ...state,
    ansi: Array.isArray(state.ansi) && state.ansi.length === 256 ? [...state.ansi] : [...defaults.ansi],
  };

  if (typeof terminal.onColor !== 'function') throw new Error('patched headless xterm color API is required');
  if (typeof terminal.onRequestSendFocus !== 'function') throw new Error('patched headless xterm focus-request API is required');
  terminal.onData(data => writePTY(Buffer.from(data, 'utf8'), 'protocol'));
  terminal.onRequestSendFocus(() => {
    vt.send_focus_mode = terminal.modes.sendFocusMode;
    if (vt.send_focus_mode) writePTY(Buffer.from(`${ESC}[${vt.focused ? 'I' : 'O'}`, 'utf8'), 'focus');
  });
  terminal.onColor(requests => {
    for (const request of requests) {
      const key = request.index === 256 ? 'foreground' : request.index === 257 ? 'background' : request.index === 258 ? 'cursor' : null;
      if (request.type === 0) {
        const value = key ? vt[key] : vt.ansi[request.index];
        if (value) {
          const identifier = key ? String(request.index - 246) : `4;${request.index}`;
          writePTY(Buffer.from(`${ESC}]${identifier};${rgbReport(value)}${ESC}\\`, 'utf8'), 'protocol');
        }
      } else if (request.type === 1 && request.color) {
        const value = rgbHex(...request.color);
        if (key) vt[key] = value;
        else if (Number.isInteger(request.index) && request.index >= 0 && request.index < 256) vt.ansi[request.index] = value;
      } else if (request.type === 2) {
        if (key) vt[key] = defaults[key];
        else if (request.index === undefined) vt.ansi = [...defaults.ansi];
        else if (request.index >= 0 && request.index < 256) vt.ansi[request.index] = defaults.ansi[request.index];
      }
    }
  });

  return {
    terminal,
    serializer,
    writeOutput(data, callback) {
      terminal.write(data, () => {
        vt.send_focus_mode = terminal.modes.sendFocusMode;
        callback?.();
      });
    },
    writeUser(data) { writePTY(Buffer.from(data), 'user'); },
    resize(nextCols, nextRows) { terminal.resize(nextCols, nextRows); },
    isParserGround() {
      const parser = terminal?._core?._inputHandler?._parser;
      if (!parser || typeof parser.currentState !== 'number' || typeof parser.initialState !== 'number') {
        throw new Error('pinned xterm parser state is unavailable');
      }
      return parser.currentState === parser.initialState;
    },
    setFocus(focused) {
      const changed = vt.focused !== focused;
      vt.focused = focused;
      vt.send_focus_mode = terminal.modes.sendFocusMode;
      if (changed && vt.send_focus_mode) writePTY(Buffer.from(`${ESC}[${focused ? 'I' : 'O'}`, 'utf8'), 'focus');
    },
    capture(options) {
      vt.send_focus_mode = terminal.modes.sendFocusMode;
      return {
        data: Buffer.from(serializer.serialize(options)),
        cols: terminal.cols,
        rows: terminal.rows,
        vt_state: { ...vt, ansi: [...vt.ansi] },
      };
    },
    state() {
      vt.send_focus_mode = terminal.modes.sendFocusMode;
      return { ...vt, ansi: [...vt.ansi] };
    },
    dispose() { terminal.dispose(); },
  };
}
