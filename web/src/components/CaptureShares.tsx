import { useState } from 'react';
import { call, useGet, useInvalidate } from '../api';
import { dateTime } from '../lib/format';
import { CopyButton, Dialog, ErrorState, Field, Loading, toast, toastError } from './ui';

export function CaptureShares({ eventId, close }: { eventId: string; close: () => void }) {
  const shares = useGet('/events/{id}/shares', { path: { id: eventId } });
  const invalidate = useInvalidate();
  const [url, setURL] = useState('');
  const [lifetime, setLifetime] = useState(3600);
  const [busy, setBusy] = useState(false);

  async function create() {
    setBusy(true);
    try {
      const share = await call('post', '/events/{id}/shares', { path: { id: eventId }, body: { lifetime_seconds: lifetime } });
      setURL(`${window.location.origin}/shared-capture/${share.id}#${share.token}`);
      invalidate('/events/{id}/shares');
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  async function revoke(id: string) {
    setBusy(true);
    try {
      await call('delete', '/event-shares/{id}', { path: { id } });
      setURL('');
      invalidate('/events/{id}/shares');
      toast('Share revoked.');
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  return <Dialog title="Share this capture" onClose={close} footer={<button className="btn" onClick={close}>Done</button>}>
    <p>Anyone with this link can read the projected request body and target until the share expires or is revoked. Review the capture before sharing.</p>
    <Field label="Share lifetime">{id => <select id={id} className="select" value={lifetime} onChange={e => setLifetime(Number(e.target.value))}>
      <option value={900}>15 minutes</option><option value={3600}>1 hour</option><option value={86400}>24 hours</option>
    </select>}</Field>
    <button className="btn primary" disabled={busy} onClick={() => void create()}>Create share</button>
    {url && <div className="row wrap"><span>Share link created</span><CopyButton text={url} label="Copy share link" /></div>}
    {shares.isPending ? <Loading /> : shares.isError ? <ErrorState error={shares.error} /> :
      <ul className="col gap-8">{(shares.data ?? []).map(row => <li key={row.id} className="row wrap">
        <span className="grow">Expires {dateTime(row.expires_at)}</span>
        <button className="btn danger" disabled={busy} onClick={() => void revoke(row.id)}>Revoke</button>
      </li>)}</ul>}
  </Dialog>;
}
