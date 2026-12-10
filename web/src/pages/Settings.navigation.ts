import { Settings } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export const settingsTabs = [
  { id: 'workspace', label: 'Workspace' },
  { id: 'members', label: 'Members' },
  { id: 'tokens', label: 'API tokens' },
  { id: 'projects', label: 'Projects' },
  { id: 'environments', label: 'Environments', minRole: 'admin' },
  { id: 'configuration', label: 'Configuration', minRole: 'admin' },
  { id: 'secrets', label: 'Secrets', minRole: 'admin' },
  { id: 'alerts', label: 'Alerts', minRole: 'admin' },
  { id: 'audit', label: 'Audit log', minRole: 'admin' },
  { id: 'account', label: 'Account' },
] as const;

const Page = lazy(() => import('./Settings'));
const tabs = settingsTabs.map(tab => ({
  label: tab.label,
  to: '/app/settings/' + tab.id,
  minRole: 'minRole' in tab ? tab.minRole : undefined,
}));

export default [{
  section: 'Manage', label: 'Settings', paletteLabel: 'Workspace settings', to: '/app/settings/workspace', icon: Settings,
  routes: [{ pattern: '/app/settings', Page }, ...tabs.map(t => ({ pattern: t.to, Page, minRole: t.minRole }))],
  shortcuts: tabs.filter(t => t.to !== '/app/settings/workspace'),
}] satisfies Destination[];
