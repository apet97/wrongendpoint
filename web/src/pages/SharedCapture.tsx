import { useEffect, useState } from 'react';
import type { components } from '../api';
import { BodyView } from '../components/BodyView';
import { Empty, Loading, Method } from '../components/ui';

export default function SharedCapture({ id }: { id: string }) {
  const [token] = useState(() => window.location.hash.slice(1));
  const [state, setState] = useState<components['schemas']['SharedCapture'] | 'unavailable'>();
  useEffect(() => {
    if (window.location.hash) window.history.replaceState(null, '', window.location.pathname);
    const abort = new AbortController();
    if (!token) {
      setState('unavailable');
      return;
    }
    void fetch(`/api/v1/event-shares/${encodeURIComponent(id)}`, {
      credentials: 'omit', headers: { 'X-WrongEndpoint-Share': token }, signal: abort.signal, cache: 'no-store',
    }).then(async response => {
      if (!abort.signal.aborted) setState(response.ok ? await response.json() : 'unavailable');
    }).catch(() => { if (!abort.signal.aborted) setState('unavailable'); });
    return () => abort.abort();
  }, [id, token]);
  return <main className="content col gap-12">
    <h1>Shared capture</h1>
    {state === 'unavailable' ? <Empty title="Share unavailable">The link may have expired or been revoked.</Empty> : state ?
      <><div className="row wrap"><Method method={state.method} /><code>{state.path}{state.query && `?${state.query}`}</code></div>
        <BodyView body={state.body} contentType={state.headers?.find(h => h.name.toLowerCase() === 'content-type')?.value} />
      </> : <Loading />}
  </main>;
}
