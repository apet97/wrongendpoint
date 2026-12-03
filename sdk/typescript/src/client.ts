import { ConnectionError, TimeoutError, WrongEndpointError, type ErrorDetail } from './errors.js';
import type { paths } from './generated/openapi.js';

export type HttpMethod = 'get' | 'post' | 'patch' | 'delete';

/** Paths of the OpenAPI document that support method M. */
export type PathsWith<M extends HttpMethod> = {
  [P in keyof paths]: paths[P] extends Record<M, { responses: unknown }> ? P : never;
}[keyof paths];

type Operation<P extends keyof paths, M extends HttpMethod> = paths[P] extends Record<M, infer O> ? O : never;
type QueryOf<O> = O extends { parameters: { query?: infer Q } } ? NonNullable<Q> : never;
type PathParamsOf<O> = O extends { parameters: { path: infer X } } ? X : never;
type BodyOf<O> = O extends { requestBody?: { content: { 'application/json': infer B } } } ? B : never;
type JsonOf<R, S extends number> = R extends Record<S, { content: { 'application/json': infer T } }> ? T : never;
/** JSON body of the success response of an operation (200 or 201), or void. */
export type ResultOf<O> = O extends { responses: infer R }
  ? [JsonOf<R, 200>] extends [never]
    ? [JsonOf<R, 201>] extends [never]
      ? void
      : JsonOf<R, 201>
    : JsonOf<R, 200>
  : never;

export interface RequestOptions {
  /** Cancels the request (and any pending retry). */
  signal?: AbortSignal;
  /** Makes a POST safe to retry. The server replays the stored response for 24 hours. */
  idempotencyKey?: string;
  /** Overrides the client timeout for this request. */
  timeoutMs?: number;
}

export type CallInit<P extends keyof paths, M extends HttpMethod> = RequestOptions & {
  path?: PathParamsOf<Operation<P, M>>;
  query?: QueryOf<Operation<P, M>>;
  body?: BodyOf<Operation<P, M>>;
};

export interface ClientOptions {
  /** URL of the installation, for example `https://hooks.example.com`. Empty uses the page origin (browser). */
  baseUrl?: string;
  /** API token (`we_...`). Omit in the browser to use the session cookie. */
  token?: string;
  /** Workspace to act in. Needed with session cookies only; tokens are bound to a workspace. */
  workspaceId?: string;
  /**
   * Retries after 429, 502, 503, 504 and connection errors. Only GET requests and
   * requests with an idempotency key are retried. Default 2.
   */
  maxRetries?: number;
  /** Timeout of one attempt in milliseconds. Default 30000. */
  timeoutMs?: number;
  /** Custom fetch implementation. */
  fetch?: typeof fetch;
  /** Appended to the User-Agent header (ignored by browsers). */
  userAgent?: string;
}

const RETRY_STATUS = new Set([429, 502, 503, 504]);

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal!.reason);
    };
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

/** Low-level typed HTTP client. Every method of the SDK goes through {@link HttpClient.call}. */
export class HttpClient {
  readonly baseUrl: string;
  workspaceId: string | undefined;
  private readonly token: string | undefined;
  private readonly maxRetries: number;
  private readonly timeoutMs: number;
  private readonly fetchImpl: typeof fetch;
  private readonly userAgent: string;

  constructor(options: ClientOptions = {}) {
    this.baseUrl = (options.baseUrl ?? '').replace(/\/+$/, '');
    this.token = options.token;
    this.workspaceId = options.workspaceId;
    this.maxRetries = options.maxRetries ?? 2;
    this.timeoutMs = options.timeoutMs ?? 30_000;
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.userAgent = ['wrongendpoint-sdk-ts/0.1.0', options.userAgent].filter(Boolean).join(' ');
  }

  /** Builds the absolute URL of an API path with path and query parameters applied. */
  url(path: string, pathParams?: Record<string, unknown>, query?: Record<string, unknown>): string {
    let resolved = path.replace(/\{([a-z_]+)\}/g, (_, name: string) => {
      const value = pathParams?.[name];
      if (value === undefined || value === null || value === '') throw new TypeError(`missing path parameter "${name}" for ${path}`);
      return encodeURIComponent(String(value));
    });
    const search = new URLSearchParams();
    for (const [key, value] of Object.entries(query ?? {})) {
      if (value === undefined || value === null || value === '') continue;
      search.set(key, value instanceof Date ? value.toISOString() : String(value));
    }
    const qs = search.toString();
    if (qs) resolved += `?${qs}`;
    return `${this.baseUrl}/api/v1${resolved}`;
  }

