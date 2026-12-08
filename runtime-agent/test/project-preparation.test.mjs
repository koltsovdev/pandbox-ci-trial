import assert from 'node:assert/strict';
import {test} from 'node:test';
import {mkdtemp,mkdir,writeFile,readFile,rm,symlink,readdir,chmod} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {execFile,spawn} from 'node:child_process';
import {promisify} from 'node:util';
import {createServer} from 'node:http';
import {createHash} from 'node:crypto';
import {setupInputs,prepareProject,maintainDownloadCache,selectProjectBrowser,preparationArgv} from '../src/project-preparation.mjs';
const exec=promisify(execFile);
async function git(cwd){await exec('git',['init','-q'],{cwd});await exec('git',['add','.'],{cwd});await exec('git',['-c','user.name=Fixture','-c','user.email=fixture@example.invalid','commit','-qm','fixture'],{cwd});}
test('real npm ci reuses verified downloads while installing private dependencies and lifecycle scripts',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-project-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await mkdir(join(root,'package'));
 await writeFile(join(root,'package/package.json'),JSON.stringify({name:'pandbox-download-fixture',version:'1.0.0',main:'index.js',scripts:{install:'node -e "require(\'fs\').writeFileSync(\'installed-uid\',String(process.getuid()))"'}}));
 await writeFile(join(root,'package/index.js'),'module.exports="fixture-ok";');
 await exec('tar',['-czf',join(root,'fixture.tgz'),'package'],{cwd:root});const tar=await readFile(join(root,'fixture.tgz'));let requests=0;
 const server=createServer((req,res)=>{if(req.url==='/fixture.tgz'){requests++;res.writeHead(200,{'Content-Type':'application/octet-stream'});res.end(tar)}else{res.writeHead(404);res.end()}});await new Promise(r=>server.listen(0,'127.0.0.1',r));t.after(()=>new Promise(r=>server.close(r)));
 const url=`http://127.0.0.1:${server.address().port}/fixture.tgz`,integrity='sha512-'+createHash('sha512').update(tar).digest('base64');
 const cache=join(root,'owner-cache');await mkdir(cache,{mode:0o700});
 const repos=[];
 for(const name of ['first','second','concurrent-a','concurrent-b']) {
  const cwd=join(root,name);await mkdir(cwd);repos.push(cwd);
  await writeFile(join(cwd,'package.json'),JSON.stringify({name:'project-fixture',version:'1.0.0',dependencies:{'pandbox-download-fixture':'1.0.0'}}));
  await writeFile(join(cwd,'package-lock.json'),JSON.stringify({name:'project-fixture',version:'1.0.0',lockfileVersion:3,requires:true,packages:{'':{name:'project-fixture',version:'1.0.0',dependencies:{'pandbox-download-fixture':'1.0.0'}},'node_modules/pandbox-download-fixture':{version:'1.0.0',resolved:url,integrity,hasInstallScript:true}}}));await git(cwd);
 }
 const spec={mode:'auto'};
 const prepare=async workspace=>prepareProject({spec,inputs:await setupInputs(workspace,spec)},{workspace,cache});
 await prepare(repos[0]);assert.equal(requests,1);await prepare(repos[1]);assert.equal(requests,1,'warm npm ci must not request another package tarball');
 await Promise.all(repos.slice(2).map(prepare));assert.equal(requests,1);
 for(const cwd of repos){assert.equal(await readFile(join(cwd,'node_modules/pandbox-download-fixture/installed-uid'),'utf8'),String(process.getuid()));}
 await writeFile(join(repos[0],'node_modules/pandbox-download-fixture/index.js'),'private edit');assert.match(await readFile(join(repos[1],'node_modules/pandbox-download-fixture/index.js'),'utf8'),/fixture-ok/);
 // Native npm verifies cached bytes; corrupt data is discarded and fetched again.
 const contentFiles=async directory=>(await Promise.all((await readdir(directory,{withFileTypes:true})).map(async e=>e.isDirectory()?contentFiles(join(directory,e.name)):[join(directory,e.name)]))).flat();
 const files=await contentFiles(join(cache,'data/_cacache/content-v2'));assert.ok(files.length);await writeFile(files[0],'corrupted cache');
 await prepare(repos[1]);assert.equal(requests,2,'corrupted package bytes must not be installed');
 const otherCache=join(root,'other-owner');await mkdir(otherCache,{mode:0o700});
 await prepareProject({spec,inputs:await setupInputs(repos[1],spec)},{workspace:repos[1],cache:otherCache});assert.equal(requests,3,'another owner must download into its own cache');
 console.log(`PANDBOX_PROJECT_NPM_RECEIPT cold_tarballs=1 warm_tarballs=0 concurrent_warm_tarballs=0 uid=${process.getuid()}`);
});
test('automatic root detection selects fixed npm commands and rejects unsafe or unsupported inputs',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-auto-inputs-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await writeFile(join(root,'README.md'),'fixture');await git(root);const spec={mode:'auto'};
 assert.equal((await setupInputs(root,spec)).action,'not_applicable');
 await mkdir(join(root,'nested'));await writeFile(join(root,'nested/package.json'),'{}');assert.equal((await setupInputs(root,spec)).action,'not_applicable');
 await writeFile(join(root,'package.json'),'{}');assert.equal((await setupInputs(root,spec)).action,'npm_install');
 assert.deepEqual(preparationArgv('npm_install','/cache'),['install','--include=dev','--prefer-offline','--no-audit','--no-fund','--cache','/cache/data']);
 await writeFile(join(root,'package-lock.json'),'{}');assert.equal((await setupInputs(root,spec)).action,'npm_ci');
 assert.equal(preparationArgv('npm_ci','/cache')[0],'ci');
 await writeFile(join(root,'npm-shrinkwrap.json'),'{"precedence":true}');assert.equal((await setupInputs(root,spec)).lock_digest,createHash('sha256').update('{"precedence":true}').digest('hex'));
 await writeFile(join(root,'yarn.lock'),'fixture');await assert.rejects(setupInputs(root,spec),/setup_method_unsupported/);await rm(join(root,'yarn.lock'));
 await writeFile(join(root,'package.json'),'{"packageManager":"pnpm@9"}');await assert.rejects(setupInputs(root,spec),/setup_method_unsupported/);
 await writeFile(join(root,'package.json'),'invalid');await assert.rejects(setupInputs(root,spec),/setup_manifest_invalid/);
 await rm(join(root,'package.json'));await symlink(join(root,'README.md'),join(root,'package.json'));await assert.rejects(setupInputs(root,spec),/setup_input_invalid/);await rm(join(root,'package.json'));
 await writeFile(join(root,'package.json'),'{}');const inputs=await setupInputs(root,spec);await writeFile(join(root,'package.json'),'{"changed":true}');await assert.rejects(prepareProject({spec,inputs},{workspace:root}),/setup_inputs_changed/);
 await assert.rejects(setupInputs(root,{mode:'command',command:'exit 0'}),/setup_spec_invalid/);
});

