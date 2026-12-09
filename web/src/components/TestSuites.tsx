import { useState } from 'react';
import { call, errorMessage, useGet, useInvalidate, type components } from '../api';
import { CodeBlock, Dialog, Empty, ErrorState, Field, Loading, toast, toastError } from './ui';
import { Link, navigate } from '../router';

type Definition = components['schemas']['TestSuiteDefinition'];
type Suite = components['schemas']['TestSuite'];
type Result = components['schemas']['SuiteCaseResult'];
type Run = components['schemas']['TestMatrixRun'];
type Snapshot = components['schemas']['SuiteSnapshot'];

function SuiteEditor({ suite, onClose }: { suite?: Suite; onClose: () => void }) {
  const cases = useGet('/test-cases', { query: { limit: 100 } });
  const [source, setSource] = useState(() => {
    if (!suite) return JSON.stringify({ name: '', cases: [] }, null, 2);
    const { id: _, revision: __, ...definition } = suite;
    return JSON.stringify(definition, null, 2);
  });
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  const save = async () => {
    setBusy(true);
    setError('');
    try {
      const body = JSON.parse(source) as Definition;
      const row = suite
        ? await call('put', '/test-suites/{id}', { path: { id: suite.id }, query: { revision: suite.revision }, body })
        : await call('post', '/test-suites', { body });
      invalidate('/test-suites');
      navigate('/app/tests/suites/' + row.id);
      toast(`Published suite revision ${row.revision}.`);
      onClose();
    } catch (error) { setError(errorMessage(error)); }
    finally { setBusy(false); }
  };
  return <Dialog title={suite ? 'Edit integration suite' : 'New integration suite'} onClose={onClose} wide
    footer={<><button className="btn" onClick={onClose}>Cancel</button>
      <button className="btn primary" disabled={busy} onClick={() => void save()}>Publish revision</button></>}>
    <Field label="Add a saved case">{id => <select id={id} aria-describedby="suite-cases-hint" className="select" value="" onChange={event => {
      if (!event.target.value) return;
      try {
        const draft = JSON.parse(source) as Definition;
        const name = `case-${(draft.cases?.length ?? 0) + 1}`;
        setSource(JSON.stringify({ ...draft, cases: [...draft.cases ?? [], { name, test_case_id: event.target.value }] }, null, 2));
        setError('');
      } catch (error) { setError(errorMessage(error)); }
    }}>
      <option value="">Choose case</option>
      {cases.data?.items?.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
    </select>}</Field>
    <p id="suite-cases-hint" className="muted">Mock cases need a named strict fixture. CEL expressions can use <code>pinned.fixture</code>, <code>pinned.parameters</code>, and <code>pinned.results</code>.</p>
    <Field label="Suite definition (JSON)">{id => <textarea id={id} className="input mono" rows={15} spellCheck={false} value={source}
      onChange={event => setSource(event.target.value)} />}</Field>
    {error && <p role="alert" className="error">{error}</p>}
  </Dialog>;
}

function SnapshotReview({ run, result, baseline, close }: { run: Run; result: Result; baseline?: Snapshot; close: () => void }) {
  const observation = useGet('/test-runs/{id}', { path: { id: result.test_run_id ?? '' } }, { enabled: !!result.test_run_id });
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  const data = observation.data;
  const canApprove = !!data?.response && !data.response_protected && !data.response.body.truncated && !!result.actual_sha256;
  return <Dialog title={`Review ${result.row} / ${result.name}`} onClose={close} wide footer={<>
    <button className="btn" onClick={close}>Close</button>
    <button className="btn primary" disabled={!canApprove || busy} onClick={async () => {
      if (!result.actual_sha256) return;
      setBusy(true);
      try {
        await call('post', '/test-suites/{id}/snapshots', { path: { id: run.suite_id }, body: {
          run_id: run.id, row: result.row, case: result.name, expected_revision: result.snapshot_revision ?? 0,
          observed_sha256: result.actual_sha256,
        } });
        invalidate('/test-suites');
        toast('Snapshot approved. Run the suite again to compare against it.');
        close();
      } catch (error) { toastError(error); }
      finally { setBusy(false); }
    }}>Approve snapshot</button>
  </>}>
    <h3>Approved snapshot</h3>
    {baseline ? <CodeBlock code={baseline.document} /> : <p className="muted">No approved snapshot.</p>}
    <h3>Observed response</h3>
    {observation.isPending ? <Loading /> : observation.isError ? <ErrorState error={observation.error} /> :
      canApprove ? <CodeBlock code={data.response!.body.data ?? ''} /> : <p className="muted">The observation is unavailable.</p>}
  </Dialog>;
}

export default function TestSuites({ selected, canWrite, canApprove }: { selected?: string; canWrite: boolean; canApprove: boolean }) {
  const list = useGet('/test-suites', { query: { limit: 100 } });
  const current = useGet('/test-suites/{id}', { path: { id: selected ?? '' } }, { enabled: !!selected });
  const suite = current.data;
  const [editor, setEditor] = useState<'new' | 'edit'>();
  const [busy, setBusy] = useState(false);
  const [receipt, setReceipt] = useState<Run>();
  const [runID, setRunID] = useState('');
  const [review, setReview] = useState<Result>();
  const [runKey, setRunKey] = useState(() => crypto.randomUUID());
  const retained = useGet('/test-suite-runs/{id}', { path: { id: runID } }, {
    enabled: !!runID,
    refetchInterval: query => (query.state.data as Run | undefined)?.status === 'running' ? 1000 : false,
  });
  const run = retained.data ?? receipt;
  const snapshots = useGet('/test-suites/{id}/snapshots', { path: { id: selected ?? '' }, query: { revision: run?.revision ?? suite?.revision } },
    { enabled: !!suite && canApprove && !!suite.cases?.some(item => item.snapshot) });
  const start = async () => {
    if (!suite) return;
    setBusy(true);
    try {
      const res = await call('post', '/test-suites/{id}/runs', {
        path: { id: suite.id }, body: { revision: suite.revision }, idempotencyKey: runKey,
      });
      setReceipt(res);
      setRunID(res.id);
      setRunKey(crypto.randomUUID());
    } catch (error) { toastError(error); }
    finally { setBusy(false); }
  };
  return <div className="col gap-12">
    <div className="toolbar">
      <label className="row gap-8">Suite <select className="select" value={selected ?? ''} onChange={event => {
        setReceipt(undefined); setRunID(''); setRunKey(crypto.randomUUID());
        navigate('/app/tests/suites' + (event.target.value ? '/' + event.target.value : ''));
      }}>
        <option value="">Choose suite</option>
        {list.data?.items?.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
      </select></label>
      {canWrite && <button className="btn primary" onClick={() => setEditor('new')}>New suite</button>}
    </div>
    {list.isPending ? <Loading /> : list.isError ? <ErrorState error={list.error} /> :
      !list.data?.items?.length && <Empty title="No integration suites" />}
    {selected && current.isError && <ErrorState error={current.error} />}
    {suite && <section className="panel pad col gap-12">
      <div className="row gap-8" style={{ flexWrap: 'wrap' }}>
        <h2 className="grow">{suite.name}</h2><span>Revision {suite.revision}</span>
        {canWrite && <>
          <button className="btn" onClick={() => setEditor('edit')}>Edit suite</button>
          <button className="btn primary" disabled={busy || run?.status === 'running'} onClick={() => void start()}>{busy || run?.status === 'running' ? 'Running…' : 'Run suite'}</button>
        </>}
      </div>
      <ol>{suite.cases?.map(item => <li key={item.name}>
        <Link to={'/app/tests/cases/' + item.test_case_id}>{item.name}</Link>{item.snapshot && ' · Snapshot'}
      </li>)}</ol>
      <CodeBlock code={`wrongendpoint test run --suite ${suite.id} --revision ${suite.revision} --format junit`} />
    </section>}
    <form className="row gap-8" onSubmit={event => {
      event.preventDefault();
      const data = new FormData(event.currentTarget);
      setRunID(String(data.get('run') ?? '').trim());
      setReceipt(undefined);
    }}>
      <Field label="Retained suite run ID">{id => <input id={id} name="run" className="input mono" required />}</Field>
      <button className="btn" type="submit">Open run</button>
    </form>
    {!!runID && retained.isError && <ErrorState error={retained.error} />}
    {run && <section className="panel pad col gap-12" aria-label="Suite results">
      <h2>Suite results</h2><p role="status">{run.status} · {run.cases?.length ?? 0} of {run.total} recorded</p>
      <code>{run.id}</code>
      <div role="region" aria-label="Case results" tabIndex={0} style={{ overflowX: 'auto' }}>
        <table className="table"><thead><tr><th scope="col">Row</th><th scope="col">Case</th><th scope="col">Result</th><th scope="col">Snapshot</th></tr></thead>
          <tbody>{run.cases?.map(item => <tr key={item.row + ':' + item.name}>
            <td>{item.row}</td><td>{item.name}</td><td>{item.status}{item.failure && <p className="muted">{item.failure}</p>}</td>
            <td>{item.snapshot ?? '—'}
              {canApprove && item.actual_sha256 && ['missing', 'different'].includes(item.snapshot ?? '') && run.suite_id === selected &&
                <button className="btn sm" onClick={() => setReview(item)}>Review snapshot</button>}
            </td>
          </tr>)}</tbody>
        </table>
      </div>
    </section>}
    {editor && <SuiteEditor suite={editor === 'edit' ? suite : undefined} onClose={() => setEditor(undefined)} />}
    {run && review && <SnapshotReview run={run} result={review}
      baseline={snapshots.data?.find(item => item.row === review.row && item.case === review.name)} close={() => setReview(undefined)} />}
  </div>;
}
