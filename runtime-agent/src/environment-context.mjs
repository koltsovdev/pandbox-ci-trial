import {renderAPIContext, materializeAPIDocs} from './api-context.mjs';
import {chmod, lstat, mkdir, readFile, rename, writeFile} from 'node:fs/promises';
import {randomUUID} from 'node:crypto';
import {join} from 'node:path';
import {atomicJSON,readJSON} from './durable-store.mjs';
const START='<!-- pandbox-environment:start -->', END='<!-- pandbox-environment:end -->';
// Fixed text: how to tell a memory kill from other failures without blaming a command.
const MEMORY_GUIDANCE='Exit code 137 or "Killed" alone does not prove a memory kill. A rise of oom_kill in /sys/fs/cgroup/memory.events means the kernel stopped a process in this sandbox for lack of memory; a rise of oom in /sys/fs/cgroup/memory.events.local means this sandbox reached its own memory limit. Sandboxes may also share one memory limit with other sandboxes. When the cause is unclear, do not attribute it to a particular command: reduce parallelism or batch size before retrying.';
const clean=value=>String(value??'').replace(/[\x00-\x1f\x7f]/g,' ').replace(/[\\`*{}\[\]<>#]/g,'').slice(0,128);
const setupSummary=setup=>setup?.state==='not_configured'?'No repository was selected; dependency installation is not applicable.':setup?.state==='not_applicable'?'No supported dependency manifest was found at the repository root; no dependencies were installed.':setup?.state==='succeeded'?`Last confirmed ${setup?.inputs?.action==='npm_install'?'npm install (no initial lockfile)':'npm ci'} succeeded at ${clean(setup.last_confirmed_at)}.`:`Project setup ${clean(setup?.state)}${setup?.reason_code?`: ${clean(setup.reason_code)}`:''}. The workspace and services are retained.`;
const gitSources={gitlab:'GitLab',github:'GitHub'}, gitCLIs={gitlab:'glab',github:'gh'};
// git_access is optional: what provisioning actually materialized, with the
// source CLI only when it is installed and authenticated. Older contexts lack it.
const allowlistedGitAccess=value=>(Array.isArray(value)?value:[]).filter(a=>Object.hasOwn(gitSources,a?.source)).slice(0,2).map(a=>({source:a.source,host:clean(a.host),cli:a.cli===gitCLIs[a.source]?a.cli:''}));
// git_identity is optional too: the author provisioning wrote into the
// sandbox's global Git configuration. Older contexts lack it.
const validGitIdentity=value=>value===undefined || (value!==null && typeof value==='object' && !Array.isArray(value) && typeof value.name==='string' && typeof value.email==='string');
// The values stay verbatim, as Git writes them; only control characters are
// neutralized and the length is bounded. Markdown gets a code span whose fence
// is longer than any backtick run inside, so every character stays literal.
const identityText=value=>String(value??'').replace(/[\x00-\x1f\x7f]/g,' ').slice(0,256);
const allowlistedGitIdentity=value=>value===undefined?undefined:{name:identityText(value.name),email:identityText(value.email)};
const codeSpan=text=>{const fence='`'.repeat(Math.max(0,...(text.match(/`+/g)??[]).map(run=>run.length))+1),pad=/^`|`$/.test(text)?' ':'';return `${fence}${pad}${text}${pad}${fence}`;};
const gitIdentityLine=identity=>identity?`- Git identity: ${codeSpan(`${identity.name} <${identity.email}>`)} (global Git config; a repository's own user.name and user.email override it)`:'';
const gitAccessSection=data=>[...data.git_access.map(a=>`- ${gitSources[a.source]}: ${a.host}; ${['git',a.cli].filter(Boolean).join(' and ')} authenticated at provisioning`),gitIdentityLine(data.git_identity)].filter(Boolean).join('\n')||'None';
const listed=items=>items.length<2?items.join(''):`${items.slice(0,-1).join(', ')} and ${items.at(-1)}`;
function gitAccessLine(access) {
  if(!access.length)return '';
  const commands=['git',...access.map(a=>a.cli).filter(Boolean)];
  return `Git access: ${access.map(a=>`${gitSources[a.source]} (${a.host})`).join(', ')}; ${listed(commands)} ${commands.length===1?'is':'are'} already authenticated.\n`;
}
// Serialize the allowlisted DTO, never an unbounded environment or command.
function allowlistedContext(dto) {
  const setup=dto.preparation;
  return {version:1,git_access:allowlistedGitAccess(dto.git_access),git_identity:allowlistedGitIdentity(dto.git_identity),revision:dto.revision,sandbox_id:clean(dto.sandbox_id),installation_id:clean(dto.installation_id),platform:clean(dto.platform),profile_revision:dto.profile_revision,image_id:clean(dto.image_id),workspace:dto.workspace,tools:dto.tools.map(t=>({command:clean(t.command),version:clean(t.version),provided_by:clean(t.provided_by)})),services:dto.services.map(s=>({id:clean(s.id),version:clean(s.version),endpoint:clean(s.endpoint),connection_variable:clean(s.connection_variable),state:clean(s.state),observed_at:clean(s.observed_at)})),setup_mode:clean(dto.setup_mode),setup_directory:clean(dto.setup_directory),preparation:{state:clean(setup?.state),generation:setup?.generation,fingerprint:clean(setup?.fingerprint),last_confirmed_at:clean(setup?.last_confirmed_at),reason_code:clean(setup?.reason_code),final_inputs:setup?.final_inputs?{commit:clean(setup.final_inputs.commit),manifest_digest:clean(setup.final_inputs.manifest_digest),lock_digest:clean(setup.final_inputs.lock_digest),working_directory:clean(setup.final_inputs.working_directory)}:undefined,inputs:{action:clean(setup?.inputs?.action),commit:clean(setup?.inputs?.commit),manifest_digest:clean(setup?.inputs?.manifest_digest),lock_digest:clean(setup?.inputs?.lock_digest),working_directory:clean(setup?.inputs?.working_directory)}}};
}
// The guide depends only on the allowlisted environment.json data, so the
// refresh before each launch renders the same block from the persisted context.
function renderGuide(data) {
  const short= (data.tools.slice(0,10).map(t=>clean(t.command)).join(', ').slice(0,180)) || 'See the detailed file';
  const services=data.services.map(s=>`${clean(s.id)} (${clean(s.connection_variable)})`).join(', ').slice(0,160)||'None';
  const guide=`${START}\nYou are working in a Pandbox workspace at ${data.workspace === '/workspace/repo' ? '/workspace/repo' : '/workspace'}.\nAvailable commands: ${short}.\n${gitAccessLine(allowlistedGitAccess(data.git_access))}Configured services: ${services}.\n${data.api_connections.length ? "API connections: see /run/pandbox/environment.md; use /run/pandbox/api.sock and the per-connection Documentation.\n" : ""}Use the supplied connection variables; service containers are separate from this workspace. Do not assume their servers run on localhost or that server binaries are installed here.\nProject setup: ${setupSummary(data.preparation).slice(0,220)}\nProject dependencies use the detected npm method, separately from image-provided CLI tools. Use the project's Playwright package; its browser revision must match.\nRead /run/pandbox/environment.md for versions, internal endpoints, setup details and observation timestamps; JSON is at /run/pandbox/environment.json. Recheck current facts there when needed.\nPreserve and follow the repository's own instructions.\n${END}\n`;
  if(Buffer.byteLength(guide)>1536)throw new Error('environment_context_too_large');
  return guide;
}
// The block as the owner reads it: without the marks that delimit it in a file.
const guideText=guide=>guide.slice(START.length+1,-(END.length+2));
// Refresh from a persisted environment.json. It is rendered output, not the
// input DTO: its API index carries no Documentation payload to revalidate.
export function renderEnvironmentGuide(json) {
  const data=JSON.parse(json);
  if(data?.version!==1 || !Array.isArray(data.tools) || !Array.isArray(data.services) || !Array.isArray(data.api_connections))throw new Error('environment_context_invalid');
  return renderGuide(data);
}
export function renderEnvironmentContext(dto) {
  if(dto?.version!==1 || !Number.isSafeInteger(dto.revision) || dto.revision<1 || !Array.isArray(dto.tools) || !Array.isArray(dto.services) || dto.tools.length>100 || dto.services.length>10 || (dto.git_access!==undefined && (!Array.isArray(dto.git_access) || dto.git_access.length>2)) || !validGitIdentity(dto.git_identity))throw new Error('environment_context_invalid');
  const api=renderAPIContext(dto.api_connections);
  const data=allowlistedContext(dto);
  data.api_connections=api.index;
  const guide=renderGuide(data), setup=dto.preparation, summary=setupSummary(setup);
  const go=dto.tools.find(tool=>tool.command==='go');
  const goGuidance=go?`\n## Go\n\nSelected Go: ${clean(go.version)}. Use ordinary go build, go test and go test -race commands. The workspace image supplies a native C compiler and libc development headers for CGO. User build/module caches are separate from the immutable toolchain; project modules may still require network access or credentials. Check go env CGO_ENABLED CC GOCACHE GOMODCACHE if a later command override changes this environment.\n`:"";
  const md=`# Environment\n\nSandbox: ${clean(dto.sandbox_id)}\nPlatform: ${clean(dto.platform)}\nProfile revision: ${dto.profile_revision}\nImage: ${clean(dto.image_id)}\nWorkspace: ${clean(dto.workspace)}\n\n## Tools\n\n${dto.tools.map(t=>`- ${clean(t.command)}: ${clean(t.version)||`bundled with ${clean(t.provided_by)}`}`).join('\n')}${goGuidance}\n\n## Services\n\n${dto.services.map(s=>`- ${clean(s.id)} ${clean(s.version)}: ${clean(s.endpoint)}; ${clean(s.connection_variable)}; last observed ${clean(s.state)} at ${clean(s.observed_at)}`).join('\n')||'None'}\n\n## Git access\n\n${gitAccessSection(data)}\n\n## Project preparation\n\n${summary}\nMode: ${clean(dto.setup_mode)}\nDirectory: ${clean(dto.setup_directory)}\nInputs: ${clean(setup?.fingerprint)}\nCommit: ${clean(setup?.inputs?.commit)}\nFinal observed commit: ${clean(setup?.final_inputs?.commit)}\nFinal manifest digest: ${clean(setup?.final_inputs?.manifest_digest)}\nFinal lock digest: ${clean(setup?.final_inputs?.lock_digest)}\nWorking directory: ${clean(setup?.inputs?.working_directory)}\n\n## Memory\n\n${MEMORY_GUIDANCE}\n\n## Verification\n\nThese are last confirmed observations, not a guarantee after later user edits. Files are a read-only product projection.\n`;
  const json=JSON.stringify(data,null,2)+'\n';
  if(Buffer.byteLength(md+api.md)>32768 || Buffer.byteLength(json)>32768)throw new Error('environment_context_too_large');
  return {guide,md:md+api.md,json,docs:api.docs};
}
export async function materializeEnvironmentContext(dto,{identity,stateDir,publicDir='/run/pandbox',writeGuide}) {
  if(dto.sandbox_id!==identity.session_id || dto.installation_id!==identity.installation_id)throw new Error('environment_context_identity_conflict');
  const current=await readJSON(join(stateDir,'environment-context.json')).catch(e=>{if(e.code==='ENOENT')return null;throw e;});
  if(current && dto.revision<current.revision)throw new Error('environment_context_stale');
  const rendered=renderEnvironmentContext(dto);
  if(current && dto.revision===current.revision && current.json!==rendered.json)throw new Error('environment_context_identity_conflict');
  await mkdir(publicDir,{recursive:true,mode:0o755});
  const directory=await lstat(publicDir);if(!directory.isDirectory() || directory.isSymbolicLink() || directory.uid !== process.getuid() || (directory.mode&0o022))throw new Error('environment_context_directory_invalid');
  await materializeAPIDocs(publicDir,rendered.docs);
  for(const [name,data] of [['environment.json',rendered.json],['environment.md',rendered.md]]) {
    const temp=join(publicDir,`.${name}-${randomUUID()}`);
    await writeFile(temp,data,{flag:'wx',mode:0o444});await chmod(temp,0o444);await rename(temp,join(publicDir,name));
  }
  await writeGuide(rendered.guide);
  await atomicJSON(join(stateDir,'environment-context.json'),{revision:dto.revision,json:rendered.json,browser_path:dto.browser_path??''});
  return {revision:dto.revision,guide:guideText(rendered.guide)};
}
