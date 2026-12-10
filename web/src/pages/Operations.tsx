import { errorMessage } from '../api';
import { Field } from '../components/ui';
import { useState } from 'react';
import { useGet, type Overview } from '../api';
import { Page } from '../components/Shell';
import { ErrorState, Loading, Segment } from '../components/ui';
import { bytes, ms, num, percent } from '../lib/format';
import { Link } from '../router';

type Window = '1h' | '6h' | '24h' | '7d';

function Chart({ data }: { data: Overview }) {
  const buckets = data.buckets ?? [];
  const W = 960;
  const H = 160;
  const pad = { l: 34, r: 8, t: 8, b: 20 };
  const max = Math.max(1, ...buckets.map((b) => Math.max(b.events, b.succeeded + b.failed)));
  const step = (W - pad.l - pad.r) / Math.max(1, buckets.length);
  const bw = Math.max(1, step - 2);
  const y = (v: number) => pad.t + (H - pad.t - pad.b) * (1 - v / max);
  const label = (iso: string) => {
    const d = new Date(iso);
    return data.window_seconds > 86400 ? d.toLocaleDateString('en-GB', { day: '2-digit', month: 'short' }) : d.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit' });
  };
  const ticks = [0, Math.floor(buckets.length / 3), Math.floor((2 * buckets.length) / 3), buckets.length - 1].filter((i, idx, a) => i >= 0 && a.indexOf(i) === idx);
  return (
    <svg className="chart" viewBox={`0 0 ${W} ${H}`} role="img" aria-label={`Events and delivery attempts per ${data.bucket_seconds / 60} minutes. ${data.events} events, ${data.succeeded} successful and ${data.failed} failed attempts in total.`} preserveAspectRatio="none">
      {[0, 0.5, 1].map((f) => (
        <g key={f}>
          <line className="grid" x1={pad.l} x2={W - pad.r} y1={y(max * f)} y2={y(max * f)} />
          <text x={pad.l - 4} y={y(max * f) + 3} textAnchor="end">
            {Math.round(max * f)}
          </text>
        </g>
      ))}
      {buckets.map((b, i) => {
        const x = pad.l + i * step + 1;
        const half = bw / 2 - 0.5;
        return (
          <g key={b.start}>
            <title>{`${label(b.start)} — ${b.events} events, ${b.succeeded} delivered, ${b.failed} failed, ${b.retries} retries`}</title>
            <rect className="bar-events" x={x} width={half} y={y(b.events)} height={y(0) - y(b.events)} />
            <rect className="bar-ok" x={x + half + 1} width={half} y={y(b.succeeded)} height={y(0) - y(b.succeeded)} />
            <rect className="bar-fail" x={x + half + 1} width={half} y={y(b.succeeded + b.failed)} height={y(b.succeeded) - y(b.succeeded + b.failed)} />
          </g>
        );
      })}
      {ticks.map((i) => buckets[i] && (
        <text key={i} x={pad.l + i * step + step / 2} y={H - 5} textAnchor="middle">
          {label(buckets[i]!.start)}
        </text>
      ))}
    </svg>
  );
}

function Stat({ label, value, foot, tone }: { label: string; value: React.ReactNode; foot?: React.ReactNode; tone?: 'red' | 'amber' }) {
  return (
    <div className="stat">
      <div className="label">{label}</div>
      <div className="value" style={{ color: tone ? `var(--${tone})` : undefined }}>
        {value}
      </div>
      {foot && <div className="foot">{foot}</div>}
    </div>
  );
}

