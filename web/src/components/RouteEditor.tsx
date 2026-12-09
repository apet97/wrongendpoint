import { MappingPicker } from './MappingPicker';
import { Plus, Trash2, X } from 'lucide-react';
import { useState } from 'react';
import { call, errorMessage, useGet, useInvalidate, type components, type Route, type RouteFilter, type RoutePreview, type RouteTransform } from '../api';
import { ago } from '../lib/format';
import { BodyView } from './BodyView';
import { Dialog, Field, Method, Segment, Spinner, confirm, toast } from './ui';

type GatewayPolicy = components['schemas']['GatewayPolicy'];

type FieldMatch = NonNullable<RouteFilter['headers']>[number];
const OPS = ['equals', 'not_equals', 'contains', 'not_contains', 'prefix', 'suffix', 'regex', 'exists', 'not_exists', 'gt', 'gte', 'lt', 'lte', 'in'] as const;
const METHODS = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'];

export function Conditions({ label, hint, rows, onChange, namePlaceholder }: { label: string; hint?: string; rows: FieldMatch[]; onChange: (rows: FieldMatch[]) => void; namePlaceholder: string }) {
  const set = (i: number, patch: Partial<FieldMatch>) => onChange(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)));
  return (
    <div className="col gap-4">
      <div className="row">
        <span className="label grow">{label}</span>
        <button type="button" className="btn ghost sm" onClick={() => onChange([...rows, { name: '', op: 'equals', value: '' }])}>
          <Plus /> Add
        </button>
      </div>
      {rows.map((r, i) => (
        <div className="cond-row" key={i}>
          <input className="input mono" placeholder={namePlaceholder} aria-label={`${label} name`} value={r.name} onChange={(e) => set(i, { name: e.target.value })} />
          <select className="select" aria-label={`${label} operator`} value={r.op} onChange={(e) => set(i, { op: e.target.value as FieldMatch['op'] })}>
            {OPS.map((o) => (
              <option key={o}>{o}</option>
            ))}
          </select>
          <input className="input mono" placeholder="value" aria-label={`${label} value`} disabled={r.op === 'exists' || r.op === 'not_exists'} value={r.value ?? ''} onChange={(e) => set(i, { value: e.target.value })} />
          <button type="button" className="btn ghost icon" aria-label="Remove condition" onClick={() => onChange(rows.filter((_, j) => j !== i))}>
            <X />
          </button>
        </div>
      ))}
      {hint && rows.length === 0 && <span className="hint faint">{hint}</span>}
    </div>
  );
}

function clean<T extends object>(o: T): T {
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(o)) {
    if (v === '' || v === undefined || v === null || v === false) continue;
    if (Array.isArray(v) && v.length === 0) continue;
    if (typeof v === 'object' && !Array.isArray(v) && Object.keys(v).length === 0) continue;
    out[k] = v;
  }
  return out as T;
}

