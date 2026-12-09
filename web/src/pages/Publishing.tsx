import { useState } from 'react';
import { api, atLeast, useGet, useFeaturePages, useInvalidate } from '../api';
import { ErrorState, Field, Loading, toast, toastError } from '../components/ui';
import { FeatureForm, FeaturePanel, formValue, IssuedSecret, MoreFeatureResults } from '../components/FeatureForms';
import { SubscriberDeliveries } from '../components/SubscriberDeliveries';
import { navigate, useParams } from '../router';
import { useSession } from '../session';

function SigningKeys({ id, sub }: { id: string; sub: string }) {
  const path = { id, subscription_id: sub };
  const keys = useGet('/publishers/{id}/subscriptions/{subscription_id}/keys', { path });
  const invalidate = useInvalidate();
  const [issued, setIssued] = useState<string>();
  return <div className="feature-form">
    {keys.error && <ErrorState error={keys.error} />}
    {keys.data?.map(key => <div key={key.id} className="feature-actions">
      <code>{key.id}</code><span>{key.active_until ? `Overlap until ${new Date(key.active_until).toLocaleString()}` : 'Current key'}</span>
      {key.active_until && <button className="btn sm" onClick={async () => {
        try {
          await api.call('delete', '/publishers/{id}/subscriptions/{subscription_id}/keys/{key_id}', { path: { ...path, key_id: key.id } });
          invalidate('/publishers');
          toast('Overlap key retired');
        } catch (e) { toastError(e); }
      }}>Retire key</button>}
    </div>)}
    <FeatureForm submit="Rotate signing key" onSubmit={async data => {
      const key = await api.call('post', '/publishers/{id}/subscriptions/{subscription_id}/keys', {
        path, body: { overlap_seconds: Number(formValue(data, 'overlap')) },
      });
      setIssued(key.secret);
      invalidate('/publishers');
    }}>
      <Field label="Overlap in seconds">{field => <input type="number" id={field} name="overlap" min={0} max={86400} defaultValue={3600} required />}</Field>
    </FeatureForm>
    {issued && <IssuedSecret title="Subscriber signing key" text={issued} onClose={() => setIssued(undefined)} />}
  </div>;
}

