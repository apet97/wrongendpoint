import { Plug, Plus } from 'lucide-react';
import { useRef, useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, WrongEndpointError, type components } from '../api';
import { Dialog, Empty, ErrorState, Field, Loading, confirm, toast, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Binding = components['schemas']['ConnectorBinding'];
type Action = components['schemas']['ConnectorAction'];
type Receipt = components['schemas']['ConnectorReceipt'];

const labels: Record<Receipt['status'], string> = {
  acknowledged: 'Acknowledged', rejected: 'Rejected', pending: 'Awaiting result',
  held: 'Held for review', unroutable: 'Unroutable', cancelled: 'Cancelled', denied: 'Denied',
};

function Enroll({ onClose }: { onClose: () => void }) {
  const [evidence, setEvidence] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  return (
    <Dialog title="Enroll connector" onClose={onClose} footer={<button form="connector-enrollment" className="btn primary" disabled={busy || !evidence.trim()}>
      {busy ? 'Enrolling…' : 'Enroll'}
    </button>}>
      <form id="connector-enrollment" onSubmit={async event => {
        event.preventDefault();
        setBusy(true);
        setError('');
        try {
          const row = await call('post', '/connectors', { body: { evidence: evidence.trim() } });
          invalidate('/connectors');
          navigate(`/app/connectors/${row.id}`);
          onClose();
        } catch (err) {
          setError(errorMessage(err));
        } finally {
          setBusy(false);
        }
      }}>
        <Field label="Signed binding" hint="Paste the signed envelope from your installation operator." error={error || undefined}>
          {id => <textarea className="input mono" id={id} value={evidence} rows={7} maxLength={16384} required spellCheck={false}
            onChange={event => setEvidence(event.target.value)} />}
        </Field>
      </form>
    </Dialog>
  );
}

function Invoke({ binding, action }: { binding: Binding; action: Action }) {
  const [input, setInput] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [receipt, setReceipt] = useState<Receipt>();
  const key = useRef<string>(undefined);
  const invalidate = useInvalidate();
  return (
    <form className="col" onSubmit={async event => {
      event.preventDefault();
      if (busy) return;
      key.current ??= crypto.randomUUID();
      setBusy(true);
      setError('');
      try {
        const values = Object.fromEntries((action.fields ?? [])
          .filter(field => field.required || input[field.name] !== undefined)
          .map(field => [field.name, input[field.name] ?? '']));
        const result = await call('post', '/connectors/{id}/invocations', {
          path: { id: binding.id }, idempotencyKey: key.current,
          body: { action: action.id, version: action.version, input: values },
        });
        setReceipt(result);
        invalidate('/connectors');
      } catch (err) {
        setError(errorMessage(err));
      } finally {
        setBusy(false);
      }
    }}>
      {(action.fields ?? []).map(field => (
        <Field key={field.name} label={field.label} hint={`Up to ${field.max_bytes.toLocaleString()} UTF-8 bytes`}>
          {id => {
            const props = {
              id, className: 'input', value: input[field.name] ?? '', required: field.required && field.min_bytes > 0, disabled: busy || !!receipt,
              maxLength: field.max_bytes, spellCheck: false, onChange: (event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => {
                key.current = undefined;
                setInput({ ...input, [field.name]: event.target.value });
              },
            };
            return field.max_bytes > 1024 ? <textarea {...props} rows={4} /> : <input {...props} />;
          }}
        </Field>
      ))}
      {error && <p role="alert">{error}</p>}
      {receipt && <p role="status">
        {labels[receipt.status]}{receipt.status === 'held' && '. Review the receiver before starting a new invocation.'}
      </p>}
      <div className="row">
        {receipt && receipt.status !== 'pending' ? <button type="button" className="btn" onClick={() => {
          setInput({});
          setReceipt(undefined);
          key.current = undefined;
        }}>New invocation</button> : <button className="btn primary" disabled={busy}>{busy ? 'Checking…' : receipt?.status === 'pending' ? 'Check invocation' : 'Invoke action'}</button>}
      </div>
    </form>
  );
}

function History({ binding }: { binding: Binding }) {
  const [cursor, setCursor] = useState<string>();
  const history = useGet('/connectors/{id}/invocations', { path: { id: binding.id }, query: { limit: 20, cursor } }, { refetchInterval: 5000 });
  if (history.isPending) return <Loading />;
  if (history.isError) return <ErrorState error={history.error} retry={() => void history.refetch()} />;
  return (
    <div className="panel">
      <div className="panel-head"><h2>Invocation history</h2></div>
      {!history.data.items?.length ? <div className="pad muted">No invocations yet.</div> : (
        <ul className="col pad" aria-label="Receipts">
          {history.data.items.map(row => <li key={row.id}>
            <strong>{labels[row.status]}</strong> · {dateTime(row.created_at)}
            <div className="mono" style={{ overflowWrap: 'anywhere' }}>{row.id}</div>
          </li>)}
        </ul>
      )}
      {(cursor || history.data.next_cursor) && <div className="row pad">
        {cursor && <button type="button" className="btn" onClick={() => setCursor(undefined)}>Newest</button>}
        {history.data.next_cursor && <button type="button" className="btn" onClick={() => setCursor(history.data.next_cursor ?? undefined)}>Older</button>}
      </div>}
    </div>
  );
}

function BindingList() {
  const [cursor, setCursor] = useState<string>();
  const page = useGet('/connectors', { query: { limit: 20, cursor } });
  if (page.isPending) return <Loading />;
  if (page.isError) return <ErrorState error={page.error} retry={() => void page.refetch()} />;
  const { items, next_cursor: next } = page.data;
  return (
    <>
      {items?.length ? <ul className="col" aria-label="Connector bindings">
        {items.map(row => <li key={row.id}>
          <Link to={`/app/connectors/${row.id}`}>{row.name}</Link> · {row.action} {row.revoked_at ? ' · Revoked' : ''}
        </li>)}
      </ul> : <Empty icon={<Plug />} title="No connector bindings" />}
      {(cursor || next) && <div className="row pad">
        {cursor && <button type="button" className="btn" onClick={() => setCursor(undefined)}>Newest bindings</button>}
        {next && <button type="button" className="btn" onClick={() => setCursor(next)}>Older bindings</button>}
      </div>}
    </>
  );
}

function BindingDetail({ id, actions, admin }: { id: string; actions: Action[]; admin: boolean }) {
  const detail = useGet('/connectors/{id}', { path: { id } });
  const [revoking, setRevoking] = useState(false);
  const invalidate = useInvalidate();
  if (detail.isPending) return <Loading />;
  if (detail.isError) {
    if (detail.error instanceof WrongEndpointError && detail.error.status === 404)
      return <p role="status">This connector binding is unavailable.</p>;
    return <ErrorState error={detail.error} retry={() => void detail.refetch()} />;
  }
  const binding = detail.data;
  const action = actions.find(row => row.id === binding.action && row.version === binding.version);
  const active = !binding.revoked_at && Date.parse(binding.expires_at) > Date.now();
  const revoke = async () => {
    if (!await confirm({ title: 'Revoke connector binding?', body: 'New invocations will require a new signed binding.', label: 'Revoke binding', danger: true })) return;
    setRevoking(true);
    try {
      await call('delete', '/connectors/{id}', { path: { id } });
      invalidate('/connectors');
      toast('Connector binding revoked.');
    } catch (err) {
      toastError(err);
    } finally {
      setRevoking(false);
    }
  };

  return (
    <>
      <div className="panel">
        <div className="panel-head"><h2>{binding.name}</h2></div>
        <div className="pad col">
          <div>{action?.label ?? binding.action} · Version {binding.version}</div>
          <div className="muted">{binding.revoked_at ? 'Binding revoked' : `Binding expires ${dateTime(binding.expires_at)}`}</div>
          {action && active && <><p>{action.acknowledgement}</p><Invoke binding={binding} action={action} /></>}
          {admin && !binding.revoked_at && <button type="button" className="btn danger" disabled={revoking} onClick={() => void revoke()}>Revoke binding</button>}
        </div>
      </div>
      <History binding={binding} />
    </>
  );
}

export default function Connectors() {
  const { binding: selected } = useParams('/app/connectors/:binding?');
  const workspace = useWorkspace();
  const admin = atLeast(workspace, 'admin');
  const actions = useGet('/connector-actions');
  const [enrolling, setEnrolling] = useState(false);

  return (
    <section className="pane" aria-label="Connectors">
      <header className="page-head">
        <div className="grow"><h1>Connectors</h1></div>
        {admin && <button className="btn primary" onClick={() => setEnrolling(true)}><Plus /> Enroll connector</button>}
      </header>
      <div className="pane-scroll pad">
        {actions.isError && <ErrorState error={actions.error} retry={() => void actions.refetch()} />}
        {selected ? (
          <div className="col">
            <Link to="/app/connectors">All connectors</Link>
            <BindingDetail key={selected} id={selected} actions={actions.data ?? []} admin={admin} />
          </div>
        ) : (
          <>
            <BindingList />
            {actions.data && actions.data.length > 0 && <div className="panel">
              <div className="panel-head"><h2>Action catalog</h2></div>
              <ul className="col pad" aria-label="Action catalog">
                {actions.data.map(row => <li key={row.id}><strong>{row.label}</strong> · Version {row.version}<div>{row.acknowledgement}</div></li>)}
              </ul>
            </div>}
          </>
        )}
      </div>
      {enrolling && <Enroll onClose={() => setEnrolling(false)} />}
    </section>
  );
}
