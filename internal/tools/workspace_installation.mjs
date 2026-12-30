// Build-owned metadata and activation from the locked install. No network or
// package lifecycle scripts run while consumers verify the finished image.
import {readFileSync, writeFileSync, realpathSync} from 'node:fs';
import {spawnSync} from 'node:child_process';
import {createRequire} from 'node:module';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

// Claude Code 2.1.354 switched to a require wrapper around the same file.
const claudeNativePostinstallHooks=Object.freeze([
 'node install.cjs',
 `node -e "require('./install.cjs')"`,
]);

export function prepareClaudeInstallation(record) {
 const manifestPath=realpathSync(join(record.install_path,'node_modules/@anthropic-ai/claude-code/package.json'));
 const manifest=JSON.parse(readFileSync(manifestPath,'utf8'));
 if(manifest.name!=='@anthropic-ai/claude-code' || manifest.version!==record.version)throw new Error('Claude locked package identity differs');
 // Historical JS releases need no native activation. New releases ship a
 // placeholder executable; mise's frozen npm installer skips postinstall.
 if(manifest.bin?.claude!=='bin/claude.exe')return;
 const native=`@anthropic-ai/claude-code-${process.platform}-${process.arch}`;
 if(manifest.optionalDependencies?.[native]!==record.version || !claudeNativePostinstallHooks.includes(manifest.scripts?.postinstall))throw new Error('Unsupported Claude native installation');
 const nativeManifest=JSON.parse(readFileSync(createRequire(manifestPath).resolve(native+'/package.json'),'utf8'));
 if(nativeManifest.name!==native || nativeManifest.version!==record.version)throw new Error('Claude native dependency differs from frozen version');
 // This known vendor step only places the already locked native dependency.
 // Never pass the package-provided hook to a shell.
 const result=spawnSync(process.execPath,[join(record.install_path,'node_modules/@anthropic-ai/claude-code/install.cjs')],{encoding:'utf8',timeout:30000,maxBuffer:16384});
 if(result.error || result.status!==0)throw new Error('Claude native activation failed');
}

function main() {
 const checks=JSON.parse(readFileSync('/opt/pandbox/environment/installation-inputs.json','utf8'));
 const installed=[];
 for(const check of checks.filter(check=>check.backend)) {
  const result=spawnSync('/usr/local/bin/mise',['--no-hooks','ls',check.backend,'--current','--installed','--offline','--json'],{encoding:'utf8',timeout:10000,maxBuffer:65536});
  if(result.error || result.status!==0)throw new Error(`installed metadata unavailable: ${check.id}`);
  const records=JSON.parse(result.stdout);
  const record=records.find(record=>record.version===check.version && record.installed && record.active);
  if(!record || !record.install_path.startsWith('/opt/pandbox/environment/data/installs/'))throw new Error(`locked installation missing: ${check.id}`);
  if(check.backend==='npm:@anthropic-ai/claude-code')prepareClaudeInstallation(record);
  installed.push({id:check.id,backend:check.backend,version:record.version,path:record.install_path});
 }
 writeFileSync('/opt/pandbox/environment/installed.json',JSON.stringify(installed)+'\n',{mode:0o444});
}
if(process.argv[1] && import.meta.url===pathToFileURL(process.argv[1]).href)main();
