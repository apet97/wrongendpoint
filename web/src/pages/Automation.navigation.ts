import { CalendarClock, GitBranch, Router } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  { section: 'Automate', label: 'Workflows', to: '/app/workflows', icon: GitBranch,
    routes: [{ pattern: '/app/workflows/:workflow?/:run?', Page: lazy(() => import('./Workflows')) }] },
  { section: 'Automate', label: 'Gateway', to: '/app/gateway', icon: Router,
    routes: [{ pattern: '/app/gateway', Page: lazy(() => import('./Gateway')) }] },
  { section: 'Automate', label: 'Schedules', to: '/app/schedules', icon: CalendarClock,
    routes: [{ pattern: '/app/schedules', Page: lazy(() => import('./Schedules')) }] },
] satisfies Destination[];
