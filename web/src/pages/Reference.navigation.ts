import { BookOpen } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Develop', label: 'API reference', to: '/app/api', icon: BookOpen,
    routes: [
      { pattern: '/app/api', Page: lazy(() => import('./ApiReference')) },
    ],
  },
] satisfies Destination[];
