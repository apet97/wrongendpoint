import { HttpClient, type ClientOptions, type RequestOptions } from './client.js';
import type { components, operations } from './generated/openapi.js';

export { HttpClient, type ClientOptions, type RequestOptions, type CallInit, type HttpMethod, type PathsWith, type ResultOf } from './client.js';
export { WrongEndpointError, ConnectionError, TimeoutError, type ErrorDetail } from './errors.js';
export type { components, operations, paths } from './generated/openapi.js';

type S = components['schemas'];
type Query<K extends keyof operations> = NonNullable<operations[K]['parameters']['query']>;

// Resource types, re-exported under their contract names.
export type Endpoint = S['Endpoint'];
export type EndpointInput = S['EndpointInput'];
export type EndpointPatch = S['EndpointPatch'];
export type EndpointSecret = S['EndpointSecret'];
export type Event = S['Event'];
export type EventDetail = S['EventDetail'];
export type EventBody = S['EventBody'];
export type EventComparison = S['EventComparison'];
export type DiffEntry = S['DiffEntry'];
export type CurlExport = S['CurlExport'];
export type Header = S['Header'];
export type VerificationPolicy = S['VerificationPolicy'];
export type VerificationOutcome = S['VerificationOutcome'];
export type Destination = S['Destination'];
export type DestinationInput = S['DestinationInput'];
export type DestinationPatch = S['DestinationPatch'];
export type RetryPolicy = S['RetryPolicy'];
export type Route = S['Route'];
export type RouteInput = S['RouteInput'];
export type RoutePatch = S['RoutePatch'];
export type RouteFilter = S['RouteFilter'];
export type RouteTransform = S['RouteTransform'];
export type RoutePreview = S['RoutePreview'];
export type RequestPreview = S['RequestPreview'];
export type Delivery = S['Delivery'];
export type DeliveryDetail = S['DeliveryDetail'];
export type Attempt = S['Attempt'];
export type Replay = S['Replay'];
export type ReplayInput = S['ReplayInput'];
export type ReplayPreview = S['ReplayPreview'];
export type Mock = S['Mock'];
export type MockInput = S['MockInput'];
export type MockRule = S['MockRule'];
export type MockRuleInput = S['MockRuleInput'];
export type MockResponse = S['MockResponse'];
export type MockVerifyInput = S['MockVerifyInput'];
export type MockVerifyResult = S['MockVerifyResult'];
export type TestCase = S['TestCase'];
export type TestCaseInput = S['TestCaseInput'];
export type TestRun = S['TestRun'];
export type TestSuiteResult = S['TestSuiteResult'];
export type Assertion = S['Assertion'];
export type AssertionResult = S['AssertionResult'];
export type Template = S['Template'];
export type SendInput = S['SendInput'];
export type SendResult = S['SendResult'];
export type SigningSpec = S['SigningSpec'];
export type Workspace = S['Workspace'];
export type WorkspaceUsage = S['WorkspaceUsage'];
export type Overview = S['Overview'];
export type QueueStats = S['QueueStats'];
export type APIToken = S['APIToken'];
export type AuditEntry = S['AuditEntry'];
export type Member = S['Member'];
export type Instance = S['Instance'];

/** One page of a cursor-paginated collection. */
export interface Page<T> {
  items: T[] | null;
  next_cursor?: string;
  has_more: boolean;
}

/**
 * Iterates over every item of a paginated collection, fetching pages on demand.
 *
 * ```ts
 * for await (const event of paginate((cursor) => client.events.list({ endpoint_id, cursor }))) { ... }
 * ```
 */
export async function* paginate<T>(fetchPage: (cursor: string | undefined) => Promise<Page<T>>): AsyncGenerator<T, void, undefined> {
  let cursor: string | undefined;
  for (;;) {
    const page = await fetchPage(cursor);
    for (const item of page.items ?? []) yield item;
    if (!page.has_more || !page.next_cursor) return;
    cursor = page.next_cursor;
  }
}

/** A message of the live stream. */
export type StreamMessage =
  | { type: 'event'; id: string; data: Event }
  | { type: 'delivery'; data: { delivery_id: string; status: Delivery['status'] } }
  | { type: 'resync'; data: Record<string, never> };

export interface StreamOptions {
  endpointId?: string;
  mockId?: string;
  /** Message types to receive. Default: all. */
  types?: Array<'event' | 'delivery'>;
  signal?: AbortSignal;
}

