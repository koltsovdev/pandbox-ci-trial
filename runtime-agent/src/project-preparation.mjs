import {createHash} from 'node:crypto';
import {execFile, spawn} from 'node:child_process';
import {access, lstat, mkdir, open, realpath, stat} from 'node:fs/promises';
import {constants} from 'node:fs';
import {createRequire} from 'node:module';
import {dirname, join} from 'node:path';
import {pathToFileURL} from 'node:url';
import {promisify} from 'node:util';
const exec = promisify(execFile);
export const PRIVATE_BROWSER_PATH = '/workspace/.pandbox-browsers';
export const DOWNLOAD_CACHE = '/var/cache/pandbox/npm';
export function setupError(code) {return Object.assign(new Error(code), {code});}
// Inspect only the checkout root. The selected action is frozen before execution.
export async function setupInputs(workspace, spec) {
  if (spec?.mode !== 'auto' || Object.keys(spec).some(key => key !== 'mode')) throw setupError('setup_spec_invalid');
  const cwd = await realpath(workspace);
  if (!(await stat(cwd)).isDirectory()) throw setupError('setup_directory_invalid');
  const readInput = async (name, limit) => {
    let file;
    try {file = await open(join(cwd, name), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);}
    catch (error) {if (error.code === 'ENOENT') return null; if (error.code === 'ELOOP') throw setupError('setup_input_invalid'); throw error;}
    try {
      const metadata = await file.stat();
      if (!metadata.isFile() || metadata.size > limit) throw setupError('setup_input_invalid');
      const chunks = []; let total = 0;
      for (;;) {
        const buffer = Buffer.alloc(65536), {bytesRead} = await file.read(buffer, 0, buffer.length, null);
        if (!bytesRead) break;
        total += bytesRead; if (total > limit) throw setupError('setup_input_invalid'); chunks.push(buffer.subarray(0, bytesRead));
      }
      return Buffer.concat(chunks);
    } finally {await file.close();}
  };
  const manifest = await readInput('package.json', 1 << 20);
  let lock = await readInput('npm-shrinkwrap.json', 4 << 20);
  if (!lock) lock = await readInput('package-lock.json', 4 << 20);
  let action = 'not_applicable';
  if (manifest) {
    let parsed;
    try {parsed = JSON.parse(manifest.toString()); if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error();}
    catch {throw setupError('setup_manifest_invalid');}
    if (parsed.packageManager !== undefined && (typeof parsed.packageManager !== 'string' || !/^npm(?:@[^\s]+)?$/.test(parsed.packageManager))) throw setupError('setup_method_unsupported');
    for (const name of ['yarn.lock', 'pnpm-lock.yaml', 'bun.lock', 'bun.lockb']) {
      if (await readInput(name, 4 << 20)) throw setupError('setup_method_unsupported');
    }
    if (lock) {
      try {const parsedLock = JSON.parse(lock.toString()); if (!parsedLock || typeof parsedLock !== 'object' || Array.isArray(parsedLock)) throw new Error();}
      catch {throw setupError('npm_lock_inconsistent');}
    }
    action = lock ? 'npm_ci' : 'npm_install';
  }
  const digest = data => data ? createHash('sha256').update(data).digest('hex') : '';
  const {stdout} = await exec('git', ['rev-parse', 'HEAD'], {cwd, timeout:5000, maxBuffer:1024});
  const commit = stdout.trim(); if (!/^[a-f0-9]{40,64}$/.test(commit)) throw setupError('checkout_receipt_invalid');
  return {action, commit, manifest_digest:digest(manifest), lock_digest:digest(lock), working_directory:cwd};
}
export function preparationArgv(action, cache) {
  if (!['npm_ci', 'npm_install'].includes(action)) throw setupError('setup_method_unsupported');
  return [action === 'npm_ci' ? 'ci' : 'install', '--include=dev', '--prefer-offline', '--no-audit', '--no-fund', '--cache', join(cache, 'data')];
}
export async function selectProjectBrowser(cwd, environment=process.env, privateBrowserPath=PRIVATE_BROWSER_PATH) {
  const require=createRequire(join(cwd,'package.json'));
  let entry;
  for (const name of ['playwright','@playwright/test','playwright-core']) {
    try {entry=require.resolve(name);break;}catch(error){if(error.code!=='MODULE_NOT_FOUND')throw error;}
  }
  if(!entry)return '';
  // Resolve only from this project's dependency tree, never the image CLI.
  if(!entry.startsWith(join(cwd,'node_modules')+'/'))throw setupError('project_playwright_not_local');
  const playwright=require(entry), executable=playwright.chromium?.executablePath();
  if(!executable)throw setupError('project_chromium_unavailable');
  try {await access(executable,constants.X_OK);return environment.PLAYWRIGHT_BROWSERS_PATH || '';}
  catch(error) {if(!['ENOENT','EACCES'].includes(error.code))throw error;}
  await mkdir(privateBrowserPath,{recursive:true,mode:0o700});
  const packageRoot=dirname(require.resolve('playwright-core/package.json'));
  const cli=join(packageRoot,'cli.js');await access(cli,constants.R_OK);
  const result=await run(process.execPath,[cli,'install','chromium'],{cwd,env:{...environment,PLAYWRIGHT_BROWSERS_PATH:privateBrowserPath}});
  if(result.code!==0)throw setupError('project_chromium_install_failed');
  // Re-resolve in a fresh process because Playwright caches its registry at module load.
  const check=await exec(process.execPath,['-e','const fs=require("fs");const p=require(process.argv[1]);fs.accessSync(p.chromium.executablePath(),fs.constants.X_OK)',entry],{cwd,env:{...environment,PLAYWRIGHT_BROWSERS_PATH:privateBrowserPath},timeout:5000,maxBuffer:4096});
  void check;return privateBrowserPath;
}
async function run(command,args,options) {
  return new Promise((resolve,reject)=>{const child=spawn(command,args,{...options,stdio:['ignore','inherit','pipe']});let stderr='';child.stderr.on('data',data=>{process.stderr.write(data);stderr=(stderr+data.toString()).slice(-16384)});child.once('error',reject);child.once('close',(code,signal)=>resolve({code,signal,stderr}));});
}
export async function maintainDownloadCache(cache,limitKiB=524288) {
  // A soft high-water mark. Exclusive maintenance never removes data used by an install.
  const script='test ! -L "$1/data" || exit 1; cd -P -- "$1/data" || exit 1; [ "$PWD" = "$1/data" ] || exit 1; size=$(du -sk . 2>/dev/null | cut -f1); case "$size" in ""|*[!0-9]*) exit 1;; esac; if [ "$size" -gt "$2" ]; then rm -rf -- ./_cacache ./_logs; fi';
  try {await exec('timeout',['5s','flock','-x','-w','1',join(cache,'lease'),'/bin/bash','-c',script,'pandbox-cache',cache,String(limitKiB)],{timeout:5500,maxBuffer:4096});return true;}catch{return false;}
}
export async function prepareProject(request,options={}) {
  const workspace=options.workspace??'/workspace/repo', inputs=await setupInputs(workspace,request.spec);
  if(JSON.stringify(inputs)!==JSON.stringify(request.inputs))throw setupError('setup_inputs_changed');
  const cwd=inputs.working_directory;
  if(inputs.action === 'not_applicable') return {inputs, final_inputs:inputs, browser_path:''};
  try {await exec('npm',['--version'],{cwd,timeout:5000,maxBuffer:4096});}catch(error){throw setupError(error.code==='EACCES'?'EACCES':'npm_unavailable');}
  let cache=options.cache??DOWNLOAD_CACHE;
  try {await mkdir(join(cache,'data'),{recursive:true,mode:0o700});for(const directory of [cache,join(cache,'data')]) {const meta=await lstat(directory);if(!meta.isDirectory() || meta.isSymbolicLink() || meta.uid!==process.getuid() || (meta.mode&0o077))throw setupError('npm_cache_unavailable');}await maintainDownloadCache(cache);}catch{cache=join(workspace,'.pandbox-npm-cache');await mkdir(join(cache,'data'),{recursive:true,mode:0o700});}
  const args=preparationArgv(inputs.action,cache);
  const shared=cache===(options.cache??DOWNLOAD_CACHE);
  let outcome;
  if(shared) {
    // npm owns concurrent content writes. The shared lease only excludes short eviction work.
    outcome=await run('flock',['-s','-w','5','-E','75',join(cache,'lease'),'npm',...args],{cwd,env:process.env});
    if(outcome.code===75) {
      cache=join(workspace,'.pandbox-npm-cache');await mkdir(join(cache,'data'),{recursive:true,mode:0o700});
      outcome=await run('npm',preparationArgv(inputs.action,cache),{cwd,env:process.env});
    }
  } else outcome=await run('npm',args,{cwd,env:process.env});
  if(outcome.code!==0){const diagnostic=outcome.stderr??'';throw setupError(/\bENOSPC\b/.test(diagnostic)?'ENOSPC':/\bEACCES\b/.test(diagnostic)?'EACCES':/\b(?:E401|E403)\b/.test(diagnostic)?'npm_registry_unauthorized':/\bEUSAGE\b/.test(diagnostic)?'npm_lock_inconsistent':'npm_install_failed');}
  const finalInputs=await setupInputs(workspace,request.spec);
  if (finalInputs.commit !== inputs.commit || finalInputs.manifest_digest !== inputs.manifest_digest || finalInputs.working_directory !== inputs.working_directory ||
      (inputs.action === 'npm_ci' && (finalInputs.lock_digest !== inputs.lock_digest || finalInputs.action !== inputs.action)) ||
      (inputs.action === 'npm_install' && (!finalInputs.lock_digest || finalInputs.action !== 'npm_ci'))) throw setupError('setup_inputs_changed');
  const browser_path=await selectProjectBrowser(cwd);
  const maintained=await maintainDownloadCache(cache);
  return {inputs,final_inputs:finalInputs,browser_path,cache_scope:cache===(options.cache??DOWNLOAD_CACHE)?'owner':'workspace',cache_maintenance:maintained?'confirmed':'deferred'};
}
if(process.argv[1] && import.meta.url===pathToFileURL(process.argv[1]).href) {
  try {
    if(process.argv[2]==='maintain'){console.log(JSON.stringify({cache_maintenance:await maintainDownloadCache(DOWNLOAD_CACHE)?'confirmed':'deferred'}));process.exit(0)}
    const request=JSON.parse(process.argv[3]);
    const result=process.argv[2]==='inspect'?await setupInputs('/workspace/repo',request):await prepareProject(request);
    console.log(JSON.stringify({project_preparation:result}));
  } catch(error) {console.error(JSON.stringify({project_preparation_error:['EACCES','ENOSPC','ENOENT'].includes(error.code)?error.code: (/^[a-z_]+$/.test(error.code??'')?error.code:'setup_command_failed')}));process.exitCode=1;}
}