export function RouteEditor({ endpointId, route: initial, onClose }: { endpointId: string; route?: Route; onClose: () => void }) {
  const destinations = useGet('/destinations', { query: { limit: 200 } });
  const events = useGet('/events', { query: { endpoint_id: endpointId, limit: 20 } });
  const invalidate = useInvalidate();
  const [route] = useState(initial);
  const [name, setName] = useState(route?.name ?? '');
  const [enabled, setEnabled] = useState(route?.enabled ?? true);
  const [destIds, setDestIds] = useState<string[]>(route?.destination_ids ?? []);
  const f0 = route?.filter ?? {};
  const t0 = route?.transform ?? {};
  const [methods, setMethods] = useState<string[]>(f0.methods ?? []);
  const [pathOp, setPathOp] = useState(f0.path?.op ?? 'prefix');
  const [pathValue, setPathValue] = useState(f0.path?.value ?? '');
  const [headers, setHeaders] = useState<FieldMatch[]>(f0.headers ?? []);
  const [query, setQuery] = useState<FieldMatch[]>(f0.query ?? []);
  const [body, setBody] = useState<FieldMatch[]>(f0.body ?? []);
  const [expression, setExpression] = useState(f0.expression ?? '');
  const [validOnly, setValidOnly] = useState(f0.verification === 'valid');
  const [gateway, setGateway] = useState<GatewayPolicy>(route?.gateway ?? { mode: 'single' });
  const [celMode, setCELMode] = useState(route?.cel_mode ?? 'strict-v1');
  const [tMethod, setTMethod] = useState(t0.method ?? '');
  const [tPath, setTPath] = useState(t0.path ?? '');
  const [forwardPath, setForwardPath] = useState(t0.forward_path ?? false);
  const [forwardQuery, setForwardQuery] = useState(t0.forward_query ?? false);
  const [setHeadersText, setSetHeadersText] = useState(Object.entries(t0.set_headers ?? {}).map(([k, v]) => `${k}: ${v}`).join('\n'));
  const [removeHeaders, setRemoveHeaders] = useState((t0.remove_headers ?? []).join(', '));
  const [mapping, setMapping] = useState(t0.mapping);
  const mappings = useGet('/mapping-profiles');
  const [bodyMode, setBodyMode] = useState<'original' | 'expression' | 'template' | 'mapping'>(t0.mapping ? 'mapping' : t0.body_expression ? 'expression' : t0.body_template !== undefined && t0.body_template !== null ? 'template' : 'original');
  const [bodyExpr, setBodyExpr] = useState(t0.body_expression ?? '');
  const [bodyTpl, setBodyTpl] = useState(t0.body_template !== undefined && t0.body_template !== null ? JSON.stringify(t0.body_template, null, 2) : '{\n  "id": "{{ body.id }}"\n}');
  const [previewEvent, setPreviewEvent] = useState('');
  const [preview, setPreview] = useState<RoutePreview | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const build = (): { filter: RouteFilter; transform: RouteTransform } => {
    const set_headers: Record<string, string> = {};
    for (const line of setHeadersText.split('\n')) {
      const i = line.indexOf(':');
      if (i > 0) set_headers[line.slice(0, i).trim()] = line.slice(i + 1).trim();
    }
    const transform: RouteTransform = clean({
      method: (tMethod || undefined) as RouteTransform['method'],
      path: tPath,
      forward_path: forwardPath,
      forward_query: forwardQuery,
      set_headers,
      remove_headers: removeHeaders.split(',').map((s) => s.trim()).filter(Boolean),
      body_expression: bodyMode === 'expression' ? bodyExpr : '',
    });
    if (bodyMode === 'mapping') {
      if (!mapping) throw new Error('Choose a mapping profile revision.');
      transform.mapping = mapping;
    }
    if (bodyMode === 'template') transform.body_template = JSON.parse(bodyTpl);
    const valid = (rows: FieldMatch[]) => rows.filter((r) => r.name.trim());
    const filter: RouteFilter = clean({
      methods,
      path: pathValue ? { op: pathOp, value: pathValue } : undefined,
      headers: valid(headers),
      query: valid(query),
      body: valid(body),
      expression: expression.trim(),
      verification: validOnly ? ('valid' as const) : undefined,
    });
    return { filter, transform };
  };

  const runPreview = async () => {
    setError('');
    try {
      const { filter, transform } = build();
      setPreview(await call('post', '/routes/preview', { body: { event_id: previewEvent, filter, transform, destination_id: destIds[0] || undefined } }));
    } catch (err) {
      setPreview(null);
      setError(errorMessage(err));
    }
  };

  const save = async () => {
    setBusy(true);
    setError('');
    try {
      const { filter, transform } = build();
      if (route) await call('patch', '/routes/{id}', { baseline: route, path: { id: route.id }, body: { name, enabled, cel_mode: celMode, filter, transform, gateway: clean(gateway), destination_ids: destIds } });
      else await call('post', '/routes', { body: { endpoint_id: endpointId, name, enabled, cel_mode: celMode, filter, transform, gateway: clean(gateway), destination_ids: destIds } });
      invalidate('/routes');
      toast(route ? 'Route saved.' : 'Route created.');
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const toggle = (list: string[], v: string) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v]);
  const available = destinations.data?.items ?? [];

  return (
    <Dialog
      title={route ? `Edit route: ${route.name}` : 'New route'}
      onClose={onClose}
      wide
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !name.trim() || destIds.length === 0} onClick={() => void save()}>
            {busy && <Spinner />} {route ? 'Save route' : 'Create route'}
          </button>
        </>
      }
    >
      <div className="form-grid">
        <Field label="Name">{(id) => <input id={id} className="input" value={name} maxLength={100} onChange={(e) => setName(e.target.value)} placeholder="Payments to billing" />}</Field>
        <div className="field">
          <span className="label">State</span>
          <label className="check" style={{ height: 28 }}>
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} /> Enabled
          </label>
        </div>
      </div>
      <div className="field">
        <span className="label">Destinations</span>
        {available.length === 0 ? (
          <span className="hint">
            No destination exists yet. <a className="link" href="/app/destinations">Create a destination</a> first.
          </span>
        ) : (
          <div className="chips" role="group" aria-label="Destinations">
            {available.map((d) => (
              <button key={d.id} type="button" className="chip" aria-pressed={destIds.includes(d.id)} onClick={() => setDestIds(toggle(destIds, d.id))} title={d.url}>
                {d.name}
                {!d.verified && ' (unverified)'}
              </button>
            ))}
          </div>
        )}
      </div>

      <h3>Gateway policy</h3>
      <div className="form-grid">
        <Field label="Delivery mode">{id => <select id={id} className="select" value={gateway.mode} onChange={e => {
          const mode = e.target.value as GatewayPolicy['mode'];
          setGateway({ ...gateway, mode, group_mapping: mode === 'single' && !gateway.ordered ? undefined : gateway.group_mapping, window_seconds: mode === 'single' ? undefined : gateway.window_seconds ?? 30,
            batch_size: mode === 'batch' ? gateway.batch_size ?? 20 : undefined, receiver_dedup: mode === 'single' ? undefined : gateway.receiver_dedup });
        }}>
          <option value="single">Single event</option><option value="batch">Batch capture references</option><option value="count">Count by key</option>
        </select>}</Field>
        <Field label="Priority" hint="Higher priority advances ready work by up to 45 seconds.">{id => <input id={id} className="input" type="number" min={0} max={9}
          value={gateway.priority ?? 0} onChange={e => setGateway({ ...gateway, priority: Number(e.target.value) })} />}</Field>
        {(gateway.mode !== 'single' || gateway.ordered) && <MappingPicker grouping value={gateway.group_mapping}
          onChange={group_mapping => setGateway({ ...gateway, group_mapping, key: group_mapping ? undefined : gateway.key })} />}
        {(gateway.mode !== 'single' || gateway.ordered) && !gateway.group_mapping && <Field label="Group key (CEL)" hint="Return a short string, for example body.customer_id.">
          {id => <input id={id} className="input mono" value={gateway.key ?? ''} onChange={e => setGateway({ ...gateway, key: e.target.value })} />}
        </Field>}
        {gateway.mode !== 'single' && <Field label="Window (seconds)">{id => <input id={id} className="input" type="number" min={1} max={300} value={gateway.window_seconds}
          onChange={e => setGateway({ ...gateway, window_seconds: Number(e.target.value) })} />}</Field>}
        {gateway.mode === 'batch' && <Field label="Maximum batch size">{id => <input id={id} className="input" type="number" min={2} max={100} value={gateway.batch_size}
          onChange={e => setGateway({ ...gateway, batch_size: Number(e.target.value) })} />}</Field>}
        <Field label="Deduplication window (seconds)" hint="Use 0 to disable.">{id => <input id={id} className="input" type="number" min={0} max={3600} value={gateway.dedup_seconds ?? 0}
          onChange={e => { const n = Number(e.target.value); setGateway({ ...gateway, dedup_seconds: n, dedup_key: n ? gateway.dedup_key : undefined }); }} />}</Field>
        {!!gateway.dedup_seconds && <Field label="Deduplication key (CEL)">{id => <input id={id} className="input mono" value={gateway.dedup_key ?? ''}
          onChange={e => setGateway({ ...gateway, dedup_key: e.target.value })} />}</Field>}
        <label className="check"><input type="checkbox" checked={gateway.ordered ?? false} onChange={e => setGateway({ ...gateway, ordered: e.target.checked, group_mapping: gateway.mode === 'single' && !e.target.checked ? undefined : gateway.group_mapping })} /> Preserve order within a key</label>
        {gateway.mode !== 'single' && <label className="check"><input type="checkbox" checked={gateway.receiver_dedup ?? false}
          onChange={e => setGateway({ ...gateway, receiver_dedup: e.target.checked })} /> Receiver deduplicates by delivery ID</label>}
      </div>

      <h3>Filter</h3>
      <p className="muted">An event is routed when all conditions hold. Leave everything empty to route every event.</p>
      <div className="field">
        <span className="label">Methods</span>
        <div className="chips" role="group" aria-label="Methods">
          {METHODS.map((m) => (
            <button key={m} type="button" className="chip" aria-pressed={methods.includes(m)} onClick={() => setMethods(toggle(methods, m))}>
              {m}
            </button>
          ))}
        </div>
      </div>
      <div className="form-grid">
        <Field label="Path">
          {(id) => (
            <div className="row">
              <select className="select" style={{ width: 110 }} aria-label="Path operator" value={pathOp} onChange={(e) => setPathOp(e.target.value as typeof pathOp)}>
                {['equals', 'prefix', 'suffix', 'contains', 'glob', 'regex'].map((o) => (
                  <option key={o}>{o}</option>
                ))}
              </select>
              <input id={id} className="input mono" placeholder="/orders" value={pathValue} onChange={(e) => setPathValue(e.target.value)} />
            </div>
          )}
        </Field>
        <div className="field">
          <span className="label">Signature</span>
          <label className="check" style={{ height: 28 }}>
            <input type="checkbox" checked={validOnly} onChange={(e) => setValidOnly(e.target.checked)} /> Only events with a valid signature
          </label>
        </div>
      </div>
      <Conditions label="Header conditions" rows={headers} onChange={setHeaders} namePlaceholder="X-GitHub-Event" />
      <Conditions label="Query conditions" rows={query} onChange={setQuery} namePlaceholder="source" />
      <Conditions label="Body conditions" rows={body} onChange={setBody} namePlaceholder="data.object.status" hint="Address JSON (or form) fields by path, for example type or items[0].sku." />
      <Field label="Expression (CEL)" hint={<>Must evaluate to true. Variables: <code>method</code>, <code>path</code>, <code>query</code>, <code>headers</code> (lower-case names), <code>body</code>, <code>raw</code>, <code>event</code>. Example: <code>body.amount &gt; 1000 &amp;&amp; headers["x-kind"] == "billing"</code></>}>
        {(id) => <textarea id={id} className="textarea mono" rows={2} spellCheck={false} value={expression} onChange={(e) => setExpression(e.target.value)} />}
      </Field>

      <h3>Transformation</h3>
      <p className="muted">By default the original method, headers and body bytes are forwarded unchanged.</p>
      <div className="form-grid">
        <Field label="Method">
          {(id) => (
            <select id={id} className="select" value={tMethod} onChange={(e) => setTMethod(e.target.value)}>
              <option value="">Keep original</option>
              {METHODS.map((m) => (
                <option key={m}>{m}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Append to destination path" hint="Supports {{ expression }} placeholders.">
          {(id) => <input id={id} className="input mono" placeholder="/events/{{ body.type }}" value={tPath} onChange={(e) => setTPath(e.target.value)} />}
        </Field>
      </div>
      <div className="row wrap gap-16">
        <label className="check">
          <input type="checkbox" checked={forwardPath} onChange={(e) => setForwardPath(e.target.checked)} /> Append the received path
        </label>
        <label className="check">
          <input type="checkbox" checked={forwardQuery} onChange={(e) => setForwardQuery(e.target.checked)} /> Forward the query string
        </label>
      </div>
      <div className="form-grid">
        <Field label="Set headers" hint="One per line, Name: value. Values support {{ expression }}.">
          {(id) => <textarea id={id} className="textarea mono" rows={2} spellCheck={false} placeholder={'X-Event-Type: {{ body.type }}'} value={setHeadersText} onChange={(e) => setSetHeadersText(e.target.value)} />}
        </Field>
        <Field label="Remove headers" hint="Comma-separated names.">
          {(id) => <input id={id} className="input mono" placeholder="Cookie, X-Internal" value={removeHeaders} onChange={(e) => setRemoveHeaders(e.target.value)} />}
        </Field>
      </div>
      <div className="field">
        <span className="label">Body</span>
        <Segment
          label="Body transformation"
          value={bodyMode}
          onChange={setBodyMode}
          options={[
            { value: 'original', label: 'Original bytes' },
            { value: 'expression', label: 'CEL expression' },
            { value: 'template', label: 'JSON template' },
            { value: 'mapping', label: 'Mapping profile' },
          ]}
        />
        {bodyMode === 'expression' && (
          <textarea className="textarea mono" rows={3} spellCheck={false} aria-label="Body expression" placeholder={'{"id": body.id, "total": double(body.amount) / 100.0}'} value={bodyExpr} onChange={(e) => setBodyExpr(e.target.value)} />
        )}
        {bodyMode === 'template' && <textarea className="textarea mono" rows={5} spellCheck={false} aria-label="Body template" value={bodyTpl} onChange={(e) => setBodyTpl(e.target.value)} />}
        {bodyMode === 'mapping' && <Field label="Mapping profile revision">{id =>
          <select id={id} className="select" value={mapping ? `${mapping.id}:${mapping.revision}` : ''} onChange={e => {
            const [profile, revision] = e.target.value.split(':');
            setMapping(profile ? { id: profile, revision: Number(revision) } : undefined);
          }}>
            <option value="">Select a mapping profile</option>
            {mapping && !mappings.data?.some(p => p.id === mapping.id && p.revision === mapping.revision) &&
              <option value={`${mapping.id}:${mapping.revision}`}>Saved mapping · revision {mapping.revision}</option>}
            {(mappings.data ?? []).map(p => <option key={p.id} value={`${p.id}:${p.revision}`}>{p.name} · revision {p.revision}</option>)}
          </select>
        }</Field>}
        {bodyMode !== 'original' && <span className="hint">A provider signature no longer matches a transformed body.</span>}
      </div>

      <h3>Dry run</h3>
      <div className="row">
        <select className="select" aria-label="Event for the dry run" value={previewEvent} onChange={(e) => setPreviewEvent(e.target.value)}>
          <option value="">Choose a captured event…</option>
          {(events.data?.items ?? []).map((e) => (
            <option key={e.id} value={e.id}>
              {e.method} {e.path} · {ago(e.received_at)}
            </option>
          ))}
        </select>
        <button type="button" className="btn" disabled={!previewEvent} onClick={() => void runPreview()}>
          Run
        </button>
      </div>
      {route?.cel_mode === 'legacy-route-v1' && <Field label="CEL profile">
        {id => <select id={id} className="select" value={celMode} onChange={e => setCELMode(e.target.value as typeof celMode)}>
          <option value="legacy-route-v1">Legacy routing</option><option value="strict-v1">Strict CEL</option>
        </select>}
      </Field>}
      {error && (
        <div className="notice red" role="alert">
          {error}
        </div>
      )}
      {preview && (
        <div className="panel">
          <div className="panel-head">
            <span className={`badge ${preview.matched ? 'green' : 'red'}`}>{preview.matched ? 'Matches' : 'Does not match'}</span>
            <span className="muted">Nothing was sent.</span>
          </div>
          {(preview.steps ?? []).length > 0 && (
            <table className="table">
              <tbody>
                {(preview.steps ?? []).map((s, i) => (
                  <tr key={i}>
                    <td className="tight">
                      <span className={`dot ${s.matched ? 'green' : 'red'}`} />
                    </td>
                    <td className="mono">{s.condition}</td>
                    <td className="mono muted">{s.detail}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          {preview.error && (
            <div className="pad" style={{ color: 'var(--red)' }}>
              Transformation error: {preview.error}
            </div>
          )}
          {preview.request && (
            <>
              <div className="row pad" style={{ paddingBottom: 0 }}>
                <Method method={preview.request.method} />
                <span className="mono truncate">{preview.request.url}</span>
              </div>
              <div className="kv" style={{ marginTop: 8, borderTop: '1px solid var(--border)' }}>
                {(preview.request.headers ?? []).map((h, i) => (
                  <PreviewRow key={i} k={h.name} v={h.value} />
                ))}
              </div>
              <div style={{ maxHeight: 220, display: 'flex', flexDirection: 'column' }}>
                <BodyView compact body={preview.request.body} />
              </div>
            </>
          )}
        </div>
      )}
    </Dialog>
  );
}

function PreviewRow({ k, v }: { k: string; v: string }) {
  return (
    <>
      <div className="k">{k}</div>
      <div className="v">{v}</div>
    </>
  );
}

export function RouteList({ endpointId, canWrite }: { endpointId?: string; canWrite: boolean }) {
  const routes = useGet('/routes', { query: { endpoint_id: endpointId, limit: 200 } });
  const destinations = useGet('/destinations', { query: { limit: 200, include_archived: true } });
  const endpoints = useGet('/endpoints', { query: { limit: 200, include_archived: true } });
  const invalidate = useInvalidate();
  const [editing, setEditing] = useState<Route | 'new' | null>(null);
  const destName = (id: string) => destinations.data?.items?.find((d) => d.id === id)?.name ?? 'deleted destination';
  const epName = (id: string) => endpoints.data?.items?.find((e) => e.id === id)?.name ?? '';
  const list = (routes.data?.items ?? []).slice().sort((a, b) => a.position - b.position || a.id.localeCompare(b.id));
  const describe = (f: RouteFilter) => {
    const parts: string[] = [];
    if (f.methods?.length) parts.push(f.methods.join('|'));
    if (f.path) parts.push(`path ${f.path.op} ${f.path.value}`);
    for (const h of f.headers ?? []) parts.push(`${h.name} ${h.op} ${h.value ?? ''}`);
    for (const b of f.body ?? []) parts.push(`body.${b.name} ${b.op} ${b.value ?? ''}`);
    for (const q of f.query ?? []) parts.push(`?${q.name} ${q.op} ${q.value ?? ''}`);
    if (f.expression) parts.push(f.expression);
    if (f.verification === 'valid') parts.push('signature valid');
    return parts.join(' · ') || 'every event';
  };
  const setEnabled = async (r: Route, enabled: boolean) => {
    try {
      await call('patch', '/routes/{id}', { baseline: r, path: { id: r.id }, body: { enabled } });
      invalidate('/routes');
    } catch (err) {
      toast(errorMessage(err), 'error');
    }
  };
  const remove = async (r: Route) => {
    if (!(await confirm({ title: `Delete route "${r.name}"?`, body: 'New events are no longer forwarded by this route. Deliveries that are already scheduled are not affected.', label: 'Delete route', danger: true }))) return;
    try {
      await call('delete', '/routes/{id}', { baseline: r, path: { id: r.id } });
      invalidate('/routes');
      toast('Route deleted.');
    } catch (err) {
      toast(errorMessage(err), 'error');
    }
  };
  return (
    <div className="col">
      <div className="row">
        <span className="muted grow">Routes forward matching events to one or more destinations. Every matching route delivers.</span>
        {canWrite && endpointId && (
          <button className="btn primary" onClick={() => setEditing('new')}>
            <Plus /> New route
          </button>
        )}
      </div>
      <div className="panel">
        {routes.isPending ? (
          <div className="pad">
            <Spinner />
          </div>
        ) : list.length === 0 ? (
          <div className="empty">
            <h2>No routes</h2>
            <p>{endpointId ? 'Events of this endpoint are captured but not forwarded.' : 'Open an endpoint and add a route to forward its events.'}</p>
          </div>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>Route</th>
                {!endpointId && <th>Endpoint</th>}
                <th>When</th>
                <th>Destinations</th>
                <th className="tight">Enabled</th>
                <th className="tight"><span className="sr-only">Route actions</span></th>
              </tr>
            </thead>
            <tbody>
              {list.map((r) => (
                <tr key={r.id} className={canWrite ? 'clickable' : ''} onClick={() => canWrite && setEditing(r)}>
                  <td>
                    {canWrite ? <button className="btn ghost sm" aria-label={`Edit route ${r.name}`} onClick={(e) => { e.stopPropagation(); setEditing(r); }}>{r.name}</button> : <strong>{r.name}</strong>}
                    {!r.transform || Object.keys(r.transform).length === 0 ? null : <span className="badge violet" style={{ marginLeft: 6 }}>transforms</span>}
                    {r.cel_profile === 'legacy-route-v1' && <span className="badge amber">Legacy CEL</span>}
                    {r.cel_profile === 'invalid' && <span className="badge red">Invalid CEL or transform</span>}
                  </td>
                  {!endpointId && <td className="muted">{epName(r.endpoint_id)}</td>}
                  <td className="mono muted truncate" style={{ maxWidth: 320 }} title={describe(r.filter)}>
                    {describe(r.filter)}
                  </td>
                  <td>{(r.destination_ids ?? []).map(destName).join(', ')}</td>
                  <td className="tight" onClick={(e) => e.stopPropagation()}>
                    <input type="checkbox" aria-label={`Route ${r.name} enabled`} checked={r.enabled} disabled={!canWrite} onChange={(e) => void setEnabled(r, e.target.checked)} style={{ accentColor: 'var(--ink)' }} />
                  </td>
                  <td className="tight" onClick={(e) => e.stopPropagation()}>
                    {canWrite && (
                      <button className="btn ghost icon sm" aria-label={`Delete route ${r.name}`} onClick={() => void remove(r)}>
                        <Trash2 />
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {editing && <RouteEditor endpointId={editing === 'new' ? endpointId! : editing.endpoint_id} route={editing === 'new' ? undefined : editing} onClose={() => setEditing(null)} />}
    </div>
  );
}
