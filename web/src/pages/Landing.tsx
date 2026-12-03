import { Boxes, FlaskConical, GitCompareArrows, History, KeyRound, Pause, Play, Route, ShieldCheck, Terminal, Waypoints, Webhook } from 'lucide-react';
import { useEffect, useMemo, useState } from 'react';
import { call, errorMessage } from '../api';
import { JsonView } from '../components/JsonView';
import { Logo } from '../components/Logo';
import { CodeBlock, DeliveryBadge, Method, Spinner, Tabs, VerificationBadge } from '../components/ui';
import { Link, navigate } from '../router';
import { useSession } from '../session';

// Synthetic data for the interactive preview. Nothing here is sent to or read from a server.
interface DemoEvent {
  id: number;
  method: string;
  path: string;
  source: string;
  verification: 'valid' | 'invalid' | 'expired' | 'none';
  reason: string;
  body: unknown;
  deliveries: Array<{ to: string; status: 'succeeded' | 'pending' | 'dead'; attempts: number; code: number }>;
  at: number;
}

const SAMPLES: Array<Omit<DemoEvent, 'id' | 'at'>> = [
  {
    method: 'POST', path: '/stripe', source: 'Stripe payments', verification: 'valid', reason: 'Stripe-Signature matches the body and an active secret; the timestamp is 2 s old.',
    body: { id: 'evt_3SyntheticPaymentOK', type: 'payment_intent.succeeded', livemode: false, data: { object: { id: 'pi_3SyntheticIntent', amount: 4250, currency: 'eur', status: 'succeeded', metadata: { order_id: '10482' } } } },
    deliveries: [{ to: 'Billing service', status: 'succeeded', attempts: 1, code: 200 }, { to: 'Analytics pipeline', status: 'succeeded', attempts: 2, code: 200 }],
  },
  {
    method: 'POST', path: '/github', source: 'GitHub repository', verification: 'valid', reason: 'X-Hub-Signature-256 matches the body.',
    body: { ref: 'refs/heads/main', after: '59b20b8d5c6f', repository: { full_name: 'acme-example/checkout-service' }, pusher: { name: 'octo-dev' }, commits: [{ id: '59b20b8d5c6f', message: 'Fix rounding in tax calculation', modified: ['internal/tax/round.go'] }] },
    deliveries: [{ to: 'CI trigger', status: 'succeeded', attempts: 1, code: 202 }],
  },
  {
    method: 'POST', path: '/stripe', source: 'Stripe payments', verification: 'invalid', reason: 'The signature does not match the request body and any active secret.',
    body: { id: 'evt_1SyntheticInvoiceFail', type: 'invoice.payment_failed', data: { object: { id: 'in_SyntheticInvoice', amount_due: 4900, attempt_count: 2, status: 'open' } } },
    deliveries: [],
  },
  {
    method: 'POST', path: '/orders', source: 'Orders (custom)', verification: 'none', reason: 'No verification policy is configured for this endpoint.',
    body: { event: 'order.created', id: 'ord_10482', data: { total: 4250, currency: 'EUR', items: 3, customer_id: 'cus_8841' } },
    deliveries: [{ to: 'Legacy CRM', status: 'dead', attempts: 4, code: 500 }],
  },
  {
    method: 'POST', path: '/stripe', source: 'Stripe payments', verification: 'expired', reason: 'The signature is authentic but its timestamp is 7200 s old (tolerance 300 s).',
    body: { id: 'evt_1SyntheticCheckout', type: 'checkout.session.completed', data: { object: { id: 'cs_test_SyntheticSession', amount_total: 12900, currency: 'usd', payment_status: 'paid' } } },
    deliveries: [{ to: 'Billing service', status: 'pending', attempts: 1, code: 503 }],
  },
  {
    method: 'PUT', path: '/shopify/orders', source: 'Shopify store', verification: 'valid', reason: 'X-Shopify-Hmac-Sha256 matches the body.',
    body: { id: 820982911946154500, name: '#1042', total_price: '148.00', currency: 'USD', line_items: [{ title: 'Trail Running Shoe', quantity: 1 }, { title: 'Merino Socks', quantity: 2 }] },
    deliveries: [{ to: 'Fulfilment', status: 'succeeded', attempts: 1, code: 200 }],
  },
];

