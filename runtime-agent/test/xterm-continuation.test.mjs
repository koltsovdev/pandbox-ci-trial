import test from 'node:test';
import assert from 'node:assert/strict';
import headless from '@xterm/headless';
import { SerializeAddon } from '@xterm/addon-serialize';

const write = (terminal, data) => new Promise(resolve => terminal.write(data, resolve));

function screen(terminal) {
  const buffer = terminal.buffer.active;
  return {
    lines: Array.from({ length: buffer.length }, (_, row) => buffer.getLine(row).translateToString(true)),
    cursor: [buffer.cursorX, buffer.cursorY],
    modes: { ...terminal.modes },
  };
}

function exactState(terminal) {
  const buffer = terminal.buffer.active;
  return {
    cells: Array.from({ length: buffer.length }, (_, row) => {
      const line = buffer.getLine(row);
      return Array.from({ length: terminal.cols }, (_, column) => {
        const cell = line?.getCell(column);
        return cell ? {
          chars: cell.getChars(), width: cell.getWidth(),
          fgMode: cell.getFgColorMode(), fg: cell.getFgColor(),
          bgMode: cell.getBgColorMode(), bg: cell.getBgColor(),
          bold: !!cell.isBold(), dim: !!cell.isDim(), underline: !!cell.isUnderline(), inverse: !!cell.isInverse(),
          italic: !!cell.isItalic(), invisible: !!cell.isInvisible(), overline: !!cell.isOverline(),
          strikethrough: !!cell.isStrikethrough(), blink: !!cell.isBlink(),
        } : null;
      });
    }),
    cursor: [buffer.cursorX, buffer.cursorY, buffer.baseY, buffer.viewportY],
    modes: { ...terminal.modes },
  };
}

async function independentCapture(prefix, tail, { cols = 20, rows = 6, captures = 1 } = {}) {
  const baseline = new headless.Terminal({ cols, rows, allowProposedApi: true, scrollback: 100 });
  const captured = new headless.Terminal({ cols, rows, allowProposedApi: true, scrollback: 100 });
  const serializer = new SerializeAddon();
  captured.loadAddon(serializer);
  await write(baseline, prefix);
  await write(captured, prefix);
  let snapshot;
  for (let index = 0; index < captures; index++) snapshot = serializer.serialize({ scrollback: 100 });
  const published = Buffer.from(snapshot);
  const restored = new headless.Terminal({ cols, rows, allowProposedApi: true, scrollback: 100 });
  await write(restored, snapshot);
  await write(baseline, tail);
  await write(captured, tail);
  await write(restored, tail);
  assert.deepEqual(exactState(captured), exactState(baseline), 'capture changed the live terminal');
  assert.deepEqual(exactState(restored), exactState(baseline), 'restored terminal diverged');
  assert.equal(published.toString(), snapshot, 'published snapshot bytes changed after later output');
  return { baseline, captured, restored, snapshot };
}

async function continued(prefix, tail, configure = () => {}) {
  const authority = new headless.Terminal({ cols: 80, rows: 24, allowProposedApi: true, scrollback: 10_000 });
  const serializer = new SerializeAddon();
  authority.loadAddon(serializer);
  await configure(authority);
  await write(authority, prefix);
  const replica = new headless.Terminal({ cols: authority.cols, rows: authority.rows, allowProposedApi: true, scrollback: 10_000 });
  await write(replica, serializer.serialize({ scrollback: 10_000 }));
  await write(authority, tail);
  await write(replica, tail);
  return { authority, replica };
}

test('patched xterm continuation preserves saved cursor, attributes and charset', async t => {
  await t.test('saved cursor and attributes', async () => {
    const { authority, replica } = await continued('\x1b[1;31m\x1b[5;5H\x1b7\x1b[0m\x1b[H', '\x1b8Z');
    assert.deepEqual(screen(replica), screen(authority));
    const expected = authority.buffer.active.getLine(4).getCell(4);
    const actual = replica.buffer.active.getLine(4).getCell(4);
    assert.deepEqual(
      [actual.getChars(), actual.isBold(), actual.getFgColorMode(), actual.getFgColor()],
      [expected.getChars(), expected.isBold(), expected.getFgColorMode(), expected.getFgColor()],
    );
  });

  await t.test('saved DEC charset', async () => {
    const { authority, replica } = await continued('\x1b(0\x1b[5;5H\x1b7\x1b(B\x1b[H', '\x1b8q');
    assert.deepEqual(screen(replica), screen(authority));
    assert.equal(replica.buffer.active.getLine(4).translateToString(true), '    ─');
  });
});

