import { Activity, BookOpen, Boxes, FlaskConical, History, Inbox, Route as RouteIcon, Send, Settings, Target, Webhook } from 'lucide-react';
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ComponentType } from 'react';
import { useGet } from '../api';
import { navigate } from '../router';

interface Command {
  label: string;
  hint?: string;
  icon: ComponentType;
  run: () => void;
}

const PAGES: Array<[string, string, ComponentType]> = [
  ['Inbox', '/app/inbox', Inbox], ['Deliveries', '/app/deliveries', Send], ['Dead letters', '/app/deliveries?status=dead', Send], ['Destinations', '/app/destinations', Target],
  ['Routes', '/app/routes', RouteIcon], ['Replays', '/app/replays', History], ['Mocks', '/app/mocks', Boxes], ['Tests', '/app/tests', FlaskConical],
  ['Operations', '/app/operations', Activity], ['API reference', '/app/api', BookOpen], ['Workspace settings', '/app/settings/workspace', Settings],
  ['Members', '/app/settings/members', Settings], ['API tokens', '/app/settings/tokens', Settings], ['Audit log', '/app/settings/audit', Settings], ['Account', '/app/settings/account', Settings],
];

/** Keyboard-driven navigation: pages, endpoints, mocks, and event lookup by identifier. */
export function CommandPalette({ onClose }: { onClose: () => void }) {
  const ref = useRef<HTMLDialogElement>(null);
  const [q, setQ] = useState('');
  const [index, setIndex] = useState(0);
  const endpoints = useGet('/endpoints', { query: { limit: 100 } });
  const mocks = useGet('/mocks', { query: { limit: 100 } });

  // Return focus to the control that was focused before the palette opened (see Dialog).
  useLayoutEffect(() => {
    const d = ref.current;
    const opener = document.activeElement instanceof HTMLElement && document.activeElement !== document.body ? document.activeElement : null;
    d?.showModal();
    return () => {
      d?.close();
      if (opener?.isConnected) opener.focus();
    };
  }, []);

  const commands = useMemo(() => {
    const go = (to: string) => () => {
      navigate(to);
      onClose();
    };
    const all: Command[] = [
      ...PAGES.map(([label, to, icon]) => ({ label, hint: 'Go to', icon, run: go(to) })),
      ...(endpoints.data?.items ?? []).map((e) => ({ label: e.name, hint: 'Endpoint', icon: Webhook, run: go(`/app/inbox/${e.id}`) })),
      ...(mocks.data?.items ?? []).map((m) => ({ label: m.name, hint: 'Mock', icon: Boxes, run: go(`/app/mocks/${m.id}`) })),
    ];
    const needle = q.trim().toLowerCase();
    const filtered = needle ? all.filter((c) => c.label.toLowerCase().includes(needle)) : all;
    if (/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(needle)) {
      filtered.unshift({ label: `Open event ${needle}`, hint: 'Event', icon: Inbox, run: go(`/app/events/${needle}`) });
    } else if (needle.length >= 2) {
      filtered.push({ label: `Search events for "${q.trim()}"`, hint: 'Search', icon: Inbox, run: go(`/app/inbox?q=${encodeURIComponent(q.trim())}`) });
    }
    return filtered.slice(0, 40);
  }, [q, endpoints.data, mocks.data, onClose]);

  useEffect(() => setIndex(0), [q]);

  return (
    <dialog
      ref={ref}
      className="palette"
      aria-label="Search and commands"
      onCancel={(e) => {
        e.preventDefault();
        onClose();
      }}
      onMouseDown={(e) => e.target === ref.current && onClose()}
    >
      <input
        autoFocus
        role="combobox"
        aria-label="Go to a page, endpoint or mock"
        aria-expanded="true"
        aria-controls="palette-list"
        aria-activedescendant={commands.length > 0 ? `palette-${index}` : undefined}
        placeholder="Go to a page, endpoint or mock, or paste an event id…"
        value={q}
        onChange={(e) => setQ(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'ArrowDown') {
            e.preventDefault();
            setIndex((i) => Math.min(i + 1, commands.length - 1));
          } else if (e.key === 'ArrowUp') {
            e.preventDefault();
            setIndex((i) => Math.max(i - 1, 0));
          } else if (e.key === 'Enter') {
            e.preventDefault();
            commands[index]?.run();
          }
        }}
      />
      <ul id="palette-list" role="listbox" aria-label="Results">
        {commands.length === 0 && (
          <li className="faint" role="option" aria-selected={false} aria-disabled="true">
            No matches
          </li>
        )}
        {commands.map((c, i) => (
          <li key={i} id={`palette-${i}`} role="option" aria-selected={i === index} onMouseEnter={() => setIndex(i)} onClick={c.run}>
            <c.icon />
            <span className="truncate">{c.label}</span>
            <span className="hint">{c.hint}</span>
          </li>
        ))}
      </ul>
    </dialog>
  );
}
