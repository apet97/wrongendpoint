import { useState } from 'react';
import { api, atLeast, useFeaturePages, useInvalidate } from '../api';
import { CodeBlock, ErrorState, Field, Loading, toast, toastError } from '../components/ui';
import { FeatureForm, FeaturePanel, formValue, IssuedSecret, MoreFeatureResults } from '../components/FeatureForms';
import { navigate, useParams } from '../router';
import { useSession } from '../session';

type Action = 'execute' | 'mirror' | 'return';
const methodNames = ['POST', 'GET', 'HEAD', 'PUT', 'PATCH', 'DELETE'] as const;

function TunnelDetails({ id, admin, member }: { id: string; admin: boolean; member: boolean }) {
  const bindings = useFeaturePages('/tunnels/{id}/bindings', id, (cursor, signal) => api.call('get', '/tunnels/{id}/bindings', { path: { id }, query: { cursor }, signal }));
  const jobs = useFeaturePages('/tunnels/{id}/jobs', id, (cursor, signal) => api.call('get', '/tunnels/{id}/jobs', { path: { id }, query: { cursor }, signal }), { refetchInterval: 3000 });
  const [enrollment, setEnrollment] = useState<string>();
  const [action, setAction] = useState<Action>('execute');
  const [bindingID, setBindingID] = useState('');
  const invalidate = useInvalidate();
  const active = (bindings.data ?? []).filter(binding => !binding.revoked_at);
  const binding = active.find(item => item.id === bindingID);
  const consent = active.map(({ id, local_url, method, action, source_id, allowed_headers }) => ({ id, local_url, method, action, source_id, allowed_headers }));
  const cases = useFeaturePages('/test-cases', '', (cursor, signal) => api.call('get', '/test-cases', { query: { cursor }, signal }), { enabled: admin && action === 'execute' });
  const endpoints = useFeaturePages('/endpoints', '', (cursor, signal) => api.call('get', '/endpoints', { query: { cursor }, signal }), { enabled: admin && action !== 'execute' });
  const error = bindings.error ?? jobs.error;
  if (error) return <ErrorState error={error} />;
  return <>
    <FeaturePanel title="Agent enrollment">
      <p>Review and save the bindings as <code>consent.json</code> on the agent machine. Set <code>WRONGENDPOINT_TUNNEL_ENROLLMENT</code> to the issued credential.</p>
      <CodeBlock code={`wrongendpoint listen --tunnel ${id} --bindings consent.json`} />
      {bindings.hasNextPage && <MoreFeatureResults query={bindings} label="More bindings" />}
      {!bindings.hasNextPage && consent.length > 0 && <details><summary>Agent consent manifest</summary><CodeBlock code={JSON.stringify(consent, null, 2)} /></details>}
      {admin && <div className="feature-actions">
        <button className="btn" onClick={async () => {
          try {
            const issue = await api.call('post', '/tunnels/{id}/enrollment', { path: { id } });
            setEnrollment(issue.token);
            invalidate('/tunnels');
          } catch (e) { toastError(e); }
        }}>Issue enrollment credential</button>
        <button className="btn" onClick={async () => {
          try {
            await api.call('delete', '/tunnels/{id}/enrollment', { path: { id } });
            invalidate('/tunnels');
            toast('Enrollment revoked');
          } catch (e) { toastError(e); }
        }}>Revoke enrollment</button>
      </div>}
    </FeaturePanel>
    <FeaturePanel title="Service bindings">
      {bindings.isPending ? <Loading /> : active.length === 0 ? <p className="muted">No services approved.</p> : <ul className="feature-list">
        {active.map(b => <li key={b.id}>
          <div><strong>{b.name}</strong><div className="muted">{b.action} · {b.method} <code>{b.local_url}</code></div></div>
          {admin && <button className="btn sm" onClick={async () => {
            try {
              await api.call('delete', '/tunnels/{id}/bindings/{binding_id}', { path: { id, binding_id: b.id } });
              invalidate('/tunnels');
              toast('Service binding revoked');
            } catch (e) { toastError(e); }
          }} aria-label={`Revoke ${b.name}`}>Revoke</button>}
        </li>)}
      </ul>}
      {admin && <FeatureForm submit="Approve service" onSubmit={async data => {
        await api.call('post', '/tunnels/{id}/bindings', {
          path: { id },
          body: { name: formValue(data, 'name'), local_url: formValue(data, 'url'),
            method: formValue(data, 'method') as typeof methodNames[number], action, source_id: formValue(data, 'source'),
            allowed_headers: action === 'return' ? undefined : formValue(data, 'headers').split(',').map(name => name.trim()).filter(Boolean) },
        });
        invalidate('/tunnels');
        toast('Service binding approved');
      }}>
        <Field label="Service name">{field => <input id={field} name="name" maxLength={100} required />}</Field>
        <Field label="Action">{field => <select id={field} value={action} onChange={e => setAction(e.target.value as Action)}>
          <option value="execute">Run saved test</option><option value="mirror">Mirror captured request</option><option value="return">Return capture to enrolled endpoint</option>
        </select>}</Field>
        <Field label={action === 'execute' ? 'Saved URL test' : 'Capture endpoint'}>{field =>
          <select id={field} name="source" required key={action}>
            <option value="">Choose a source</option>
            {(action === 'execute' ? cases.data?.filter(c => c.target.type === 'url') : endpoints.data)?.map(item =>
              <option key={item.id} value={item.id}>{item.name}</option>)}
          </select>}</Field>
        <MoreFeatureResults query={action === 'execute' ? cases : endpoints} label="More sources" />
        {action !== 'return' && <Field label="Allowed application headers" hint="Separate header names with commas. Content-Type is included.">
          {field => <input id={field} name="headers" placeholder="X-Event-Type" />}
        </Field>}
        <Field label={action === 'return' ? 'Designated return URL' : 'Exact loopback URL'}>{field => <input id={field} type="url" name="url" required />}</Field>
        <Field label="HTTP method">{field => <select id={field} name="method">{methodNames.map(m => <option key={m}>{m}</option>)}</select>}</Field>
      </FeatureForm>}
    </FeaturePanel>
    {member && active.length > 0 && <FeaturePanel title="Queue a job">
      <FeatureForm submit="Queue job" onSubmit={async (data, key) => {
        if (!binding) return;
        const path = { id, binding_id: binding.id };
        const init = { path, body: { event_id: formValue(data, 'event') || undefined }, idempotencyKey: key };
        if (binding.action === 'execute') await api.call('post', '/tunnels/{id}/bindings/{binding_id}/execute', init);
        if (binding.action === 'mirror') await api.call('post', '/tunnels/{id}/bindings/{binding_id}/mirror', init);
        if (binding.action === 'return') await api.call('post', '/tunnels/{id}/bindings/{binding_id}/return', init);
        invalidate('/tunnels');
        toast('Job queued');
      }}>
        <Field label="Approved service">{field => <select id={field} value={bindingID} onChange={e => setBindingID(e.target.value)} required>
          <option value="">Choose a service</option>{active.map(b => <option key={b.id} value={b.id}>{b.name}</option>)}
        </select>}</Field>
        {binding && binding.action !== 'execute' && <Field label="Captured event ID">{field => <input id={field} name="event" required />}</Field>}
      </FeatureForm>
    </FeaturePanel>}
    <FeaturePanel title="Execution and mirror receipts">
      {jobs.isPending ? <Loading /> : !jobs.data?.length ? <p className="muted">No jobs queued.</p> : <ul className="feature-list">
        {jobs.data.map(j => <li key={j.id}>
          <div><strong>{bindings.data?.find(b => b.id === j.binding_id)?.name ?? 'Service'}</strong>
            <div>{j.status}{j.response_status ? ` · HTTP ${j.response_status}` : ''}</div><code>{j.id}</code></div>
          {admin && j.status === 'pending' && <button className="btn sm" onClick={async () => {
            try {
              await api.call('delete', '/tunnels/{id}/jobs/{job_id}', { path: { id, job_id: j.id } });
              invalidate('/tunnels');
            } catch (e) { toastError(e); }
          }}>Cancel</button>}
          {admin && j.status === 'held' && <button className="btn sm" onClick={async () => {
            if (!window.confirm('Close this hold with the outcome recorded as unknown?')) return;
            try {
              await api.call('post', '/tunnels/{id}/jobs/{job_id}/abandon', { path: { id, job_id: j.id } });
              invalidate('/tunnels');
            } catch (e) { toastError(e); }
          }}>Close hold</button>}
        </li>)}
      </ul>}
    </FeaturePanel>
    <MoreFeatureResults query={jobs} label="More receipts" />
    {enrollment && <IssuedSecret title="Tunnel enrollment credential" text={enrollment} onClose={() => setEnrollment(undefined)} />}
  </>;
}

