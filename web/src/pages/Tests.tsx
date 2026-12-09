import TestSuites from '../components/TestSuites';
import { CheckCircle2, CircleSlash, FlaskConical, Play, Plus, Trash2, X, XCircle } from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, type Assertion, type SendResult, type TestCase, type TestRun, type TestRunRecovery, type TestSuiteResult } from '../api';
import { BodyView } from '../components/BodyView';
import { CodeBlock, Dialog, Empty, ErrorState, Field, HttpStatus, Loading, Spinner, Tabs, VerificationBadge, confirm, toast, toastError } from '../components/ui';
import { ago, dateTime, ms } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

const ASSERTION_TYPES: Array<{ value: Assertion['type']; label: string; name?: string; value_hint?: string; noValue?: boolean }> = [
  { value: 'status', label: 'Status code', value_hint: '200 or 2xx' },
  { value: 'header', label: 'Response header', name: 'Header name', value_hint: 'expected value' },
  { value: 'body_json', label: 'JSON body field', name: 'JSON path', value_hint: 'expected value' },
  { value: 'body_contains', label: 'Body contains', value_hint: 'text' },
  { value: 'response_time', label: 'Response time (ms)', value_hint: '500' },
  { value: 'verification', label: 'Signature outcome (endpoint)', value_hint: 'valid' },
  { value: 'schema_valid', label: 'Body matches endpoint schema', noValue: true },
  { value: 'deliveries', label: 'Deliveries scheduled (endpoint)', value_hint: '1' },
];
const OPS = ['equals', 'not_equals', 'contains', 'not_contains', 'prefix', 'suffix', 'regex', 'exists', 'not_exists', 'gt', 'gte', 'lt', 'lte', 'in'] as const;

function hasProtectedHistory(t: TestCase) {
  return t.capture_input === 'unknown' || t.capture_input === 'original';
}

function StatusIcon({ status, protectedHistory = false }: { status?: string; protectedHistory?: boolean }) {
  if (status === 'passed') return <CheckCircle2 size={15} style={{ color: 'var(--green)' }} aria-label="passed" />;
  if (status === 'failed') return <XCircle size={15} style={{ color: 'var(--red)' }} aria-label="failed" />;
  if (status === 'error') return <CircleSlash size={15} style={{ color: 'var(--amber)' }} aria-label="error" />;
  return <span className="dot" aria-label={protectedHistory ? 'protected history' : 'not run'} />;
}

