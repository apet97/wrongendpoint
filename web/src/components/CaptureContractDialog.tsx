import { useState } from 'react';
import { call, errorMessage, useGet, type components } from '../api';
import { CodeBlock, Dialog, ErrorState, Field, Loading } from './ui';

type Finding = components['schemas']['ContractFinding'];

export function CaptureContractDialog({ eventID, originalAllowed, close }: { eventID: string; originalAllowed: boolean; close: () => void }) {
  const contracts = useGet('/contracts');
  const [selected, select] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [inferred, setInferred] = useState('');
  const [finding, setFinding] = useState<Finding>();
  const contract = contracts.data?.find(c => c.id === selected);
  async function compute(action: 'infer' | 'validate', original = false) {
    setBusy(true);
    setError('');
    setFinding(undefined);
    setInferred('');
    try {
      if (action === 'infer') {
        const schema = original
          ? await call('post', '/schema/infer-original', { body: { event_id: eventID } })
          : await call('post', '/schema/infer', { body: { event_id: eventID } });
        setInferred(JSON.stringify(schema, null, 2));
      } else if (contract) {
        const init = { path: { id: contract.id }, body: { event_id: eventID, revision: contract.approved_revision ?? contract.revision } };
        setFinding(original ? await call('post', '/contracts/{id}/diagnose', init) : await call('post', '/contracts/{id}/preview', init));
      }
    } catch (err) { setError(errorMessage(err)); } finally { setBusy(false); }
  }
  return <Dialog title="Inspect request contract" wide onClose={close}>
    <div className="col">
      <div className="row wrap">
        <button className="btn" disabled={busy} onClick={() => void compute('infer')}>Infer visible JSON schema</button>
        {originalAllowed && <button className="btn" disabled={busy} onClick={() => void compute('infer', true)}>Audit and infer original</button>}
      </div>
      {contracts.isPending && <Loading />}
      {contracts.isError && <ErrorState error={contracts.error} />}
      <Field label="Customer contract">{field => <select className="select" id={field} value={selected} onChange={e => select(e.target.value)}>
        <option value="">Choose a contract</option>
        {(contracts.data ?? []).map(c => <option key={c.id} value={c.id}>{c.name} · revision {c.approved_revision ?? c.revision}</option>)}
      </select>}</Field>
      <div className="row wrap">
        <button className="btn primary" disabled={busy || !contract} onClick={() => void compute('validate')}>Validate visible request</button>
        {originalAllowed && <button className="btn" disabled={busy || !contract} onClick={() => void compute('validate', true)}>Audit and validate original</button>}
      </div>
      {error && <p role="alert" className="notice red">{error}</p>}
      {inferred && <CodeBlock code={inferred} />}
      {finding && <div role="status">
        <strong>{finding.operation && `${finding.operation} · `}{finding.outcome.replaceAll('_', ' ')}</strong>
        {!!finding.issues?.length && <ul>{finding.issues.map((issue, i) => <li key={i}>{issue.location} · {issue.code.replaceAll('_', ' ')}</li>)}</ul>}
      </div>}
    </div>
  </Dialog>;
}
