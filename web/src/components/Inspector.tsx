import { Check, ChevronDown, Download, Eye, EyeOff, FlaskConical, GitCompareArrows, Link2, MoreHorizontal, RotateCw, ShieldAlert, ShieldCheck, ShieldQuestion, Terminal, Trash2, X } from 'lucide-react';
import { useEffect, useState } from 'react';
import { atLeast, call, currentWorkspaceId, errorMessage, useGet, useInvalidate, type Delivery, type EventDetail, type VerificationOutcome } from '../api';
import { ago, clock, dateTime, ms } from '../lib/format';
import { Link, navigate } from '../router';
import { useWorkspace } from '../session';
import { BodyView } from './BodyView';
import { CaptureContractDialog } from './CaptureContractDialog';
import { CaptureShares } from './CaptureShares';
import { DeliveryActions, DeliveryDetail } from './DeliveryDetail';
import { ReplayDialog, type ReplayRequest } from './ReplayDialog';
import { ConfirmDialog, CopyButton, DeliveryBadge, Dialog, Empty, ErrorState, Field, HttpStatus, Loading, Menu, Method, Spinner, Tabs, VerificationBadge, toast, toastError } from './ui';

type Tab = 'payload' | 'headers' | 'query' | 'response' | 'verification' | 'deliveries' | 'timeline';

function KV({ rows }: { rows: Array<{ name: string; value: string }> }) {
  if (rows.length === 0) return <Empty title="Nothing here" />;
  return (
    <div className="kv">
      {rows.map((r, i) => (
        <KVRow key={i} k={r.name} v={r.value} />
      ))}
    </div>
  );
}

function KVRow({ k, v }: { k: string; v: string }) {
  return (
    <>
      <div className="k">{k}</div>
      <div className={`v ${v === '[REDACTED]' ? 'redacted' : ''}`}>{v}</div>
    </>
  );
}

function outcomeIcon(status: string) {
  if (status === 'valid') return <ShieldCheck />;
  if (status === 'none') return <ShieldQuestion />;
  return <ShieldAlert />;
}

