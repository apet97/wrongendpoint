import { Activity, BellRing, Send } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  { section: 'Operate', label: 'Monitoring', to: '/app/monitoring', icon: Activity,
    routes: [{ pattern: '/app/monitoring', Page: lazy(() => import('./Monitoring')) }] },
  { section: 'Operate', label: 'Incidents', to: '/app/incidents', icon: BellRing,
    routes: [{ pattern: '/app/incidents', Page: lazy(() => import('./Incidents')) }] },
  {
    section: 'Operate', label: 'Operations', to: '/app/operations', icon: Activity,
    routes: [
      { pattern: '/app/operations', Page: lazy(() => import('./Operations')) },
    ],
  },
  {
    section: 'Operate', label: 'Deliveries', to: '/app/deliveries', icon: Send,
    routes: [
      { pattern: '/app/deliveries/:delivery?', Page: lazy(() => import('./Deliveries')) },
    ],
    shortcuts: [{ label: 'Dead letters', to: '/app/deliveries?status=dead' }],
  },
] satisfies Destination[];
