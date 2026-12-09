import { ConnectionError, TimeoutError, WrongEndpointError, type ErrorDetail } from './errors.js';
import type { components, paths } from './generated/openapi.js';

export type HttpMethod = 'get' | 'post' | 'put' | 'patch' | 'delete';

export type PathsWith<M extends HttpMethod> = {
  [P in keyof paths]: P extends '/proxy/{id}/forward' ? never : paths[P] extends Record<M, { responses: unknown }> ? P : never;
}[keyof paths];

type Operation<P extends keyof paths, M extends HttpMethod> = paths[P] extends Record<M, infer O> ? O : never;
type QueryOf<O> = O extends { parameters: { query?: infer Q } } ? NonNullable<Q> : never;
type PathParamsOf<O> = O extends { parameters: { path: infer X } } ? X : never;
type BodyOf<O> = O extends { requestBody?: { content: { 'application/json': infer B } } } ? B : never;
type JsonOf<R, S extends number> = R extends Record<S, { content: { 'application/json': infer T } }> ? T : never;
export type ResultOf<O> = O extends { responses: infer R }
  ? [JsonOf<R, 200>] extends [never]
    ? [JsonOf<R, 201>] extends [never]
      ? [JsonOf<R, 202>] extends [never] ? void : JsonOf<R, 202>
      : JsonOf<R, 201>
    : JsonOf<R, 200>
  : never;

export interface RequestOptions {
  signal?: AbortSignal;
  idempotencyKey?: string;
  ifMatch?: string;
  approvalNonce?: string;
  timeoutMs?: number;
}

export type CallInit<P extends keyof paths, M extends HttpMethod> = RequestOptions & {
  path?: PathParamsOf<Operation<P, M>>;
  query?: QueryOf<Operation<P, M>>;
  body?: BodyOf<Operation<P, M>>;
};

export interface ClientOptions {
  baseUrl?: string;
  /** Trusted ingest origin for a separate-origin installation. Defaults to the app origin. */
  ingestBaseUrl?: string;
  token?: string;
  subscriberToken?: string;
  workspaceId?: string;
  maxRetries?: number;
  timeoutMs?: number;
  fetch?: typeof fetch;
  userAgent?: string;
}

type ProxyMethod = components['schemas']['ProxyRoute']['method'];
type BodylessProxyMethod = 'GET' | 'HEAD';

export type BoundProxyRoute<M extends ProxyMethod = ProxyMethod> =
  Pick<components['schemas']['ProxyRoute'], 'id' | 'url'> & { method: M };

export interface ProxyForwardOptions<M extends ProxyMethod = Exclude<ProxyMethod, BodylessProxyMethod>> {
  idempotencyKey: string;
  body?: Extract<M, BodylessProxyMethod> extends never ? Uint8Array | ArrayBuffer : never;
  headers?: HeadersInit;
  mutate?: boolean;
  mirror?: boolean;
  raw?: boolean;
  signal?: AbortSignal;
  timeoutMs?: number;
}

export interface ProxyForwardResult {
  response: Response;
  operationId: string | undefined;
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

export class HttpClient {
  readonly baseUrl: string;
  private readonly tags = new WeakMap<object, string>();

  etag(resource: object): string | undefined { return this.tags.get(resource); }

  workspaceId: string | undefined;
  private readonly token: string | undefined;
  private readonly ingestBaseUrl: string;
  private readonly subscriberToken: string | undefined;
  private readonly maxRetries: number;
  private readonly timeoutMs: number;
  private readonly fetchImpl: typeof fetch;
  private readonly userAgent: string;

  constructor(options: ClientOptions = {}) {
    this.baseUrl = (options.baseUrl ?? '').replace(/\/+$/, '');
    if (options.token && options.subscriberToken) throw new TypeError('Choose one authorization credential.');
    this.token = options.token;
    this.ingestBaseUrl = options.ingestBaseUrl ?? this.baseUrl;
    this.subscriberToken = options.subscriberToken;
    this.workspaceId = options.workspaceId;
    this.maxRetries = options.maxRetries ?? 2;
    this.timeoutMs = options.timeoutMs ?? 30_000;
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.userAgent = ['wrongendpoint-sdk-ts/0.1.0', options.userAgent].filter(Boolean).join(' ');
  }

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
    if (this.subscriberToken) headers.set('Authorization', `Subscriber ${this.subscriberToken}`);
    if (this.workspaceId && !this.subscriberToken) headers.set('X-WrongEndpoint-Workspace', this.workspaceId);
    if (typeof window === 'undefined') headers.set('User-Agent', this.userAgent);
    return headers;
  }

