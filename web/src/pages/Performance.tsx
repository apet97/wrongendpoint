import { useRef, useState } from 'react';
import { atLeast, call, errorMessage, useFeaturePages, useGet, useInvalidate, type components } from '../api';
import { Page } from '../components/Shell';
import { Dialog, Empty, ErrorState, Field, Loading, confirm, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Profile = components['schemas']['PerformanceProfile'];
type ProfileInput = components['schemas']['PerformanceProfileInput'];
type Stage = components['schemas']['PerformanceStage'];
type Grant = components['schemas']['PerformanceGrantInput'];
type Run = components['schemas']['PerformanceRun'];

function NumberField({ label, value, change, max, min = 1 }: { label: string; value: number; change: (n: number) => void; max: number; min?: number }) {
  return <Field label={label}>{id => <input className="input num" id={id} type="number" min={min} max={max} value={value} onChange={e => change(Number(e.target.value))} />}</Field>;
}

function useDestinations() {
  return useFeaturePages('/destinations', 'performance', (cursor, signal) => call('get', '/destinations', { query: { cursor }, signal }));
}

function ReceiverField({ value, change }: { value: string; change: (id: string) => void }) {
  const destinations = useDestinations();
  const options = (destinations.data ?? []).filter(d => d.verified && !d.paused && !d.archived_at &&
    d.auth_type === 'none' && ['challenge', 'well_known', 'operator_test'].includes(d.verification_method));
  return <>
    <Field label="Receiver">{id => <select className="select" id={id} value={value} onChange={e => change(e.target.value)}>
      <option value="">Choose a proven receiver</option>
      {value && !options.some(d => d.id === value) && <option value={value}>Current receiver</option>}
      {options.map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
    </select>}</Field>
    {destinations.hasNextPage && <button className="btn sm" onClick={() => void destinations.fetchNextPage()}>Load more receivers</button>}
    {destinations.isError && <ErrorState error={destinations.error} />}
  </>;
}

function GrantForm({ destination, draft: initial, close }: { destination: string; draft: Grant; close: () => void }) {
  const [draft, setDraft] = useState(initial);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  async function save() {
    setBusy(true);
    setError('');
    try {
      await call('put', '/performance/grants/{id}', { path: { id: destination }, body: draft });
      invalidate('/performance/grants');
      close();
    } catch (err) {
      setError(errorMessage(err));
    } finally { setBusy(false); }
  }
  return <>
    <div className="form-grid">
      <label className="check"><input type="checkbox" checked={draft.enabled} onChange={e => setDraft({ ...draft, enabled: e.target.checked })} /> Allow performance runs</label>
      <Field label="Method">{id => <select className="select" id={id} value={draft.method} onChange={e => setDraft({ ...draft, method: e.target.value as Grant['method'] })}><option>POST</option><option>GET</option></select>}</Field>
      <NumberField label="Maximum rate (requests/s)" value={draft.max_rate} change={n => setDraft({ ...draft, max_rate: n })} max={40} />
      <NumberField label="Maximum concurrency" value={draft.max_concurrency} change={n => setDraft({ ...draft, max_concurrency: n })} max={16} />
      <NumberField label="Maximum transmissions per run" value={draft.max_transmissions} change={n => setDraft({ ...draft, max_transmissions: n })} max={2000} />
    </div>
    {error && <p className="notice red" role="alert">{error}</p>}
    <button className="btn primary" disabled={busy} onClick={() => void save()}>Save load grant</button>
  </>;
}

function GrantEditor({ close }: { close: () => void }) {
  const [destination, setDestination] = useState('');
  const selected = useGet('/performance/grants/{id}', { path: { id: destination } }, { enabled: !!destination, staleTime: 0 });
  const noGrant = selected.error && 'status' in selected.error && selected.error.status === 404;
  return <Dialog title="Receiver load grant" onClose={close}>
    <div className="col">
      <ReceiverField value={destination} change={setDestination} />
      {destination && selected.isPending && <Loading />}
      {selected.error && !noGrant && <ErrorState error={selected.error} />}
      {destination && (selected.data || noGrant) && <GrantForm key={destination} destination={destination}
        draft={selected.data ? { enabled: selected.data.enabled, method: selected.data.method, max_rate: selected.data.max_rate, max_concurrency: selected.data.max_concurrency, max_transmissions: selected.data.max_transmissions } :
          { enabled: true, method: 'POST', max_rate: 10, max_concurrency: 4, max_transmissions: 100 }}
        close={close} />}
    </div>
  </Dialog>;
}

const initialStage: Stage = { kind: 'ramp', rate: 4, seconds: 3, concurrency: 2 };

function ProfileEditor({ profile, close }: { profile?: Profile; close: () => void }) {
  const [draft, setDraft] = useState<ProfileInput>(profile ? {
    name: profile.name, destination_id: profile.destination_id, environment_id: profile.environment_id,
    stages: profile.stages ?? [], retry_503: profile.retry_503, p99_limit_ms: profile.p99_limit_ms,
  } : { name: '', destination_id: '', stages: [initialStage, { ...initialStage, kind: 'steady' }], retry_503: false, p99_limit_ms: 500 });
  const environments = useGet('/environments');
  const grant = useGet('/performance/grants/{id}', { path: { id: draft.destination_id } }, { enabled: !!draft.destination_id });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  const stages = draft.stages ?? [];
  function update(index: number, change: Partial<Stage>) {
    setDraft({ ...draft, stages: stages.map((stage, i) => i === index ? { ...stage, ...change } : stage) });
  }
  async function save() {
    setBusy(true);
    setError('');
    try {
      const saved = profile
        ? await call('put', '/performance/profiles/{id}', { path: { id: profile.id }, query: { revision: profile.revision }, body: draft })
        : await call('post', '/performance/profiles', { body: draft });
      invalidate('/performance/profiles');
      close();
      navigate('/app/performance/' + saved.id);
    } catch (err) {
      setError(errorMessage(err));
    } finally { setBusy(false); }
  }
  return <Dialog title={profile ? 'Edit performance profile' : 'New performance profile'} wide onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !draft.name.trim() || !grant.data?.enabled} onClick={() => void save()}>Save profile</button>
  </>}>
    <div className="col">
      <div className="form-grid">
        <Field label="Profile name">{id => <input className="input" id={id} autoFocus value={draft.name} maxLength={100} onChange={e => setDraft({ ...draft, name: e.target.value })} />}</Field>
        <ReceiverField value={draft.destination_id} change={id => setDraft({ ...draft, destination_id: id, retry_503: false })} />
        <Field label="Environment">{id => <select className="select" id={id} value={draft.environment_id ?? ''} onChange={e => setDraft({ ...draft, environment_id: e.target.value || undefined })}>
          <option value="">No environment</option>{(environments.data ?? []).map(env => <option key={env.id} value={env.id}>{env.name}</option>)}
        </select>}</Field>
        <NumberField label="P99 limit (ms)" value={draft.p99_limit_ms} max={30000} change={p99_limit_ms => setDraft({ ...draft, p99_limit_ms })} />
        {grant.data?.method === 'GET' && <label className="check"><input type="checkbox" checked={draft.retry_503} onChange={e => setDraft({ ...draft, retry_503: e.target.checked })} /> Retry one HTTP 503 after 150 ms</label>}
      </div>
      {environments.isError && <ErrorState error={environments.error} />}
      {draft.destination_id && grant.isError && <ErrorState error={grant.error} />}
      {grant.data?.enabled && <p className="muted">{grant.data.method} · up to {grant.data.max_rate} transmissions/s, {grant.data.max_concurrency} concurrent, {grant.data.max_transmissions} per run</p>}
      {grant.data && !grant.data.enabled && <p className="notice">The receiver load grant is disabled.</p>}
      {stages.map((stage, index) => <section className="panel" key={index} aria-label={`Stage ${index + 1}`}>
        <div className="panel-head row"><strong className="grow">Stage {index + 1}</strong>{stages.length > 1 && <button className="btn sm" onClick={() => setDraft({ ...draft, stages: stages.filter((_, i) => i !== index) })}>Remove stage</button>}</div>
        <div className="panel-body form-grid">
          <Field label="Stage type">{id => <select className="select" id={id} value={stage.kind} onChange={e => update(index, { kind: e.target.value as Stage['kind'] })}><option value="ramp">Ramp</option><option value="steady">Steady</option></select>}</Field>
          <NumberField label="Target rate (requests/s)" value={stage.rate} max={40} change={rate => update(index, { rate })} />
          <NumberField label="Duration (seconds)" value={stage.seconds} max={60} change={seconds => update(index, { seconds })} />
          <NumberField label="Concurrency cap" value={stage.concurrency} max={16} change={concurrency => update(index, { concurrency })} />
        </div>
      </section>)}
      {stages.length < 8 && <div><button className="btn" onClick={() => setDraft({ ...draft, stages: [...stages, { ...initialStage, kind: 'steady' }] })}>Add stage</button></div>}
      {error && <p className="notice red" role="alert">{error}</p>}
    </div>
  </Dialog>;
}

