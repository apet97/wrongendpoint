import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import { currentWorkspaceId, type Event } from '../api';

export type LiveState = 'connecting' | 'live' | 'reconnecting' | 'paused';

/**
 * Subscribes to the live stream of the workspace (server-sent events).
 * `onEvent` receives event summaries; delivery changes invalidate the delivery queries.
 * EventSource reconnects on its own; after a reconnect the lists are re-fetched because
 * messages may have been missed.
 */
export function useLiveStream(options: { endpointId?: string; mockId?: string; paused?: boolean; onEvent: (event: Event) => void }): LiveState {
  const qc = useQueryClient();
  const [state, setState] = useState<LiveState>('connecting');
  const onEvent = useRef(options.onEvent);
  onEvent.current = options.onEvent;
  const { endpointId, mockId, paused } = options;

  useEffect(() => {
    if (paused) {
      setState('paused');
      return;
    }
    setState('connecting');
    const params = new URLSearchParams({ workspace_id: currentWorkspaceId() ?? '' });
    if (endpointId) params.set('endpoint_id', endpointId);
    if (mockId) params.set('mock_id', mockId);
    const source = new EventSource(`/api/v1/stream?${params}`, { withCredentials: true });
    let wasOpen = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const refreshLists = () => {
      void qc.invalidateQueries({ predicate: (q) => typeof q.queryKey[1] === 'string' && ((q.queryKey[1] as string).startsWith('/events') || (q.queryKey[1] as string).startsWith('/deliveries')) });
    };
    const refreshDeliveries = () => {
      // Coalesce bursts of delivery updates into one refetch.
      if (timer) return;
      timer = setTimeout(() => {
        timer = undefined;
        void qc.invalidateQueries({ predicate: (q) => typeof q.queryKey[1] === 'string' && ((q.queryKey[1] as string).startsWith('/deliveries') || (q.queryKey[1] as string).startsWith('/metrics')) });
      }, 400);
    };
    source.onopen = () => {
      if (wasOpen) refreshLists();
      wasOpen = true;
      setState('live');
    };
    source.onerror = () => setState(source.readyState === EventSource.CLOSED ? 'reconnecting' : 'reconnecting');
    source.addEventListener('event', (e) => {
      try {
        onEvent.current(JSON.parse((e as MessageEvent<string>).data) as Event);
      } catch {
        // Ignore malformed messages.
      }
    });
    source.addEventListener('delivery', refreshDeliveries);
    source.addEventListener('resync', refreshLists);
    return () => {
      source.close();
      if (timer) clearTimeout(timer);
    };
  }, [endpointId, mockId, paused, qc]);

  return state;
}
