import { RotateCw, Send, X } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, useGet, useInvalidate, type Delivery } from '../api';
import { DeliveryDetail } from '../components/DeliveryDetail';
import { ReplayDialog, type ReplayRequest } from '../components/ReplayDialog';
import { DeliveryBadge, Empty, ErrorState, HttpStatus, Loading, Tabs, confirm, toast, toastError } from '../components/ui';
import { ago } from '../lib/format';
import { Link, navigate, useLocation, useParams } from '../router';
import { useWorkspace } from '../session';

const recoveryLimit = 50;

type Status = '' | Delivery['status'];

export default function Deliveries() {
  const { delivery } = useParams('/app/deliveries/:delivery?');
  const { query } = useLocation();
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const status = (query.get('status') ?? '') as Status;
  const replayId = query.get('replay_id') ?? undefined;
  const destinationId = query.get('destination_id') ?? undefined;
  const [cursor, setCursor] = useState<string[]>([]);
  const [checked, setChecked] = useState<Set<string>>(new Set());
  const [recoveryIDs, setRecoveryIDs] = useState<Set<string> | null>(null);
  const [replay, setReplay] = useState<ReplayRequest | null>(null);
  const q = useGet('/deliveries', { query: { status: status || undefined, replay_id: replayId, destination_id: destinationId, limit: 50, cursor: cursor[cursor.length - 1] } }, { refetchInterval: 5000 });
  const queue = useGet('/metrics/queue', undefined, { refetchInterval: 5000 });
  const destinations = useGet('/destinations', { query: { limit: 200, include_archived: true } });

  const setParam = (key: string, value: string | undefined) => {
    const p = new URLSearchParams(query);
    if (value) p.set(key, value);
    else p.delete(key);
    setCursor([]);
    setChecked(new Set());
    setRecoveryIDs(null);
    navigate(`/app/deliveries${delivery ? `/${delivery}` : ''}${p.size ? `?${p}` : ''}`, { replace: true });
  };
  const detailPath = (id?: string) => `/app/deliveries${id ? `/${id}` : ''}${query.size ? `?${query}` : ''}`;
  const open = (id?: string) => navigate(detailPath(id));
  const items = q.data?.items ?? [];
  const recoveryMode = recoveryIDs !== null;
  const selected = recoveryIDs ?? checked;
  const [recovering, setRecovering] = useState(false);
  const invalidate = useInvalidate();
  const recover = async () => {
    if (!recoveryIDs?.size || recoveryIDs.size > recoveryLimit) return;
    const deliveryIDs = [...recoveryIDs];
    if (!await confirm({ title: 'Recover selected deliveries?', label: 'Recover deliveries',
      body: `Requeue ${deliveryIDs.length} selected deliveries as one operation. Each delivery must have an available source and no prior attempt.` })) return;
    setRecovering(true);
    try {
      const recovered = await call('post', '/deliveries/recover', { body: { delivery_ids: deliveryIDs } });
      toast(`Requeued ${recovered?.length ?? 0} deliveries.`);
      setRecoveryIDs(null);
      invalidate('/deliveries', '/metrics/queue');
    } catch (error) { toastError(error); } finally { setRecovering(false); }
  };
  const toggle = (id: string) => {
    const next = new Set(selected);
    if (next.has(id)) next.delete(id);
    else if (!recoveryMode || next.size < recoveryLimit) next.add(id);
    if (recoveryMode) setRecoveryIDs(next);
    else setChecked(next);
  };

  return (
    <div className="split" style={{ gridTemplateColumns: delivery ? 'minmax(0, 1fr) minmax(360px, 46%)' : 'minmax(0, 1fr)' }}>
      <section className="pane" aria-label="Deliveries">
        <header className="page-head">
          <div className="col grow" style={{ gap: 0 }}>
            <h1>Deliveries</h1>
            <span className="sub">Each delivery forwards one event to one destination. <Link className="link" to="/app/gateway">Gateway admissions and grouped deliveries</Link></span>
          </div>
          {queue.data && (
            <span className="row muted num gap-12">
              <span>{queue.data.pending} pending</span>
              <span>{queue.data.running} sending</span>
              <span style={{ color: queue.data.dead ? 'var(--red)' : undefined }}>{queue.data.dead} dead</span>
            </span>
          )}
        </header>
        <Tabs
          label="Delivery status"
          value={status}
          onChange={(v) => setParam('status', v || undefined)}
          tabs={[
            { id: '', label: 'All' },
            { id: 'pending', label: 'Pending' },
            { id: 'running', label: 'Sending' },
            { id: 'succeeded', label: 'Delivered' },
            { id: 'dead', label: <>Dead letters {queue.data?.dead ? <span className="badge red">{queue.data.dead}</span> : null}</> },
            { id: 'cancelled', label: 'Cancelled' },
            { id: 'held', label: 'Held' },
          ]}
        />
        <div className="toolbar">
          <select className="select" style={{ width: 200 }} aria-label="Filter by destination" value={destinationId ?? ''} onChange={(e) => setParam('destination_id', e.target.value || undefined)}>
            <option value="">All destinations</option>
            {destinations.data?.items?.map((d) => (
              <option key={d.id} value={d.id}>
                {d.name}
              </option>
            ))}
          </select>
          {replayId && (
            <button className="chip" aria-pressed="true" onClick={() => setParam('replay_id', undefined)}>
              Replay {replayId.slice(-8)} <X size={12} />
            </button>
          )}
          <span className="grow" />
          {canWrite && recoveryMode && <>
            <span className="num muted" role="status">{selected.size} of {recoveryLimit} selected for recovery</span>
            <button className="btn sm" disabled={recovering || !selected.size} onClick={() => void recover()}>Recover unsent</button>
            <button className="btn sm" disabled={recovering} onClick={() => setRecoveryIDs(null)}>Cancel recovery</button>
          </>}
          {canWrite && !recoveryMode && <>
            {(status === 'dead' || status === 'cancelled') &&
              <button className="btn sm" onClick={() => setRecoveryIDs(new Set())}>Select for recovery</button>}
            {checked.size > 0 && <>
              <span className="num muted">{checked.size} selected</span>
              <button className="btn sm" onClick={() => setReplay({ deliveryIds: [...checked] })}>
                <Send /> Replay selected
              </button>
            </>}
          </>}
          <button className="btn ghost icon sm" aria-label="Refresh" onClick={() => void q.refetch()}>
            <RotateCw />
          </button>
        </div>
        <div className="pane-scroll">
          {q.isPending ? (
            <Loading />
          ) : q.isError ? (
            <ErrorState error={q.error} retry={() => void q.refetch()} />
          ) : items.length === 0 ? (
            <Empty icon={<Send />} title={status === 'dead' ? 'No dead letters' : 'No deliveries'}>
              {status === 'dead' ? 'Deliveries that exhaust their retries or fail permanently are listed here, ready to be inspected, retried or replayed.' : 'Deliveries appear when an event matches a route, or when you replay an event.'}
            </Empty>
          ) : (
            <>
              <table className="table">
                <thead>
                  <tr>
                    {canWrite && <th className="tight"><span className="sr-only">Select delivery</span></th>}
                    <th>Status</th>
                    <th>Destination</th>
                    <th>Attempts</th>
                    <th>Last response</th>
                    <th>Detail</th>
                    <th>Created</th>
                  </tr>
                </thead>
                <tbody>
                  {items.map((d: Delivery) => (
                    <tr key={d.id} className="clickable" aria-selected={d.id === delivery} onClick={() => open(d.id)}>
                      {canWrite && (
                        <td className="tight" onClick={(e) => e.stopPropagation()}>
                          <input type="checkbox" disabled={d.status === 'held' || d.is_sequence || (recoveryMode && (recovering || (!selected.has(d.id) && selected.size >= recoveryLimit)))}
                            aria-label={recoveryMode ? `Select for recovery to ${d.destination_name}` : `Select delivery to ${d.destination_name}`} checked={selected.has(d.id)} onChange={() => toggle(d.id)} style={{ accentColor: 'var(--ink)' }} />
                        </td>
                      )}
                      <td className="tight">
                        <DeliveryBadge status={d.status} />
                      </td>
                      <td>
                        <Link to={detailPath(d.id)} onClick={(e) => e.stopPropagation()}><strong>{d.destination_name}</strong></Link> {d.trigger === 'replay' && <span className="badge outline">replay</span>}
                      </td>
                      <td className="num">
                        {d.attempt_count}/{d.max_attempts}
                      </td>
                      <td>
                        <HttpStatus code={d.last_status_code} />
                      </td>
                      <td className="muted truncate" style={{ maxWidth: 280 }} title={d.last_error}>
                        {d.status === 'pending' && d.attempt_count > 0 ? `next attempt ${ago(d.next_attempt_at)}` : d.last_error}
                      </td>
                      <td className="muted tight" title={d.created_at}>
                        {ago(d.created_at)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
              <div className="row pad">
                <button className="btn" disabled={cursor.length === 0} onClick={() => setCursor(cursor.slice(0, -1))}>
                  Newer
                </button>
                <button className="btn" disabled={!q.data?.has_more} onClick={() => q.data?.next_cursor && setCursor([...cursor, q.data.next_cursor])}>
                  Older
                </button>
              </div>
            </>
          )}
        </div>
      </section>
      {delivery && (
        <section className="pane" aria-label="Delivery detail">
          <div className="pane-head">
            <h2 className="grow">Delivery</h2>
            <button className="btn ghost icon sm" aria-label="Close" onClick={() => open(undefined)}>
              <X />
            </button>
          </div>
          <div className="pane-scroll">
            <DeliveryDetail key={delivery} id={delivery} canWrite={canWrite} showEventLink onReplay={(id) => setReplay({ deliveryIds: [id] })} />
          </div>
        </section>
      )}
      {replay && <ReplayDialog request={replay} onClose={() => { setReplay(null); setChecked(new Set()); }} />}
    </div>
  );
}
