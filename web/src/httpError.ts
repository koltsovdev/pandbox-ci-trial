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

export function retryAfterMilliseconds(value: string | null, now = Date.now()) {
  if (!value) return 0;
  const seconds = Number(value);
  if (Number.isFinite(seconds) && seconds >= 0)
    return Math.ceil(seconds * 1000);
  const date = Date.parse(value);
  return Number.isFinite(date) ? Math.max(0, date - now) : 0;
}
