import { HttpClient, type BoundProxyRoute, type ClientOptions, type ProxyForwardOptions, type RequestOptions } from './client.js';
import type { components, operations } from './generated/openapi.js';

export { HttpClient, type BoundProxyRoute, type ProxyForwardOptions, type ProxyForwardResult, type ClientOptions, type RequestOptions, type CallInit, type HttpMethod, type PathsWith, type ResultOf } from './client.js';
export { WrongEndpointError, ConnectionError, TimeoutError, type ErrorDetail } from './errors.js';
export type { components, operations, paths } from './generated/openapi.js';

type S = components['schemas'];
type Query<K extends keyof operations> = NonNullable<operations[K]['parameters']['query']>;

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
export type TestRunRecovery = S['TestRunRecovery'];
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

export interface Page<T> {
  items: T[] | null;
  next_cursor?: string;
  has_more: boolean;
}

export async function* paginate<T>(fetchPage: (cursor: string | undefined) => Promise<Page<T>>): AsyncGenerator<T, void, undefined> {
  let cursor: string | undefined;
  for (;;) {
    const page = await fetchPage(cursor);
    for (const item of page.items ?? []) yield item;
    if (!page.has_more || !page.next_cursor) return;
    cursor = page.next_cursor;
  }
}

export type StreamMessage =
  | { type: 'event'; id: string; data: Event }
  | { type: 'delivery'; data: { delivery_id: string; status: Delivery['status'] } }
  | { type: 'resync'; data: Record<string, never> };

export interface StreamOptions {
  endpointId?: string;
  mockId?: string;
  types?: Array<'event' | 'delivery'>;
  signal?: AbortSignal;
}

export type OperationIndex = { paths: Record<string, Record<string, {operationId: string; summary: string; parameters?: {in: string; name: string}[]}>> };
type SparseItems = { events: Event; deliveries: Delivery; destinations: Destination; 'test-cases': TestCase };
type AgentInputs = { endpoints: [EndpointInput, EndpointPatch]; routes: [RouteInput, RoutePatch]; destinations: [DestinationInput, DestinationPatch]; mocks: [MockInput, S['MockPatch']] };

export class WrongEndpoint {
  readonly http: HttpClient;

  constructor(options: ClientOptions = {}) {
    this.http = new HttpClient(options);
  }

  proxy = {
    forward: <M extends BoundProxyRoute['method']>(route: BoundProxyRoute<M>, options: ProxyForwardOptions<NoInfer<M>>) =>
      this.http.forwardProxy(route, options),
  };

  instance = (o?: RequestOptions) => this.http.call('get', '/instance', o);

  async agentGuide(o?: RequestOptions): Promise<string> {
    const r = await this.http.send('get', `${this.http.baseUrl}/llms.txt`, undefined, o);
    if (!r.headers.get('content-type')?.startsWith('text/plain')) throw new Error('server did not return an agent guide');
    return r.text();
  }

  async compactSpec(o?: RequestOptions): Promise<OperationIndex> {
    return (await this.http.send('get', this.http.url('/openapi.json', undefined, {compact: true}), undefined, o)).json();
  }

  async selectFields<C extends keyof SparseItems, K extends keyof SparseItems[C] & string>(collection: C, fields: readonly K[], query: Record<string, string | number> = {}, options?: RequestOptions): Promise<Page<Pick<SparseItems[C], K>>> {
    if (!fields.length) throw new TypeError('select at least one field');
    const response = await this.http.send('get', this.http.url('/'+collection, undefined, {...query, fields: fields.join(',')}), undefined, options);
    if (!response.headers.get('content-type')?.startsWith('application/vnd.wrongendpoint.sparse+json')) throw new Error('server did not return selected fields');
    return response.json();
  }

  async dryRun<C extends keyof AgentInputs>(collection: C, input: {create: AgentInputs[C][0]} | {id: string; update: AgentInputs[C][1]}, o?: RequestOptions): Promise<S['ValidationResult']> {
    const create = 'create' in input, template = '/previews/'+collection+(create?'':'/{id}');
    const doc = await this.compactSpec(o);
    if (!doc.paths?.[template]?.post) throw new Error('server does not advertise dry_run; no mutation sent');
    const response = await this.http.send('post', this.http.url(template, create?undefined:{id:input.id}), create?input.create:input.update, o);
    const result = await response.json();
    if (result?.valid !== true) throw new Error('server did not return a validation result');
    return result;
  }

  permissions = (o?: RequestOptions) => this.http.call('get','/me/permissions',o);

  readonly passwordReset = {
    issue:(email:string,o?:RequestOptions)=>this.http.call('post','/admin/password-reset-links',{...o,body:{email}}),
    history:(o?:RequestOptions)=>this.http.call('get','/admin/password-reset-links',o),
    redeem:(token:string,password:string,o?:RequestOptions)=>this.http.call('post','/auth/reset-password',{...o,body:{token,password}}),
  };

