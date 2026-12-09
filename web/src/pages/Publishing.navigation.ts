import { Send } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Automate', label: 'Publishing', to: '/app/publishing', icon: Send,
  routes: [{ pattern: '/app/publishing/:id?', Page: lazy(() => import('./Publishing')) }],
}] satisfies Destination[];
