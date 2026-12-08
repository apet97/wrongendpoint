import { Cable } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Develop', label: 'Tunnels', to: '/app/tunnels', icon: Cable,
  routes: [{ pattern: '/app/tunnels/:id?', Page: lazy(() => import('./Tunnels')) }],
}] satisfies Destination[];