  readonly oidc = {
    start:(o?:RequestOptions)=>this.http.call('post','/auth/oidc/start',o),
    complete:(state:string,code:string,o?:RequestOptions)=>this.http.call('post','/auth/oidc/complete',{...o,body:{state,code}}),
  };

  readonly mfa = {
    enroll: (o?: RequestOptions) => this.http.call('post','/me/mfa/enroll',o),
    confirm: (code: string, o?: RequestOptions) => this.http.call('post','/me/mfa/confirm',{...o,body:{code}}),
    complete: (challenge: string, code: string, o?: RequestOptions) => this.http.call('post','/auth/mfa/complete',{...o,body:{challenge,code}}),
    resetMember: (id: string, o?: RequestOptions) => this.http.call('post','/workspace/members/{user_id}/reset-mfa',{...o,path:{user_id:id}}),
  };

  readonly workspace = {
    update: (body: S['UpdateWorkspaceRequest'],o?:RequestOptions)=>this.http.call('patch','/workspace',{...o,body}),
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
    send: (id: string, body: SendInput, o?: RequestOptions) => this.http.call('post', '/endpoints/{id}/send', { ...o, path: { id }, body }),
    listSecrets: (id: string, o?: RequestOptions) => this.http.call('get', '/endpoints/{id}/secrets', { ...o, path: { id } }),
    addSecret: (id: string, body: S['AddEndpointSecretRequest'], o?: RequestOptions) => this.http.call('post', '/endpoints/{id}/secrets', { ...o, path: { id }, body }),
    deleteSecret: (id: string, secretId: string, o?: RequestOptions) =>
      this.http.call('delete', '/endpoints/{id}/secrets/{secret_id}', { ...o, path: { id, secret_id: secretId } }),
  };

  readonly events = {
    context: (id: string, o?: RequestOptions) => this.http.call('get','/events/{id}/context',{...o,path:{id}}),
    wait: (after: string, wait=30, o?: RequestOptions) => this.http.call('get','/events',{timeoutMs:(wait+5)*1000,...o,query:{after,wait}}),
    list: (query?: Query<'list-events'>, o?: RequestOptions) => this.http.call('get', '/events', { ...o, query }),
    iterate: (query?: Omit<Query<'list-events'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.events.list({ ...query, cursor }, o)),
    get: (id: string, options?: { reveal?: boolean } & RequestOptions) => this.http.call('get', '/events/{id}', { ...options, path: { id }, query: { reveal: options?.reveal } }),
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
    stream: (options: StreamOptions = {}): AsyncGenerator<StreamMessage, void, undefined> => this.stream(options),
  };

