import { useState, type FormEvent, type ReactNode } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, WrongEndpointError, type components } from '../api';
import { MappingPicker } from '../components/MappingPicker';
import { Page } from '../components/Shell';
import { Dialog, Empty, ErrorState, Field, Loading, Segment, confirm, toast, toastError } from '../components/ui';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type Models = components['schemas'];
type Workflow = Models['Workflow'];
type Definition = Models['WorkflowDefinition'];
type Step = Models['WorkflowStep'];
type Trigger = Models['WorkflowTriggerInput'];

const kindNames: Record<Step['kind'], string> = {
  branch: 'Branch', delay: 'Delay', approval: 'Approval', http: 'HTTP delivery', connector: 'Connector action', publish: 'Publish webhook', subflow: 'Subflow', join: 'Join',
};

function parseObject(source: string) {
  const value: unknown = JSON.parse(source);
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('Enter a JSON object.');
  return value as Record<string, unknown>;
}

function editableSteps(steps: Definition['steps']) {
  return (steps ?? []).map(({ destination_revision: _, ...step }) => step);
}

function Editor({ workflow, close }: { workflow?: Workflow; close: () => void }) {
  const init = { name: workflow?.name ?? '', steps: workflow ? editableSteps(workflow.steps) : [{ id: 'start', kind: 'branch', when: 'true' }] } as Definition;
  const [definition, setDefinition] = useState(init);
  const [source, setSource] = useState(JSON.stringify(init, null, 2));
  const [mode, setMode] = useState<'visual' | 'json'>('visual');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const destinations = useGet('/destinations', { query: { limit: 200 } });
  const workflows = useGet('/workflows', { query: { limit: 200 } });
  const invalidate = useInvalidate();

  const changeMode = (next: typeof mode) => {
    setError('');
    try {
      if (next === 'json') setSource(JSON.stringify(definition, null, 2));
      else {
        const data = parseObject(source);
        if (typeof data.name !== 'string' || !Array.isArray(data.steps) || data.steps.some(s => !s || typeof s.id !== 'string' || !Object.hasOwn(kindNames, s.kind))) {
          throw new Error('A definition needs a name and steps with a valid ID and action.');
        }
        setDefinition({ name: data.name, steps: data.steps });
      }
      setMode(next);
    } catch (cause) {
      setError(errorMessage(cause));
    }
  };
  const steps = definition.steps ?? [];
  const patch = (index: number, next: Partial<Step>) => setDefinition(previous => ({
    ...previous, steps: steps.map((step, i) => i === index ? { ...step, ...next } : step),
  }));
  const save = async () => {
    setBusy(true);
    setError('');
    try {
      const body = mode === 'json' ? parseObject(source) as Definition : definition;
      const row = workflow
        ? await call('post', '/workflows/{id}/versions', { path: { id: workflow.id }, query: { from_revision: workflow.revision }, body })
        : await call('post', '/workflows', { body });
      invalidate('/workflows');
      close();
      navigate(`/app/workflows/${row.id}`);
      toast(`Published revision ${row.revision}.`);
    } catch (cause) {
      setError(errorMessage(cause));
    } finally {
      setBusy(false);
    }
  };
  return <Dialog title={workflow ? 'Edit workflow' : 'New workflow'} onClose={close} wide
    footer={<><button className="btn" onClick={close}>Cancel</button><button className="btn primary" disabled={busy} onClick={() => void save()}>Publish revision</button></>}>
    <Segment label="Workflow editor" value={mode} onChange={changeMode} options={[{ value: 'visual', label: 'Visual' }, { value: 'json', label: 'JSON' }]} />
    {error && <p role="alert" className="error">{error}</p>}
    {mode === 'json' ? <Field label="Workflow definition">{id => <textarea id={id} className="input mono" rows={16} value={source} onChange={e => setSource(e.target.value)} />}</Field> :
      <>
        <Field label="Workflow name">{id => <input id={id} className="input" value={definition.name} onChange={e => setDefinition({ ...definition, name: e.target.value })} />}</Field>
        {steps.map((step, i) => <fieldset className="panel pad" key={i}>
          <legend>{step.id || 'Step'}</legend>
          <div className="form-grid">
            <Field label="Step ID">{id => <input id={id} className="input" value={step.id} onChange={e => {
              const name = e.target.value;
              setDefinition({ ...definition, steps: steps.map((s, idx) => idx === i ? { ...s, id: name } :
                { ...s, after: s.after?.map(dep => dep === step.id ? name : dep) }) });
            }} />}</Field>
            <Field label="Action">{id => <select id={id} className="select" value={step.kind}
              onChange={e => patch(i, { kind: e.target.value as Step['kind'], seconds: e.target.value === 'delay' ? 1 : undefined,
                when: e.target.value === 'approval' ? undefined : step.when, repeat: undefined, destination_id: undefined, workflow_id: undefined, revision: undefined, connector: undefined, publication: undefined, mapping: undefined })}>
              {Object.entries(kindNames).map(([kind, label]) => <option key={kind} value={kind}>{label}</option>)}
            </select>}</Field>
            {step.kind !== 'approval' && <Field label="Condition (CEL)" hint="Use body for manual input and params for dependency status. A connector acknowledgement has status succeeded.">
              {id => <input id={id} className="input mono" value={step.when ?? ''} onChange={e => patch(i, { when: e.target.value })} />}
            </Field>}
            {step.kind === 'delay' && <Field label="Delay (seconds)">{id => <input id={id} className="input" type="number" min={1} max={3600}
              value={step.seconds ?? 1} onChange={e => patch(i, { seconds: Number(e.target.value) })} />}</Field>}
            {(step.kind === 'http' || step.kind === 'delay') && <Field label="Iterations">{id => <input id={id} className="input" type="number" min={1} max={8}
              value={step.repeat ?? 1} onChange={e => patch(i, { repeat: Number(e.target.value) })} />}</Field>}
            {step.kind === 'http' && <Field label="Verified destination">{id => <select id={id} className="select" value={step.destination_id ?? ''} onChange={e => patch(i, { destination_id: e.target.value || undefined })}>
              <option value="">Choose destination</option>
              {destinations.data?.items?.filter(d => d.verified).map(d => <option key={d.id} value={d.id}>{d.name}</option>)}
            </select>}</Field>}
            {step.kind === 'connector' && <ConnectorFields value={step.connector} onChange={connector => patch(i, { connector })} />}
            {step.kind === 'publish' && <PublicationFields value={step.publication} onChange={publication => patch(i, { publication })} />}
            {['http', 'connector', 'publish'].includes(step.kind) &&
              <MappingPicker value={step.mapping} json={step.kind !== 'http'} onChange={mapping => patch(i, { mapping })} />}
            {step.kind === 'subflow' && <>
              <Field label="Child workflow">{id => <select id={id} className="select" value={step.workflow_id ?? ''} onChange={e => {
                const pick = workflows.data?.items?.find(w => w.id === e.target.value);
                patch(i, { workflow_id: pick?.id, revision: pick?.revision });
              }}><option value="">Choose workflow</option>{workflows.data?.items?.map(w => <option key={w.id} value={w.id}>{w.name}</option>)}</select>}</Field>
              <Field label="Child revision">{id => <input id={id} className="input" type="number" min={1} value={step.revision ?? ''}
                onChange={e => patch(i, { revision: Number(e.target.value) })} />}</Field>
            </>}
          </div>
          {i > 0 && <div className="row gap-8" style={{ flexWrap: 'wrap' }}><span className="muted">Runs after</span>
            {steps.slice(0, i).map((prior, idx) => <label key={idx} className="check"><input type="checkbox" checked={step.after?.includes(prior.id) ?? false}
              onChange={e => patch(i, { after: e.target.checked ? [...step.after ?? [], prior.id] : step.after?.filter(dep => dep !== prior.id) })} />{prior.id}</label>)}
          </div>}
          <button className="btn ghost sm" aria-label={`Remove ${step.id || 'step'}`} onClick={() => setDefinition({ ...definition,
            steps: steps.filter((_, index) => index !== i).map(s => ({ ...s, after: s.after?.filter(dep => dep !== step.id) })) })}>Remove step</button>
        </fieldset>)}
        <button className="btn" disabled={steps.length >= 16} onClick={() => {
          let index = steps.length + 1;
          while (steps.some(step => step.id === `step-${index}`)) index++;
          setDefinition({ ...definition, steps: [...steps, { id: `step-${index}`, kind: 'branch', when: 'true' }] });
        }}>Add step</button>
      </>}
  </Dialog>;
}

