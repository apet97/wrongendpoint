import { useInfiniteQuery, useQueryClient, type InfiniteData } from '@tanstack/react-query';
import { useVirtualizer } from '@tanstack/react-virtual';
import { CircleSlash, GitCompareArrows, Inbox, Pause, Play, RotateCw, Search, Trash2, X } from 'lucide-react';
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { api, call, currentWorkspaceId, type Event } from '../api';
import { ago, bytes, clock } from '../lib/format';
import { useLiveStream, type LiveState } from '../lib/live';
import { navigate } from '../router';
import { Empty, ErrorState, HttpStatus, Loading, Method, Spinner, VerificationBadge, toast, toastError } from './ui';

interface EventsPage {
  items: Event[] | null;
  next_cursor?: string;
  has_more: boolean;
}

function LiveIndicator({ state }: { state: LiveState }) {
  const text = { live: 'Live', connecting: 'Connecting', reconnecting: 'Reconnecting', paused: 'Paused' }[state];
  return (
    <span className="live" role="status" aria-live="polite" title={state === 'live' ? 'New events appear as they arrive' : undefined}>
      {state === 'live' ? <span className="dot green pulse" /> : state === 'paused' ? <span className="dot" /> : <Spinner label={text} />}
      {text}
    </span>
  );
}

export interface EventListProps {
  endpointId?: string;
  mockId?: string;
  selectedId?: string;
  onSelect: (id: string) => void;
  initialSearch?: string;
  /** Opens the replay dialog for the checked events. Omit to hide the bulk replay action. */
  onReplay?: (eventIds: string[]) => void;
  empty: ReactNode;
  canWrite: boolean;
}