function Activity({ title, rows, link, okLabel, failLabel }: { title: string; rows: Overview['endpoints']; link: (id: string) => string; okLabel: string; failLabel: string }) {
  const max = Math.max(1, ...(rows ?? []).map((r) => r.total));
  return (
    <div className="panel" style={{ minWidth: 0, overflowX: 'auto' }}>
      <div className="panel-head">
        <h2>{title}</h2>
      </div>
      {(rows ?? []).length === 0 ? (
        <div className="pad muted">No activity in this window.</div>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>Name</th>
              <th style={{ width: '30%' }}>Volume</th>
              <th className="tight">{okLabel}</th>
              <th className="tight">{failLabel}</th>
            </tr>
          </thead>
          <tbody>
            {(rows ?? []).map((r) => (
              <tr key={r.id}>
                <td>
                  <Link className="link" to={link(r.id)}>
                    {r.name}
                  </Link>
                </td>
                <td>
                  <div className="row">
                    <div className="meter grow">
                      <span style={{ width: `${(r.total / max) * 100}%` }} />
                    </div>
                    <span className="num muted">{num(r.total)}</span>
                  </div>
                </td>
                <td className="tight num">{num(r.succeeded)}</td>
                <td className="tight num" style={{ color: r.failed ? 'var(--red)' : undefined }}>
                  {num(r.failed)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

function Correlation() {
  const [kind, setKind] = useState<'capture' | 'workflow'>('capture');
  const [id, setID] = useState('');
  const [lookup, setLookup] = useState<{ id: string; kind: 'capture' | 'workflow' }>();
  const valid = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(id.trim());
  const query = useGet('/correlation/{id}', { path: { id: lookup?.id ?? '' }, query: { kind: lookup?.kind ?? 'capture' } }, { enabled: !!lookup });
  return <section className="panel" aria-label="Operation trace">
    <div className="panel-head"><h2>Operation trace</h2></div>
    <form className="panel-body col" onSubmit={e => { e.preventDefault(); if (valid) setLookup({ id: id.trim(), kind }); }}>
      <div className="form-grid">
        <Field label="Trace source">{field => <select id={field} className="input" value={kind} onChange={e => { setKind(e.target.value as typeof kind); setLookup(undefined); }}>
          <option value="capture">Capture</option><option value="workflow">Workflow run</option>
        </select>}</Field>
        <Field label="Operation ID">{field => <input id={field} className="input" value={id} onChange={e => { setID(e.target.value); setLookup(undefined); }} />}</Field>
      </div>
      <div><button type="submit" className="btn" disabled={!valid || (!!lookup && query.isFetching)}>Find related operations</button></div>
      {lookup && (query.isPending ? <Loading /> : query.isError ? <p role="alert">{errorMessage(query.error)}</p> :
        query.data?.links?.length ? <>
          <ul>{query.data.links.map(edge => <li key={`${edge.kind}-${edge.id}-${edge.via_id}`}>{edge.kind} <code>{edge.id}</code> · via <code>{edge.via_id}</code></li>)}</ul>
          {query.data.truncated && <p>Showing the first 100 related operations.</p>}
        </> : <p role="status">No related operations found.</p>)}
    </form>
  </section>;
}

export default function Operations() {
  const [window, setWindow] = useState<Window>('24h');
  const q = useGet('/metrics/overview', { query: { window } }, { refetchInterval: 10_000 });
  const usage = useGet('/workspace/usage', undefined, { refetchInterval: 30_000 });
  const d = q.data;
  const finished = d ? d.succeeded + d.failed + d.lost : 0;
  const u = usage.data;
  const pct = (a: number, b: number) => (b > 0 ? Math.min(100, (a / b) * 100) : 0);
  return (
    <Page
      wide
      title="Operations"
      sub="Is traffic arriving, are deliveries succeeding, and is anything stuck?"
      actions={<Segment label="Time window" value={window} onChange={setWindow} options={[{ value: '1h', label: '1 h' }, { value: '6h', label: '6 h' }, { value: '24h', label: '24 h' }, { value: '7d', label: '7 d' }]} />}
    >
      {q.isPending ? (
        <Loading />
      ) : q.isError || !d ? (
        <ErrorState error={q.error} retry={() => void q.refetch()} />
      ) : (
        <>
          <div className="stats">
            <Stat label="Events received" value={num(d.events)} foot={d.invalid_signatures ? `${num(d.invalid_signatures)} failed signature checks` : 'all signature checks passed or not configured'} />
            <Stat label="Delivery success" value={finished ? percent(d.succeeded, finished) : '-'} foot={`${num(d.succeeded)} of ${num(finished)} attempts`} tone={finished && d.succeeded / finished < 0.9 ? 'amber' : undefined} />
            <Stat label="Retries" value={num(d.retries)} foot={d.lost ? `${num(d.lost)} attempts lost to worker restarts` : 'attempts after the first'} />
            <Stat label="Dead-lettered" value={num(d.dead_lettered)} foot={<Link className="link" to="/app/deliveries?status=dead">{num(d.queue.dead)} in the dead-letter queue</Link>} tone={d.dead_lettered ? 'red' : undefined} />
            <Stat label="Latency p50 / p90 / p99" value={<small>{d.latency.count ? `${ms(d.latency.p50_ms)} / ${ms(d.latency.p90_ms)} / ${ms(d.latency.p99_ms)}` : '–'}</small>} foot={d.latency.count ? `slowest ${ms(d.latency.max_ms)} · ${num(d.latency.count)} measured` : 'No measured delivery attempts'} />
            <Stat
              label="Queue"
              value={num(d.queue.pending)}
              foot={d.queue.due > 0 ? `${num(d.queue.due)} due now, oldest waiting ${ms((d.queue.oldest_due_seconds ?? 0) * 1000)}` : `${num(d.queue.running)} sending, none overdue`}
              tone={(d.queue.oldest_due_seconds ?? 0) > 60 ? 'amber' : undefined}
            />
          </div>
          {(d.queue.oldest_due_seconds ?? 0) > 60 && (
            <div className="notice amber">
              <span>
                Deliveries have been due for more than a minute. Check that a worker process is running, that destinations are not paused, and that concurrency and rate limits are not too low. <Link className="link" to="/app/destinations">Open destinations</Link>
              </span>
            </div>
          )}
          <div className="panel">
            <div className="panel-head">
              <h2 className="grow">Traffic</h2>
              <span className="row gap-12 muted" style={{ fontSize: 12 }}>
                <span className="row gap-4"><span className="dot" /> events</span>
                <span className="row gap-4"><span className="dot green" /> delivered</span>
                <span className="row gap-4"><span className="dot red" /> failed attempts</span>
              </span>
            </div>
            <div className="panel-body">
              <Chart data={d} />
            </div>
          </div>
          <div className="form-grid" style={{ gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 360px), 1fr))' }}>
            <Activity title="Endpoints" rows={d.endpoints} link={(id) => `/app/inbox/${id}`} okLabel="Accepted" failLabel="Rejected" />
            <Activity title="Destinations" rows={d.destinations} link={(id) => `/app/destinations/${id}`} okLabel="Delivered" failLabel="Failed" />
          </div>
          <Correlation />
          {u && (
            <div className="panel">
              <div className="panel-head">
                <h2 className="grow">Storage</h2>
                <Link className="link" to="/app/settings/workspace">
                  Retention and quotas
                </Link>
              </div>
              <div className="panel-body form-grid">
                <div className="col gap-4">
                  <span className="row"><span className="grow">Events</span><span className="num muted">{num(u.event_count)} of {num(u.max_events)}</span></span>
                  <div className={`meter ${pct(u.event_count, u.max_events) > 90 ? 'bad' : pct(u.event_count, u.max_events) > 75 ? 'warn' : ''}`}><span style={{ width: `${pct(u.event_count, u.max_events)}%` }} /></div>
                </div>
                <div className="col gap-4">
                  <span className="row"><span className="grow">Payload bytes</span><span className="num muted">{bytes(u.storage_bytes)} of {bytes(u.max_storage_bytes)}</span></span>
                  <div className={`meter ${pct(u.storage_bytes, u.max_storage_bytes) > 90 ? 'bad' : pct(u.storage_bytes, u.max_storage_bytes) > 75 ? 'warn' : ''}`}><span style={{ width: `${pct(u.storage_bytes, u.max_storage_bytes)}%` }} /></div>
                </div>
              </div>
            </div>
          )}
        </>
      )}
    </Page>
  );
}
