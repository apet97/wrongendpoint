import { EndpointKeyPurpose } from '../components/EndpointKeyPurpose';
import { ArrowLeft, KeyRound, Plus, Trash2 } from 'lucide-react';
import { createContext, useContext, useEffect, useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, type Endpoint, type EndpointPatch } from '../api';
import { RouteList } from '../components/RouteEditor';
import { CodeBlock, CopyButton, Field, Spinner, Tabs, confirm, toast, toastError } from '../components/ui';
import { ago, dateTime } from '../lib/format';
import { Link, navigate, useLocation } from '../router';
import { useSession, useWorkspace } from '../session';

const tabs = [
  { id: 'general', label: 'General' },
  { id: 'routes', label: 'Routes' },
  { id: 'verification', label: 'Verification' },
  { id: 'response', label: 'Response' },
  { id: 'validation', label: 'Schema & redaction' },
  { id: 'limits', label: 'Limits & retention' },
];

const SavedEndpoint = createContext<(e: Endpoint) => void>(() => {});

function useSave(endpoint: Endpoint) {
  const saved = useContext(SavedEndpoint);
  const invalidate = useInvalidate();
  const [busy, setBusy] = useState(false);
  const save = async (patch: EndpointPatch, message = 'Saved.') => {
    setBusy(true);
    try {
      saved(await call('patch', '/endpoints/{id}', { baseline: endpoint, path: { id: endpoint.id }, body: patch }));
      invalidate('/endpoints');
      toast(message);
      return true;
    } catch (err) {
      toastError(err);
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { busy, save, saved };
}

function SaveBar({ busy, dirty, onSave }: { busy: boolean; dirty: boolean; onSave: () => void }) {
  return (
    <div className="row">
      <button className="btn primary" disabled={busy || !dirty} onClick={onSave}>
        {busy && <Spinner />} Save changes
      </button>
      {dirty && <span className="faint">Unsaved changes</span>}
    </div>
  );
}

function General({ endpoint, canWrite, canAdmin }: { endpoint: Endpoint; canWrite: boolean; canAdmin: boolean }) {
  const { busy, save, saved } = useSave(endpoint);
  const invalidate = useInvalidate();
  const [name, setName] = useState(endpoint.name);
  const [description, setDescription] = useState(endpoint.description);
  useEffect(() => {
    setName(endpoint.name);
    setDescription(endpoint.description);
  }, [endpoint.id, endpoint.name, endpoint.description]);
  const rotate = async () => {
    if (!(await confirm({ title: 'Replace the ingest URL?', body: 'The current URL stops accepting requests immediately. You must update the URL at every sender.', label: 'Replace URL', danger: true }))) return;
    try {
      saved(await call('post', '/endpoints/{id}/rotate-url', { path: { id: endpoint.id } }));
      invalidate('/endpoints');
      toast('The endpoint has a new URL.');
    } catch (err) {
      toastError(err);
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: `Delete "${endpoint.name}"?`, body: 'This permanently removes the endpoint with all of its events, routes and deliveries, including deliveries that are still pending. To keep the history, archive the endpoint instead.', label: 'Delete endpoint', danger: true, requireText: endpoint.name }))) return;
    try {
      await call('delete', '/endpoints/{id}', { baseline: endpoint, path: { id: endpoint.id } });
      invalidate('/endpoints', '/events', '/workspace');
      toast('The endpoint was deleted.');
      navigate('/app/inbox');
    } catch (err) {
      toastError(err);
    }
  };
  return (
    <div className="col gap-24">
      <div className="col">
        <h3>Ingest URL</h3>
        <div className="row">
          <code className="grow truncate" style={{ padding: '6px 8px', border: '1px solid var(--border)', borderRadius: 6, background: 'var(--bg-subtle)' }}>{endpoint.url}</code>
          <CopyButton text={endpoint.url} label="Copy" className="btn" />
        </div>
        <span className="hint faint">Any HTTP method and any sub-path are accepted. The path below this URL is recorded with each event.</span>
        <CodeBlock code={`curl -X POST '${endpoint.url}/example?source=test' \\\n  -H 'Content-Type: application/json' -d '{"hello":"world"}'`} />
      </div>
      <div className="col">
        <h3>Details</h3>
        <div className="form-grid">
          <Field label="Name">{(id) => <input id={id} className="input" disabled={!canWrite} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
          <Field label="Description">{(id) => <input id={id} className="input" disabled={!canWrite} value={description} onChange={(e) => setDescription(e.target.value)} />}</Field>
        </div>
        {canWrite && <SaveBar busy={busy} dirty={name !== endpoint.name || description !== endpoint.description} onSave={() => void save({ name, description })} />}
      </div>
      {canWrite && (
        <div className="col">
          <h3>State</h3>
          <div className="row wrap">
            <button className="btn" disabled={busy || !!endpoint.archived_at} onClick={() => void save({ paused: !endpoint.paused }, endpoint.paused ? 'The endpoint accepts requests again.' : 'The endpoint is paused.')}>
              {endpoint.paused ? 'Resume' : 'Pause'}
            </button>
            <button className="btn" disabled={busy} onClick={() => void save({ archived: !endpoint.archived_at }, endpoint.archived_at ? 'The endpoint was restored.' : 'The endpoint was archived.')}>
              {endpoint.archived_at ? 'Restore from archive' : 'Archive'}
            </button>
            <button className="btn" onClick={() => void rotate()}>
              Replace URL
            </button>
            {canAdmin && (
              <button className="btn danger" onClick={() => void remove()}>
                <Trash2 /> Delete endpoint
              </button>
            )}
          </div>
          <span className="hint faint">Paused: requests get 503 and are not recorded. Archived: requests get 410 and the history stays readable. Created {dateTime(endpoint.created_at)}.</span>
        </div>
      )}
    </div>
  );
}