function Customer({ id, customerID, topics, admin }: { id: string; customerID: string; topics: string[]; admin: boolean }) {
  const path = { id, customer_id: customerID };
  const [cursor, setCursor] = useState<string>();
  const analytics = useGet('/publishers/{id}/customers/{customer_id}', { path, query: { cursor } }, { refetchInterval: 5000 });
  const destinations = useFeaturePages('/destinations', '', (cursor, signal) => api.call('get', '/destinations', { query: { cursor }, signal }), { enabled: admin });
  const invalidate = useInvalidate();
  const [issued, setIssued] = useState<{ title: string; text: string }>();
  const [keys, setKeys] = useState<string>();
  if (analytics.error) return <ErrorState error={analytics.error} retry={analytics.refetch} />;
  if (!analytics.data) return <Loading />;
  const data = analytics.data;
  return <>
    <FeaturePanel title="Customer subscriptions">
      {admin && <div className="feature-actions">
        <a className="btn" href="/subscriber-portal">Open subscriber portal</a>
        <button className="btn" onClick={async () => {
          try {
            const portal = await api.call('post', '/publishers/{id}/customers/{customer_id}/portal', { path });
            setIssued({ title: 'Customer portal credential', text: portal.token });
          } catch (e) { toastError(e); }
        }}>Issue portal credential</button>
        <button className="btn" onClick={async () => {
          try {
            await api.call('delete', '/publishers/{id}/customers/{customer_id}/portal', { path });
            toast('Portal credential revoked');
          } catch (e) { toastError(e); }
        }}>Revoke portal credential</button>
      </div>}
      {data.subscriptions?.length ? <ul className="feature-list">
        {data.subscriptions.map(s => <li key={s.id}>
          <div><strong>{s.topic}</strong><div>{s.revoked_at ? 'Revoked' : s.enabled ? 'Enabled' : 'Paused'}</div>
            <code>{destinations.data?.find(d => d.id === s.destination_id)?.name ?? s.destination_id}</code></div>
          {admin && !s.revoked_at && <div className="feature-actions">
            <button className="btn sm" aria-expanded={keys === s.id} onClick={() => setKeys(keys === s.id ? undefined : s.id)}>Signing keys</button>
            <button className="btn sm" onClick={async () => {
              try {
                await api.call('delete', '/publishers/{id}/subscriptions/{subscription_id}', { path: { id, subscription_id: s.id } });
                if (keys === s.id) setKeys(undefined);
                invalidate('/publishers');
                toast('Subscription revoked');
              } catch (e) { toastError(e); }
            }}>Revoke</button>
          </div>}
        </li>)}
      </ul> : <p className="muted">No subscriptions.</p>}
      {keys && <SigningKeys key={keys} id={id} sub={keys} />}
      {admin && <FeatureForm submit="Create subscription" onSubmit={async form => {
        const subscription = await api.call('post', '/publishers/{id}/customers/{customer_id}/subscriptions', {
          path, body: { topic: formValue(form, 'topic'), destination_id: formValue(form, 'destination'), deduplicates: form.has('dedup') },
        });
        setIssued({ title: 'Subscriber signing key', text: subscription.key.secret });
        invalidate('/publishers');
      }}>
        <TopicField topics={topics} />
        <Field label="Verified destination">{field => <select id={field} name="destination" required>
          <option value="">Choose a destination</option>
          {destinations.data?.filter(d => d.verified && ['challenge', 'well_known'].includes(d.verification_method)).map(d =>
            <option key={d.id} value={d.id}>{d.name}</option>)}
        </select>}</Field>
        <MoreFeatureResults query={destinations} label="More destinations" />
        {destinations.error && <ErrorState error={destinations.error} />}
        <label className="feature-actions"><input type="checkbox" name="dedup" /> Customer deduplicates using the webhook ID</label>
      </FeatureForm>}
    </FeaturePanel>
    <FeaturePanel title="Customer delivery analytics">
      <SubscriberDeliveries analytics={data} actions={d => admin && (d.status === 'held' ?
        <button className="btn sm" onClick={async () => {
          if (!window.confirm('Close this hold with the outcome recorded as unknown?')) return;
          try {
            await api.call('post', '/publishers/{id}/customers/{customer_id}/deliveries/{delivery_id}/abandon', { path: { ...path, delivery_id: d.id } });
            invalidate('/publishers');
          } catch (e) { toastError(e); }
        }}>Close hold</button> : d.status === 'dead' && data.subscriptions?.some(s => s.id === d.subscription_id && s.enabled && s.deduplicates) &&
        <button className="btn sm" onClick={async () => {
          try {
            await api.call('post', '/publishers/{id}/customers/{customer_id}/deliveries/{delivery_id}/retry', { path: { ...path, delivery_id: d.id } });
            invalidate('/publishers');
          } catch (e) { toastError(e); }
        }}>Retry</button>)} />
      <div className="feature-actions">
        {cursor && <button className="btn sm" onClick={() => setCursor(undefined)}>Latest deliveries</button>}
        {data.next_cursor && <button className="btn sm" onClick={() => setCursor(data.next_cursor)}>Older deliveries</button>}
      </div>
    </FeaturePanel>
    {issued && <IssuedSecret {...issued} onClose={() => setIssued(undefined)} />}
  </>;
}

function TopicField({ topics }: { topics: string[] }) {
  return <Field label="Topic">{field => <select id={field} name="topic" required>
    <option value="">Choose a topic</option>{topics.map(t => <option key={t}>{t}</option>)}
  </select>}</Field>;
}

