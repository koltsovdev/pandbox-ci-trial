# Pinned xterm protocol-owner patches

Pandbox uses xterm.js tag `6.0.0`, commit
`f447274f430fd22513f6adbf9862d19524471c04`. The upstream source archive is
verified as SHA-256
`64e8bc5cd7b067f6c05aa9d39e17d70ce8994af658ba8b2301bbaabd0bd3cfcb`
before any build input is used. Both patches quote upstream xterm.js source
as diff context. The [upstream MIT license](xterm-6.0.0.LICENSE) records its
copyright holders and terms.

Both patch files change the upstream TypeScript source, not an
installed minified file. The continuation patch extends `SerializeAddon` with the saved DEC cursor,
saved attributes, scrolling margins and current cursor/attributes required to
continue parsing after restoration. `xterm-6.0.0-protocol-owner.patch` adds the
origin-aware `onUserData` API and a structured color hook shared by browser and
headless builds. `build-patched-xterm.sh` downloads the
exact source, verifies it, applies the patch with normal context checks, builds
the browser/headless/serialize artifacts and installs the requested target. A source
change that no longer accepts the patch fails the image build.

From the `runtime-agent` directory inside the agent image build stage:

```sh
./build-patched-xterm.sh agent
# or, after installing web dependencies:
./build-patched-xterm.sh web
```

The continuation encoder receives detached primitive values copied at the
xterm owner boundary; it never uses a Buffer, CellData, mutable attributes or
the shared null cell as scratch storage. The behavioral tests compare an
independent uninterrupted authority, the captured authority and a restored
replica after sending additional control sequences. Updating xterm requires a
new archive checksum and successful continuation matrix; do not carry the patch
forward solely because it still applies.

Continuation styling reuses the normal style diff encoder. In particular,
bold and dim are handled as one intensity state because SGR 22 clears both;
the surviving flag is re-enabled explicitly after that reset.