test('patched xterm continuation preserves paired bold and dim intensity', async t => {
  const scenarios = [
    ['saved bold while current is dim', '\x1b[1m\x1b7\x1b[22;2m', '\x1b8Z'],
    ['saved dim while current is bold', '\x1b[2m\x1b7\x1b[22;1m', '\x1b8Z'],
    ['current dim survives a saved bold state', '\x1b[1m\x1b7\x1b[22;2m', 'Z'],
    ['current bold survives a saved dim state', '\x1b[2m\x1b7\x1b[22;1m', 'Z'],
    ['saved bold and dim restore together', '\x1b[1;2m\x1b7\x1b[22m', '\x1b8Z'],
  ];
  for (const [name, prefix, tail] of scenarios) await t.test(name, async () => {
    const terminals = await independentCapture(prefix, tail, { captures: 2 });
    for (const terminal of [terminals.baseline, terminals.captured, terminals.restored]) terminal.dispose();
  });
});

test('patched xterm continuation preserves margins, modes, buffers, unicode and resize', async t => {
  const scenarios = [
    ['scroll margins and origin mode', '\x1b[5;15r\x1b[?6h\x1b[3;4H\x1b7\x1b[1;1H', '\x1b8Z'],
    ['alternate buffer and insert mode', 'NORMAL\x1b[?1049hALT\x1b[4h\x1b[H', 'Z'],
    ['unicode cells', 'Привет 👩‍💻 e\u0301\r\n', '世界 🌍\r\n'],
  ];
  for (const [name, prefix, tail] of scenarios) await t.test(name, async () => {
    const { authority, replica } = await continued(prefix, tail);
    assert.deepEqual(screen(replica), screen(authority));
  });

  await t.test('resize before checkpoint', async () => {
    const { authority, replica } = await continued('after-resize\r\n', 'continued', async terminal => {
      await write(terminal, 'before-resize\r\n');
      terminal.resize(132, 40);
    });
    assert.equal(replica.cols, 132);
    assert.equal(replica.rows, 40);
    assert.deepEqual(screen(replica), screen(authority));
  });
});

test('patched xterm continuation preserves cursor edge states', async t => {
  await t.test('delayed line wrap', async () => {
    const { authority, replica } = await continued('X'.repeat(80), 'Z');
    assert.deepEqual(screen(replica), screen(authority));
  });

  await t.test('delayed wrap glyph is not translated twice by an active charset', async () => {
    const { authority, replica } = await continued(`${'X'.repeat(79)}q\x1b(0`, '\x1b(BZ');
    assert.deepEqual(screen(replica), screen(authority));
  });

  await t.test('saved cursor that scrolled above the viewport', async () => {
    const lines = Array.from({ length: 60 }, (_, index) => `line-${index}\r\n`).join('');
    const { authority, replica } = await continued(`\x1b[10;20H\x1b7\x1b[H${lines}`, '\x1b8Z');
    assert.deepEqual(screen(replica), screen(authority));
  });

  await t.test('saved cursor outside later origin margins', async () => {
    const { authority, replica } = await continued('\x1b[2;3H\x1b7\x1b[5;15r\x1b[?6h', '\x1b[?6l\x1b8Z');
    assert.deepEqual(screen(replica), screen(authority));
  });
});

test('capture is observationally pure at delayed wrap', async t => {
  const glyphs = [
    ['ASCII', `${'X'.repeat(19)}Z`],
    ['braille dot', `${'X'.repeat(19)}⠂`],
    ['wide glyph', `${'X'.repeat(18)}界`],
    ['combining glyph', `${'X'.repeat(19)}e\u0301`],
  ];
  const tails = [
    ['erase line', '\r\x1b[2KOK'],
    ['erase display', '\x1b[2J\x1b[HOK'],
    ['erase characters', '\rOK\x1b[10X'],
    ['insert and delete lines', '\r\nsecond\x1b[H\x1b[L\x1b[MOK'],
    ['scroll', '\r\n1\r\n2\r\n3\r\n4\r\n5\r\n6\x1b[SOK'],
  ];
  for (const [glyphName, prefix] of glyphs) {
    for (const [tailName, tail] of tails) await t.test(`${glyphName}: ${tailName}`, async () => {
      const terminals = await independentCapture(prefix, tail);
      for (const terminal of [terminals.baseline, terminals.captured, terminals.restored]) terminal.dispose();
    });
  }

  await t.test('repeated capture and resize preserve the same owner state', async () => {
    const terminals = await independentCapture(`${'X'.repeat(19)}Z`, '\r\x1b[2KOK\r\nNEXT', { captures: 3 });
    terminals.baseline.resize(32, 8);
    terminals.captured.resize(32, 8);
    terminals.restored.resize(32, 8);
    await Promise.all([
      write(terminals.baseline, '\x1b[2J\x1b[Hafter-resize'),
      write(terminals.captured, '\x1b[2J\x1b[Hafter-resize'),
      write(terminals.restored, '\x1b[2J\x1b[Hafter-resize'),
    ]);
    assert.deepEqual(exactState(terminals.captured), exactState(terminals.baseline));
    assert.deepEqual(exactState(terminals.restored), exactState(terminals.baseline));
    for (const terminal of [terminals.baseline, terminals.captured, terminals.restored]) terminal.dispose();
  });
});
