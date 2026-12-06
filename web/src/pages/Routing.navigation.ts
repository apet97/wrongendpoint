import { Route, Target } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Automate', label: 'Routes', to: '/app/routes', icon: Route,
    routes: [
      { pattern: '/app/routes/:route?', Page: lazy(() => import('./Routes')) },
    ],
  },
  {
    section: 'Automate', label: 'Destinations', to: '/app/destinations', icon: Target,
    routes: [
      { pattern: '/app/destinations/:destination?', Page: lazy(() => import('./Destinations')) },
    ],
  },
] satisfies Destination[];
