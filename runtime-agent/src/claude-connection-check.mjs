// Exactly one provider request, in a private empty directory. Only the typed
// outcome crosses the managed-output boundary; response/prompt text stays here.
import { mkdtemp, rm } from 'node:fs/promises';
import { spawn } from 'node:child_process';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { isClaudeAuthFailure } from '/opt/pandbox/runtime/claude-auth-observation.mjs';
const directory = await mkdtemp(join(tmpdir(), 'pandbox-claude-check-'));
let outcome = 'cli_unavailable';
try {
 const child = spawn('/opt/pandbox/runtime/bin/pandbox-claude-launch', ['-p', '--safe-mode', '--model', 'sonnet', '--effort', 'low', '--tools', '', '--no-session-persistence', '--output-format', 'json'], {
   cwd: directory, stdio: ['pipe', 'pipe', 'ignore'],
   env: { ...process.env, PANDBOX_CLAUDE_OBSERVER_SOCKET: '', CLAUDE_CONNECTION_CHECK_REVISION: process.argv[2] },
 });
 let output = '', oversized = false, timedOut = false;
 child.stdout.on('data', data => { if (oversized) return; output += data; if (output.length > 65536) { oversized = true; child.kill('SIGTERM'); } });
 const timer = setTimeout(() => { timedOut = true; child.kill('SIGTERM'); }, 25000);
 let killTimer;
 child.once('spawn', () => { killTimer = setTimeout(() => child.kill('SIGKILL'), 28000); });
 try {
   const code = await new Promise((resolve, reject) => {
     child.once('error', reject); child.once('close', resolve);
     child.stdin.on('error', () => {}); child.stdin.end('Reply OK.');
   });
   if (timedOut) outcome = 'check_timeout';
   else if (code === 79) outcome = 'token_replaced';
   else if (oversized) outcome = 'invalid_response';
   else {
     let rows;
     try { const parsed = JSON.parse(output); rows = Array.isArray(parsed) ? parsed : [parsed]; }
     catch { rows = output.trim().split('\n').map(line => { try { return JSON.parse(line); } catch { return null; } }); }
     if (rows.some(isClaudeAuthFailure)) outcome = 'authentication_failed';
     else if (rows.some(row => row?.api_error_status === 429 || row?.error === 'rate_limit_error')) outcome = 'rate_limited';
     else if (rows.some(row => row?.error === 'connection_error')) outcome = 'network_error';
     else if (code === 0 && rows.some(row => row?.type === 'result' && row.is_error === false && typeof row.result === 'string' && row.result.trim())) outcome = 'success';
     else outcome = code === 0 ? 'invalid_response' : 'provider_error';
   }
 } finally { clearTimeout(timer); clearTimeout(killTimer); }
} catch { outcome = 'cli_unavailable'; }
finally { await rm(directory, { recursive: true, force: true }); }
console.log(JSON.stringify({ outcome }));
