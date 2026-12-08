import { api, APIError, type CloseCheck, type Session } from '../../api';
import { isAuthInterruption, isMFARejection, resourceError } from '../auth/authOutcome';

export const SANDBOX_DELETE_READBACK_TIMEOUT_MS = 5_000;
export type SandboxDeleteResult = Awaited<ReturnType<typeof api.deleteSession>>;
export type SandboxCloseReport = { id: string; report?: CloseCheck; unavailableRequest?: string };
export type SandboxDeletionCallbacks = {
  accepted: (target: Session, result: SandboxDeleteResult) => void;
  observed: (id: string, session?: Session) => void;
  closeReport: (report: SandboxCloseReport) => void;
  notice: (message: string) => void;
};
type Action = { id: string; target: Session; token: symbol; dispatched: boolean; requestID?: string };
export type PendingDeletion = Action;
type PendingPublisher = (update: (current: PendingDeletion[]) => PendingDeletion[]) => void;
type ReadScope = { active: boolean; timedOut: boolean; controller: AbortController };

// An explicit action owns its outcome. Authentication resumes observations,
// never DELETE requests; a newer action retires the older read-back owner.
export class SandboxDeletionOwner {
  private actions = new Map<string, symbol>();
  private active = false;
  constructor(public callbacks: SandboxDeletionCallbacks, private publishPending: PendingPublisher) {}

  mount() {
    this.active = true;
    return () => { this.active = false; this.actions.clear(); };
  }
  remove = async (target: Session, force = false) => {
    if (!this.active) return;
    const action = this.begin(target);
    try { await this.request(action, force); }
    catch (reason) { this.reject(action, force, reason); }
  };
  private begin(target: Session): Action {
    const action = { id: target.id, target, token: Symbol(), dispatched: false };
    this.actions.set(action.id, action.token);
    this.publishPending(current => current.filter(item => item.id !== action.id));
    this.callbacks.notice('');
    return action;
  }
  private current(action: Action) {
    return this.active && this.actions.get(action.id) === action.token;
  }
  private retire(action: Action) {
    this.actions.delete(action.id);
    this.publishPending(current => current.filter(item => item.id !== action.id));
  }
  private async request(action: Action, force: boolean) {
    if (!force && !(await this.confirmClose(action))) return;
    if (!this.current(action)) return;
    action.dispatched = true;
    const result = await api.deleteSession(action.id, force);
    if (!this.current(action)) return;
    this.retire(action);
    this.callbacks.accepted(action.target, result);
  }
  private async confirmClose(action: Action) {
    const { close_check } = await api.closeCheck(action.id);
    if (!this.current(action)) return false;
    if (close_check.clean) return true;
    this.retire(action);
    this.callbacks.closeReport({ id: action.id, report: close_check });
    return false;
  }
  private reject(action: Action, force: boolean, reason: unknown) {
    if (!this.current(action)) return;
    if (isAuthInterruption(reason)) {
      this.retire(action);
      if (isMFARejection(reason)) this.callbacks.notice('Deletion was not submitted. Review the Sandbox and delete it again after verifying your identity.');
    } else if (action.dispatched && (!(reason instanceof APIError) || reason.status >= 500)) {
      this.pending(action, reason);
    } else this.knownFailure(action, force, reason);
  }
  private pending(action: Action, reason: unknown) {
    action.requestID = reason instanceof APIError ? reason.requestID : undefined;
    this.publishPending(current => [...current.filter(item => item.id !== action.id), action]);
    this.callbacks.notice('Sandbox deletion could not be confirmed. Checking its current state; deletion will not be repeated automatically.' + reference(action.requestID));
  }
  private knownFailure(action: Action, force: boolean, reason: unknown) {
    this.retire(action);
    if (!force && reason instanceof APIError && reason.code === 'close_check_unavailable') {
      this.callbacks.closeReport({ id: action.id, unavailableRequest: reason.requestID });
    } else if (reason instanceof APIError && reason.code === 'unsaved_work' && reason.body.close_check) {
      this.callbacks.closeReport({ id: action.id, report: reason.body.close_check as CloseCheck });
    } else this.callbacks.notice(resourceError(reason) + reference(reason instanceof APIError ? reason.requestID : undefined));
  }

  observe(pending: PendingDeletion[]) {
    if (!pending.length) return;
    const scope: ReadScope = { active: true, timedOut: false, controller: new AbortController() };
    const timer = window.setTimeout(() => this.expire(scope, pending), SANDBOX_DELETE_READBACK_TIMEOUT_MS);
    void Promise.allSettled(pending.map(action => this.read(action, scope))).finally(() => window.clearTimeout(timer));
    return () => { scope.active = false; window.clearTimeout(timer); scope.controller.abort(); };
  }
  private ownsRead(action: Action, scope: ReadScope) {
    return scope.active && this.current(action);
  }
  private expire(scope: ReadScope, pending: PendingDeletion[]) {
    if (!scope.active) return;
    scope.timedOut = true;
    scope.controller.abort();
    for (const action of pending) if (this.ownsRead(action, scope)) this.callbacks.notice(unconfirmed(action.requestID));
  }
  private async read(action: Action, scope: ReadScope) {
    try {
      const result = await api.session(action.id, scope.controller.signal);
      if (!result?.session || result.session.id !== action.id || !result.session.status) throw new Error('Invalid Sandbox read-back');
      if (this.ownsRead(action, scope) && !scope.timedOut) this.completeObservation(action, result.session);
    } catch (reason) { this.rejectObservation(action, scope, reason); }
  }
  private rejectObservation(action: Action, scope: ReadScope, reason: unknown) {
    if (!this.ownsRead(action, scope) || scope.timedOut || isAuthInterruption(reason)) return;
    if (reason instanceof APIError && reason.status === 404 && reason.code === 'not_found') this.completeObservation(action);
    else this.callbacks.notice(unconfirmed(action.requestID));
  }
  private completeObservation(action: Action, session?: Session) {
    this.retire(action);
    this.callbacks.observed(action.id, session);
    this.callbacks.notice(observationNotice(session));
  }
}
function reference(requestID?: string) {
  return requestID ? ` (Reference: ${requestID})` : '';
}
function unconfirmed(requestID?: string) {
  return 'Sandbox deletion could not be confirmed. Check its current state before trying again.' + reference(requestID);
}
function observationNotice(session?: Session) {
  if (!session || session.status === 'deleted') return 'Sandbox deletion confirmed.';
  return session.deletion_phase || ['checking_close', 'deleting'].includes(session.status)
    ? 'Sandbox deletion was accepted. Waiting for confirmed cleanup.'
    : 'The Sandbox is still present. Review it and delete it again if needed.';
}