function RunDetail({ id, baselines, admin }: { id: string; baselines: string[]; admin: boolean }) {
  const run = useGet('/performance/runs/{id}', { path: { id } }, {
    refetchInterval: q => (q.state.data as Run | undefined)?.completed_at ? false : 500,
  });
  const [baseline, setBaseline] = useState('');
  const comparison = useGet('/performance/runs/{id}/comparison', { path: { id }, query: { baseline } },
    { enabled: !!baseline && !!run.data?.completed_at });
  const invalidate = useInvalidate();
  if (run.isPending) return <Loading />;
  if (run.isError) return <ErrorState error={run.error} />;
  const data = run.data;
  const counts = data.counts;
  const format = (n?: number | null) => n == null ? '—' : n.toFixed(2);
  return <section className="panel" aria-label="Run results">
    <div className="panel-head row wrap">
      <h2 className="grow">Run revision {data.profile.revision}</h2>
      {admin && !data.completed_at && !data.cancelled && <button className="btn" onClick={async () => {
        if (!await confirm({ title: 'Cancel run?', body: 'Remaining requests will be stopped.', label: 'Cancel run' })) return;
        try { await call('post', '/performance/runs/{id}/cancel', { path: { id } }); invalidate('/performance'); } catch (err) { toastError(err); }
      }}>Cancel run</button>}
    </div>
    <div className="panel-body col">
      <p role="status"><strong>{data.verdict}</strong> · P99 limit {data.profile.p99_limit_ms} ms · {format(data.throughput_per_second)} observed requests/s</p>
      <ul>{(data.profile.stages ?? []).map((s, i) => <li key={i}>{s.kind} · {s.rate} requests/s · {s.seconds} s · concurrency {s.concurrency}</li>)}</ul>
      <dl className="kv">
        <dt className="k">Receiver timeout</dt><dd className="v">{data.profile.destination_timeout_ms == null ? 'Unavailable' : `${data.profile.destination_timeout_ms} ms`}</dd>
        <dt className="k">Offered</dt><dd className="v">{counts.offered}</dd>
        <dt className="k">Admitted</dt><dd className="v">{counts.admitted}</dd>
        <dt className="k">Confirmed starts</dt><dd className="v">{counts.started}</dd>
        <dt className="k">Unknown starts</dt><dd className="v">{counts.unknown_starts}</dd>
        <dt className="k">Terminal</dt><dd className="v">{counts.terminal}</dd>
        <dt className="k">Cancelled before start</dt><dd className="v">{counts.pre_start_cancelled}</dd>
        <dt className="k">Refused</dt><dd className="v">{counts.refused}</dd>
        <dt className="k">Unknown duration</dt><dd className="v">{counts.unknown}</dd>
        <dt className="k">Reserved transmissions</dt><dd className="v">{counts.permits}</dd>
        <dt className="k">Application dispatches</dt><dd className="v">{counts.dispatches}</dd>
        <dt className="k">Confirmed physical sends</dt><dd className="v">{counts.physical_sends}</dd>
        <dt className="k">Unknown physical sends</dt><dd className="v">{counts.unknown_physical_sends}</dd>
      </dl>
      <div role="region" aria-label="Latency percentiles" tabIndex={0} style={{ overflowX: 'auto' }}>
        <table className="table"><caption>Latency from first dispatch to observed terminal result</caption>
          <thead><tr><th scope="col">Population</th><th scope="col">Count</th><th scope="col">P50 (ms)</th><th scope="col">P95 (ms)</th><th scope="col">P99 (ms)</th></tr></thead>
          <tbody>{([['All observed', data.all], ['Successful', data.success]] as const).map(([label, p]) =>
            <tr key={label}><th scope="row">{label}</th><td>{p.count}</td><td>{format(p.p50_ms)}</td><td>{format(p.p95_ms)}</td><td>{format(p.p99_ms)}</td></tr>)}</tbody>
        </table>
      </div>
      {!!baselines.length && data.completed_at && <Field label="Compare with earlier run">{field => <select className="select" id={field} value={baseline} onChange={e => setBaseline(e.target.value)}>
        <option value="">Choose a run</option>{baselines.map((b, i) => <option key={b} value={b}>Run {i + 1} ({b.slice(-6)})</option>)}
      </select>}</Field>}
      {comparison.isError && <ErrorState error={comparison.error} />}
      {comparison.data && <p role="status">{comparison.data.verdict.replaceAll('_', ' ')}{comparison.data.p99_change_ms != null && ` · P99 change ${format(comparison.data.p99_change_ms)} ms`}</p>}
      <details>
        <summary>Request samples</summary>
        <div role="region" aria-label="Logical request measurements" tabIndex={0} style={{ overflowX: 'auto' }}>
          <table className="table"><thead><tr><th scope="col">Request</th><th scope="col">Stage</th><th scope="col">Outcome</th><th scope="col">Queue (ms)</th><th scope="col">Latency (ms)</th><th scope="col">Sends</th></tr></thead>
            <tbody>{(data.samples ?? []).map(s => <tr key={s.ordinal}><th scope="row">{s.ordinal}</th><td>{s.stage + 1}</td><td>{s.outcome}</td><td>{format(s.queue_us == null ? null : s.queue_us / 1000)}</td><td>{format(s.duration_us == null ? null : s.duration_us / 1000)}</td><td>{s.physical_sends}</td></tr>)}</tbody>
          </table>
        </div>
      </details>
    </div>
  </section>;
}

