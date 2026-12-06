import { Inbox } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [
  {
    section: 'Develop', label: 'Inbox', to: '/app/inbox', icon: Inbox,
    routes: [
      { pattern: '/app/inbox/:endpoint?/:event?', Page: lazy(() => import('./Inbox')) },
      { pattern: '/app/compare/:left/:right', Page: lazy(() => import('./Compare')) },
      { pattern: '/app/events/:event', Page: lazy(() => import('./EventPermalink')) },
    ],
  },
] satisfies Destination[];
