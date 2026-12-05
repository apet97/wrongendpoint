import { History } from 'lucide-react';
import { useGet } from '../api';
import { Page } from '../components/Shell';
import { Empty, ErrorState, Loading } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link } from '../router';

export default function Replays() {
  const q = useGet('/replays', { query: { limit: 100 } });
  const destinations = useGet('/destinations', { query: { limit: 200, include_archived: true } });
  const dest = (id?: string | null) => destinations.data?.items?.find((d) => d.id === id)?.name ?? 'a destination';
  return (
    <Page title="Replays" sub="History of replays. A replay creates new deliveries for stored events; the original events are never changed." wide>
      <div className="panel">
        {q.isPending ? (
          <Loading />
        ) : q.isError ? (
          <ErrorState error={q.error} />
        ) : (q.data.items ?? []).length === 0 ? (
          <Empty icon={<History />} title="No replays yet">
            Open an event and choose Replay, or select several events or failed deliveries and replay them together.
          </Empty>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>When</th>
                <th>By</th>
                <th>What</th>
                <th>Target</th>
                <th>Deliveries</th>
                <th>Note</th>
                <th className="tight"><span className="sr-only">Replay actions</span></th>
              </tr>
            </thead>
            <tbody>
              {(q.data.items ?? []).map((r) => (
                <tr key={r.id}>
                  <td className="tight">{dateTime(r.created_at)}</td>
                  <td>{r.actor_label}</td>
                  <td>
                    {r.event_count} {r.kind === 'events' ? 'event' : 'delivery'}
                    {r.event_count === 1 ? '' : r.kind === 'events' ? 's' : ''} {r.modified && <span className="badge violet">edited</span>}
                  </td>
                  <td>{r.target === 'routes' ? 'Endpoint routes' : r.target === 'destination' ? dest(r.destination_id) : 'Original destinations'}</td>
                  <td className="num">{r.delivery_count}</td>
                  <td className="muted truncate" style={{ maxWidth: 260 }}>
                    {r.note}
                  </td>
                  <td className="tight">
                    <Link className="btn sm" to={`/app/deliveries?replay_id=${r.id}`}>
                      View deliveries
                    </Link>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </Page>
  );
}
