import { Braces } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Automate', label: 'Mappings', to: '/app/mappings', icon: Braces,
  routes: [{ pattern: '/app/mappings/:profile?', Page: lazy(() => import('./Mappings')) }],
}] satisfies Destination[];