  readonly alerts = {
    list: (query?: Query<'list-alert-rules'>, o?: RequestOptions) => this.http.call('get', '/alert-rules', { ...o, query }),
    history: (query?: Query<'list-alert-history'>, o?: RequestOptions) => this.http.call('get', '/alert-history', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/alert-rules/{id}', { ...o, path: { id } }),
    create: (body: S['AlertInput'], o?: RequestOptions) => this.http.call('post', '/alert-rules', { ...o, body }),
    replace: (id: string, body: S['AlertInput'], o?: RequestOptions) => this.http.call('put', '/alert-rules/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/alert-rules/{id}', { ...o, path: { id } }),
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
    preview: (body: S['RoutePreviewInput'], o?: RequestOptions) => this.http.call('post', '/routes/preview', { ...o, body }),
  };

  readonly deliveries = {
    diagnose: (id: string,o?: RequestOptions) => this.http.call('get','/deliveries/{id}/diagnosis',{...o,path:{id}}),
    wait: (id: string,wait=30,o?: RequestOptions) => this.http.call('get','/deliveries/{id}',{timeoutMs:(wait+5)*1000,...o,path:{id},query:{wait_for:'final',wait}}),
    list: (query?: Query<'list-deliveries'>, o?: RequestOptions) => this.http.call('get', '/deliveries', { ...o, query }),
    iterate: (query?: Omit<Query<'list-deliveries'>, 'cursor'>, o?: RequestOptions) => paginate((cursor) => this.deliveries.list({ ...query, cursor }, o)),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/deliveries/{id}', { ...o, path: { id } }),
    request: (id: string, o?: RequestOptions) => this.http.call('get', '/deliveries/{id}/request', { ...o, path: { id } }),
    retry: (id: string, o?: RequestOptions) => this.http.call('post', '/deliveries/{id}/retry', { ...o, path: { id } }),
    cancel: (id: string, o?: RequestOptions) => this.http.call('post', '/deliveries/{id}/cancel', { ...o, path: { id } }),
  };

  readonly configuration = {
    plan: (id: string, body: S['ConfigurationInput'], o?: RequestOptions) =>
      this.http.call('post', '/environments/{id}/configuration/plan', { ...o, path: { id }, body }),
    apply: (id: string, input: S['ConfigurationInput'], plan: S['ConfigurationPlanned'], idempotencyKey: string, o?: RequestOptions) =>
      this.http.call('post', '/environments/{id}/configuration/apply', {
        ...o, path: { id }, body: { ...input, approval: plan.approval, digest: plan.digest }, idempotencyKey,
      }),
    history: (id: string, before?: number, o?: RequestOptions) =>
      this.http.call('get', '/environments/{id}/configuration/history', { ...o, path: { id }, query: { before } }),
  };

  readonly replays = {
    preview: (body: ReplayInput, o?: RequestOptions) => this.http.call('post', '/replays/preview', { ...o, body }),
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
    verify: (id: string, body: MockVerifyInput = {}, o?: RequestOptions) => this.http.call('post', '/mocks/{id}/verify', { ...o, path: { id }, body }),
    reset: (id: string, options?: { deleteRequests?: boolean } & RequestOptions) =>
      this.http.call('post', '/mocks/{id}/reset', { ...options, path: { id }, body: { delete_requests: options?.deleteRequests } }),
  };

  readonly tests = {
    templates: (o?: RequestOptions) => this.http.call('get', '/templates', o),
    sign: (body: S['SignatureInput'], o?: RequestOptions) => this.http.call('post', '/signatures', { ...o, body }),
    validateSchema: (body: S['SchemaValidateInput'], o?: RequestOptions) => this.http.call('post', '/schema/validate', { ...o, body }),
    list: (query?: Query<'list-test-cases'>, o?: RequestOptions) => this.http.call('get', '/test-cases', { ...o, query }),
    get: (id: string, o?: RequestOptions) => this.http.call('get', '/test-cases/{id}', { ...o, path: { id } }),
    create: (body: TestCaseInput, o?: RequestOptions) => this.http.call('post', '/test-cases', { ...o, body }),
    update: (id: string, body: S['TestCasePatch'], o?: RequestOptions) => this.http.call('patch', '/test-cases/{id}', { ...o, path: { id }, body }),
    delete: (id: string, o?: RequestOptions) => this.http.call('delete', '/test-cases/{id}', { ...o, path: { id } }),
    run: (id: string, options?: { secret?: string } & RequestOptions) => this.http.call('post', '/test-cases/{id}/run', { ...options, path: { id }, body: { secret: options?.secret } }),
    runSuite: (body: S['TestSuiteInput'] = {}, o?: RequestOptions) => this.http.call('post', '/test-runs', { ...o, body }),
    listSuites: (query?: Query<'list-test-suites'>, o?: RequestOptions) => this.http.call('get', '/test-suites', { ...o, query }),
    getSuite: (id: string, revision?: number, o?: RequestOptions) =>
      this.http.call('get', '/test-suites/{id}', { ...o, path: { id }, query: { revision } }),
    createSuite: (body: S['TestSuiteDefinition'], o?: RequestOptions) => this.http.call('post', '/test-suites', { ...o, body }),
    reviseSuite: (id: string, revision: number, body: S['TestSuiteDefinition'], o?: RequestOptions) =>
      this.http.call('put', '/test-suites/{id}', { ...o, path: { id }, query: { revision }, body }),
    runMatrix: (id: string, revision: number, idempotencyKey: string, o?: RequestOptions) =>
      this.http.call('post', '/test-suites/{id}/runs', { ...o, path: { id }, idempotencyKey, body: { revision } }),
    getMatrixRun: (id: string, o?: RequestOptions) => this.http.call('get', '/test-suite-runs/{id}', { ...o, path: { id } }),
    listSnapshots: (id: string, revision?: number, o?: RequestOptions) =>
      this.http.call('get', '/test-suites/{id}/snapshots', { ...o, path: { id }, query: { revision } }),
    approveSnapshot: (id: string, body: S['SuiteSnapshotApproval'], o?: RequestOptions) =>
      this.http.call('post', '/test-suites/{id}/snapshots', { ...o, path: { id }, body }),
    listRuns: (query?: Query<'list-test-runs'>, o?: RequestOptions) => this.http.call('get', '/test-runs', { ...o, query }),
  };

  private async *stream(options: StreamOptions): AsyncGenerator<StreamMessage, void, undefined> {
    const url = this.http.url('/stream' as never, undefined, { endpoint_id: options.endpointId, mock_id: options.mockId, types: options.types?.join(','), workspace_id: this.http.workspaceId });
    const response = await fetch(url, { headers: this.http.headers({ Accept: 'text/event-stream' }), signal: options.signal, credentials: 'same-origin' });
    if (!response.ok || !response.body) {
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
