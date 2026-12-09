import { useState } from 'react';
import type { components } from '@wrongendpoint/sdk';
import { call, errorMessage, useGet, useInvalidate } from '../api';
import { Dialog, ErrorState, Field, Loading, confirm, toast, toastError } from '../components/ui';

type Input = components['schemas']['AlertInput'];
type Rule = components['schemas']['AlertRule'];
const kinds = { destination_failing: 'Destination failing', dead_letters_over: 'Dead letters over', queue_oldest_due_over: 'Oldest due seconds over', monitor_incident: 'Monitor incident' };

function Editor({ rule, close }: { rule?: Rule; close: () => void }) {
  const destinations = useGet('/destinations', { query: { limit: 200 } });
  const invalidate = useInvalidate();
  const monitors = useGet('/monitors', { query: { limit: 100 } });
  const [monitor, setMonitor] = useState(rule?.monitor_id ?? '');
  const [name, setName] = useState(rule?.name ?? '');
  const [kind, setKind] = useState<Input['kind']>(rule?.kind ?? 'destination_failing');
  const [target, setTarget] = useState(rule?.destination_id ?? '');
  const [subject, setSubject] = useState(rule?.subject_destination_id ?? '');
  const [threshold, setThreshold] = useState(rule?.threshold ?? 1);
  const [cooldown, setCooldown] = useState(rule?.cooldown_seconds ?? 300);
  const [format, setFormat] = useState<Input['format']>(rule?.format ?? 'generic');
  const [enabled, setEnabled] = useState(rule?.enabled ?? true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  async function save() {
    setBusy(true); setError('');
    const body = { name, kind, destination_id: target, subject_destination_id: kind === 'destination_failing' ? subject : undefined, monitor_id: kind === 'monitor_incident' ? monitor : undefined, threshold: kind === 'monitor_incident' ? 0 : threshold, cooldown_seconds: cooldown, format, enabled };
    try {
      if (rule) await call('put', '/alert-rules/{id}', { path: { id: rule.id }, baseline: rule, body });
      else await call('post', '/alert-rules', { body });
      invalidate('/alert-rules'); toast('Alert rule saved.'); close();
    } catch (e) { setError(errorMessage(e)); } finally { setBusy(false); }
  }
  return <Dialog title={rule ? 'Edit alert rule' : 'New alert rule'} onClose={close} footer={<><button className="btn" onClick={close}>Cancel</button><button className="btn primary" disabled={busy || !name.trim() || !target || (kind==='destination_failing' && !subject) || (kind==='monitor_incident' && !monitor)} onClick={() => void save()}>Save rule</button></>}>
    <div className="col">
      <Field label="Rule name">{id => <input id={id} className="input" value={name} maxLength={100} onChange={e=>setName(e.target.value)} />}</Field>
      <Field label="Condition">{id => <select id={id} className="select" value={kind} onChange={e=>setKind(e.target.value as Input['kind'])}>{Object.entries(kinds).map(([key,label])=><option key={key} value={key}>{label}</option>)}</select>}</Field>
      <datalist id="alert-destinations">{destinations.data?.items?.map(d=><option key={d.id} value={d.id}>{d.name}</option>)}</datalist>
      {kind==='destination_failing' && <Field label="Monitored destination ID">{id=><input id={id} className="input" list="alert-destinations" value={subject} onChange={e=>setSubject(e.target.value)} />}</Field>}
      {kind === 'monitor_incident' ? <Field label="Monitor">{id => <select id={id} className="select" value={monitor} onChange={e => setMonitor(e.target.value)}>
        <option value="">Select a monitor</option>{monitors.data?.items?.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
      </select>}</Field> : <Field label="Threshold" hint={kind==='destination_failing' ? 'At least this many consecutive failures.' : 'Fires when the observed value is greater than this number.'}>{id=><input id={id} type="number" className="input" min={kind==='destination_failing'?1:0} value={threshold} onChange={e=>setThreshold(Number(e.target.value))} />}</Field>}
      <Field label="Notification destination ID" hint="Select a suggestion or paste the ID of an existing destination.">{id=><input id={id} className="input" list="alert-destinations" value={target} onChange={e=>setTarget(e.target.value)} />}</Field>
      <Field label="Alert format">{id=><select id={id} className="select" value={format} onChange={e=>setFormat(e.target.value as Input['format'])}><option value="generic">Generic JSON</option><option value="slack">Slack-compatible JSON</option></select>}</Field>
      <Field label="Cooldown (seconds)">{id=><input id={id} type="number" min={1} max={604800} className="input" value={cooldown} onChange={e=>setCooldown(Number(e.target.value))} />}</Field>
      <label><input type="checkbox" checked={enabled} onChange={e=>setEnabled(e.target.checked)} /> Rule enabled</label>
      {error && <p role="alert">{error}</p>}
    </div>
  </Dialog>;
}

export function AlertsTab() {
  const [cursor,setCursor] = useState<string>();
  const [historyCursor,setHistoryCursor] = useState<string>();
  const rules=useGet('/alert-rules',{query:{cursor}});
  const history=useGet('/alert-history',{query:{cursor:historyCursor}},{refetchInterval:5000});
  const [editor,setEditor]=useState<Rule | 'new' | null>(null);
  const invalidate=useInvalidate();
  async function remove(rule: Rule) {
    if (!await confirm({title:`Delete ${rule.name}?`,body:'This stops future evaluations. Firing history is kept.',label:'Delete rule',danger:true})) return;
    try { await call('delete','/alert-rules/{id}',{baseline:rule,path:{id:rule.id}});invalidate('/alert-rules');toast('Alert rule deleted.'); } catch(e){toastError(e);}
  }
  return <div className="col">
    <h2>Alert rules</h2><p>The worker checks these conditions. Notifications use an existing destination and its network policy.</p>
    <button className="btn" onClick={()=>setEditor('new')}>New alert rule</button>
    {rules.isPending ? <Loading/> : rules.isError ? <ErrorState error={rules.error}/> : <ul>{rules.data.items?.map(r=><li key={r.id}><strong>{r.name}</strong> · {kinds[r.kind]} · {r.enabled?'enabled':'disabled'} <button className="btn" aria-label={`Edit ${r.name}`} onClick={()=>setEditor(r)}>Edit</button> <button className="btn" aria-label={`Delete ${r.name}`} onClick={()=>void remove(r)}>Delete</button></li>)}</ul>}
    {rules.data?.has_more && <button className="btn" onClick={()=>setCursor(rules.data.next_cursor)}>Older rules</button>}{cursor && <button className="btn" onClick={()=>setCursor(undefined)}>Newest rules</button>}
    <h2>Firing history</h2><p>The workspace keeps the latest 1,000 firings. A reserved firing has no confirmed send outcome.</p>
    {history.isError ? <ErrorState error={history.error}/> : <ul>{history.data?.items?.map(h=><li key={h.id}>{new Date(h.fired_at).toLocaleString()} · {h.kind} · observed {h.observed} · {h.outcome}{h.response_status ? ` (${h.response_status})` : ''}</li>)}</ul>}
    {history.data?.has_more && <button className="btn" onClick={()=>setHistoryCursor(history.data.next_cursor)}>Older firings</button>}{historyCursor && <button className="btn" onClick={()=>setHistoryCursor(undefined)}>Newest firings</button>}
    {editor && <Editor rule={editor==='new'?undefined:editor} close={()=>setEditor(null)}/>}
  </div>;
}
