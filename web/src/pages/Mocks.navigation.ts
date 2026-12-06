import { Boxes } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Develop', label: 'Mocks', to: '/app/mocks', icon: Boxes,
    routes: [
      { pattern: '/app/mocks/:mock?/:tab?/:event?', Page: lazy(() => import('./Mocks')) },
    ],
  },
] satisfies Destination[];
