import {
  Check, ChevronsUpDown, LogOut, Menu as MenuIcon, Monitor, Moon, Search, Settings, Sun, WifiOff,
} from 'lucide-react';
import { useEffect, useState, type ReactNode } from 'react';
import { useGet } from '../api';
import { destinations, resolveDestination, sections, visible } from '../navigation';
import { Link, navigate, useLocation } from '../router';
import { useSession } from '../session';
import { useTheme } from '../lib/theme';
import { CommandPalette } from './CommandPalette';
import { Logo } from './Logo';
import { Menu, useModalDialog } from './ui';

function useOnline() {
  const [online, setOnline] = useState(navigator.onLine);
  useEffect(() => {
    const on = () => setOnline(true);
    const off = () => setOnline(false);
    window.addEventListener('online', on);
    window.addEventListener('offline', off);
    return () => {
      window.removeEventListener('online', on);
      window.removeEventListener('offline', off);
    };
  }, []);
  return online;
}

function MobileNavigation({ children, onClose }: { children: ReactNode; onClose: () => void }) {
  const modal = useModalDialog(onClose);
  useEffect(() => {
    const wide = window.matchMedia('(min-width: 861px)');
    const closeIfWide = () => { if (wide.matches) onClose(); };
    wide.addEventListener('change', closeIfWide);
    return () => wide.removeEventListener('change', closeIfWide);
  }, [onClose]);
  return <dialog {...modal} className="mobile-navigation" aria-label="Navigation"><div className="rail"><button className="btn sm" onClick={onClose}>Close navigation</button>{children}</div></dialog>;
}

function NavigationPanel({ open, onClose, children }: { open: boolean; onClose: () => void; children: ReactNode }) {
  return open ? <MobileNavigation onClose={onClose}>{children}</MobileNavigation> : <aside className="rail">{children}</aside>;
}

export function Shell({ children }: { children: ReactNode }) {
  const { path } = useLocation();
  const { me, workspace, switchWorkspace, signOut, instance } = useSession();
  const [theme, setTheme] = useTheme();
  const [open, setOpen] = useState(false);
  const [palette, setPalette] = useState(false);
  const online = useOnline();
  const queue = useGet('/metrics/queue', undefined, { refetchInterval: 15_000 });

  useEffect(() => setOpen(false), [path]);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setPalette(true);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  const nextTheme = theme === 'system' ? 'light' : theme === 'light' ? 'dark' : 'system';
  const ThemeIcon = theme === 'system' ? Monitor : theme === 'light' ? Sun : Moon;
  const current = workspace && resolveDestination(path, workspace)?.destination;
  const dead = queue.data?.dead ?? 0;

  return (
    <div className="shell">
      <header className="mobile-bar">
        <button className="btn ghost icon" aria-label="Open navigation" aria-haspopup="dialog" aria-expanded={open} onClick={() => setOpen(true)}>
          <MenuIcon />
        </button>
        <Link to="/app/inbox" className="brand">
          <Logo size={18} /> WrongEndpoint
        </Link>
        <span className="grow" />
        <button className="btn ghost icon" aria-label="Search and commands" onClick={() => setPalette(true)}>
          <Search />
        </button>
      </header>
      <NavigationPanel open={open} onClose={() => setOpen(false)}>
        <div className="rail-head col gap-4">
          <Link to="/app/inbox" className="brand" style={{ padding: '4px 6px' }}>
            <Logo /> WrongEndpoint
          </Link>
          <Menu
            align="left"
            trigger={(props) => (
              <button className="nav-item" style={{ border: '1px solid var(--border)', background: 'var(--bg)' }} {...props}>
                <span className="truncate grow">{workspace?.name ?? 'No workspace'}</span>
                <ChevronsUpDown />
              </button>
            )}
          >
            {(close) => (
              <>
                <div className="menu-label">Workspaces</div>
                {me?.workspaces?.map((w) => (
                  <button
                    key={w.id}
                    role="menuitem"
                    onClick={() => {
                      close();
                      if (w.id !== workspace?.id) switchWorkspace(w.id);
                    }}
                  >
                    <span className="truncate grow">{w.name}</span>
                    <span className="faint">{w.role}</span>
                    {w.id === workspace?.id && <Check />}
                  </button>
                ))}
                <hr />
                <button
                  role="menuitem"
                  onClick={() => {
                    close();
                    navigate('/app/settings/workspace');
                  }}
                >
                  <Settings /> Workspace settings
                </button>
              </>
            )}
          </Menu>
        </div>
        <nav className="nav" aria-label="Main">
          <button className="nav-item" onClick={() => setPalette(true)}>
            <Search /> Search
            <span className="count">
              <span className="kbd">⌘K</span>
            </span>
          </button>
          {sections.map(section => {
            const items = destinations.filter(d => d.section === section && workspace && visible(d, workspace));
            return items.length > 0 && (
              <div key={section} role="group" aria-labelledby={`nav-${section}`}>
                <div className="nav-label" id={`nav-${section}`}>{section}</div>
                {items.map(item => (
                  <Link key={item.to} to={item.to} className="nav-item" aria-current={current === item ? 'page' : undefined} onClick={() => setOpen(false)}>
                    <item.icon /> {item.label}
                    {item.to === '/app/deliveries' && dead > 0 && (
                      <span className="count" title={`${dead} dead letters`}><span className="badge red">{dead}</span></span>
                    )}
                  </Link>
                ))}
              </div>
            );
          })}
        </nav>
        <div className="rail-foot">
          <button className="nav-item" onClick={() => setTheme(nextTheme)} aria-label={`Theme: ${theme}. Switch to ${nextTheme}`}>
            <ThemeIcon /> Theme: {theme}
          </button>
          <Menu
            align="left"
            trigger={(props) => (
              <button className="nav-item" {...props}>
                <span className="truncate grow">{me?.user.email}</span>
                <ChevronsUpDown />
              </button>
            )}
          >
            {(close) => (
              <>
                <button
                  role="menuitem"
                  onClick={() => {
                    close();
                    navigate('/app/settings/account');
                  }}
                >
                  <Settings /> Account
                </button>
                <button role="menuitem" onClick={() => void signOut()}>
                  <LogOut /> Sign out
                </button>
              </>
            )}
          </Menu>
        </div>
      </NavigationPanel>
      <main className="main">
        {!online && (
          <div className="banner red" role="status">
            <WifiOff /> You are offline. Data on screen may be out of date; live updates resume when the connection returns.
          </div>
        )}
        {instance.demo && workspace?.is_demo && (
          <div className="banner blue" role="status">
            Demo workspace with synthetic data. Forwarding is limited to the built-in sink, and the workspace is deleted automatically
            {workspace.expires_at ? ` at ${new Date(workspace.expires_at).toLocaleTimeString()}` : ''}.
          </div>
        )}
        {children}
      </main>
      {palette && <CommandPalette onClose={() => setPalette(false)} />}
    </div>
  );
}

export function Page({ title, sub, actions, children, wide }: { title: ReactNode; sub?: ReactNode; actions?: ReactNode; children: ReactNode; wide?: boolean }) {
  return (
    <div className="page">
      <header className="page-head">
        <div className="col grow" style={{ gap: 0 }}>
          <h1>{title}</h1>
          {sub && <span className="sub">{sub}</span>}
        </div>
        {actions}
      </header>
      <div className="page-body">
        <div className={`content ${wide ? 'wide' : ''}`}>{children}</div>
      </div>
    </div>
  );
}