  async call<M extends HttpMethod, P extends PathsWith<M>>(method: M, path: P, init: CallInit<P, M> = {} as CallInit<P, M>): Promise<ResultOf<Operation<P, M>>> {
    const response = await this.send(method, this.url(path, init.path as Record<string, unknown>, init.query as Record<string, unknown>), init.body, init);
    if (response.status === 204 || response.headers.get('content-length') === '0') return undefined as ResultOf<Operation<P, M>>;
    const type = response.headers.get('content-type') ?? '';
    if (!type.includes('json')) return undefined as ResultOf<Operation<P, M>>;
    const data = await response.json();
    const tag = response.headers.get('ETag');
    if (tag && data !== null && typeof data === 'object') this.tags.set(data, tag);
    return data as ResultOf<Operation<P, M>>;
  }

  /** Send bytes to a saved proxy route on the trusted ingest origin. */
  async forwardProxy<M extends ProxyMethod>(route: BoundProxyRoute<M>, options: ProxyForwardOptions<NoInfer<M>>): Promise<ProxyForwardResult>;
  async forwardProxy(route: BoundProxyRoute, options: ProxyForwardOptions): Promise<ProxyForwardResult> {
    if (!this.token) throw new TypeError('Proxy forwarding requires a workspace bearer token.');
    const origin = new URL(this.ingestBaseUrl || globalThis.location?.origin);
    const url = new URL(route.url);
    const uuid = /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/i;
    if (!['https:', 'http:'].includes(origin.protocol) || origin.username || origin.password ||
        url.origin !== origin.origin || url.username || url.password || url.search || url.hash ||
        !uuid.test(route.id) || url.pathname !== `/api/v1/proxy/${route.id}/forward`) {
      throw new TypeError('The saved proxy route must point to the trusted ingest origin.');
    }
    if (!options.idempotencyKey.trim() || options.idempotencyKey.length > 200) {
      throw new TypeError('Supply an idempotency key of at most 200 characters.');
    }
    const headers = new Headers(options.headers);
    this.headers().forEach((value, key) => {
      if (key !== 'accept') headers.set(key, value);
    });
    headers.set('Idempotency-Key', options.idempotencyKey);
    for (const [option, value] of Object.entries({ Mutate: options.mutate, Mirror: options.mirror, Raw: options.raw })) {
      const name = `X-WrongEndpoint-Proxy-${option}`;
      headers.delete(name);
      if (value !== undefined) headers.set(name, String(value));
    }
    if (options.body !== undefined && /^(GET|HEAD)$/i.test(route.method)) {
      throw new TypeError('GET and HEAD proxy requests must have an empty body.');
    }
    const body = options.body instanceof Uint8Array ? new Uint8Array(options.body) : options.body;
    if (body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/octet-stream');
    const timeout = AbortSignal.timeout(options.timeoutMs ?? this.timeoutMs);
    const signal = options.signal ? AbortSignal.any([options.signal, timeout]) : timeout;
    const response = await this.fetchImpl(url, { method: route.method, headers, body, signal, credentials: 'omit', redirect: 'manual' });
    return { response, operationId: response.headers.get('X-WrongEndpoint-Operation-Id') ?? undefined };
  }

  async send(method: string, url: string, body: unknown, options: RequestOptions = {}): Promise<Response> {
    const retryable = method.toLowerCase() === 'get' || Boolean(options.idempotencyKey);
    const headers = this.headers();
    let payload: string | undefined;
    if (body !== undefined) {
      payload = JSON.stringify(body);
      headers.set('Content-Type', 'application/json');
    }
    if (options.approvalNonce) {
      headers.set('X-WrongEndpoint-Approval', options.approvalNonce);
      if (this.token) headers.set('Authorization', `WE-Approved ${this.token}`);
    }
    if (options.ifMatch !== undefined) headers.set('If-Match', options.ifMatch);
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
          credentials: this.token || this.subscriberToken ? 'omit' : 'same-origin',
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
      await sleep(waitMs ?? 200 * 2 ** attempt + Math.random() * 100, options.signal);
    }
  }
}

async function toError(response: Response): Promise<WrongEndpointError> {
  let problem: { code?: string; detail?: string; title?: string; request_id?: string; challenge?: string; hint?: string; docs_url?: string; errors?: ErrorDetail[] } = {};
  try {
    problem = (await response.json()) as typeof problem;
  } catch {
  }
  const retryAfter = Number(response.headers.get('retry-after'));
  return new WrongEndpointError({
    status: response.status,
    code: problem.code ?? 'http_error',
    message: problem.detail || problem.title || `HTTP ${response.status}`,
    requestId: problem.request_id ?? response.headers.get('x-request-id') ?? undefined,
    errors: problem.errors,
    challenge: problem.challenge, hint: problem.hint, docsUrl: problem.docs_url,
    retryAfter: Number.isFinite(retryAfter) && response.headers.has('retry-after') ? retryAfter : undefined,
  });
}
