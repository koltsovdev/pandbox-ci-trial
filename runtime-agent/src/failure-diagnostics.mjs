import { lstat, realpath } from 'node:fs/promises';
import {fileURLToPath} from 'node:url';
import { dirname, resolve } from 'node:path';
const identifier = value => typeof value === 'string' && /^[A-Za-z0-9_.:@/-]{1,128}$/.test(value) ? value : '';
export function managedPath(value) {
 if (typeof value !== 'string' || value.length > 512 || /[\x00\r\n]/.test(value)) return '';
 // Preserve the trusted PATH lookup name from Node's nested spawn error; it
 // does not assert a resolved executable path or permit arbitrary basenames.
 if (value === 'script') return value;
 const path = resolve(value);
 return ['/opt/pandbox','/bundle','/tmp/pandbox','/tmp/.pandbox-codex','/run/pandbox','/var/lib/pandbox','/usr/bin','/bin','/workspace/.pandbox'].some(root => path===root || path.startsWith(root+'/') || ((root==='/tmp/pandbox' || root==='/tmp/.pandbox-codex') && path.startsWith(root+'-'))) ? path : 'redacted';
}
export function sanitizeFailure(value) {
 if (!value || typeof value !== 'object') return undefined;
 const result = { stage: identifier(value.stage), error_code: identifier(value.error_code), syscall: identifier(value.syscall), mount_flags:'unknown' };
 for (const key of ['path','cwd']) if (value[key]) result[key]=managedPath(value[key]);
 for (const key of ['errno','uid','euid','gid','egid','requested_uid','requested_gid','exit_code']) if (Number.isSafeInteger(value[key])) result[key]=value[key];
 if (identifier(value.signal)) result.signal=identifier(value.signal);
 if (typeof value.payload_started === 'boolean') result.payload_started = value.payload_started;
 if (/^PANDBOX_[A-Z0-9_]{1,100}$/.test(value.environment_name ?? '')) result.environment_name = value.environment_name;
 result.timed_out=Boolean(value.timed_out); result.metadata_unavailable=Boolean(value.metadata_unavailable);
 result.files=(Array.isArray(value.files)?value.files:[]).slice(0,4).map(file=>{
  const out={path:managedPath(file?.path),kind:identifier(file?.kind),mode:identifier(file?.mode),stat_error:identifier(file?.stat_error)};
  for(const key of ['uid','gid']) if(Number.isSafeInteger(file?.[key]) && file[key]>=0) out[key]=file[key];
  if(file?.symlink_target)out.symlink_target=managedPath(file.symlink_target);return out;
 });
 return result;
}
export async function failureDiagnostic(error, {stage='',path='',requestedUID,requestedGID}={}) {
 if(error?.diagnostic) return sanitizeFailure(error.diagnostic);
 const target=typeof error?.path==='string'?error.path:(typeof error?.url==='string' && error.url.startsWith('file:')?fileURLToPath(error.url):path);
 const out={stage,error_code:error?.code,errno:error?.errno,syscall:typeof error?.syscall==='string' && error.syscall.startsWith('spawn ')?'spawn':error?.syscall,path:target,cwd:process.cwd(),uid:process.getuid?.(),euid:process.geteuid?.(),gid:process.getgid?.(),egid:process.getegid?.(),requested_uid:requestedUID,requested_gid:requestedGID,mount_flags:'unknown',files:[]};
 // Each stat is metadata only, bounded to target plus at most three parents.
 // A deadline bounds waiting; no recursion, content reads or permission repair.
 if (target && target !== 'script' && managedPath(target)!=='redacted') {
  let item=resolve(target);
  for(let i=0;i<4;i++) {
   const file={path:item};
   try {
    const stat=await boundedMetadata(lstat(item));file.uid=stat.uid;file.gid=stat.gid;file.mode=(stat.mode&0o7777).toString(8);file.kind=stat.isSymbolicLink()?'symlink':stat.isDirectory()?'directory':stat.isSocket()?'socket':'file';
    if(stat.isSymbolicLink()) file.symlink_target=managedPath(await boundedMetadata(realpath(item)));
   }catch(statError){file.stat_error=statError?.code;out.metadata_unavailable=true;}
   out.files.push(file);const parent=dirname(item);if(parent===item)break;item=parent;
  }
 }
 return sanitizeFailure(out);
}

function boundedMetadata(operation) {
 return new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(Object.assign(new Error('metadata deadline'),{code:'METADATA_TIMEOUT'})),100);operation.then(value=>{clearTimeout(timer);resolve(value)},error=>{clearTimeout(timer);reject(error)});});
}
