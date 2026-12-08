import { useState } from 'react';
import { atLeast, call, useGet, useInvalidate, type components } from '../api';
import { CodeBlock, Empty, ErrorState, Field, Loading, toast, toastError } from '../components/ui';
import { Link, navigate, useParams } from '../router';
import { useWorkspace } from '../session';

type S = components['schemas'];
type Mapping = S['MappingProfile'];
type Format = S['MappingDefinition']['input_format'];
const formats: Format[] = ['json', 'xml', 'csv', 'form'];

function MappingEditor({ profile }: { profile?: Mapping }) {
  const workspace = useWorkspace();
  const canWrite = atLeast(workspace, 'member');
  const invalidate = useInvalidate();
  const [name, setName] = useState(profile?.name ?? '');
  const [input, setInput] = useState<Format>(profile?.definition.input_format ?? 'json');
  const [output, setOutput] = useState<Format>(profile?.definition.output_format ?? 'json');
  const [mode, setMode] = useState<'fields' | 'expression'>(profile?.definition.expression ? 'expression' : 'fields');
  const [fields, setFields] = useState((profile?.definition.fields ?? [{ name: '', expression: '' }]).map((f, index) => ({ ...f, key: index })));
  const [nextKey, setNextKey] = useState(fields.length);
  const [expression, setExpression] = useState(profile?.definition.expression ?? '');
  const [group, setGroup] = useState(profile?.definition.grouping_key ?? '');
  const [sample, setSample] = useState('');
  const [eventID, setEventID] = useState('');
  const [pinned, setPinned] = useState('{}');
  const [revision, setRevision] = useState(profile?.revision ?? 0);
  const [source, setSource] = useState<'literal' | 'capture'>('literal');
  const [original, setOriginal] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<S['MappingResult']>();

  function definition(): S['MappingDefinition'] {
    return {
      input_format: input, output_format: output, grouping_key: group || undefined,
      ...(mode === 'fields' ? { fields: fields.map(({ name, expression }) => ({ name, expression })) } : { expression }),
    };
  }

  async function persist() {
    setBusy(true);
    try {
      const body = { name, definition: definition() };
      const saved = profile
        ? await call('put', '/mapping-profiles/{id}', { path: { id: profile.id }, body: { ...body, revision: profile.revision } })
        : await call('post', '/mapping-profiles', { body });
      invalidate('/mapping-profiles');
      navigate(`/app/mappings/${saved.id}`);
      toast(`Saved revision ${saved.revision}.`);
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  async function preview() {
    setBusy(true);
    setResult(undefined);
    try {
      setResult(await call('post', '/previews/mapping', { body: {
        ...(profile && revision ? { profile_id: profile.id, revision } : { definition: definition() }),
        ...(source === 'capture' ? { event_id: eventID, original } : { data: sample }),
        pinned: JSON.parse(pinned),
      } }));
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  }

  return <div className="col gap-16">
    <form className="panel pad col gap-12" onSubmit={e => { e.preventDefault(); void persist(); }}>
      <h2>{profile ? `Mapping revision ${profile.revision}` : 'New mapping'}</h2>
      <div className="form-grid">
        <Field label="Mapping name">{id => <input id={id} className="input" maxLength={100} required value={name} disabled={!canWrite} onChange={e => setName(e.target.value)} />}</Field>
        <Field label="Input format">{id => <select id={id} className="select" value={input} disabled={!canWrite} onChange={e => setInput(e.target.value as Format)}>
          {formats.map(f => <option key={f}>{f}</option>)}</select>}</Field>
        <Field label="Output format">{id => <select id={id} className="select" value={output} disabled={!canWrite} onChange={e => setOutput(e.target.value as Format)}>
          {formats.map(f => <option key={f}>{f}</option>)}</select>}</Field>
        <Field label="Mapping mode">{id => <select id={id} className="select" value={mode} disabled={!canWrite} onChange={e => setMode(e.target.value as typeof mode)}>
          <option value="fields">Field map</option><option value="expression">CEL expression</option></select>}</Field>
      </div>
      {mode === 'fields' ? <>
        {fields.map((field,index) => <div className="form-grid" key={field.key}>
          <Field label={`Output field ${index+1}`}>{id => <input id={id} className="input mono" value={field.name} disabled={!canWrite} onChange={e =>
            setFields(current => current.map(f => f.key === field.key ? { ...f, name: e.target.value } : f))} />}</Field>
          <Field label={`CEL expression for field ${index+1}`}>{id => <input id={id} className="input mono" value={field.expression} disabled={!canWrite} onChange={e =>
            setFields(current => current.map(f => f.key === field.key ? { ...f, expression: e.target.value } : f))} />}</Field>
          {canWrite && fields.length > 1 && <button className="btn sm" type="button" onClick={() => setFields(current => current.filter(f => f.key !== field.key))}>Remove field {index+1}</button>}
        </div>)}
        {canWrite && fields.length < 32 && <button className="btn" type="button" onClick={() => {
          setFields(current => [...current,{ name: '', expression: '', key: nextKey }]);
          setNextKey(value => value+1);
        }}>Add field</button>}
      </> : <Field label="Mapping expression">{id => <textarea id={id} className="input mono" rows={4} value={expression} disabled={!canWrite} onChange={e => setExpression(e.target.value)} />}</Field>}
      <Field label="Grouping key" hint="An optional CEL expression that returns a string.">{id =>
        <input id={id} className="input mono" value={group} disabled={!canWrite} onChange={e => setGroup(e.target.value)} />}</Field>
      {canWrite && <div><button className="btn primary" disabled={busy || !name.trim()}>Save revision</button></div>}
    </form>
    <section className="panel pad col gap-12">
      <h2>Preview</h2>
      <div className="form-grid">
        {profile && <Field label="Pinned revision" hint="Set 0 to preview the current draft.">{id => <input id={id} className="input" type="number" min={0} max={profile.revision}
          value={revision} onChange={e => setRevision(Number(e.target.value))} />}</Field>}
        <Field label="Input source">{id => <select id={id} className="select" value={source} onChange={e => setSource(e.target.value as typeof source)}>
          <option value="literal">Sample document</option><option value="capture">Captured event</option></select>}</Field>
      </div>
      {source === 'capture' ? <>
        <Field label="Event ID">{id => <input id={id} value={eventID} className="input mono" onChange={e => setEventID(e.target.value)} />}</Field>
        {canWrite && <label><input type="checkbox" checked={original} onChange={e => setOriginal(e.target.checked)} /> Audit and evaluate original values</label>}
      </> : <Field label="Sample document">{id => <textarea id={id} className="input mono" rows={5} value={sample} onChange={e => setSample(e.target.value)} />}</Field>}
      <Field label="Pinned inputs (JSON)" hint="Supply clock, id or draw values for reproducible expressions.">{id =>
        <textarea id={id} className="input mono" rows={3} value={pinned} onChange={e => setPinned(e.target.value)} />}</Field>
      <div><button className="btn" onClick={() => void preview()} disabled={busy || source === 'capture' && !eventID}>Preview mapping</button></div>
      {result && <div className="col gap-8">
        <h3>Mapped output</h3>
        {result.protected && <p>Audited original diagnostic</p>}
        <CodeBlock code={result.output} />
        {result.grouping_key && <p>Grouping key <code>{result.grouping_key}</code></p>}
      </div>}
    </section>
  </div>;
}

export default function Mappings() {
  const { profile } = useParams('/app/mappings/:profile?');
  const workspace = useWorkspace();
  const list = useGet('/mapping-profiles');
  const current = list.data?.find(row => row.id === profile);
  return <div className="content col gap-16">
    <h1>Mappings</h1>
    {list.isPending ? <Loading /> : list.isError ? <ErrorState error={list.error} /> : <>
      <nav className="row wrap" aria-label="Mapping profiles">
        {(list.data ?? []).map(row => <Link key={row.id} className="btn" to={`/app/mappings/${row.id}`} aria-current={row.id === profile ? 'page' : undefined}>{row.name}</Link>)}
        {atLeast(workspace,'member') && <Link className="btn" to="/app/mappings">New mapping</Link>}
      </nav>
      {profile && !current ? <Empty title="Mapping unavailable" /> : <MappingEditor key={current ? `${current.id}:${current.revision}` : 'draft'} profile={current} />}
    </>}
  </div>;
}
