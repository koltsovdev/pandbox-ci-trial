import assert from 'node:assert/strict';
import test from 'node:test';
import headless from '@xterm/headless';
import { SerializeAddon } from '@xterm/addon-serialize';
import { createTerminalEngine, defaultVTState, VT_PROFILE } from '../src/terminal-engine.mjs';

const write = (engine, data) => new Promise(resolve => engine.writeOutput(Buffer.from(data), resolve));

test('headless owner answers color and cursor queries in protocol order', async () => {
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: data => replies.push(Buffer.from(data)),
  });
  await write(engine, '\x1b]11;?\x1b\\\x1b[6n');
  assert.equal(Buffer.concat(replies).toString(), '\x1b]11;rgb:0303/0303/0303\x1b\\\x1b[1;1R');
  engine.dispose();
});

test('fragmented control sequences and UTF-8 preserve parser state and reply order', async () => {
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: data => replies.push(Buffer.from(data)),
  });
  for (const chunk of [Buffer.from('\x1b]11;?'), Buffer.from('\x1b'), Buffer.from('\\\x1b['), Buffer.from('6'), Buffer.from('n')]) {
    await write(engine, chunk);
  }
  const unicode = Buffer.from('Ж');
  await write(engine, unicode.subarray(0, 1));
  await write(engine, unicode.subarray(1));
  assert.equal(Buffer.concat(replies).toString(), '\x1b]11;rgb:0303/0303/0303\x1b\\\x1b[1;1R');
  assert.match(engine.capture({ scrollback: 100 }).data.toString(), /Ж/);
  engine.dispose();
});

test('palette set query reset and focus are server-owned', async () => {
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: (data, origin) => replies.push({ data: Buffer.from(data), origin }),
  });
  await write(engine, '\x1b]11;#123456\x1b\\\x1b]11;?\x1b\\\x1b[?1004h');
  engine.setFocus(true);
  await write(engine, '\x1b]111\x1b\\\x1b]11;?\x1b\\');
  assert.deepEqual(replies.map(reply => [reply.origin, reply.data.toString()]), [
    ['protocol', '\x1b]11;rgb:1212/3434/5656\x1b\\'],
    ['focus', '\x1b[O'],
    ['focus', '\x1b[I'],
    ['protocol', '\x1b]11;rgb:0303/0303/0303\x1b\\'],
  ]);
  const snapshot = engine.capture({ scrollback: 100 });
  assert.equal(snapshot.vt_state.profile, VT_PROFILE);
  assert.equal(snapshot.vt_state.background, defaultVTState().background);
  assert.equal(snapshot.vt_state.focused, true);
  engine.dispose();
});

test('focus reporting answers at parser enable time and preserves fragmented event order', async () => {
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: (data, origin) => replies.push([origin, Buffer.from(data).toString()]),
  });
  engine.setFocus(true);
  await write(engine, '\x1b[?10');
  assert.deepEqual(replies, []);
  await write(engine, '04h\x1b[?1004l\x1b[?1004h');
  assert.deepEqual(replies, [['focus', '\x1b[I'], ['focus', '\x1b[I']]);
  assert.equal(engine.state().send_focus_mode, true);
  engine.dispose();
});

test('all mutable color classes query and reset to immutable profile defaults', async () => {
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: (data, origin) => { if (origin === 'protocol') replies.push(Buffer.from(data).toString()); },
  });
  await write(engine, '\x1b]4;42;#112233\x1b\\\x1b]10;#223344\x1b\\\x1b]11;#334455\x1b\\\x1b]12;#445566\x1b\\');
  await write(engine, '\x1b]4;42;?\x1b\\\x1b]10;?\x1b\\\x1b]11;?\x1b\\\x1b]12;?\x1b\\');
  assert.equal(replies.join(''), '\x1b]4;42;rgb:1111/2222/3333\x1b\\\x1b]10;rgb:2222/3333/4444\x1b\\\x1b]11;rgb:3333/4444/5555\x1b\\\x1b]12;rgb:4444/5555/6666\x1b\\');
  replies.length = 0;
  await write(engine, '\x1b]104;42\x1b\\\x1b]110\x1b\\\x1b]111\x1b\\\x1b]112\x1b\\');
  await write(engine, '\x1b]4;42;?\x1b\\\x1b]10;?\x1b\\\x1b]11;?\x1b\\\x1b]12;?\x1b\\');
  assert.equal(replies.join(''), '\x1b]4;42;rgb:0000/d7d7/8787\x1b\\\x1b]10;rgb:ffff/ffff/ffff\x1b\\\x1b]11;rgb:0303/0303/0303\x1b\\\x1b]12;rgb:ffff/ffff/ffff\x1b\\');
  engine.dispose();
});

test('raw user input bypasses parser without UTF-8 conversion', () => {
  const writes = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 80, rows: 24, scrollback: 100,
    writePTY: (data, origin) => writes.push({ data: Buffer.from(data), origin }),
  });
  engine.writeUser(Buffer.from([0x00, 0x80, 0xff, 0x1b, 0x5b, 0x52]));
  assert.deepEqual(writes[0], { data: Buffer.from([0x00, 0x80, 0xff, 0x1b, 0x5b, 0x52]), origin: 'user' });
  engine.dispose();
});

test('capture failure leaves live terminal behavior and protocol output intact', async () => {
  class FailingSerializeAddon extends SerializeAddon {
    serialize() { throw new Error('injected capture failure'); }
  }
  const replies = [];
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon: FailingSerializeAddon, cols: 20, rows: 6, scrollback: 100,
    writePTY: data => replies.push(Buffer.from(data)),
  });
  await write(engine, `${'X'.repeat(19)}Z`);
  assert.throws(() => engine.capture(), /injected capture failure/);
  await write(engine, '\r\x1b[2KOK\x1b[6n');
  const line = engine.terminal.buffer.active.getLine(engine.terminal.buffer.active.cursorY);
  assert.equal(line.translateToString(false), `OK${' '.repeat(18)}`);
  assert.equal(Buffer.concat(replies).toString(), '\x1b[1;3R');
  engine.dispose();
});

test('capture and parser readiness are owned by TerminalEngine', async () => {
  const engine = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 20, rows: 6, scrollback: 100, writePTY() {},
  });
  assert.equal(engine.isParserGround(), true);
  await write(engine, '\x1b]11;');
  assert.equal(engine.isParserGround(), false);
  await write(engine, '?\x1b\\');
  assert.equal(engine.isParserGround(), true);
  engine.dispose();
});

test('capture returns detached publication and cannot affect another Tab owner', async () => {
  const first = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 20, rows: 6, scrollback: 100, writePTY() {},
  });
  const second = createTerminalEngine({
    Terminal: headless.Terminal, SerializeAddon, cols: 20, rows: 6, scrollback: 100, writePTY() {},
  });
  await write(first, `${'A'.repeat(19)}Z`);
  await write(second, `${'B'.repeat(19)}Q`);
  const detached = first.capture();
  const originalColor = first.state().ansi[0];
  detached.data.fill(0);
  detached.vt_state.ansi[0] = '#abcdef';
  assert.equal(first.state().ansi[0], originalColor);
  const published = first.capture();
  const publishedBytes = Buffer.from(published.data);
  await write(first, '\r\x1b[2Kfirst');
  await write(second, '\r\x1b[2Ksecond');
  assert.equal(first.terminal.buffer.active.getLine(0).translateToString(true), 'first');
  assert.equal(second.terminal.buffer.active.getLine(0).translateToString(true), 'second');
  assert.deepEqual(published.data, publishedBytes, 'later output mutated the published snapshot');
  first.dispose();
  second.dispose();
});
