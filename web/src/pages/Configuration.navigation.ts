import { FileCog } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Manage', label: 'Configuration', to: '/app/configuration', icon: FileCog, minRole: 'admin',
  routes: [{ pattern: '/app/configuration/:kind?/:id?', Page: lazy(() => import('./Configuration')) }],
}] satisfies Destination[];