test('bounded cache maintenance excludes active installs and preserves foreign paths',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-cache-budget-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const cache=join(root,'cache');await mkdir(join(cache,'data/_cacache'),{recursive:true,mode:0o700});await writeFile(join(cache,'data/_cacache/package'),'data');await writeFile(join(cache,'data/sentinel'),'preserve');
 const lease=spawn('flock',['-s',join(cache,'lease'),'/bin/bash','-c','echo locked; sleep 3'],{stdio:['ignore','pipe','inherit']});
 await new Promise((resolve,reject)=>{lease.once('error',reject);lease.stdout.once('data',resolve)});
 assert.equal(await maintainDownloadCache(cache,0),false);assert.equal(await readFile(join(cache,'data/_cacache/package'),'utf8'),'data');
 await new Promise(resolve=>lease.once('close',resolve));assert.equal(await maintainDownloadCache(cache,0),true);await assert.rejects(readFile(join(cache,'data/_cacache/package')),/ENOENT/);assert.equal(await readFile(join(cache,'data/sentinel'),'utf8'),'preserve');
 await rm(join(cache,'data'),{recursive:true});await mkdir(join(root,'neighbor/_cacache'),{recursive:true});await writeFile(join(root,'neighbor/_cacache/foreign'),'untouched');await symlink(join(root,'neighbor'),join(cache,'data'));
 assert.equal(await maintainDownloadCache(cache,0),false);assert.equal(await readFile(join(root,'neighbor/_cacache/foreign'),'utf8'),'untouched');
});

