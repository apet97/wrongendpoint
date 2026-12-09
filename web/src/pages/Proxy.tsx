import { ArrowLeft, ArrowLeftRight, Plus } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, errorMessage, useFeaturePages, useGet, useInvalidate, type components } from '../api';
import { MappingPicker } from '../components/MappingPicker';
import { Page } from '../components/Shell';
import { CodeBlock, CopyButton, Dialog, Empty, ErrorState, Field, Loading, Method, Spinner, confirm, toast, toastError } from '../components/ui';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Route = components['schemas']['ProxyRoute'];
type Settings = components['schemas']['ProxySettings'];
type Evidence = components['schemas']['ProxyEvidence'];
type Wire = components['schemas']['ProxyWireResponse'];
const methods: Settings['method'][] = ['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS'];

function RouteEditor({ route, close }: { route?: Route; close: () => void }) {
  const [draft, setDraft] = useState<Settings>(route ? {
    name: route.name, method: route.method, enabled: route.enabled, destination_id: route.destination_id,
    shadow_destination_id: route.shadow_destination_id, profile_id: route.profile_id,
    mapping: route.mapping, request_headers: route.request_headers, request_body: route.request_body, reply: route.reply,
    fault: route.fault, delay_ms: route.delay_ms,
  } : { name: '', method: 'POST', enabled: true, destination_id: '' });
  const [headerText, setHeaderText] = useState(Object.entries(route?.request_headers ?? {}).map(([k, v]) => `${k}: ${v}`).join('\n'));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const destinations = useFeaturePages('/destinations', 'proxy-bindings', (cursor, signal) =>
    call('get', '/destinations', { query: { cursor, limit: 100 }, signal }));
  const profiles = useGet('/auth-profiles');
  const invalidate = useInvalidate();
  const save = async () => {
    setBusy(true);
    setError('');
    try {
      const headers: Record<string, string> = {};
      for (const line of headerText.split('\n').filter(l => l.trim())) {
        const separator = line.indexOf(':');
        if (separator < 1) throw new Error('Enter one request header per line in the form Name: value.');
        headers[line.slice(0, separator).trim()] = line.slice(separator + 1).trim();
      }
      const body = { ...draft, request_headers: headers };
      const saved = route
        ? await call('put', '/proxy/routes/{id}', { path: { id: route.id }, query: { revision: route.revision }, body })
        : await call('post', '/proxy/routes', { body });
      invalidate('/proxy');
      close();
      navigate(`/app/proxy/${saved.id}`);
      toast(route ? 'Proxy route saved.' : 'Proxy route created.');
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const choices = (selected?: string) => <>
    {selected && !destinations.data?.some(d => d.id === selected) && <option value={selected}>Current destination</option>}
    {(destinations.data ?? []).filter(d => d.id === selected || (d.verified && ['challenge', 'well_known', 'operator_test', 'local_enrollment'].includes(d.verification_method ?? '') && d.auth_type === 'none')).map(d =>
      <option key={d.id} value={d.id}>{d.name}</option>)}
  </>;
  const savedProfiles = (profiles.data ?? []).filter(p => p.action === 'proxy.forward' && !p.revoked_at);
  return <Dialog title={route ? 'Edit proxy route' : 'New proxy route'} wide onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !draft.name.trim() || !draft.destination_id} onClick={() => void save()}>
      {busy && <Spinner />} Save route
    </button>
  </>}>
    <div className="form-grid">
      <Field label="Route name">{id => <input id={id} autoFocus className="input" value={draft.name} maxLength={100} onChange={e => setDraft({ ...draft, name: e.target.value })} />}</Field>
      <Field label="Method">{id => <select className="select" id={id} value={draft.method} onChange={e => setDraft({ ...draft, method: e.target.value as Settings['method'],
          mapping: ['GET', 'HEAD'].includes(e.target.value) ? undefined : draft.mapping })}>
        {methods.map(method => <option key={method}>{method}</option>)}
      </select>}</Field>
      <Field label="Verified receiver">{id => <select className="select" id={id} value={draft.destination_id} onChange={e => setDraft({ ...draft, destination_id: e.target.value })}>
        <option value="">Select a destination</option>{choices(draft.destination_id)}
      </select>}</Field>
      <Field label="Shadow receiver">{id => <select className="select" id={id} value={draft.shadow_destination_id ?? ''} onChange={e => setDraft({ ...draft, shadow_destination_id: e.target.value || undefined })}>
        <option value="">None</option>{choices(draft.shadow_destination_id)}
      </select>}</Field>
      <Field label="Authentication profile">{id => <select className="select" id={id} value={draft.profile_id ?? ''} onChange={e => setDraft({ ...draft, profile_id: e.target.value || undefined })}>
        <option value="">None</option>
        {draft.profile_id && !savedProfiles.some(p => p.id === draft.profile_id) && <option value={draft.profile_id}>Current profile</option>}
        {savedProfiles.map(p => <option key={p.id} value={p.id}>{p.name} · revision {p.revision}</option>)}
      </select>}</Field>
      <label className="check"><input type="checkbox" checked={draft.enabled} onChange={e => setDraft({ ...draft, enabled: e.target.checked })} /> Route enabled</label>
    </div>
    {destinations.hasNextPage && <button className="btn" onClick={() => void destinations.fetchNextPage()} disabled={destinations.isFetchingNextPage}>Load more destinations</button>}
    {destinations.isError && <ErrorState error={destinations.error} />}
    {profiles.isError && <ErrorState error={profiles.error} />}
    <h3>Mutations</h3>
    <p className="muted">Clients opt in with <code>X-WrongEndpoint-Proxy-Mutate: true</code> and the <code>proxy:mutate</code> grant.</p>
    <Field label="Replace request headers" hint="One Name: value per line.">{id => <textarea id={id} className="textarea mono" rows={3} value={headerText} onChange={e => setHeaderText(e.target.value)} />}</Field>
    {!['GET', 'HEAD'].includes(draft.method) && <MappingPicker value={draft.mapping}
      onChange={mapping => setDraft({ ...draft, mapping, request_body: mapping ? undefined : draft.request_body })} />}
    <label className="check"><input type="checkbox" checked={draft.request_body !== undefined} onChange={e => setDraft({ ...draft, request_body: e.target.checked ? '' : undefined, mapping: e.target.checked ? undefined : draft.mapping })} /> Replace request body</label>
    {draft.request_body !== undefined && <Field label="Request body replacement">{id => <textarea id={id} className="textarea mono" rows={3} value={draft.request_body} maxLength={65536} onChange={e => setDraft({ ...draft, request_body: e.target.value })} />}</Field>}
    <div className="form-grid">
      <Field label="Client delay (ms)">{id => <input id={id} className="input" type="number" min={0} max={2000} value={draft.delay_ms ?? 0} onChange={e => setDraft({ ...draft, delay_ms: Number(e.target.value) })} />}</Field>
      <Field label="Client fault">{id => <select id={id} className="select" value={draft.fault ?? ''} onChange={e => setDraft({ ...draft, fault: e.target.value ? 'unavailable' : undefined })}>
        <option value="">None</option><option value="unavailable">Respond with 503</option>
      </select>}</Field>
    </div>
    <label className="check"><input type="checkbox" checked={!!draft.reply} onChange={e => setDraft({ ...draft, reply: e.target.checked ? { status: 200, body: '' } : undefined })} /> Send a local reply</label>
    {draft.reply && <div className="form-grid">
      <Field label="Local status">{id => <input id={id} className="input" type="number" min={200} max={599} value={draft.reply!.status} onChange={e => setDraft({ ...draft, reply: { ...draft.reply!, status: Number(e.target.value) } })} />}</Field>
      <Field label="Local reply body">{id => <textarea id={id} className="textarea mono" rows={3} maxLength={4096} value={draft.reply!.body} onChange={e => setDraft({ ...draft, reply: { ...draft.reply!, body: e.target.value } })} />}</Field>
    </div>}
    {error && <p className="notice red" role="alert">{error}</p>}
  </Dialog>;
}

