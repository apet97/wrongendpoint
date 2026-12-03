import { atLeast } from '../api';
import { RouteList } from '../components/RouteEditor';
import { Page } from '../components/Shell';
import { useWorkspace } from '../session';

export default function RoutesPage() {
  const ws = useWorkspace();
  return (
    <Page title="Routes" sub="All routes of the workspace. To add a route, open an endpoint and choose Routes." wide>
      <RouteList canWrite={atLeast(ws, 'member')} />
    </Page>
  );
}
