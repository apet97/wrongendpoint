import { Component, lazy, Suspense, useEffect, useState, type ReactNode } from 'react';
import { Shell } from './components/Shell';
import { Dialog, ErrorState, Loading } from './components/ui';
import { Login, Register, Setup, OIDCCallback } from './pages/Auth';
import { ResetLinks, ResetPassword } from './pages/PasswordReset';
import { Landing } from './pages/Landing';
import { matchPath, navigate, safeNext, useLocation } from './router';
import { resolveDestination } from './navigation';
import { SessionProvider, useSession } from './session';

const MFA = lazy(() => import('./pages/MFA'));
const SubscriberPortal = lazy(() => import('./pages/SubscriberPortal'));
const SharedCapture = lazy(() => import('./pages/SharedCapture'));

class Boundary extends Component<{ children: ReactNode; resetKey: string }, { error: unknown }> {
  state = { error: null as unknown };
  static getDerivedStateFromError(error: unknown) {
    return { error };
  }
  componentDidUpdate(prev: { resetKey: string }) {
    if (prev.resetKey !== this.props.resetKey && this.state.error) this.setState({ error: null });
  }
  render() {
    return this.state.error ? <ErrorState error={this.state.error} retry={() => this.setState({ error: null })} /> : this.props.children;
  }
}

function Redirect({ to }: { to: string }) {
  useEffect(() => navigate(to, { replace: true }), [to]);
  return null;
}

function Routes() {
  const { path, query } = useLocation();
  const { me, workspace, instance } = useSession();

  if (path === '/subscriber-portal') return <Suspense fallback={<Loading />}><SubscriberPortal /></Suspense>;
  const share = matchPath('/shared-capture/:id', path);
  if (share?.id) return <Suspense fallback={<Loading />}><SharedCapture key={share.id} id={share.id} /></Suspense>;
  if (path === '/') return <Landing />;
  if (path === '/reset-password') return <ResetPassword/>;
  if (path === '/account/reset-links') return me ? <ResetLinks/> : <Redirect to="/login?next=/account/reset-links"/>;
  if (path === '/oidc/callback') return <OIDCCallback/>;
  if (path === '/login') return me ? <Redirect to={safeNext(query.get('next'))} /> : <Login />;
  if (path === '/setup') return me ? <Redirect to="/app/inbox" /> : <Setup />;
  if (path === '/register' || matchPath('/invite/:token', path)) return <Register />;

  if (path === '/account/security') {
    const returnTo = safeNext(query.get('next'), 'workspace');
    if (!me) return <Redirect to={`/login?next=${encodeURIComponent(path + window.location.search)}`} />;
    return <Suspense fallback={<Loading/>}><MFA returnTo={returnTo}/></Suspense>;
  }
  if (path === '/app' || path.startsWith('/app/')) {
    const bookmark = (path === '/app' ? '/app/inbox' : path) + window.location.search + window.location.hash;
    if (!me) return <Redirect to={instance.setup_required ? '/setup' : `/login?next=${encodeURIComponent(bookmark)}`} />;
    if (workspace?.require_mfa && !me.user.mfa_enabled) return <Redirect to={`/account/security?next=${encodeURIComponent(bookmark)}`}/>;
    if (!workspace) {
      return (
        <main className="center">
          <div className="card">
            <h1>No workspace</h1>
            <p className="muted">Your account is not a member of any workspace. Ask an administrator to invite you.</p>
          </div>
        </main>
      );
    }
    if (path === '/app') return <Redirect to={bookmark} />;
    const route = resolveDestination(path, workspace);
    if (route) {
      const { Page } = route;
      return (
        <Shell>
          <Boundary resetKey={path}>
            <Suspense fallback={<Loading />}>
              <Page />
            </Suspense>
          </Boundary>
        </Shell>
      );
    }
  }
  return (
    <main className="center">
      <div className="card">
        <h1>Page not found</h1>
        <p className="muted">There is nothing at {path}.</p>
        <a className="btn" href={me ? '/app/inbox' : '/'}>
          Go back
        </a>
      </div>
    </main>
  );
}

function EditConflict() {
  const [open, setOpen] = useState(false);
  useEffect(() => {
    const show = () => setOpen(true);
    window.addEventListener('we:stale-edit', show);
    return () => window.removeEventListener('we:stale-edit', show);
  }, []);
  return open ? <Dialog title="Changed by someone else" onClose={() => setOpen(false)} footer={<><button className="btn" onClick={() => setOpen(false)}>Keep draft</button><button className="btn primary" onClick={() => window.location.reload()}>Reload</button></>}><p>Your changes were not saved. Reload to discard your draft and see the current version.</p></Dialog> : null;
}

export function App() {
  return (
    <SessionProvider fallback={<Loading />}>
      <Routes />
      <EditConflict />
    </SessionProvider>
  );
}
