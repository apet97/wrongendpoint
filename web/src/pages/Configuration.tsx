import { FileCog } from 'lucide-react';
import { useState } from 'react';
import { call, currentWorkspaceId, useGet, useInvalidate, WrongEndpointError } from '../api';
import { CodeBlock, Empty, ErrorState, Loading, Tabs, confirm, toast, toastError } from '../components/ui';
import { dateTime } from '../lib/format';
import { Link, navigate, useParams } from '../router';

// Portable configuration: an administrator inspects the exact bytes of a
// configuration resource, approves that revision for portable export or
// revokes the approval. Every inspection and decision is audited; the review
// history below is read from the audit log.

const kinds = [
  { id: 'endpoint', label: 'Endpoints', one: 'Endpoint' },
  { id: 'destination', label: 'Destinations', one: 'Destination' },
  { id: 'route', label: 'Routes', one: 'Route' },
  { id: 'mock', label: 'Mocks', one: 'Mock' },
  { id: 'test_case', label: 'Test cases', one: 'Test case' },
] as const;
type Kind = typeof kinds[number]['id'];
type Row = { id: string; name: string };
type Preview = { fingerprint: string; review_fields: string[] | null; data: unknown };

const isKind = (v: string | undefined): v is Kind => kinds.some(k => k.id === v);
const kindLabel = (v: string) => kinds.find(k => k.id === v)?.one ?? v;
const verbs: Record<string, string> = {
  'portable.inspect': 'Inspected',
  'portable.approve': 'Approved for export',
  'portable.revoke': 'Approval revoked',
};

// One read per kind; only the selected kind's request is sent.
function useRows(kind: Kind) {
  const q = { query: { limit: 200 } };
  const lists = {
    endpoint: useGet('/endpoints', q, { enabled: kind === 'endpoint' }),
    destination: useGet('/destinations', q, { enabled: kind === 'destination' }),
    route: useGet('/routes', q, { enabled: kind === 'route' }),
    mock: useGet('/mocks', q, { enabled: kind === 'mock' }),
    test_case: useGet('/test-cases', q, { enabled: kind === 'test_case' }),
  };
  const list = lists[kind];
  return { ...list, rows: (list.data?.items ?? []) as Row[] };
}

function useResource(kind: Kind, id: string) {
  const init = { path: { id } };
  const items = {
    endpoint: useGet('/endpoints/{id}', init, { enabled: kind === 'endpoint' }),
    destination: useGet('/destinations/{id}', init, { enabled: kind === 'destination' }),
    route: useGet('/routes/{id}', init, { enabled: kind === 'route' }),
    mock: useGet('/mocks/{id}', init, { enabled: kind === 'mock' }),
    test_case: useGet('/test-cases/{id}', init, { enabled: kind === 'test_case' }),
  };
  const item = items[kind];
  return { ...item, row: item.data as Row | undefined };
}

function Resources({ kind }: { kind: Kind }) {
  const list = useRows(kind);
  if (list.isPending) return <Loading />;
  if (list.isError) return <ErrorState error={list.error} retry={() => void list.refetch()} />;
  if (!list.rows.length) return <p className="muted">No {kinds.find(k => k.id === kind)!.label.toLowerCase()} in this workspace.</p>;
  return (
    <ul className="feature-list" aria-label={kinds.find(k => k.id === kind)!.label}>
      {list.rows.map(row => <li key={row.id}><Link to={`/app/configuration/${kind}/${row.id}`}>{row.name}</Link></li>)}
    </ul>
  );
}

