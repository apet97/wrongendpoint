import { AlertTriangle } from 'lucide-react';
import { useEffect, useState } from 'react';
import { call, errorMessage, useGet, useInvalidate, type ReplayInput, type ReplayPreview } from '../api';
import { navigate } from '../router';
import { Dialog, Field, Segment, Spinner, toast } from './ui';

export interface ReplayRequest {
  eventIds?: string[];
  deliveryIds?: string[];
  body?: string;
}

export function ReplayDialog({ request, onClose }: { request: ReplayRequest; onClose: () => void }) {
  const single = (request.eventIds?.length ?? 0) + (request.deliveryIds?.length ?? 0) === 1;
  const isEvents = (request.eventIds?.length ?? 0) > 0;
  const destinations = useGet('/destinations', { query: { limit: 200 } });
  const [target, setTarget] = useState<'routes' | 'destination'>('routes');
  const [destinationId, setDestinationId] = useState('');
  const [edit, setEdit] = useState(false);
  const [body, setBody] = useState(request.body ?? '');
  const [method, setMethod] = useState('');
  const [headers, setHeaders] = useState('');
  const [note, setNote] = useState('');
  const [preview, setPreview] = useState<ReplayPreview | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [nonce, setNonce] = useState('');
  const invalidate = useInvalidate();

  const input = (): ReplayInput => {
    const out: ReplayInput = { event_ids: request.eventIds, delivery_ids: request.deliveryIds, note: note || undefined };
    if (isEvents) {
      out.target = target;
      if (target === 'destination') out.destination_id = destinationId;
    }
    if (single && edit) {
      const set_headers = headers
        .split('\n')
        .map((l) => l.trim())
        .filter(Boolean)
        .map((l) => {
          const i = l.indexOf(':');
          return { name: l.slice(0, i).trim(), value: l.slice(i + 1).trim() };
        });
      out.modifications = { body, method: (method || undefined) as never, set_headers: set_headers.length ? set_headers : undefined };
    }
    return out;
  };

  const ready = !isEvents || target === 'routes' || destinationId !== '';
  useEffect(() => {
    setNonce('');
    setPreview(null);
    if (!ready) return;
    let stale = false;
    const t = setTimeout(async () => {
      try {
        const p = await call('post', '/replays/preview', { body: input() });
        if (!stale) {
          setPreview(p);
          setError('');
        }
      } catch (err) {
        if (!stale) {
          setPreview(null);
          setError(errorMessage(err));
        }
      }
    }, 250);
    return () => {
      stale = true;
      clearTimeout(t);
    };
  }, [target, destinationId, edit, body, method, headers, note, ready]);

  const submit = async () => {
    setBusy(true);
    try {
      const replay = await call('post', '/replays', { body: input(), approvalNonce: preview?.requires_confirmation ? nonce : undefined });
      toast(`Replay started: ${replay.delivery_count} new deliver${replay.delivery_count === 1 ? 'y' : 'ies'}.`);
      invalidate('/deliveries', '/replays', '/metrics');
      onClose();
      if (!single) navigate(`/app/deliveries?replay_id=${replay.id}`);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const count = preview?.delivery_count ?? 0;
  const skipped = preview?.items?.filter((i) => i.skipped) ?? [];
  return (
    <Dialog
      title={isEvents ? `Replay ${request.eventIds!.length === 1 ? 'event' : `${request.eventIds!.length} events`}` : `Replay ${request.deliveryIds!.length === 1 ? 'delivery' : `${request.deliveryIds!.length} deliveries`}`}
      onClose={onClose}
      wide
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !preview || count === 0 || (preview.requires_confirmation && !nonce.trim())} onClick={() => void submit()}>
            {busy && <Spinner />}
            Replay {count > 0 ? `(${count})` : ''}
          </button>
        </>
      }
    >
      <p className="muted">
        A replay creates <strong>new deliveries</strong> for the stored event. The original event is not changed. To continue a failed delivery under its own identifier, use Retry instead.
      </p>
      {isEvents && (
        <div className="form-grid">
          <Field label="Send to">
            {() => (
              <Segment
                label="Replay target"
                value={target}
                onChange={setTarget}
                options={[
                  { value: 'routes', label: 'Current routes of the endpoint' },
                  { value: 'destination', label: 'One destination' },
                ]}
              />
            )}
          </Field>
          {target === 'destination' && (
            <Field label="Destination">
              {(id) => (
                <select id={id} className="select" value={destinationId} onChange={(e) => setDestinationId(e.target.value)}>
                  <option value="">Select…</option>
                  {destinations.data?.items?.map((d) => (
                    <option key={d.id} value={d.id} disabled={!d.verified}>
                      {d.name}
                      {d.verified ? '' : ' (not verified)'}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          )}
        </div>
      )}
      {single && (
        <label className="check">
          <input type="checkbox" checked={edit} onChange={(e) => setEdit(e.target.checked)} /> Edit the request before sending
        </label>
      )}
      {single && edit && (
        <div className="col gap-12">
          <div className="notice amber">
            <AlertTriangle />
            <span>Edits are stored on the replay and shown in its history. A provider signature no longer matches an edited body.</span>
          </div>
          <div className="form-grid">
            <Field label="Method">
              {(id) => (
                <select id={id} className="select" value={method} onChange={(e) => setMethod(e.target.value)}>
                  <option value="">Keep original</option>
                  {['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].map((m) => (
                    <option key={m}>{m}</option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Set headers" hint="One per line, Name: value">
              {(id) => <textarea id={id} className="textarea mono" rows={2} value={headers} onChange={(e) => setHeaders(e.target.value)} placeholder="X-Debug: 1" />}
            </Field>
          </div>
          <Field label="Body">{(id) => <textarea id={id} className="textarea mono" rows={8} value={body} onChange={(e) => setBody(e.target.value)} spellCheck={false} />}</Field>
        </div>
      )}
      <Field label="Note (optional)" hint="Stored in the replay history.">
        {(id) => <input id={id} className="input" value={note} onChange={(e) => setNote(e.target.value)} maxLength={500} />}
      </Field>

      <div className="panel">
        <div className="panel-head">
          <h2 className="grow">Preview</h2>
          {preview && (
            <span className="muted num">
              {preview.event_count} event{preview.event_count === 1 ? '' : 's'} → {count} deliver{count === 1 ? 'y' : 'ies'}
            </span>
          )}
        </div>
        {error ? (
          <div className="pad" role="alert" style={{ color: 'var(--red)' }}>
            {error}
          </div>
        ) : !ready ? (
          <div className="pad muted">Select a destination to see what will be sent.</div>
        ) : !preview ? (
          <div className="pad row">
            <Spinner /> Computing…
          </div>
        ) : (
          <div style={{ maxHeight: 220, overflow: 'auto' }}>
            <table className="table">
              <tbody>
                {(preview.items ?? []).map((it, i) => (
                  <tr key={i}>
                    <td className="tight">{it.skipped ? <span className="badge">skip</span> : <span className="badge green">send</span>}</td>
                    <td className="mono truncate" style={{ maxWidth: 160 }}>
                      {it.event_id.slice(-12)}
                    </td>
                    <td>{it.skipped ? <span className="muted">{it.skipped}</span> : <span>→ {it.destination_name}</span>}</td>
                    <td className="mono muted truncate" style={{ maxWidth: 260 }}>
                      {it.request ? `${it.request.method} ${it.request.url}` : ''}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            {preview.items_truncated && <div className="pad faint">Only the first items are listed.</div>}
          </div>
        )}
      </div>
      {preview && count === 0 && !error && (
        <div className="notice amber">
          <AlertTriangle />
          <span>Nothing would be sent{skipped[0] ? `: ${skipped[0].skipped}` : ''}.</span>
        </div>
      )}
      {preview?.requires_confirmation && (
        <div className="col gap-12">
          <details>
            <summary>Request for the approving administrator</summary>
            <pre className="mono">{JSON.stringify(input(), null, 2)}</pre>
            <p>Include this replay set digest in the approval.</p>
            <code style={{ overflowWrap: 'anywhere' }}>{preview.replay_set}</code>
          </details>
          <Field label="Independent approval" hint={`Ask another workspace administrator to approve these ${count} deliveries. Enter the single-use nonce.`}>
          {id => <input id={id} className="input" type="password" autoComplete="off" value={nonce} onChange={e => setNonce(e.target.value.trim())} />}
          </Field>
        </div>
      )}
    </Dialog>
  );
}
