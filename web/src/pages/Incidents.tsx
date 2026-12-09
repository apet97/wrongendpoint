import { BellRing } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, useGet, useInvalidate } from '../api';
import { Page } from '../components/Shell';
import { Empty, ErrorState, Loading, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, useLocation } from '../router';
import { useWorkspace } from '../session';

export default function Incidents() {
  const { query } = useLocation();
  const admin = atLeast(useWorkspace(), 'admin');
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const [cursor, setCursor] = useState<string[]>([]);
  const incidents = useGet('/incidents', { query: { monitor_id: query.get('monitor') ?? undefined, limit: 50, cursor: cursor.at(-1) } }, { refetchInterval: 6000 });
  const monitors = useGet('/monitors', { query: { limit: 100 } });
  const invalidate = useInvalidate();
  const active = incidents.data?.items?.find(i => i.id === selected);
  const timeline = useGet('/incidents/{id}/timeline', { path: { id: active?.id ?? '' }, query: { limit: 100 } }, { enabled: !!active, refetchInterval: 5000 });
  return <Page title="Incidents" wide actions={admin && <Link className="btn" to="/app/settings/alerts">Alert rules</Link>}>
    {incidents.isPending ? <Loading /> : incidents.isError ? <ErrorState error={incidents.error} /> : !incidents.data.items?.length ?
      <Empty icon={<BellRing />} title="No incidents">Failures outside maintenance appear here.</Empty> :
      <div className="col gap-12">
        <div className="panel" tabIndex={0} aria-label="Incident list" style={{ overflowX: 'auto' }}>
          <table className="table"><thead><tr><th>Monitor</th><th>Opened</th><th>Status</th><th>Failures</th><th>Timeline</th></tr></thead>
            <tbody>{incidents.data.items.map(i => <tr key={i.id}>
              <td>{monitors.data?.items?.find(m => m.id === i.monitor_id)?.name ?? i.monitor_id}</td>
              <td>{dateTime(i.opened_at)}</td><td>{i.resolved_at ? 'Resolved' : 'Open'}</td><td>{i.failures}</td>
              <td><button className="btn sm" aria-pressed={active?.id === i.id} onClick={() => setSelected(i.id)}>View timeline</button></td>
            </tr>)}</tbody></table>
          <div className="row pad gap-8">
            <button className="btn sm" disabled={!cursor.length} onClick={() => setCursor(cursor.slice(0,-1))}>Newer</button>
            <button className="btn sm" disabled={!incidents.data.next_cursor} onClick={() =>
              incidents.data?.next_cursor && setCursor([...cursor, incidents.data.next_cursor])}>Older</button>
          </div>
        </div>
        {active && <section className="panel pad" aria-label="Incident timeline">
          <div className="row gap-8"><h2 className="grow">Timeline</h2>
            {admin && <button className="btn sm" disabled={busy} onClick={async () => {
              setBusy(true);
              try {
                await call('patch', '/incidents/{id}', { path: { id: active.id }, body: { resolved: !active.resolved_at } });
                invalidate('/incidents', '/incidents/{id}/timeline');
              } catch (error) {
                toastError(error);
              } finally {
                setBusy(false);
              }
            }}>{active.resolved_at ? 'Reopen incident' : 'Resolve incident'}</button>}
          </div>
          {timeline.isPending ? <Loading /> : timeline.isError ? <ErrorState error={timeline.error} /> :
            <ol>{timeline.data.items?.map(entry => <li key={entry.id}>{dateTime(entry.at)} · {entry.kind}</li>)}</ol>}
        </section>}
      </div>}
  </Page>;
}
