import { Activity } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import type { components } from '@wrongendpoint/sdk';
import { atLeast, call, useGet, useInvalidate } from '../api';
import { Page } from '../components/Shell';
import { Dialog, Empty, ErrorState, Field, Loading, confirm, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link } from '../router';
import { useWorkspace } from '../session';

type Monitor = components['schemas']['Monitor'];

function MonitorEditor({ close, created }: { close: () => void; created: (id: string, url?: string) => void }) {
  const workflows = useGet('/workflows', { query: { limit: 100 } });
  const [kind, setKind] = useState<'heartbeat' | 'synthetic'>('heartbeat');
  const [workflow, setWorkflow] = useState('');
  const [busy, setBusy] = useState(false);
  const selected = workflows.data?.items?.find(item => item.id === workflow);

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    const name = String(data.get('name')).trim();
    const interval = Number(data.get('interval'));
    const incident_window_seconds = Number(data.get('window'));
    setBusy(true);
    try {
      const body: components['schemas']['MonitorInput'] = { name, kind, incident_window_seconds };
      if (kind === 'synthetic' && selected) {
        body.schedule = {
          name, workflow_id: selected.id, revision: selected.revision, every_seconds: interval,
          first_at: new Date().toISOString(), misfire: data.get('misfire') === 'skip' ? 'skip' : 'once',
        };
        body.tls_warning_days = Number(data.get('tls'));
      } else {
        body.heartbeat_seconds = interval;
      }
      const result = await call('post', '/monitors', { body });
      created(result.id, result.heartbeat_url);
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  return <Dialog title="New monitor" onClose={close}>
    <form className="col gap-12" onSubmit={save}>
      <Field label="Name">{id => <input id={id} name="name" className="input" autoFocus maxLength={100} required />}</Field>
      <Field label="Monitor type">{id => <select id={id} className="select" value={kind} onChange={e => setKind(e.target.value as typeof kind)}>
        <option value="heartbeat">Heartbeat</option><option value="synthetic">Synthetic workflow</option>
      </select>}</Field>
      {kind === 'synthetic' && <>
        <Field label="Workflow revision" hint="Use a workflow containing HTTP steps and optional delays or joins. The check begins when created.">
          {id => <select id={id} className="select" required value={workflow} onChange={e => setWorkflow(e.target.value)}>
            <option value="">Select a workflow</option>
            {workflows.data?.items?.map(w => <option key={w.id} value={w.id}>{w.name} · revision {w.revision}</option>)}
          </select>}
        </Field>
        <Field label="Missed intervals">{id => <select id={id} name="misfire" className="select">
          <option value="once">Run latest occurrence once</option><option value="skip">Skip stale occurrences</option>
        </select>}</Field>
        <Field label="TLS expiration warning (days)" hint="Set to zero to disable advance warnings. Positive values require HTTPS destinations.">
          {id => <input id={id} className="input" name="tls" type="number" min={0} max={90} defaultValue={0} required />}
        </Field>
      </>}
      <Field label="Interval (seconds)">{id => <input id={id} name="interval" className="input" type="number" min={kind === 'synthetic' ? 60 : 10} max={2592000} defaultValue={60} required />}</Field>
      <Field label="Incident grouping window (seconds)">{id => <input id={id} name="window" className="input" type="number" min={60} max={86400} defaultValue={300} required />}</Field>
      <div className="row gap-8"><button className="btn" type="button" onClick={close}>Cancel</button>
        <button className="btn primary" disabled={busy || (kind === 'synthetic' && !selected)}>Create monitor</button></div>
    </form>
  </Dialog>;
}

function MonitorDetail({ monitor, admin, showURL }: { monitor: Monitor; admin: boolean; showURL: (label: string, url: string) => void }) {
  const path = { id: monitor.id };
  const observations = useGet('/monitors/{id}/observations', { path, query: { limit: 50 } }, { refetchInterval: 4000 });
  const maintenance = useGet('/monitors/{id}/maintenance', { path }, { refetchInterval: 10000 });
  const invalidate = useInvalidate();
  const [editing, setEditing] = useState<'status' | 'maintenance'>();
  const [busy, setBusy] = useState(false);
  const update = async (action: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await action();
      setEditing(undefined);
      invalidate('/monitors', '/monitors/{id}/maintenance', '/monitors/{id}/observations');
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  };
  return <section className="panel col gap-12 pad" aria-label={monitor.name}>
    <div className="row gap-8" style={{ flexWrap: 'wrap' }}>
      <h2 className="grow">{monitor.name}</h2>
      <span className="badge">{monitor.enabled ? 'Active' : 'Paused'}</span>
      <Link className="btn sm" to={'/app/incidents?monitor=' + monitor.id}>Incidents</Link>
      {admin && <button className="btn sm" disabled={busy} onClick={() => void update(() =>
        call('patch', '/monitors/{id}', { path, body: { enabled: !monitor.enabled } }))}>{monitor.enabled ? 'Pause' : 'Resume'}</button>}
    </div>
    {monitor.heartbeat_due && <div>Heartbeat due {dateTime(monitor.heartbeat_due)}</div>}
    {admin && <div className="row gap-8" style={{ flexWrap: 'wrap' }}>
      {monitor.kind === 'heartbeat' && <button className="btn sm" disabled={busy} onClick={async () => {
        if (!await confirm({ title: 'Rotate heartbeat URL?', label: 'Rotate URL', body: 'Update the sender to use the new URL. The current URL will stop accepting heartbeats.' })) return;
        void update(async () => showURL('Heartbeat URL', (await call('post', '/monitors/{id}/rotate-heartbeat', { path })).url));
      }}>Rotate heartbeat URL</button>}
      <button className="btn sm" disabled={busy} onClick={() => setEditing('maintenance')}>Schedule maintenance</button>
      <button className="btn sm" disabled={busy} onClick={() => setEditing('status')}>{monitor.status_published ? 'Rotate status page URL' : 'Publish status page'}</button>
      {monitor.status_published && <button className="btn sm" disabled={busy} onClick={() => void update(() =>
        call('post', '/monitors/{id}/status-page/unpublish', { path }))}>Unpublish status page</button>}
      <button className="btn sm danger" disabled={busy} onClick={async () => {
        if (!await confirm({ title: 'Retire this monitor?', label: 'Retire monitor', danger: true,
          body: 'Retirement ends monitoring, revokes its public URLs, and preserves incident history.' })) return;
        void update(() => call('delete', '/monitors/{id}', { path }));
      }}>Retire monitor</button>
    </div>}
    <div>
      <h3>Maintenance</h3>
      {maintenance.isPending ? <Loading /> : maintenance.isError ? <ErrorState error={maintenance.error} /> : !maintenance.data?.length ?
        <p className="muted">No active or scheduled windows.</p> : <ul>
          {maintenance.data?.map(w => <li key={w.id}>{dateTime(w.starts_at)} to {dateTime(w.ends_at)}
            {admin && <button className="btn sm" disabled={busy} onClick={() => void update(() =>
              call('post', '/monitors/{id}/maintenance/{window_id}/end', { path: { ...path, window_id: w.id } }))}>End window</button>}</li>)}
        </ul>}
    </div>
    <div>
      <h3>Recent observations</h3>
      {observations.isPending ? <Loading /> : observations.isError ? <ErrorState error={observations.error} /> :
        observations.data.items?.length ? <div tabIndex={0} aria-label="Observations" style={{ overflowX: 'auto' }}>
          <table className="table"><thead><tr><th>Observed</th><th>Result</th><th>Detail</th></tr></thead>
            <tbody>{observations.data.items.map(o => <tr key={o.id}>
              <td>{dateTime(o.observed_at)}</td><td>{o.status} {o.maintenance && <span className="badge">maintenance</span>}</td>
              <td>{o.reason.replaceAll('_', ' ')} {o.certificate_expires_at && <>· Certificate expires {dateTime(o.certificate_expires_at)}</>}</td>
            </tr>)}</tbody></table>
        </div> : <p className="muted">Waiting for the first observation.</p>}
    </div>
    {editing === 'maintenance' && <Dialog title="Schedule maintenance" onClose={() => setEditing(undefined)}>
      <form className="col gap-12" onSubmit={e => {
        e.preventDefault();
        const f = new FormData(e.currentTarget);
        void update(() => call('post', '/monitors/{id}/maintenance', { path, body: {
          starts_at: new Date(String(f.get('start'))).toISOString(), ends_at: new Date(String(f.get('end'))).toISOString(),
        } }));
      }}>
        <p>Observations during maintenance are excluded from availability and do not open incidents.</p>
        <Field label="Starts (local time)">{id => <input id={id} className="input" name="start" type="datetime-local" required />}</Field>
        <Field label="Ends (local time)">{id => <input id={id} className="input" name="end" type="datetime-local" required />}</Field>
        <button className="btn primary" disabled={busy}>Save maintenance window</button>
      </form>
    </Dialog>}
    {editing === 'status' && <Dialog title={monitor.status_published ? 'Rotate status page URL' : 'Publish status page'} onClose={() => setEditing(undefined)}>
      <form className="col gap-12" onSubmit={e => {
        e.preventDefault();
        const name = String(new FormData(e.currentTarget).get('name')).trim();
        void update(async () => showURL('Status page URL', (await call('post', '/monitors/{id}/status-page',
          { path, body: { public_name: name } })).url));
      }}>
        <Field label="Public service name" hint="Anyone with the URL can see this name and the availability of this monitor.">
          {id => <input id={id} className="input" name="name" required maxLength={100} />}
        </Field>
        <button className="btn primary" disabled={busy}>{monitor.status_published ? 'Rotate and publish' : 'Publish'}</button>
      </form>
    </Dialog>}
  </section>;
}

export default function Monitoring() {
  const admin = atLeast(useWorkspace(), 'admin');
  const list = useGet('/monitors', { query: { limit: 100 } }, { refetchInterval: 5000 });
  const invalidate = useInvalidate();
  const [selected, setSelected] = useState('');
  const [creating, setCreating] = useState(false);
  const [capability, setCapability] = useState<{ label: string; url: string }>();
  const monitor = list.data?.items?.find(item => item.id === selected) ?? list.data?.items?.[0];
  const showURL = (label: string, url: string) => setCapability({ label, url });
  return <Page title="Monitoring" wide actions={admin && <button className="btn primary" onClick={() => setCreating(true)}>New monitor</button>}>
    {list.isPending ? <Loading /> : list.isError ? <ErrorState error={list.error} /> : !monitor ?
      <Empty icon={<Activity />} title="No monitors yet">Schedule a workflow check or receive heartbeats from an external job.</Empty> :
      <div className="col gap-12">
        <Field label="Monitor">{id => <select id={id} className="select" value={monitor.id} onChange={e => setSelected(e.target.value)}>
          {list.data.items?.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
        </select>}</Field>
        <MonitorDetail key={monitor.id} monitor={monitor} admin={admin} showURL={showURL} />
      </div>}
    {creating && <MonitorEditor close={() => setCreating(false)} created={(id, url) => {
      setSelected(id);
      setCreating(false);
      invalidate('/monitors', '/schedules');
      if (url) showURL('Heartbeat URL', url);
    }} />}
    {capability && <Dialog title={capability.label} onClose={() => setCapability(undefined)}>
      <p>{capability.label === 'Heartbeat URL' ? 'Send an empty POST to this URL before each deadline.' : 'Share this URL with readers who need availability updates.'} Save it now. It is shown only once.</p>
      <Field label={capability.label}>{id => <input id={id} className="input mono" value={capability.url} readOnly onFocus={e => e.currentTarget.select()} />}</Field>
      {capability.label === 'Status page URL' && <a className="btn" href={capability.url} target="_blank" rel="noreferrer">Open status page</a>}
    </Dialog>}
  </Page>;
}
