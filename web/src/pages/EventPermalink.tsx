import { ArrowLeft } from 'lucide-react';
import { useGet } from '../api';
import { Inspector } from '../components/Inspector';
import { ErrorState, Loading } from '../components/ui';
import { Link, navigate, useParams } from '../router';

/** /app/events/:id — a stable link to one event, wherever it was captured. */
export default function EventPermalink() {
  const { event = '' } = useParams('/app/events/:event');
  const q = useGet('/events/{id}', { path: { id: event } });
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const back = q.data.mock_id ? `/app/mocks/${q.data.mock_id}/requests` : `/app/inbox/${q.data.endpoint_id ?? 'all'}`;
  return (
    <div className="page">
      <div className="pane-head">
        <Link to={back} className="btn ghost sm">
          <ArrowLeft /> {q.data.mock_id ? 'Mock requests' : 'Inbox'}
        </Link>
      </div>
      <div className="col grow" style={{ gap: 0, minHeight: 0 }}>
        <Inspector eventId={event} onDeleted={() => navigate(back)} />
      </div>
    </div>
  );
}
