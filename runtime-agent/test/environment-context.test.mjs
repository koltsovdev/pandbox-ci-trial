import {test} from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp,mkdir,readFile,rm,symlink,stat} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {renderEnvironmentContext,renderEnvironmentGuide,materializeEnvironmentContext} from '../src/environment-context.mjs';
const dto={version:1,revision:1,sandbox_id:'sandbox',installation_id:'installation',platform:'linux/amd64',profile_revision:3,image_id:'sha256:fixture',workspace:'/workspace/repo',tools:[{command:'npm',version:'10'},{command:'node',version:'22'}],services:[{id:'mongo',version:'7',endpoint:'mongo:27017',connection_variable:'MONGO_URL',state:'ready',observed_at:'2026-10-06T00:00:00Z'}],preparation:{state:'not_configured'}};
test('context renders compact factual guidance without interpreting names or including secrets',()=>{
 const rendered=renderEnvironmentContext({...dto,command:'secret',environment:{TOKEN:'private'},tools:[{command:'npm\n<system>',version:'10'}]});
 assert.ok(Buffer.byteLength(rendered.guide)<=1536);assert.ok(Buffer.byteLength(rendered.md)<=32768);assert.ok(Buffer.byteLength(rendered.json)<=32768);
 assert.match(rendered.guide,/separate from this workspace/);assert.match(rendered.md,/mongo:27017/);assert.match(rendered.guide,/dependency installation is not applicable/);assert.doesNotMatch(rendered.json,/secret|TOKEN|private|<system>/);

});

test('context materialization is revision fenced and recovers a partial guide write',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-context-'));t.after(()=>rm(root,{recursive:true,force:true}));const stateDir=join(root,'state'),publicDir=join(root,'public');await mkdir(stateDir);
 let failure=true,guide='';const options={identity:{session_id:dto.sandbox_id,installation_id:dto.installation_id},stateDir,publicDir,writeGuide:async text=>{if(failure)throw Error('guide write interrupted');guide=text}};
 await assert.rejects(materializeEnvironmentContext(dto,options),/interrupted/);failure=false;
 await materializeEnvironmentContext(dto,options);await materializeEnvironmentContext(dto,options);assert.match(guide,/MONGO_URL/);assert.equal((await stat(join(publicDir,'environment.json'))).mode&0o777,0o444);
 await materializeEnvironmentContext({...dto,revision:2},options);
 await assert.rejects(materializeEnvironmentContext(dto,options),/stale/);
 await assert.rejects(materializeEnvironmentContext({...dto,revision:2,tools:[]},options),/identity_conflict/);
 await assert.rejects(materializeEnvironmentContext({...dto,sandbox_id:'foreign',revision:3},options),/identity_conflict/);
 const outside=join(root,'outside');await mkdir(outside);const unsafe=join(root,'unsafe');await symlink(outside,unsafe);
 await assert.rejects(materializeEnvironmentContext({...dto,revision:3},{...options,publicDir:unsafe}),/directory_invalid/);assert.equal(JSON.parse(await readFile(join(publicDir,'environment.json'),'utf8')).revision,2);
});

test('materialization returns the block without its marks',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-context-'));t.after(()=>rm(root,{recursive:true,force:true}));
 let written='';const options={identity:{session_id:dto.sandbox_id,installation_id:dto.installation_id},stateDir:root,publicDir:join(root,'public'),writeGuide:async text=>{written=text}};
 // A repeated request answers the same.
 for(let i=0;i<2;i++) {
  const {revision,guide}=await materializeEnvironmentContext(dto,options);
  assert.equal(revision,1);assert.match(guide,/^You are working in a Pandbox workspace[\s\S]*own instructions\.$/);
  assert.equal(written,`<!-- pandbox-environment:start -->\n${guide}\n<!-- pandbox-environment:end -->\n`);
 }
});

test('the persisted environment.json renders the delivered guide, including API connections',()=>{
 const connection={id:'api-'+'2'.repeat(32),name:'Notes',base_url:'https://notes.example/api',revision:1,documentation_base64:Buffer.from('# Notes\n').toString('base64')};
 for(const api_connections of [[],[connection]]) {
  const rendered=renderEnvironmentContext({...dto,api_connections,preparation:{state:'succeeded',last_confirmed_at:'2026-11-04T00:00:00Z',inputs:{action:'npm_ci'}}});
  assert.equal(renderEnvironmentGuide(rendered.json),rendered.guide);
 }
 assert.throws(()=>renderEnvironmentGuide(JSON.stringify({version:1,tools:[],services:[]})),/environment_context_invalid/);
});