function Verification({ endpoint, canWrite }: { endpoint: Endpoint; canWrite: boolean }) {
  const { busy, save } = useSave(endpoint);
  const invalidate = useInvalidate();
  const secrets = useGet('/endpoints/{id}/secrets', { path: { id: endpoint.id } });
  const v = endpoint.verification;
  const [provider, setProvider] = useState(v.provider);
  const [tolerance, setTolerance] = useState(v.tolerance_seconds ?? 0);
  const [reject, setReject] = useState(endpoint.reject_invalid);
  const [hmac, setHmac] = useState(v.hmac ?? { header: 'X-Signature', algorithm: 'sha256' as const, encoding: 'hex' as const, prefix: '', timestamp_header: '', payload_template: '', secret_encoding: 'utf8' as const });
  const [secret, setSecret] = useState('');
  const [keyPurpose, setKeyPurpose] = useState<'verification_only' | 'test_signing'>('verification_only');
  const [grace, setGrace] = useState('24');
  const publicKeyProvider = v.provider === 'discord' || v.provider === 'sendgrid';
  const dirty = provider !== v.provider || tolerance !== (v.tolerance_seconds ?? 0) || reject !== endpoint.reject_invalid || (provider === 'hmac' && JSON.stringify(hmac) !== JSON.stringify(v.hmac ?? {}));
  const addSecret = async (rotate: boolean) => {
    try {
      await call('post', '/endpoints/{id}/secrets', { path: { id: endpoint.id }, body: { secret, use_class: publicKeyProvider ? 'verification_only' : keyPurpose, expire_others_in_hours: rotate ? Number(grace) || 0 : undefined } });
      setSecret('');
      invalidate('/endpoints');
      toast(rotate ? 'Secret added. Previous keys of the same purpose expire after the grace period.' : 'Secret added.');
    } catch (err) {
      toastError(err);
    }
  };
  const removeSecret = async (id: string) => {
    if (!(await confirm({ title: 'Remove this secret?', body: 'Requests signed with it will fail verification from now on.', label: 'Remove secret', danger: true }))) return;
    try {
      await call('delete', '/endpoints/{id}/secrets/{secret_id}', { path: { id: endpoint.id, secret_id: id } });
      invalidate('/endpoints');
    } catch (err) {
      toastError(err);
    }
  };
  const docs: Record<string, string> = {
    slack:'HMAC-SHA256 over v0, timestamp and raw body.', twilio:'HMAC-SHA1 over the exact public URL and form fields; JSON requires bodySHA256.', paddle:'HMAC-SHA256 over timestamp and body. Default tolerance: 5 seconds.', square:'HMAC-SHA256 over the exact notification URL and body.', discord:'Ed25519 over the timestamp and body. Enter the hex public key, never a private key.', sendgrid:'ECDSA P-256 over the timestamp and body. Enter the base64 PKIX public key.',
    github: 'X-Hub-Signature-256: HMAC-SHA256 of the body, hex encoded with the sha256= prefix.',
    stripe: 'Stripe-Signature: t=<timestamp>,v1=<HMAC-SHA256 of "<timestamp>.<body>">. Timestamps older than the tolerance are reported as expired.',
    shopify: 'X-Shopify-Hmac-Sha256: HMAC-SHA256 of the body, base64 encoded, keyed with the app client secret.',
    standard_webhooks: 'webhook-id, webhook-timestamp and webhook-signature (v1,<base64>) over "<id>.<timestamp>.<body>". Secrets are whsec_<base64>.',
    hmac: 'A custom HMAC scheme: choose the header, hash, encoding and signed content.',
    none: 'Requests are accepted without a signature check.',
  };
  return (
    <div className="col gap-24">
      <div className="col">
        <h3>Policy</h3>
        <div className="form-grid">
          <Field label="Provider" hint={docs[provider]}>
            {(id) => (
              <select id={id} className="select" disabled={!canWrite} value={provider} onChange={(e) => setProvider(e.target.value as typeof provider)}>
                <option value="none">No verification</option>
                <option value="github">GitHub</option>
                <option value="stripe">Stripe</option>
                <option value="shopify">Shopify</option>
                <option value="standard_webhooks">Standard Webhooks</option>
                {['Slack','Twilio','Paddle','Square','Discord','SendGrid'].map(name=><option value={name.toLowerCase()} key={name}>{name}</option>)}
                <option value="hmac">Custom HMAC</option>
              </select>
            )}
          </Field>
          {(['stripe','standard_webhooks','slack','paddle','discord','sendgrid'].includes(provider) || (provider === 'hmac' && hmac.timestamp_header)) && (
            <Field label="Timestamp tolerance (seconds)" hint={provider==='paddle'?'0 uses the default of 5 seconds.':'0 uses the default of 300 seconds.'}>
              {(id) => <input id={id} className="input" type="number" min={0} max={86400} disabled={!canWrite} value={tolerance} onChange={(e) => setTolerance(Number(e.target.value))} />}
            </Field>
          )}
        </div>
        {provider === 'hmac' && (
          <div className="form-grid">
            <Field label="Signature header">{(id) => <input id={id} className="input mono" value={hmac.header} onChange={(e) => setHmac({ ...hmac, header: e.target.value })} />}</Field>
            <Field label="Hash">
              {(id) => (
                <select id={id} className="select" value={hmac.algorithm} onChange={(e) => setHmac({ ...hmac, algorithm: e.target.value as typeof hmac.algorithm })}>
                  <option>sha256</option>
                  <option>sha512</option>
                  <option>sha1</option>
                </select>
              )}
            </Field>
            <Field label="Encoding">
              {(id) => (
                <select id={id} className="select" value={hmac.encoding} onChange={(e) => setHmac({ ...hmac, encoding: e.target.value as typeof hmac.encoding })}>
                  <option>hex</option>
                  <option>base64</option>
                  <option>base64url</option>
                </select>
              )}
            </Field>
            <Field label="Prefix" hint="For example sha256=">{(id) => <input id={id} className="input mono" value={hmac.prefix ?? ''} onChange={(e) => setHmac({ ...hmac, prefix: e.target.value })} />}</Field>
            <Field label="Timestamp header" hint="Enables replay protection.">{(id) => <input id={id} className="input mono" value={hmac.timestamp_header ?? ''} onChange={(e) => setHmac({ ...hmac, timestamp_header: e.target.value })} />}</Field>
            <Field label="Signed content" hint="{body}, {timestamp}, {header:Name}. Default {body}.">{(id) => <input id={id} className="input mono" placeholder="{timestamp}.{body}" value={hmac.payload_template ?? ''} onChange={(e) => setHmac({ ...hmac, payload_template: e.target.value })} />}</Field>
          </div>
        )}
        <label className="check">
          <input type="checkbox" disabled={!canWrite || provider === 'none'} checked={reject} onChange={(e) => setReject(e.target.checked)} /> Reject requests that fail verification (answer 401, record the request, do not route it)
        </label>
        {canWrite && (
          <SaveBar
            busy={busy}
            dirty={dirty}
            onSave={() =>
              void save({
                verification: { provider, tolerance_seconds: tolerance || undefined, hmac: provider === 'hmac' ? { ...hmac, prefix: hmac.prefix || undefined, timestamp_header: hmac.timestamp_header || undefined, payload_template: hmac.payload_template || undefined } : undefined },
                reject_invalid: provider === 'none' ? false : reject,
              })
            }
          />
        )}
      </div>
      {endpoint.verification.provider !== 'none' && (
        <div className="col">
          <h3>{provider==='discord'||provider==='sendgrid'?'Verification public keys':'Signing secrets'}</h3>
          <p className="muted">A request is valid when its signature matches an active verification key. To rotate, add the new key and let older keys of the same purpose expire after a grace period. Keys are stored encrypted and are never shown. Discord and SendGrid require only the provider's public key.</p>
          <div className="panel">
            {(secrets.data ?? []).length === 0 ? (
              <div className="pad muted">No verification key yet. Requests cannot be verified until you add one.</div>
            ) : (
              <table className="table">
                <tbody>
                  {(secrets.data ?? []).map((s) => (
                    <tr key={s.id}>
                      <td className="tight">
                        <KeyRound size={14} />
                      </td>
                      <td className="mono">{s.hint}</td>
                      <td>{s.use_class === 'verification_only' ? 'Production verification' : 'Test signing'}</td>
                      <td className="muted">added {ago(s.created_at)}</td>
                      <td>{s.expires_at ? <span className="badge amber">expires {ago(s.expires_at)}</span> : <span className="badge green">active</span>}</td>
                      <td className="tight">
                        {canWrite && (
                          <button className="btn ghost icon sm" aria-label="Remove secret" onClick={() => void removeSecret(s.id)}>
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
          {canWrite && (
            <>
            {!publicKeyProvider && <EndpointKeyPurpose value={keyPurpose} onChange={setKeyPurpose} />}
            <div className="row wrap">
              <input className="input mono" style={{ maxWidth: 320 }} type="password" autoComplete="off" placeholder={['discord','sendgrid'].includes(provider)?'New public key':'New signing secret'} aria-label={['discord','sendgrid'].includes(provider)?'New public key':'New signing secret'} value={secret} onChange={(e) => setSecret(e.target.value)} />
              <button className="btn" disabled={!secret} onClick={() => void addSecret(false)}>
                <Plus /> Add
              </button>
              {(secrets.data ?? []).length > 0 && (
                <>
                  <button className="btn" disabled={!secret} onClick={() => void addSecret(true)}>
                    Rotate: expire same-purpose keys in
                  </button>
                  <input className="input" style={{ width: 64 }} type="number" min={0} max={8760} aria-label="Grace period in hours" value={grace} onChange={(e) => setGrace(e.target.value)} />
                  <span className="muted">hours</span>
                </>
              )}
            </div>
            </>
          )}
        </div>
      )}
    </div>
  );
}

function ResponseTab({ endpoint, canWrite }: { endpoint: Endpoint; canWrite: boolean }) {
  const { busy, save } = useSave(endpoint);
  const [status, setStatus] = useState(endpoint.response_status);
  const [delay, setDelay] = useState(endpoint.response_delay_ms);
  const [body, setBody] = useState(endpoint.response_body);
  const [headers, setHeaders] = useState(Object.entries(endpoint.response_headers ?? {}).map(([k, v]) => `${k}: ${v}`).join('\n'));
  const parsed: Record<string, string> = {};
  for (const line of headers.split('\n')) {
    const i = line.indexOf(':');
    if (i > 0) parsed[line.slice(0, i).trim()] = line.slice(i + 1).trim();
  }
  const dirty = status !== endpoint.response_status || delay !== endpoint.response_delay_ms || body !== endpoint.response_body || JSON.stringify(parsed) !== JSON.stringify(endpoint.response_headers ?? {});
  return (
    <div className="col">
      <p className="muted">What senders receive after their request is stored. Use it to reproduce how providers react to slow or failing receivers.</p>
      <div className="form-grid">
        <Field label="Status code">{(id) => <input id={id} className="input" type="number" min={100} max={599} disabled={!canWrite} value={status} onChange={(e) => setStatus(Number(e.target.value))} />}</Field>
        <Field label="Delay (ms)" hint="At most 30000.">{(id) => <input id={id} className="input" type="number" min={0} max={30000} disabled={!canWrite} value={delay} onChange={(e) => setDelay(Number(e.target.value))} />}</Field>
      </div>
      <Field label="Headers" hint="One per line, Name: value. Headers that affect browser security (Set-Cookie, Content-Security-Policy, …) are not allowed.">
        {(id) => <textarea id={id} className="textarea mono" rows={3} disabled={!canWrite} spellCheck={false} placeholder="Content-Type: application/json" value={headers} onChange={(e) => setHeaders(e.target.value)} />}
      </Field>
      <Field label="Body">{(id) => <textarea id={id} className="textarea mono" rows={5} disabled={!canWrite} spellCheck={false} value={body} onChange={(e) => setBody(e.target.value)} />}</Field>
      {canWrite && <SaveBar busy={busy} dirty={dirty} onSave={() => void save({ response_status: status, response_delay_ms: delay, response_body: body, response_headers: parsed })} />}
    </div>
  );
}

function Validation({ endpoint, canWrite }: { endpoint: Endpoint; canWrite: boolean }) {
  const { busy, save } = useSave(endpoint);
  const initialSchema = endpoint.request_schema ? JSON.stringify(endpoint.request_schema, null, 2) : '';
  const [schema, setSchema] = useState(initialSchema);
  const r = endpoint.redaction ?? {};
  const [fields, setFields] = useState((r.json_fields ?? []).join(', '));
  const [headers, setHeaders] = useState((r.headers ?? []).join(', '));
  const [patterns, setPatterns] = useState<string[]>(r.patterns ?? []);
  const [error, setError] = useState('');
  const list = (s: string) => s.split(',').map((x) => x.trim()).filter(Boolean);
  const saveSchema = async () => {
    setError('');
    let parsed: unknown = false;
    if (schema.trim()) {
      try {
        parsed = JSON.parse(schema);
      } catch (err) {
        setError(`The schema is not valid JSON: ${errorMessage(err)}`);
        return;
      }
    }
    await save({ request_schema: parsed });
  };
  return (
    <div className="col gap-24">
      <div className="col">
        <h3>Request schema</h3>
        <p className="muted">A JSON Schema (draft 2020-12). JSON bodies are validated when they arrive and the result is recorded with the event. Events are stored either way.</p>
        <textarea className="textarea mono" rows={8} spellCheck={false} disabled={!canWrite} aria-label="Request schema" aria-invalid={!!error} placeholder={'{\n  "type": "object",\n  "required": ["type"]\n}'} value={schema} onChange={(e) => setSchema(e.target.value)} />
        {error && <span className="error" style={{ color: 'var(--red)' }}>{error}</span>}
        {canWrite && <SaveBar busy={busy} dirty={schema !== initialSchema} onSave={() => void saveSchema()} />}
      </div>
      <div className="col">
        <h3>Redaction</h3>
        <p className="muted">
          Controls what is hidden in the inspector, comparisons and exports as cURL. The stored request bytes are never changed: signature checks, forwarding and replay always use the original. Credential headers such as Authorization and Cookie are always
          masked. Members can reveal originals; the access is audited.
        </p>
        <div className="form-grid">
          <Field label="JSON fields" hint="Names (any depth) or paths, comma-separated: password, card.number">
            {(id) => <input id={id} className="input mono" disabled={!canWrite} value={fields} onChange={(e) => setFields(e.target.value)} />}
          </Field>
          <Field label="Additional headers" hint="Comma-separated header names.">
            {(id) => <input id={id} className="input mono" disabled={!canWrite} value={headers} onChange={(e) => setHeaders(e.target.value)} />}
          </Field>
        </div>
        <div className="field">
          <span className="label">Detectors</span>
          <div className="row wrap gap-16">
            {[
              ['email', 'Email addresses'],
              ['credit_card', 'Card numbers (Luhn-valid)'],
              ['bearer_token', 'Bearer tokens'],
            ].map(([value, label]) => (
              <label className="check" key={value}>
                <input type="checkbox" disabled={!canWrite} checked={patterns.includes(value!)} onChange={(e) => setPatterns(e.target.checked ? [...patterns, value!] : patterns.filter((p) => p !== value))} /> {label}
              </label>
            ))}
          </div>
        </div>
        {canWrite && (
          <SaveBar
            busy={busy}
            dirty={fields !== (r.json_fields ?? []).join(', ') || headers !== (r.headers ?? []).join(', ') || JSON.stringify(patterns) !== JSON.stringify(r.patterns ?? [])}
            onSave={() => void save({ redaction: { json_fields: list(fields), headers: list(headers), patterns } })}
          />
        )}
      </div>
    </div>
  );
}

function Limits({ endpoint, canWrite }: { endpoint: Endpoint; canWrite: boolean }) {
  const ws = useWorkspace();
  const { instance } = useSession();
  const { busy, save } = useSave(endpoint);
  const [retention, setRetention] = useState(endpoint.retention_days ?? 0);
  const [maxBody, setMaxBody] = useState(endpoint.max_body_bytes ?? 0);
  const [rate, setRate] = useState(endpoint.rate_limit_per_sec ?? 0);
  const baselineRanges=(endpoint.ip_allowlist ?? []).join('\n');
  const [ranges,setRanges]=useState(baselineRanges);
  const canSetRanges=canWrite && atLeast(ws,'admin');
  const dirty = retention !== (endpoint.retention_days ?? 0) || maxBody !== (endpoint.max_body_bytes ?? 0) || rate !== (endpoint.rate_limit_per_sec ?? 0) || ranges !== baselineRanges;
  return (
    <div className="col">
      <p className="muted">Overrides for this endpoint. 0 uses the workspace value. An override can only be stricter than the workspace limit.</p>
      <div className="form-grid">
        <Field label="Retention (days)" hint={`Workspace: ${ws.retention_days} days. Events with pending deliveries are kept until those finish.`}>
          {(id) => <input id={id} className="input" type="number" min={0} max={3650} disabled={!canWrite} value={retention} onChange={(e) => setRetention(Number(e.target.value))} />}
        </Field>
        <Field label="Maximum body size (bytes)" hint={`Workspace: ${ws.max_body_bytes.toLocaleString()} bytes; installation: ${instance.max_body_bytes.toLocaleString()}. Larger requests get 413.`}>
          {(id) => <input id={id} className="input" type="number" min={0} disabled={!canWrite} value={maxBody} onChange={(e) => setMaxBody(Number(e.target.value))} />}
        </Field>
        <Field label="Rate limit (requests per second)" hint={`Workspace: ${ws.ingest_rate_per_sec}/s. Excess requests get 429 with Retry-After.`}>
          {(id) => <input id={id} className="input" type="number" min={0} disabled={!canWrite} value={rate} onChange={(e) => setRate(Number(e.target.value))} />}
        </Field>
      </div>
      <Field label="Allowed sender CIDRs" hint="One IPv4 or IPv6 range per line. Empty allows all addresses. Other senders receive 403 and no event is stored.">{id=><textarea id={id} className="textarea mono" rows={3} disabled={!canSetRanges} value={ranges} onChange={e=>setRanges(e.target.value)} />}</Field>
      {canWrite && <SaveBar busy={busy} dirty={dirty} onSave={() => void save({ retention_days: retention, max_body_bytes: maxBody, rate_limit_per_sec: rate, ...(canSetRanges && ranges!==baselineRanges ? {ip_allowlist:ranges.split(/\s+/).filter(Boolean)} : {}) })} />}
    </div>
  );
}

export default function EndpointSettings({ endpoint: initial }: { endpoint: Endpoint }) {
  const ws = useWorkspace();
  const [endpoint, saved] = useState(initial);
  const canWrite = atLeast(ws, 'member') && !endpoint.archived_at;
  const { path, query } = useLocation();
  const tab = tabs.find(item => item.id === query.get('tab'))?.id ?? 'general';
  function setTab(id: string) {
    const next = new URLSearchParams(query);
    next.set('tab', id);
    navigate(path + '?' + next.toString() + window.location.hash);
  }
  return (
    <SavedEndpoint.Provider value={saved}>
      <div className="pane-head">
        <Link to={`/app/inbox/${endpoint.id}`} className="btn ghost sm">
          <ArrowLeft /> Events
        </Link>
        <h2 className="truncate grow">{endpoint.name}</h2>
      </div>
      <Tabs label="Endpoint settings" value={tab} onChange={setTab} tabs={tabs} />
      <div className="pane-scroll" role="tabpanel">
        <div className="content" key={endpoint.id + endpoint.updated_at}>
          {tab === 'general' && <General endpoint={endpoint} canWrite={atLeast(ws, 'member')} canAdmin={atLeast(ws, 'admin')} />}
          {tab === 'routes' && <RouteList endpointId={endpoint.id} canWrite={canWrite} />}
          {tab === 'verification' && <Verification endpoint={endpoint} canWrite={canWrite} />}
          {tab === 'response' && <ResponseTab endpoint={endpoint} canWrite={canWrite} />}
          {tab === 'validation' && <Validation endpoint={endpoint} canWrite={canWrite} />}
          {tab === 'limits' && <Limits endpoint={endpoint} canWrite={canWrite} />}
        </div>
      </div>
    </SavedEndpoint.Provider>
  );
}
