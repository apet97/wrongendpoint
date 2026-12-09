import { Send } from 'lucide-react';
import { lazy } from 'react';
import type { Destination } from '../navigation';

export default [{
  section: 'Develop', label: 'HTTP Client', to: '/app/http-client', icon: Send,
  routes: [{ pattern: '/app/http-client/:collection?/:request?', Page: lazy(() => import('./HTTPClient')) }],
}] satisfies Destination[];
