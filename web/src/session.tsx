import { useQuery, useQueryClient } from '@tanstack/react-query';
import { createContext, useContext, useEffect, useMemo, type ReactNode } from 'react';
import { WrongEndpointError, api, call, rememberedWorkspace, selectWorkspace, type Instance, type Workspace, type components } from './api';

type Me = components['schemas']['Me'];

interface SessionValue {
  instance: Instance;
  me: Me | null;
  workspace: Workspace | undefined;
  refresh: () => Promise<void>;
  switchWorkspace: (id: string) => void;
  signOut: () => Promise<void>;
}

const SessionContext = createContext<SessionValue | null>(null);

export function useSession(): SessionValue {
  const v = useContext(SessionContext);
  if (!v) throw new Error('useSession outside of SessionProvider');
  return v;
}

/** Workspace of the signed-in user. Only use below the authenticated shell. */
export function useWorkspace(): Workspace {
  const { workspace } = useSession();
  if (!workspace) throw new Error('no workspace');
  return workspace;
}

export function SessionProvider({ children, fallback }: { children: ReactNode; fallback: ReactNode }) {
  const qc = useQueryClient();
  const instance = useQuery({ queryKey: ['instance'], queryFn: () => call('get', '/instance'), staleTime: 60_000 });
  const me = useQuery({
    queryKey: ['me'],
    queryFn: async () => {
      try {
        return await call('get', '/auth/me');
      } catch (err) {
        if (err instanceof WrongEndpointError && err.status === 401) return null;
        throw err;
      }
    },
    staleTime: 30_000,
  });

  const workspace = useMemo(() => {
    const list = me.data?.workspaces ?? [];
    return list.find((w) => w.id === (api.workspaceId ?? rememberedWorkspace())) ?? list[0];
  }, [me.data]);
  // Keep the SDK's workspace header in sync before any child query runs.
  if (workspace && api.workspaceId !== workspace.id) selectWorkspace(workspace.id);
  useEffect(() => {
    if (me.data === null) selectWorkspace(undefined);
  }, [me.data]);

  if (instance.isPending || me.isPending) {
    if (instance.fetchStatus === 'paused' || me.fetchStatus === 'paused') {
      return (
        <div className="center">
          <div className="card" role="alert">
            <h1>You are offline</h1>
            <p className="muted">WrongEndpoint loads as soon as the network connection returns.</p>
          </div>
        </div>
      );
    }
    return <>{fallback}</>;
  }
  if (instance.isError || !instance.data) {
    return (
      <div className="center">
        <div className="card" role="alert">
          <h1>Cannot reach the server</h1>
          <p className="muted">The WrongEndpoint API did not respond. Check that the server is running, then reload.</p>
          <button className="btn" onClick={() => void instance.refetch()}>
            Retry
          </button>
        </div>
      </div>
    );
  }

  const value: SessionValue = {
    instance: instance.data,
    me: me.data ?? null,
    workspace,
    refresh: async () => {
      await Promise.all([qc.invalidateQueries({ queryKey: ['me'] }), qc.invalidateQueries({ queryKey: ['instance'] })]);
    },
    switchWorkspace: (id) => {
      selectWorkspace(id);
      qc.clear();
      void qc.invalidateQueries();
      window.location.assign('/app/inbox');
    },
    signOut: async () => {
      await call('post', '/auth/logout').catch(() => undefined);
      selectWorkspace(undefined);
      qc.clear();
      window.location.assign('/login');
    },
  };
  return <SessionContext.Provider value={value}>{children}</SessionContext.Provider>;
}
