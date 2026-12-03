/** A field-level validation problem reported by the API. */
export interface ErrorDetail {
  message?: string;
  location?: string;
  value?: unknown;
}

/**
 * Error response of the API (RFC 9457 problem details with a stable `code`).
 * Branch on `code` or `status`; `message` is meant for people.
 */
export class WrongEndpointError extends Error {
  override readonly name = 'WrongEndpointError';
  /** HTTP status code. */
  readonly status: number;
  /** Stable machine-readable code, for example `not_found` or `insufficient_scope`. */
  readonly code: string;
  /** Correlation identifier; quote it in bug reports. */
  readonly requestId: string | undefined;
  readonly errors: ErrorDetail[];
  /** Seconds the server asked the client to wait, from `Retry-After`. */
  readonly retryAfter: number | undefined;

  constructor(init: { status: number; code: string; message: string; requestId?: string; errors?: ErrorDetail[]; retryAfter?: number }) {
    super(init.message);
    this.status = init.status;
    this.code = init.code;
    this.requestId = init.requestId;
    this.errors = init.errors ?? [];
    this.retryAfter = init.retryAfter;
  }
}

/** The request did not produce a response: DNS, connection, TLS failure or timeout. */
export class ConnectionError extends Error {
  override readonly name = 'ConnectionError';
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
  }
}

/** The request exceeded the configured `timeoutMs`. */
export class TimeoutError extends ConnectionError {
  override readonly name = 'TimeoutError' as 'ConnectionError';
}
