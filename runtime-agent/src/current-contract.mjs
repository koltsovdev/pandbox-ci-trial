import { readFileSync, existsSync } from 'node:fs';
import { createHash } from 'node:crypto';
// Source checkout and packaged image carry the same single contract definition.
const packaged = new URL('./current-contract.json', import.meta.url);
const source = new URL('../../internal/runtime/current-contract.json', import.meta.url);
const bytes = readFileSync(existsSync(packaged) ? packaged : source);
const processPackaged = new URL('./process-contract.json', import.meta.url);
const processBytes = readFileSync(existsSync(processPackaged) ? processPackaged : new URL('../../internal/runtime/process-contract.json', import.meta.url));
export const PROCESS_CONTRACT = JSON.parse(processBytes);
export const CURRENT_CONTRACT = JSON.parse(bytes);
export const CURRENT_CONTRACT_DIGEST = createHash('sha256').update(bytes).digest('hex');
const authPackaged = new URL('./auth-owner-contract.json', import.meta.url);
const authBytes = readFileSync(existsSync(authPackaged) ? authPackaged : new URL('../../internal/runtime/auth-owner-contract.json', import.meta.url));
export const AUTH_OWNER_CONTRACT = JSON.parse(authBytes);
export const contractForRole = role => role === 'login' ? { definition:AUTH_OWNER_CONTRACT, digest:createHash('sha256').update(processBytes).update(authBytes).digest('hex') } : { definition:CURRENT_CONTRACT, digest:CURRENT_CONTRACT_DIGEST };
