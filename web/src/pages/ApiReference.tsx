import { useQuery } from '@tanstack/react-query';
import { ChevronDown, Play, Search } from 'lucide-react';
import { useMemo, useState } from 'react';
import { currentWorkspaceId } from '../api';
import { CodeBlock, ErrorState, Loading, Spinner } from '../components/ui';

interface Schema {
  $ref?: string;
  type?: string | string[];
  format?: string;
  description?: string;
  enum?: unknown[];
  items?: Schema;
  properties?: Record<string, Schema>;
  required?: string[];
  default?: unknown;
  minimum?: number;
  maximum?: number;
}
interface Param {
  name: string;
  in: 'path' | 'query' | 'header';
  description?: string;
  required?: boolean;
  schema?: Schema;
}
interface Operation {
  operationId: string;
  summary: string;
  description?: string;
  tags: string[];
  parameters?: Param[];
  requestBody?: { content: Record<string, { schema: Schema }> };
  responses: Record<string, { description?: string; content?: Record<string, { schema: Schema }> }>;
  security?: unknown[];
  'x-origin'?: string;
  'x-required-role'?: string;
  'x-required-scope'?: string;
}
interface Spec {
  info: { title: string; version: string; description: string };
  paths: Record<string, Record<string, Operation>>;
  components: { schemas: Record<string, Schema> };
}

function refName(s?: Schema): string | undefined {
  return s?.$ref?.split('/').pop();
}

function typeLabel(s: Schema | undefined): string {
  if (!s) return '';
  const ref = refName(s);
  if (ref) return ref;
  if (s.type === 'array') return `${typeLabel(s.items)}[]`;
  const t = Array.isArray(s.type) ? s.type.join(' | ') : (s.type ?? 'any');
  if (s.enum) return s.enum.map((e) => JSON.stringify(e)).join(' | ');
  return s.format ? `${t} (${s.format})` : t;
}

function SchemaTable({ spec, schema, depth = 0 }: { spec: Spec; schema?: Schema; depth?: number }) {
  const resolved = schema?.$ref ? spec.components.schemas[refName(schema)!] : schema;
  if (!resolved) return null;
  if (resolved.type === 'array') return <SchemaTable spec={spec} schema={resolved.items} depth={depth} />;
  const props = Object.entries(resolved.properties ?? {});
  if (props.length === 0) return <div className="pad faint mono">{typeLabel(resolved)}</div>;
  return (
    <div className="kv" style={{ gridTemplateColumns: 'minmax(140px, 240px) minmax(0, 1fr)' }}>
      {props.map(([name, p]) => (
        <SchemaRow key={name} spec={spec} name={name} schema={p} required={resolved.required?.includes(name) ?? false} depth={depth} />
      ))}
    </div>
  );
}

function SchemaRow({ spec, name, schema, required, depth }: { spec: Spec; name: string; schema: Schema; required: boolean; depth: number }) {
  const [open, setOpen] = useState(false);
  const target = schema.type === 'array' ? schema.items : schema;
  const nested = refName(target);
  return (
    <>
      <div className="k">
        {name}
        {required && <span style={{ color: 'var(--red)' }}> *</span>}
      </div>
      <div className="v" style={{ fontFamily: 'var(--font-ui)', whiteSpace: 'normal' }}>
        {nested && depth < 3 ? (
          <button className="btn ghost sm" style={{ height: 20, padding: '0 4px', fontFamily: 'var(--font-mono)' }} aria-expanded={open} onClick={() => setOpen(!open)}>
            {typeLabel(schema)} <ChevronDown size={12} style={{ transform: open ? 'none' : 'rotate(-90deg)' }} />
          </button>
        ) : (
          <span className="mono muted">{typeLabel(schema)}</span>
        )}
        {schema.description && <div className="muted">{schema.description}</div>}
        {open && nested && (
          <div className="panel" style={{ marginTop: 6 }}>
            <SchemaTable spec={spec} schema={target} depth={depth + 1} />
          </div>
        )}
      </div>
    </>
  );
}