  headers(extra?: Record<string, string>): Headers {
    const headers = new Headers({ Accept: 'application/json', ...extra });
    if (this.token) headers.set('Authorization', `Bearer ${this.token}`);
    if (this.workspaceId) headers.set('X-WrongEndpoint-Workspace', this.workspaceId);
    if (typeof window === 'undefined') headers.set('User-Agent', this.userAgent);
    return headers;
  }

  /**
   * Calls an operation of the API. Method, path, parameters, body and result are checked
   * against the OpenAPI contract at compile time.
   */
  async call<M extends HttpMethod, P extends PathsWith<M>>(method: M, path: P, init: CallInit<P, M> = {} as CallInit<P, M>): Promise<ResultOf<Operation<P, M>>> {
    const response = await this.send(method, this.url(path, init.path as Record<string, unknown>, init.query as Record<string, unknown>), init.body, init);
    if (response.status === 204 || response.headers.get('content-length') === '0') return undefined as ResultOf<Operation<P, M>>;
    const type = response.headers.get('content-type') ?? '';
    if (!type.includes('json')) return undefined as ResultOf<Operation<P, M>>;
    return (await response.json()) as ResultOf<Operation<P, M>>;
  }

  /** Sends a request with retries and returns the successful response. */
  async send(method: string, url: string, body: unknown, options: RequestOptions = {}): Promise<Response> {
    const retryable = method.toLowerCase() === 'get' || Boolean(options.idempotencyKey);
    const headers = this.headers();
    let payload: string | undefined;
    if (body !== undefined) {
      payload = JSON.stringify(body);
      headers.set('Content-Type', 'application/json');
    }
    if (options.idempotencyKey) headers.set('Idempotency-Key', options.idempotencyKey);

    for (let attempt = 0; ; attempt++) {
      options.signal?.throwIfAborted();
      const timeout = AbortSignal.timeout(options.timeoutMs ?? this.timeoutMs);
      const signal = options.signal ? AbortSignal.any([options.signal, timeout]) : timeout;
      let failure: Error;
      let waitMs: number | undefined;
      try {
        const response = await this.fetchImpl(url, {
          method: method.toUpperCase(),
          headers,
          body: payload,
          signal,
          credentials: this.token ? 'omit' : 'same-origin',
          redirect: 'error',
        });
        if (response.ok) return response;
        const error = await toError(response);
        if (!RETRY_STATUS.has(response.status)) throw error;
        failure = error;
        if (error.retryAfter !== undefined) waitMs = Math.min(error.retryAfter, 30) * 1000;
      } catch (err) {
        if (err instanceof WrongEndpointError) throw err;
        if (options.signal?.aborted) throw options.signal.reason;
        failure = timeout.aborted
          ? new TimeoutError(`request timed out after ${options.timeoutMs ?? this.timeoutMs} ms`, { cause: err })
          : new ConnectionError(`request to ${this.baseUrl || 'the server'} failed: ${(err as Error)?.message ?? err}`, { cause: err });
      }
      if (!retryable || attempt >= this.maxRetries) throw failure;
      // Exponential backoff with jitter: 200 ms, 400 ms, 800 ms ... plus up to 100 ms.
      await sleep(waitMs ?? 200 * 2 ** attempt + Math.random() * 100, options.signal);
    }
  }
}

async function toError(response: Response): Promise<WrongEndpointError> {
  let problem: { code?: string; detail?: string; title?: string; request_id?: string; errors?: ErrorDetail[] } = {};
  try {
    problem = (await response.json()) as typeof problem;
  } catch {
    // Not a JSON error body (for example a proxy error page).
  }
  const retryAfter = Number(response.headers.get('retry-after'));
  return new WrongEndpointError({
    status: response.status,
    code: problem.code ?? 'http_error',
    message: problem.detail || problem.title || `HTTP ${response.status}`,
    requestId: problem.request_id ?? response.headers.get('x-request-id') ?? undefined,
    errors: problem.errors,
    retryAfter: Number.isFinite(retryAfter) && response.headers.has('retry-after') ? retryAfter : undefined,
  });
}
