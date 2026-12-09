import { useState } from 'react';
import { atLeast, call, useGet, useInvalidate } from '../api';
import { Page } from '../components/Shell';
import { confirm, ErrorState, Loading, Tabs, toastError } from '../components/ui';
import { Link } from '../router';
import { useWorkspace } from '../session';

export default function Gateway() {
  const ws = useWorkspace();
  const routes = useGet('/routes', { query: { limit: 200 } });
  const [route, setRoute] = useState('');
  const [cursor, setCursor] = useState<string>();
  const [tab, setTab] = useState<'admissions' | 'groups' | 'holds'>('admissions');
  const invalidate = useInvalidate();
  const log = useGet('/gateway/dispositions', { query: { route_id: route || undefined, cursor } }, { refetchInterval: 4000, enabled: tab === 'admissions' });
  const groups = useGet('/gateway/groups', { query: { route_id: route || undefined, cursor } }, { enabled: tab === 'groups', refetchInterval: 4000 });
  const holds = useGet('/gateway/holds', { query: { route_id: route || undefined, cursor } }, { enabled: tab === 'holds', refetchInterval: 4000 });
  const page = { admissions: log.data, groups: groups.data, holds: holds.data }[tab];
  const policy = routes.data?.items?.find(item => item.id === route)?.gateway;
  const canSkip = atLeast(ws, 'admin') && !ws.is_demo;

  const skip = async (delivery: string) => {
    if (!await confirm({ title: 'Skip held delivery?', body: 'This releases ordered successors. The receiver may already have accepted this delivery.', label: 'Skip delivery', danger: true })) return;
    try {
      await call('post', '/gateway/holds/{id}/skip', { path: { id: delivery } });
      invalidate('/gateway/dispositions', '/gateway/groups', '/gateway/holds');
    } catch (error) {
      toastError(error);
    }
  };

  return <Page title="Gateway" wide actions={<Link className="btn" to="/app/routes">Manage routes</Link>}>
    <div className="toolbar">
      <label className="row gap-8">Route
        <select className="select" value={route} onChange={e => { setRoute(e.target.value); setCursor(undefined); }}>
          <option value="">All routes</option>
          {routes.data?.items?.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
        </select>
      </label>
      {policy && <span className="muted">{policy.mode} · priority {policy.priority ?? 0}{policy.ordered ? ' · ordered' : ''}{policy.window_seconds ? ` · ${policy.window_seconds}s windows` : ''}{policy.dedup_seconds ? ` · ${policy.dedup_seconds}s deduplication` : ''}</span>}
    </div>
    <Tabs label="Gateway history" value={tab} onChange={value => { setTab(value); setCursor(undefined); }}
      tabs={[{ id: 'admissions', label: 'Admissions' }, { id: 'groups', label: 'Grouped deliveries' }, { id: 'holds', label: 'Holds' }]} />
    {tab === 'holds' && (holds.isPending ? <Loading /> : holds.isError ? <ErrorState error={holds.error} retry={() => void holds.refetch()} /> :
      <section className="panel" aria-label="Unresolved gateway holds" tabIndex={0} style={{ overflowX: 'auto' }}>
        <table className="table">
          <thead><tr><th>Delivery</th><th>Route</th><th>Destination</th><th>Recorded</th><th>History</th><th><span className="sr-only">Actions</span></th></tr></thead>
          <tbody>
            {holds.data.items?.map(hold => <tr key={hold.id}>
              <td className="mono" title={hold.id}>{hold.id.slice(-8)}</td>
              <td>{routes.data?.items?.find(r => r.id === hold.route_id)?.name ?? hold.route_id.slice(-8)}</td>
              <td className="mono" title={hold.destination_id}>{hold.destination_id.slice(-8)}</td>
              <td>{new Date(hold.recorded_at).toLocaleString()}</td>
              <td>{hold.purged_at ? 'Delivery purged' : 'Delivery retained'}</td>
              <td>{canSkip && <button className="btn sm" onClick={() => void skip(hold.id)}>Skip hold</button>}</td>
            </tr>)}
            {!holds.data.items?.length && <tr><td colSpan={6}>No unresolved holds for this filter.</td></tr>}
          </tbody>
        </table>
      </section>)}
    {tab === 'groups' && (groups.isPending ? <Loading /> : groups.isError ? <ErrorState error={groups.error} /> :
      <section className="panel" aria-label="Grouped deliveries" tabIndex={0} style={{ overflowX: 'auto' }}>
        <table className="table">
          <thead><tr><th>Delivery</th><th>Mode</th><th>Members</th><th>Window ends</th><th>State</th><th>Attempts</th><th><span className="sr-only">Actions</span></th></tr></thead>
          <tbody>{groups.data.items?.map(group => <tr key={group.id}>
            <td className="mono" title={group.id}>{group.id.slice(-8)}</td><td>{group.mode}</td><td>{group.member_count}</td>
            <td>{new Date(group.window_end).toLocaleString()}</td><td>{group.status}</td><td>{group.attempt_count}</td>
            <td>{canSkip && group.status === 'held' && <button className="btn sm" onClick={() => void skip(group.id)}>Skip hold</button>}</td>
          </tr>)}{!groups.data.items?.length && <tr><td colSpan={7}>No grouped deliveries for this filter.</td></tr>}</tbody>
        </table>
      </section>)}
    {tab === 'admissions' && (log.isPending ? <Loading /> : log.isError ? <ErrorState error={log.error} retry={() => void log.refetch()} /> :
      <section className="panel" aria-label="Gateway dispositions" tabIndex={0} style={{ overflowX: 'auto' }}>
        <table className="table">
          <thead><tr><th>Capture</th><th>Route revision</th><th>Disposition</th><th>Delivery</th><th>Admitted at</th><th><span className="sr-only">Actions</span></th></tr></thead>
          <tbody>
            {log.data.items?.map(item => <tr key={item.id}>
              <td><Link className="link mono" to={`/app/events/${item.event_id}`}>{item.event_id.slice(-8)}</Link></td>
              <td>{routes.data?.items?.find(r => r.id === item.route_id)?.name ?? item.route_id.slice(-8)} · {item.revision}</td>
              <td>{item.disposition.replaceAll('_', ' ')}</td>
              <td>{item.delivery_id && <span title={item.delivery_id}>{item.delivery_id.slice(-8)} · {item.delivery_state || 'expired'}</span>}</td>
              <td>{new Date(item.at).toLocaleString()}</td>
              <td>{canSkip && item.delivery_state === 'held' && item.delivery_id &&
                <button className="btn sm" onClick={() => void skip(item.delivery_id!)}>Skip hold</button>}</td>
            </tr>)}
            {!log.data.items?.length && <tr><td colSpan={6}>No gateway admissions for this filter.</td></tr>}
          </tbody>
        </table>
      </section>)}
    {(cursor || page?.next_cursor) && <div className="toolbar">
      {cursor && <button className="btn" onClick={() => setCursor(undefined)}>Latest</button>}
      {page?.next_cursor && <button className="btn" onClick={() => setCursor(page?.next_cursor)}>Older records</button>}
    </div>}
  </Page>;
}
