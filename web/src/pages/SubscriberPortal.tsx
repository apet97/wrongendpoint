import { useState } from 'react';
import { HttpClient, type components } from '../api';
import { FeatureForm, FeaturePanel, formValue } from '../components/FeatureForms';
import { SubscriberDeliveries } from '../components/SubscriberDeliveries';
import { ErrorState, Field } from '../components/ui';

type Analytics = components['schemas']['SubscriberAnalytics'];

export default function SubscriberPortal() {
  const [session, setSession] = useState<{ client: HttpClient; analytics: Analytics; cursor?: string }>();
  const [error, setError] = useState<unknown>();
  const [updating, setUpdating] = useState<string>();
  async function showDeliveries(cursor?: string) {
    if (!session) return;
    const { client } = session;
    setUpdating('page');
    setError(undefined);
    try {
      const analytics = await client.call('get', '/subscriber-portal', { query: { cursor } });
      setSession(prior => prior?.client === client ? { client, analytics, cursor } : prior);
    } catch (e) { setError(e); }
    finally { setUpdating(undefined); }
  }
  return <main className="feature-content subscriber-page">
    <h1>Subscriber portal</h1>
    {session ? <>
      <div className="feature-actions"><strong>{session.analytics.customer.name}</strong>
        <button className="btn" onClick={() => { setSession(undefined); setError(undefined); }}>Sign out</button></div>
      {Boolean(error) && <ErrorState error={error} />}
      <FeaturePanel title="Subscriptions">
        {session.analytics.subscriptions?.length ? <ul className="feature-list">
          {session.analytics.subscriptions.map(sub => <li key={sub.id}>
            <div><strong>{sub.topic}</strong><div>{sub.revoked_at ? 'Revoked' : sub.enabled ? 'Enabled' : 'Paused'}</div></div>
            {!sub.revoked_at && <button className="btn" disabled={updating !== undefined} aria-label={`${sub.enabled ? 'Pause' : 'Enable'} ${sub.topic}`} onClick={async () => {
              const client = session.client;
              setUpdating(sub.id);
              setError(undefined);
              try {
                await client.call('put', '/subscriber-portal/subscriptions/{subscription_id}', { path: { subscription_id: sub.id }, body: { enabled: !sub.enabled } });
                const analytics = await client.call('get', '/subscriber-portal', { query: { cursor: session.cursor } });
                setSession(prior => prior?.client === client ? { ...prior, analytics } : prior);
              } catch (e) { setError(e); }
              finally { setUpdating(undefined); }
            }}>{sub.enabled ? 'Pause' : 'Enable'}</button>}
          </li>)}
        </ul> : <p className="muted">No subscriptions.</p>}
      </FeaturePanel>
      <FeaturePanel title="Delivery analytics">
        <SubscriberDeliveries analytics={session.analytics} />
        <div className="feature-actions">
          {session.cursor && <button className="btn sm" disabled={Boolean(updating)} onClick={() => void showDeliveries()}>Latest deliveries</button>}
          {session.analytics.next_cursor && <button className="btn sm" disabled={Boolean(updating)} onClick={() => void showDeliveries(session.analytics.next_cursor)}>Older deliveries</button>}
        </div>
      </FeaturePanel>
    </> : <FeaturePanel title="Customer access">
      <FeatureForm submit="Open portal" onSubmit={async data => {
        const client = new HttpClient({ subscriberToken: formValue(data, 'credential').trim() });
        try {
          const analytics = await client.call('get', '/subscriber-portal');
          setError(undefined);
          setSession({ client, analytics });
        } catch (e) { setError(e); }
      }}>
        <Field label="Portal credential">{id => <input id={id} name="credential" type="password" autoComplete="off" required />}</Field>
      </FeatureForm>
      {Boolean(error) && <ErrorState error={error} />}
    </FeaturePanel>}
  </main>;
}
