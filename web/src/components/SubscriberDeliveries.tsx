import type { components } from '@wrongendpoint/sdk';
import type { ReactNode } from 'react';

type Analytics = components['schemas']['SubscriberAnalytics'];

export function SubscriberDeliveries({ analytics, actions }: {
  analytics: Analytics;
  actions?: (delivery: NonNullable<Analytics['deliveries']>[number]) => ReactNode;
}) {
  return <>
    <dl className="feature-counts">
      {['succeeded', 'pending', 'running', 'dead', 'held', 'cancelled'].map(status => <div key={status}>
        <dt>{status}</dt><dd>{analytics.counts[status] ?? 0}</dd>
      </div>)}
    </dl>
    {analytics.deliveries?.length ? <ul className="feature-list">
      {analytics.deliveries.map(delivery => <li key={delivery.id}>
        <div>
          <strong>{analytics.subscriptions?.find(s => s.id === delivery.subscription_id)?.topic ?? 'Delivery'}</strong>
          <div>{delivery.status} · {delivery.attempt_count} {delivery.attempt_count === 1 ? 'attempt' : 'attempts'}</div>
          <code>{delivery.id}</code>
        </div>{actions?.(delivery)}
      </li>)}
    </ul> : <p className="muted">No deliveries yet.</p>}
  </>;
}
