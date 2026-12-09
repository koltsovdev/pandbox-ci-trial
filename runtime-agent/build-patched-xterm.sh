#!/bin/sh
set -eu

version=6.0.0
archive_sha=64e8bc5cd7b067f6c05aa9d39e17d70ce8994af658ba8b2301bbaabd0bd3cfcb
agent_dir="${PANDBOX_XTERM_AGENT_DIR:-$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)}"
target="${1:-agent}"
web_dir="${PANDBOX_XTERM_WEB_DIR:-$(CDPATH= cd -- "$agent_dir/../web" 2>/dev/null && pwd || true)}"
case "$target" in
  agent|web|all) ;;
  *) echo "usage: $0 [agent|web|all]" >&2; exit 2 ;;
esac
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

curl -fsSL "https://github.com/xtermjs/xterm.js/archive/refs/tags/${version}.tar.gz" -o "$work/xterm.tar.gz"
echo "$archive_sha  $work/xterm.tar.gz" | sha256sum -c -
tar -xzf "$work/xterm.tar.gz" -C "$work"
cd "$work/xterm.js-${version}"
patch -p1 --fuzz=0 < "$agent_dir/patches/xterm-6.0.0-continuation.patch"
patch -p1 --fuzz=0 < "$agent_dir/patches/xterm-6.0.0-protocol-owner.patch"
npm ci --ignore-scripts --no-audit --no-fund
# xterm 6.0.0's lockfile omits esbuild's platform packages. Install the exact
# binary selected by its pinned esbuild release so clean builds work on both
# supported Linux architectures instead of depending on a developer cache.
esbuild_version="$(node -p "require('./node_modules/esbuild/package.json').version")"
esbuild_platform="$(node -p "'@esbuild/' + process.platform + '-' + process.arch")"
if ! node -e "require.resolve(process.argv[1])" "$esbuild_platform" 2>/dev/null; then
  mkdir -p "$work/esbuild-platform" "node_modules/$esbuild_platform"
  esbuild_archive="$(npm pack --silent --pack-destination "$work/esbuild-platform" "${esbuild_platform}@${esbuild_version}")"
  tar -xzf "$work/esbuild-platform/$esbuild_archive" --strip-components=1 -C "node_modules/$esbuild_platform"
fi
npm run package

if [ "$target" = agent ] || [ "$target" = all ]; then
  npm run package-headless
  npm run package --workspace @xterm/addon-serialize
  install -m 0644 headless/lib-headless/xterm-headless.js "$agent_dir/node_modules/@xterm/headless/lib-headless/xterm-headless.js"
  install -m 0644 headless/lib-headless/xterm-headless.js.map "$agent_dir/node_modules/@xterm/headless/lib-headless/xterm-headless.js.map"
  install -m 0644 headless/lib-headless/xterm-headless.mjs "$agent_dir/node_modules/@xterm/headless/lib-headless/xterm-headless.mjs"
  install -m 0644 typings/xterm-headless.d.ts "$agent_dir/node_modules/@xterm/headless/typings/xterm-headless.d.ts"
  install -m 0644 addons/addon-serialize/lib/addon-serialize.js "$agent_dir/node_modules/@xterm/addon-serialize/lib/addon-serialize.js"
  install -m 0644 addons/addon-serialize/lib/addon-serialize.js.map "$agent_dir/node_modules/@xterm/addon-serialize/lib/addon-serialize.js.map"
  node -e "const { Terminal } = require('$agent_dir/node_modules/@xterm/headless'); const t = new Terminal(); if (!t.onColor || !t.onUserData) throw new Error('patched headless xterm API missing'); t.dispose()"
  PANDBOX_XTERM_AGENT_DIR="$agent_dir" node --input-type=module <<'NODE'
const { Terminal } = await import(`file://${process.env.PANDBOX_XTERM_AGENT_DIR}/node_modules/@xterm/headless/lib-headless/xterm-headless.mjs`);
const { SerializeAddon } = await import(`file://${process.env.PANDBOX_XTERM_AGENT_DIR}/node_modules/@xterm/addon-serialize/lib/addon-serialize.js`);
const terminal = new Terminal({ cols: 20, rows: 6, scrollback: 100, allowProposedApi: true });
const serializer = new SerializeAddon();
terminal.loadAddon(serializer);
const write = data => new Promise(resolve => terminal.write(data, resolve));
await write(`${'X'.repeat(19)}Z`);
serializer.serialize({ scrollback: 100 });
await write('\r\x1b[2KOK');
if (terminal.buffer.active.getLine(0).translateToString(false) !== `OK${' '.repeat(18)}`) {
  throw new Error('patched xterm snapshot capture mutated terminal state');
}
terminal.dispose();
const authority = new Terminal({ cols: 20, rows: 6, scrollback: 100, allowProposedApi: true });
const continuation = new SerializeAddon();
authority.loadAddon(continuation);
await new Promise(resolve => authority.write('\x1b[1m\x1b7\x1b[22;2m', resolve));
const replica = new Terminal({ cols: 20, rows: 6, scrollback: 100, allowProposedApi: true });
await new Promise(resolve => replica.write(continuation.serialize({ scrollback: 100 }), resolve));
await Promise.all([
  new Promise(resolve => authority.write('\x1b8Z', resolve)),
  new Promise(resolve => replica.write('\x1b8Z', resolve)),
]);
const expected = authority.buffer.active.getLine(0).getCell(0);
const actual = replica.buffer.active.getLine(0).getCell(0);
if (!expected.isBold() || expected.isDim() || actual.isBold() !== expected.isBold() || actual.isDim() !== expected.isDim()) {
  throw new Error('patched xterm continuation lost paired bold/dim state');
}
authority.dispose();
replica.dispose();
NODE
fi

if [ "$target" = web ] || [ "$target" = all ]; then
  test -n "$web_dir"
  install -m 0644 lib/xterm.js "$web_dir/node_modules/@xterm/xterm/lib/xterm.js"
  install -m 0644 lib/xterm.js.map "$web_dir/node_modules/@xterm/xterm/lib/xterm.js.map"
  install -m 0644 lib/xterm.mjs "$web_dir/node_modules/@xterm/xterm/lib/xterm.mjs"
  install -m 0644 typings/xterm.d.ts "$web_dir/node_modules/@xterm/xterm/typings/xterm.d.ts"
  grep -q 'onUserData' "$web_dir/node_modules/@xterm/xterm/typings/xterm.d.ts"
fi
