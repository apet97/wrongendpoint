import { Component, lazy, Suspense, useEffect, useState, type ReactNode } from 'react';
import { Shell } from './components/Shell';
import { Dialog, ErrorState, Loading } from './components/ui';
import { Login, Register, Setup, OIDCCallback, safeNext } from './pages/Auth';
import { ResetLinks, ResetPassword } from './pages/PasswordReset';
import { Landing } from './pages/Landing';
import { matchPath, navigate, useLocation } from './router';
import { SessionProvider, useSession } from './session';

const MFA = lazy(() => import('./pages/MFA'));
const Inbox = lazy(() => import('./pages/Inbox'));
const Compare = lazy(() => import('./pages/Compare'));
const Deliveries = lazy(() => import('./pages/Deliveries'));
const Destinations = lazy(() => import('./pages/Destinations'));
const RoutesPage = lazy(() => import('./pages/Routes'));
const Replays = lazy(() => import('./pages/Replays'));
const Mocks = lazy(() => import('./pages/Mocks'));
const Tests = lazy(() => import('./pages/Tests'));
const Operations = lazy(() => import('./pages/Operations'));
const Settings = lazy(() => import('./pages/Settings'));
const ApiReference = lazy(() => import('./pages/ApiReference'));
const EventPermalink = lazy(() => import('./pages/EventPermalink'));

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

const APP_ROUTES: Array<[string, React.ComponentType]> = [
  ['/app/inbox/:endpoint?/:event?', Inbox],
  ['/app/events/:event', EventPermalink],
  ['/app/compare/:left/:right', Compare],
  ['/app/deliveries/:delivery?', Deliveries],
  ['/app/destinations/:destination?', Destinations],
  ['/app/routes/:route?', RoutesPage],
  ['/app/replays', Replays],
  ['/app/mocks/:mock?/:tab?/:event?', Mocks],
  ['/app/tests/:tab?/:id?', Tests],
  ['/app/operations', Operations],
  ['/app/settings/:section?', Settings],
  ['/app/api', ApiReference],
];

function Routes() {
  const { path, query } = useLocation();
  const { me, workspace, instance } = useSession();

  if (path === '/') return <Landing />;
  if (path === '/reset-password') return <ResetPassword/>;
  if (path === '/account/reset-links') return me ? <ResetLinks/> : <Redirect to="/login?next=/account/reset-links"/>;
  if (path === '/oidc/callback') return <OIDCCallback/>;
  if (path === '/login') return me ? <Redirect to={safeNext(query.get('next'))} /> : <Login />;
  if (path === '/setup') return me ? <Redirect to="/app/inbox" /> : <Setup />;
  if (path === '/register' || matchPath('/invite/:token', path)) return <Register />;

  if (path === '/account/security') return me ? <Suspense fallback={<Loading/>}><MFA/></Suspense> : <Redirect to="/login?next=/account/security"/>;
  if (path.startsWith('/app')) {
    if (!me) return <Redirect to={instance.setup_required ? '/setup' : `/login?next=${encodeURIComponent(path)}`} />;
    if (workspace?.require_mfa && !me.user.mfa_enabled) return <Redirect to="/account/security"/>;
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
    if (path === '/app') return <Redirect to="/app/inbox" />;
    for (const [pattern, Page] of APP_ROUTES) {
      if (matchPath(pattern, path)) {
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