test('project Playwright selects its matching executable or a writable private revision',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-project-browser-'));t.after(()=>rm(root,{recursive:true,force:true}));
 const module=join(root,'node_modules/playwright-core');await mkdir(module,{recursive:true});
 await writeFile(join(root,'package.json'),'{}');await writeFile(join(module,'package.json'),JSON.stringify({name:'playwright-core',main:'index.cjs'}));
 await writeFile(join(module,'index.cjs'),`exports.chromium={executablePath:()=>process.env.PLAYWRIGHT_BROWSERS_PATH+'/chromium'};`);
 const shared=join(root,'image-browsers'),privatePath=join(root,'private-browsers');await mkdir(shared);await writeFile(join(shared,'chromium'),'fixture');await chmod(join(shared,'chromium'),0o700);
 const previous=process.env.PLAYWRIGHT_BROWSERS_PATH;process.env.PLAYWRIGHT_BROWSERS_PATH=shared;t.after(()=>{if(previous===undefined)delete process.env.PLAYWRIGHT_BROWSERS_PATH;else process.env.PLAYWRIGHT_BROWSERS_PATH=previous});
 await writeFile(join(module,'cli.js'),`const fs=require('fs');const p=process.env.PLAYWRIGHT_BROWSERS_PATH;fs.mkdirSync(p,{recursive:true});fs.writeFileSync(p+'/chromium','fixture',{mode:0o700});fs.writeFileSync(p+'/download-receipt',process.argv.slice(2).join(' '));`);
 assert.equal(await selectProjectBrowser(root,process.env,privatePath),shared);await assert.rejects(readFile(join(privatePath,'download-receipt')),/ENOENT/);
 await rm(join(shared,'chromium'));assert.equal(await selectProjectBrowser(root,process.env,privatePath),privatePath);assert.equal(await readFile(join(privatePath,'download-receipt'),'utf8'),'install chromium');
});

test('unlocked automatic npm install records generated lock separately from accepted inputs',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-auto-unlocked-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await writeFile(join(root,'package.json'),JSON.stringify({name:'empty-fixture',version:'1.0.0'}));await git(root);
 const spec={mode:'auto'},inputs=await setupInputs(root,spec);
 const result=await prepareProject({spec,inputs},{workspace:root,cache:join(root,'cache')});
 assert.equal(inputs.action,'npm_install');assert.equal(inputs.lock_digest,'');assert.deepEqual(result.inputs,inputs);assert.ok(result.final_inputs.lock_digest);assert.equal(result.final_inputs.action,'npm_ci');assert.equal(result.final_inputs.manifest_digest,inputs.manifest_digest);
});

test('automatic npm preparation reports missing and permission-denied executables',async t=>{
 const root=await mkdtemp(join(tmpdir(),'pandbox-auto-npm-errors-'));t.after(()=>rm(root,{recursive:true,force:true}));
 await writeFile(join(root,'package.json'),JSON.stringify({name:'npm-error-fixture',version:'1.0.0'}));await git(root);
 const binaries=join(root,'bin');await mkdir(binaries);const {stdout}=await exec('which',['git']);await symlink(stdout.trim(),join(binaries,'git'));
 const source=new URL('../src/project-preparation.mjs',import.meta.url).href;
 const script=`import {setupInputs,prepareProject} from ${JSON.stringify(source)};const spec={mode:'auto'};try{await prepareProject({spec,inputs:await setupInputs(process.argv[1],spec)},{workspace:process.argv[1]});process.exitCode=2}catch(error){console.log(error.code)}`;
 const check=()=>exec(process.execPath,['--input-type=module','-e',script,root],{env:{...process.env,PATH:binaries},timeout:10000});
 assert.equal((await check()).stdout.trim(),'npm_unavailable');
 await writeFile(join(binaries,'npm'),'#!/bin/sh\nexit 0\n',{mode:0o600});assert.equal((await check()).stdout.trim(),'EACCES');
});
