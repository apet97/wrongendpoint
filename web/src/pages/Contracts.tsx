import { useRef, useState } from 'react';
import { atLeast, call, errorMessage, useFeaturePages, useGet, useInvalidate, type components } from '../api';
import { Page } from '../components/Shell';
import { CodeBlock, Dialog, Empty, ErrorState, Field, Loading, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Contract = components['schemas']['ContractDocument'];
type Source = components['schemas']['ContractObservation']['source'];
type Binding = components['schemas']['ContractBindingInput'];

function ContractEditor({ contract, close }: { contract?: Contract; close: () => void }) {
  const [name, setName] = useState(contract?.name ?? '');
  const [document, setDocument] = useState(() => contract ? JSON.stringify(JSON.parse(contract.document), null, 2) : '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  async function save() {
    setBusy(true);
    try {
      const body = { name, document };
      const next = contract
        ? await call('put', '/contracts/{id}', { path: { id: contract.id }, query: { revision: contract.revision }, body })
        : await call('post', '/contracts', { body });
      invalidate('/contracts');
      close();
      navigate('/app/contracts/' + next.id);
    } catch (err) { setError(errorMessage(err)); } finally { setBusy(false); }
  }
  return <Dialog title={contract ? 'New contract revision' : 'Import OpenAPI contract'} wide onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !name.trim() || !document.trim()} onClick={() => void save()}>Save draft</button>
  </>}>
    <div className="col">
      <Field label="Contract name">{id => <input className="input" id={id} autoFocus value={name} maxLength={100} onChange={e => setName(e.target.value)} />}</Field>
      <Field label="OpenAPI document" hint="Paste OpenAPI 3.0 or 3.1 YAML or JSON. Examples and descriptions are removed on import.">{id =>
        <textarea className="textarea mono" id={id} rows={16} value={document} maxLength={262144} onChange={e => setDocument(e.target.value)} />}
      </Field>
      {error && <p className="notice red" role="alert">{error}</p>}
    </div>
  </Dialog>;
}

function BindContract({ id }: { id: string }) {
  const [kind, selectKind] = useState<Binding['kind']>('capture');
  const [source, setSource] = useState('');
  const [unsigned, setUnsigned] = useState(false);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState('');
  const endpoints = useFeaturePages('/endpoints', 'contract-binding', (cursor, signal) =>
    call('get', '/endpoints', { query: { cursor }, signal }), { enabled: kind === 'capture' });
  const proxies = useFeaturePages('/proxy/routes', 'contract-binding', (cursor, signal) =>
    call('get', '/proxy/routes', { query: { cursor }, signal }), { enabled: kind === 'proxy' });
  const resources = kind === 'capture' ? endpoints : proxies;
  async function bind() {
    setBusy(true);
    try {
      await call('put', '/contracts/{id}/binding', { path: { id }, body: { kind, source_id: source, allow_unsigned: kind === 'capture' && unsigned } });
      setMessage('Source bound to the approved revision.');
    } catch (err) { setMessage(errorMessage(err)); } finally { setBusy(false); }
  }
  return <section className="panel">
    <div className="panel-head"><h2>Observe exchanges</h2></div>
    <div className="panel-body col">
      <div className="form-grid">
        <Field label="Evidence source">{field => <select className="select" id={field} value={kind} onChange={e => { selectKind(e.target.value as Binding['kind']); setSource(''); setMessage(''); }}>
          <option value="capture">Inbox endpoint</option><option value="proxy">Recording proxy</option>
        </select>}</Field>
        <Field label={kind === 'capture' ? 'Endpoint' : 'Proxy route'}>{field => <select className="select" id={field} value={source} onChange={e => { setSource(e.target.value); setMessage(''); }}>
          <option value="">Choose a source</option>{(resources.data ?? []).map(r => <option key={r.id} value={r.id}>{r.name}</option>)}
        </select>}</Field>
      </div>
      {resources.isError && <ErrorState error={resources.error} />}
      {resources.hasNextPage && <div><button className="btn" onClick={() => void resources.fetchNextPage()}>More sources</button></div>}
      {kind === 'capture' && <label className="check"><input type="checkbox" checked={unsigned} onChange={e => setUnsigned(e.target.checked)} /> Include accepted unsigned producers</label>}
      <div><button className="btn" disabled={!source || busy} onClick={() => void bind()}>Bind source</button></div>
      {message && <p role="status">{message}</p>}
    </div>
  </section>;
}