/**
 * Client of the WrongEndpoint API.
 *
 * ```ts
 * const we = new WrongEndpoint({ baseUrl: 'https://hooks.example.com', token: process.env.WRONGENDPOINT_TOKEN });
 * const endpoint = await we.endpoints.create({ name: 'Stripe test', verification: { provider: 'stripe' }, secret: 'whsec_...' });
 * for await (const event of we.events.iterate({ endpoint_id: endpoint.id })) console.log(event.method, event.path);
 * ```
 */
export class WrongEndpoint {
  /** Typed low-level access to every operation of the API. */
  readonly http: HttpClient;

  constructor(options: ClientOptions = {}) {
    this.http = new HttpClient(options);
  }

  /** Describes the installation. Needs no authentication. */
  instance = (o?: RequestOptions) => this.http.call('get', '/instance', o);

  readonly workspace = {
    get: (o?: RequestOptions) => this.http.call('get', '/workspace', o),
    usage: (o?: RequestOptions) => this.http.call('get', '/workspace/usage', o),
    overview: (window?: Query<'get-metrics-overview'>['window'], o?: RequestOptions) => this.http.call('get', '/metrics/overview', { ...o, query: { window } }),
    queue: (o?: RequestOptions) => this.http.call('get', '/metrics/queue', o),
  };

  readonly endpoints = {
    list: (query?: Query<'list-endpoints'>, o?: RequestOptions) => this.http.call('get', '/endpoints', { ...o, query }),
    iterate: (query?: Omit<Query<'list-endpoints'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.endpoints.list({ ...query, cursor }, o)),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/endpoints/{id}', { ...o, path: { id } }),
    create: (body: EndpointInput, o?: RequestOptions) => this.http.call('post', '/endpoints', { ...o, body }),
    update: (id: string, body: EndpointPatch, o?: RequestOptions) => this.http.call('patch', '/endpoints/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/endpoints/{id}', { ...o, path: { id } }),
    rotateUrl: (id: string, o?: RequestOptions) => this.http.call('post', '/endpoints/{id}/rotate-url', { ...o, path: { id } }),
    /** Submits a request through the ingest pipeline of an endpoint, optionally signed. */
    send: (id: string, body: SendInput, o?: RequestOptions) => this.http.call('post', '/endpoints/{id}/send', { ...o, path: { id }, body }),
    listSecrets: (id: string, o?: RequestOptions) => this.http.call('get', '/endpoints/{id}/secrets', { ...o, path: { id } }),
    addSecret: (id: string, body: S['AddEndpointSecretRequest'], o?: RequestOptions) => this.http.call('post', '/endpoints/{id}/secrets', { ...o, path: { id }, body }),
    deleteSecret: (id: string, secretId: string, o?: RequestOptions) =>
      this.http.call('delete', '/endpoints/{id}/secrets/{secret_id}', { ...o, path: { id, secret_id: secretId } }),
  };

