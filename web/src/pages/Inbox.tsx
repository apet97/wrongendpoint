import { EndpointKeyPurpose } from '../components/EndpointKeyPurpose';
import { Archive, ArrowLeft, Inbox as InboxIcon, Pause, Plus, Settings2, Webhook } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, errorMessage, useGet, useInvalidate, type Endpoint } from '../api';
import { EventList } from '../components/EventList';
import { Inspector } from '../components/Inspector';
import { ReplayDialog } from '../components/ReplayDialog';
import { CodeBlock, CopyButton, Dialog, Empty, ErrorState, Field, Loading, Spinner, toast } from '../components/ui';
import { Link, navigate, useLocation, useParams } from '../router';
import { useWorkspace } from '../session';
import { dateTime } from '../lib/format';
import EndpointSettings from './EndpointSettings';

const PROVIDERS = [
  { value: 'none', label: 'No verification' },
  { value: 'github', label: 'GitHub' },
  { value: 'stripe', label: 'Stripe' },
  { value: 'shopify', label: 'Shopify' },
  { value: 'standard_webhooks', label: 'Standard Webhooks' },
  { value: 'slack', label: 'Slack' }, { value: 'twilio', label: 'Twilio' }, { value: 'paddle', label: 'Paddle' },
  { value: 'square', label: 'Square' }, { value: 'discord', label: 'Discord' }, { value: 'sendgrid', label: 'SendGrid' },
] as const;

export function CreateEndpointDialog({ onClose }: { onClose: () => void }) {
  const [name, setName] = useState('');
  const [lifetime, setLifetime] = useState('');
  const [provider, setProvider] = useState<(typeof PROVIDERS)[number]['value']>('none');
  const [secret, setSecret] = useState('');
  const [keyPurpose, setKeyPurpose] = useState<'verification_only' | 'test_signing'>('verification_only');
  const publicKeyProvider = provider === 'discord' || provider === 'sendgrid';
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const invalidate = useInvalidate();
  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const ep = await call('post', '/endpoints', { body: {
        name, verification: { provider }, lifetime_seconds: lifetime ? Number(lifetime) : undefined,
        ...(provider !== 'none' && secret ? { secret, secret_use_class: publicKeyProvider ? 'verification_only' : keyPurpose } : {}),
      } });
      invalidate('/endpoints');
      toast('Endpoint created.');
      onClose();
      navigate(`/app/inbox/${ep.id}`);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      title="New endpoint"
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn primary" disabled={busy || !name.trim()} onClick={() => void submit()}>
            {busy && <Spinner />} Create endpoint
          </button>
        </>
      }
    >
      <form
        className="col gap-12"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim()) void submit();
        }}
      >
        <Field label="Name" hint="For example the provider and environment: Stripe test, GitHub staging.">
          {(id) => <input id={id} className="input" autoFocus required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}
        </Field>
        <Field label="Endpoint lifetime">
          {id => <select id={id} className="select" value={lifetime} onChange={e => setLifetime(e.target.value)}>
            <option value="">Permanent</option><option value="3600">1 hour</option><option value="86400">24 hours</option><option value="604800">7 days</option>
          </select>}
        </Field>
        <Field label="Signature verification" hint="Checks every request against the provider's signing scheme. You can change this later.">
          {(id) => (
            <select id={id} className="select" value={provider} onChange={(e) => setProvider(e.target.value as typeof provider)}>
              {PROVIDERS.map((p) => (
                <option key={p.value} value={p.value}>
                  {p.label}
                </option>
              ))}
            </select>
          )}
        </Field>
        {provider !== 'none' && (<>
          <Field label={provider==='discord'||provider==='sendgrid'?'Verification public key':'Signing secret'} hint={provider==='discord'?'Enter the 32-byte hex application public key.':provider==='sendgrid'?'Enter the base64 PKIX P-256 public key.':'Stored encrypted. It is never shown again.'}>
            {(id) => <input id={id} className="input mono" type="password" autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} placeholder={provider === 'stripe' || provider === 'standard_webhooks' ? 'whsec_…' : ''} />}
          </Field>
          {!publicKeyProvider && <EndpointKeyPurpose value={keyPurpose} onChange={setKeyPurpose} />}
        </>)}
        {error && (
          <div className="notice red" role="alert">
            {error}
          </div>
        )}
      </form>
    </Dialog>
  );
}