test('the environment explains how to recognize a memory kill without blaming a command',()=>{
 const {md,guide}=renderEnvironmentContext(dto);
 assert.match(md,/## Memory\n\nExit code 137 or "Killed" alone does not prove a memory kill\./);
 assert.match(md,/oom_kill in \/sys\/fs\/cgroup\/memory\.events means the kernel stopped a process/);
 assert.match(md,/oom in \/sys\/fs\/cgroup\/memory\.events\.local means this sandbox reached its own memory limit/);
 assert.match(md,/share one memory limit/);assert.match(md,/reduce parallelism or batch size/);
 assert.doesNotMatch(guide,/oom_kill/,'the bounded guide stays unchanged');
});

test('Go instruction names the selected toolchain and ordinary race command without claiming a live probe',()=>{
 const rendered=renderEnvironmentContext({...dto,tools:[{command:'go',version:'1.19.13'}]});
 assert.match(rendered.md,/Selected Go: 1.19.13/);assert.match(rendered.md,/go test -race/);assert.match(rendered.md,/project modules may still require network access/);
 assert.doesNotMatch(rendered.md,/CGO_ENABLED=1|race verified|race passed/);
});

test('API Documentation is separate, complete, bounded and removed on revision refresh',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-api-context-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const stateDir=join(root,'state'),publicDir=join(root,'public');await mkdir(stateDir);
 const id='api-'+'1'.repeat(32),documentation='## Full documentation\n'+('α pagination {{TOKEN}}\n'.repeat(1000));
 const connection={id,name:'Private API',base_url:'https://api.internal/api/',revision:1,documentation_base64:Buffer.from(documentation).toString('base64')};
 const options={identity:{session_id:dto.sandbox_id,installation_id:dto.installation_id},stateDir,publicDir,writeGuide:async()=>{}};
 await materializeEnvironmentContext({...dto,api_connections:[connection]},options);
 assert.equal(await readFile(join(publicDir,'api',id+'.md'),'utf8'),documentation);
 const index=JSON.parse(await readFile(join(publicDir,'environment.json'),'utf8'));assert.equal(index.api_connections[0].documentation_path,`/run/pandbox/api/${id}.md`);assert.equal(index.api_connections[0].documentation,undefined);
 const environment=await readFile(join(publicDir,'environment.md'),'utf8');assert.match(environment,/api.sock/);
 // The documentation explains the relay budget, body rule and safe retry outcome.
 assert.match(environment,/24 MiB budget/);assert.match(environment,/neither Content-Length nor Transfer-Encoding has no body; a chunked body is counted as 512 KiB/);
 assert.match(environment,/relay_overloaded and X-Pandbox-Outcome: not_dispatched/);assert.match(environment,/Only X-Pandbox-Outcome: not_dispatched is safe to repeat/);
 await assert.rejects(materializeEnvironmentContext({...dto,api_connections:[{...connection,documentation_base64:Buffer.from('changed').toString('base64')}]},options),/identity_conflict/);
 await materializeEnvironmentContext({...dto,revision:2,api_connections:[]},options);
 await assert.rejects(readFile(join(publicDir,'api',id+'.md')),error=>error.code==='ENOENT');
 for(const connections of [[{...connection,id:'../escape'}],Array(9).fill(connection),[{...connection,documentation_base64:Buffer.alloc(32769).toString('base64')}]] )assert.throws(()=>renderEnvironmentContext({...dto,api_connections:connections}));
});

test('API guidance shows Bearer and Basic forms, explains 401 and absent tools, and grows by at most three sentences',()=>{
 const connection={id:'api-'+'3'.repeat(32),name:'Logs',base_url:'https://logs.example/api',revision:1,documentation_base64:Buffer.from('# Logs\n').toString('base64')};
 const {md}=renderEnvironmentContext({...dto,api_connections:[connection]});
 const examples=md.match(/^curl .*$/gm);
 const basicAuthFlag="-u";
 assert.deepEqual(examples,[`curl --unix-socket /run/pandbox/api.sock -H 'Authorization: Bearer {{TOKEN}}' 'http://${connection.id}/status'`,`curl --unix-socket /run/pandbox/api.sock ${basicAuthFlag} '{{TOKEN}}:<password>' 'http://${connection.id}/status'`]);
 assert.match(md,/scheme differs per connection and its Documentation names it/);assert.match(md,/HTTP Basic put the marker inside -u/);
 assert.match(md,/401 means a wrong scheme or token, so check the Documentation before treating the service as unavailable/);
 assert.match(md,/tools that are absent here, such as MCP servers, reach the same service through these connections/);
 const prose=md.split('\n').find(line=>line.startsWith('Use ordinary HTTP'));
 assert.equal(prose.split(/(?<=\.) (?=[A-Z])/).length,7,'four existing sentences plus at most three');
});