function PublisherDetails({ id, admin, member }: { id: string; admin: boolean; member: boolean }) {
  const path = { id };
  const topicsQuery = useFeaturePages('/publishers/{id}/topics', id, (cursor, signal) => api.call('get', '/publishers/{id}/topics', { path, query: { cursor }, signal }));
  const customers = useFeaturePages('/publishers/{id}/customers', id, (cursor, signal) => api.call('get', '/publishers/{id}/customers', { path, query: { cursor }, signal }));
  const publications = useFeaturePages('/publishers/{id}/publications', id, (cursor, signal) => api.call('get', '/publishers/{id}/publications', { path, query: { cursor }, signal }), { refetchInterval: 5000 });
  const [customer, setCustomer] = useState('');
  const invalidate = useInvalidate();
  const topics = topicsQuery.data ?? [];
  const error = topicsQuery.error ?? customers.error ?? publications.error;
  if (error) return <ErrorState error={error} />;
  return <>
    <FeaturePanel title="Event catalog">
      {topics.length ? <ul>{topics.map(topic => <li key={topic}><code>{topic}</code></li>)}</ul> : <p className="muted">No topics registered.</p>}
      <MoreFeatureResults query={topicsQuery} label="More topics" />
      {admin && <FeatureForm submit="Add topic" onSubmit={async form => {
        await api.call('post', '/publishers/{id}/topics', { path, body: { topic: formValue(form, 'topic').trim() } });
        invalidate('/publishers');
      }}><Field label="New topic">{field => <input id={field} name="topic" placeholder="invoice.paid" pattern="[a-z][a-z0-9._\-]{0,79}" required />}</Field></FeatureForm>}
    </FeaturePanel>
    <FeaturePanel title="Customers">
      {customers.data?.length ? <Field label="Customer">{field => <select id={field} value={customer} onChange={e => setCustomer(e.target.value)}>
        <option value="">Choose a customer</option>
        {customers.data?.map(c => <option key={c.id} value={c.id}>{c.name}</option>)}
      </select>}</Field> : <p className="muted">No customers added.</p>}
      <MoreFeatureResults query={customers} label="More customers" />
      {admin && <FeatureForm submit="Add customer" onSubmit={async form => {
        const created = await api.call('post', '/publishers/{id}/customers', { path, body: { name: formValue(form, 'name') } });
        invalidate('/publishers');
        setCustomer(created.id);
      }}><Field label="Customer name">{field => <input id={field} name="name" required maxLength={100} />}</Field></FeatureForm>}
    </FeaturePanel>
    {customer && <Customer key={customer} customerID={customer} id={id} topics={topics} admin={admin} />}
    <FeaturePanel title="Publications">
      {member && topics.length > 0 && <FeatureForm submit="Publish webhook" onSubmit={async (form, key) => {
        const publication = await api.call('post', '/publishers/{id}/publications', {
          path, body: { topic: formValue(form, 'topic'), payload: formValue(form, 'payload') }, idempotencyKey: key,
        });
        invalidate('/publishers');
        toast(`Published to ${publication.delivery_count} subscriptions`);
      }}>
        <TopicField topics={topics} />
        <Field label="JSON payload">{field => <textarea id={field} name="payload" defaultValue="{}" rows={5} maxLength={65536} required />}</Field>
      </FeatureForm>}
      {publications.data?.length ? <ul className="feature-list">
        {publications.data.map(p => <li key={p.id}><div><strong>{p.topic}</strong><div>{p.delivery_count} deliveries</div><code>{p.id}</code></div></li>)}
      </ul> : <p className="muted">No publications yet.</p>}
      <MoreFeatureResults query={publications} label="More publications" />
    </FeaturePanel>
  </>;
}

export default function Publishing() {
  const { id } = useParams('/app/publishing/:id?');
  const { workspace } = useSession();
  const admin = atLeast(workspace, 'admin') && !workspace?.is_demo;
  const invalidate = useInvalidate();
  const apps = useFeaturePages('/publishers', '', (cursor, signal) => api.call('get', '/publishers', { query: { cursor }, signal }));
  const selected = apps.data?.find(app => app.id === id) ?? (!id ? apps.data?.[0] : undefined);
  return <div className="feature-page">
    <div className="page-head"><h1>Publishing</h1></div>
    <div className="feature-content">
      {apps.error ? <ErrorState error={apps.error} retry={apps.refetch} /> : apps.isPending ? <Loading /> : <>
        <FeaturePanel title="Applications">
          {apps.data?.length ? <Field label="Publishing application">{field => <select id={field} value={selected?.id ?? ''} onChange={e => navigate('/app/publishing/' + e.target.value)}>
            {!selected && <option value="">Choose an application</option>}
            {apps.data?.map(app => <option key={app.id} value={app.id}>{app.name}</option>)}
          </select>}</Field> : <p className="muted">No publishing applications.</p>}
          <MoreFeatureResults query={apps} label="More applications" />
          {admin && <FeatureForm submit="Create application" onSubmit={async data => {
            const created = await api.call('post', '/publishers', { body: { name: formValue(data, 'name') } });
            invalidate('/publishers');
            navigate('/app/publishing/' + created.id);
          }}><Field label="Application name">{field => <input id={field} name="name" required maxLength={100} />}</Field></FeatureForm>}
        </FeaturePanel>
        {(id || selected?.id) && <PublisherDetails key={workspace?.id + (id || selected!.id)} id={id || selected!.id} admin={admin} member={atLeast(workspace, 'member') && !workspace?.is_demo} />}
      </>}
    </div>
  </div>;
}