function Onboarding({ endpoint }: { endpoint: Endpoint }) {
  const [busy, setBusy] = useState(false);
  const invalidate = useInvalidate();
  const curl = `curl -X POST '${endpoint.url}' \\\n  -H 'Content-Type: application/json' \\\n  -d '{"hello":"world"}'`;
  const sample = async () => {
    setBusy(true);
    try {
      const provider = endpoint.verification.provider;
      const template = ({github:'github.push',stripe:'stripe.payment_intent.succeeded',shopify:'shopify.orders.create',standard_webhooks:'standard_webhooks.user.created',slack:'slack.event',twilio:'twilio.message',paddle:'paddle.transaction',square:'square.payment',discord:'discord.interaction',sendgrid:'sendgrid.delivered',none:'generic.order.created',hmac:'generic.order.created'})[provider];
      const templates = await call('get', '/templates');
      const t = templates?.find((x) => x.id === template);
      if (!t) return;
      await call('post', '/endpoints/{id}/send', {
        path: { id: endpoint.id },
        body: { method: t.method, headers: t.headers ?? undefined, body: t.body, signing: !['none','discord','sendgrid'].includes(provider) && endpoint.secret_count > 0 ? { provider: 'none', use_endpoint_policy: true } : undefined },
      });
      invalidate('/events');
    } catch (err) {
      toast(errorMessage(err), 'error');
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="pad col gap-16" style={{ maxWidth: 560 }}>
      <div className="col gap-4">
        <h2>Waiting for the first request</h2>
        <p className="muted">This endpoint accepts any HTTP method on any sub-path. Requests appear here the moment they arrive.</p>
      </div>
      <div className="steps">
        <div className="step done">
          <div className="col gap-4">
            <strong>Endpoint created</strong>
            <div className="row">
              <code className="truncate grow">{endpoint.url}</code>
              <CopyButton text={endpoint.url} label="Copy URL" />
            </div>
          </div>
        </div>
        <div className="step">
          <div className="col">
            <strong>Send a request</strong>
            <span className="muted">Paste the URL into your provider's webhook settings, or try it from a terminal:</span>
            <CodeBlock code={curl} />
            <div>
              <button className="btn" disabled={busy} onClick={() => void sample()}>
                {busy && <Spinner />} Send a sample event
              </button>
            </div>
          </div>
        </div>
        <div className="step">
          <div className="col gap-4">
            <strong>Inspect, route and replay</strong>
            <span className="muted">
              Select an event to see its payload, headers and signature check. Add a{' '}
              <Link className="link" to={`/app/inbox/${endpoint.id}/settings?tab=routes`}>
                route
              </Link>{' '}
              to forward events to your services, or run <code>wrongendpoint listen</code> to forward them to localhost.
            </span>
          </div>
        </div>
      </div>
    </div>
  );
}

export default function Inbox() {
  const { endpoint: endpointParam, event: eventParam } = useParams('/app/inbox/:endpoint?/:event?');
  const endpointId = endpointParam === 'all' ? undefined : endpointParam;
  const { path, query } = useLocation();
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const endpoints = useGet('/endpoints', { query: { limit: 200, include_archived: true } });
  const [creating, setCreating] = useState(false);
  const [replayIds, setReplayIds] = useState<string[] | null>(null);
  const list = endpoints.data?.items ?? [];
  const active = list.filter((e) => !e.archived_at);
  const archived = list.filter((e) => e.archived_at);
  const selected = list.find((e) => e.id === endpointId);
  const settings = eventParam === 'settings';
  const eventId = settings ? undefined : eventParam;
  const search = query.get('q') ?? '';
  const view = eventId || settings ? 'event' : endpointParam || search ? 'events' : 'endpoints';
  const listPath = '/app/inbox/' + (endpointId ?? 'all');
  const suffix = query.size ? '?' + query.toString() : '';
  const backToEvents = () => navigate(listPath + suffix);
  const changeSearch = (value: string) => {
    const next = new URLSearchParams(query);
    if (value) next.set('q', value);
    else next.delete('q');
    // Keep the list visible when clearing a global search on a narrow screen.
    const target = !value && path === '/app/inbox' ? listPath : path;
    navigate(target + (next.size ? '?' + next.toString() : ''), { replace: true });
  };

  if (endpoints.isPending) return <Loading />;
  if (endpoints.isError) return <ErrorState error={endpoints.error} retry={() => void endpoints.refetch()} />;

  if (list.length === 0 && view === 'endpoints') {
    return (
      <div className="page">
        <h1 className="sr-only">Inbox</h1>
        <Empty
          icon={<Webhook />}
          title="Create your first endpoint"
          action={
            canWrite ? (
              <button className="btn primary" onClick={() => setCreating(true)}>
                <Plus /> New endpoint
              </button>
            ) : undefined
          }
        >
          An endpoint is a URL that captures every HTTP request sent to it. Point a webhook provider at it, then inspect, verify, forward and replay what arrives.
        </Empty>
        {creating && <CreateEndpointDialog onClose={() => setCreating(false)} />}
      </div>
    );
  }

  const row = (e: Endpoint) => (
    <Link key={e.id} to={`/app/inbox/${e.id}`} className="list-row endpoint-row" aria-current={e.id === endpointId ? 'page' : undefined}>
      <Webhook size={14} style={{ color: 'var(--text-3)', flex: 'none' }} />
      <span className="name truncate grow">{e.name}</span>
      {e.paused && <Pause size={12} aria-label="Paused" style={{ color: 'var(--amber)' }} />}
      {e.archived_at && <Archive size={12} aria-label="Archived" style={{ color: 'var(--text-3)' }} />}
      {e.verification.provider !== 'none' && <span className="faint" style={{ fontSize: 11 }}>{e.verification.provider.replace('standard_webhooks', 'std')}</span>}
    </Link>
  );

  return (
    <div className="split inbox" data-view={view}>
      <h1 className="sr-only">Inbox</h1>
      <section className="pane endpoints" aria-label="Endpoints">
        <div className="pane-head">
          <h2 className="grow">Endpoints</h2>
          {canWrite && (
            <button className="btn ghost icon sm" aria-label="New endpoint" title="New endpoint" onClick={() => setCreating(true)}>
              <Plus />
            </button>
          )}
        </div>
        <div className="pane-scroll">
          <Link to="/app/inbox/all" className="list-row endpoint-row" aria-current={!endpointId ? 'page' : undefined}>
            <InboxIcon size={14} style={{ color: 'var(--text-3)', flex: 'none' }} />
            <span className="name grow">All endpoints</span>
          </Link>
          {active.map(row)}
          {archived.length > 0 && <div className="nav-label">Archived</div>}
          {archived.map(row)}
        </div>
      </section>

      {settings && selected ? (
        <section className="pane inspector" style={{ gridColumn: 'span 2' }} aria-label="Endpoint settings">
          <EndpointSettings key={selected.id} endpoint={selected} />
        </section>
      ) : (
        <>
          <section className="pane events" aria-label="Events">
            <div className="pane-head">
              <Link to="/app/inbox" className="btn ghost icon sm only-mobile" aria-label="Back to endpoints">
                <ArrowLeft />
              </Link>
              <div className="col grow" style={{ gap: 0 }}>
                <h2 className="truncate">{selected?.name ?? 'All endpoints'}</h2>
                {selected?.expires_at && <span className="muted">{Date.parse(selected.expires_at) <= Date.now() ? 'Expired' : `Expires ${dateTime(selected.expires_at)}`}</span>}
                {selected && (
                  <span className="row gap-4 faint" style={{ fontSize: 11 }}>
                    <span className="mono truncate" title={selected.url}>
                      {selected.url.replace(/^https?:\/\//, '')}
                    </span>
                  </span>
                )}
              </div>
              {selected && (
                <>
                  <CopyButton text={selected.url} label="Copy URL" className="btn ghost icon sm" />
                  <Link className="btn ghost icon sm" aria-label="Endpoint settings" title="Endpoint settings and routes" to={`/app/inbox/${selected.id}/settings`}>
                    <Settings2 />
                  </Link>
                </>
              )}
            </div>
            {selected?.paused && <div className="banner">This endpoint is paused. Requests are answered with 503 and are not recorded.</div>}
            {selected?.archived_at && <div className="banner">This endpoint is archived. Requests are answered with 410; its history is read-only.</div>}
            <EventList
              key={endpointId ?? 'all'}
              endpointId={endpointId}
              selectedId={eventId}
              searchState={[search, changeSearch]}
              onSelect={(id) => navigate(listPath + '/' + id + suffix)}
              onReplay={setReplayIds}
              canWrite={canWrite}
              empty={
                selected ? (
                  <Onboarding endpoint={selected} />
                ) : (
                  <Empty icon={<InboxIcon />} title="No events yet">
                    Select an endpoint to get its URL, then send a request to it.
                  </Empty>
                )
              }
            />
          </section>
          <section className="pane inspector" aria-label="Request inspector">
            {eventId ? (
              <Inspector key={eventId} eventId={eventId} onClose={backToEvents} onDeleted={backToEvents} />
            ) : (
              <Empty icon={<InboxIcon />} title="Select an event">
                Choose an event from the list to inspect its payload, headers, signature check and deliveries. Use <span className="kbd">j</span> <span className="kbd">k</span> to move and <span className="kbd">/</span> to search.
              </Empty>
            )}
          </section>
        </>
      )}
      {creating && <CreateEndpointDialog onClose={() => setCreating(false)} />}
      {replayIds && <ReplayDialog request={{ eventIds: replayIds }} onClose={() => setReplayIds(null)} />}
    </div>
  );
}
