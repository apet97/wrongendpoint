import { FlaskConical, History } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Verify', label: 'Tests', to: '/app/tests', icon: FlaskConical,
    routes: [
      { pattern: '/app/tests/:tab?/:id?', Page: lazy(() => import('./Tests')) },
    ],
  },
  {
    section: 'Verify', label: 'Replays', to: '/app/replays', icon: History,
    routes: [
      { pattern: '/app/replays', Page: lazy(() => import('./Replays')) },
    ],
  },
] satisfies Destination[];
