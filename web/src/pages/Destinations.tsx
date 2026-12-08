import { CheckCircle2, CircleAlert, Pause, Play, Plus, Send, ShieldCheck, Target, X } from 'lucide-react';
import { useEffect, useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, type Destination } from '../api';
import { BodyView } from '../components/BodyView';
import { CodeBlock, Dialog, Empty, ErrorState, Field, HealthBadge, HttpStatus, Loading, Spinner, confirm, toast, toastError } from '../components/ui';
import { ago, dateTime, ms } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useSession, useWorkspace } from '../session';

type AuthType = 'none' | 'bearer' | 'basic' | 'header' | 'hmac';

function DestinationForm({ destination: opened, onClose }: { destination?: Destination; onClose: () => void }) {
  const [destination] = useState(opened);
  const { instance } = useSession();
  const invalidate = useInvalidate();
  const p = destination?.retry_policy;
  const [name, setName] = useState(destination?.name ?? '');
  const [url, setUrl] = useState(destination?.url ?? '');
  const [authType, setAuthType] = useState<AuthType>((destination?.auth_type as AuthType) ?? 'none');
  const [changeAuth, setChangeAuth] = useState(!destination);
  const [auth, setAuth] = useState({ token: '', username: '', password: '', header: '', value: '', secret: '' });
  const [timeout, setTimeoutMs] = useState(destination?.timeout_ms ?? 15000);
  const [concurrency, setConcurrency] = useState(destination?.max_concurrency ?? 5);
  const [threshold, setThreshold] = useState(destination?.circuit_breaker?.consecutive_failures ?? 0);
  const [cooldown, setCooldown] = useState(destination?.circuit_breaker?.cooldown_seconds ?? 60);
  const [rate, setRate] = useState(destination?.rate_limit_per_sec ?? 0);
  const [maxAttempts, setMaxAttempts] = useState(p?.max_attempts ?? 8);
  const [initial, setInitial] = useState(p?.initial_backoff_ms ?? 5000);
  const [maxBackoff, setMaxBackoff] = useState(p?.max_backoff_ms ?? 3_600_000);
  const [multiplier, setMultiplier] = useState(p?.multiplier ?? 2);
  const [jitter, setJitter] = useState(p?.jitter ?? 0.2);
  const [maxAge, setMaxAge] = useState(p?.max_age_seconds ?? 86400);
  const [retryOn, setRetryOn] = useState((p?.retry_on_status ?? ['408', '425', '429', '5xx']).join(', '));
  const [retryNetwork, setRetryNetwork] = useState(p?.retry_on_network_error ?? true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const originOf = (raw: string) => {
    try {
      const u = new URL(raw);
      return `${u.protocol}//${u.hostname.toLowerCase()}:${u.port || (u.protocol === 'https:' ? '443' : '80')}`;
    } catch {
      return '';
    }
  };
  const newOrigin = !!destination && originOf(url) !== '' && originOf(url) !== originOf(destination.url);
  useEffect(() => {
    if (newOrigin) setChangeAuth(true);
  }, [newOrigin]);

  const schedule = () => {
    const out: string[] = [];
    let total = 0;
    for (let i = 1; i < Math.min(maxAttempts, 7); i++) {
      const d = Math.min(maxBackoff, initial * multiplier ** (i - 1));
      total += d;
      out.push(ms(d));
    }
    return { text: out.join(', ') + (maxAttempts > 7 ? ', …' : ''), total };
  };

  const authComplete = authType === 'none' || Boolean(authType === 'bearer' ? auth.token : authType === 'basic' ? auth.username && auth.password : authType === 'header' ? auth.header && auth.value : auth.secret);
  const submit = async () => {
    setBusy(true);
    setError('');
    const retry_policy = { max_attempts: maxAttempts, initial_backoff_ms: initial, max_backoff_ms: maxBackoff, multiplier, jitter, max_age_seconds: maxAge, retry_on_status: retryOn.split(',').map((s) => s.trim()).filter(Boolean), retry_on_network_error: retryNetwork };
    const circuit_breaker = { consecutive_failures: threshold, cooldown_seconds: threshold ? cooldown : 0 };
    const authBody = changeAuth ? { type: authType, ...(authType === 'bearer' ? { token: auth.token } : authType === 'basic' ? { username: auth.username, password: auth.password } : authType === 'header' ? { header: auth.header, value: auth.value } : authType === 'hmac' ? { secret: auth.secret } : {}) } : undefined;
    try {
      if (destination) {
        await call('patch', '/destinations/{id}', { baseline: destination, path: { id: destination.id }, body: { name, url, circuit_breaker, timeout_ms: timeout, max_concurrency: concurrency, rate_limit_per_sec: rate, retry_policy, auth: authBody } });
        toast('Destination saved.');
      } else {
        const d = await call('post', '/destinations', { body: { name, url, circuit_breaker, timeout_ms: timeout, max_concurrency: concurrency, rate_limit_per_sec: rate, retry_policy, auth: authBody } });
        toast('Destination created.');
        navigate(`/app/destinations/${d.id}`);
      }
      invalidate('/destinations');
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      title={destination ? `Edit ${destination.name}` : 'New destination'}
      wide
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !name.trim() || !url.trim() || (newOrigin && !authComplete)} onClick={() => void submit()}>
            {busy && <Spinner />} {destination ? 'Save' : 'Create destination'}
          </button>
        </>
      }
    >
      <div className="form-grid">
        <Field label="Name">{(id) => <input id={id} className="input" autoFocus={!destination} value={name} maxLength={100} onChange={(e) => setName(e.target.value)} placeholder="Billing service" />}</Field>
        <Field
          label="URL"
          hint={instance.outbound_mode === 'strict' ? 'Must be a public http(s) address on port 80 or 443. Private, loopback and metadata addresses are refused.' : 'http(s) URL. This installation also permits private network addresses.'}
        >
          {(id) => <input id={id} className="input mono" value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://api.example.com/webhooks" />}
        </Field>
      </div>
      <h3>Authentication</h3>
      {newOrigin && (
        <p className="hint" role="status" data-testid="new-origin-auth">
          The new URL is on a different origin. Enter the credentials for it, or choose None to clear the stored credentials.
        </p>
      )}
      {destination && !changeAuth ? (
        <div className="row">
          <span className="muted">{destination.auth_type === 'none' ? 'No authentication.' : `Stored: ${destination.auth_hint}`}</span>
          <button className="btn sm" onClick={() => setChangeAuth(true)}>
            Change
          </button>
        </div>
      ) : (
        <div className="form-grid">
          <Field label="Method">
            {(id) => (
              <select id={id} className="select" value={authType} onChange={(e) => setAuthType(e.target.value as AuthType)}>
                <option value="none">None</option>
                <option value="bearer">Bearer token</option>
                <option value="basic">Basic authentication</option>
                <option value="header">Custom header</option>
                <option value="hmac">Sign with Standard Webhooks</option>
              </select>
            )}
          </Field>
          {authType === 'bearer' && <Field label="Token">{(id) => <input id={id} className="input mono" type="password" autoComplete="off" required={newOrigin} value={auth.token} onChange={(e) => setAuth({ ...auth, token: e.target.value })} />}</Field>}
          {authType === 'basic' && (
            <>
              <Field label="User name">{(id) => <input id={id} className="input" autoComplete="off" required={newOrigin} value={auth.username} onChange={(e) => setAuth({ ...auth, username: e.target.value })} />}</Field>
              <Field label="Password">{(id) => <input id={id} className="input" type="password" autoComplete="off" required={newOrigin} value={auth.password} onChange={(e) => setAuth({ ...auth, password: e.target.value })} />}</Field>
            </>
          )}
          {authType === 'header' && (
            <>
              <Field label="Header name">{(id) => <input id={id} className="input mono" required={newOrigin} value={auth.header} onChange={(e) => setAuth({ ...auth, header: e.target.value })} placeholder="X-Api-Key" />}</Field>
              <Field label="Header value">{(id) => <input id={id} className="input mono" type="password" autoComplete="off" required={newOrigin} value={auth.value} onChange={(e) => setAuth({ ...auth, value: e.target.value })} />}</Field>
            </>
          )}
          {authType === 'hmac' && (
            <Field label="Signing secret" hint="whsec_<base64>. Each delivery carries webhook-id, webhook-timestamp and webhook-signature.">
              {(id) => <input id={id} className="input mono" type="password" autoComplete="off" required={newOrigin} value={auth.secret} onChange={(e) => setAuth({ ...auth, secret: e.target.value })} />}
            </Field>
          )}
        </div>
      )}
      <h3>Limits</h3>
      <div className="form-grid">
        <Field label="Request timeout (ms)">{(id) => <input id={id} className="input" type="number" min={100} max={60000} value={timeout} onChange={(e) => setTimeoutMs(Number(e.target.value))} />}</Field>
        <Field label="Concurrent deliveries" hint="Enforced across all workers.">{(id) => <input id={id} className="input" type="number" min={1} max={100} value={concurrency} onChange={(e) => setConcurrency(Number(e.target.value))} />}</Field>
        <Field label="Circuit failure threshold" hint="0 disables the circuit breaker.">{(id) => <input id={id} className="input" type="number" min={0} max={1000} value={threshold} onChange={(e) => setThreshold(Number(e.target.value))} />}</Field>
        {threshold > 0 && <Field label="Circuit cooldown (seconds)" hint="After this time one delivery probes the destination.">{(id) => <input id={id} className="input" type="number" min={1} max={86400} value={cooldown} onChange={(e) => setCooldown(Number(e.target.value))} />}</Field>}
        <Field label="Rate limit (per second)" hint="0 = unlimited.">{(id) => <input id={id} className="input" type="number" min={0} max={10000} step="0.1" value={rate} onChange={(e) => setRate(Number(e.target.value))} />}</Field>
      </div>
      <h3>Retry policy</h3>
      <div className="form-grid">
        <Field label="Maximum attempts" hint="Including the first.">{(id) => <input id={id} className="input" type="number" min={1} max={50} value={maxAttempts} onChange={(e) => setMaxAttempts(Number(e.target.value))} />}</Field>
        <Field label="First retry after (ms)">{(id) => <input id={id} className="input" type="number" min={100} value={initial} onChange={(e) => setInitial(Number(e.target.value))} />}</Field>
        <Field label="Backoff multiplier">{(id) => <input id={id} className="input" type="number" min={1} max={10} step="0.1" value={multiplier} onChange={(e) => setMultiplier(Number(e.target.value))} />}</Field>
        <Field label="Longest wait (ms)">{(id) => <input id={id} className="input" type="number" min={100} value={maxBackoff} onChange={(e) => setMaxBackoff(Number(e.target.value))} />}</Field>
        <Field label="Jitter" hint="0.2 varies each wait by ±20%.">{(id) => <input id={id} className="input" type="number" min={0} max={1} step="0.05" value={jitter} onChange={(e) => setJitter(Number(e.target.value))} />}</Field>
        <Field label="Give up after (seconds)" hint="Maximum delivery age.">{(id) => <input id={id} className="input" type="number" min={1} value={maxAge} onChange={(e) => setMaxAge(Number(e.target.value))} />}</Field>
        <Field label="Retry on status" hint="Codes or classes. Other failures dead-letter at once.">{(id) => <input id={id} className="input mono" value={retryOn} onChange={(e) => setRetryOn(e.target.value)} />}</Field>
        <div className="field">
          <span className="label">Network errors</span>
          <label className="check" style={{ height: 28 }}>
            <input type="checkbox" checked={retryNetwork} onChange={(e) => setRetryNetwork(e.target.checked)} /> Retry DNS, connection, TLS and timeout failures
          </label>
        </div>
      </div>
      <div className="notice">
        <span>
          Waits between attempts: {schedule().text || 'none (single attempt)'}. A delivery that still fails becomes a dead letter.
        </span>
      </div>
      {error && (
        <div className="notice red" role="alert">
          {error}
        </div>
      )}
    </Dialog>
  );
}

function Detail({ id, canWrite, canAdmin }: { id: string; canWrite: boolean; canAdmin: boolean }) {
  const q = useGet('/destinations/{id}', { path: { id } }, { refetchInterval: 5000 });
  const deliveries = useGet('/deliveries', { query: { destination_id: id, limit: 15 } }, { refetchInterval: 5000 });
  const invalidate = useInvalidate();
  const [editing, setEditing] = useState(false);
  const [busy, setBusy] = useState('');
  const [test, setTest] = useState<Awaited<ReturnType<typeof runTest>> | null>(null);
  const [verification, setVerification] = useState<{ verified: boolean; detail: string } | null>(null);
  async function runTest() {
    return call('post', '/destinations/{id}/test', { path: { id } });
  }
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const d = q.data;
  const protectedResponse = test?.error_kind === 'protected_response';
  const operation = test?.receiver_operation;
  const recoverID = canAdmin && (operation?.status === 'held' || operation?.status === 'pending') ? operation.id : undefined;
  const act = async (label: string, fn: () => Promise<unknown>, done?: string) => {
    setBusy(label);
    try {
      await fn();
      if (done) toast(done);
      invalidate('/destinations', '/deliveries');
    } catch (err) {
      toastError(err);
    } finally {
      setBusy('');
    }
  };
  const archive = async () => {
    if (!d.archived_at && !(await confirm({ title: `Archive ${d.name}?`, body: `Routes stop forwarding to it and its ${d.health.pending} queued deliveries are cancelled. The delivery history is kept.`, label: 'Archive destination', danger: true }))) return;
    await act('archive', () => call('patch', '/destinations/{id}', { baseline: d, path: { id }, body: { archived: !d.archived_at } }), d.archived_at ? 'Destination restored.' : 'Destination archived.');
  };
  const remove = async () => {
    if (!(await confirm({ title: `Delete ${d.name}?`, body: 'The destination and its entire delivery history are removed permanently.', label: 'Delete destination', danger: true, requireText: d.name }))) return;
    await act('delete', () => call('delete', '/destinations/{id}', { baseline: d, path: { id } }), 'Destination deleted.');
    navigate('/app/destinations');
  };
  return (
    <>
      <div className="pane-head">
        <h2 className="truncate grow">{d.name}</h2>
        <Link to="/app/destinations" className="btn ghost icon sm" aria-label="Close">
          <X />
        </Link>
      </div>
      <div className="pane-scroll">
        <div className="content">
          <div className="row wrap">
            <HealthBadge state={d.health.state} />
            {d.archived_at && <span className="badge">Archived</span>}
            <span className="grow" />
            {canWrite && !d.archived_at && (
              <>
                <button className="btn sm" disabled={busy !== ''} onClick={() => void act('pause', () => call('patch', '/destinations/{id}', { baseline: d, path: { id }, body: { paused: !d.paused } }), d.paused ? 'Deliveries resumed.' : 'Deliveries paused; they stay queued.')}>
                  {d.paused ? <Play /> : <Pause />} {d.paused ? 'Resume' : 'Pause'}
                </button>
                <button
                  className="btn sm"
                  disabled={busy !== '' || !d.verified}
                  onClick={async () => {
                    setBusy('test');
                    try {
                      if (recoverID && test) {
                        const receiver_operation = await call('get', '/effects/{id}', { path: { id: recoverID } });
                        setTest({ ...test, receiver_operation });
                      } else {
                        setTest(await runTest());
                      }
                    } catch (err) {
                      toastError(err);
                    } finally {
                      setBusy('');
                    }
                  }}
                >
                  {busy === 'test' ? <Spinner /> : <Send />} {recoverID ? 'Check test operation' : 'Send test request'}
                </button>
                <button className="btn sm" onClick={() => setEditing(true)}>
                  Edit
                </button>
              </>
            )}
          </div>
          <div className="mono" style={{ overflowWrap: 'anywhere' }}>
            {d.url}
          </div>
          {d.health.last_error && d.health.state !== 'healthy' && (
            <div className="notice red">
              <CircleAlert />
              <span>
                Last failure {ago(d.health.last_failure_at)}: {d.health.last_error}
              </span>
            </div>
          )}
          {!d.archived_at && (!d.verified || (d.verification_method !== 'built_in_sink' &&
            (!d.verification_expires_at || Date.parse(d.verification_expires_at) <= Date.now()))) && (
            <div className="panel">
              <div className="panel-head">
                <ShieldCheck size={15} />
                <h2 className="grow">Verify ownership</h2>
              </div>
              <div className="panel-body col">
                <p className="muted">Make the destination return this code, then verify. Proof expires after 30 days or when the URL or credentials change.</p>
                <CodeBlock code={d.verification_code} />
                <p className="muted">
                  Either answer the request <code>POST {new URL(d.url).pathname}</code> that carries the header <code>X-WrongEndpoint-Verification-Request: 1</code> with a 2xx response whose body or <code>X-WrongEndpoint-Verification</code> header contains the code, or
                  serve the code at <code>/.well-known/wrongendpoint-verification</code> on the same host. The code is never sent to the destination.
                </p>
                {canWrite && <div className="row">
                  <button
                    className="btn primary"
                    disabled={busy !== ''}
                    onClick={async () => {
                      setBusy('verify');
                      try {
                        const v = await call('post', '/destinations/{id}/verify', { path: { id } });
                        setVerification(v);
                        invalidate('/destinations');
                      } catch (err) {
                        toastError(err);
                      } finally {
                        setBusy('');
                      }
                    }}
                  >
                    {busy === 'verify' && <Spinner />} Verify now
                  </button>
                </div>}
                {verification && !verification.verified && <div className="notice red">{verification.detail}</div>}
              </div>
            </div>
          )}
          {test && (
            <div className="panel">
              <div className="panel-head">
                <h2 className="grow">Test request</h2>
                {protectedResponse ? <span className="badge">Protected response</span> : test.error ? <span className="badge red">{test.error_kind}</span> : test.status > 0 && <HttpStatus code={test.status} />}
                {test.duration_ms > 0 && !protectedResponse && <span className="muted num">{ms(test.duration_ms)}</span>}
              </div>
              {operation && <div className="kv pad" role="status">
                <div className="k">Operation ({operation.status})</div><div className="v mono" style={{ overflowWrap: 'anywhere' }}>{operation.id}</div>
                {operation.transmission_id && <><div className="k">Transmission</div><div className="v mono" style={{ overflowWrap: 'anywhere' }}>{operation.transmission_id}</div></>}
              </div>}
              {test.error ? <div className="pad" style={{ color: protectedResponse ? undefined : 'var(--red)' }}>{test.error}</div> : test.status > 0 && <div style={{ maxHeight: 200, display: 'flex', flexDirection: 'column' }}><BodyView compact body={test.body} /></div>}
            </div>
          )}
          <div className="stats">
            <div className="stat"><div className="label">Pending</div><div className="value">{d.health.pending}</div></div>
            <div className="stat"><div className="label">Sending</div><div className="value">{d.health.running}</div></div>
            <div className="stat"><div className="label">Dead letters</div><div className="value" style={{ color: d.health.dead ? 'var(--red)' : undefined }}>{d.health.dead}</div></div>
            <div className="stat"><div className="label">Last success</div><div className="value"><small>{ago(d.health.last_success_at)}</small></div></div>
          </div>
          <div className="kv panel">
            <div className="k">Authentication</div><div className="v">{d.auth_type === 'none' ? 'none' : d.auth_hint}</div>
            <div className="k">Timeout</div><div className="v">{ms(d.timeout_ms)}</div>
            <div className="k">Circuit breaker</div><div className="v">{d.health.circuit_state.replace('_', ' ')}{d.circuit_breaker && ` · ${d.circuit_breaker.consecutive_failures} ${d.circuit_breaker.consecutive_failures === 1 ? 'failure' : 'failures'} · ${d.circuit_breaker.cooldown_seconds}s cooldown`}</div>
            <div className="k">Concurrency</div><div className="v">{d.max_concurrency}</div>
            <div className="k">Rate limit</div><div className="v">{d.rate_limit_per_sec ? `${d.rate_limit_per_sec}/s` : 'unlimited'}</div>
            <div className="k">Retries</div><div className="v">{d.retry_policy.max_attempts} attempts, first retry after {ms(d.retry_policy.initial_backoff_ms)}, ×{d.retry_policy.multiplier}, at most {ms(d.retry_policy.max_backoff_ms)}, give up after {ms(d.retry_policy.max_age_seconds * 1000)}</div>
            <div className="k">Retry on</div><div className="v">{(d.retry_policy.retry_on_status ?? []).join(', ')}{d.retry_policy.retry_on_network_error ? ', network errors' : ''}</div>
            <div className="k">Ownership proof</div><div className="v">
              {d.verification_expires_at ? `${d.verified ? 'Valid until' : 'Expired'} ${dateTime(d.verification_expires_at)}` : d.verified ? 'Optional on this installation' : 'Required'}
            </div>
          </div>
          <div className="panel">
            <div className="panel-head">
              <h2 className="grow">Recent deliveries</h2>
              <Link className="btn ghost sm" to={`/app/deliveries?destination_id=${d.id}`}>
                View all
              </Link>
            </div>
            {(deliveries.data?.items ?? []).length === 0 ? (
              <div className="pad muted">Nothing has been delivered to this destination yet.</div>
            ) : (
              <table className="table">
                <tbody>
                  {(deliveries.data?.items ?? []).map((x) => (
                    <tr key={x.id} className="clickable" onClick={() => navigate(`/app/deliveries/${x.id}?destination_id=${d.id}`)}>
                      <td className="tight"><span className={`dot ${{ succeeded: 'green', dead: 'red', pending: 'amber', running: 'blue' }[x.status as string] ?? ''}`} /></td>
                      <td><Link to={`/app/deliveries/${x.id}?destination_id=${d.id}`} onClick={(e) => e.stopPropagation()}>{x.status}</Link></td>
                      <td><HttpStatus code={x.last_status_code} /></td>
                      <td className="num muted">{x.attempt_count} attempt{x.attempt_count === 1 ? '' : 's'}</td>
                      <td className="muted tight">{ago(x.created_at)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </div>
          {canWrite && (
            <div className="row">
              <button className="btn" onClick={() => void archive()}>
                {d.archived_at ? 'Restore from archive' : 'Archive'}
              </button>
              {canAdmin && (
                <button className="btn danger" onClick={() => void remove()}>
                  Delete
                </button>
              )}
            </div>
          )}
        </div>
      </div>
      {editing && <DestinationForm destination={d} onClose={() => setEditing(false)} />}
    </>
  );
}

export default function Destinations() {
  const { destination } = useParams('/app/destinations/:destination?');
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const q = useGet('/destinations', { query: { limit: 200, include_archived: true } }, { refetchInterval: 8000 });
  const [creating, setCreating] = useState(false);
  const items = q.data?.items ?? [];
  return (
    <div className="split" style={{ gridTemplateColumns: destination ? 'minmax(0, 1fr) minmax(380px, 46%)' : 'minmax(0, 1fr)' }}>
      <section className="pane" aria-label="Destinations">
        <header className="page-head">
          <div className="col grow" style={{ gap: 0 }}>
            <h1>Destinations</h1>
            <span className="sub">Services that receive forwarded events. Each has its own retry policy, concurrency limit and health.</span>
          </div>
          {canWrite && (
            <button className="btn primary" onClick={() => setCreating(true)}>
              <Plus /> New destination
            </button>
          )}
        </header>
        <div className="pane-scroll" tabIndex={0} role="region" aria-label="Destination list">
          {q.isPending ? (
            <Loading />
          ) : q.isError ? (
            <ErrorState error={q.error} retry={() => void q.refetch()} />
          ) : items.length === 0 ? (
            <Empty icon={<Target />} title="No destinations yet" action={canWrite ? <button className="btn primary" onClick={() => setCreating(true)}><Plus /> New destination</button> : undefined}>
              A destination is an HTTP endpoint of yours. Create one, then add a route on an endpoint to forward events to it.
            </Empty>
          ) : (
            <table className="table">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Health</th>
                  <th>URL</th>
                  <th>Pending</th>
                  <th>Dead</th>
                  <th>Last success</th>
                </tr>
              </thead>
              <tbody>
                {items.map((d) => (
                  <tr key={d.id} className="clickable" aria-selected={d.id === destination} onClick={() => navigate(`/app/destinations/${d.id}`)}>
                    <td>
                      <Link to={`/app/destinations/${d.id}`} onClick={(e) => e.stopPropagation()}><strong>{d.name}</strong></Link> {d.archived_at && <span className="badge">archived</span>} {!d.verified && <span className="badge amber">unverified</span>}
                    </td>
                    <td><HealthBadge state={d.health.state} /></td>
                    <td className="mono muted truncate" style={{ maxWidth: 320 }}>{d.url}</td>
                    <td className="num">{d.health.pending}</td>
                    <td className="num" style={{ color: d.health.dead ? 'var(--red)' : undefined }}>{d.health.dead}</td>
                    <td className="muted">{d.health.last_success_at ? <span className="row gap-4"><CheckCircle2 size={13} style={{ color: 'var(--green)' }} /> {ago(d.health.last_success_at)}</span> : '-'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      </section>
      {destination && (
        <section className="pane" aria-label="Destination detail">
          <Detail key={destination} id={destination} canWrite={canWrite} canAdmin={atLeast(ws, 'admin')} />
        </section>
      )}
      {creating && <DestinationForm onClose={() => setCreating(false)} />}
    </div>
  );
}