function ConnectorFields({ value, onChange }: { value?: Step['connector']; onChange: (value?: Step['connector']) => void }) {
  const actions = useGet('/connector-actions');
  const bindings = useGet('/connectors', { query: { limit: 200 } });
  const selected = value ? value.action + ':' + value.version : '';
  return <>
    <Field label="Catalog action">{id => <select id={id} className="select" value={selected} onChange={event => {
      const choice = actions.data?.find(item => event.target.value === item.id + ':' + item.version);
      onChange(choice ? { action: choice.id, version: choice.version, binding_id: '' } : undefined);
    }}>
      <option value="">Choose action</option>
      {value && !actions.data?.some(item => item.id === value.action && item.version === value.version) &&
        <option value={selected}>{value.action} · version {value.version}</option>}
      {actions.data?.map(item => <option key={item.id + ':' + item.version} value={item.id + ':' + item.version}>{item.label} · version {item.version}</option>)}
    </select>}</Field>
    {value && <Field label="Connector binding">{id => <select id={id} className="select" value={value.binding_id}
      onChange={event => onChange({ ...value, binding_id: event.target.value })}>
      <option value="">Choose binding</option>
      {value.binding_id && !bindings.data?.items?.some(item => item.id === value.binding_id) &&
        <option value={value.binding_id}>{value.binding_id}</option>}
      {bindings.data?.items?.filter(item => item.action === value.action && item.version === value.version &&
        (!item.revoked_at && new Date(item.expires_at).getTime() > Date.now() || item.id === value.binding_id))
        .map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
    </select>}</Field>}
    {actions.isError && <ErrorState error={actions.error} />}
    {bindings.isError && <ErrorState error={bindings.error} />}
  </>;
}

function PublicationFields({ value, onChange }: { value?: Step['publication']; onChange: (value?: Step['publication']) => void }) {
  const publishers = useGet('/publishers', { query: { limit: 200 } });
  const topics = useGet('/publishers/{id}/topics', { path: { id: value?.publisher_id ?? '' }, query: { limit: 200 } },
    { enabled: !!value?.publisher_id });
  return <>
    <Field label="Publisher">{id => <select id={id} className="select" value={value?.publisher_id ?? ''} onChange={event => {
      onChange(event.target.value ? { publisher_id: event.target.value, topic: '' } : undefined);
    }}>
      <option value="">Choose publisher</option>
      {publishers.data?.items?.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
    </select>}</Field>
    {value && <Field label="Publication topic">{id => <select id={id} className="select" value={value.topic}
      onChange={event => onChange({ ...value, topic: event.target.value })}>
      <option value="">Choose topic</option>
      {topics.data?.items?.map(topic => <option key={topic}>{topic}</option>)}
    </select>}</Field>}
    {publishers.isError && <ErrorState error={publishers.error} />}
    {topics.isError && <ErrorState error={topics.error} />}
  </>;
}

function TriggerEditor({ workflow, close }: { workflow: Workflow; close: () => void }) {
  const trigger = useGet('/workflows/{id}/trigger', { path: { id: workflow.id } });
  const endpoints = useGet('/endpoints', { query: { limit: 200 } });
  const [draft, setDraft] = useState<Trigger>();
  const [busy, setBusy] = useState(false);
  const value = draft ?? trigger.data ?? { endpoint_id: '', enabled: true };
  const invalidate = useInvalidate();
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    setBusy(true);
    try {
      const { endpoint_id, enabled, allow_unsigned, allow_internal } = value;
      await call('put', '/workflows/{id}/trigger', { path: { id: workflow.id }, body: { endpoint_id, enabled, allow_unsigned, allow_internal } });
      invalidate('/workflows');
      close();
    } catch (error) { toastError(error); } finally { setBusy(false); }
  };
  return <Dialog title="Capture trigger" onClose={close}>
    {trigger.isPending ? <Loading /> : trigger.isError && !(trigger.error instanceof WrongEndpointError && trigger.error.status === 404)
      ? <ErrorState error={trigger.error} /> : <form className="col gap-12" onSubmit={e => void submit(e)}>
        <Field label="Endpoint">{id => <select id={id} required className="select" value={value.endpoint_id} onChange={e => setDraft({ ...value, endpoint_id: e.target.value })}>
          <option value="">Choose endpoint</option>{endpoints.data?.items?.map(ep => <option key={ep.id} value={ep.id}>{ep.name}</option>)}
        </select>}</Field>
        <label className="check"><input type="checkbox" checked={value.enabled} onChange={e => setDraft({ ...value, enabled: e.target.checked })} /> Trigger enabled</label>
        <label className="check"><input type="checkbox" checked={value.allow_unsigned ?? false} onChange={e => setDraft({ ...value, allow_unsigned: e.target.checked })} /> Allow unsigned external captures</label>
        <label className="check"><input type="checkbox" checked={value.allow_internal ?? false} onChange={e => setDraft({ ...value, allow_internal: e.target.checked })} /> Allow explicitly authorized internal captures</label>
        <button className="btn primary" disabled={busy || !value.endpoint_id}>Save trigger</button>
      </form>}
  </Dialog>;
}

function StartDialog({ workflow, close }: { workflow: Workflow; close: () => void }) {
  const [input, setInput] = useState('{}');
  const [key, setKey] = useState(() => crypto.randomUUID());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  const start = async () => {
    setBusy(true);
    setError('');
    try {
      const run = await call('post', '/workflows/{id}/runs', { path: { id: workflow.id },
        body: { input: parseObject(input), revision: workflow.revision }, idempotencyKey: key });
      invalidate('/workflows');
      close();
      navigate(`/app/workflows/${workflow.id}/${run.id}`);
    } catch (cause) { setError(errorMessage(cause)); } finally { setBusy(false); }
  };
  return <Dialog title="Run workflow" onClose={close}
    footer={<><button className="btn" onClick={close}>Close</button><button className="btn primary" disabled={busy} onClick={() => void start()}>Start run</button></>}>
    {error && <p role="alert" className="error">{error}</p>}
    <Field label="Run input (JSON)">{id => <textarea id={id} className="input mono" value={input} rows={6} onChange={e => { setInput(e.target.value); setKey(crypto.randomUUID()); }} />}</Field>
  </Dialog>;
}

function RunHistory({ workflow, selected }: { workflow: Workflow; selected?: string }) {
  const ws = useWorkspace();
  const [cursor, setCursor] = useState<string>();
  const list = useGet('/workflows/{id}/runs', { path: { id: workflow.id }, query: { cursor } }, { refetchInterval: 2000 });
  const run = useGet('/workflow-runs/{id}', { path: { id: selected ?? '' } }, { enabled: !!selected, refetchInterval: 1500 });
  const invalidate = useInvalidate();
  const mutate = async (action: () => Promise<unknown>) => {
    try { await action(); invalidate('/workflow-runs', '/workflows'); } catch (error) { toastError(error); }
  };
  const data = run.data;
  const active = data?.status === 'running' || data?.status === 'waiting' || data?.status === 'held';
  let detail: ReactNode;
  if (selected) detail = run.isPending ? <Loading /> : run.isError ? <ErrorState error={run.error} /> : data && <section className="panel pad col gap-12">
    <div className="row gap-8" style={{ flexWrap: 'wrap' }}><h3 className="grow">Run {data.id.slice(-8)}</h3>
      <span>{data.status.replaceAll('_', ' ')}</span>
      {data.event_id && <Link className="link" to={`/app/events/${data.event_id}`}>Capture</Link>}
      {atLeast(ws, 'admin') && active &&
        <button className="btn" onClick={() => void mutate(async () => {
          if (await confirm({ title: 'Cancel run?', body: 'This stops future steps. A request already dispatched may still settle.', label: 'Cancel run', danger: true }))
            await call('post', '/workflow-runs/{id}/cancel', { path: { id: data.id } });
        })}>Cancel run</button>}
    </div>
    <div style={{ overflowX: 'auto' }}><table className="table">
      <thead><tr><th>Step</th><th>Iteration</th><th>Status</th><th><span className="sr-only">Actions</span></th></tr></thead>
      <tbody>{data.steps?.map(s => <tr key={`${s.step_id}:${s.iteration}`}><td>{s.step_id}</td><td>{s.iteration}</td><td>{s.status.replaceAll('_', ' ')}
        {s.ready_at && <> · {new Date(s.ready_at).toLocaleTimeString()}</>}</td><td>
        {s.delivery_id && <code title="Delivery receipt">{s.delivery_id}</code>}
        {s.publication_id && <code title="Publication receipt">{s.publication_id}</code>}
        {s.child_id && <button className="btn sm" onClick={() => void mutate(async () => {
          const child = await call('get', '/workflow-runs/{id}', { path: { id: s.child_id! } });
          navigate(`/app/workflows/${child.workflow_id}/${child.id}`);
        })}>Open subflow</button>}
        {(s.approval_available || s.approval_revocable) &&
          <button className="btn sm" onClick={() => void mutate(() => call('post', '/workflow-runs/{id}/steps/{step}/approval',
            { path: { id: data.id, step: s.step_id }, body: { revoke: !s.approval_available } }))}>
            {s.approval_available ? 'Approve' : 'Revoke approval'}
          </button>}
      </td></tr>)}</tbody>
    </table></div>
  </section>;
  return <>
    <h2>Run history</h2>
    {list.isPending ? <Loading /> : list.isError ? <ErrorState error={list.error} /> :
      <ul className="col gap-8">{list.data.items?.map(item => <li key={item.id}>
        <Link className="link" to={`/app/workflows/${workflow.id}/${item.id}`}>{item.id.slice(-8)}</Link> · {item.source} · revision {item.revision} · {item.status.replaceAll('_', ' ')}
      </li>)}{!list.data.items?.length && <li>No runs yet.</li>}</ul>}
    {cursor && <button className="btn" onClick={() => setCursor(undefined)}>Latest runs</button>}
    {list.data?.next_cursor && <button className="btn" onClick={() => setCursor(list.data?.next_cursor)}>Older runs</button>}
    {detail}
  </>;
}

export default function Workflows() {
  const ws = useWorkspace();
  const { workflow, run } = useParams('/app/workflows/:workflow?/:run?');
  const [dialog, setDialog] = useState<'new' | 'edit' | 'trigger' | 'run'>();
  const all = useGet('/workflows', { query: { limit: 200 } });
  const current = useGet('/workflows/{id}', { path: { id: workflow ?? '' } }, { enabled: !!workflow });
  const selected = current.data;
  const close = () => setDialog(undefined);
  return <Page title="Workflows" wide actions={atLeast(ws, 'admin') && <button className="btn primary" onClick={() => setDialog('new')}>New workflow</button>}>
    <div className="toolbar">
      <label className="row gap-8">Workflow <select className="select" value={workflow ?? ''} onChange={e => navigate(e.target.value ? `/app/workflows/${e.target.value}` : '/app/workflows')}>
        <option value="">Choose workflow</option>{all.data?.items?.map(w => <option key={w.id} value={w.id}>{w.name}</option>)}
      </select></label>
    </div>
    {all.isError && <ErrorState error={all.error} />}
    {!workflow && all.data && !all.data.items?.length && <Empty title="No workflows yet">
      {atLeast(ws, 'admin') ? 'Create a workflow to run connector, delivery and approval steps in order.' : 'Workflows of this workspace appear here.'}
    </Empty>}
    {workflow && (current.isPending ? <Loading /> : current.isError ? <ErrorState error={current.error} /> : selected && <>
      <section className="panel pad col gap-12">
        <div className="row gap-8" style={{ flexWrap: 'wrap' }}>
          <h2 className="grow">{selected.name}</h2><span className="muted">Revision {selected.revision}</span>
          {atLeast(ws, 'member') && <button className="btn" onClick={() => setDialog('run')}>Run workflow</button>}
          {atLeast(ws, 'admin') && <><button className="btn" onClick={() => setDialog('edit')}>Edit workflow</button>
            <button className="btn" onClick={() => setDialog('trigger')}>Capture trigger</button></>}
        </div>
        <ol>{selected.steps?.map(step => <li key={step.id}>{step.id} · {kindNames[step.kind]}
          {!!step.after?.length && <> after {step.after.join(', ')}</>}</li>)}</ol>
      </section>
      <RunHistory key={selected.id} workflow={selected} selected={run} />
    </>)}
    {dialog === 'new' && <Editor close={close} />}
    {dialog === 'edit' && selected && <Editor workflow={selected} close={close} />}
    {dialog === 'trigger' && selected && <TriggerEditor workflow={selected} close={close} />}
    {dialog === 'run' && selected && <StartDialog workflow={selected} close={close} />}
  </Page>;
}
