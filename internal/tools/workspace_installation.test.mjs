import {test} from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync,mkdirSync,writeFileSync,readFileSync,rmSync,symlinkSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {prepareClaudeInstallation} from './workspace_installation.mjs';

test('activates only the frozen native Claude package and rejects a mismatched dependency', t=>{
 const root=mkdtempSync(join(tmpdir(),'claude-install-'));t.after(()=>rmSync(root,{recursive:true,force:true}));
 const nativeName=`@anthropic-ai/claude-code-${process.platform}-${process.arch}`, store=join(root,'node_modules/.mise/locked/node_modules');
 const pkg=join(store,'@anthropic-ai/claude-code'), native=join(store,nativeName);
 mkdirSync(join(pkg,'bin'),{recursive:true});mkdirSync(native,{recursive:true});
 mkdirSync(join(root,'node_modules/@anthropic-ai'),{recursive:true});
 symlinkSync(pkg,join(root,'node_modules/@anthropic-ai/claude-code'));
 const manifest={name:'@anthropic-ai/claude-code',version:'2.1.310',bin:{claude:'bin/claude.exe'},scripts:{},optionalDependencies:{[nativeName]:'2.1.310'}};
 writeFileSync(join(native,'package.json'),JSON.stringify({name:nativeName,version:'2.1.310'}));
 writeFileSync(join(native,'claude'),'frozen native bytes');
 writeFileSync(join(pkg,'install.cjs'),`require('fs').copyFileSync(require.resolve(${JSON.stringify(nativeName+'/claude')}),require('path').join(__dirname,'bin/claude.exe'));`);
 const activate=()=>prepareClaudeInstallation({install_path:root,version:manifest.version});
 const setHook=hook=>{
  manifest.scripts.postinstall=hook;
  writeFileSync(join(pkg,'package.json'),JSON.stringify(manifest));
  writeFileSync(join(pkg,'bin/claude.exe'),'placeholder');
 };
 const wrapper=`node -e "require('./install.cjs')"`;
 for(const hook of ['node install.cjs',wrapper]){
  setHook(hook);
  activate();
  assert.equal(readFileSync(join(pkg,'bin/claude.exe'),'utf8'),'frozen native bytes');
 }
 for(const hook of [undefined, 'node other.cjs', wrapper+' && node other.cjs']){
  setHook(hook);
  assert.throws(activate,/Unsupported Claude native installation/);
  assert.equal(readFileSync(join(pkg,'bin/claude.exe'),'utf8'),'placeholder');
 }
 manifest.optionalDependencies[nativeName]='wrong';
 setHook(wrapper);
 assert.throws(activate,/Unsupported Claude native installation/);
 manifest.optionalDependencies[nativeName]=manifest.version;
 setHook(wrapper);
 writeFileSync(join(native,'package.json'),JSON.stringify({name:nativeName,version:'wrong'}));
 assert.throws(activate,/differs from frozen version/);
 manifest.bin.claude='cli.js';writeFileSync(join(pkg,'package.json'),JSON.stringify(manifest));
 writeFileSync(join(pkg,'install.cjs'),`throw Error('historical installer must not run');`);
 assert.doesNotThrow(activate);
});