function RunResult({ run }: { run: TestRun }) {
  return (
    <div className="panel">
      <div className="panel-head">
        <StatusIcon status={run.status} />
        <h2 className="grow" style={{ textTransform: 'capitalize' }}>
          {run.status}
        </h2>
        <span className="muted">
          {run.runner === 'cli' ? 'run by the CLI' : 'run on the server'} · {run.target_label}{!run.response_protected && ` · ${ms(run.duration_ms)}`} · {ago(run.created_at)}
        </span>
      </div>
      {run.error && (
        <div className="pad" style={{ color: 'var(--red)' }}>
          {run.error}
        </div>
      )}
      {(run.results ?? []).length > 0 && (
        <table className="table">
          <tbody>
            {(run.results ?? []).map((r, i) => (
              <tr key={i}>
                <td className="tight">{r.skipped ? <span className="badge">skipped</span> : <StatusIcon status={r.passed ? 'passed' : 'failed'} />}</td>
                <td>
                  <span className="mono">
                    {r.assertion.type}
                    {r.assertion.name ? ` ${r.assertion.name}` : ''} {r.assertion.op ?? ''} {r.assertion.value ?? ''}
                  </span>
                </td>
                <td className="muted">{r.passed ? (r.actual ? `actual: ${r.actual}` : '') : r.message}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {run.response && (
        <>
          <div className="row pad" style={{ borderTop: '1px solid var(--border)', paddingTop: 8, paddingBottom: 8 }}>
            <span className="label">Response</span>
            <HttpStatus code={run.response.status} />
            <span className="muted num">{ms(run.response.duration_ms)}</span>
            <span className="grow" />
            {run.response.event_id && (
              <Link className="link" to={`/app/events/${run.response.event_id}`}>
                Open the recorded event
              </Link>
            )}
          </div>
          {run.response.body.size > 0 && (
            <div style={{ maxHeight: 220, display: 'flex', flexDirection: 'column', borderTop: '1px solid var(--border)' }}>
              <BodyView compact body={run.response.body} />
            </div>
          )}
        </>
      )}
    </div>
  );
}

function CaseEditor({ testCase: initial, onClose }: { testCase?: TestCase; onClose: () => void }) {
  const invalidate = useInvalidate();
  const endpoints = useGet('/endpoints', { query: { limit: 200 } });
  const mocks = useGet('/mocks', { query: { limit: 200 } });
  const destinations = useGet('/destinations', { query: { limit: 200 } });
  const [testCase] = useState(initial);
  const [name, setName] = useState(testCase?.name ?? '');
  const [type, setType] = useState(testCase?.target.type ?? 'endpoint');
  const [targetId, setTargetId] = useState(testCase?.target.id ?? '');
  const [url, setUrl] = useState(testCase?.target.url ?? 'http://localhost:3000/webhooks');
  const [method, setMethod] = useState(testCase?.request.method ?? 'POST');
  const [path, setPath] = useState(testCase?.request.path ?? '');
  const [query, setQuery] = useState(testCase?.request.query ?? '');
  const [headers, setHeaders] = useState((testCase?.request.headers ?? [{ name: 'Content-Type', value: 'application/json' }]).map((h) => `${h.name}: ${h.value}`).join('\n'));
  const [body, setBody] = useState(testCase?.request.body ?? '{\n  "hello": "world"\n}');
  const [sign, setSign] = useState(!!testCase?.signing);
  const [assertions, setAssertions] = useState<Assertion[]>(testCase?.assertions ?? [{ type: 'status', op: 'equals', value: '2xx' }]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const options = type === 'endpoint' ? endpoints.data?.items : type === 'mock' ? mocks.data?.items : type === 'destination' ? destinations.data?.items : [];
  const setA = (i: number, patch: Partial<Assertion>) => setAssertions(assertions.map((a, j) => (j === i ? { ...a, ...patch } : a)));

  const save = async () => {
    setBusy(true);
    setError('');
    const reqHeaders = headers.split('\n').map((l) => l.trim()).filter(Boolean).map((l) => {
      const i = l.indexOf(':');
      return { name: l.slice(0, i).trim(), value: l.slice(i + 1).trim() };
    });
    const payload = {
      name,
      target: type === 'url' ? { type, url } : { type, id: targetId },
      request: { method, path: path || undefined, query: query || undefined, headers: reqHeaders, body, body_encoding: testCase?.request.body_encoding },
      signing: sign && type === 'endpoint' ? { provider: 'none' as const, use_endpoint_policy: true } : testCase?.signing && type === 'endpoint' ? { provider: 'none' as const } : undefined,
      assertions: assertions.map((a) => ({ ...a, name: a.name || undefined, value: a.value || undefined, op: a.op || undefined })),
    };
    try {
      const keepProtectedAssertions = testCase?.capture_input === 'unknown' && assertions.length === 0;
      const saved = testCase
        ? await call('patch', '/test-cases/{id}', {
            baseline: testCase,
            path: { id: testCase.id },
            body: { ...payload, assertions: keepProtectedAssertions ? undefined : payload.assertions },
          })
        : await call('post', '/test-cases', { body: payload });
      invalidate('/test-cases');
      toast(testCase ? 'Test case saved.' : 'Test case created.');
      onClose();
      navigate(`/app/tests/cases/${saved.id}`);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      title={testCase ? 'Edit test case' : 'New test case'}
      wide
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !name.trim() || (type !== 'url' && !targetId)} onClick={() => void save()}>
            {busy && <Spinner />} Save
          </button>
        </>
      }
    >
      <Field label="Name">{(id) => <input id={id} className="input" autoFocus={!testCase} value={name} maxLength={200} onChange={(e) => setName(e.target.value)} placeholder="Paid invoice is accepted and routed" />}</Field>
      <div className="form-grid">
        <Field label="Target">
          {(id) => (
            <select id={id} className="select" value={type} onChange={(e) => { setType(e.target.value as typeof type); setTargetId(''); }}>
              <option value="endpoint">Endpoint (ingest pipeline)</option>
              <option value="mock">Mock</option>
              <option value="destination">Destination</option>
              <option value="url">URL on your machine (CLI)</option>
            </select>
          )}
        </Field>
        {type === 'url' ? (
          <Field label="URL" hint="Run with: wrongendpoint test run">{(id) => <input id={id} className="input mono" value={url} onChange={(e) => setUrl(e.target.value)} />}</Field>
        ) : (
          <Field label={type === 'endpoint' ? 'Endpoint' : type === 'mock' ? 'Mock' : 'Destination'}>
            {(id) => (
              <select id={id} className="select" value={targetId} onChange={(e) => setTargetId(e.target.value)}>
                <option value="">Select…</option>
                {(options ?? []).map((o) => (
                  <option key={o.id} value={o.id}>
                    {o.name}
                  </option>
                ))}
              </select>
            )}
          </Field>
        )}
      </div>
      <h3>Request</h3>
      <div className="form-grid">
        <Field label="Method">
          {(id) => (
            <select id={id} className="select" value={method} onChange={(e) => setMethod(e.target.value)}>
              {['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((m) => (
                <option key={m}>{m}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Path">{(id) => <input id={id} className="input mono" placeholder="/" value={path} onChange={(e) => setPath(e.target.value)} />}</Field>
        <Field label="Query string">{(id) => <input id={id} className="input mono" placeholder={'a=1&b=2'} value={query} onChange={(e) => setQuery(e.target.value)} />}</Field>
      </div>
      <Field label="Headers" hint="One per line, Name: value.">{(id) => <textarea id={id} className="textarea mono" rows={2} spellCheck={false} value={headers} onChange={(e) => setHeaders(e.target.value)} />}</Field>
      <Field label="Body">{(id) => <textarea id={id} className="textarea mono" rows={6} spellCheck={false} value={body} onChange={(e) => setBody(e.target.value)} />}</Field>
      {type === 'endpoint' && (
        <label className="check">
          <input type="checkbox" checked={sign} onChange={(e) => setSign(e.target.checked)} /> Sign each run with the endpoint's verification policy and secret (signatures are computed fresh, so the test does not expire)
        </label>
      )}
      <div className="row">
        <h3 className="grow">{testCase?.capture_input === 'unknown' ? 'Replace protected assertions' : 'Assertions'}</h3>
        <button className="btn sm" onClick={() => setAssertions([...assertions, { type: 'body_json', name: '', op: 'equals', value: '' }])}>
          <Plus /> Add assertion
        </button>
      </div>
      {assertions.map((a, i) => {
        const meta = ASSERTION_TYPES.find((t) => t.value === a.type);
        return (
          <div key={i} className="row wrap">
            <select className="select" style={{ width: 220 }} aria-label="Assertion type" value={a.type} onChange={(e) => setA(i, { type: e.target.value as Assertion['type'] })}>
              {ASSERTION_TYPES.map((t) => (
                <option key={t.value} value={t.value}>
                  {t.label}
                </option>
              ))}
            </select>
            {meta?.name && <input className="input mono" style={{ width: 170 }} placeholder={meta.name} aria-label={meta.name} value={a.name ?? ''} onChange={(e) => setA(i, { name: e.target.value })} />}
            {!meta?.noValue && (
              <>
                <select className="select" style={{ width: 120 }} aria-label="Operator" value={a.op ?? 'equals'} onChange={(e) => setA(i, { op: e.target.value as Assertion['op'] })}>
                  {OPS.map((o) => (
                    <option key={o}>{o}</option>
                  ))}
                </select>
                <input className="input mono grow" style={{ minWidth: 120 }} placeholder={meta?.value_hint} aria-label="Expected value" value={a.value ?? ''} onChange={(e) => setA(i, { value: e.target.value })} />
              </>
            )}
            <button className="btn ghost icon" aria-label="Remove assertion" onClick={() => setAssertions(assertions.filter((_, j) => j !== i))}>
              <X />
            </button>
          </div>
        );
      })}
      {error && (
        <div className="notice red" role="alert">
          {error}
        </div>
      )}
    </Dialog>
  );
}

function CaseDetail({ id, canWrite }: { id: string; canWrite: boolean }) {
  const q = useGet('/test-cases/{id}', { path: { id } });
  const runs = useGet('/test-runs', { query: { test_case_id: id, limit: 10 } });
  const [revealedHistory, setRevealedHistory] = useState<TestRun[] | null>(null);
  const invalidate = useInvalidate();
  const [busy, setBusy] = useState(false);
  const [editing, setEditing] = useState(false);
  const [latest, setLatest] = useState<TestRun | TestRunRecovery | null>(null);
  useEffect(() => setLatest(null), [id]);
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const t = q.data;
  const run = async () => {
    setBusy(true);
    try {
      setLatest(await call('post', '/test-cases/{id}/run', { path: { id }, body: {} }));
      setRevealedHistory(null);
      invalidate('/test-cases', '/test-runs');
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: `Delete "${t.name}"?`, body: 'The test case and its run history are removed.', label: 'Delete test case', danger: true }))) return;
    try {
      await call('delete', '/test-cases/{id}', { baseline: t, path: { id } });
      invalidate('/test-cases');
      navigate('/app/tests/cases');
    } catch (err) {
      toastError(err);
    }
  };
  const protectedHistory = hasProtectedHistory(t);
  const history = revealedHistory ?? runs.data?.items ?? [];
  const recovery = latest && !('status' in latest) ? latest.receiver_operation : null;
  const shown = latest && 'status' in latest ? latest : t.last_run ?? history[0];
  const revealHistory = async () => {
    setBusy(true);
    try {
      const page = await call('get', '/test-runs', { query: { test_case_id: id, limit: 10, reveal: true } });
      setRevealedHistory(page.items ?? []);
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="content">
      <div className="row wrap">
        <h2 className="grow">{t.name}</h2>
        {canWrite && (
          <>
            <button className="btn primary" disabled={busy || t.target.type === 'url'} onClick={() => void run()} title={t.target.type === 'url' ? 'Tests with a URL target run from the CLI' : undefined}>
              {busy ? <Spinner /> : <Play />} Run
            </button>
            <button className="btn" onClick={() => setEditing(true)}>
              Edit
            </button>
            <button className="btn ghost icon" aria-label="Delete test case" onClick={() => void remove()}>
              <Trash2 />
            </button>
          </>
        )}
      </div>
      {t.description && <p className="muted">{t.description}</p>}
      <div className="kv panel">
        <div className="k">Target</div>
        <div className="v">{t.target.type === 'url' ? t.target.url : `${t.target.type} ${t.target.id}`}</div>
        <div className="k">Request</div>
        <div className="v">
          {t.request.method} {t.request.path || '/'}
          {t.request.query ? `?${t.request.query}` : ''} · {(t.request.headers ?? []).length} headers · {(t.request.body ?? '').length} bytes
        </div>
        <div className="k">Signing</div>
        <div className="v">{t.signing ? (t.signing.use_endpoint_policy ? 'endpoint policy, signed on every run' : t.signing.provider) : 'none'}</div>
        <div className="k">Assertions</div>
        <div className="v">{t.capture_input === 'unknown' ? 'Protected' : (t.assertions ?? []).map((a) => `${a.type}${a.name ? ` ${a.name}` : ''} ${a.op ?? ''} ${a.value ?? ''}`.trim()).join('\n') || 'none'}</div>
        {t.source_event_id && (
          <>
            <div className="k">Created from</div>
            <div className="v">
              <Link className="link" to={`/app/events/${t.source_event_id}`}>
                event {t.source_event_id.slice(-12)}
              </Link>
            </div>
          </>
        )}
      </div>
      {t.target.type === 'url' && (
        <div className="col gap-4">
          <span className="muted">This test targets a service on your machine. Run it with the CLI; results are reported back here.</span>
          <CodeBlock code={`wrongendpoint test run ${t.id}`} />
        </div>
      )}
      {t.target.type !== 'url' && (
        <div className="col gap-4">
          <span className="muted">Run the same request against a local service, or in CI:</span>
          <CodeBlock code={`wrongendpoint test run ${t.id} --target-url http://localhost:3000/webhooks${t.signing ? ' --secret "$SIGNING_SECRET"' : ''}\nwrongendpoint test run --all --format junit > wrongendpoint.xml`} />
        </div>
      )}
      {protectedHistory && revealedHistory === null && (
        <div className="notice">
          Run history contains original capture diagnostics.
          {canWrite && <button className="btn sm" disabled={busy} onClick={() => void revealHistory()}>Reveal run history (audited)</button>}
        </div>
      )}
      {recovery ? (
        <div className="notice amber" role="status">
          <span>Test result unavailable. Receiver operation {recovery.status}.</span>
          <span className="mono" style={{ overflowWrap: 'anywhere' }}>{recovery.id}</span>
        </div>
      ) : shown ? <RunResult run={shown} /> : (!protectedHistory || revealedHistory !== null) && <div className="notice">This test has not been run yet.</div>}
      {history.length > 1 && (
        <div className="panel">
          <div className="panel-head">
            <h2>History</h2>
          </div>
          <table className="table">
            <tbody>
              {history.map((r) => (
                <tr key={r.id} className="clickable" onClick={() => setLatest(r)}>
                  <td className="tight">
                    <StatusIcon status={r.status} />
                  </td>
                  <td><button className="btn ghost sm" onClick={(e) => { e.stopPropagation(); setLatest(r); }}>{r.status}</button></td>
                  <td className="muted">{r.runner}</td>
                  <td className="muted num">{r.response_protected ? 'Withheld' : ms(r.duration_ms)}</td>
                  <td className="muted">{r.actor_label}</td>
                  <td className="muted tight">{dateTime(r.created_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing && <CaseEditor testCase={t} onClose={() => setEditing(false)} />}
    </div>
  );
}

function Cases({ selected, canWrite }: { selected?: string; canWrite: boolean }) {
  const q = useGet('/test-cases', { query: { limit: 200 } });
  const invalidate = useInvalidate();
  const [creating, setCreating] = useState(false);
  const [suite, setSuite] = useState<TestSuiteResult | null>(null);
  const [busy, setBusy] = useState(false);
  const items = q.data?.items ?? [];
  const summarize = (result: TestSuiteResult) => {
    const recovered = result.recoveries?.length ?? 0;
    return `${result.passed} passed, ${result.failed} failed, ${result.errors} errors${recovered ? `, ${recovered} results unavailable` : ''}`;
  };
  const runAll = async () => {
    setBusy(true);
    try {
      const res = await call('post', '/test-runs', { body: {} });
      setSuite(res);
      invalidate('/test-cases', '/test-runs');
      toast(`${summarize(res)}.`, res.status === 'passed' ? 'ok' : 'error');
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="split grow" style={{ gridTemplateColumns: 'minmax(260px, 360px) minmax(0, 1fr)', minHeight: 0 }}>
      <section className="pane" aria-label="Test cases">
        <div className="toolbar">
          <span className="grow muted num">
            {items.length} test case{items.length === 1 ? '' : 's'}
          </span>
          {canWrite && (
            <>
              <button className="btn sm" disabled={busy || items.length === 0} onClick={() => void runAll()}>
                {busy ? <Spinner /> : <Play />} Run all
              </button>
              <button className="btn sm primary" onClick={() => setCreating(true)}>
                <Plus /> New
              </button>
            </>
          )}
        </div>
        {suite && (
          <div className={`banner ${suite.status === 'passed' ? 'blue' : suite.status === 'failed' ? 'red' : ''}`} role="status">
            Suite {suite.status}. {summarize(suite)}{!suite.recoveries?.length && !suite.runs?.some((run) => run.response_protected) && ` in ${ms(suite.duration_ms)}`}
          </div>
        )}
        <div className="pane-scroll">
          {q.isPending ? (
            <Loading />
          ) : q.isError ? (
            <ErrorState error={q.error} />
          ) : items.length === 0 ? (
            <Empty icon={<FlaskConical />} title="No test cases yet">
              Save a request with assertions, or open a captured event and choose “Save as test case” to turn real traffic into a repeatable test.
            </Empty>
          ) : (
            items.map((t) => (
              <Link key={t.id} to={`/app/tests/cases/${t.id}`} className="list-row" style={{ height: 44 }} aria-current={t.id === selected ? 'page' : undefined}>
                <StatusIcon status={t.last_run?.status} protectedHistory={hasProtectedHistory(t)} />
                <span className="col grow" style={{ gap: 0 }}>
                  <span className="truncate">
                    <strong>{t.name}</strong>
                  </span>
                  <span className="faint truncate" style={{ fontSize: 11 }}>
                    {t.target.type} · {t.capture_input === 'unknown' ? 'protected assertions' : `${t.assertions?.length ?? 0} assertions`}{t.last_run ? ` · ${ago(t.last_run.created_at)}` : hasProtectedHistory(t) ? ' · protected history' : ' · never run'}
                  </span>
                </span>
              </Link>
            ))
          )}
        </div>
      </section>
      <section className="pane" aria-label="Test case">
        <div className="pane-scroll" tabIndex={0} role="region" aria-label="Test case detail">{selected ? <CaseDetail key={selected} id={selected} canWrite={canWrite} /> : <Empty title="Select a test case">Choose a test to see its request, assertions and results.</Empty>}</div>
      </section>
      {creating && <CaseEditor onClose={() => setCreating(false)} />}
    </div>
  );
}

function Compose({ canWrite }: { canWrite: boolean }) {
  const templates = useGet('/templates');
  const endpoints = useGet('/endpoints', { query: { limit: 200 } });
  const [templateId, setTemplateId] = useState('');
  const [endpointId, setEndpointId] = useState('');
  const [method, setMethod] = useState('POST');
  const [path, setPath] = useState('');
  const [headers, setHeaders] = useState('Content-Type: application/json');
  const [body, setBody] = useState('{\n  "hello": "world"\n}');
  const [signing, setSigning] = useState<'none' | 'endpoint' | 'custom'>('none');
  const [provider, setProvider] = useState('github');
  const [secret, setSecret] = useState('');
  const [past, setPast] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<SendResult | null>(null);
  const [error, setError] = useState('');
  const byProvider = useMemo(() => {
    const groups = new Map<string, NonNullable<typeof templates.data>>();
    for (const t of templates.data ?? []) groups.set(t.provider, [...(groups.get(t.provider) ?? []), t]);
    return groups;
  }, [templates.data]);
  const endpoint = endpoints.data?.items?.find((e) => e.id === endpointId);

  const pick = (id: string) => {
    setTemplateId(id);
    const t = templates.data?.find((x) => x.id === id);
    if (!t) return;
    setMethod(t.method);
    setBody(t.body);
    setHeaders((t.headers ?? []).map((h) => `${h.name}: ${h.value}`).join('\n'));
    if (t.provider !== 'generic') setProvider(t.provider);
  };
  const send = async () => {
    setBusy(true);
    setError('');
    setResult(null);
    try {
      const hs = headers.split('\n').map((l) => l.trim()).filter(Boolean).map((l) => {
        const i = l.indexOf(':');
        return { name: l.slice(0, i).trim(), value: l.slice(i + 1).trim() };
      });
      const timestamp = past ? new Date(Date.now() - 2 * 3600 * 1000).toISOString() : undefined;
      const sign = signing === 'endpoint' ? { provider: 'none' as const, use_endpoint_policy: true, timestamp } : signing === 'custom' ? { provider: provider as 'github', secret, timestamp } : undefined;
      setResult(await call('post', '/endpoints/{id}/send', { path: { id: endpointId }, body: { method, path: path || undefined, headers: hs, body, signing: sign } }));
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="page-body">
      <div className="content">
        <p className="muted">Send a synthetic event to one of your endpoints through the real ingest pipeline: verification, schema validation, routing and storage. All sample payloads are invented data.</p>
        <div className="form-grid">
          <Field label="Sample payload">
            {(id) => (
              <select id={id} className="select" value={templateId} onChange={(e) => pick(e.target.value)}>
                <option value="">Custom request</option>
                {[...byProvider.entries()].map(([p, list]) => (
                  <optgroup key={p} label={p.replace('_', ' ')}>
                    {list.map((t) => (
                      <option key={t.id} value={t.id}>
                        {t.name}
                      </option>
                    ))}
                  </optgroup>
                ))}
              </select>
            )}
          </Field>
          <Field label="Send to endpoint">
            {(id) => (
              <select id={id} className="select" value={endpointId} onChange={(e) => setEndpointId(e.target.value)}>
                <option value="">Select…</option>
                {endpoints.data?.items?.map((e) => (
                  <option key={e.id} value={e.id}>
                    {e.name}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
        <div className="form-grid">
          <Field label="Method">
            {(id) => (
              <select id={id} className="select" value={method} onChange={(e) => setMethod(e.target.value)}>
                {['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((m) => (
                  <option key={m}>{m}</option>
                ))}
              </select>
            )}
          </Field>
          <Field label="Path below the endpoint URL">{(id) => <input id={id} className="input mono" placeholder="/" value={path} onChange={(e) => setPath(e.target.value)} />}</Field>
        </div>
        <Field label="Headers">{(id) => <textarea id={id} className="textarea mono" rows={3} spellCheck={false} value={headers} onChange={(e) => setHeaders(e.target.value)} />}</Field>
        <Field label="Body">{(id) => <textarea id={id} className="textarea mono" rows={10} spellCheck={false} value={body} onChange={(e) => setBody(e.target.value)} />}</Field>
        <div className="form-grid">
          <Field label="Signature">
            {(id) => (
              <select id={id} className="select" value={signing} onChange={(e) => setSigning(e.target.value as typeof signing)}>
                <option value="none">Do not sign</option>
                <option value="endpoint" disabled={!endpoint || ['none','discord','sendgrid'].includes(endpoint.verification.provider)}>
                  Sign with the endpoint's policy and secret
                </option>
                <option value="custom">Sign with a secret I enter</option>
              </select>
            )}
          </Field>
          {signing === 'custom' && (
            <>
              <Field label="Provider">
                {(id) => (
                  <select id={id} className="select" value={provider} onChange={(e) => setProvider(e.target.value)}>
                    <option value="github">GitHub</option>
                    <option value="stripe">Stripe</option>
                    <option value="shopify">Shopify</option>
                    <option value="standard_webhooks">Standard Webhooks</option>
                    {['Slack','Twilio','Paddle','Square'].map(name=><option key={name} value={name.toLowerCase()}>{name}</option>)}
                  </select>
                )}
              </Field>
              <Field label="Secret" hint="Use a wrong secret to see how an invalid signature is reported.">
                {(id) => <input id={id} className="input mono" type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} />}
              </Field>
            </>
          )}
        </div>
        {signing !== 'none' && (
          <label className="check">
            <input type="checkbox" checked={past} onChange={(e) => setPast(e.target.checked)} /> Sign with a timestamp two hours in the past (to test expiry handling)
          </label>
        )}
        <div className="row">
          <button className="btn primary" disabled={!canWrite || busy || !endpointId} onClick={() => void send()}>
            {busy && <Spinner />} Send event
          </button>
          {!canWrite && <span className="muted">Your role is read-only.</span>}
        </div>
        {error && (
          <div className="notice red" role="alert">
            {error}
          </div>
        )}
        {result && (
          <div className="notice green" role="status">
            <div className="col gap-4">
              <span className="row wrap">
                <strong>Event captured.</strong> Response <HttpStatus code={result.response_status} /> <VerificationBadge status={result.verification_status} /> {result.route_count} deliver{result.route_count === 1 ? 'y' : 'ies'} scheduled
              </span>
              <Link className="link" to={`/app/events/${result.event_id}`}>
                Open the event in the inspector
              </Link>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function Tools() {
  const [provider, setProvider] = useState('github');
  const [secret, setSecret] = useState('');
  const [payload, setPayload] = useState('{"hello":"world"}');
  const [notificationURL, setNotificationURL]=useState('');
  const [media, setMedia]=useState('application/x-www-form-urlencoded');
  const [sig, setSig] = useState<Array<{ name: string; value: string }> | null>(null);
  const [schema, setSchema] = useState('{\n  "type": "object",\n  "required": ["id"],\n  "properties": { "id": { "type": "string" } }\n}');
  const [doc, setDoc] = useState('{\n  "id": 42\n}');
  const [validation, setValidation] = useState<{ valid: boolean; errors: string[] | null } | null>(null);
  const [error, setError] = useState('');
  const sign = async () => {
    setError('');
    try {
      setSig((await call('post', '/signatures', { body: { signing: { provider: provider as 'github', secret }, body: payload,url:notificationURL,content_type:media } })).headers ?? []);
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  const validate = async () => {
    setError('');
    try {
      setValidation(await call('post', '/schema/validate', { body: { schema: JSON.parse(schema), document: JSON.parse(doc) } }));
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  return (
    <div className="page-body">
      <div className="content">
        {error && (
          <div className="notice red" role="alert">
            {error}
          </div>
        )}
        <div className="panel">
          <div className="panel-head">
            <h2>Signature generator</h2>
          </div>
          <div className="panel-body col">
            <p className="muted">Compute the headers a provider would attach, for a secret you supply — for example to call a service on your machine with curl. Stored endpoint secrets are never used here. The CLI does the same offline: <code>wrongendpoint sign</code>.</p>
            <div className="form-grid">
              <Field label="Provider">
                {(id) => (
                  <select id={id} className="select" value={provider} onChange={(e) => setProvider(e.target.value)}>
                    <option value="github">GitHub</option>
                    <option value="stripe">Stripe</option>
                    <option value="shopify">Shopify</option>
                    <option value="standard_webhooks">Standard Webhooks</option>
                    {['Slack','Twilio','Paddle','Square'].map(name=><option key={name} value={name.toLowerCase()}>{name}</option>)}
                  </select>
                )}
              </Field>
              {(provider==='square'||provider==='twilio')&&<Field label="Notification URL">{id=><input id={id} className="input" value={notificationURL} onChange={e=>setNotificationURL(e.target.value)}/>}</Field>}
              {provider==='twilio'&&<Field label="Payload type">{id=><select id={id} className="select" value={media} onChange={e=>setMedia(e.target.value)}><option>application/x-www-form-urlencoded</option><option>application/json</option></select>}</Field>}
              <Field label="Secret">{(id) => <input id={id} className="input mono" type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} />}</Field>
            </div>
            <Field label="Payload (signed byte for byte)">{(id) => <textarea id={id} className="textarea mono" rows={4} spellCheck={false} value={payload} onChange={(e) => setPayload(e.target.value)} />}</Field>
            <div>
              <button className="btn" disabled={!secret} onClick={() => void sign()}>
                Generate
              </button>
            </div>
            {sig && <CodeBlock code={sig.map((h) => `${h.name}: ${h.value}`).join('\n')} />}
          </div>
        </div>
        <div className="panel">
          <div className="panel-head">
            <h2>JSON Schema validator</h2>
          </div>
          <div className="panel-body col">
            <div className="form-grid">
              <Field label="Schema (draft 2020-12)">{(id) => <textarea id={id} className="textarea mono" rows={8} spellCheck={false} value={schema} onChange={(e) => setSchema(e.target.value)} />}</Field>
              <Field label="Document">{(id) => <textarea id={id} className="textarea mono" rows={8} spellCheck={false} value={doc} onChange={(e) => setDoc(e.target.value)} />}</Field>
            </div>
            <div>
              <button className="btn" onClick={() => void validate()}>
                Validate
              </button>
            </div>
            {validation && (
              <div className={`notice ${validation.valid ? 'green' : 'red'}`} role="status">
                <div className="col gap-4">
                  <strong>{validation.valid ? 'Valid' : 'Not valid'}</strong>
                  {(validation.errors ?? []).map((e, i) => (
                    <span key={i} className="mono">
                      {e}
                    </span>
                  ))}
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

function Runs() {
  const q = useGet('/test-runs', { query: { limit: 100 } });
  const items = q.data?.items ?? [];
  return (
    <div className="page-body">
      {q.isPending ? (
        <Loading />
      ) : items.length === 0 ? (
        <Empty title="No visible test runs">Open a test case to view its protected run history.</Empty>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th className="tight"><span className="sr-only">Result</span></th>
              <th>Test</th>
              <th>Target</th>
              <th>Runner</th>
              <th>Duration</th>
              <th>By</th>
              <th>When</th>
            </tr>
          </thead>
          <tbody>
            {items.map((r) => (
              <tr key={r.id} className="clickable" onClick={() => r.test_case_id && navigate(`/app/tests/cases/${r.test_case_id}`)}>
                <td className="tight">
                  <StatusIcon status={r.status} />
                </td>
                <td>
                  {r.test_case_id ? <Link to={`/app/tests/cases/${r.test_case_id}`} onClick={(e) => e.stopPropagation()}><strong>{r.test_name}</strong></Link> : <strong>{r.test_name}</strong>}
                  {r.error && <div className="muted truncate" style={{ maxWidth: 360 }}>{r.error}</div>}
                </td>
                <td className="muted">{r.target_label}</td>
                <td className="muted">{r.runner}</td>
                <td className="num muted">{r.response_protected ? 'Withheld' : ms(r.duration_ms)}</td>
                <td className="muted">{r.actor_label}</td>
                <td className="muted tight">{dateTime(r.created_at)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

export default function Tests() {
  const { tab = 'cases', id } = useParams('/app/tests/:tab?/:id?');
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  return (
    <div className="page">
      <header className="page-head">
        <div className="col grow" style={{ gap: 0 }}>
          <h1>Tests</h1>
          <span className="sub">Sample events, signing, and saved integration tests with assertions. Results are machine-readable for CI.</span>
        </div>
      </header>
      <Tabs
        label="Testing tools"
        value={tab}
        onChange={(t) => navigate(`/app/tests/${t}`)}
        tabs={[
          { id: 'cases', label: 'Test cases' },
          { id: 'suites', label: 'Integration suites' },
          { id: 'send', label: 'Send event' },
          { id: 'runs', label: 'Run history' },
          { id: 'tools', label: 'Signature & schema tools' },
        ]}
      />
      {tab === 'cases' && <Cases selected={id} canWrite={canWrite} />}
      {tab === 'suites' && <TestSuites selected={id} canWrite={canWrite} canApprove={atLeast(ws, 'admin')} />}
      {tab === 'send' && <Compose canWrite={canWrite} />}
      {tab === 'runs' && <Runs />}
      {tab === 'tools' && <Tools />}
    </div>
  );
}