function ProviderCheck({ contract, done }: { contract: Contract; done: () => void }) {
  const [provider, setProvider] = useState('');
  const [method, setMethod] = useState<'GET' | 'POST'>('POST');
  const [json, setJSON] = useState('');
  const [busy, setBusy] = useState(false);
  const [id, setID] = useState('');
  const [error, setError] = useState('');
  const key = useRef<string | undefined>(undefined);
  const destinations = useFeaturePages('/destinations', 'contract-provider', (cursor, signal) =>
    call('get', '/destinations', { query: { cursor }, signal }));
  const matches = (destinations.data ?? []).filter(d => d.verified && !d.paused && !d.archived_at &&
    d.auth_type === 'none' && ['challenge', 'well_known', 'operator_test'].includes(d.verification_method));
  async function verify() {
    setBusy(true);
    setError('');
    const requestKey = key.current ??= crypto.randomUUID();
    try {
      const report = await call('post', '/contracts/{id}/verify', { path: { id: contract.id }, idempotencyKey: requestKey,
        body: { destination_id: provider, method, revision: contract.approved_revision!, json: method === 'POST' ? json || undefined : undefined } });
      setID(report.id);
      done();
      key.current = undefined;
    } catch (err) { setError(errorMessage(err)); } finally { setBusy(false); }
  }
  return <section className="panel">
    <div className="panel-head"><h2>Verify a provider</h2></div>
    <div className="panel-body col">
      <div className="form-grid">
        <Field label="Proven provider">{field => <select className="select" id={field} value={provider} onChange={e => { setProvider(e.target.value); key.current = undefined; }}>
          <option value="">Choose a destination</option>{matches.map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
        </select>}</Field>
        <Field label="Method">{field => <select className="select" id={field} value={method} onChange={e => { setMethod(e.target.value as typeof method); key.current = undefined; }}><option>POST</option><option>GET</option></select>}</Field>
      </div>
      {destinations.isError && <ErrorState error={destinations.error} />}
      {destinations.hasNextPage && <div><button className="btn" onClick={() => void destinations.fetchNextPage()}>More destinations</button></div>}
      {method === 'POST' && <Field label="Request JSON">{field => <textarea className="textarea mono" id={field} value={json} rows={3} maxLength={32768} onChange={e => { setJSON(e.target.value); key.current = undefined; }} />}</Field>}
      <div><button className="btn" disabled={busy || !provider} onClick={() => void verify()}>Verify revision {contract.approved_revision}</button></div>
      {error && <p role="alert" className="notice red">{error}</p>}
      {id && <p className="muted truncate" role="status">Verification receipt {id}</p>}
    </div>
  </section>;
}

function ContractHistory({ id, source, choose }: { id: string; source: Source; choose: (value: Source) => void }) {
  const history = useFeaturePages('/contracts/{id}/observations', id + ':' + source, (cursor, signal) =>
    call('get', '/contracts/{id}/observations', { path: { id }, query: { source, cursor }, signal }), { refetchInterval: source === 'proxy' ? undefined : 2500 });
  return <section className="panel">
    <div className="panel-head row wrap"><h2 className="grow">Observation history</h2>
      {source === 'proxy' && <button className="btn sm" disabled={history.isFetching} onClick={() => void history.refetch()}>Refresh proxy findings</button>}
    </div>
    <div className="panel-body col">
      <Field label="Show findings for">{field => <select className="select" id={field} value={source} onChange={e => choose(e.target.value as Source)}>
        <option value="capture">Inbox captures</option><option value="proxy">Proxy upstream</option><option value="consumer">Provider verification</option>
      </select>}</Field>
      {history.isPending && <Loading />}
      {history.isError && <ErrorState error={history.error} />}
      {history.data?.length === 0 && <Empty title="No observations yet" />}
      {(history.data ?? []).map(o => <article className="panel panel-body" key={o.id}>
        <strong>{o.finding.operation ?? 'Exchange'} · {o.direction} · {o.finding.outcome.replaceAll('_', ' ')}</strong>
        <p className="muted">Revision {o.revision} · {dateTime(o.observed_at)}</p>
        {!!o.finding.issues?.length && <ul>{o.finding.issues.map((issue, i) => <li key={i}>{issue.location} · {issue.code.replaceAll('_', ' ')}</li>)}</ul>}
        {o.source === 'capture' && o.finding.outcome !== 'evidence_unavailable' && <Link className="link" to={`/app/events/${o.evidence_id}`}>Open capture</Link>}
        {o.source === 'proxy' && <Link className="link" to={`/app/proxy/${o.source_id}/${o.evidence_id}`}>Open proxy exchange</Link>}
        {o.source === 'consumer' && <p className="muted truncate">Verification receipt {o.evidence_id}</p>}
      </article>)}
      {history.hasNextPage && <div><button className="btn" onClick={() => void history.fetchNextPage()}>More findings</button></div>}
    </div>
  </section>;
}

function ContractDetail({ id, manage, verify }: { id: string; manage: boolean; verify: boolean }) {
  const current = useGet('/contracts/{id}', { path: { id } });
  const [editing, setEditing] = useState(false);
  const [approving, setApproving] = useState(false);
  const [source, setSource] = useState<Source>('capture');
  const [from, setFrom] = useState(1);
  const [to, setTo] = useState(2);
  const invalidate = useInvalidate();
  const compare = useGet('/contracts/{id}/compatibility', { path: { id }, query: { from, to } },
    { enabled: from > 0 && to > 0 && to <= (current.data?.revision ?? 0) && from <= (current.data?.revision ?? 0) });
  if (current.isPending) return <Loading />;
  if (current.isError) return <ErrorState error={current.error} />;
  const row = current.data;
  return <div className="col">
    <Link to="/app/contracts" className="link">All contracts</Link>
    <section className="panel">
      <div className="panel-head row wrap">
        <h2 className="grow">{row.name}</h2>
        {manage && <button className="btn" onClick={() => setEditing(true)}>New revision</button>}
        {manage && row.approved_revision !== row.revision && <button className="btn primary" disabled={approving} onClick={async () => {
          setApproving(true);
          try {
            await call('post', '/contracts/{id}/approve', { path: { id }, body: { revision: row.revision } });
            invalidate('/contracts');
          } catch (err) { toastError(err); } finally { setApproving(false); }
        }}>Approve revision {row.revision}</button>}
      </div>
      <div className="panel-body col">
        <p>Latest revision {row.revision} · {row.approved_revision ? `Approved revision ${row.approved_revision}` : 'Awaiting approval'}</p>
        <details><summary>OpenAPI document</summary><CodeBlock code={JSON.stringify(JSON.parse(row.document), null, 2)} /></details>
        {row.revision > 1 && <>
          <div className="form-grid">
            <Field label="Compare from revision">{field => <input className="input" type="number" id={field} value={from} min={1} max={row.revision} onChange={e => setFrom(Number(e.target.value))} />}</Field>
            <Field label="Compare to revision">{field => <input className="input" type="number" id={field} value={to} min={1} max={row.revision} onChange={e => setTo(Number(e.target.value))} />}</Field>
          </div>
          {compare.data && <p role="status">Request {compare.data.request} · Response {compare.data.response}</p>}
          {compare.isError && <ErrorState error={compare.error} />}
        </>}
      </div>
    </section>
    {editing && <ContractEditor contract={row} close={() => setEditing(false)} />}
    {manage && row.approved_revision && <BindContract id={id} />}
    {verify && row.approved_revision && <ProviderCheck contract={row} done={() => { setSource('consumer'); invalidate('/contracts/{id}/observations'); }} />}
    <ContractHistory id={id} source={source} choose={setSource} />
  </div>;
}

export default function Contracts() {
  const ws = useWorkspace();
  const manage = atLeast(ws, 'admin') && !ws.is_demo;
  const { id } = useParams('/app/contracts/:id?') ?? {};
  const list = useGet('/contracts', undefined, { enabled: !id });
  const [importing, setImporting] = useState(false);
  return <Page title="Contracts" actions={manage && !id && <button className="btn primary" onClick={() => setImporting(true)}>Import OpenAPI</button>}>
    {importing && <ContractEditor close={() => setImporting(false)} />}
    {id ? <ContractDetail key={id} id={id} manage={manage} verify={atLeast(ws, 'member') && !ws.is_demo} /> : <>
      {list.isPending && <Loading />}
      {list.isError && <ErrorState error={list.error} />}
      {list.data?.length === 0 && <Empty title="No customer contracts" />}
      <div className="col">{(list.data ?? []).map(c => <Link className="panel panel-body link" key={c.id} to={`/app/contracts/${c.id}`}>{c.name} · revision {c.revision}</Link>)}</div>
    </>}
  </Page>;
}