function TryIt({ method, path, op }: { method: string; path: string; op: Operation }) {
  const params = op.parameters ?? [];
  const [values, setValues] = useState<Record<string, string>>({});
  const [body, setBody] = useState(op.requestBody ? '{\n  \n}' : '');
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ status: number; ms: number; body: string } | null>(null);
  const url = () => {
    let p = path.replace(/\{([a-z_]+)\}/g, (_, n: string) => encodeURIComponent(values[n] ?? `{${n}}`));
    const qs = new URLSearchParams();
    for (const q of params.filter((x) => x.in === 'query')) if (values[q.name]) qs.set(q.name, values[q.name]!);
    if (qs.size) p += `?${qs}`;
    return `/api/v1${p}`;
  };
  const send = async () => {
    setBusy(true);
    const start = performance.now();
    try {
      const res = await fetch(url(), {
        method: method.toUpperCase(),
        headers: { 'X-WrongEndpoint-Workspace': currentWorkspaceId() ?? '', ...(body && method !== 'get' ? { 'Content-Type': 'application/json' } : {}) },
        body: method === 'get' || method === 'delete' ? undefined : body || undefined,
      });
      const text = await res.text();
      let pretty = text;
      try {
        pretty = JSON.stringify(JSON.parse(text), null, 2);
      } catch {
      }
      setResult({ status: res.status, ms: Math.round(performance.now() - start), body: pretty.slice(0, 20_000) });
    } catch (err) {
      setResult({ status: 0, ms: 0, body: String(err) });
    } finally {
      setBusy(false);
    }
  };
  const curl = `curl -X ${method.toUpperCase()} "$WRONGENDPOINT_URL${url()}" \\\n  -H "Authorization: Bearer $WRONGENDPOINT_TOKEN"${body && method !== 'get' && method !== 'delete' ? ` \\\n  -H 'Content-Type: application/json' -d '${body.replace(/\n\s*/g, ' ')}'` : ''}`;
  return (
    <div className="col">
      {params.filter((p) => p.in !== 'header').length > 0 && (
        <div className="form-grid">
          {params.filter((p) => p.in !== 'header').map((p) => (
            <div className="field" key={p.name}>
              <label htmlFor={`${op.operationId}-${p.name}`}>
                {p.name} <span className="faint">({p.in}{p.required ? ', required' : ''})</span>
              </label>
              <input id={`${op.operationId}-${p.name}`} className="input mono" placeholder={typeLabel(p.schema)} value={values[p.name] ?? ''} onChange={(e) => setValues({ ...values, [p.name]: e.target.value })} />
            </div>
          ))}
        </div>
      )}
      {op.requestBody && method !== 'get' && <textarea className="textarea mono" rows={6} spellCheck={false} aria-label="Request body" value={body} onChange={(e) => setBody(e.target.value)} />}
      <CodeBlock code={curl} />
      <div className="row">
        <button className={`btn ${method === 'get' ? 'primary' : ''}`} disabled={busy} onClick={() => void send()}>
          {busy ? <Spinner /> : <Play />} {method === 'get' ? 'Send request' : `Send ${method.toUpperCase()} (changes data)`}
        </button>
        <span className="faint">Runs in this workspace with your session.</span>
      </div>
      {result && (
        <div className="codeblock">
          <div className="row" style={{ padding: '6px 12px', borderBottom: '1px solid var(--border)' }}>
            <span className={`badge ${result.status >= 200 && result.status < 300 ? 'green' : 'red'}`}>{result.status || 'network error'}</span>
            <span className="muted num">{result.ms} ms</span>
          </div>
          <pre className="code" style={{ maxHeight: 320, overflow: 'auto' }} tabIndex={0} aria-label="Response body">
            {result.body || '(empty body)'}
          </pre>
        </div>
      )}
    </div>
  );
}

