import { launchLabel } from "./agents";
import type { Session } from './api';

function launchTitle(preset: string, repository?: string) {
  const base = launchLabel(preset);
  const repositoryName = repository?.split('/').filter(Boolean).at(-1)?.trim();
  return repositoryName ? `${base} @ ${repositoryName}` : base;
}

export function initialTabTitle(preset: string, repository?: string) {
  return [...launchTitle(preset, repository)].slice(0, 80).join('');
}

export function canRenameAPISession(sandbox: Session) {
  return sandbox.launch_mode === "headless" && !sandbox.deletion_phase &&
    ["provisioning", "ready", "running", "failed", "incompatible"].includes(sandbox.status);
}
