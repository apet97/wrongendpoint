import { History } from 'lucide-react';
import { useState } from 'react';
import type { components } from '@wrongendpoint/sdk';
import { atLeast, call, useGet, useInvalidate } from '../api';
import { Page } from '../components/Shell';
import { Dialog, Empty, ErrorState, Field, Loading, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, useLocation } from '../router';
import { useWorkspace } from '../session';

export default function Replays() {
  const sequence = useLocation().query.get('sequence');
  const q = useGet('/replays', { query: { limit: 100 } });
  const destinations = useGet('/destinations', { query: { limit: 200, include_archived: true } });
  const dest = (id?: string | null) => destinations.data?.items?.find((d) => d.id === id)?.name ?? 'a destination';
  return (
    <Page title="Replays" sub="History of replays. A replay creates new deliveries for stored events; the original events are never changed." wide>
      {sequence && <SequenceTimeline key={sequence} id={sequence} />}
      <div className="panel" tabIndex={0} aria-label="Replay history" style={{ overflowX: 'auto' }}>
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
                    {r.event_count === 1 ? '' : r.kind === 'events' ? 's' : ''} {r.modified && <span className="badge violet">edited</span>} {r.is_sequence && <span className="badge">sequence</span>}
                  </td>
                  <td>{r.target === 'routes' ? 'Endpoint routes' : r.target === 'destination' ? dest(r.destination_id) : 'Original destinations'}</td>
                  <td className="num">{r.delivery_count}</td>
                  <td className="muted truncate" style={{ maxWidth: 260 }}>
                    {r.note}
                  </td>
                  <td className="tight">
                    <Link className="btn sm" to={r.is_sequence ? `/app/replays?sequence=${r.id}` : `/app/deliveries?replay_id=${r.id}`}>
                      {r.is_sequence ? 'View sequence' : 'View deliveries'}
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

type Item = components['schemas']['SequenceReplayItem'];

function SequenceTimeline({ id }: { id: string }) {
  const admin = atLeast(useWorkspace(), 'admin');
  const rows = useGet('/replays/{id}/sequence', { path: { id } }, { refetchInterval: 3000 });
  const [settle, setSettle] = useState<Item>();
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  return <section className="panel pad" aria-label="Replay sequence">
    <div className="row gap-8"><h2 className="grow">Sequence timeline</h2><Link className="btn sm" to="/app/replays">Close</Link></div>
    {rows.isPending ? <Loading /> : rows.isError ? <ErrorState error={rows.error} /> :
      <div tabIndex={0} aria-label="Sequence items" style={{ overflowX: 'auto' }}>
        <table className="table"><thead><tr><th>Position</th><th>Source</th><th>Due</th><th>Result</th><th>Transmission</th></tr></thead>
        <tbody>{rows.data?.map(item => <tr key={item.delivery_id}>
          <td>{item.position}</td><td className="mono" title={item.event_id}>{item.event_id.slice(-12)}</td><td>{dateTime(item.due_at)}</td>
          <td>{item.status.replaceAll('_', ' ')}</td><td>
            {item.transmission_id && <code>{item.transmission_id}</code>}
            {admin && item.status === 'held' && item.transmission_id && <button className="btn sm" onClick={() => setSettle(item)}>Settle held item</button>}
          </td>
        </tr>)}</tbody></table>
      </div>}
    {settle?.transmission_id && <Dialog title="Settle held replay item" onClose={() => setSettle(undefined)}>
      <form className="col gap-12" onSubmit={async e => {
        e.preventDefault();
        const disposition = new FormData(e.currentTarget).get('disposition') as 'confirmed_received' | 'confirmed_not_received' | 'evidence_unavailable';
        setBusy(true);
        try {
          await call('post', '/replays/{id}/sequence/{delivery_id}/settle', { path: { id, delivery_id: settle.delivery_id },
            body: { disposition, transmission_id: settle.transmission_id! } });
          setSettle(undefined);
          invalidate('/replays/{id}/sequence');
        } catch (error) { toastError(error); } finally { setBusy(false); }
      }}>
        <Field label="Receiver evidence">{field => <select id={field} className="select" name="disposition" required defaultValue="">
          <option value="">Select a disposition</option><option value="confirmed_received">Receiver confirms receipt</option>
          <option value="confirmed_not_received">Receiver confirms no receipt</option><option value="evidence_unavailable">Evidence unavailable</option>
        </select>}</Field>
        <button className="btn primary" disabled={busy}>Record disposition</button>
      </form>
    </Dialog>}
  </section>;
}
