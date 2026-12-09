import { Ban, RotateCw, Send } from 'lucide-react';
import { useEffect, useState } from 'react';
import { call, useGet, useInvalidate, type Attempt, type Delivery } from '../api';
import { ago, clock, dateTime, ms } from '../lib/format';
import { Link } from '../router';
import { BodyView } from './BodyView';
import { DeliveryBadge, ErrorState, HttpStatus, Loading, Segment, toast, toastError } from './ui';

const attemptTone: Record<string, string> = { succeeded: 'green', failed: 'red', lost: 'amber', running: 'blue' };

function AttemptView({ attempt }: { attempt: Attempt }) {
  const [tab, setTab] = useState<'response' | 'request'>('response');
  return (
    <div className="tl-item">
      <span className={`dot ${attemptTone[attempt.status] ?? ''}`} />
      <div className="col gap-4">
        <div className="row wrap">
          <strong>Attempt {attempt.attempt}</strong>
          <span className={`badge ${attemptTone[attempt.status] ?? ''}`}>{attempt.status}</span>
          <HttpStatus code={attempt.response_status} />
          {attempt.duration_ms != null && <span className="muted num">{ms(attempt.duration_ms)}</span>}
          {attempt.will_retry && <span className="badge amber">will retry</span>}
          <span className="grow" />
          <span className="tl-time" title={attempt.started_at}>
            {clock(attempt.started_at)}
          </span>
        </div>
        {attempt.error_message && (
          <div className={`notice ${attempt.status === 'lost' ? 'amber' : 'red'}`}>
            <span>
              <strong>{attempt.error_kind}</strong>: {attempt.error_message}
            </span>
          </div>
        )}
        {attempt.request_url && (
          <div className="panel">
            <div className="panel-head">
              <Segment label="Attempt detail" value={tab} onChange={setTab} options={[{ value: 'response', label: 'Response' }, { value: 'request', label: 'Request' }]} />
              <span className="mono truncate muted grow" title={attempt.request_url}>
                {attempt.request_method} {attempt.request_url}
              </span>
              {attempt.remote_addr && <span className="faint mono">{attempt.remote_addr}</span>}
            </div>
            {tab === 'request' ? (
              <div className="kv">
                {(attempt.request_headers ?? []).map((h, i) => (
                  <Row key={i} k={h.name} v={h.value} />
                ))}
                <Row k="(body)" v={`${attempt.request_body_size} bytes`} />
              </div>
            ) : attempt.response_status == null ? (
              <div className="pad muted">No response was received.</div>
            ) : (
              <>
                <div className="kv">
                  {(attempt.response_headers ?? []).map((h, i) => (
                    <Row key={i} k={h.name} v={h.value} />
                  ))}
                </div>
                {attempt.response_body && attempt.response_body.size > 0 && (
                  <div style={{ maxHeight: 260, display: 'flex', flexDirection: 'column' }}>
                    <BodyView compact body={attempt.response_body} contentType={attempt.response_headers?.find((h) => h.name.toLowerCase() === 'content-type')?.value} />
                  </div>
                )}
              </>
            )}
          </div>
        )}
      </div>
    </div>
  );
}

function Row({ k, v }: { k: string; v: string }) {
  return (
    <>
      <div className="k">{k}</div>
      <div className={`v ${v.includes('•') || v === '[REDACTED]' ? 'redacted' : ''}`}>{v}</div>
    </>
  );
}

