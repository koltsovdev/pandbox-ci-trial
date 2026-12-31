import react from '@vitejs/plugin-react'
import { defineConfig, type Plugin } from 'vite'
import type { GetManualChunk } from 'rollup'

// Assign shared dependencies to the first group that needs them. Follow only
// static library imports so a lazy feature cannot pull its code into startup.
const libraries = {
  lib: ['react', 'react-dom', '@mantine/core', '@mantine/hooks', '@tabler/icons-react', 'react-markdown', 'remark-gfm'],
  graphs: ['recharts'],
  xterm: ['@xterm/xterm', '@xterm/addon-fit', '@xterm/addon-search', '@xterm/addon-web-links', '@xterm/addon-webgl'],
  highlight: ['highlight.js', 'rehype-highlight'],
}

function libraryChunks({ getModuleIds, getModuleInfo }: Parameters<GetManualChunk>[1]) {
  const chunks = new Map<string, string>()
  function assign(id: string, name: string) {
    if (chunks.has(id) || (!id.includes('/node_modules/') && !id.includes('commonjsHelpers'))) return
    chunks.set(id, name)
    for (const dependency of getModuleInfo(id)?.importedIds ?? []) assign(dependency, name)
  }
  const ids = Array.from(getModuleIds())
  for (const [name, packages] of Object.entries(libraries)) {
    for (const id of ids) {
      if (packages.some(pkg => id.includes(`/node_modules/${pkg}/`))) assign(id, name)
    }
  }
  return chunks
}

// Check Rollup's emitted graph on the existing production build. A back edge
// from lib to the application would invalidate lib on every app-only edit.
export const checkStartup: Plugin = {
  name: 'check-startup-chunks',
  apply: 'build',
  generateBundle(_, bundle) {
    const deferred = [...libraries.graphs, ...libraries.xterm, ...libraries.highlight]
    const files = Object.values(bundle)
    if (!files.some(file => file.type === 'chunk' && file.name === 'lib')) {
      this.error('Missing startup library: lib')
    }
    for (const chunk of files) {
      if (chunk.type !== 'chunk' || (!chunk.isEntry && chunk.name !== 'lib')) continue
      if (chunk.isEntry && !chunk.imports.length) {
        this.error(`Missing startup import: ${chunk.fileName} must import lib`)
      }
      // Check a known export in the emitted library, independent of import order.
      if (chunk.name === 'lib' && !chunk.exports.includes('MantineProvider')) {
        this.error('The startup library must export MantineProvider by its full name')
      }
      for (const file of chunk.imports) {
        const dependency = bundle[file]
        if (dependency?.type !== 'chunk' || dependency.name !== 'lib') {
          this.error(`Unexpected startup import: ${chunk.fileName} -> ${file}`)
        }
      }
      for (const id of chunk.moduleIds) {
        if (deferred.some(pkg => id.includes(`/node_modules/${pkg}/`))) {
          this.error(`Deferred module included in ${chunk.fileName}: ${id}`)
        }
      }
    }
  },
}

export default defineConfig(() => {
  let chunks: Map<string, string> | undefined
  return {
    plugins: [react(), checkStartup],
    build: {
      rollupOptions: {
        output: {
          onlyExplicitManualChunks: true,
          // Short export aliases depend on the order of imports in application code.
          minifyInternalExports: false,
          manualChunks(id, meta) {
            chunks ??= libraryChunks(meta)
            return chunks.get(id)
          },
        },
      },
    },
  }
})