function ProfileDetail({ id, run, admin, writable }: { id: string; run?: string; admin: boolean; writable: boolean }) {
  const selected = useGet('/performance/profiles/{id}', { path: { id } });
  const history = useFeaturePages('/performance/profiles/{id}/runs', id, (cursor, signal) =>
    call('get', '/performance/profiles/{id}/runs', { path: { id }, query: { cursor }, signal }), { refetchInterval: run ? 1500 : undefined });
  const destinations = useDestinations();
  const [edit, setEdit] = useState(false);
  const [busy, setBusy] = useState(false);
  const key = useRef<string | undefined>(undefined);
  const invalidate = useInvalidate();
  if (selected.isPending) return <Loading />;
  if (selected.isError) return <ErrorState error={selected.error} />;
  const profile = selected.data;
  const receiver = destinations.data?.find(d => d.id === profile.destination_id);
  async function start() {
    const requestKey = key.current ??= crypto.randomUUID();
    setBusy(true);
    try {
      const result = await call('post', '/performance/profiles/{id}/runs', { path: { id }, body: { revision: profile.revision }, idempotencyKey: requestKey });
      key.current = undefined;
      invalidate('/performance/profiles');
      navigate(`/app/performance/${id}/${result.id}`);
    } catch (err) { toastError(err); } finally { setBusy(false); }
  }
  return <div className="col">
    <Link className="link" to="/app/performance">All profiles</Link>
    <section className="panel" aria-label="Saved performance profile">
      <div className="panel-head row wrap">
        <h2 className="grow">{profile.name}</h2>
        {admin && <button className="btn" onClick={() => setEdit(true)}>Edit profile</button>}
        {writable && <button className="btn primary" disabled={busy} onClick={() => void start()}>Start run</button>}
      </div>
      <div className="panel-body col">
        <p>Revision {profile.revision} · {profile.method} · {receiver?.name ?? 'Saved receiver'}</p>
        <ul>{(profile.stages ?? []).map((s, i) => <li key={i}>{s.kind} · {s.rate} requests/s · {s.seconds} s · concurrency {s.concurrency}</li>)}</ul>
      </div>
    </section>
    {edit && <ProfileEditor profile={profile} close={() => setEdit(false)} />}
    {run && <RunDetail key={run} id={run} baselines={(history.data ?? []).filter(r => r.id !== run && r.completed_at).map(r => r.id)} admin={admin} />}
    <section className="panel" aria-label="Run history">
      <div className="panel-head"><h2>Run history</h2></div>
      <div className="panel-body col">
        {history.isPending && <Loading />}
        {history.isError && <ErrorState error={history.error} />}
        {history.data?.length === 0 && <Empty title="No runs yet" />}
        {(history.data ?? []).map(r => <Link key={r.id} to={`/app/performance/${id}/${r.id}`} className="link">Revision {r.profile_revision} · {dateTime(r.starts_at)}{r.completed_at ? '' : ' · active'}</Link>)}
        {history.hasNextPage && <button className="btn" onClick={() => void history.fetchNextPage()}>More runs</button>}
      </div>
    </section>
  </div>;
}

