// Trusted preload runs before the probe's imports/setup. It emits metadata only,
// keeps a nonzero exit and never mistakes an unhandled harness error for proof
// that a Codex version is incompatible.
import {failureDiagnostic} from './failure-diagnostics.mjs';
process.once('uncaughtException', async error => {
 const diagnostic=await failureDiagnostic(error,{stage:'module_import'});
 const role=process.env.PANDBOX_DIAGNOSTIC_ROLE;
 const result=role==='observer'?{status:'probe_error',reason_code:'probe_process_failed'}:{result:'probe_error',reason:'probe_process_failed'};
 process.stdout.write(JSON.stringify({...result,diagnostic})+'\n',()=>process.exit(2));
});
