export interface ErrorDetail {
  message?: string;
  location?: string;
  value?: unknown;
}

export class WrongEndpointError extends Error {
  override readonly name = 'WrongEndpointError';
  readonly status: number;
  readonly code: string;
  readonly challenge: string | undefined;
  readonly hint: string | undefined;
  readonly docsUrl: string | undefined;
  readonly requestId: string | undefined;
  readonly errors: ErrorDetail[];
  readonly retryAfter: number | undefined;

  constructor(init: { status: number; code: string; message: string; requestId?: string; hint?: string; challenge?: string; docsUrl?: string; errors?: ErrorDetail[]; retryAfter?: number }) {
    super(init.message);
    this.status = init.status;
    this.code = init.code;
    this.requestId = init.requestId;
    this.challenge = init.challenge;
    this.hint = init.hint;
    this.docsUrl = init.docsUrl;
    this.errors = init.errors ?? [];
    this.retryAfter = init.retryAfter;
  }
}

export class ConnectionError extends Error {
  override readonly name = 'ConnectionError';
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
  }
}

export class TimeoutError extends ConnectionError {
  override readonly name = 'TimeoutError' as 'ConnectionError';
}
