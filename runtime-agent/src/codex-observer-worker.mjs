import {failureDiagnostic} from './failure-diagnostics.mjs';
try {const {runObserverWorker}=await import('./codex-observer.mjs'); await runObserverWorker();}
catch(error) {const diagnostic=await failureDiagnostic(error,{stage:'module_import',requestedUID:Number(process.env.PANDBOX_CODEX_UID),requestedGID:Number(process.env.PANDBOX_CODEX_GID)}); if(process.connected) process.send({type:'startup_error',diagnostic},()=>process.exit(1)); else process.exit(1);}