/** Chronological, filterable, virtualized event list with live updates and keyboard navigation. */
export function EventList({ endpointId, mockId, selectedId, onSelect, initialSearch = '', onReplay, empty, canWrite }: EventListProps) {
  const qc = useQueryClient();
  const [search, setSearch] = useState(initialSearch);
  const [debounced, setDebounced] = useState(initialSearch);
  const [method, setMethod] = useState('');
  const [verification, setVerification] = useState('');
  const [paused, setPaused] = useState(false);
  const [checked, setChecked] = useState<Set<string>>(new Set());
  const [fresh, setFresh] = useState<Set<string>>(new Set());
  const scrollRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  // Screen readers learn about live events through a polite live region. Arrivals are
  // counted for one second and announced together, so that a burst is one message.
  const [announcement, setAnnouncement] = useState('');
  const arrivals = useRef<{ count: number; last: string; timer?: ReturnType<typeof setTimeout> }>({ count: 0, last: '' });
  const announce = useCallback((ev: Event) => {
    const a = arrivals.current;
    a.count++;
    a.last = `${ev.method} ${ev.path}`;
    if (a.timer) return;
    a.timer = setTimeout(() => {
      setAnnouncement(a.count === 1 ? `New event: ${a.last}` : `${a.count} new events`);
      a.count = 0;
      a.timer = undefined;
    }, 1000);
  }, []);
  useEffect(() => () => clearTimeout(arrivals.current.timer), []);

  useEffect(() => {
    const t = setTimeout(() => setDebounced(search.trim()), 250);
    return () => clearTimeout(t);
  }, [search]);
  useEffect(() => setChecked(new Set()), [endpointId, mockId]);

  const filters = useMemo(
    () => ({ endpoint_id: endpointId, mock_id: mockId, source: mockId ? ('mock' as const) : endpointId ? ('endpoint' as const) : undefined, q: debounced || undefined, method: method || undefined, verification: (verification || undefined) as Event['verification_status'] | undefined }),
    [endpointId, mockId, debounced, method, verification],
  );
  const filtered = Boolean(debounced || method || verification);
  const queryKey = useMemo(() => [currentWorkspaceId() ?? '', '/events#list', filters], [filters]);

  const query = useInfiniteQuery({
    queryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => api.call('get', '/events', { query: { ...filters, limit: 100, cursor: pageParam }, signal }) as Promise<EventsPage>,
    getNextPageParam: (last) => (last.has_more ? last.next_cursor : undefined),
  });
  const events = useMemo(() => query.data?.pages.flatMap((p) => p.items ?? []) ?? [], [query.data]);

  const live = useLiveStream({
    endpointId,
    mockId,
    paused,
    onEvent: useCallback(
      (ev: Event) => {
        if (filtered) {
          // The server evaluates filters; a refetch keeps the filtered list exact.
          void qc.invalidateQueries({ queryKey });
          return;
        }
        if (mockId ? ev.mock_id !== mockId : ev.source !== 'endpoint') return;
        announce(ev);
        qc.setQueryData<InfiniteData<EventsPage>>(queryKey, (data) => {
          if (!data || data.pages[0]?.items?.some((e) => e.id === ev.id)) return data;
          const [first, ...rest] = data.pages;
          return { ...data, pages: [{ ...first!, items: [ev, ...(first!.items ?? [])] }, ...rest] };
        });
        setFresh((s) => new Set(s).add(ev.id));
        setTimeout(() => setFresh((s) => {
          const n = new Set(s);
          n.delete(ev.id);
          return n;
        }), 1600);
        void qc.invalidateQueries({ predicate: (q) => q.queryKey[1] === '/endpoints' || q.queryKey[1] === '/workspace/usage' });
      },
      [qc, queryKey, filtered, mockId, announce],
    ),
  });

  const virtual = useVirtualizer({ count: events.length + (query.hasNextPage ? 1 : 0), getScrollElement: () => scrollRef.current, estimateSize: () => 45, overscan: 12 });
  const items = virtual.getVirtualItems();
  const lastIndex = items[items.length - 1]?.index ?? 0;
  useEffect(() => {
    if (lastIndex >= events.length - 10 && query.hasNextPage && !query.isFetchingNextPage) void query.fetchNextPage();
  }, [lastIndex, events.length, query]);

  // Keyboard: j / k or arrows move the selection, "/" focuses search.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement;
      if (target.closest('input, textarea, select, dialog, [contenteditable]') || e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === '/') {
        e.preventDefault();
        searchRef.current?.focus();
        return;
      }
      const delta = e.key === 'j' || e.key === 'ArrowDown' ? 1 : e.key === 'k' || e.key === 'ArrowUp' ? -1 : 0;
      if (!delta || events.length === 0) return;
      if (e.key.startsWith('Arrow') && !scrollRef.current?.contains(target) && target !== document.body) return;
      e.preventDefault();
      const i = events.findIndex((ev) => ev.id === selectedId);
      const next = events[Math.max(0, Math.min(events.length - 1, i + delta))];
      if (next) {
        onSelect(next.id);
        virtual.scrollToIndex(events.indexOf(next), { align: 'auto' });
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [events, selectedId, onSelect, virtual]);

  const toggle = (id: string) =>
    setChecked((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const deleteChecked = async () => {
    try {
      const res = await call('post', '/events/delete', { body: { event_ids: [...checked] } });
      toast(`Deleted ${res.deleted} event${res.deleted === 1 ? '' : 's'}${res.kept ? `; kept ${res.kept} with active deliveries` : ''}.`);
      setChecked(new Set());
      void qc.invalidateQueries({ queryKey });
    } catch (err) {
      toastError(err);
    }
  };

  const selection = [...checked];
  return (
    <>
      <div className="pane-head" style={{ flexWrap: 'wrap' }}>
        <div className="search grow">
          <Search />
          <input ref={searchRef} className="input" placeholder="Search body, path, headers" aria-label="Search events" value={search} onChange={(e) => setSearch(e.target.value)} />
        </div>
        <button className="btn ghost icon" aria-label={paused ? 'Resume live updates' : 'Pause live updates'} title={paused ? 'Resume live updates' : 'Pause live updates'} onClick={() => setPaused(!paused)}>
          {paused ? <Play /> : <Pause />}
        </button>
        <button className="btn ghost icon" aria-label="Refresh" title="Refresh" onClick={() => void query.refetch()}>
          <RotateCw />
        </button>
      </div>
      <div className="toolbar">
        <select className="select" style={{ width: 96 }} aria-label="Filter by method" value={method} onChange={(e) => setMethod(e.target.value)}>
          <option value="">Method</option>
          {['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD', 'OPTIONS'].map((m) => (
            <option key={m}>{m}</option>
          ))}
        </select>
        {!mockId && (
          <select className="select" style={{ width: 120 }} aria-label="Filter by signature" value={verification} onChange={(e) => setVerification(e.target.value)}>
            <option value="">Signature</option>
            {['valid', 'invalid', 'missing', 'expired', 'error', 'none'].map((v) => (
              <option key={v}>{v}</option>
            ))}
          </select>
        )}
        {filtered && (
          <button className="btn ghost sm" onClick={() => { setSearch(''); setMethod(''); setVerification(''); }}>
            <X /> Clear
          </button>
        )}
        <span className="grow" />
        <LiveIndicator state={live} />
        <span className="sr-only" aria-live="polite" data-testid="event-announcement">
          {announcement}
        </span>
      </div>
      {selection.length > 0 && (
        <div className="toolbar" style={{ background: 'var(--bg-subtle)' }}>
          <span className="num">{selection.length} selected</span>
          <span className="grow" />
          {selection.length === 2 && (
            <button className="btn sm" onClick={() => navigate(`/app/compare/${selection[0]}/${selection[1]}`)}>
              <GitCompareArrows /> Compare
            </button>
          )}
          {onReplay && canWrite && (
            <button className="btn sm" onClick={() => onReplay(selection)}>
              <RotateCw /> Replay
            </button>
          )}
          {canWrite && (
            <button className="btn sm danger" onClick={() => void deleteChecked()}>
              <Trash2 /> Delete
            </button>
          )}
          <button className="btn ghost icon sm" aria-label="Clear selection" onClick={() => setChecked(new Set())}>
            <X />
          </button>
        </div>
      )}
      <div ref={scrollRef} className="pane-scroll">
        {query.isPending ? (
          <Loading />
        ) : query.isError ? (
          <ErrorState error={query.error} retry={() => void query.refetch()} />
        ) : events.length === 0 ? (
          filtered ? (
            <Empty icon={<CircleSlash />} title="No events match">
              No captured event matches the current search and filters.
            </Empty>
          ) : (
            empty
          )
        ) : (
          <div role="list" aria-label="Events" style={{ height: virtual.getTotalSize(), position: 'relative' }}>
            {items.map((item) => {
              const ev = events[item.index];
              if (!ev) {
                return (
                  <div key="more" className="row" style={{ position: 'absolute', top: 0, left: 0, right: 0, height: item.size, transform: `translateY(${item.start}px)`, justifyContent: 'center' }}>
                    <Spinner label="Loading more events" />
                  </div>
                );
              }
              return (
                <div key={ev.id} role="listitem" className="event-item" style={{ height: item.size, transform: `translateY(${item.start}px)` }}>
                  <button type="button" aria-current={ev.id === selectedId ? 'true' : undefined} className={`list-row event-row ${fresh.has(ev.id) ? 'fresh' : ''}`} onClick={() => onSelect(ev.id)}>
                    <span className="top">
                      <Method method={ev.method} />
                      <span className="path truncate grow" title={ev.path + (ev.query ? `?${ev.query}` : '')}>
                        {ev.path}
                        {ev.query && <span className="faint">?{ev.query}</span>}
                      </span>
                      {!ev.accepted && <span className="badge red">rejected</span>}
                      <VerificationBadge status={ev.verification_status} short />
                    </span>
                    <span className="meta">
                      <span className="num" title={ev.received_at}>
                        {clock(ev.received_at)}
                      </span>
                      <span>{ago(ev.received_at)}</span>
                      <span className="num">{bytes(ev.body_size)}</span>
                      {mockId ? <HttpStatus code={ev.response_status} /> : ev.route_count > 0 ? <span>→ {ev.route_count}</span> : null}
                    </span>
                  </button>
                  <input type="checkbox" className="event-check" aria-label={`Select event ${ev.method} ${ev.path}`} checked={checked.has(ev.id)} onChange={() => toggle(ev.id)} />
                </div>
              );
            })}
          </div>
        )}
      </div>
    </>
  );
}

export function EmptyInboxIcon() {
  return <Inbox />;
}
