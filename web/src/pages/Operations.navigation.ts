import { Activity, Send } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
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