function VerificationPanel({ event }: { event: EventDetail }) {
  const v = event.verification;
  const [secret, setSecret] = useState('');
  const [result, setResult] = useState<VerificationOutcome | null>(null);
  const [busy, setBusy] = useState(false);
  const tone = { valid: 'green', invalid: 'red', missing: 'red', expired: 'amber', error: 'amber', none: '' }[event.verification_status] ?? '';
  const explain: Record<string, string> = {
    valid: 'The signature matches the original request bytes and an active secret, and the timestamp is within tolerance.',
    invalid: 'The signature does not match. Typical causes: a different secret, a body that was modified in transit, or a signature computed over re-serialized JSON.',
    missing: 'The request carried no signature header for the configured provider.',
    expired: 'The signature is authentic, but its timestamp is older than the tolerance. This is how a replayed request looks.',
    error: 'Verification could not run. Check that the endpoint has a signing secret in the format the provider expects.',
    none: 'No verification policy is configured for this endpoint, so the request was accepted without a signature check.',
  };
  const recheck = async () => {
    setBusy(true);
    try {
      setResult(await call('post', '/events/{id}/verify', { path: { id: event.id }, body: secret ? { secret } : {} }));
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="pad col gap-16">
      <h2 className="sr-only">Verification details</h2>
      <div className={`notice ${tone}`}>
        {outcomeIcon(event.verification_status)}
        <div className="col gap-4">
          <strong>
            <VerificationBadge status={event.verification_status} />
          </strong>
          <span>{v?.reason || explain[event.verification_status]}</span>
        </div>
      </div>
      {v && v.status !== 'none' && (
        <div className="kv panel">
          <KVRow k="Provider" v={v.provider} />
          {v.header && <KVRow k="Signature header" v={v.header} />}
          {v.algorithm && <KVRow k="Algorithm" v={v.algorithm} />}
          {v.timestamp != null && <KVRow k="Signed timestamp" v={`${v.timestamp} (${new Date(v.timestamp * 1000).toISOString()})`} />}
          {v.age_seconds != null && <KVRow k="Age at arrival" v={`${v.age_seconds} s (tolerance ${v.tolerance_seconds} s)`} />}
          <KVRow k="Secrets tried" v={String(v.secrets_tried ?? 0)} />
          {v.matched_secret_id && <KVRow k="Matched secret" v={v.matched_secret_id} />}
        </div>
      )}
      {event.schema_status !== 'none' && (
        <div className="col gap-4">
          <h3>Schema validation</h3>
          <div className={`notice ${event.schema_status === 'valid' ? 'green' : event.schema_status === 'invalid' ? 'red' : ''}`}>
            <div className="col gap-4">
              <strong>{event.schema_status === 'valid' ? 'The body matches the endpoint schema' : event.schema_status === 'invalid' ? 'The body does not match the endpoint schema' : 'Not validated'}</strong>
              {(event.schema_errors ?? []).map((e, i) => (
                <span key={i} className="mono">
                  {e}
                </span>
              ))}
            </div>
          </div>
        </div>
      )}
      {event.source === 'endpoint' && (
        <div className="col">
          <h3>Check again</h3>
          <p className="muted">Re-run verification on the stored bytes, with the endpoint's secrets or with a secret you enter. The event itself is not changed.</p>
          <div className="row">
            <input className="input mono" style={{ maxWidth: 340 }} type="password" autoComplete="off" placeholder="Secret (optional)" aria-label="Secret to verify with" value={secret} onChange={(e) => setSecret(e.target.value)} />
            <button className="btn" disabled={busy} onClick={() => void recheck()}>
              {busy && <Spinner />} Verify
            </button>
          </div>
          {result && (
            <div className={`notice ${result.status === 'valid' ? 'green' : 'red'}`} role="status">
              <span>
                <strong>{result.status}</strong>
                {result.reason ? ` — ${result.reason}` : result.status === 'valid' ? ' — the signature matches.' : ''}
              </span>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function DeliveriesPanel({ event, canWrite, onReplay }: { event: EventDetail; canWrite: boolean; onReplay: (r: ReplayRequest) => void }) {
  const q = useGet('/deliveries', { query: { event_id: event.id, limit: 100 } }, { refetchInterval: 4000 });
  const [open, setOpen] = useState<string | null>(null);
  const list = q.data?.items ?? [];
  useEffect(() => {
    if (list.length === 1 && open === null) setOpen(list[0]!.id);
  }, [list, open]);
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  if (list.length === 0) {
    return (
      <Empty title="Not forwarded" action={event.endpoint_id ? <Link className="btn" to={`/app/inbox/${event.endpoint_id}/settings?tab=routes`}>Configure routes</Link> : undefined}>
        {event.accepted ? 'No enabled route matched this event when it arrived. Add a route, or replay the event to a destination.' : 'The request was rejected, so it was not routed.'}
      </Empty>
    );
  }
  return (
    <div>
      {list.map((d: Delivery) => (
        <div key={d.id} style={{ borderBottom: '1px solid var(--border)' }}>
          <button className="list-row" style={{ height: 40, borderBottom: 0 }} aria-expanded={open === d.id} onClick={() => setOpen(open === d.id ? null : d.id)}>
            <ChevronDown size={14} style={{ transform: open === d.id ? 'none' : 'rotate(-90deg)', color: 'var(--text-3)' }} />
            <DeliveryBadge status={d.status} />
            <span className="truncate grow">
              <strong>{d.destination_name}</strong>
            </span>
            {d.trigger === 'replay' && <span className="badge outline">replay</span>}
            <HttpStatus code={d.last_status_code} />
            <span className="muted num">
              {d.attempt_count}/{d.max_attempts}
            </span>
            <span className="faint">{ago(d.created_at)}</span>
          </button>
          {open === d.id && <DeliveryDetail id={d.id} canWrite={canWrite} onReplay={(id) => onReplay({ deliveryIds: [id] })} />}
          {open !== d.id && d.status !== 'succeeded' && (
            <div className="row" style={{ padding: '0 10px 8px 34px' }}>
              <span className="muted truncate grow">{d.last_error}</span>
              <DeliveryActions delivery={d} canWrite={canWrite} />
            </div>
          )}
        </div>
      ))}
    </div>
  );
}

function TimelinePanel({ event }: { event: EventDetail }) {
  const deliveries = useGet('/deliveries', { query: { event_id: event.id, limit: 100 } });
  const t0 = new Date(event.received_at).getTime();
  const rel = (iso?: string | null) => (iso ? `+${ms(new Date(iso).getTime() - t0)}` : '');
  return (
    <div className="timeline">
      <div className="tl-item">
        <span className="dot blue" />
        <div>
          <strong>Request received</strong> <span className="tl-time">{clock(event.received_at)}</span>
          <div className="muted">
            {event.method} {event.path} from {event.remote_addr || 'unknown'} · {event.proto}
            {event.tls ? ' · TLS' : ''} · {event.body_size} bytes
          </div>
          <div className="faint mono">request id {event.request_id}</div>
        </div>
      </div>
      {event.verification_status !== 'none' && (
        <div className="tl-item">
          <span className={`dot ${event.verification_status === 'valid' ? 'green' : 'red'}`} />
          <div>
            <strong>Signature {event.verification_status}</strong>
            <div className="muted">{event.verification?.reason || `${event.verification?.provider} signature checked against ${event.verification?.secrets_tried ?? 0} secret(s)`}</div>
          </div>
        </div>
      )}
      {event.schema_status !== 'none' && (
        <div className="tl-item">
          <span className={`dot ${event.schema_status === 'valid' ? 'green' : event.schema_status === 'invalid' ? 'red' : ''}`} />
          <div>
            <strong>Schema {event.schema_status}</strong>
          </div>
        </div>
      )}
      <div className="tl-item">
        <span className={`dot ${event.response_status < 400 ? 'green' : 'red'}`} />
        <div>
          <strong>Response sent</strong> <HttpStatus code={event.response_status} />
          <div className="muted">
            {event.accepted ? 'Stored durably before the response was sent' : 'Recorded, then rejected'}
            {event.response_delay_ms ? ` · configured delay ${ms(event.response_delay_ms)}` : ''}
            {event.source === 'endpoint' ? ` · ${event.route_count} deliver${event.route_count === 1 ? 'y' : 'ies'} scheduled` : ''}
          </div>
        </div>
      </div>
      {(deliveries.data?.items ?? [])
        .slice()
        .reverse()
        .map((d) => (
          <div className="tl-item" key={d.id}>
            <span className={`dot ${{ succeeded: 'green', dead: 'red', pending: 'amber', running: 'blue' }[d.status as string] ?? ''}`} />
            <div>
              <strong>
                {d.trigger === 'replay' ? 'Replayed to' : 'Forwarded to'} {d.destination_name}
              </strong>{' '}
              <DeliveryBadge status={d.status} /> <span className="tl-time">{rel(d.created_at)}</span>
              <div className="muted">
                {d.attempt_count} attempt{d.attempt_count === 1 ? '' : 's'}
                {d.last_status_code ? ` · last response ${d.last_status_code}` : ''}
                {d.completed_at ? ` · finished ${rel(d.completed_at)}` : d.status === 'pending' ? ` · next attempt ${ago(d.next_attempt_at)}` : ''}
              </div>
              {d.last_error && <div className="muted">{d.last_error}</div>}
            </div>
          </div>
        ))}
    </div>
  );
}

function CompareWithDialog({ event, onClose }: { event: EventDetail; onClose: () => void }) {
  const recent = useGet('/events', { query: { endpoint_id: event.endpoint_id ?? undefined, mock_id: event.mock_id ?? undefined, limit: 30 } });
  const [other, setOther] = useState('');
  return (
    <Dialog title="Compare with another event" onClose={onClose}>
      <Field label="Event ID">{(id) => <input id={id} className="input mono" placeholder="Paste an event id" value={other} onChange={(e) => setOther(e.target.value.trim())} />}</Field>
      <h3>Recent events</h3>
      <div className="panel" style={{ maxHeight: 260, overflow: 'auto' }}>
        {(recent.data?.items ?? [])
          .filter((e) => e.id !== event.id)
          .map((e) => (
            <button key={e.id} className="list-row" style={{ height: 32 }} onClick={() => navigate(`/app/compare/${e.id}/${event.id}`)}>
              <Method method={e.method} />
              <span className="mono truncate grow">{e.path}</span>
              <span className="faint">{ago(e.received_at)}</span>
            </button>
          ))}
      </div>
      <div className="row" style={{ justifyContent: 'flex-end' }}>
        <button className="btn primary" disabled={!/^[0-9a-f-]{36}$/i.test(other)} onClick={() => navigate(`/app/compare/${other}/${event.id}`)}>
          Compare
        </button>
      </div>
    </Dialog>
  );
}

export function Inspector({ eventId, onClose, onDeleted }: { eventId: string; onClose?: () => void; onDeleted?: () => void }) {
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const [reveal, setReveal] = useState(false);
  const [tab, setTab] = useState<Tab>('payload');
  const [replay, setReplay] = useState<ReplayRequest | null>(null);
  const [dialog, setDialog] = useState<'compare' | 'delete' | 'share' | 'contract' | null>(null);
  const invalidate = useInvalidate();
  const q = useGet('/events/{id}', { path: { id: eventId }, query: { reveal: reveal || undefined } }, {
    refetchInterval: query => (query.state.data as EventDetail | undefined)?.exchange?.response_state === 'pending' ? 1000 : false,
  });
  const deliveries = useGet('/deliveries', { query: { event_id: eventId, limit: 100 } });
  useEffect(() => setReveal(false), [eventId]);

  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} retry={() => void q.refetch()} />;
  const ev = q.data;
  const isMock = ev.source === 'mock';

  const copyCurl = async (includeSensitive: boolean) => {
    try {
      const out = await call('get', '/events/{id}/curl', { path: { id: ev.id }, query: { include_sensitive: includeSensitive || undefined } });
      await navigator.clipboard.writeText(out.command);
      toast(out.omitted_headers?.length ? `Copied. Left out: ${out.omitted_headers.join(', ')}.` : 'Copied the cURL command.');
    } catch (err) {
      toastError(err);
    }
  };
  const saveTest = async () => {
    try {
      const t = await call('post', '/events/{id}/test-case', { path: { id: ev.id }, body: {} });
      toast('Saved as a test case.');
      navigate(`/app/tests/cases/${t.id}`);
    } catch (err) {
      toastError(err);
    }
  };

  const tabs: Array<{ id: Tab; label: React.ReactNode }> = [
    { id: 'payload', label: 'Payload' },
    { id: 'headers', label: <>Headers <span className="faint num">{ev.headers?.length ?? 0}</span></> },
    { id: 'query', label: <>Query <span className="faint num">{ev.query_params?.length ?? 0}</span></> },
    { id: 'response', label: 'Response' },
    ...(isMock ? [] : [{ id: 'verification' as Tab, label: <>Verification {ev.verification_status !== 'none' && <span className={`dot ${ev.verification_status === 'valid' ? 'green' : 'red'}`} />}</> }]),
    ...(isMock ? [] : [{ id: 'deliveries' as Tab, label: <>Deliveries <span className="faint num">{deliveries.data?.items?.length ?? 0}</span></> }]),
    { id: 'timeline', label: 'Timeline' },
  ];
  const active = tabs.some((t) => t.id === tab) ? tab : 'payload';

  return (
    <>
      <div className="inspector-head">
        <div className="row">
          {onClose && (
            <button className="btn ghost icon sm only-mobile" aria-label="Back to events" onClick={onClose}>
              <X />
            </button>
          )}
          <Method method={ev.method} />
          <span className="inspector-title grow">
            {ev.exchange?.token_only_path ? '(no path suffix)' : ev.path}
            {(ev.query || ev.exchange?.force_query) && <span className="faint">?{ev.query}</span>}
          </span>
        </div>
        <div className="row wrap">
          <span className="muted" title={ev.received_at}>
            {dateTime(ev.received_at)} · {ago(ev.received_at)}
          </span>
          {isMock ? <HttpStatus code={ev.response_status} /> : <VerificationBadge status={ev.verification_status} />}
          {!ev.accepted && <span className="badge red">Rejected</span>}
          {ev.origin !== 'ingest' && <span className="badge outline">{ev.origin === 'demo' ? 'synthetic' : `sent via ${ev.origin}`}</span>}
          {ev.redacted && (
            <span className="badge amber" title={`Redacted: ${(ev.redacted_fields ?? []).join(', ')}`}>
              <EyeOff size={11} /> Redacted
            </span>
          )}
          <span className="grow" />
          {!isMock && canWrite && (
            <button className="btn sm primary" onClick={() => setReplay({ eventIds: [ev.id], body: ev.body.encoding === 'utf8' && !ev.body.redacted && !ev.body.truncated ? ev.body.data : undefined })}>
              <RotateCw /> Replay
            </button>
          )}
          <button className="btn sm" onClick={() => void copyCurl(false)} title="Copy as cURL without credentials">
            <Terminal /> cURL
          </button>
          <Menu
            trigger={(props) => (
              <button className="btn sm icon" aria-label="More actions" {...props}>
                <MoreHorizontal />
              </button>
            )}
          >
            {(close) => (
              <>
                <button role="menuitem" onClick={() => { close(); setDialog('compare'); }}>
                  <GitCompareArrows /> Compare with…
                </button>
                <button role="menuitem" onClick={() => { close(); setDialog('contract'); }}>
                  <FlaskConical /> Inspect request contract
                </button>
                {canWrite && (
                  <button role="menuitem" onClick={() => { close(); void saveTest(); }}>
                    <FlaskConical /> Save as test case
                  </button>
                )}
                <button role="menuitem" onClick={() => { close(); void navigator.clipboard.writeText(`${window.location.origin}/app/events/${ev.id}`).then(() => toast('Copied the link.')); }}>
                  <Link2 /> Copy link
                </button>
                <button role="menuitem" onClick={() => { close(); void navigator.clipboard.writeText(ev.id).then(() => toast('Copied the event id.')); }}>
                  <Check /> Copy event ID
                </button>
                {canWrite && (
                  <>
                    <hr />
                    {!ws.is_demo && <button role="menuitem" onClick={() => { close(); setDialog('share'); }}><Link2 /> Manage shares</button>}
                    <button role="menuitem" onClick={() => { close(); void copyCurl(true); }}>
                      <Terminal /> Copy cURL with credentials
                    </button>
                    <button role="menuitem" onClick={() => { close(); setReveal(!reveal); }}>
                      {reveal ? <EyeOff /> : <Eye />} {reveal ? 'Show redacted view' : 'Reveal original values'}
                    </button>
                    <a role="menuitem" href={`/api/v1/events/${ev.id}/body?workspace_id=${currentWorkspaceId()}`} onClick={close}>
                      <Download /> Download original body
                    </a>
                    <hr />
                    <button role="menuitem" className="danger" onClick={() => { close(); setDialog('delete'); }}>
                      <Trash2 /> Delete event
                    </button>
                  </>
                )}
              </>
            )}
          </Menu>
        </div>
      </div>
      {reveal && (
        <div className="banner">
          <Eye /> Showing original values. This access was written to the audit log.
          <button className="btn ghost sm" onClick={() => setReveal(false)}>
            Hide
          </button>
        </div>
      )}
      <Tabs label="Event details" value={active} onChange={setTab} tabs={tabs} />
      <div role="tabpanel" aria-label={active} tabIndex={active === 'payload' ? undefined : 0} className="col grow" style={{ gap: 0, minHeight: 0, overflow: active === 'payload' ? 'hidden' : 'auto' }}>
        {active === 'payload' && <BodyView body={ev.body} contentType={ev.content_type} />}
        {active === 'headers' && <>
          <KV rows={ev.headers ?? []} />
          {!!ev.exchange?.request_trailers?.length && <section className="pad"><h3>Request trailers</h3><KV rows={ev.exchange.request_trailers} /></section>}
          {!!ev.exchange?.omitted_fields && <p className="pad muted">{ev.exchange.omitted_fields} credential fields omitted</p>}
        </>}
        {active === 'response' && <section className="pad col gap-8">
          <div className="row"><HttpStatus code={ev.response_status} /><span>{ev.exchange?.response_state ?? 'legacy'}</span></div>
          {ev.exchange?.response_state === 'protected' && canWrite && <button className="btn" onClick={() => setReveal(true)}>Reveal response</button>}
          {!!ev.exchange?.response_headers?.length && <KV rows={ev.exchange.response_headers} />}
          {ev.exchange?.response_body && <BodyView body={ev.exchange.response_body} compact />}
        </section>}
        {active === 'query' && ((ev.query_params ?? []).length ? <KV rows={ev.query_params ?? []} /> : <Empty title="No query parameters" />)}
        {active === 'verification' && <VerificationPanel event={ev} />}
        {active === 'deliveries' && <DeliveriesPanel event={ev} canWrite={canWrite} onReplay={setReplay} />}
        {active === 'timeline' && <TimelinePanel event={ev} />}
      </div>
      <div className="pathbar" style={{ justifyContent: 'space-between' }}>
        <span className="faint truncate">
          event <span className="mono">{ev.id}</span>
        </span>
        <CopyButton text={ev.id} label="Copy ID" className="btn ghost icon sm" />
      </div>
      {replay && <ReplayDialog request={replay} onClose={() => setReplay(null)} />}
      {dialog === 'contract' && <CaptureContractDialog eventID={ev.id} originalAllowed={atLeast(ws, 'admin')} close={() => setDialog(null)} />}
      {dialog === 'compare' && <CompareWithDialog event={ev} onClose={() => setDialog(null)} />}
      {dialog === 'share' && <CaptureShares eventId={ev.id} close={() => setDialog(null)} />}
      {dialog === 'delete' && (
        <ConfirmDialog
          title="Delete this event?"
          confirmLabel="Delete event"
          danger
          onClose={() => setDialog(null)}
          onConfirm={async () => {
            try {
              await call('delete', '/events/{id}', { path: { id: ev.id } });
            } catch (err) {
              throw new Error(errorMessage(err));
            }
            toast('The event was deleted.');
            invalidate('/events', '/workspace');
            onDeleted?.();
          }}
        >
          The event, its body and its delivery history are removed permanently.
        </ConfirmDialog>
      )}
    </>
  );
}
