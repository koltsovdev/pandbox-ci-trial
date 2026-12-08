#!/usr/bin/env node
import {failureDiagnostic} from './failure-diagnostics.mjs';
try { await import('./codex-artifact-observer-probe-main.mjs'); }
catch(error) {const diagnostic=await failureDiagnostic(error,{stage:'module_import'}); console.log(JSON.stringify({status:'probe_error',reason_code:'observer_probe_unavailable',diagnostic})); process.exitCode=2;}