function renderBody(encoded: string) {
  try {
    const bytes = Uint8Array.from(atob(encoded), c => c.charCodeAt(0));
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  } catch {
    return encoded;
  }
}

function RecordedResponse({ name, response }: { name: string; response?: Wire }) {
  return <section className="panel" aria-label={name}>
    <div className="panel-head"><strong>{name}</strong></div>
    <div className="panel-body col">
      {response ? <>
        <p>HTTP {response.status}{response.incomplete || response.truncated ? ' · Partial evidence' : ''}{response.omitted_fields ? ` · ${response.omitted_fields} omitted fields` : ''}</p>
        <CodeBlock code={(response.headers ?? []).map(h => `${h.name}: ${h.value}`).join('\n')} />
        {response.body_omitted && <p className="muted">Response body withheld by the credential policy.</p>}
        {response.body && <CodeBlock code={renderBody(response.body)} />}
        {!!response.trailers?.length && <><h3>Trailers</h3><CodeBlock code={response.trailers.map(h => `${h.name}: ${h.value}`).join('\n')} /></>}
      </> : <p className="muted">Response bytes unavailable.</p>}
    </div>
  </section>;
}

function ConvertRecording({ id, close }: { id: string; close: () => void }) {
  const mocks = useFeaturePages('/mocks', 'recording-conversion', (cursor, signal) =>
    call('get', '/mocks', { query: { cursor }, signal }));
  const [mock, setMock] = useState('');
  const [name, setName] = useState('');
  const [approved, setApproved] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  async function convert() {
    setBusy(true);
    try {
      await call('post', '/proxy/exchanges/{id}/mock-rule', { path: { id }, body: { mock_id: mock, name, approved } });
      invalidate('/mocks');
      close();
      navigate(`/app/mocks/${mock}/rules`);
      toast('Recording saved as a disabled mock rule.');
    } catch (err) { setError(errorMessage(err)); } finally { setBusy(false); }
  }
  return <Dialog title="Convert upstream recording" onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={!mock || !name.trim() || !approved || busy} onClick={() => void convert()}>Create mock rule</button>
  </>}>
    <div className="col">
      <Field label="Destination mock">{field => <select id={field} className="select" value={mock} onChange={e => setMock(e.target.value)}>
        <option value="">Choose a mock</option>{(mocks.data ?? []).map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
      </select>}</Field>
      {mocks.isError && <ErrorState error={mocks.error} />}
      {mocks.hasNextPage && <button className="btn" onClick={() => void mocks.fetchNextPage()}>More mocks</button>}
      <Field label="Rule name">{field => <input id={field} className="input" value={name} maxLength={100} onChange={e => setName(e.target.value)} />}</Field>
      <label className="check"><input type="checkbox" checked={approved} onChange={e => setApproved(e.target.checked)} /> I reviewed the upstream response and approve retaining it in the mock.</label>
      {error && <p className="notice red" role="alert">{error}</p>}
    </div>
  </Dialog>;
}