function OperationView({ spec, method, path, op }: { spec: Spec; method: string; path: string; op: Operation }) {
  const [open, setOpen] = useState(false);
  const reqSchema = op.requestBody?.content['application/json']?.schema ?? op.requestBody?.content['application/octet-stream']?.schema;
  const okCode = Object.keys(op.responses).find((c) => c.startsWith('2'));
  const okSchema = okCode ? op.responses[okCode]?.content?.['application/json']?.schema : undefined;
  return (
    <div className="panel" id={op.operationId}>
      <button className="list-row" style={{ height: 40, borderBottom: open ? '1px solid var(--border)' : 0 }} aria-expanded={open} onClick={() => setOpen(!open)}>
        <span className={`method ${method.toUpperCase()}`} style={{ width: 52 }}>
          {method.toUpperCase()}
        </span>
        <span className="mono">{path}</span>
        <span className="muted truncate grow">{op.summary}</span>
        {op['x-required-scope'] && <span className="badge outline">{op['x-required-scope']}</span>}
        <ChevronDown size={14} style={{ transform: open ? 'none' : 'rotate(-90deg)', color: 'var(--text-3)' }} />
      </button>
      {open && (
        <div className="panel-body col gap-16">
          {op.description && <p className="muted" style={{ whiteSpace: 'pre-wrap' }}>{op.description.replace(/`/g, '')}</p>}
          {(op.parameters ?? []).length > 0 && (
            <div className="col gap-4">
              <h3>Parameters</h3>
              <div className="kv panel">
                {(op.parameters ?? []).map((p) => (
                  <ParamRow key={p.in + p.name} p={p} />
                ))}
              </div>
            </div>
          )}
          {reqSchema && (
            <div className="col gap-4">
              <h3>Request body · {typeLabel(reqSchema)}</h3>
              <div className="panel">
                <SchemaTable spec={spec} schema={reqSchema} />
              </div>
            </div>
          )}
          <div className="col gap-4">
            <h3>
              Response {okCode}
              {okSchema ? ` · ${typeLabel(okSchema)}` : ''}
            </h3>
            {okSchema ? (
              <div className="panel">
                <SchemaTable spec={spec} schema={okSchema} />
              </div>
            ) : (
              <span className="muted">No response body.</span>
            )}
            <span className="faint">Errors use application/problem+json with a stable code and the request id.</span>
          </div>
          {op['x-origin'] === 'ingest' ? (
            <p className="muted">Send to the saved route URL on the ingest origin using a workspace bearer token. The TypeScript SDK provides <code>proxy.forward</code>.</p>
          ) : <div className="col gap-4">
            <h3>Try it</h3>
            <TryIt method={method} path={path} op={op} />
          </div>}
        </div>
      )}
    </div>
  );
}

function ParamRow({ p }: { p: Param }) {
  return (
    <>
      <div className="k">
        {p.name}
        {p.required && <span style={{ color: 'var(--red)' }}> *</span>}
      </div>
      <div className="v" style={{ fontFamily: 'var(--font-ui)', whiteSpace: 'normal' }}>
        <span className="mono muted">
          {p.in} · {typeLabel(p.schema)}
          {p.schema?.default !== undefined ? ` · default ${JSON.stringify(p.schema.default)}` : ''}
        </span>
        {p.description && <div className="muted">{p.description}</div>}
      </div>
    </>
  );
}

export default function ApiReference() {
  const q = useQuery({ queryKey: ['openapi'], queryFn: async () => (await fetch('/api/v1/openapi.json')).json() as Promise<Spec>, staleTime: Infinity });
  const [filter, setFilter] = useState('');
  const groups = useMemo(() => {
    const out = new Map<string, Array<{ method: string; path: string; op: Operation }>>();
    for (const [path, item] of Object.entries(q.data?.paths ?? {})) {
      for (const [method, op] of Object.entries(item)) {
        if (!op?.operationId) continue;
        const needle = filter.trim().toLowerCase();
        if (needle && !`${method} ${path} ${op.summary} ${op.operationId}`.toLowerCase().includes(needle)) continue;
        const tag = op.tags?.[0] ?? 'Other';
        out.set(tag, [...(out.get(tag) ?? []), { method, path, op }]);
      }
    }
    return out;
  }, [q.data, filter]);
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const spec = q.data;
  const total = [...groups.values()].reduce((n, g) => n + g.length, 0);
  return (
    <div className="page">
      <header className="page-head">
        <div className="col grow" style={{ gap: 0 }}>
          <h1>API reference</h1>
          <span className="sub">
            REST API v{spec.info.version} · OpenAPI 3.1 at{' '}
            <a className="link" href="/api/v1/openapi.yaml">
              /api/v1/openapi.yaml
            </a>{' '}
            and{' '}
            <a className="link" href="/api/v1/openapi.json">
              .json
            </a>
          </span>
        </div>
        <div className="search" style={{ width: 260 }}>
          <Search />
          <input className="input" placeholder="Filter operations" aria-label="Filter operations" value={filter} onChange={(e) => setFilter(e.target.value)} />
        </div>
      </header>
      <div className="page-body">
        <div className="content">
          <div className="panel">
            <div className="panel-body col">
              {spec.info.description.split('\n\n').map((block, i) =>
                block.startsWith('## ') ? (
                  <h2 key={i}>{block.slice(3)}</h2>
                ) : (
                  <p key={i} className="muted">
                    {block.replace(/`/g, '')}
                  </p>
                ),
              )}
            </div>
          </div>
          <span className="faint">{total} operations</span>
          {[...groups.entries()].map(([tag, ops]) => (
            <div key={tag} className="col">
              <h2>{tag}</h2>
              {ops.map((o) => (
                <OperationView key={o.op.operationId} spec={spec} {...o} />
              ))}
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
