import { ArrowLeftRight, Equal } from 'lucide-react';
import { useMemo } from 'react';
import { useGet, type DiffEntry, type EventDetail } from '../api';
import { Page } from '../components/Shell';
import { Empty, ErrorState, Loading, Method } from '../components/ui';
import { dateTime } from '../lib/format';
import { flatten, type JsonLine } from '../lib/json';
import { Link, navigate, useParams } from '../router';

function show(v: unknown): string {
  if (v === undefined) return '';
  return typeof v === 'string' ? v : JSON.stringify(v);
}

function DiffTable({ title, entries }: { title: string; entries: DiffEntry[] }) {
  if (entries.length === 0) return null;
  return (
    <div className="panel">
      <div className="panel-head">
        <h2 className="grow">{title}</h2>
        <span className="faint num">
          {entries.length} difference{entries.length === 1 ? '' : 's'}
        </span>
      </div>
      <table className="table">
        <thead>
          <tr>
            <th>Path</th>
            <th className="tight">Change</th>
            <th>Left</th>
            <th>Right</th>
          </tr>
        </thead>
        <tbody>
          {entries.map((e, i) => (
            <tr key={i}>
              <td className="mono">{e.path}</td>
              <td className="tight">
                <span className={`badge ${e.kind === 'added' ? 'green' : e.kind === 'removed' ? 'red' : 'amber'}`}>{e.kind}</span>
              </td>
              <td className={`mono ${e.kind !== 'added' ? 'diff-del' : ''}`} style={{ overflowWrap: 'anywhere' }}>
                {show(e.left)}
              </td>
              <td className={`mono ${e.kind !== 'removed' ? 'diff-add' : ''}`} style={{ overflowWrap: 'anywhere' }}>
                {show(e.right)}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Side({ event, changed, side }: { event: EventDetail; changed: Map<string, string>; side: 'left' | 'right' }) {
  const parsed = useMemo(() => {
    if (event.body.encoding !== 'utf8') return null;
    try {
      return JSON.parse(event.body.data) as unknown;
    } catch {
      return null;
    }
  }, [event]);
  const lines = useMemo(() => (parsed === null ? [] : flatten(parsed, new Set<string>(), 5000)), [parsed]);
  const cls = (l: JsonLine) => {
    const kind = changed.get(l.path);
    if (!kind || l.kind === 'close') return '';
    if (kind === 'changed') return 'diff-chg';
    return (kind === 'removed' && side === 'left') || (kind === 'added' && side === 'right') ? (side === 'left' ? 'diff-del' : 'diff-add') : '';
  };
  return (
    <div className="pane" style={{ borderRight: side === 'left' ? '1px solid var(--border)' : 0 }}>
      <div className="pane-head">
        <Method method={event.method} />
        <Link to={`/app/events/${event.id}`} className="mono truncate grow link" title="Open event">
          {event.path}
        </Link>
        <span className="faint">{dateTime(event.received_at)}</span>
      </div>
      <div className="pane-scroll" tabIndex={0} role="region" aria-label={`${side === 'left' ? 'Left' : 'Right'} event body`}>
        {parsed === null ? (
          <pre className="code">{event.body.encoding === 'utf8' ? event.body.data : `[binary body, ${event.body.size} bytes]`}</pre>
        ) : (
          <div className="json">
            {lines.map((l, i) => (
              <div key={i} className={`json-line ${cls(l)}`}>
                <span style={{ width: 12 + l.depth * 16, flex: 'none' }} />
                <span className="json-val">
                  {l.key !== undefined && (
                    <>
                      <span className="j-key">{JSON.stringify(l.key)}</span>
                      <span className="j-punct">: </span>
                    </>
                  )}
                  {l.kind === 'leaf' && <span className={l.value === null ? 'j-null' : typeof l.value === 'string' ? 'j-str' : typeof l.value === 'number' ? 'j-num' : 'j-bool'}>{JSON.stringify(l.value)}</span>}
                  {l.kind === 'open' && <span className="j-punct">{l.bracket}</span>}
                  {l.kind === 'close' && <span className="j-punct">{l.bracket === '{' ? '}' : ']'}</span>}
                  {l.comma && <span className="j-punct">,</span>}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

/** Side-by-side comparison of two events with structural JSON differences. */
export default function Compare() {
  const { left = '', right = '' } = useParams('/app/compare/:left/:right');
  const diff = useGet('/events/{id}/compare/{other_id}', { path: { id: left, other_id: right } });
  const l = useGet('/events/{id}', { path: { id: left } });
  const r = useGet('/events/{id}', { path: { id: right } });
  const changed = useMemo(() => {
    const m = new Map<string, string>();
    for (const e of diff.data?.body ?? []) m.set(e.path, e.kind);
    return m;
  }, [diff.data]);

  if (diff.isPending || l.isPending || r.isPending) return <Loading />;
  if (diff.isError) return <ErrorState error={diff.error} />;
  if (l.isError || r.isError) return <ErrorState error={l.error ?? r.error} />;
  const d = diff.data;
  const meta: DiffEntry[] = [...(d.method ? [d.method] : []), ...(d.path ? [d.path] : [])];
  return (
    <Page
      wide
      title="Compare events"
      sub="Differences are computed on the redacted representations, so masked values never appear here."
      actions={
        <button className="btn" onClick={() => navigate(`/app/compare/${right}/${left}`)}>
          <ArrowLeftRight /> Swap sides
        </button>
      }
    >
      {d.identical ? (
        <div className="notice green">
          <Equal /> The two requests are identical: same method, path, headers, query and body.
        </div>
      ) : (
        <div className="row wrap">
          <span className="badge amber">{(d.body ?? []).length} body</span>
          <span className="badge amber">{(d.headers ?? []).length} header</span>
          <span className="badge amber">{(d.query ?? []).length} query</span>
          <span className="muted">differences{d.body_truncated ? ' (body list truncated)' : ''}</span>
        </div>
      )}
      <div className="panel" style={{ display: 'grid', gridTemplateColumns: 'minmax(0,1fr) minmax(0,1fr)', height: 'min(56vh, 520px)', overflow: 'hidden' }}>
        <Side event={l.data} changed={changed} side="left" />
        <Side event={r.data} changed={changed} side="right" />
      </div>
      <DiffTable title="Request line" entries={meta} />
      <DiffTable title={`Body (${d.body_kind})`} entries={d.body ?? []} />
      <DiffTable title="Headers" entries={d.headers ?? []} />
      <DiffTable title="Query parameters" entries={d.query ?? []} />
      {!d.identical && meta.length + (d.body ?? []).length + (d.headers ?? []).length + (d.query ?? []).length === 0 && <Empty title="No differences to list" />}
    </Page>
  );
}
