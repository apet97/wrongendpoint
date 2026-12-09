import { Plug } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Automate', label: 'Connectors', to: '/app/connectors', icon: Plug, minRole: 'member',
  routes: [{ pattern: '/app/connectors/:binding?', Page: lazy(() => import('./Connectors')) }],
}] satisfies Destination[];