function SyntheticInspector() {
  const reduced = useMemo(() => window.matchMedia('(prefers-reduced-motion: reduce)').matches, []);
  const [events, setEvents] = useState<DemoEvent[]>(() => SAMPLES.slice(0, 4).map((s, i) => ({ ...s, id: 4 - i, at: Date.now() - (i + 1) * 9000 })));
  const [selected, setSelected] = useState(4);
  const [running, setRunning] = useState(!reduced);
  const [tab, setTab] = useState<'payload' | 'verification' | 'deliveries'>('payload');
  const [, tick] = useState(0);

  useEffect(() => {
    if (!running) return;
    const t = setInterval(() => {
      setEvents((prev) => {
        const id = (prev[0]?.id ?? 0) + 1;
        return [{ ...SAMPLES[id % SAMPLES.length]!, id, at: Date.now() }, ...prev].slice(0, 30);
      });
    }, 3200);
    return () => clearInterval(t);
  }, [running]);
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 1000);
    return () => clearInterval(t);
  }, []);

  const ev = events.find((e) => e.id === selected) ?? events[0]!;
  const ago = (at: number) => `${Math.max(0, Math.round((Date.now() - at) / 1000))}s ago`;
  return (
    <div className="demo-frame" aria-label="Interactive preview with synthetic data">
      <div className="demo-chrome">
        <span className={`dot ${running ? 'green pulse' : ''}`} />
        <span className="grow">{running ? 'Live' : 'Paused'} · synthetic preview, not real traffic</span>
        <button className="btn ghost sm" onClick={() => setRunning(!running)} aria-label={running ? 'Pause the preview' : 'Resume the preview'}>
          {running ? <Pause /> : <Play />} {running ? 'Pause' : 'Resume'}
        </button>
      </div>
      <div className="demo-body">
        <div className="pane" style={{ overflow: 'auto' }} role="listbox" aria-label="Synthetic events">
          {events.map((e) => (
            <button key={e.id} role="option" aria-selected={e.id === ev.id} className="list-row event-row" style={{ height: 44 }} onClick={() => setSelected(e.id)}>
              <span className="top">
                <Method method={e.method} />
                <span className="path truncate grow">{e.path}</span>
                <VerificationBadge status={e.verification} short />
              </span>
              <span className="meta">
                <span>{e.source}</span>
                <span>{ago(e.at)}</span>
              </span>
            </button>
          ))}
        </div>
        <div className="pane" style={{ minHeight: 260 }}>
          <Tabs
            label="Preview details"
            value={tab}
            onChange={setTab}
            tabs={[
              { id: 'payload', label: 'Payload' },
              { id: 'verification', label: 'Verification' },
              { id: 'deliveries', label: <>Deliveries <span className="faint">{ev.deliveries.length}</span></> },
            ]}
          />
          {tab === 'payload' && <JsonView value={ev.body} search={false} />}
          {tab === 'verification' && (
            <div className="pad col">
              <VerificationBadge status={ev.verification} />
              <p className="muted">{ev.reason}</p>
              <p className="faint">Verification always runs on the original request bytes, with constant-time comparison and support for secret rotation.</p>
            </div>
          )}
          {tab === 'deliveries' && (
            <div>
              {ev.deliveries.length === 0 ? (
                <div className="pad muted">Not forwarded: the request failed verification, so no route applied.</div>
              ) : (
                ev.deliveries.map((d, i) => (
                  <div key={i} className="list-row" style={{ height: 40, cursor: 'default' }}>
                    <DeliveryBadge status={d.status} />
                    <strong className="grow truncate">{d.to}</strong>
                    <span className="muted num">
                      HTTP {d.code} · {d.attempts} attempt{d.attempts === 1 ? '' : 's'}
                    </span>
                  </div>
                ))
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

const FEATURES = [
  [Webhook, 'Capture everything', 'Dedicated URLs record method, path, headers and the exact request bytes of JSON, XML, forms, multipart and binary payloads.'],
  [ShieldCheck, 'Verify signatures', 'GitHub, Stripe, Shopify, Standard Webhooks and custom HMAC schemes, with secret rotation and clear reasons for every failure.'],
  [Route, 'Route and transform', 'Forward matching events to one or many destinations. Filters and transformations are declarative and run under hard limits.'],
  [Waypoints, 'Deliver reliably', 'A durable PostgreSQL queue with backoff, per-destination concurrency and rate limits, dead letters and crash recovery.'],
  [History, 'Replay with provenance', 'Replay one event or thousands, optionally edited, with a preview first. The original event is never changed.'],
  [GitCompareArrows, 'Inspect and compare', 'Formatted and raw views, JSON path navigation, structural diffs, timelines, and cURL export without credentials.'],
  [Boxes, 'Mock APIs', 'Programmable endpoints with path parameters, conditions, response sequences, latency, faults and OpenAPI import.'],
  [FlaskConical, 'Test integrations', 'Turn a captured event into a repeatable test with assertions. Run it on the server, on localhost, or in CI.'],
  [Terminal, 'CLI, SDK and MCP', 'Forward events to localhost, script everything with the TypeScript SDK, or let an AI assistant debug with you.'],
  [KeyRound, 'Built to self-host', 'One binary and PostgreSQL. Workspaces, roles, scoped tokens, audit log, quotas, retention and an outbound network policy.'],
] as const;

export function Landing() {
  const { me, instance, refresh } = useSession();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const primary = me ? { to: '/app/inbox', label: 'Open the app' } : instance.setup_required ? { to: '/setup', label: 'Set up this installation' } : { to: '/login', label: 'Sign in' };
  const startDemo = async () => {
    setBusy(true);
    setError('');
    try {
      await call('post', '/auth/demo');
      await refresh();
      navigate('/app/inbox');
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="landing">
      <header className="landing-nav">
        <Link to="/" className="brand grow">
          <Logo size={22} /> WrongEndpoint
        </Link>
        <a className="btn ghost only-desktop" href="/api/v1/openapi.yaml">
          OpenAPI
        </a>
        <Link className="btn" to={primary.to}>
          {primary.label}
        </Link>
      </header>

      <section className="landing-hero">
        <div>
          <h1>See every webhook. Prove what happened. Send it again.</h1>
          <p className="lede">
            WrongEndpoint is an open-source workbench for webhooks and HTTP integrations. Capture requests, verify their signatures, route and transform them, deliver them reliably, replay them, and mock the APIs on the other side — on your own server.
          </p>
          <div className="row wrap" style={{ marginTop: 20 }}>
            <Link className="btn primary" style={{ height: 34, padding: '0 14px' }} to={primary.to}>
              {primary.label}
            </Link>
            {instance.demo && !me && (
              <button className="btn" style={{ height: 34, padding: '0 14px' }} disabled={busy} onClick={() => void startDemo()}>
                {busy && <Spinner />} Try the live demo
              </button>
            )}
          </div>
          {error && (
            <div className="notice red" role="alert" style={{ marginTop: 12 }}>
              {error}
            </div>
          )}
          <p className="faint" style={{ marginTop: 14 }}>
            Apache-2.0 · Go, PostgreSQL and nothing else · runs on a 2 GB server
            {instance.demo ? ' · the demo uses an isolated workspace with synthetic data and forwards only to a built-in sink' : ''}
          </p>
        </div>
        <SyntheticInspector />
      </section>

      <section className="landing-section">
        <h2>From request to delivery</h2>
        <div className="flow">
          {[
            ['1', 'Capture', 'A request arrives at your endpoint URL and is stored before it is acknowledged.'],
            ['2', 'Verify', 'The signature is checked against the original bytes and your active secrets.'],
            ['3', 'Route', 'Filters decide where the event goes; a transformation can reshape it.'],
            ['4', 'Deliver', 'Workers send it with retries and backoff until it succeeds or dead-letters.'],
            ['5', 'Replay', 'Fix the bug, then send the same event again and compare the outcomes.'],
          ].map(([n, title, text]) => (
            <div key={n}>
              <div className="n">{n}</div>
              <strong>{title}</strong>
              <p className="muted" style={{ marginTop: 4 }}>
                {text}
              </p>
            </div>
          ))}
        </div>
      </section>

      <section className="landing-section">
        <h2>What is in the box</h2>
        <div className="feature-grid">
          {FEATURES.map(([Icon, title, text]) => (
            <div className="feature" key={title}>
              <h3>
                <Icon /> {title}
              </h3>
              <p>{text}</p>
            </div>
          ))}
        </div>
      </section>

      <section className="landing-section">
        <h2>Works where you work</h2>
        <div className="form-grid" style={{ gridTemplateColumns: 'repeat(auto-fit, minmax(320px, 1fr))' }}>
          <div className="col">
            <strong>Forward webhooks to localhost</strong>
            <CodeBlock wrap={false} code={`$ wrongendpoint listen "Stripe test" \\\n    --forward-to http://localhost:3000/webhooks\n12:04:31  POST   /  1.2 kB  ✓ valid  -> 200 in 18 ms`} />
            <span className="muted">An outbound connection from your machine; no inbound port, original bytes and signature intact.</span>
          </div>
          <div className="col">
            <strong>Make a captured event a CI test</strong>
            <CodeBlock wrap={false} code={`$ wrongendpoint events save-test 0192f3…\n$ wrongendpoint test run --all --format junit\nPASS  payment is accepted and routed (41 ms)`} />
            <span className="muted">Signatures are regenerated on every run, so tests do not expire.</span>
          </div>
          <div className="col">
            <strong>Self-host in a minute</strong>
            <CodeBlock wrap={false} code={`$ docker compose run --rm server init\n$ docker compose up -d\n# open http://localhost:8080/setup`} />
            <span className="muted">Secrets are generated for you; the first account needs the setup token.</span>
          </div>
        </div>
      </section>

      <footer className="landing-section row wrap muted">
        <span className="grow">WrongEndpoint {instance.version} · Apache-2.0</span>
        <a className="link" href="/api/v1/openapi.yaml">
          OpenAPI document
        </a>
        <Link className="link" to={primary.to}>
          {primary.label}
        </Link>
      </footer>
    </div>
  );
}