  readonly events = {
    list: (query?: Query<'list-events'>, o?: RequestOptions) => this.http.call('get', '/events', { ...o, query }),
    iterate: (query?: Omit<Query<'list-events'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.events.list({ ...query, cursor }, o)),
    /** Returns the redacted representation unless `reveal` is set (audited; needs `events:reveal`). */
    get: (id: string, options?: { reveal?: boolean } & RequestOptions) => this.http.call('get', '/events/{id}', { ...options, path: { id }, query: { reveal: options?.reveal } }),
    /** Downloads the exact bytes that were received. */
    body: async (id: string, o?: RequestOptions): Promise<Uint8Array> => {
      const response = await this.http.send('get', this.http.url('/events/{id}/body', { id }), undefined, o);
      return new Uint8Array(await response.arrayBuffer());
    },
    curl: (id: string, query?: Query<'export-event-curl'>, o?: RequestOptions) => this.http.call('get', '/events/{id}/curl', { ...o, path: { id }, query }),
    compare: (id: string, otherId: string, o?: RequestOptions) => this.http.call('get', '/events/{id}/compare/{other_id}', { ...o, path: { id, other_id: otherId } }),
    verify: (id: string, body: S['VerifyEventRequest'] = {}, o?: RequestOptions) => this.http.call('post', '/events/{id}/verify', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/events/{id}', { ...o, path: { id } }),
    deleteMany: (eventIds: string[], o?: RequestOptions) => this.http.call('post', '/events/delete', { ...o, body: { event_ids: eventIds } }),
    toTestCase: (id: string, body: S['TestFromEventInput'] = {}, o?: RequestOptions) => this.http.call('post', '/events/{id}/test-case', { ...o, path: { id }, body }),
    /**
     * Opens the live stream. The iterator ends when the connection closes or `signal` aborts.
     * After a `resync` message (or a reconnect) fetch `events.list({ after })` to catch up.
     */
    stream: (options: StreamOptions = {}): AsyncGenerator<StreamMessage, void, undefined> => this.stream(options),
  };

  readonly destinations = {
    list: (query?: Query<'list-destinations'>, o?: RequestOptions) => this.http.call('get', '/destinations', { ...o, query }),
    iterate: (query?: Omit<Query<'list-destinations'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.destinations.list({ ...query, cursor }, o)),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/destinations/{id}', { ...o, path: { id } }),
    create: (body: DestinationInput, o?: RequestOptions) => this.http.call('post', '/destinations', { ...o, body }),
    update: (id: string, body: DestinationPatch, o?: RequestOptions) => this.http.call('patch', '/destinations/{id}', { ...o, path: { id }, body }),
    pause: (id: string, o?: RequestOptions) => this.destinations.update(id, { paused: true }, o),
    resume: (id: string, o?: RequestOptions) => this.destinations.update(id, { paused: false }, o),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/destinations/{id}', { ...o, path: { id } }),
    verify: (id: string, o?: RequestOptions) => this.http.call('post', '/destinations/{id}/verify', { ...o, path: { id } }),
    test: (id: string, o?: RequestOptions) => this.http.call('post', '/destinations/{id}/test', { ...o, path: { id } }),
  };

  readonly routes = {
    list: (query?: Query<'list-routes'>, o?: RequestOptions) => this.http.call('get', '/routes', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/routes/{id}', { ...o, path: { id } }),
    create: (body: RouteInput, o?: RequestOptions) => this.http.call('post', '/routes', { ...o, body }),
    update: (id: string, body: RoutePatch, o?: RequestOptions) => this.http.call('patch', '/routes/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/routes/{id}', { ...o, path: { id } }),
    /** Dry run: evaluates a route against a captured event and renders the request. Nothing is sent. */
    preview: (body: S['RoutePreviewInput'], o?: RequestOptions) => this.http.call('post', '/routes/preview', { ...o, body }),
  };

  readonly deliveries = {
    list: (query?: Query<'list-deliveries'>, o?: RequestOptions) => this.http.call('get', '/deliveries', { ...o, query }),
    iterate: (query?: Omit<Query<'list-deliveries'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.deliveries.list({ ...query, cursor }, o)),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/deliveries/{id}', { ...o, path: { id } }),
    request: (id: string, o?: RequestOptions) => this.http.call('get', '/deliveries/{id}/request', { ...o, path: { id } }),
    /** Continues a dead or cancelled delivery under the same identifier. */
    retry: (id: string, o?: RequestOptions) => this.http.call('post', '/deliveries/{id}/retry', { ...o, path: { id } }),
    cancel: (id: string, o?: RequestOptions) => this.http.call('post', '/deliveries/{id}/cancel', { ...o, path: { id } }),
  };

  readonly replays = {
    /** Shows what a replay would do. Nothing is sent or stored. */
    preview: (body: ReplayInput, o?: RequestOptions) => this.http.call('post', '/replays/preview', { ...o, body }),
    /** Creates new deliveries for existing events. Pass `idempotencyKey` to make the call safe to retry. */
    create: (body: ReplayInput, o?: RequestOptions) => this.http.call('post', '/replays', { ...o, body }),
    list: (query?: Query<'list-replays'>, o?: RequestOptions) => this.http.call('get', '/replays', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/replays/{id}', { ...o, path: { id } }),
  };

  readonly mocks = {
    list: (query?: Query<'list-mocks'>, o?: RequestOptions) => this.http.call('get', '/mocks', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/mocks/{id}', { ...o, path: { id } }),
    create: (body: MockInput, o?: RequestOptions) => this.http.call('post', '/mocks', { ...o, body }),
    update: (id: string, body: S['MockPatch'], o?: RequestOptions) => this.http.call('patch', '/mocks/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/mocks/{id}', { ...o, path: { id } }),
    listRules: (id: string, o?: RequestOptions) => this.http.call('get', '/mocks/{id}/rules', { ...o, path: { id } }),
    addRule: (id: string, body: MockRuleInput, o?: RequestOptions) => this.http.call('post', '/mocks/{id}/rules', { ...o, path: { id }, body }),
    updateRule: (id: string, ruleId: string, body: S['MockRulePatch'], o?: RequestOptions) =>
      this.http.call('patch', '/mocks/{id}/rules/{rule_id}', { ...o, path: { id, rule_id: ruleId }, body }),
    deleteRule: (id: string, ruleId: string, o?: RequestOptions) => this.http.call('delete', '/mocks/{id}/rules/{rule_id}', { ...o, path: { id, rule_id: ruleId } }),
    importOpenAPI: (id: string, body: S['MockImportInput'], o?: RequestOptions) => this.http.call('post', '/mocks/{id}/import-openapi', { ...o, path: { id }, body }),
    /** Request verification: counts recorded requests that match and compares with the expectation. */
    verify: (id: string, body: MockVerifyInput = {}, o?: RequestOptions) => this.http.call('post', '/mocks/{id}/verify', { ...o, path: { id }, body }),
    reset: (id: string, options?: { deleteRequests?: boolean } & RequestOptions) =>
      this.http.call('post', '/mocks/{id}/reset', { ...options, path: { id }, body: { delete_requests: options?.deleteRequests } }),
  };

  readonly tests = {
    templates: (o?: RequestOptions) => this.http.call('get', '/templates', o),
    /** Computes signature headers for a secret that you supply. */
    sign: (body: S['SignatureInput'], o?: RequestOptions) => this.http.call('post', '/signatures', { ...o, body }),
    validateSchema: (body: S['SchemaValidateInput'], o?: RequestOptions) => this.http.call('post', '/schema/validate', { ...o, body }),
    list: (query?: Query<'list-test-cases'>, o?: RequestOptions) => this.http.call('get', '/test-cases', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/test-cases/{id}', { ...o, path: { id } }),
    create: (body: TestCaseInput, o?: RequestOptions) => this.http.call('post', '/test-cases', { ...o, body }),
    update: (id: string, body: S['TestCasePatch'], o?: RequestOptions) => this.http.call('patch', '/test-cases/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/test-cases/{id}', { ...o, path: { id } }),
    run: (id: string, options?: { secret?: string } & RequestOptions) => this.http.call('post', '/test-cases/{id}/run', { ...options, path: { id }, body: { secret: options?.secret } }),
    /** Runs several test cases (or all) and returns a machine-readable summary for CI. */
    runSuite: (body: S['TestSuiteInput'] = {}, o?: RequestOptions) => this.http.call('post', '/test-runs', { ...o, body }),
    listRuns: (query?: Query<'list-test-runs'>, o?: RequestOptions) => this.http.call('get', '/test-runs', { ...o, query }),
  };

  private async *stream(options: StreamOptions): AsyncGenerator<StreamMessage, void, undefined> {
    const url = this.http.url('/stream' as never, undefined, { endpoint_id: options.endpointId, mock_id: options.mockId, types: options.types?.join(','), workspace_id: this.http.workspaceId });
    const response = await fetch(url, { headers: this.http.headers({ Accept: 'text/event-stream' }), signal: options.signal, credentials: 'same-origin' });
    if (!response.ok || !response.body) {
      // Reuse the error mapping of the HTTP client.
      await this.http.send('get', url, undefined, { signal: options.signal });
      return;
    }
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    let buffer = '';
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) return;
        buffer += value;
        let boundary: number;
        while ((boundary = buffer.indexOf('\n\n')) >= 0) {
          const block = buffer.slice(0, boundary);
          buffer = buffer.slice(boundary + 2);
          let type = '';
          let id = '';
          let data = '';
          for (const line of block.split('\n')) {
            if (line.startsWith('event: ')) type = line.slice(7);
            else if (line.startsWith('id: ')) id = line.slice(4);
            else if (line.startsWith('data: ')) data += line.slice(6);
          }
          if (type === 'event' || type === 'delivery' || type === 'resync') {
            yield { type, id, data: JSON.parse(data || '{}') } as StreamMessage;
          }
        }
      }
    } finally {
      reader.cancel().catch(() => undefined);
    }
  }
}
