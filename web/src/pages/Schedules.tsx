import { useState, type FormEvent } from 'react';
import { atLeast, call, useGet, useInvalidate, type components } from '../api';
import { Page } from '../components/Shell';
import { Dialog, ErrorState, Field, Loading, toastError } from '../components/ui';
import { Link } from '../router';
import { useWorkspace } from '../session';

type Schedule = components['schemas']['WorkflowSchedule'];
type Misfire = Schedule['misfire'];

function ScheduleEditor({ close }: { close: () => void }) {
  const workflows = useGet('/workflows', { query: { limit: 200 } });
  const [name, setName] = useState('');
  const [selected, setSelected] = useState('');
  const [revision, setRevision] = useState(1);
  const [start, setStart] = useState('');
  const [seconds, setSeconds] = useState(3600);
  const [misfire, setMisfire] = useState<Misfire>('once');
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  const save = async (event: FormEvent) => {
    event.preventDefault();
    setBusy(true);
    try {
      await call('post', '/schedules', { body: { name, workflow_id: selected, revision,
        first_at: new Date(start).toISOString(), every_seconds: seconds, misfire } });
      invalidate('/schedules');
      close();
    } catch (error) { toastError(error); } finally { setBusy(false); }
  };
  return <Dialog title="New schedule" onClose={close}>
    <form className="col gap-12" onSubmit={e => void save(e)}>
      <Field label="Schedule name">{id => <input id={id} className="input" required maxLength={100} value={name} onChange={e => setName(e.target.value)} />}</Field>
      <Field label="Workflow">{id => <select id={id} className="select" required value={selected} onChange={e => {
        setSelected(e.target.value);
        setRevision(workflows.data?.items?.find(w => w.id === e.target.value)?.revision ?? 1);
      }}>
        <option value="">Choose workflow</option>{workflows.data?.items?.map(w => <option key={w.id} value={w.id}>{w.name}</option>)}
      </select>}</Field>
      <Field label="Workflow revision">{id => <input id={id} className="input" type="number" min={1} required value={revision} onChange={e => setRevision(Number(e.target.value))} />}</Field>
      <Field label="First run (local time)">{id => <input id={id} className="input" type="datetime-local" required value={start} onChange={e => setStart(e.target.value)} />}</Field>
      <Field label="Interval (seconds)">{id => <input id={id} className="input" type="number" min={60} max={2592000} required value={seconds} onChange={e => setSeconds(Number(e.target.value))} />}</Field>
      <Field label="Missed occurrences">{id => <select id={id} className="select" value={misfire} onChange={e => setMisfire(e.target.value as Misfire)}>
        <option value="once">Run most recent missed occurrence</option><option value="skip">Skip missed occurrences</option>
      </select>}</Field>
      <div className="row gap-8"><button className="btn" type="button" onClick={close}>Cancel</button><button className="btn primary" disabled={busy}>Create schedule</button></div>
    </form>
  </Dialog>;
}

export default function Schedules() {
  const ws = useWorkspace();
  const [creating, setCreating] = useState(false);
  const [busy, setBusy] = useState('');
  const schedules = useGet('/schedules', { query: { limit: 100 } }, { refetchInterval: 5000 });
  const workflows = useGet('/workflows', { query: { limit: 200 } });
  const invalidate = useInvalidate();
  const toggle = async (schedule: Schedule) => {
    setBusy(schedule.id);
    try {
      await call('patch', '/schedules/{id}', { path: { id: schedule.id }, body: { enabled: !schedule.enabled } });
      invalidate('/schedules');
    } catch (error) { toastError(error); } finally { setBusy(''); }
  };
  return <Page title="Schedules" wide actions={atLeast(ws, 'admin') && <button className="btn primary" onClick={() => setCreating(true)}>New schedule</button>}>
    {schedules.isPending ? <Loading /> : schedules.isError ? <ErrorState error={schedules.error} /> :
      <section className="panel" tabIndex={0} aria-label="Workflow schedules" style={{ overflowX: 'auto' }}><table className="table">
        <thead><tr><th>Name</th><th>Workflow</th><th>Next run</th><th>Interval</th><th>Missed runs</th><th>State</th><th><span className="sr-only">Actions</span></th></tr></thead>
        <tbody>{schedules.data.items?.map(schedule => <tr key={schedule.id}>
          <td>{schedule.name}</td><td><Link className="link" to={`/app/workflows/${schedule.workflow_id}`}>
            {workflows.data?.items?.find(w => w.id === schedule.workflow_id)?.name ?? schedule.workflow_id.slice(-8)}</Link> · revision {schedule.revision}</td>
          <td>{schedule.enabled ? new Date(schedule.next_at).toLocaleString() : '—'}</td>
          <td>{schedule.every_seconds} seconds</td><td>{schedule.misfire === 'once' ? 'Run once' : 'Skip'}</td><td>{schedule.enabled ? 'Active' : 'Paused'}</td>
          <td>{atLeast(ws, 'admin') && <button className="btn sm" disabled={busy === schedule.id} onClick={() => void toggle(schedule)}>{schedule.enabled ? 'Pause' : 'Resume'}</button>}</td>
        </tr>)}{!schedules.data.items?.length && <tr><td colSpan={7}>No schedules yet.</td></tr>}</tbody>
      </table></section>}
    {creating && <ScheduleEditor close={() => setCreating(false)} />}
  </Page>;
}
