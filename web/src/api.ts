import { QueryClient, useQuery, useQueryClient } from '@tanstack/react-query';
import { WrongEndpoint, WrongEndpointError, type CallInit, type HttpMethod, type PathsWith, type Workspace } from '@wrongendpoint/sdk';

export * from '@wrongendpoint/sdk';

/** The web application uses the public SDK with the session cookie. */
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

/** Typed GET query bound to the OpenAPI contract. The workspace is part of the cache key. */
export function useGet<P extends PathsWith<'get'>>(path: P, init?: CallInit<P, 'get'>, options?: { enabled?: boolean; refetchInterval?: number | false; staleTime?: number }) {
  return useQuery({
    queryKey: [api.workspaceId ?? '', path, init?.path ?? null, init?.query ?? null],
    queryFn: ({ signal }) => api.call('get', path, { ...init, signal } as CallInit<P, 'get'>),
    ...options,
  });
}

export function useInvalidate() {
  const qc = useQueryClient();
  return (...paths: string[]) => {
    for (const p of paths) {
      void qc.invalidateQueries({ predicate: (q) => typeof q.queryKey[1] === 'string' && (q.queryKey[1] as string).startsWith(p) });
    }
  };
}

export function call<M extends HttpMethod, P extends PathsWith<M>>(method: M, path: P, init?: CallInit<P, M>) {
  return api.call(method, path, init);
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