export default function Tunnels() {
  const { id } = useParams('/app/tunnels/:id?');
  const { workspace } = useSession();
  const admin = atLeast(workspace, 'admin') && !workspace?.is_demo;
  const list = useFeaturePages('/tunnels', '', (cursor, signal) => api.call('get', '/tunnels', { query: { cursor }, signal }), { refetchInterval: 4000 });
  const invalidate = useInvalidate();
  const selected = list.data?.find(t => t.id === id) ?? (!id ? list.data?.[0] : undefined);
  return <div className="feature-page">
    <div className="page-head"><h1>Tunnels</h1></div>
    <div className="feature-content">
      {list.error ? <ErrorState error={list.error} retry={list.refetch} /> : list.isPending ? <Loading /> : <>
        <FeaturePanel title="Named sessions">
          {list.data?.length ? <Field label="Tunnel">{field => <select id={field} value={selected?.id ?? ''} onChange={e => navigate('/app/tunnels/' + e.target.value)}>
            {!selected && <option value="">Choose a tunnel</option>}
            {list.data?.map(t => <option key={t.id} value={t.id}>{t.name}</option>)}
          </select>}</Field> : <p className="muted">No tunnels created.</p>}
          {selected && <p>{selected.revoked_at ? 'Revoked' : selected.expires_at && Date.parse(selected.expires_at) > Date.now() ? 'Connected' : 'Offline'}</p>}
          <MoreFeatureResults query={list} label="More tunnels" />
          {admin && <FeatureForm submit="Create tunnel" onSubmit={async data => {
            const tunnel = await api.call('post', '/tunnels', { body: { name: formValue(data, 'name') } });
            invalidate('/tunnels');
            navigate('/app/tunnels/' + tunnel.id);
          }}><Field label="Tunnel name">{field => <input id={field} name="name" maxLength={100} required />}</Field></FeatureForm>}
        </FeaturePanel>
        {(id || selected?.id) && <TunnelDetails key={workspace?.id + (id || selected!.id)} id={id || selected!.id} admin={admin} member={atLeast(workspace, 'member') && !workspace?.is_demo} />}
      </>}
    </div>
  </div>;
}