export function DeliveryActions({ delivery, canWrite, onReplay }: { delivery: Delivery; canWrite: boolean; onReplay?: (deliveryId: string) => void }) {
  const invalidate = useInvalidate();
  const act = async (verb: 'retry' | 'cancel') => {
    try {
      await call('post', verb === 'retry' ? '/deliveries/{id}/retry' : '/deliveries/{id}/cancel', { path: { id: delivery.id } });
      toast(verb === 'retry' ? 'The delivery was queued again.' :
        (delivery.gateway_ordered || delivery.is_sequence) && delivery.status === 'running' ? 'Cancellation requested.' : 'The delivery was cancelled.');
      invalidate('/deliveries', '/metrics', '/destinations');
    } catch (err) {
      toastError(err);
    }
  };
  if (!canWrite) return null;
  return (
    <>
      {!delivery.is_sequence && !delivery.gateway_ordered && (delivery.status === 'dead' || delivery.status === 'cancelled') && (
        <button className="btn sm" onClick={() => void act('retry')} title="Continue this delivery with new attempts">
          <RotateCw /> Retry
        </button>
      )}
      {!delivery.cancel_requested && (delivery.status === 'pending' || delivery.status === 'running') && (
        <button className="btn sm" onClick={() => void act('cancel')}>
          <Ban /> Cancel
        </button>
      )}
      {onReplay && !delivery.is_sequence && delivery.status !== 'held' && !(delivery.gateway_ordered && delivery.status === 'running') && (
        <button className="btn sm" onClick={() => onReplay(delivery.id)} title="Send again as a new delivery">
          <Send /> Replay
        </button>
      )}
    </>
  );
}

export function DeliveryDetail({ id, canWrite, onReplay, showEventLink }: { id: string; canWrite: boolean; onReplay?: (deliveryId: string) => void; showEventLink?: boolean }) {
  const [active, setActive] = useState(true);
  const q = useGet('/deliveries/{id}', { path: { id } }, { refetchInterval: active ? 2000 : false });
  const status = q.data?.status;
  useEffect(() => setActive(status === undefined || status === 'pending' || status === 'running'), [status]);
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} retry={() => void q.refetch()} />;
  const d = q.data;
  return (
    <div className="col" style={{ gap: 0 }}>
      <div className="pad col gap-12" style={{ borderBottom: '1px solid var(--border)' }}>
        <div className="row wrap">
          <DeliveryBadge status={d.status} />
          <strong>{d.destination_name}</strong>
          <span className="badge outline">{d.is_sequence ? 'Sequence' : d.trigger === 'replay' ? 'Replay' : 'Route'}</span>
          {d.modified && <span className="badge violet">Edited request</span>}
          <span className="grow" />
          <DeliveryActions delivery={d} canWrite={canWrite} onReplay={onReplay} />
        </div>
        <div className="kv" style={{ border: '1px solid var(--border)', borderRadius: 6, borderBottom: 0 }}>
          <Row k="Delivery ID" v={d.id} />
          {showEventLink && (
            <>
              <div className="k">Event</div>
              <div className="v">
                <Link className="link" to={`/app/events/${d.event_id}`}>
                  {d.event_id}
                </Link>
              </div>
            </>
          )}
          <Row k="Attempts" v={`${d.attempt_count} of ${d.max_attempts}${d.manual_retries ? ` (${d.manual_retries} manual retr${d.manual_retries === 1 ? 'y' : 'ies'})` : ''}`} />
          <Row k="Created" v={`${dateTime(d.created_at)} (${ago(d.created_at)})`} />
          {d.status === 'pending' && <Row k="Next attempt" v={`${dateTime(d.next_attempt_at)} (${ago(d.next_attempt_at)})`} />}
          {d.status === 'pending' && <Row k="Retry deadline" v={dateTime(d.deadline_at)} />}
          {d.completed_at && <Row k="Finished" v={dateTime(d.completed_at)} />}
          {d.replay_id && <Row k="Replay" v={d.replay_id} />}
          {d.source_delivery_id && <Row k="Replayed from delivery" v={d.source_delivery_id} />}
          {d.last_error && <Row k="Last error" v={d.last_error} />}
        </div>
      </div>
      <div className="timeline">
        {(d.attempts ?? []).length === 0 ? <span className="muted">No attempt has been made yet.</span> : (d.attempts ?? []).map((a) => <AttemptView key={a.id} attempt={a} />)}
      </div>
    </div>
  );
}
