import { createHash, randomUUID } from 'node:crypto';
import { chmod, lstat, mkdir, readdir, rename, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
// Mirrors the Manager limits in internal/apiconnections/model.go.
const MAX_CONNECTIONS = 8, MAX_DOCUMENTATION = 32 * 1024, MAX_NAME_BYTES = 80, MAX_BASE_URL_BYTES = 2048;
const validID = id => typeof id === 'string' && /^api-[a-f0-9]{32}$/.test(id);
const inline = text => text.replace(/[\x00-\x1f\x7f]/g, ' ').replace(/[\\`*{}\[\]<>#]/g, '\\$&');

export function renderAPIContext(connections = []) {
  if (!Array.isArray(connections) || connections.length > MAX_CONNECTIONS) throw new Error('api_context_too_large');
  const docs = new Map(), index = [];
  for (const connection of connections) {
    const { id, name, base_url, documentation_base64, revision } = connection;
    if(typeof documentation_base64!=='string' || documentation_base64.length>Math.ceil(MAX_DOCUMENTATION/3)*4)throw new Error('api_context_invalid');
    const decoded=Buffer.from(documentation_base64,'base64');
    if(decoded.toString('base64')!==documentation_base64)throw new Error('api_context_invalid');
    const documentation=decoded.toString('utf8');
    if (!validID(id) || docs.has(id) || typeof name !== 'string' || Buffer.byteLength(name) > MAX_NAME_BYTES ||
        typeof base_url !== 'string' || Buffer.byteLength(base_url) > MAX_BASE_URL_BYTES ||
        Buffer.byteLength(documentation) > MAX_DOCUMENTATION ||
        !Number.isSafeInteger(revision) || revision < 1) throw new Error('api_context_invalid');
    docs.set(id, documentation);
    index.push({ id, name, base_url, revision, documentation_path: `/run/pandbox/api/${id}.md`,
      documentation_sha256: createHash('sha256').update(documentation).digest('hex'), socket_path: '/run/pandbox/api.sock' });
  }
  const md = `\n## API connections\n\n${index.map(c => `- ${inline(c.name)} (\`${c.id}\`): ${inline(c.base_url)}; Documentation: ${c.documentation_path}`).join('\n') || 'None'}\n` +
    (index.length ? `\nUse ordinary HTTP through /run/pandbox/api.sock. Choose authorization headers from each connection's Documentation. The Manager substitutes the fixed {{TOKEN}} marker in request headers only; never put credentials in paths, query strings or bodies. A token marker in the path, query or body is rejected with 400 and X-Pandbox-Error: token_marker_outside_headers before dispatch; other template text is sent unchanged. The authorization scheme differs per connection and its Documentation names it; for HTTP Basic put the marker inside -u, where the Manager substitutes it too. An upstream 401 means a wrong scheme or token, so check the Documentation before treating the service as unavailable. If repository instructions name tools that are absent here, such as MCP servers, reach the same service through these connections.\n\nConcurrency (this sandbox's runtime): requests share a 24 MiB budget, about 23 small requests or 14 with a 512 KiB body at once. Each request holds its headers, path and the base64 of its body, plus 1 MiB for its response, until its response has been read. A request with neither Content-Length nor Transfer-Encoding has no body; a chunked body is counted as 512 KiB. When the budget is spent the relay answers at once with 503, X-Pandbox-Error: relay_overloaded and X-Pandbox-Outcome: not_dispatched, before reading the body. Only X-Pandbox-Outcome: not_dispatched is safe to repeat (after a short pause): the request was never sent. outcome_unknown means it may have run, so do not blindly repeat a changing operation; a connection that breaks after the response headers carries no outcome, which is never not_dispatched.\n\n\`\`\`sh\ncurl --unix-socket /run/pandbox/api.sock -H 'Authorization: Bearer {{TOKEN}}' 'http://${index[0].id}/status'\ncurl --unix-socket /run/pandbox/api.sock -u '{{TOKEN}}:<password>' 'http://${index[0].id}/status'\n\`\`\`\n` : '');
  return { docs, index, md };
}
export async function materializeAPIDocs(publicDir, docs) {
  const directory = join(publicDir, 'api');
  await mkdir(directory, { recursive: true, mode: 0o755 });
  const info = await lstat(directory);
  if (!info.isDirectory() || info.isSymbolicLink() || info.uid !== process.getuid() || (info.mode & 0o022)) throw new Error('api_context_directory_invalid');
  for (const [id, data] of docs) {
    const temp = join(directory, `.${id}-${randomUUID()}`);
    await writeFile(temp, data, { flag: 'wx', mode: 0o444 });
    await chmod(temp, 0o444);
    await rename(temp, join(directory, `${id}.md`));
  }
  for (const name of await readdir(directory)) {
    if (name.endsWith('.md') && validID(name.slice(0, -3)) && !docs.has(name.slice(0, -3))) await rm(join(directory, name));
  }
}
