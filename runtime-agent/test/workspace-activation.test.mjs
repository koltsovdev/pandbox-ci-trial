import assert from 'node:assert/strict';
import { mkdtemp, mkdir, writeFile, rm, symlink } from 'node:fs/promises';
import { spawnSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
const { mergeActivation, shellProjection } = await import(process.env.PANDBOX_TEST_ACTIVATION_MODULE ?? '../../internal/tools/workspace_activation.mjs');
const { verifyWorkspace, runWorkspaceCommand, installedRecord, validateGoConfiguration } = await import(process.env.PANDBOX_TEST_VERIFICATION_MODULE ?? '../../internal/tools/workspace_verify.mjs');
import { buildProcessSpec, loadProcessProfile } from '../src/process-spec.mjs';

const base = { version:1, id:'sandbox-user-v1', user:'sandbox', uid:1000, gid:1000, groups:[], home:'/home/sandbox', shell:'/bin/bash', locale:'C.UTF-8', path:'/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin', environment:{TMPDIR:'/workspace/.pandbox-tmp', CODEX_HOME:'/home/sandbox/.codex'} };
const nodeBin='/opt/pandbox/environment/data/installs/node/18.20.8/bin';

test('activation uses native layout, isolates builder environment and exports browser consistently', async()=>{
 const profile=mergeActivation(base,{PATH:`${nodeBin}:${nodeBin}:/tmp/worker:/usr/bin`, HOME:'/root',CI_JOB_TOKEN:'secret',MISE_DATA_DIR:'/worker/data',GOROOT:'/opt/pandbox/environment/data/installs/go/1.19.13'},true);
 assert.equal(profile.path,`${nodeBin}:/opt/pandbox/environment/browser/node_modules/.bin:${base.path}`);
 assert.equal(profile.environment.HOME,undefined);assert.equal(profile.environment.CI_JOB_TOKEN,undefined);assert.equal(profile.environment.MISE_DATA_DIR,undefined);
 assert.equal(profile.environment.GOROOT,'/opt/pandbox/environment/data/installs/go/1.19.13');
 const loaded=await loadProcessProfile('',profile);
 for(const mode of ['terminal','execution','initializer']){
  const spec=buildProcessSpec(loaded,{mode,resourceID:mode,operationFingerprint:'a'.repeat(64),argv:['env'],cwd:'/workspace/repo'});
  assert.equal(spec.profile_digest,loaded.digest);assert(spec.environment.includes(`PATH=${profile.path}`));assert(spec.environment.includes('PLAYWRIGHT_BROWSERS_PATH=/opt/pandbox/environment/browsers'));
 }
 for(const provider of [{PATH:'/opt/pandbox/environment/a/../escape'}, {PATH:nodeBin,BAD:'nul\0'}, {PATH:nodeBin,GOROOT:'/tmp/compiler'}, {'bad-name':'bad'}]) assert.throws(()=>mergeActivation(base,provider));
 assert.equal(mergeActivation(base,{}).environment.PLAYWRIGHT_BROWSERS_PATH,undefined);
});

test('layout-sensitive npm works via generated native PATH; flattening is a negative control',async()=>{
 const directory=await mkdtemp(join(tmpdir(),'pandbox-layout-'));
 try {
  const native=join(directory,'native/bin'),alias=join(directory,'alias');await mkdir(native,{recursive:true});await mkdir(alias);
  await writeFile(join(native,'npm'),'#!/bin/bash\ncat "$(dirname "${BASH_SOURCE[0]}")/npm-cli.js"\n',{mode:0o755});await writeFile(join(native,'npm-cli.js'),'layout-ok\n');
  await symlink(join(native,'npm'),join(alias,'npm'));
  const generated=mergeActivation(base,{PATH:nodeBin});
  // Relocate only fixture files, keeping the generator's ordering/layout.
  const fixture={...generated,path:generated.path.replace(nodeBin,native)};
  await writeFile(join(directory,'profile.sh'),shellProjection(fixture));
  const script=`PATH=/usr/bin:/bin; . '${directory}/profile.sh'; . '${directory}/profile.sh'; npm; printf '%s' "$PATH"`;
  const good=spawnSync('/bin/bash',['--noprofile','--norc','-c',script],{env:{},encoding:'utf8'});
  assert.equal(good.status,0,good.stderr);assert.equal(good.stdout,`layout-ok\n${fixture.path}`);
  const bad=spawnSync('/bin/bash',['--noprofile','--norc','-c','npm'],{env:{PATH:`${alias}:/usr/bin:/bin`},encoding:'utf8'});assert.notEqual(bad.status,0);assert.match(bad.stderr,/npm-cli.js/);
 }finally{await rm(directory,{recursive:true,force:true});}
});

test('shell projection quotes provider values and preserves explicit PATH overrides',()=>{
 const profile=mergeActivation(base,{PATH:nodeBin,CUSTOM:"value with ' quote $(printf unexpected)"});
 const result=spawnSync('/bin/bash',['--noprofile','--norc','-c',`${shellProjection(profile)}\nprintf '%s\\n' "$PATH" "$CUSTOM"`],{env:{PANDBOX_PROCESS_PATH_OVERRIDE:'/custom/bin'},encoding:'utf8'});
 assert.equal(result.status,0,result.stderr);assert.equal(result.stdout,`/custom/bin\n${profile.environment.CUSTOM}\n`);
});

test('browser package without public CLI is rejected by consumer verification',()=>{
 const result=verifyWorkspace({digest:'a'.repeat(64)},[{id:'playwright-public-browser',component:'Playwright',version:'1.60.0'}]);
 assert.equal(result.checks[0].status,'failed');assert.match(result.checks[0].reason,/public playwright command/);
});

test('production Codex launcher passes the canonical profile to a child command (fixture boundary)',async()=>{
 const directory=await mkdtemp(join(tmpdir(),'pandbox-codex-env-'));
 try{
  await writeFile(join(directory,'codex'),'#!/bin/bash\nexec /bin/bash --noprofile --norc -c \'test "$MONGO_URL" = mongodb://mongo:27017/pandbox; test "$PLAYWRIGHT_BROWSERS_PATH" = /opt/pandbox/environment/browsers; node --version; printf "codex-child-env-ok\\n"\'\n',{mode:0o755});
  const profile=await loadProcessProfile('',{...mergeActivation(base,{PATH:nodeBin},true),path:`${directory}:/opt/pandbox/tools/bin:/usr/local/bin:/usr/bin:/bin`});
  const spec=buildProcessSpec(profile,{mode:'terminal',resourceID:'codex-env',operationFingerprint:'a'.repeat(64),argv:['/bin/bash'],cwd:directory,defaultEnvironment:{MONGO_URL:'mongodb://mongo:27017/pandbox'}});
  const environment=Object.fromEntries(spec.environment.map(entry=>{const i=entry.indexOf('=');return [entry.slice(0,i),entry.slice(i+1)]}));
  // CI exercises the shipped launcher; local execution reads the same source.
  const launcher=process.env.PANDBOX_CODEX_E2E_LAUNCHER ?? new URL('../../images/sandbox-base/pandbox-codex-launch',import.meta.url).pathname;
  const result=spawnSync('/bin/bash',[launcher],{cwd:directory,env:environment,encoding:'utf8',timeout:5000});
  assert.equal(result.status,0,result.stderr);assert.match(result.stdout,/codex-child-env-ok/);
 }finally{await rm(directory,{recursive:true,force:true});}
});


test('workspace command failures retain bounded stderr and deadline is infrastructure', () => {
 assert.throws(() => runWorkspaceCommand([process.execPath, '-e', 'console.error("fixture-command-stderr");process.exit(7)']), error => {
  assert.match(error.message, /exit 7/); assert.equal(error.diagnostic.trim(), 'fixture-command-stderr'); assert.equal(error.infrastructure, false); return true;
 });
 assert.throws(() => runWorkspaceCommand([process.execPath, '-e', 'setInterval(() => {}, 1000)'], undefined, 30), error => {
  assert.equal(error.infrastructure, true); return true;
 });
});

test('an empty Go check and an unknown check cannot claim verification', () => {
 for (const check of [{id:'installed:go',component:'go',version:'1.19.13'}, {id:'unknown',component:'unknown'}]) {
  const result=verifyWorkspace({digest:'a'.repeat(64)},[check]);
  assert.notEqual(result.checks[0].status,'verified');
 }
});

test('Go caches are user-owned policy, builder CGO and compiler overrides do not leak',async()=>{
 const goBin='/opt/pandbox/environment/data/installs/go/1.19.13/bin';
 const profile=mergeActivation(base,{PATH:goBin,GOROOT:goBin.slice(0,-4),GOCACHE:'/tmp/build-cache',GOMODCACHE:'/root/mod',GOPATH:'/root/go',CGO_ENABLED:'0',CC:'/tmp/cc',GOENV:'/tmp/goenv',GOTOOLCHAIN:'auto'});
 assert.equal(profile.environment.GOCACHE,'/home/sandbox/.cache/go-build');
 assert.equal(profile.environment.GOMODCACHE,'/home/sandbox/go/pkg/mod');
 assert.equal(profile.environment.GOPATH,'/home/sandbox/go');
 for(const key of ['CGO_ENABLED','CC','GOENV','GOTOOLCHAIN'])assert.equal(profile.environment[key],undefined);
 const loaded=await loadProcessProfile('',profile);
 for(const mode of ['terminal','execution','initializer']) {
  const spec=buildProcessSpec(loaded,{mode,resourceID:mode,operationFingerprint:'b'.repeat(64),argv:['go','test','-race'],cwd:'/workspace/repo'});
  assert(spec.environment.includes('GOCACHE=/home/sandbox/.cache/go-build'));
  assert(!spec.environment.some(value=>value.startsWith('CGO_ENABLED=')));
 }
 const overridden=buildProcessSpec(loaded,{mode:'execution',resourceID:'override',operationFingerprint:'b'.repeat(64),argv:['go','test'],cwd:'/workspace/repo',environment:{CGO_ENABLED:'0'}});
 assert(overridden.environment.includes('CGO_ENABLED=0'));
});

test('missing, malformed and downgraded Go workflow checks fail explicitly',()=>{
 for(const check of [{id:'go-native-workflow',component:'Go',version:'1.19.13'}, {id:'installed:go',component:'Go',backend:'core:go',version:'1.19.13'}, {id:'installed:custom',component:'custom',version:'1'}, {id:'installed:codex',component:'Codex'}]) {
  const result=verifyWorkspace({digest:'a'.repeat(64)},[check]);
  assert.equal(result.checks[0].status,'failed');assert(result.checks[0].reason.length>0);
 }
});

test('GitHub CLI is launch-checked like glab, never verified by metadata alone',()=>{
 // Without its gh command the check has no handler, so metadata cannot pass it.
 for(const check of [{id:'installed:github-cli',component:'github-cli',backend:'aqua:cli/cli',version:'2.83.0'},{id:'installed:gitlab-cli',component:'gitlab-cli',version:'1.116.0'}]) {
  const result=verifyWorkspace({digest:'a'.repeat(64)},[check]);
  assert.equal(result.checks[0].status,'failed');assert.match(result.checks[0].reason,/no implemented handler/);
 }
});

test('generic installation checks require actual frozen installed-version metadata',()=>{
 const check={id:'installed:custom',component:'custom',backend:'aqua:example/custom',version:'1.2'};
 const record={id:check.id,backend:check.backend,version:'1.2',path:'/opt/pandbox/environment/data/installs/custom/1.2'};
 assert.deepEqual(installedRecord(check,[record]),record);
 for(const records of [[],[{...record,version:'1.3'}],[{...record,backend:'npm:custom'}],[{...record,path:'/tmp/custom'}],[{...record,path:record.path+'/../other'}]])assert.throws(()=>installedRecord(check,records));
});

test('the verifier names each check before it starts and stops after a failed one',()=>{
 const lines=[];
 const result=verifyWorkspace({digest:'a'.repeat(64)},[{id:'unimplemented-a',component:'A'},{id:'unimplemented-b',component:'B'}],line=>lines.push(line));
 assert.equal(result.checks[0].status,'failed');
 assert.deepEqual(lines,['PANDBOX_WORKSPACE_PROBE check_started=unimplemented-a']);
});

test('absent and duplicated checks cannot produce a successful empty result',()=>{
 for(const checks of [[],null,[null],[{id:'process-profile'},{id:'process-profile'}]])assert.equal(verifyWorkspace({digest:'a'.repeat(64)},checks).checks[0].status,'failed');
});

test('Go configuration rejects disabled CGO, missing compiler, mismatched caches and scratch with precise reasons',()=>{
 const expected={platform:'linux/amd64',root:'/opt/pandbox/environment/data/installs/go/1.19.13',tmpdir:'/workspace/.pandbox-tmp'};
 // This pure configuration fixture needs only an existing executable; the
 // base image deliberately has no compiler. Real compilation is Docker-owned.
 const good={GOOS:'linux',GOARCH:'amd64',GOROOT:expected.root,CGO_ENABLED:'1',CC:process.execPath,GOCACHE:'/home/sandbox/.cache/go-build',GOMODCACHE:'/home/sandbox/go/pkg/mod',GOPATH:'/home/sandbox/go',GOTMPDIR:''};
 for(const [change,reason] of [[{CGO_ENABLED:'0'},'workspace_go_cgo_disabled'],[{CC:'pandbox-missing-cc'},'workspace_go_compiler_missing'],[{GOARCH:'arm64'},'workspace_go_toolchain_mismatch'],[{GOCACHE:'/tmp/builder'},'workspace_go_cache_invalid'],[{GOTMPDIR:'/tmp'},'workspace_go_scratch_invalid']]) {
  assert.throws(()=>validateGoConfiguration({...good,...change},expected),error=>error.reasonCode===reason);
 }
});