export default function Performance() {
  const ws = useWorkspace();
  const admin = atLeast(ws, 'admin') && !ws.is_demo;
  const [editor, setEditor] = useState<'profile' | 'grant'>();
  const { id, run } = useParams('/app/performance/:id?/:run?') ?? {};
  const profiles = useGet('/performance/profiles', undefined, { enabled: !id });
  return <Page title="Performance" actions={admin && <div className="row wrap">
    <button className="btn" onClick={() => setEditor('grant')}>Manage load grant</button>
    {!id && <button className="btn primary" onClick={() => setEditor('profile')}>New profile</button>}
  </div>}>
    {editor === 'grant' && <GrantEditor close={() => setEditor(undefined)} />}
    {editor === 'profile' && <ProfileEditor close={() => setEditor(undefined)} />}
    {id ? <ProfileDetail key={id} id={id} run={run} admin={admin} writable={atLeast(ws, 'member') && !ws.is_demo} /> : <>
      {profiles.isPending && <Loading />}
      {profiles.isError && <ErrorState error={profiles.error} />}
      {profiles.data?.length === 0 && <Empty title="No performance profiles" />}
      <div className="col">{(profiles.data ?? []).map(p =>
        <Link className="panel panel-body link" key={p.id} to={`/app/performance/${p.id}`}>{p.name} · revision {p.revision}</Link>)}</div>
    </>}
  </Page>;
}
