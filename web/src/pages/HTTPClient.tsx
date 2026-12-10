import { useEffect, useRef, useState } from 'react';
import { atLeast, call, useGet, useInvalidate, type components } from '../api';
import { MappingPicker } from '../components/MappingPicker';
import { BodyView } from '../components/BodyView';
import { CodeBlock, CopyButton, Dialog, Empty, ErrorState, Field, Loading, toast, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type S = components['schemas'];
type Definition = S['ClientRequestDefinition'];
type RequestInput = S['ClientRequestInput'];

const blank: RequestInput = { name: '', destination_id: '', method: 'GET', protocol: 'rest' };

function Editor({ collection, saved }: { collection: string; saved?: Definition }) {
  const workspace = useWorkspace();
  const canEdit = atLeast(workspace, 'member');
  const admin = atLeast(workspace, 'admin');
  const invalidate = useInvalidate();
  const [form, setForm] = useState<RequestInput>(() => saved ? {
    name: saved.name, destination_id: saved.destination_id, profile_id: saved.profile_id, environment_id: saved.environment_id, method: saved.method, protocol: saved.protocol,
    mapping: saved.mapping, headers: saved.headers, body: saved.body, graphql_query: saved.graphql_query, operation_name: saved.operation_name,
    variables: saved.variables, frames: saved.frames,
  } : blank);
  const [headers, setHeaders] = useState(JSON.stringify(saved?.headers ?? [], null, 2));
  const [variables, setVariables] = useState(JSON.stringify(saved?.variables ?? {}, null, 2));
  const [frames, setFrames] = useState(JSON.stringify(saved?.frames ?? [], null, 2));
  const [busy, setBusy] = useState(false);
  const [cursor, setCursor] = useState<string>();
  const [chain, setChain] = useState(false);
  const [previous, setPrevious] = useState('');
  const [path, setPath] = useState('');
  const [variable, setVariable] = useState('');
  const [key, setKey] = useState(() => crypto.randomUUID());
  const [operation, setOperation] = useState<S['ClientRun']>();
  const [running,setRunning] = useState(false);
  const activeRun = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => activeRun.current?.abort(), []);
  const [reviewed, setReviewed] = useState(false);
  const [review, setReview] = useState<S['ClientExportBinding']>();
  async function reviewRequest() {
    setBusy(true);
    try {
      const snapshot = await call('get', '/http-client/collections/{id}/export-review', { path: { id: collection } });
      setReview((snapshot.items ?? []).find(item => item.request.id === saved?.id));
      setReviewed(false);
      setExported(undefined);
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }
  const [exported, setExported] = useState<{ document: string; losses: string[] | null }>();
  const dests = useGet('/destinations', { query: { cursor } });
  const current = useGet('/destinations/{id}', { path: { id: form.destination_id } }, { enabled: !!form.destination_id });
  const profiles = useGet('/auth-profiles', undefined, { enabled: admin });
  const environments = useGet('/environments', undefined, { enabled: admin });
  const choices = (dests.data?.items ?? []).filter(d => d.verified && d.verification_expires_at && !d.archived_at && !d.paused && d.auth_type === 'none' && d.verification_method !== 'local_enrollment');
  if (current.data && !choices.some(d => d.id === current.data.id)) choices.unshift(current.data);
  const profileChoices = (profiles.data ?? []).filter(p => p.action === 'http_client.run' && !p.revoked_at);
  const edit = <K extends keyof RequestInput>(k: K, value: RequestInput[K]) => setForm(old => ({ ...old, [k]: value }));

  async function save() {
    setBusy(true);
    try {
      const body: RequestInput = {
        ...form, profile_id: form.profile_id || undefined, environment_id: form.environment_id || undefined,
        headers: JSON.parse(headers),
        variables: JSON.parse(variables),
        frames: form.protocol === 'websocket' ? JSON.parse(frames) : undefined,
        mapping: form.protocol === 'rest' && !['GET','HEAD'].includes(form.method) ? form.mapping : undefined,
        body: form.protocol === 'rest' && !['GET','HEAD'].includes(form.method) ? form.body : undefined,
        graphql_query: form.protocol === 'graphql' ? form.graphql_query : undefined,
        operation_name: form.protocol === 'graphql' ? form.operation_name : undefined,
      };
      const row = saved
        ? await call('put', '/http-client/requests/{id}', { path: { id: saved.id }, body: { ...body, revision: saved.revision } })
        : await call('post', '/http-client/collections/{id}/requests', { path: { id: collection }, body });
      invalidate('/http-client/collections');
      navigate(`/app/http-client/${collection}/${row.id}`);
      toast('Saved request.');
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  async function run() {
    if (!saved) return;
    const controller = new AbortController();
    activeRun.current = controller;
    setRunning(true);
    setBusy(true);
    try {
      const result = await call('post', '/http-client/requests/{id}/run', {
        signal: controller.signal,
        path: { id: saved.id }, idempotencyKey: key,
        body: { revision: saved.revision, ...(chain ? { previous_run_id: previous, from_json_path: path, into_variable: variable } : {}) },
      });
      setOperation(result);
      setKey(crypto.randomUUID());
      invalidate('/http-client/runs');
    } catch (error) {
      if (!controller.signal.aborted) toastError(error);
    } finally {
      activeRun.current = undefined;
      setRunning(false);
      setBusy(false);
      invalidate('/http-client/runs');
    }
  }

  async function exportRequest(format: 'curl' | 'postman') {
    if (!saved || !review) return;
    setBusy(true);
    try {
      setExported(await call('post', '/http-client/requests/{id}/export', {
        path: { id: saved.id }, body: { revision: review.request.revision, destination_revision: review.destination_revision, format, reviewed },
      }));
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  return <div className="panel pad col gap-12">
    <h2>{saved ? 'Saved request' : 'New request'}</h2>
    <form className="form-grid" onSubmit={e => { e.preventDefault(); void save(); }}>
      <Field label="Request name">{id => <input id={id} className="input" required maxLength={100} value={form.name} disabled={!canEdit} onChange={e => edit('name', e.target.value)} />}</Field>
      <Field label="Protocol">{id => <select id={id} className="select" value={form.protocol} disabled={!canEdit} onChange={e => {
        const protocol = e.target.value as RequestInput['protocol'];
        setForm(old => ({ ...old, protocol, method: protocol === 'graphql' ? 'POST' : protocol === 'rest' ? old.method : 'GET' }));
      }}><option value="rest">REST</option><option value="graphql">GraphQL</option><option value="sse">Server-sent events</option><option value="websocket">WebSocket</option></select>}</Field>
      <Field label="Method">{id => <select id={id} className="select" value={form.method} disabled={!canEdit || form.protocol !== 'rest'} onChange={e => edit('method', e.target.value as RequestInput['method'])}>
        {['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].map(m => <option key={m}>{m}</option>)}
      </select>}</Field>
      <Field label="Verified destination">{id => <select id={id} className="select" required value={form.destination_id} disabled={!canEdit} onChange={e => edit('destination_id', e.target.value)}>
        <option value="">Choose a destination</option>{choices.map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
      </select>}</Field>
      {dests.data?.next_cursor && <button type="button" className="btn" onClick={() => setCursor(dests.data?.next_cursor)}>Next destinations</button>}
      {cursor && <button type="button" className="btn" onClick={() => setCursor(undefined)}>First destinations</button>}
      {admin && <Field label="Variable environment">{id => <select id={id} className="select" value={form.environment_id ?? ''} onChange={e => edit('environment_id',e.target.value)}>
        <option value="">No variable environment</option>
        {(environments.data ?? []).map(env => <option key={env.id} value={env.id}>{env.name}</option>)}
      </select>}</Field>}
      {admin ? <Field label="Authentication profile">{id => <select id={id} className="select" value={form.profile_id ?? ''} onChange={e => edit('profile_id', e.target.value)}>
        <option value="">No authentication profile</option>
        {form.profile_id && !profileChoices.some(p => p.id === form.profile_id) && <option value={form.profile_id}>Unavailable profile</option>}
        {profileChoices.map(p => <option key={p.id} value={p.id}>{p.name} · revision {p.revision}</option>)}
      </select>}</Field> : form.profile_id && <p>Uses a shared authentication profile.</p>}
      <Field label="Headers (JSON array)">{id => <textarea id={id} className="input mono" rows={3} disabled={!canEdit} value={headers} onChange={e => setHeaders(e.target.value)} />}</Field>
      {form.protocol === 'rest' && !['GET','HEAD'].includes(form.method) &&
        <MappingPicker value={form.mapping} disabled={!canEdit} onChange={value => edit('mapping', value)} />}
      {form.protocol === 'rest' && !['GET','HEAD'].includes(form.method) && <Field label="Request body"
        hint={form.mapping ? 'Enter literal input for the mapping.' : 'Use a CEL placeholder such as {{ pinned.name }} for a saved variable.'}>{id =>
        <textarea id={id} className="input mono" rows={5} disabled={!canEdit} value={form.body ?? ''} onChange={e => edit('body', e.target.value)} />}</Field>}
      {form.protocol === 'graphql' && <>
        <Field label="GraphQL document">{id => <textarea id={id} className="input mono" disabled={!canEdit} rows={5} value={form.graphql_query ?? ''} onChange={e => edit('graphql_query',e.target.value)} />}</Field>
        <Field label="Operation name">{id => <input id={id} className="input" disabled={!canEdit} value={form.operation_name ?? ''} onChange={e => edit('operation_name',e.target.value)} />}</Field>
      </>}
      {['graphql','rest'].includes(form.protocol) && <Field label="Variables (JSON object)">{id =>
        <textarea id={id} className="input mono" disabled={!canEdit} rows={4} value={variables} onChange={e => setVariables(e.target.value)} />}</Field>}
      {form.protocol === 'websocket' && <Field label="Outgoing text frames (JSON array)">{id =>
        <textarea id={id} className="input mono" disabled={!canEdit} rows={4} value={frames} onChange={e => setFrames(e.target.value)} />}</Field>}
      {canEdit && <div><button className="btn primary" disabled={busy || !form.name.trim() || !form.destination_id}>Save request</button></div>}
    </form>
    {saved && canEdit && <div className="col gap-8">
      {admin && !saved.mapping && <label><input type="checkbox" checked={chain} onChange={e => setChain(e.target.checked)} /> Chain a retained result</label>}
      {chain && <div className="form-grid">
        <Field label="Previous run ID">{id => <input id={id} className="input" value={previous} onChange={e => setPrevious(e.target.value)} />}</Field>
        <Field label="Result JSON path">{id => <input id={id} className="input" value={path} onChange={e => setPath(e.target.value)} />}</Field>
        <Field label="Destination variable">{id => <input id={id} className="input" value={variable} onChange={e => setVariable(e.target.value)} />}</Field>
      </div>}
      <div className="row"><button type="button" className="btn primary" disabled={busy || chain && (!previous || !path || !variable)} onClick={() => void run()}>Run saved request</button>
        {running && <button className="btn" type="button" onClick={() => activeRun.current?.abort()}>Cancel run</button>}
      </div>
      {operation && <p role="status">Run {operation.status}. Result {operation.result_state.replaceAll('_', ' ')}.</p>}
      {saved.protocol === 'rest' && <details>
        <summary>Export request</summary>
        <button className="btn" disabled={busy} onClick={() => void reviewRequest()}>Load saved literals for review</button>
        {review && <><ExportLiterals binding={review} /><label><input type="checkbox" checked={reviewed} onChange={e => setReviewed(e.target.checked)} /> I reviewed the saved request and destination for credential literals.</label></>}
        <div className="row wrap">
          <button className="btn" onClick={() => void exportRequest('curl')} disabled={!reviewed || busy}>Export cURL</button>
          <button className="btn" onClick={() => void exportRequest('postman')} disabled={!reviewed || busy}>Export Postman</button>
        </div>
        {exported && <><CodeBlock code={exported.document} /><CopyButton text={exported.document} label="Copy export" />{(exported.losses ?? []).map(loss => <p key={loss}>{loss}</p>)}</>}
      </details>}
    </div>}
    {saved && <RunHistory request={saved.id} />}
  </div>;
}

function RunHistory({ request }: { request: string }) {
  const workspace = useWorkspace();
  const [result, setResult] = useState<{id: string; value: S['ClientResult']}>();
  const [cursor, setCursor] = useState<string>();
  const runs = useGet('/http-client/runs', { query: { request_id: request, cursor } });
  async function reveal(id: string) {
    try { setResult({ id, value: await call('get', '/http-client/runs/{id}/result', { path: { id } }) }); }
    catch (error) { toastError(error); }
  }
  return <section className="col gap-8">
    <h3>Run history</h3>
    {runs.isPending ? <Loading /> : runs.isError ? <ErrorState error={runs.error} /> : !runs.data.items?.length ? <Empty title="No runs yet" /> :
      <ul className="col gap-12">{runs.data.items.map(run => <li key={run.id}>
        <div className="row wrap">
          <span>{dateTime(run.created_at)} · {run.status}</span>
          {run.profile_revision && <span>Profile revision {run.profile_revision}</span>}
          {run.environment_revision && <span>Environment revision {run.environment_revision}</span>}
          <CopyButton text={run.id} label="Copy run ID" />
          {atLeast(workspace,'admin') && run.result_state === 'protected' &&
            <button className="btn sm" onClick={() => result?.id === run.id ? setResult(undefined) : void reveal(run.id)}>
              {result?.id === run.id ? 'Hide result' : 'Reveal result'}
            </button>}
        </div>
        {result?.id === run.id && <div className="col gap-8">
          <span>{result.value.status ? `HTTP ${result.value.status}` : result.value.error_kind} {result.value.termination?.replaceAll('_', ' ')}{result.value.close_code ? ` (close code ${result.value.close_code})` : ''}</span>
          {result.value.body.encoding && <BodyView body={result.value.body} contentType="" />}
          {result.value.frames?.map((frame, i) => <div key={i}><span>{frame.type}</span><BodyView body={frame.body} contentType="" /></div>)}
          {result.value.headers?.length ? <CodeBlock code={JSON.stringify(result.value.headers, null, 2)} /> : null}
          {result.value.trailers?.length ? <CodeBlock code={JSON.stringify(result.value.trailers, null, 2)} /> : null}
        </div>}
      </li>)}</ul>}
    {runs.data?.next_cursor && <button className="btn sm" onClick={() => { setCursor(runs.data?.next_cursor); setResult(undefined); }}>Older runs</button>}
    {cursor && <button className="btn sm" onClick={() => { setCursor(undefined); setResult(undefined); }}>Latest runs</button>}
  </section>;
}

function ImportCollection({ close }: { close: () => void }) {
  const [format,setFormat] = useState<'postman' | 'curl'>('postman');
  const [document,setDocument] = useState('');
  const [environment,setEnvironment] = useState('');
  const [destinations,setDestinations] = useState('{}');
  const [reviewed,setReviewed] = useState(false);
  const [busy,setBusy] = useState(false);
  const [result,setResult] = useState<{ id: string; losses: string[] }>();
  const invalidate = useInvalidate();
  async function importRequests() {
    setBusy(true);
    try {
      const value = await call('post','/http-client/import',{ body: {
        format, document, environment: format === 'postman' ? environment : undefined, destinations: JSON.parse(destinations), reviewed,
      } });
      setResult({ id: value.collection.id, losses: value.losses ?? [] });
      invalidate('/http-client/collections');
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }
  return <Dialog title="Import HTTP requests" onClose={close} footer={<>
    <button className="btn" onClick={close}>{result ? 'Done' : 'Cancel'}</button>
    {result ? <Link className="btn primary" to={`/app/http-client/${result.id}`} onClick={close}>Open imported collection</Link> :
      <button className="btn primary" disabled={!document.trim() || !reviewed || busy} onClick={() => void importRequests()}>Import requests</button>}
  </>}>
    {result ? <><p>Collection imported.</p>{result.losses.length > 0 && <ul>{result.losses.map((loss,i) => <li key={i}>{loss}</li>)}</ul>}</> :
      <div className="col gap-12">
        <Field label="Import format">{id => <select id={id} className="select" value={format} onChange={e => setFormat(e.target.value as typeof format)}>
          <option value="postman">Postman</option><option value="curl">cURL</option>
        </select>}</Field>
        <Field label={format === 'postman' ? 'Collection JSON' : 'cURL command'}>{id =>
          <textarea id={id} className="input mono" rows={6} value={document} onChange={e => setDocument(e.target.value)} />}</Field>
        {format === 'postman' && <Field label="Environment JSON (optional)">{id =>
          <textarea id={id} className="input mono" rows={4} value={environment} onChange={e => setEnvironment(e.target.value)} />}</Field>}
        <Field label="Destination bindings (JSON object)" hint="Map each resolved request URL to a saved destination ID.">{id =>
          <textarea id={id} className="input mono" rows={4} value={destinations} onChange={e => setDestinations(e.target.value)} />}</Field>
        <label><input type="checkbox" checked={reviewed} onChange={e => setReviewed(e.target.checked)} /> I reviewed the imported literals for credentials.</label>
      </div>}
  </Dialog>;
}

function ExportLiterals({ binding }: { binding: S['ClientExportBinding'] }) {
  const { protocol, method, headers, body, graphql_query, variables, frames } = binding.request;
  return <CodeBlock code={JSON.stringify({ url: binding.url, protocol, method, headers, body, graphql_query, variables, frames }, null, 2)} />;
}

function ExportCollection({ collection, close }: { collection: string; close: () => void }) {
  const review = useGet('/http-client/collections/{id}/export-review', { path: { id: collection } });
  const [approved, setApproved] = useState('');
  const [result, setResult] = useState<S['PostmanExport']>();
  const [busy, setBusy] = useState(false);
  const fingerprint = review.data?.fingerprint ?? '';
  async function download() {
    setBusy(true);
    try {
      setResult(await call('post', '/http-client/collections/{id}/export', {
        path: { id: collection }, body: { fingerprint: approved, reviewed: true },
      }));
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }
  return <Dialog title="Export Postman collection" onClose={close}>
    <div className="col gap-12">
      {review.isPending ? <Loading /> : review.isError ? <ErrorState error={review.error} /> : <>
        {(review.data?.items ?? []).map(binding =>
          <details key={binding.request.id}><summary>{binding.request.name}</summary><ExportLiterals binding={binding} /></details>)}
        <label><input type="checkbox" checked={!!fingerprint && approved === fingerprint}
          onChange={e => setApproved(e.target.checked ? fingerprint : '')} /> I reviewed the saved requests and destinations for credential literals.</label>
        <button className="btn primary" disabled={!fingerprint || approved !== fingerprint || busy}
          onClick={() => void download()}>Export collection</button>
      </>}
      {result && <><CodeBlock code={result.document} /><CopyButton text={result.document} label="Copy collection" />
        {(result.losses ?? []).map((loss, i) => <p key={i}>{loss}</p>)}</>}
    </div>
  </Dialog>;
}

export default function HTTPClient() {
  const { collection, request } = useParams('/app/http-client/:collection?/:request?');
  const workspace = useWorkspace();
  const collections = useGet('/http-client/collections');
  const requests = useGet('/http-client/collections/{id}/requests', { path: { id: collection ?? '' } }, { enabled: !!collection });
  const current = requests.data?.find(r => r.id === request);
  const invalidate = useInvalidate();
  const [name, setName] = useState('');
  const [importing,setImporting] = useState(false);
  const [exporting, setExporting] = useState<string>();
  const [busy, setBusy] = useState(false);
  async function create() {
    setBusy(true);
    try {
      const row = await call('post', '/http-client/collections', { body: { name } });
      setName('');
      invalidate('/http-client/collections');
      navigate(`/app/http-client/${row.id}`);
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }
  return <div className="content col gap-16">
    <div className="row wrap">
      <h1 className="grow">HTTP Client</h1>
      {atLeast(workspace,'member') && <button className="btn" onClick={() => setImporting(true)}>Import requests</button>}
    </div>
    {importing && <ImportCollection close={() => setImporting(false)} />}
    {exporting && <ExportCollection key={exporting} collection={exporting} close={() => setExporting(undefined)} />}
    {atLeast(workspace,'member') && <form className="row wrap" onSubmit={e => { e.preventDefault(); void create(); }}>
      <Field label="Collection name">{id => <input id={id} className="input" required maxLength={100} value={name} onChange={e => setName(e.target.value)} />}</Field>
      <button className="btn primary" disabled={busy || !name.trim()}>Create collection</button>
    </form>}
    {collections.isPending ? <Loading /> : collections.isError ? <ErrorState error={collections.error} /> :
      !collections.data?.length ? <Empty title="No collections yet">{atLeast(workspace, 'member') ? 'Create a collection to save requests you can run again.' : 'Saved request collections of this workspace appear here.'}</Empty> :
      <nav aria-label="HTTP collections" className="row wrap">{(collections.data ?? []).map(row =>
        <Link className="btn" aria-current={row.id === collection ? 'page' : undefined} key={row.id} to={`/app/http-client/${row.id}`}>{row.name}</Link>)}</nav>}
    {collection && (requests.isPending ? <Loading /> : requests.isError ? <ErrorState error={requests.error} /> : <>
      <nav aria-label="Saved requests" className="row wrap">
        {(requests.data ?? []).map(row => <Link key={row.id} className="btn" aria-current={row.id === request ? 'page' : undefined}
          to={`/app/http-client/${collection}/${row.id}`}>{row.name}</Link>)}
        {atLeast(workspace,'member') && <>
          <Link className="btn" to={`/app/http-client/${collection}`}>New request</Link>
          {(requests.data?.length ?? 0) > 0 && <button className="btn" onClick={() => setExporting(collection)}>Export Postman collection</button>}
        </>}
      </nav>
      {request && !current ? <Empty title="Saved request unavailable" /> : (current || atLeast(workspace,'member')) &&
        <Editor key={current ? `${current.id}:${current.revision}` : collection} collection={collection} saved={current} />}
    </>)}
  </div>;
}
