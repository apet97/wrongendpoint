import { ArrowLeft, Boxes, FileDown, FileUp, Plus, RotateCcw, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, type Mock, type MockResponse, type MockRule, type MockVerifyResult, type components } from '../api';
import { EventList } from '../components/EventList';
import { Inspector } from '../components/Inspector';
import { Conditions } from '../components/RouteEditor';
import { Page } from '../components/Shell';
import { CodeBlock, CopyButton, Dialog, Empty, ErrorState, Field, HttpStatus, Loading, Method, Spinner, Tabs, confirm, toast, toastError } from '../components/ui';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Fixture = components["schemas"]["MockFixture"];
type FixtureInput = components["schemas"]["MockFixtureInput"];

type Cond = { name: string; op: 'equals'; value?: string };
interface ResponseDraft {
  status: number;
  delay_ms: number;
  fault: string;
  headers: string;
  kind: 'json' | 'text';
  body: string;
  template: boolean;
}

function toDraft(r: MockResponse): ResponseDraft {
  return {
    status: r.status, delay_ms: r.delay_ms ?? 0, fault: r.fault ?? 'none', template: r.template ?? false,
    headers: Object.entries(r.headers ?? {}).map(([k, v]) => `${k}: ${v}`).join('\n'),
    kind: r.json !== undefined && r.json !== null ? 'json' : 'text',
    body: r.json !== undefined && r.json !== null ? JSON.stringify(r.json, null, 2) : (r.body ?? ''),
  };
}

function fromDraft(d: ResponseDraft): MockResponse {
  const headers: Record<string, string> = {};
  for (const line of d.headers.split('\n')) {
    const i = line.indexOf(':');
    if (i > 0) headers[line.slice(0, i).trim()] = line.slice(i + 1).trim();
  }
  const out: MockResponse = { status: d.status, delay_ms: d.delay_ms || undefined, template: d.template || undefined, headers: Object.keys(headers).length ? headers : undefined, fault: d.fault === 'none' ? undefined : (d.fault as MockResponse['fault']) };
  if (d.kind === 'json' && d.body.trim()) out.json = JSON.parse(d.body);
  else if (d.body) out.body = d.body;
  return out;
}

