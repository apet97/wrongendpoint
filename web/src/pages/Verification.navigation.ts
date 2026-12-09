import { FileCheck, Gauge } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Verify', label: 'Contracts', to: '/app/contracts', icon: FileCheck,
    routes: [{ pattern: '/app/contracts/:id?', Page: lazy(() => import('./Contracts')) }],
  },
  {
    section: 'Verify', label: 'Performance', to: '/app/performance', icon: Gauge,
    routes: [{ pattern: '/app/performance/:id?/:run?', Page: lazy(() => import('./Performance')) }],
  },
] satisfies Destination[];