function Exchange({ id, route, admin }: { id: string; route: string; admin: boolean }) {
  const receipt = useGet('/proxy/exchanges/{id}', { path: { id } });
  const [value, setValue] = useState<Evidence>();
  const [busy, setBusy] = useState(false);
  const [converting, setConverting] = useState(false);
  const reveal = async () => {
    setBusy(true);
    try {
      setValue(await call('post', '/proxy/exchanges/{id}/reveal', { path: { id } }));
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  if (receipt.isPending) return <Loading />;
  if (receipt.isError) return <ErrorState error={receipt.error} />;
  const v = receipt.data;
  return <div className="content wide">
    <h2>Exchange</h2>
    <div className="col">
      <div className="row wrap"><span>Operation</span><code className="truncate">{v.operation.id}</code><CopyButton text={v.operation.id} label="Copy operation ID" /></div>
      <div className="row wrap"><span>Effect {v.operation.status}</span><span>Upstream {v.upstream_state}</span><span>Client {v.client_state}</span></div>
      {v.client_state === 'unknown' && v.client_body_flushed && <p className="muted">Status and body flushed. Trailer completion is unknown.</p>}
      {v.client_outcome && <p>Client response {v.client_outcome.replaceAll('_', ' ')}</p>}
      {v.parent_id && <Link className="link" to={`/app/proxy/${route}/${v.parent_id}`}>Open primary exchange</Link>}
      {v.shadow_id && <Link className="link" to={`/app/proxy/${route}/${v.shadow_id}`}>Open shadow exchange</Link>}
      {v.mirror_requested && !v.shadow_id && <p className="muted">Shadow {v.shadow_state}.</p>}
      {admin && value && v.upstream_state === 'complete' && !value.profile_revision && !value.upstream?.body_omitted && <div>
        <button className="btn" onClick={() => setConverting(true)}>Convert to mock</button>
      </div>}
      {converting && <ConvertRecording id={id} close={() => setConverting(false)} />}
      {admin && !value && v.evidence_available && <div><button className="btn" disabled={busy} onClick={() => void reveal()}>Reveal retained evidence</button></div>}
    </div>
    {value && <>
      <section className="panel" aria-label="Forwarded request">
        <div className="panel-head"><strong>Forwarded request</strong></div>
        <div className="panel-body col">
          <p className="mono" style={{ overflowWrap: 'anywhere' }}>{value.method} {value.url}</p>
          <p>{value.omitted_fields} omitted fields{value.profile_revision ? ` · Auth profile revision ${value.profile_revision}` : ''}</p>
          <CodeBlock code={(value.request_headers ?? []).map(h => `${h.name}: ${h.value}`).join('\n')} />
          {value.request_body_omitted && <p className="muted">Request body withheld by the credential policy.</p>}
          {value.request_body && <CodeBlock code={renderBody(value.request_body)} />}
        </div>
      </section>
      <RecordedResponse name="Upstream response" response={value.upstream} />
      <RecordedResponse name="Client response" response={value.client} />
    </>}
  </div>;
}

function RouteView({ id, exchange, admin }: { id: string; exchange?: string; admin: boolean }) {
  const route = useGet('/proxy/routes/{id}', { path: { id } });
  const list = useFeaturePages('/proxy/routes/exchanges', id, (cursor, signal) =>
    call('get', '/proxy/routes/{id}/exchanges', { path: { id }, query: { cursor }, signal }));
  const [edit, setEdit] = useState(false);
  const invalidate = useInvalidate();
  const remove = async (value: Route) => {
    if (!await confirm({ title: `Delete ${value.name}?`, body: 'Its URL will stop accepting requests. Exchange receipts remain available by bookmark.', label: 'Delete route', danger: true })) return;
    try {
      await call('delete', '/proxy/routes/{id}', { path: { id }, query: { revision: value.revision } });
      invalidate('/proxy');
      navigate('/app/proxy');
    } catch (err) {
      toastError(err);
    }
  };
  const row = route.data;
  return <Page title={row?.name ?? 'Proxy route'} wide actions={<>
    <Link to="/app/proxy" className="btn"><ArrowLeft /> All proxy routes</Link>
    {row && admin && <><button className="btn" onClick={() => setEdit(true)}>Edit route</button><button className="btn danger" onClick={() => void remove(row)}>Delete route</button></>}
  </>}>
    {row && <div className="panel"><div className="panel-body col">
      <div className="row wrap"><Method method={row.method} /><span>{row.enabled ? 'Enabled' : 'Disabled'}</span><span className="muted">Revision {row.revision}</span></div>
      <div className="row"><code className="grow truncate">{row.url}</code><CopyButton text={row.url} label="Copy forward URL" /></div>
      <p>Send a workspace bearer token with <code>proxy:forward</code> and a unique <code>Idempotency-Key</code>.</p>
    </div></div>}
    {route.isError && !exchange && <ErrorState error={route.error} />}
    {exchange ? <>
      <Link className="link" to={`/app/proxy/${id}`}>All exchanges</Link>
      <Exchange key={exchange} id={exchange} route={id} admin={admin} />
    </> : <section aria-label="Proxy exchanges" className="content wide">
      <div className="row wrap"><h2 className="grow">Exchanges</h2><button className="btn" onClick={() => void list.refetch()}>Refresh exchanges</button></div>
      {list.isPending ? <Loading /> : list.isError ? <ErrorState error={list.error} /> : list.data?.length ?
        <div className="panel">{list.data.map(item => <div key={item.id} className="panel-body row wrap">
          <Link className="link mono truncate" to={`/app/proxy/${id}/${item.id}`}>{item.id}</Link>
          <span>{item.parent_id ? 'Shadow' : 'Primary'}</span><span>{item.upstream_state}</span><span>{item.operation.status}</span>
        </div>)}</div> : <Empty title="No recorded exchanges">Send a request to this route to see its receipt.</Empty>}
      {list.hasNextPage && <button className="btn" onClick={() => void list.fetchNextPage()} disabled={list.isFetchingNextPage}>Load more exchanges</button>}
    </section>}
    {edit && row && <RouteEditor route={row} close={() => setEdit(false)} />}
  </Page>;
}

export default function Proxy() {
  const { route, exchange } = useParams('/app/proxy/:route?/:exchange?');
  const admin = atLeast(useWorkspace(), 'admin');
  const rows = useGet('/proxy/routes', { query: { limit: 100 } }, { enabled: !route });
  const [create, setCreate] = useState(false);
  if (route) return <RouteView key={route} id={route} exchange={exchange} admin={admin} />;
  const add = admin ? <button className="btn primary" onClick={() => setCreate(true)}><Plus /> New proxy route</button> : undefined;
  return <Page title="Proxy" actions={add} wide>
    {rows.isPending ? <Loading /> : rows.isError ? <ErrorState error={rows.error} /> : rows.data.items?.length ?
      <div className="panel">{rows.data.items.map(row => <div className="panel-body row wrap" key={row.id}>
        <Link className="link grow" to={`/app/proxy/${row.id}`}>{row.name}</Link>
        <Method method={row.method} /><span>{row.enabled ? 'Enabled' : 'Disabled'}</span>
      </div>)}</div> :
      <Empty icon={<ArrowLeftRight />} title="No proxy routes" action={add}>Bind a route to a verified destination to forward requests and record exchanges.</Empty>}
    {create && <RouteEditor close={() => setCreate(false)} />}
  </Page>;
}