function RuleEditor({ mockId, profile, rule: initial, onClose }: { mockId: string; profile: Mock["profile"]; rule?: MockRule; onClose: () => void }) {
  const invalidate = useInvalidate();
  const provenance = useGet('/mocks/{id}/rules/{rule_id}/recording', { path: { id: mockId, rule_id: initial?.id ?? '' } }, { enabled: !!initial });
  const [rule] = useState(initial);
  const [name, setName] = useState(rule?.name ?? '');
  const [method, setMethod] = useState(rule?.method ?? 'GET');
  const [path, setPath] = useState(rule?.path ?? '/');
  const [priority, setPriority] = useState(rule?.priority ?? 0);
  const [mode, setMode] = useState(rule?.sequence_mode ?? 'cycle');
  const [headers, setHeaders] = useState<Cond[]>((rule?.conditions.headers ?? []) as Cond[]);
  const [query, setQuery] = useState<Cond[]>((rule?.conditions.query ?? []) as Cond[]);
  const [body, setBody] = useState<Cond[]>((rule?.conditions.body ?? []) as Cond[]);
  const [expression, setExpression] = useState(rule?.conditions.expression ?? '');
  const [transition, setTransition] = useState(rule?.transition);
  const [responses, setResponses] = useState<ResponseDraft[]>(rule?.responses?.map(toDraft) ?? [{ status: 200, delay_ms: 0, fault: 'none', headers: '', kind: 'json', body: '{\n  "ok": true\n}', template: false }]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const setResp = (i: number, patch: Partial<ResponseDraft>) => setResponses(responses.map((r, j) => (j === i ? { ...r, ...patch } : r)));

  const save = async () => {
    setBusy(true);
    setError('');
    try {
      const valid = (rows: Cond[]) => rows.filter((r) => r.name.trim());
      const payload = { name, method, path, priority, sequence_mode: mode, conditions: { headers: valid(headers), query: valid(query), body: valid(body), expression: expression.trim() || undefined }, responses: responses.map(fromDraft), transition };
      if (rule) await call('patch', '/mocks/{id}/rules/{rule_id}', { baseline: rule, path: { id: mockId, rule_id: rule.id }, body: { ...payload, clear_transition: !!rule.transition && !transition } });
      else await call('post', '/mocks/{id}/rules', { path: { id: mockId }, body: payload });
      invalidate('/mocks');
      toast(rule ? 'Rule saved.' : 'Rule added.');
      onClose();
    } catch (err) {
      setError(err instanceof SyntaxError ? `A JSON response body is not valid JSON: ${err.message}` : errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      title={rule ? 'Edit rule' : 'New rule'}
      wide
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !path.startsWith('/') || !!(transition && [transition.scenario, transition.from, transition.to].some(v => !/^[a-zA-Z0-9_-]{1,64}$/.test(v)))} onClick={() => void save()}>
            {busy && <Spinner />} {rule ? 'Save rule' : 'Add rule'}
          </button>
        </>
      }
    >
      {provenance.data && <p className="muted">
      <Link className="link" to={`/app/proxy/${provenance.data.route_id}/${provenance.data.exchange_id}`}>Source recording</Link>
      {' · Proxy revision '}{provenance.data.route_revision}
    </p>}
    <div className="form-grid">
        <Field label="Method">
          {(id) => (
            <select id={id} className="select" value={method} onChange={(e) => setMethod(e.target.value)}>
              {['*', 'GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].map((m) => (
                <option key={m} value={m}>
                  {m === '*' ? 'Any method' : m}
                </option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Path" hint="Literal segments, {param} segments, and a trailing /* wildcard.">
          {(id) => <input id={id} className="input mono" value={path} onChange={(e) => setPath(e.target.value)} placeholder="/users/{id}" />}
        </Field>
        <Field label="Name (optional)">{(id) => <input id={id} className="input" value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        <Field label="Priority" hint="Higher wins when several rules match. Ties: the more specific path wins.">
          {(id) => <input id={id} className="input" type="number" min={-1000} max={1000} value={priority} onChange={(e) => setPriority(Number(e.target.value))} />}
        </Field>
      </div>
      <h3>Only when</h3>
      <Conditions label="Header conditions" rows={headers} onChange={(r) => setHeaders(r as Cond[])} namePlaceholder="X-Tenant" />
      <Conditions label="Query conditions" rows={query} onChange={(r) => setQuery(r as Cond[])} namePlaceholder="expand" />
      <Conditions label="Body conditions" rows={body} onChange={(r) => setBody(r as Cond[])} namePlaceholder="amount" hint="JSON or form fields by path." />
      <Field label="Expression (CEL)" hint={<>Variables: <code>method</code>, <code>path</code>, <code>params</code>, <code>query</code>, <code>headers</code>, <code>body</code>.</>}>
        {(id) => <input id={id} className="input mono" value={expression} onChange={(e) => setExpression(e.target.value)} placeholder={'params.id.startsWith("cus_")'} />}
      </Field>
      <label className="check">
        <input type="checkbox" checked={!!transition} onChange={e => setTransition(e.target.checked ? { scenario: '', from: 'started', to: '' } : undefined)} />
        Require and advance a scenario state
      </label>
      {transition && <div className="form-grid">
        <Field label="Scenario">{id => <input id={id} className="input" value={transition.scenario} onChange={e => setTransition({ ...transition, scenario: e.target.value })} maxLength={64} />}</Field>
        <Field label="Required state" hint="Every environment starts at started.">{id => <input id={id} className="input" value={transition.from} onChange={e => setTransition({ ...transition, from: e.target.value })} maxLength={64} />}</Field>
        <Field label="Next state">{id => <input id={id} className="input" value={transition.to} onChange={e => setTransition({ ...transition, to: e.target.value })} maxLength={64} />}</Field>
      </div>}
      <div className="row">
        <h3 className="grow">Responses</h3>
        {responses.length > 1 && (
          <select className="select" style={{ width: 220 }} aria-label="Sequence mode" value={mode} onChange={(e) => setMode(e.target.value as typeof mode)}>
            <option value="cycle">In order, then repeat</option>
            <option value="hold_last">In order, then stay on the last</option>
            <option value="random">Random</option>
          </select>
        )}
        <button className="btn sm" onClick={() => setResponses([...responses, { ...responses[responses.length - 1]! }])}>
          <Plus /> Add response
        </button>
      </div>
      {responses.map((r, i) => (
        <div className="panel" key={i}>
          <div className="panel-head">
            <span className="grow muted">{responses.length > 1 ? `Response ${i + 1} of ${responses.length}` : 'Response'}</span>
            {responses.length > 1 && (
              <button className="btn ghost icon sm" aria-label={`Remove response ${i + 1}`} onClick={() => setResponses(responses.filter((_, j) => j !== i))}>
                <Trash2 />
              </button>
            )}
          </div>
          <div className="panel-body col">
            <div className="form-grid">
              <Field label="Status">{(id) => <input id={id} className="input" type="number" min={200} max={599} value={r.status} onChange={(e) => setResp(i, { status: Number(e.target.value) })} />}</Field>
              <Field label="Latency (ms)">{(id) => <input id={id} className="input" type="number" min={0} max={30000} value={r.delay_ms} onChange={(e) => setResp(i, { delay_ms: Number(e.target.value) })} />}</Field>
              <Field label="Fault">
                {(id) => (
                  <select id={id} className="select" value={r.fault} onChange={(e) => setResp(i, { fault: e.target.value })}>
                    <option value="none">None</option>
                    <option value="close_connection">Close the connection</option>
                    <option value="timeout">Never answer (hold, then close)</option>
                  </select>
                )}
              </Field>
              <Field label="Body type">
                {(id) => (
                  <select id={id} className="select" value={r.kind} onChange={(e) => setResp(i, { kind: e.target.value as 'json' | 'text' })}>
                    <option value="json">JSON</option>
                    <option value="text">Text</option>
                  </select>
                )}
              </Field>
            </div>
            <Field label="Body">{(id) => <textarea id={id} className="textarea mono" rows={5} spellCheck={false} value={r.body} onChange={(e) => setResp(i, { body: e.target.value })} />}</Field>
            <Field label="Headers" hint="One per line, Name: value.">{(id) => <textarea id={id} className="textarea mono" rows={2} spellCheck={false} value={r.headers} onChange={(e) => setResp(i, { headers: e.target.value })} />}</Field>
            <label className="check">
              <input type="checkbox" checked={r.template} onChange={(e) => setResp(i, { template: e.target.checked })} />
              <span>
                Template: evaluate <code>{'{{ expression }}'}</code> placeholders, for example <code>{'{{ params.id }}'}</code>, <code>{'{{ body.name }}'}</code>, {profile === 'strict' ? <code>{'{{ pinned.id }}'}</code> : <><code>{'{{ uuid() }}'}</code>, <code>{'{{ now() }}'}</code></>}
              </span>
            </label>
          </div>
        </div>
      ))}
      {error && (
        <div className="notice red" role="alert">
          {error}
        </div>
      )}
    </Dialog>
  );
}

function ImportDialog({ mockId, onClose }: { mockId: string; onClose: () => void }) {
  const invalidate = useInvalidate();
  const [doc, setDoc] = useState('');
  const [replace, setReplace] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [warnings, setWarnings] = useState<string[] | null>(null);
  const run = async () => {
    setBusy(true);
    setError('');
    try {
      const res = await call('post', '/mocks/{id}/import-openapi', { path: { id: mockId }, body: { document: doc, replace } });
      invalidate('/mocks');
      toast(`Created ${res.created} rule${res.created === 1 ? '' : 's'}.`);
      if ((res.warnings ?? []).length) setWarnings(res.warnings ?? []);
      else onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      title="Import from OpenAPI"
      wide
      onClose={onClose}
      footer={
        warnings ? (
          <button className="btn primary" onClick={onClose}>
            Done
          </button>
        ) : (
          <>
            <button className="btn" onClick={onClose}>
              Cancel
            </button>
            <button className="btn primary" disabled={busy || doc.trim().length < 2} onClick={() => void run()}>
              {busy && <Spinner />} Import
            </button>
          </>
        )
      }
    >
      {warnings ? (
        <div className="col">
          <strong>The import finished with notes:</strong>
          {warnings.map((w, i) => (
            <div key={i} className="notice amber">
              {w}
            </div>
          ))}
        </div>
      ) : (
        <>
          <p className="muted">
            Paste an OpenAPI 3.0 or 3.1 document (JSON or YAML). Every operation becomes a rule that answers with the documented example, or with a sample generated from the response schema. Only references inside the document are followed; nothing is fetched from
            the network.
          </p>
          <input
            type="file"
            accept=".json,.yaml,.yml,application/json,text/yaml"
            aria-label="OpenAPI file"
            onChange={async (e) => {
              const f = e.target.files?.[0];
              if (f) setDoc(await f.text());
            }}
          />
          <textarea className="textarea mono" rows={12} spellCheck={false} aria-label="OpenAPI document" placeholder={'openapi: 3.1.0\ninfo: …\npaths: …'} value={doc} onChange={(e) => setDoc(e.target.value)} />
          <label className="check">
            <input type="checkbox" checked={replace} onChange={(e) => setReplace(e.target.checked)} /> Replace the existing rules of this mock
          </label>
          {error && (
            <div className="notice red" role="alert">
              {error}
            </div>
          )}
        </>
      )}
    </Dialog>
  );
}

function summarize(r: MockRule): string {
  const parts: string[] = [];
  for (const h of r.conditions.headers ?? []) parts.push(`${h.name} ${h.op} ${h.value ?? ''}`);
  for (const q of r.conditions.query ?? []) parts.push(`?${q.name} ${q.op} ${q.value ?? ''}`);
  for (const b of r.conditions.body ?? []) parts.push(`body.${b.name} ${b.op} ${b.value ?? ''}`);
  if (r.conditions.expression) parts.push(r.conditions.expression);
  if (r.transition) parts.push(`${r.transition.scenario} · ${r.transition.from} → ${r.transition.to}`);
  return parts.join(' · ');
}

function Rules({ mock, canWrite }: { mock: Mock; canWrite: boolean }) {
  const rules = useGet('/mocks/{id}/rules', { path: { id: mock.id } });
  const invalidate = useInvalidate();
  const [editing, setEditing] = useState<MockRule | 'new' | null>(null);
  const [importing, setImporting] = useState(false);
  const [spec, setSpec] = useState<components["schemas"]["MockOpenAPI"]>();
  const list = rules.data ?? [];
  const exportSpec = async () => {
    try {
      setSpec(await call('get', '/mocks/{id}/openapi', { path: { id: mock.id } }));
    } catch (err) {
      toastError(err);
    }
  };
  const patch = async (r: MockRule, enabled: boolean) => {
    try {
      await call('patch', '/mocks/{id}/rules/{rule_id}', { baseline: r, path: { id: mock.id, rule_id: r.id }, body: { enabled } });
      invalidate('/mocks');
    } catch (err) {
      toastError(err);
    }
  };
  const remove = async (r: MockRule) => {
    if (!(await confirm({ title: 'Delete this rule?', body: `${r.method} ${r.path} will no longer be answered by this rule.`, label: 'Delete rule', danger: true }))) return;
    try {
      await call('delete', '/mocks/{id}/rules/{rule_id}', { baseline: r, path: { id: mock.id, rule_id: r.id } });
      invalidate('/mocks');
    } catch (err) {
      toastError(err);
    }
  };
  const reset = async () => {
    try {
      await call('post', '/mocks/{id}/reset', { path: { id: mock.id }, body: {} });
      invalidate('/mocks');
      toast('Default environment reset.');
    } catch (err) {
      toastError(err);
    }
  };
  return (
    <div className="content wide">
      <div className="row wrap">
        <span className="muted grow">Rules are tried from top to bottom; the first match answers. Order: priority, then path specificity, then number of conditions, then age.</span>
        <button className="btn" onClick={() => void exportSpec()}><FileDown /> Export OpenAPI</button>
        {canWrite && (
          <>
            <button className="btn" onClick={() => void reset()} title="Reset the default environment">
              <RotateCcw /> Reset sequences
            </button>
            <button className="btn" onClick={() => setImporting(true)}>
              <FileUp /> Import OpenAPI
            </button>
            <button className="btn primary" onClick={() => setEditing('new')}>
              <Plus /> New rule
            </button>
          </>
        )}
      </div>
      <div className="panel">
        {rules.isPending ? (
          <Loading />
        ) : list.length === 0 ? (
          <Empty title="No rules yet" action={canWrite ? <button className="btn primary" onClick={() => setEditing('new')}><Plus /> New rule</button> : undefined}>
            Without rules every request is answered with 404 and recorded. Add a rule, or import an OpenAPI document to mock a whole API at once.
          </Empty>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th className="tight">#</th>
                <th>Request</th>
                <th>Only when</th>
                <th>Responses</th>
                <th className="tight">Priority</th>
                <th className="tight">Hits</th>
                <th className="tight">On</th>
                <th className="tight"><span className="sr-only">Rule actions</span></th>
              </tr>
            </thead>
            <tbody>
              {list.map((r, i) => (
                <tr key={r.id} className={canWrite ? 'clickable' : ''} onClick={() => canWrite && setEditing(r)}>
                  <td className="tight faint num">{i + 1}</td>
                  <td>
                    <span className="row">
                      <Method method={r.method === '*' ? 'ANY' : r.method} />
                      {canWrite ? <button className="btn ghost sm mono" aria-label={`Edit rule ${r.method} ${r.path}`} onClick={(e) => { e.stopPropagation(); setEditing(r); }}>{r.path}</button> : <span className="mono">{r.path}</span>}
                      {r.name && <span className="muted truncate">{r.name}</span>}
                    </span>
                  </td>
                  <td className="mono muted truncate" style={{ maxWidth: 240 }}>{summarize(r)}</td>
                  <td>
                    <span className="row gap-4 wrap">
                      {(r.responses ?? []).map((resp, j) => (
                        <HttpStatus key={j} code={resp.status} />
                      ))}
                      {(r.responses ?? []).length > 1 && <span className="faint">{r.sequence_mode.replace('_', ' ')}</span>}
                      {(r.responses ?? []).some((x) => x.delay_ms) && <span className="badge">delay</span>}
                      {(r.responses ?? []).some((x) => x.fault && x.fault !== 'none') && <span className="badge red">fault</span>}
                    </span>
                  </td>
                  <td className="tight num">{r.priority}</td>
                  <td className="tight num">{r.hit_count}</td>
                  <td className="tight" onClick={(e) => e.stopPropagation()}>
                    <input type="checkbox" aria-label={`Rule ${r.method} ${r.path} enabled`} checked={r.enabled} disabled={!canWrite} onChange={(e) => void patch(r, e.target.checked)} style={{ accentColor: 'var(--ink)' }} />
                  </td>
                  <td className="tight" onClick={(e) => e.stopPropagation()}>
                    {canWrite && (
                      <button className="btn ghost icon sm" aria-label={`Delete rule ${r.method} ${r.path}`} onClick={() => void remove(r)}>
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
      <CodeBlock code={`curl -i '${mock.url}${list[0]?.path.replace(/\{[^}]+\}/g, '42').replace('/*', '/anything') ?? '/'}'`} />
      {editing && <RuleEditor mockId={mock.id} profile={mock.profile} rule={editing === 'new' ? undefined : editing} onClose={() => setEditing(null)} />}
      {spec && <Dialog title="Generated OpenAPI" wide onClose={() => setSpec(undefined)}>
        {spec.warnings?.map((warning, index) => <p className="notice amber" key={index}>{warning}</p>)}
        <CodeBlock code={JSON.stringify(spec.document, null, 2)} />
      </Dialog>}
      {importing && <ImportDialog mockId={mock.id} onClose={() => setImporting(false)} />}
    </div>
  );
}

function Verify({ mock }: { mock: Mock }) {
  const [method, setMethod] = useState('');
  const [path, setPath] = useState('');
  const [kind, setKind] = useState<'at_least' | 'exactly' | 'at_most'>('at_least');
  const [count, setCount] = useState(1);
  const [result, setResult] = useState<MockVerifyResult | null>(null);
  const [busy, setBusy] = useState(false);
  const run = async () => {
    setBusy(true);
    try {
      setResult(await call('post', '/mocks/{id}/verify', { path: { id: mock.id }, body: { method: method || undefined, path: path || undefined, [kind]: count } }));
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="content">
      <p className="muted">Check that your application called the mock as expected. The same check is available to tests through the API, the SDK (<code>mocks.verify</code>) and the CLI (<code>wrongendpoint mocks verify</code>), which exits with code 1 when it fails.</p>
      <div className="form-grid">
        <Field label="Method">
          {(id) => (
            <select id={id} className="select" value={method} onChange={(e) => setMethod(e.target.value)}>
              <option value="">Any</option>
              {['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((m) => (
                <option key={m}>{m}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Path pattern">{(id) => <input id={id} className="input mono" placeholder="/v1/charges or /users/{id}" value={path} onChange={(e) => setPath(e.target.value)} />}</Field>
        <Field label="Expectation">
          {(id) => (
            <div className="row">
              <select id={id} className="select" value={kind} onChange={(e) => setKind(e.target.value as typeof kind)}>
                <option value="at_least">At least</option>
                <option value="exactly">Exactly</option>
                <option value="at_most">At most</option>
              </select>
              <input className="input" style={{ width: 80 }} type="number" min={0} aria-label="Number of requests" value={count} onChange={(e) => setCount(Number(e.target.value))} />
            </div>
          )}
        </Field>
      </div>
      <div>
        <button className="btn primary" disabled={busy} onClick={() => void run()}>
          {busy && <Spinner />} Verify requests
        </button>
      </div>
      {result && (
        <div className={`notice ${result.passed ? 'green' : 'red'}`} role="status">
          <div className="col gap-4">
            <strong>{result.passed ? 'Passed' : 'Failed'}</strong>
            <span>
              {result.count} matching request{result.count === 1 ? '' : 's'}; expected {result.expected}. Inspected {result.examined} recorded request{result.examined === 1 ? '' : 's'}
              {result.incomplete ? ' (the newest 5000 only)' : ''}.
            </span>
            <span className="row wrap">
              {(result.event_ids ?? []).slice(0, 8).map((id) => (
                <Link key={id} className="link mono" to={`/app/mocks/${mock.id}/requests/${id}`}>
                  {id.slice(-8)}
                </Link>
              ))}
            </span>
          </div>
        </div>
      )}
    </div>
  );
}

function MockSettings({ mock: initial, canWrite }: { mock: Mock; canWrite: boolean }) {
  const invalidate = useInvalidate();
  const [mock, saved] = useState(initial);
  const [name, setName] = useState(mock.name);
  const patch = async (body: { name?: string; enabled?: boolean; record_requests?: boolean }, message: string) => {
    try {
      saved(await call('patch', '/mocks/{id}', { baseline: mock, path: { id: mock.id }, body }));
      invalidate('/mocks');
      toast(message);
    } catch (err) {
      toastError(err);
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: `Delete ${mock.name}?`, body: 'The mock, its rules and its recorded requests are removed permanently.', label: 'Delete mock', danger: true, requireText: mock.name }))) return;
    try {
      await call('delete', '/mocks/{id}', { baseline: mock, path: { id: mock.id } });
      invalidate('/mocks');
      navigate('/app/mocks');
    } catch (err) {
      toastError(err);
    }
  };
  const clear = async () => {
    if (!(await confirm({ title: 'Clear the request history?', body: 'All recorded requests of this mock are deleted and response sequences restart.', label: 'Clear history', danger: true }))) return;
    try {
      await call('post', '/mocks/{id}/reset', { path: { id: mock.id }, body: { delete_requests: true } });
      invalidate('/mocks', '/events');
      toast('History cleared.');
    } catch (err) {
      toastError(err);
    }
  };
  return (
    <div className="content">
      <Field label="Name">
        {(id) => (
          <div className="row">
            <input id={id} className="input" style={{ maxWidth: 320 }} disabled={!canWrite} value={name} onChange={(e) => setName(e.target.value)} />
            {canWrite && (
              <button className="btn" disabled={name === mock.name || !name.trim()} onClick={() => void patch({ name }, 'Saved.')}>
                Save
              </button>
            )}
          </div>
        )}
      </Field>
      <label className="check">
        <input type="checkbox" disabled={!canWrite} checked={mock.enabled} onChange={(e) => void patch({ enabled: e.target.checked }, e.target.checked ? 'The mock answers requests.' : 'The mock is disabled; requests get 503.')} /> Enabled
      </label>
      <label className="check">
        <input type="checkbox" disabled={!canWrite} checked={mock.record_requests} onChange={(e) => void patch({ record_requests: e.target.checked }, 'Saved.')} /> Record requests (needed for the request history and verification)
      </label>
      {canWrite && (
        <div className="row">
          <button className="btn" onClick={() => void clear()}>
            Clear request history
          </button>
          <button className="btn danger" onClick={() => void remove()}>
            <Trash2 /> Delete mock
          </button>
        </div>
      )}
    </div>
  );
}

function MockDetail({ id, tab, eventId }: { id: string; tab: string; eventId?: string }) {
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const q = useGet('/mocks/{id}', { path: { id } });
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const mock = q.data;
  return (
    <div className="page">
      <header className="page-head">
        <Link to="/app/mocks" className="btn ghost icon sm" aria-label="All mocks">
          <ArrowLeft />
        </Link>
        <div className="col grow" style={{ gap: 0 }}>
          <h1>
            {mock.name} {!mock.enabled && <span className="badge">disabled</span>}
          </h1>
          <span className="row gap-4 sub">
            <span className="mono truncate">{mock.url}</span>
            <CopyButton text={mock.url} label="Copy base URL" className="btn ghost icon sm" />
          </span>
        </div>
      </header>
      <Tabs
        label="Mock"
        value={tab}
        onChange={(t) => navigate(`/app/mocks/${id}/${t}`)}
        tabs={[
          { id: 'rules', label: <>Rules <span className="faint num">{mock.rule_count}</span></> },
          { id: 'requests', label: 'Requests' },
          { id: 'fixtures', label: 'Fixtures' },
          { id: 'verify', label: 'Verify' },
          { id: 'settings', label: 'Settings' },
        ]}
      />
      {tab === 'requests' ? (
        <div className="split grow" style={{ gridTemplateColumns: 'minmax(280px, 380px) minmax(0, 1fr)', minHeight: 0 }}>
          <section className="pane" aria-label="Recorded requests">
            <EventList
              mockId={id}
              selectedId={eventId}
              onSelect={(e) => navigate(`/app/mocks/${id}/requests/${e}`)}
              canWrite={canWrite}
              empty={
                <Empty icon={<Boxes />} title="No requests recorded">
                  Requests sent to the mock URL appear here, with the rule that answered them.
                </Empty>
              }
            />
          </section>
          <section className="pane" aria-label="Request inspector">
            {eventId ? <Inspector key={eventId} eventId={eventId} onDeleted={() => navigate(`/app/mocks/${id}/requests`)} /> : <Empty title="Select a request">Choose a recorded request to see what your application sent.</Empty>}
          </section>
        </div>
      ) : (
        <div className="page-body">
          {tab === 'rules' && <Rules mock={mock} canWrite={canWrite} />}
          {tab === 'verify' && <Verify mock={mock} />}
          {tab === 'fixtures' && <MockFixtures mock={mock} canWrite={canWrite} />}
          {tab === 'settings' && <MockSettings key={mock.id} mock={mock} canWrite={canWrite} />}
        </div>
      )}
    </div>
  );
}

export default function Mocks() {
  const { mock, tab = 'rules', event } = useParams('/app/mocks/:mock?/:tab?/:event?');
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const q = useGet('/mocks', { query: { limit: 200 } });
  const invalidate = useInvalidate();
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState('');
  const [profile, setProfile] = useState<Mock['profile']>('dynamic');
  if (mock) return <MockDetail key={mock} id={mock} tab={tab} eventId={event} />;
  const create = async () => {
    try {
      const m = await call('post', '/mocks', { body: { name, profile } });
      invalidate('/mocks');
      setCreating(false);
      setName('');
      setProfile('dynamic');
      navigate(`/app/mocks/${m.id}`);
    } catch (err) {
      toastError(err);
    }
  };
  const items = q.data?.items ?? [];
  const newButton = canWrite ? (
    <button className="btn primary" onClick={() => setCreating(true)}>
      <Plus /> New mock
    </button>
  ) : undefined;
  return (
    <Page title="Mocks" sub="Programmable HTTP endpoints that stand in for an API during development and integration tests." actions={newButton} wide>
      <div className="panel">
        {q.isPending ? (
          <Loading />
        ) : q.isError ? (
          <ErrorState error={q.error} />
        ) : items.length === 0 ? (
          <Empty icon={<Boxes />} title="No mocks yet" action={newButton}>
            Create a mock to get a base URL, then describe how it answers: by method and path, with path parameters, conditions, response sequences, latency and faults. No code is needed.
          </Empty>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Base URL</th>
                <th>Rules</th>
                <th>State</th>
              </tr>
            </thead>
            <tbody>
              {items.map((m) => (
                <tr key={m.id} className="clickable" onClick={() => navigate(`/app/mocks/${m.id}`)}>
                  <td>
                    <Link to={`/app/mocks/${m.id}`} onClick={(e) => e.stopPropagation()}><strong>{m.name}</strong></Link>
                  </td>
                  <td className="mono muted">{m.url}</td>
                  <td className="num">{m.rule_count}</td>
                  <td>{m.enabled ? <span className="badge green">enabled</span> : <span className="badge">disabled</span>}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {creating && (
        <Dialog
          title="New mock"
          onClose={() => setCreating(false)}
          footer={
            <>
              <button className="btn" onClick={() => setCreating(false)}>
                Cancel
              </button>
              <button className="btn primary" disabled={!name.trim()} onClick={() => void create()}>
                Create mock
              </button>
            </>
          }
        >
          <form
            onSubmit={(e) => {
              e.preventDefault();
              if (name.trim()) void create();
            }}
          >
            <Field label="Name" hint="For example the API it stands in for: Payments API.">
              {(id) => <input id={id} className="input" autoFocus value={name} maxLength={100} onChange={(e) => setName(e.target.value)} />}
            </Field>
            <Field label="Evaluation profile" hint="Strict uses pinned inputs. Dynamic allows time, random and UUID functions.">
              {id => <select id={id} className="select" value={profile} onChange={e => setProfile(e.target.value as Mock['profile'])}>
                <option value="dynamic">Dynamic</option>
                <option value="strict">Strict</option>
              </select>}
            </Field>
          </form>
        </Dialog>
      )}
    </Page>
  );
}

function MockFixtures({ mock, canWrite }: { mock: Mock; canWrite: boolean }) {
  const path = { id: mock.id };
  const fixtures = useGet('/mocks/{id}/fixtures', { path });
  const invalidate = useInvalidate();
  const [editing, setEditing] = useState<Fixture | 'new'>();
  const [busy, setBusy] = useState(false);
  const change = async (fixture: Fixture, remove: boolean) => {
    if (remove && !await confirm({ title: `Delete ${fixture.name}?`, body: 'Its URL and scenario state will be removed.', label: 'Delete fixture', danger: true })) return;
    const target = { ...path, fixture_id: fixture.id };
    setBusy(true);
    try {
      if (remove) await call('delete', '/mocks/{id}/fixtures/{fixture_id}', { path: target });
      else await call('post', '/mocks/{id}/fixtures/{fixture_id}/reset', { path: target });
      invalidate('/mocks');
      toast(remove ? 'Fixture deleted.' : 'Environment reset.');
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  return <div className="content wide">
    <div className="row wrap">
      <h2 className="grow">Environments</h2>
      <button className="btn" onClick={() => void fixtures.refetch()}>Refresh state</button>
      {canWrite && <button className="btn primary" onClick={() => setEditing('new')}><Plus /> New fixture</button>}
    </div>
    <p className="muted">{mock.profile === 'strict' ? 'Strict evaluation uses each environment’s pinned clock, ID and seed.' : 'Dynamic evaluation allows volatile functions.'} Each URL has independent sequences and scenario state. The default URL records requests when recording is enabled.</p>
    {fixtures.isPending ? <Loading /> : fixtures.isError ? <ErrorState error={fixtures.error} /> :
      (fixtures.data ?? []).map(f => <section key={f.id} className="panel" aria-label={f.name}>
        <div className="panel-head"><strong>{f.name}</strong></div>
        <div className="panel-body col">
          <div className="row"><code className="grow truncate">{f.url}</code><CopyButton text={f.url} label={`Copy ${f.name} URL`} /></div>
          {Object.entries(f.scenarios ?? {}).length ?
            <dl>{Object.entries(f.scenarios).map(([name, state]) => <div className="row wrap" key={name}><dt>{name}</dt><dd className="mono">{state}</dd></div>)}</dl> :
            <p className="muted">Scenarios are in their initial state.</p>}
          {canWrite && <div className="row wrap">
            <button className="btn" disabled={busy} onClick={() => void change(f, false)}><RotateCcw /> Reset {f.name}</button>
            {f.id !== mock.id && <>
              <button className="btn" onClick={() => setEditing(f)}>Edit {f.name}</button>
              <button className="btn danger" disabled={busy} onClick={() => void change(f, true)}>Delete {f.name}</button>
            </>}
          </div>}
        </div>
      </section>)}
    {editing && <FixtureEditor mockId={mock.id} fixture={editing === 'new' ? undefined : editing} close={() => setEditing(undefined)} />}
  </div>;
}

function FixtureEditor({ mockId, fixture, close }: { mockId: string; fixture?: Fixture; close: () => void }) {
  const [draft, setDraft] = useState<FixtureInput>({
    name: fixture?.name ?? '', pinned_clock: fixture?.pinned_clock ?? '2000-01-01T00:00:00Z', pinned_id: fixture?.pinned_id ?? '', seed: fixture?.seed ?? 0,
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  const save = async () => {
    setBusy(true);
    try {
      const path = { id: mockId };
      if (fixture) await call('put', '/mocks/{id}/fixtures/{fixture_id}', { path: { ...path, fixture_id: fixture.id }, body: draft });
      else await call('post', '/mocks/{id}/fixtures', { path, body: draft });
      invalidate('/mocks');
      toast(fixture ? 'Fixture saved.' : 'Fixture created.');
      close();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return <Dialog title={fixture ? 'Edit fixture' : 'New fixture'} onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !draft.name.trim() || !draft.pinned_id.trim()} onClick={() => void save()}>Save fixture</button>
  </>}>
    <Field label="Fixture name">{id => <input id={id} autoFocus className="input" value={draft.name} maxLength={100} onChange={e => setDraft({ ...draft, name: e.target.value })} />}</Field>
    <Field label="Pinned clock" hint="Use RFC 3339 with a time zone.">{id => <input id={id} className="input mono" value={draft.pinned_clock} onChange={e => setDraft({ ...draft, pinned_clock: e.target.value })} />}</Field>
    <Field label="Pinned ID">{id => <input id={id} className="input mono" value={draft.pinned_id} maxLength={100} onChange={e => setDraft({ ...draft, pinned_id: e.target.value })} />}</Field>
    <Field label="Seed">{id => <input id={id} className="input" type="number" min={-2147483648} max={2147483647} value={draft.seed} onChange={e => setDraft({ ...draft, seed: Number(e.target.value) })} />}</Field>
    {error && <p className="notice red" role="alert">{error}</p>}
  </Dialog>;
}
