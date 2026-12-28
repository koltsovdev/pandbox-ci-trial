import { spawnSync } from 'node:child_process';
import { mkdtempSync, writeFileSync, mkdirSync, existsSync, statSync, rmSync, readFileSync, accessSync, constants } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

function command(name) {
  const candidates=name.startsWith('/')?[name]:(process.env.PATH ?? '').split(':').map(directory => join(directory, name));
  return candidates.find(path => { try { return statSync(path).isFile() && (statSync(path).mode & 0o111) !== 0; } catch { return false; } });
}
export function runWorkspaceCommand(argv, cwd, timeout = 25_000, environment = process.env) {
  const result = spawnSync(argv[0], argv.slice(1), { cwd, env: environment, encoding: 'utf8', timeout, killSignal: 'SIGKILL', maxBuffer: 16_384 });
  if (result.error || result.status !== 0) { const error = new Error(`${argv[0]} could not start or complete (exit ${result.status ?? 'unknown'})`); error.infrastructure = result.error?.code === 'ETIMEDOUT'; error.exit = result.status; error.diagnostic = (result.stderr ?? '').slice(0, 2048); throw error; }
  return result.stdout.trim();
}
// The Claude probe prints one cause line on stderr and exits with 75 when a
// step missed its fixed time window. Report that cause, not the generic node
// exit text, and treat timing failures as temporary infrastructure failures.
const CLAUDE_PROBE_CAUSE = 'Claude artifact behavior could not be verified: ';
const CLAUDE_PROBE_TIMEOUT_EXIT = 75;
export function claudeProbeFailure(error) {
 const cause=(error.diagnostic ?? '').split('\n').map(line=>line.trim()).filter(line=>line.startsWith(CLAUDE_PROBE_CAUSE)).pop();
 const timing=error.infrastructure===true || error.exit===CLAUDE_PROBE_TIMEOUT_EXIT;
 const failure=new Error(cause ?? (error.infrastructure ? 'Claude artifact probe did not finish within its time limit' : error.message));
 failure.infrastructure=timing;
 failure.reasonCode=timing ? 'workspace_claude_probe_timeout' : 'workspace_claude_behavior_mismatch';
 failure.exit=error.exit;
 failure.diagnostic=error.diagnostic;
 return failure;
}
// The probe's verdict reports how its temporary HOME was removed. Only these
// metadata fields reach the installed:claude evidence, which the tool worker
// logs as claude_probe_home_cleanup; no path or stderr text is carried.
export function probeHomeCleanup(report) {
 if (report?.status!=='removed' && report?.status!=='failed') return {};
 const stopped=Number.isSafeInteger(report.stopped_processes) && report.stopped_processes>=0 ? report.stopped_processes : 0;
 const code=/^(E[A-Z0-9]{1,30}|unknown)$/.test(report.code ?? '') ? report.code : 'unknown';
 return { probe_home_cleanup: report.status, probe_home_stopped_processes: stopped, ...(report.status==='failed' ? { probe_home_cleanup_code: code } : {}) };
}
export const goFixture = {
 'go.mod': 'module pandbox.local/go-probe\ngo 1.16\n',
 'main.go': 'package main\nimport "fmt"\nfunc main() { fmt.Println("go-native-ok", nativeAbs(-7)) }\n',
 'native.go': 'package main\n/*\n#include <stdlib.h>\n*/\nimport "C"\nfunc nativeAbs(n int) int { return int(C.abs(C.int(n))) }\n',
 'main_test.go': 'package main\nimport "testing"\nfunc TestNative(t *testing.T) { if nativeAbs(-7) != 7 { t.Fatal("native libc call failed") } }\n',
};
export function installedRecord(check,records,root='/opt/pandbox/environment') {
 if (!check.backend || !check.version) throw new Error('installation check requires frozen backend and version');
 const record=records.find(record=>record.id===check.id && record.backend===check.backend && record.version===check.version);
 if (!record || !record.path.startsWith(root+'/data/installs/') || resolve(record.path)!==record.path) throw new Error('frozen installation metadata does not match');
 return record;
}
function installation(check,profile,unit) {
 const root=unit || '/opt/pandbox/environment';
 const record=installedRecord(check,JSON.parse(readFileSync(join(root,'installed.json'),'utf8')),root);
 const metadata=statSync(record.path);
 if (!metadata.isDirectory() || metadata.uid!==0 || metadata.mode&0o022) throw new Error('installation is not immutable');
 accessSync(record.path,constants.R_OK|constants.X_OK);
 const activated=profile.path.split(':').filter(path=>unit ? path===join(unit,'bin') : path===record.path || path.startsWith(record.path+'/'));
 if (!activated.length) throw new Error('installation is not activated');
 for (const path of activated) accessSync(path,constants.R_OK|constants.X_OK);
 return record;
}
function goFailure(message,reasonCode) {const error=new Error(message);error.reasonCode=reasonCode;return error;}
export function validateGoConfiguration(config,{platform,root,tmpdir}) {
 if(`${config.GOOS}/${config.GOARCH}`!==platform || config.GOROOT!==root)throw goFailure('Go is not using the selected native toolchain','workspace_go_toolchain_mismatch');
 if(config.CGO_ENABLED!=='1')throw goFailure('CGO is disabled for the selected Go toolchain','workspace_go_cgo_disabled');
 if(typeof config.CC!=='string' || !command(config.CC.split(/\s+/)[0]))throw goFailure('configured C compiler is unavailable','workspace_go_compiler_missing');
 for(const [name,path] of [['GOCACHE','/home/sandbox/.cache/go-build'],['GOMODCACHE','/home/sandbox/go/pkg/mod'],['GOPATH','/home/sandbox/go']]) {
  if(config[name]!==path)throw goFailure(`Go ${name} differs from the user process profile`,'workspace_go_cache_invalid');
 }
 if(tmpdir!=='/workspace/.pandbox-tmp' || (config.GOTMPDIR && config.GOTMPDIR!==tmpdir))throw goFailure('Go temporary directory is not executable private scratch','workspace_go_scratch_invalid');
}
function verifyGo(check, profile, deadline, unit) {
 const started=Date.now(), steps=[];
 const offline={...process.env,GOPROXY:'off',GOSUMDB:'off',GOTOOLCHAIN:'local',GOFLAGS:''};
 let stage='identity';
 const run=(argv,cwd,env=offline)=>{
  const remaining=deadline-Date.now();
  if(remaining<=0){const error=new Error('Go verification deadline exhausted');error.infrastructure=true;throw error;}
  const time=Date.now();let exit=0;
  try {return runWorkspaceCommand(argv,cwd,remaining,env);}
  catch(error){exit=error.exit??'unavailable';throw error;}
  finally {console.error(`PANDBOX_WORKSPACE_STAGE component=go version=${check.version} stage=${stage} duration_ms=${Date.now()-time} exit=${exit}`);}
 };
 let directory;
 try {
  if(process.getuid()!==1000)throw new Error('Go workflow must run as UID 1000');
  const record=installation(check,profile,unit);
  if(command('go')!==join(unit || record.path,'bin/go'))throw new Error('Go command is not the selected installation');
  const platform=`${process.platform}/${process.arch==='x64'?'amd64':process.arch}`;
  if(run(['go','version'])!==`go version go${check.version} ${platform}`)throw goFailure('Go version or native platform differs from frozen selection','workspace_go_version_mismatch');
  steps.push(stage);stage='configuration';
  const config=JSON.parse(run(['go','env','-json','GOOS','GOARCH','GOROOT','CGO_ENABLED','CC','GOCACHE','GOMODCACHE','GOPATH','GOTMPDIR']));
  validateGoConfiguration(config,{platform,root:record.path,tmpdir:process.env.TMPDIR});
  for(const path of [config.GOCACHE,config.GOMODCACHE,config.GOPATH]) {
   try {mkdirSync(path,{recursive:true,mode:0o700});const metadata=statSync(path);if(metadata.uid!==1000 || metadata.gid!==1000 || (metadata.mode&0o022))throw new Error("unsafe cache ownership");accessSync(path,constants.R_OK|constants.W_OK|constants.X_OK);}
   catch(error){error.message='Go user cache is not writable';error.reasonCode='workspace_go_cache_unwritable';throw error;}
  }
  steps.push(stage);
  directory=mkdtempSync(join(process.env.TMPDIR,'pandbox-go-'));
  for(const [name,source] of Object.entries(goFixture))writeFileSync(join(directory,name),source,{mode:0o600});
  // Only this offline stdlib fixture is isolated from project downloads and
  // automatic toolchain selection. No CGO, compiler, PATH or cache repair.
  stage='compile';run(['go','build','-o','probe','.'],directory,offline);steps.push(stage);
  stage='run';if(run([join(directory,'probe')],directory)!=='go-native-ok 7')throw new Error('compiled binary returned unexpected output');steps.push(stage);
  stage='test';const normal=run(['go','test','-count=1','.'],directory,offline);if(!/^ok\s+pandbox.local\/go-probe\b/m.test(normal))throw new Error('Go test did not execute the fixture');steps.push(stage);
  stage='race';const race=run(['go','test','-race','-count=1','.'],directory,offline);if(!/^ok\s+pandbox.local\/go-probe\b/m.test(race))throw new Error('Go race test did not execute the fixture');steps.push(stage);
  return {steps,uid:process.getuid(),duration_ms:Math.max(1,Date.now()-started)};
 } catch(error) {error.message=`Go ${stage}: ${error.message}`;throw error;}
 finally {if(directory)rmSync(directory,{recursive:true,force:true});}
}
function pythonFailure(message, reasonCode, infrastructure=false) {
 const error=new Error(message);error.reasonCode=reasonCode;error.infrastructure=infrastructure;return error;
}
function pythonStageRunner(deadline) {
 return (argv,cwd,stage,reasonCode)=>{
  const remaining=deadline-Date.now();
  if(remaining<=0)throw pythonFailure('Python verification exceeded its time limit','workspace_python_timeout',true);
  try{return runWorkspaceCommand(argv,cwd,Math.max(1,Math.min(25_000,remaining)));}
  catch(error){throw pythonFailure(`Python ${stage} check failed`,error.infrastructure?'workspace_python_timeout':reasonCode,error.infrastructure===true);}
 };
}
function verifyPythonInterpreter(check, profile, run, unit) {
 if(process.getuid()!==1000)throw pythonFailure('Python verification requires UID 1000','workspace_python_identity_invalid');
 if(!process.env.TMPDIR || !existsSync(process.env.TMPDIR) || process.env.TMPDIR!=='/workspace/.pandbox-tmp')throw pythonFailure('Python verification requires the configured writable temporary directory','workspace_python_scratch_invalid');
 const record=installation(check,profile,unit);
 for(const name of ['python','python3']){
  const path=command(name);
  if(!path || !(unit ? path===join(unit,'bin',name) : resolve(path).startsWith(record.path+'/')))throw pythonFailure(`${name} is not from the selected Python installation`,'workspace_python_interpreter_missing');
  if(run([name,'--version'],process.cwd(),'interpreter','workspace_python_interpreter_failed')!==`Python ${check.version}`)throw pythonFailure(`${name} version differs from the frozen selection`,'workspace_python_version_mismatch');
 }
}
function verifyPythonPackages(run, steps) {
 run(['python','-m','pip','--version'],process.cwd(),'pip','workspace_python_pip_unavailable');
 steps.push('pip');
 const standard=run(['python','-c','import hashlib,ssl,sys; assert ssl.create_default_context(); assert hashlib.sha256(b"pandbox").hexdigest(); print("pandbox-python-stdlib-ok",sys.version_info.major)'],process.cwd(),'standard-library','workspace_python_ssl_unavailable');
 if(!standard.startsWith('pandbox-python-stdlib-ok 3'))throw pythonFailure('Python standard-library verification failed','workspace_python_ssl_unavailable');
 steps.push('standard-library');
}
function verifyPythonVirtualEnvironment(directory, run, steps) {
 if(statSync(directory).uid!==1000 || (statSync(directory).mode&0o077)!==0)throw pythonFailure('Python scratch directory is not private to the user','workspace_python_scratch_invalid');
 const venv=join(directory,'venv');
 run(['python','-m','venv',venv],directory,'venv','workspace_python_venv_unavailable');
 steps.push('venv');
 const venvPython=join(venv,'bin','python');
 run([venvPython,'-m','pip','--version'],directory,'venv-pip','workspace_python_venv_unavailable');
 const fixture=join(directory,'fixture.py');
 writeFileSync(fixture,'import ssl, sys\nassert ssl.create_default_context()\nprint("pandbox-python-venv-ok", sys.prefix != sys.base_prefix)\n',{mode:0o600});
 if(run([venvPython,fixture],directory,'venv-fixture','workspace_python_venv_unavailable')!=='pandbox-python-venv-ok True')throw pythonFailure('Python virtual-environment fixture failed','workspace_python_venv_unavailable');
 steps.push('venv-fixture');
}
function verifyPython(check, profile, deadline, unit) {
 const started=Date.now(),steps=[],run=pythonStageRunner(deadline);
 verifyPythonInterpreter(check,profile,run,unit);
 steps.push('identity','interpreter');
 verifyPythonPackages(run,steps);
 const directory=mkdtempSync(join(process.env.TMPDIR,'pandbox-python-'));
 try {
  verifyPythonVirtualEnvironment(directory,run,steps);
  return {steps,uid:process.getuid(),duration_ms:Math.max(1,Date.now()-started)};
 } finally {rmSync(directory,{recursive:true,force:true});}
}
// A marker before each check names the last one started when a deadline
// ends the verifier without its result (see process-profile-exec.mjs).
export function verifyWorkspace(profile, checks, report = line => console.error(line), unit = '') {
  if (!Array.isArray(checks) || !checks.length || checks.some(check=>!check || typeof check.id!=='string') || new Set(checks.map(check=>check.id)).size!==checks.length) {
    return {profile_digest:profile.digest,checks:[{id:'invalid-check-contract',component:'Workspace',status:'failed',reason:'workspace checks are missing, malformed or duplicated'}]};
  }
  const results = [];
  const deadline=Date.now()+180_000;
  const run=(argv,cwd)=>runWorkspaceCommand(argv,cwd,Math.max(1,Math.min(25_000,deadline-Date.now())));
  for (const check of checks) {
    report(`PANDBOX_WORKSPACE_PROBE check_started=${check.id}`);
    try {
      let evidence={};
      if (check.id === 'process-profile') {
        if (process.getuid() !== 1000 || process.cwd() !== '/workspace/repo' || process.env.PATH !== profile.path || process.env.NODE_PATH) throw new Error('user process does not match process profile');
        for (const directory of profile.path.split(':')) if (!existsSync(directory) || !statSync(directory).isDirectory()) throw new Error('activation bin directory is missing');
      } else if (check.id === 'go-native-workflow') {
        evidence=verifyGo(check,profile,deadline,unit);
      } else if (check.id === 'python-public-workflow') {
        evidence=verifyPython(check,profile,deadline,unit);
      } else if (check.id === 'node-public-commands') {
        installation(check,profile,unit);
        for (const name of ['node', 'npm', 'npx']) {
          const path = command(name);
          if (unit ? path!==join(unit,'bin',name) : !path?.startsWith('/opt/pandbox/environment/data/installs/') || !path.includes(`/${check.version}/`)) throw new Error(`${name} is not from selected Node installation`);
        }
        if (run(['node', '--version']) !== `v${check.version}`) throw new Error('Node version differs from frozen selection');
        run(['npm', '--version']); run(['npx', '--version']);
        const directory = mkdtempSync(join(process.env.TMPDIR, 'pandbox-npm-'));
        try {
          mkdirSync(join(directory, 'package'));
          writeFileSync(join(directory, 'package/package.json'), JSON.stringify({ name: 'pandbox-local-fixture', version: '1.0.0', bin: { 'pandbox-local-fixture': 'cli.js' } }));
          writeFileSync(join(directory, 'package/cli.js'), '#!/usr/bin/env node\nconsole.log("npm-local-ok")\n', { mode: 0o755 });
          writeFileSync(join(directory, 'package.json'), JSON.stringify({ name: 'pandbox-npm-probe', version: '1.0.0', dependencies: { 'pandbox-local-fixture': 'file:./package' } }));
          run(['npm', 'install', '--package-lock-only', '--offline', '--ignore-scripts', '--no-audit', '--no-fund'], directory);
          run(['npm', 'ci', '--offline', '--ignore-scripts', '--no-audit', '--no-fund'], directory);
          for (const argv of [['npm', 'exec', '--offline', '--', 'pandbox-local-fixture'], ['npx', '--no-install', 'pandbox-local-fixture']]) if (run(argv, directory) !== 'npm-local-ok') throw new Error('local npm executable failed');
        } finally { rmSync(directory, { recursive: true, force: true }); }
      } else if (check.id === 'playwright-public-browser') {
        if (command('playwright') !== (unit ? join(unit,'bin/playwright') : '/opt/pandbox/environment/browser/node_modules/.bin/playwright')) throw new Error('public playwright command is unavailable');
        if (run(['playwright', '--version']) !== `Version ${check.version}`) throw new Error('Playwright version differs from frozen selection');
        const directory = mkdtempSync(join(process.env.TMPDIR, 'pandbox-browser-'));
        try {
          writeFileSync(join(directory, 'page.html'), '<h1>pandbox-browser-ok</h1>');
          run(['playwright', 'screenshot', '--browser=chromium', '--timeout=10000', `file://${directory}/page.html`, join(directory, 'page.png')]);
          if (statSync(join(directory, 'page.png')).size < 100) throw new Error('Chromium did not produce screenshot');
        } finally { rmSync(directory, { recursive: true, force: true }); }
      } else if (['installed:codex','installed:claude','installed:gitlab-cli','installed:github-cli'].includes(check.id) && check.command) {
        installation(check,profile,unit);
        if (unit ? command(check.command)!==join(unit,'bin',check.command) : !command(check.command)?.startsWith('/opt/pandbox/environment/data/installs/')) throw new Error(`${check.command} is unavailable in installation`);
        const version=run([check.command, '--version']);
        if(unit && check.id==='installed:codex' && version!==`codex-cli ${check.version}`)throw new Error('Codex version differs from frozen selection');
        if(check.id==='installed:claude') {
          const began=Date.now();
          let output;
          try {output=runWorkspaceCommand(['/usr/local/bin/node','/opt/pandbox/runtime/claude-capability-probe.mjs',command('claude')],process.cwd(),Math.max(1,Math.min(80_000,deadline-Date.now())));}
          catch(error){throw claudeProbeFailure(error);}
          const roles=JSON.parse(output);
          const required=['auth_status','credentials','headless','resume','hooks','history','recap','plain_tui'];
          if(required.some(role=>roles[role]?.status!=='verified'))throw new Error('Claude behavior is not supported by this version');
          evidence={steps:required,uid:process.getuid(),duration_ms:Math.max(1,Date.now()-began),...probeHomeCleanup(roles.home_cleanup)};
        }
      }
      else if (check.id?.startsWith('installed:') && !['installed:go','installed:node','installed:codex','installed:claude','installed:gitlab-cli','installed:github-cli','installed:python'].includes(check.id)) {
        installation(check,profile,unit);
      } else { throw goFailure('workspace check has no implemented handler','workspace_check_unimplemented'); }
      results.push({ ...check, ...evidence, status: 'verified' });
    } catch (error) {
      results.push({ ...check, status: error.infrastructure ? 'probe_error' : 'failed', reason: `${check.component} ${check.version ?? ''}: ${error.message}`.trim(), ...(error.reasonCode ? {reason_code:error.reasonCode}:{}), ...(error.diagnostic ? { diagnostic: error.diagnostic } : {}) });
      break;
    }
  }
  return { profile_digest: profile.digest, checks: results };
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const { loadProcessProfile } = await import('/opt/pandbox/runtime/process-spec.mjs');
  const profile = await loadProcessProfile('/opt/pandbox/runtime/process-profile.json');
  const result = verifyWorkspace(profile, JSON.parse(process.argv[2]));
  const { readFile } = await import('node:fs/promises');
  result.profile_json = await readFile('/opt/pandbox/runtime/process-profile.json', 'utf8');
  console.log('PANDBOX_WORKSPACE_VERIFICATION=' + JSON.stringify(result));
  if (result.checks.some(check => check.status !== 'verified')) process.exitCode = 1;
}