function Review({ kind, id }: { kind: Kind; id: string }) {
  const resource = useResource(kind, id);
  const [preview, setPreview] = useState<Preview>();
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  if (resource.isPending) return <Loading />;
  if (resource.isError) {
    if (resource.error instanceof WrongEndpointError && resource.error.status === 404)
      return <p role="status">This resource is unavailable.</p>;
    return <ErrorState error={resource.error} retry={() => void resource.refetch()} />;
  }
  const target = { path: { kind, id } };
  const act = async (run: () => Promise<unknown>, done: string) => {
    setBusy(true);
    try {
      await run();
      invalidate('/audit-log');
      toast(done);
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  const inspect = () => act(async () => setPreview(await call('get', '/portable-reviews/{kind}/{id}', target) as Preview), 'Portable bytes inspected.');
  const approve = (fingerprint: string) => act(() => call('put', '/portable-reviews/{kind}/{id}', { ...target, body: { fingerprint } }), 'Revision approved for portable export.');
  const revoke = async () => {
    if (!await confirm({ title: 'Revoke portable approval?', body: 'Portable exports will omit this resource until a reviewed revision is approved again.', label: 'Revoke approval', danger: true })) return;
    await act(() => call('delete', '/portable-reviews/{kind}/{id}', target), 'Portable approval revoked.');
  };
  return (
    <div className="panel">
      <div className="panel-head"><h2>{kindLabel(kind)}: {resource.row?.name}</h2></div>
      <div className="pad col">
        <p className="muted">Inspecting shows the exact bytes a portable export would contain for the current revision. Approval binds that revision's fingerprint; a later edit needs a new review.</p>
        <div className="row">
          <button type="button" className="btn" disabled={busy} onClick={() => void inspect()}>Inspect portable bytes</button>
          <button type="button" className="btn danger" disabled={busy} onClick={() => void revoke()}>Revoke approval</button>
        </div>
        {preview && <>
          <div>Review: {(preview.review_fields ?? []).join(', ')}</div>
          <CodeBlock code={JSON.stringify(preview.data, null, 2)} />
          <div className="muted">Fingerprint <code>{preview.fingerprint}</code></div>
          <div><button type="button" className="btn primary" disabled={busy} onClick={() => void approve(preview.fingerprint)}>Approve for export</button></div>
        </>}
      </div>
    </div>
  );
}

function History() {
  const [cursors, setCursors] = useState<string[]>([]);
  const q = useGet('/audit-log', { query: { limit: 25, action: 'portable.', cursor: cursors.at(-1) } });
  return (
    <div className="panel">
      <div className="panel-head"><h2>Review history</h2></div>
      <div className="pad col">
        {q.isPending ? <Loading /> : q.isError ? <ErrorState error={q.error} retry={() => void q.refetch()} /> : q.data.items?.length ? (
          <ul className="feature-list" aria-label="Review history">
            {q.data.items.map(entry => (
              <li key={entry.id}>
                <strong>{verbs[entry.action] ?? entry.action}</strong> · {isKind(entry.target_type)
                  ? <Link to={`/app/configuration/${entry.target_type}/${entry.target_id}`}>{kindLabel(entry.target_type)} {entry.target_id.slice(0, 8)}</Link>
                  : `${entry.target_type} ${entry.target_id}`}
                <div className="muted">{entry.actor_label} · {dateTime(entry.created_at)}</div>
              </li>
            ))}
          </ul>
        ) : <Empty icon={<FileCog />} title="No configuration reviews yet" />}
        {(cursors.length > 0 || q.data?.next_cursor) && <div className="row">
          <button type="button" className="btn" disabled={!cursors.length} onClick={() => setCursors(cursors.slice(0, -1))}>Newer reviews</button>
          <button type="button" className="btn" disabled={!q.data?.next_cursor} onClick={() => q.data?.next_cursor && setCursors([...cursors, q.data.next_cursor])}>Older reviews</button>
        </div>}
      </div>
    </div>
  );
}

export default function Configuration() {
  const params = useParams('/app/configuration/:kind?/:id?');
  const kind: Kind = isKind(params.kind) ? params.kind : 'endpoint';
  return (
    <section className="pane" aria-label="Configuration">
      <header className="page-head">
        <div className="grow"><h1>Configuration</h1></div>
        <a className="btn" href={`/api/v1/export?type=portable_credentials&workspace_id=${currentWorkspaceId() ?? ''}`}>Download portable export</a>
      </header>
      <div className="pane-scroll pad col">
        <p className="muted">Portable exports contain only approved resource revisions. Credentials travel as references that need material in the receiving workspace; endpoint tokens and destination verification are never exported.</p>
        <Tabs label="Resource kinds" value={kind} onChange={next => navigate(`/app/configuration/${next}`)} tabs={kinds.map(k => ({ id: k.id, label: k.label }))} />
        {params.id ? <div className="col">
          <Link to={`/app/configuration/${kind}`}>All {kinds.find(k => k.id === kind)!.label.toLowerCase()}</Link>
          <Review key={`${kind}/${params.id}`} kind={kind} id={params.id} />
        </div> : <Resources kind={kind} />}
        <History />
      </div>
    </section>
  );
}
