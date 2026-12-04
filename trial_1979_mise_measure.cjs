'use strict'

const fs = require('node:fs')
const path = require('node:path')
const os = require('node:os')
const dns = require('node:dns').promises
const { spawn, execFileSync } = require('node:child_process')
const { createInterface } = require('node:readline')
const [target, checksum, archive, profile] = process.argv.slice(1)
const mise = '/usr/local/bin/mise'
const start = process.hrtime.bigint()
const elapsed = () => Number((process.hrtime.bigint() - start) / 1000000n)
const emit = (kind, fields = {}) => console.log(JSON.stringify({ kind, elapsed_ms: elapsed(), ...fields }))

function redact(line) {
  return line.replace(/\x1b\[[0-9;]*[A-Za-z]/g, '').replace(/[\x00-\x08\x0b-\x1f\x7f]/g, '')
    .replace(/https?:\/\/[^\s"'<>]+/g, value => {
      try {
        const url = new URL(value)
        const hosts = new Set(['github.com', 'api.github.com', 'release-assets.githubusercontent.com',
          'objects.githubusercontent.com', 'raw.githubusercontent.com', 'tuf-repo-cdn.sigstore.dev',
          'rekor.sigstore.dev', 'fulcio.sigstore.dev'])
        if (!url.username && !url.password && hosts.has(url.hostname)) {
          return url.protocol + '//' + url.hostname + url.pathname.replace(/[^A-Za-z0-9._/%:@+-]/g, '')
        }
      } catch {}
      return '[endpoint]'
    })
    .replace(/(?:authorization|cookie|token|password)\s*[:=]\s*[^,\s]+/gi, '$1=[redacted]')
    .slice(0, 1100)
}

async function main() {
  const received = execFileSync('sha256sum', [mise], { encoding: 'utf8' }).split(' ')[0]
  if (received !== checksum) throw Error('The worker mise binary differs from the release pin')
  const root = fs.mkdtempSync('/tmp/pandbox-mise-command-trial-')
  const cache = fs.mkdtempSync('/opt/pandbox/mise-cache/pandbox-mise-cache-trial-')
  const config = '[tools]\n"aqua:cli/cli" = "2.106.0"\n' + (profile === 'four-tool'
    ? '"npm:@anthropic-ai/claude-code" = "2.1.335"\n"npm:@openai/codex" = "0.173.0"\n"gitlab:gitlab-org/cli" = "1.134.0"\n' : '')
  fs.writeFileSync(path.join(root, 'mise.toml'), config, { mode: 0o600 })
  const env = {
    PATH: '/usr/local/bin:/usr/bin:/bin', HOME: root, XDG_CONFIG_HOME: path.join(root, 'config'),
    MISE_CONFIG_DIR: path.join(root, 'config'), MISE_DATA_DIR: path.join(root, 'data'), MISE_CACHE_DIR: cache,
    MISE_STATE_DIR: path.join(root, 'state'), MISE_USE_VERSIONS_HOST: '0', MISE_TRUSTED_CONFIG_PATHS: root,
    MISE_ALL_COMPILE: '0', MISE_NODE_COMPILE: '0',
  }
  const settings = {}
  for (const name of ['http_timeout', 'fetch_remote_versions_timeout', 'http_retries']) {
    try {
      const value = execFileSync(mise, ['settings', 'get', name], { cwd: root, env, encoding: 'utf8' }).trim()
      if (/^[0-9]+[smh]?$/.test(value)) settings[name] = value
    } catch {}
  }
  let lookup = []
  try { lookup = await dns.lookup('github.com', { all: true }) } catch {}
  emit('lock_context', { profile, target, settings, github_loopback: lookup.some(row =>
    row.address === '127.0.0.1' || row.address === '::1') })

  let attempt
  let number = 0
  let lastBytes = 0
  const pathBytes = dir => {
    let entries
    try { entries = fs.readdirSync(dir, { withFileTypes: true }) } catch { return 0 }
    return entries.reduce((total, entry) => {
      const full = path.join(dir, entry.name)
      if (entry.isDirectory()) return total + pathBytes(full)
      if (!entry.isFile() || !entry.name.includes(archive) || /\.json$/.test(entry.name)) return total
      try { return total + fs.statSync(full).size } catch { return total }
    }, 0)
  }
  const sampleBytes = () => {
    if (!attempt) return
    const bytes = pathBytes(path.join(cache, 'lock-provenance'))
    if (bytes >= lastBytes && bytes !== lastBytes) {
      lastBytes = bytes
      attempt.maxBytes = Math.max(attempt.maxBytes, bytes)
    }
  }
  function finish(reason) {
    if (!attempt) return
    sampleBytes()
    emit('archive_attempt', {
      attempt: number, age_ms: elapsed() - attempt.start, max_archive_bytes_on_disk: attempt.maxBytes,
      http_status: attempt.status ?? null, end_observation: reason,
    })
    attempt = undefined
  }

  const args = ['--no-hooks', 'lock', '--platform', target]
  const child = spawn(mise, args, {
    cwd: root, stdio: ['ignore', 'pipe', 'pipe'],
    env: { ...env, MISE_DEBUG: '1', MISE_LOG_LEVEL: 'trace',
      RUST_LOG: 'reqwest=trace,hyper=trace,hyper_util=trace,h2=trace,rustls=debug' },
  })
  child.stdout.resume()
  let chain = false
  const counter = setInterval(sampleBytes, 20)
  const archiveUrl = 'https://github.com/cli/cli/releases/download/v2.106.0/' + archive
  const archiveGet = new RegExp('^(?:DEBUG\\s+)?GET\\s+' + archiveUrl.replace(/[.*+?^$\{\}()|[\]\\]/g, '\\$&') + '(?:\\s+([1-5][0-9]{2})\\b|$)')
  const rl = createInterface({ input: child.stderr })
  rl.on('line', text => {
    const line = text.trim()
    const match = archiveGet.exec(line)
    if (match) {
      if (!match[1]) {
        finish('next_request')
        number += 1
        lastBytes = 0
        attempt = { start: elapsed(), maxBytes: 0 }
        emit('archive_request', { attempt: number, url: archiveUrl })
      } else if (attempt) {
        attempt.status = Number(match[1])
        emit('archive_response', { attempt: number, http_status: attempt.status, since_request_ms: elapsed() - attempt.start })
      }
    }
    const releaseRequest = /^(?:DEBUG\s+)?(GET|HEAD)\s+https:\/\/api\.github\.com(\/repos\/cli\/cli\/[A-Za-z0-9_./:-]+)(?:\?[^\s]+)?(?:\s+([1-5][0-9]{2})\b|$)/.exec(line)
    if (releaseRequest && releaseRequest[3]) emit('release_metadata', {
      path: releaseRequest[2], http_status: Number(releaseRequest[3]),
    })
    const mentionsFailure = /failed to get github release asset|github attestation api query failed|lock-time provenance verification failed|archive download failed|failed to download|error sending request|connection reset|timed? out|timeout|connection refused|certificate verify|unexpected eof|body error|dns error|truncated|refused_stream|incomplete message/i.test(line)
    if (mentionsFailure && (line.includes(archive) || attempt || /cli\/cli|provenance/i.test(line))) {
      emit('mise_error', { attempt: attempt ? number : null, text: redact(line) })
      chain = true
      if (/lock-time provenance verification failed/.test(line)) finish('mise_provenance_error')
    } else if (chain && (/^caused by|^\d+[:.]\s/.test(line) || /error|tls|stream|connect|timeout|dns/i.test(line))) {
      emit('mise_error_chain', { text: redact(line) })
    } else if (line && !/^\s/.test(text)) {
      chain = false
    }
  })
  const rc = await new Promise((resolve, reject) => {
    child.on('error', reject)
    child.on('close', resolve)
  })
  clearInterval(counter)
  finish('mise_exit')
  let lock = ''
  try { lock = fs.readFileSync(path.join(root, 'mise.lock'), 'utf8') } catch {}
  const entry = lock.split('[[tools."aqua:cli/cli"]]')[1]?.split(/\n\[\[tools\./)[0] ?? ''
  const table = entry.split('[tools."aqua:cli/cli"."platforms.' + target + '"]')[1]?.split('\n[')[0] ?? ''
  emit('lock_result', {
    mise_exit: rc, lock_written: Boolean(lock), entry: Boolean(entry), platform_table: Boolean(table),
    url_present: /^url = "https:\/\//m.test(table), sha256_present: /^checksum = "sha256:[a-f0-9]{64}"/m.test(table),
  })
  fs.rmSync(root, { recursive: true, force: true })
  fs.rmSync(cache, { recursive: true, force: true })
}
main().catch(error => { emit('probe_error', { text: redact(String(error.message)) }); process.exitCode = 1 })
