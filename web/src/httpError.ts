export interface HTTPFailureContext {
  status: number;
  code?: string;
  body: Record<string, unknown>;
  message: string;
  retryAfterMs?: number;
  requestID?: string;
}

export class APIError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly body: Record<string, unknown>;
  readonly retryAfterMs: number;
  readonly requestID?: string;

  constructor(failure: HTTPFailureContext) {
    super(failure.message);
    this.name = "APIError";
    this.status = failure.status;
    this.code = failure.code;
    this.body = failure.body;
    this.retryAfterMs = failure.retryAfterMs ?? 0;
    this.requestID = failure.requestID;
  }
}

// Any other failure of a change is unconfirmed: it may have been saved although
// the answer never came. Say so and read the state again. A key whose check
// could not run is refused although its status is 503.
export function isRefusal(reason: unknown): reason is APIError {
  return reason instanceof APIError && (reason.status < 500 || reason.code === "openai_check_unavailable");
}

export function retryAfterMilliseconds(value: string | null, now = Date.now()) {
  if (!value) return 0;
  const seconds = Number(value);
  if (Number.isFinite(seconds) && seconds >= 0)
    return Math.ceil(seconds * 1000);
  const date = Date.parse(value);
  return Number.isFinite(date) ? Math.max(0, date - now) : 0;
}
