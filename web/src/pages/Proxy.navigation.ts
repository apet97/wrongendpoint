import { ArrowLeftRight } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Develop', label: 'Proxy', to: '/app/proxy', icon: ArrowLeftRight,
  routes: [{ pattern: '/app/proxy/:route?/:exchange?', Page: lazy(() => import('./Proxy')) }],
}] satisfies Destination[];
