import { QueryClient, replaceEqualDeep, useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query';
import { WrongEndpoint, WrongEndpointError, type CallInit, type HttpMethod, type PathsWith, type Workspace } from '@wrongendpoint/sdk';

export * from '@wrongendpoint/sdk';

export const we = new WrongEndpoint({ baseUrl: '' });
export const api = we.http;

const WS_KEY = 'we.workspace';

export function currentWorkspaceId(): string | undefined {
  return api.workspaceId;
}

export function selectWorkspace(id: string | undefined) {
  api.workspaceId = id;
  if (id) localStorage.setItem(WS_KEY, id);
  else localStorage.removeItem(WS_KEY);
}

export function rememberedWorkspace(): string | null {
  return localStorage.getItem(WS_KEY);
}

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 5_000,
      refetchOnWindowFocus: false,
      retry: (count, error) => !(error instanceof WrongEndpointError && error.status < 500) && count < 2,
    },
  },
});

export function useGet<P extends PathsWith<'get'>>(path: P, init?: CallInit<P, 'get'>, options?: { enabled?: boolean; refetchInterval?: number | false | ((query: { state: { data?: unknown } }) => number | false); staleTime?: number }) {
  return useQuery({
    queryKey: [api.workspaceId ?? '', path, init?.path ?? null, init?.query ?? null],
    queryFn: ({ signal }) => api.call('get', path, { ...init, signal } as CallInit<P, 'get'>),
    ...options,
  });
}

export function useFeaturePages<T>(
  path: string,
  resource: string,
  load: (cursor: string | undefined, signal: AbortSignal) => Promise<{ items?: T[] | null; next_cursor?: string }>,
  options?: { refetchInterval?: number; enabled?: boolean },
) {
  const query = useInfiniteQuery({
    queryKey: [api.workspaceId ?? '', path, 'pages', resource],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => load(pageParam, signal),
    getNextPageParam: last => last.next_cursor || undefined,
    ...options,
  });
  return { ...query, data: query.data?.pages.flatMap(page => page.items ?? []) };
}

export function useInvalidate() {
  const qc = useQueryClient();
  return (...paths: string[]) => {
    for (const p of paths) {
      void qc.invalidateQueries({ predicate: (q) => typeof q.queryKey[1] === 'string' && (q.queryKey[1] as string).startsWith(p) });
    }
  };
}

const editable = new Set<string>(['/alert-rules/{id}', '/workspace', '/projects/{id}', '/endpoints/{id}', '/destinations/{id}', '/routes/{id}', '/mocks/{id}', '/mocks/{id}/rules/{rule_id}', '/test-cases/{id}']);

export async function call<M extends HttpMethod, P extends PathsWith<M>>(method: M, path: P, init?: CallInit<P, M> & { baseline?: object }) {
  if ((method !== 'patch' && method !== 'put' && method !== 'delete') || !editable.has(path)) return api.call(method, path, init);
  const baseline = init?.baseline;
  if (!baseline) throw new Error('Cannot save without the version that was opened. Reload the page.');
  const workspace = api.workspaceId;
  const stale = () => window.dispatchEvent(new Event('we:stale-edit'));
  let ifMatch = api.etag(baseline);
  if (!ifMatch) {
    const response = await api.send('get', api.url(path, init.path as Record<string, unknown>), undefined);
    const latest: unknown = await response.json();
    const same = path === '/mocks/{id}/rules/{rule_id}' && latest !== null && typeof latest === 'object' &&
      'revision' in latest && 'revision' in baseline
      ? latest.revision === baseline.revision
      : replaceEqualDeep(baseline, latest) === baseline;
    if (!same) {
      stale();
      throw new Error('Changed by someone else. Reload before saving.');
    }
    ifMatch = response.headers.get('ETag') ?? undefined;
  }
  if (!ifMatch || workspace !== api.workspaceId) throw new Error('Cannot confirm the resource version. Reload the page.');
  try {
    return await api.call(method, path, { ...init, ifMatch });
  } catch (err) {
    if (err instanceof WrongEndpointError && err.status === 412) stale();
    throw err;
  }
}

export function errorMessage(err: unknown): string {
  if (err instanceof WrongEndpointError) {
    const field = err.errors.find((e) => e.location && e.message && !err.message.includes(e.message));
    return field ? `${err.message} (${field.location}: ${field.message})` : err.message;
  }
  if (err instanceof Error) return err.message;
  return String(err);
}

const rank: Record<string, number> = { viewer: 1, member: 2, admin: 3, owner: 4 };
export function atLeast(ws: Pick<Workspace, 'role'> | undefined, role: 'viewer' | 'member' | 'admin' | 'owner'): boolean {
  return (rank[ws?.role ?? ''] ?? 0) >= rank[role]!;
}