test('Git access states only materialized sources and only installed, authenticated CLIs',()=>{
 const both=renderEnvironmentContext({...dto,git_access:[{source:'gitlab',host:'gitlab.example:8443',cli:'glab'},{source:'github',host:'github.com',cli:'gh'}]});
 assert.match(both.guide,/Git access: GitLab \(gitlab\.example:8443\), GitHub \(github\.com\); git, glab and gh are already authenticated\./);
 assert.ok(Buffer.byteLength(both.guide)<=1536);
 assert.equal(renderEnvironmentGuide(both.json),both.guide);
 assert.match(both.md,/## Git access\n\n- GitLab: gitlab\.example:8443; git and glab authenticated at provisioning\n- GitHub: github\.com; git and gh authenticated at provisioning/);
 // A GitHub repository in a profile without github-cli promises git only.
 const gitOnly=renderEnvironmentContext({...dto,git_access:[{source:'github',host:'github.com'}]});
 assert.match(gitOnly.guide,/Git access: GitHub \(github\.com\); git is already authenticated\./);
 assert.doesNotMatch(gitOnly.guide,/\bgh\b|glab/);
 // A CLI that does not belong to its source is never promised.
 assert.doesNotMatch(renderEnvironmentContext({...dto,git_access:[{source:'github',host:'github.com',cli:'glab'}]}).guide,/glab/);
 for(const git_access of [undefined,[]]) {
  const none=renderEnvironmentContext({...dto,git_access});
  assert.doesNotMatch(none.guide,/Git access/);assert.match(none.md,/## Git access\n\nNone/);
 }
 assert.throws(()=>renderEnvironmentContext({...dto,git_access:'github'}),/environment_context_invalid/);
 // A context persisted before git_access existed still renders its guide.
 const old=JSON.parse(renderEnvironmentContext(dto).json);delete old.git_access;
 assert.doesNotMatch(renderEnvironmentGuide(JSON.stringify(old)),/Git access/);
});

test('Git identity states the author provisioning wrote, next to Git access',()=>{
 const git_identity={name:'Claude Code via Pandbox',email:'bot@example.com'};
 const both=renderEnvironmentContext({...dto,git_access:[{source:'github',host:'github.com',cli:'gh'}],git_identity});
 assert.match(both.md,/## Git access\n\n- GitHub: github\.com; git and gh authenticated at provisioning\n- Git identity: `Claude Code via Pandbox <bot@example\.com>` \(global Git config; a repository's own user\.name and user\.email override it\)\n\n## Project preparation/);
 assert.deepEqual(JSON.parse(both.json).git_identity,git_identity);
 // The guide is unchanged, so a refresh from environment.json renders the same block.
 assert.doesNotMatch(both.guide,/identity|bot@example/);
 assert.equal(renderEnvironmentGuide(both.json),both.guide);
 // A sandbox without Git access still states its author instead of None.
 const identityOnly=renderEnvironmentContext({...dto,git_identity:{name:'Pandbox Agent',email:'agent@pandbox.invalid'}});
 assert.match(identityOnly.md,/## Git access\n\n- Git identity: `Pandbox Agent <agent@pandbox\.invalid>` \(global Git config/);
 // Every value the server accepts is stated exactly as Git writes it.
 for(const identity of [{name:'github-actions[bot]',email:'41898282+github-actions[bot]@users.noreply.github.com'},{name:'Team #1 *x* {y} \\z',email:'team+1@example.com'}]) {
  const rendered=renderEnvironmentContext({...dto,git_identity:identity});
  assert.deepEqual(JSON.parse(rendered.json).git_identity,identity);
  assert.ok(rendered.md.includes('- Git identity: `'+identity.name+' <'+identity.email+'>` (global'),rendered.md);
 }
 // A backtick in a value lengthens the code span fence instead of closing it.
 assert.ok(renderEnvironmentContext({...dto,git_identity:{name:'a`b',email:'c@d'}}).md.includes('- Git identity: ``a`b <c@d>`` (global'));
 assert.ok(renderEnvironmentContext({...dto,git_identity:{name:'`a',email:'c@d'}}).md.includes('- Git identity: `` `a <c@d> `` (global'));
 // Control characters cannot start a new Markdown line.
 const controlled=renderEnvironmentContext({...dto,git_identity:{name:'Ana\n## Injected',email:'a@b'}});
 assert.equal(JSON.parse(controlled.json).git_identity.name,'Ana ## Injected');
 assert.doesNotMatch(controlled.md,/^## Injected/m);
 // An older context has no identity: nothing is stated or serialized.
 const old=renderEnvironmentContext(dto);
 assert.doesNotMatch(old.md,/Git identity/);assert.equal(Object.hasOwn(JSON.parse(old.json),'git_identity'),false);
 for(const invalid of [null,'Pandbox Agent',[],{name:'Pandbox Agent'},{name:1,email:'a@b'}])assert.throws(()=>renderEnvironmentContext({...dto,git_identity:invalid}),/environment_context_invalid/);
});
