import { useState } from 'react';
import { call, errorMessage, useGet, useInvalidate, type components } from '../api';
import { CodeBlock, Empty, ErrorState, Field, Loading, Spinner } from './ui';
import { dateTime } from '../lib/format';

type Input = components['schemas']['ConfigurationInput'];
type Preview = components['schemas']['ConfigurationPlanned'];
type Mode = 'document' | 'promote' | 'rollback';

export function ConfigurationSettings() {
  const environments = useGet('/environments');
  const [target, setTarget] = useState('');
  if (environments.isPending) return <Loading />;
  if (environments.isError) return <ErrorState error={environments.error} retry={() => void environments.refetch()} />;
  const available = environments.data ?? [];
  if (!available.length) return <Empty title="Create an environment first">Configuration is applied and versioned per environment.</Empty>;
  const selected = target || available[0]!.id;
  return <div className="content">
    <Field label="Target environment">{id => <select className="input" id={id} value={selected} onChange={e => setTarget(e.target.value)}>
      {available.map(env => <option key={env.id} value={env.id}>{env.name}</option>)}
    </select>}</Field>
    <EnvironmentConfiguration key={selected} target={selected} environments={available} />
  </div>;
}

function EnvironmentConfiguration({ target, environments }: { target: string; environments: { id: string; name: string }[] }) {
  const [mode, setMode] = useState<Mode>('document');
  const [document, setDocument] = useState('');
  const [source, setSource] = useState('');
  const [version, setVersion] = useState('');
  const [plan, setPlan] = useState<{ input: Input; review: Preview; key: string }>();
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  const history = useGet('/environments/{id}/configuration/history', { path: { id: target } });
  const change = (fn: () => void) => {
    setPlan(undefined);
    setError('');
    setNotice('');
    fn();
  };
  const planChanges = async () => {
    const input: Input = mode === 'document' ? { document } :
      { source_version: Number(version), ...(mode === 'promote' ? { source_environment_id: source } : {}) };
    setBusy(true);
    setError('');
    setNotice('');
    try {
      const review = await call('post', '/environments/{id}/configuration/plan', { path: { id: target }, body: input });
      setPlan({ input, review, key: crypto.randomUUID() });
    } catch (err) {
      setPlan(undefined);
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (!plan) return;
    setBusy(true);
    setError('');
    try {
      const applied = await call('post', '/environments/{id}/configuration/apply', {
        path: { id: target }, idempotencyKey: plan.key,
        body: { ...plan.input, digest: plan.review.digest, approval: plan.review.approval },
      });
      invalidate('/environments', '/client-collections', '/auth-profiles');
      setPlan(undefined);
      setNotice(applied.changed ? `Applied configuration version ${applied.version}.` : 'Configuration is already current.');
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  const valid = mode === 'document' ? document.trim() !== '' : Number.isSafeInteger(Number(version)) && Number(version) > 0 && (mode === 'rollback' || source !== '');
  return <>
    <div className="col">
      <h2>Portable configuration</h2>
      <Field label="Source">{id => <select id={id} className="input" disabled={busy} value={mode} onChange={e => change(() => setMode(e.target.value as Mode))}>
        <option value="document">YAML or JSON document</option>
        <option value="promote">Promote from another environment</option>
        <option value="rollback">Restore a previous version</option>
      </select>}</Field>
      {mode === 'document' ? <Field label="Configuration document" hint="Use version 1 and refer to credentials and destinations by name.">
        {id => <textarea id={id} className="input mono" rows={9} maxLength={65536} disabled={busy} value={document} onChange={e => change(() => setDocument(e.target.value))} />}
      </Field> : <>
        {mode === 'promote' && <Field label="Source environment">{id => <select id={id} className="input" disabled={busy} value={source} onChange={e => change(() => setSource(e.target.value))}>
          <option value="">Select an environment</option>
          {environments.filter(e => e.id !== target).map(env => <option key={env.id} value={env.id}>{env.name}</option>)}
        </select>}</Field>}
        <Field label={mode === 'promote' ? 'Source version' : 'Version to restore'}>{id =>
          <input id={id} className="input" type="number" min={1} step={1} disabled={busy} value={version} onChange={e => change(() => setVersion(e.target.value))} />
        }</Field>
      </>}
      <div><button className="btn" disabled={!valid || busy} onClick={() => void planChanges()}>{busy && <Spinner />} Plan changes</button></div>
      {error && <p role="alert">{error}</p>}
      {notice && <p role="status">{notice}</p>}
    </div>
    {plan && <section className="col" aria-label="Configuration plan">
      <h2>Plan for version {plan.review.version}</h2>
      {plan.review.changes?.length ? <>
        <ul>{plan.review.changes.map(c => <li key={`${c.kind}/${c.name}`}>{c.action} {c.kind.replaceAll('_', ' ')} <b>{c.name}</b></li>)}</ul>
        <details><summary>Review desired configuration</summary><CodeBlock code={JSON.stringify(plan.review.desired, null, 2)} /></details>
        <div><button className="btn primary" disabled={busy} onClick={() => void apply()}>Apply plan</button></div>
      </> : <p role="status">There are no changes to apply.</p>}
    </section>}
    <section className="col" aria-label="Configuration history">
      <h2>Version history</h2>
      {history.isPending ? <Loading /> : history.isError ? <ErrorState error={history.error} retry={() => void history.refetch()} /> :
        history.data?.length ? <ul>{history.data.map(v => <li key={v.version}><details>
          <summary>Version {v.version} · {dateTime(v.created_at)}</summary>
          {v.source_version && <p>Based on version {v.source_version}{v.source_environment_id !== target && ` from ${environments.find(e => e.id === v.source_environment_id)?.name ?? 'another environment'}`}.</p>}
          <CodeBlock code={JSON.stringify(v.definition, null, 2)} />
        </details></li>)}</ul> : <p>No versions have been applied.</p>}
    </section>
  </>;
}
