import { useVirtualizer } from '@tanstack/react-virtual';
import { ChevronDown, ChevronRight, Search } from 'lucide-react';
import { memo, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { flatten, initialCollapsed, lineText, resolvePath, type JsonLine } from '../lib/json';
import { CopyButton } from './ui';

function highlight(text: string, needle: string): ReactNode {
  if (!needle) return text;
  const lower = text.toLowerCase();
  const n = needle.toLowerCase();
  const parts: ReactNode[] = [];
  let from = 0;
  for (let at = lower.indexOf(n); at >= 0 && parts.length < 40; at = lower.indexOf(n, from)) {
    if (at > from) parts.push(text.slice(from, at));
    parts.push(<mark key={at}>{text.slice(at, at + n.length)}</mark>);
    from = at + n.length;
  }
  parts.push(text.slice(from));
  return parts;
}

function Scalar({ value, needle }: { value: unknown; needle: string }) {
  if (value === null) return <span className="j-null">null</span>;
  switch (typeof value) {
    case 'string':
      return <span className="j-str">{highlight(JSON.stringify(value), needle)}</span>;
    case 'number':
      return <span className="j-num">{highlight(String(value), needle)}</span>;
    case 'boolean':
      return <span className="j-bool">{String(value)}</span>;
    default:
      return <span className="j-punct">{Array.isArray(value) ? '[]' : '{}'}</span>;
  }
}

const Line = memo(function Line({ line, needle, selected, onToggle, onSelect }: { line: JsonLine; needle: string; selected: boolean; onToggle: (path: string) => void; onSelect: (path: string) => void }) {
  const match = needle !== '' && lineText(line).toLowerCase().includes(needle.toLowerCase());
  const foldable = line.kind === 'open' || line.kind === 'collapsed';
  return (
    <div className="json-line" data-match={match} data-selected={selected} onClick={() => onSelect(line.path)}>
      <span style={{ width: 8 + line.depth * 16, flex: 'none' }} />
      {foldable ? (
        <button
          type="button"
          className="json-toggle"
          aria-label={line.kind === 'collapsed' ? `Expand ${line.path}` : `Collapse ${line.path}`}
          aria-expanded={line.kind === 'open'}
          onClick={(e) => {
            e.stopPropagation();
            onToggle(line.path);
          }}
        >
          {line.kind === 'collapsed' ? <ChevronRight size={12} /> : <ChevronDown size={12} />}
        </button>
      ) : (
        <span className="json-toggle" />
      )}
      <span className="json-val">
        {line.key !== undefined && (
          <>
            <span className="j-key">{highlight(JSON.stringify(line.key), needle)}</span>
            <span className="j-punct">: </span>
          </>
        )}
        {line.kind === 'leaf' && <Scalar value={line.value} needle={needle} />}
        {line.kind === 'open' && <span className="j-punct">{line.bracket}</span>}
        {line.kind === 'close' && <span className="j-punct">{line.bracket === '{' ? '}' : ']'}</span>}
        {line.kind === 'collapsed' && (
          <>
            <span className="j-punct">{line.bracket}</span>
            <span className="j-meta">
              {' '}
              {line.count} {line.bracket === '{' ? (line.count === 1 ? 'key' : 'keys') : line.count === 1 ? 'item' : 'items'}{' '}
            </span>
            <span className="j-punct">{line.bracket === '{' ? '}' : ']'}</span>
          </>
        )}
        {line.comma && <span className="j-punct">,</span>}
      </span>
    </div>
  );
});

/**
 * Interactive JSON tree: collapsible nodes, in-document search, a JSON path for the
 * selected node, and path navigation. Values are rendered as text nodes, never as markup.
 */
export function JsonView({ value, search = true }: { value: unknown; search?: boolean }) {
  const [collapsed, setCollapsed] = useState(() => initialCollapsed(value));
  const [needle, setNeedle] = useState('');
  const [selected, setSelected] = useState('$');
  const [pathInput, setPathInput] = useState('');
  const [pathError, setPathError] = useState(false);
  const scrollRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    setCollapsed(initialCollapsed(value));
    setSelected('$');
    setNeedle('');
  }, [value]);

  // While searching, everything is expanded so that matches are visible.
  const lines = useMemo(() => flatten(value, needle ? new Set() : collapsed), [value, collapsed, needle]);
  const matches = useMemo(() => (needle ? lines.reduce((n, l) => n + (lineText(l).toLowerCase().includes(needle.toLowerCase()) ? 1 : 0), 0) : 0), [lines, needle]);

  const virtual = useVirtualizer({ count: lines.length, getScrollElement: () => scrollRef.current, estimateSize: () => 19.2, overscan: 30 });
  const toggle = (path: string) =>
    setCollapsed((prev) => {
      const next = new Set(prev);
      if (next.has(path)) next.delete(path);
      else next.add(path);
      return next;
    });

  const goToPath = () => {
    const res = resolvePath(value, pathInput);
    setPathError(!res.found);
    if (!res.found) return;
    setNeedle('');
    setCollapsed((prev) => {
      const next = new Set(prev);
      for (const a of res.ancestors.slice(0, -1)) next.delete(a);
      return next;
    });
    setSelected(res.path);
    requestAnimationFrame(() => {
      const fresh = flatten(value, new Set([...collapsed].filter((c) => !res.ancestors.slice(0, -1).includes(c))));
      const index = fresh.findIndex((l) => l.path === res.path);
      if (index >= 0) virtual.scrollToIndex(index, { align: 'center' });
    });
  };

  const jumpToMatch = () => {
    const index = lines.findIndex((l) => lineText(l).toLowerCase().includes(needle.toLowerCase()));
    if (index >= 0) virtual.scrollToIndex(index, { align: 'center' });
  };

  return (
    <div className="col" style={{ gap: 0, minHeight: 0, flex: 1 }}>
      {search && (
        <div className="toolbar">
          <div className="search grow" style={{ maxWidth: 260 }}>
            <Search />
            <input
              className="input"
              placeholder="Search in payload"
              aria-label="Search in payload"
              value={needle}
              onChange={(e) => setNeedle(e.target.value)}
              onKeyDown={(e) => e.key === 'Enter' && jumpToMatch()}
            />
          </div>
          {needle && (
            <span className="faint num" aria-live="polite">
              {matches} {matches === 1 ? 'match' : 'matches'}
            </span>
          )}
          <span className="grow" />
          <button type="button" className="btn ghost sm" onClick={() => setCollapsed(new Set())}>
            Expand all
          </button>
          <button type="button" className="btn ghost sm" onClick={() => setCollapsed(new Set(lines.filter((l) => l.kind === 'open' && l.depth >= 1).map((l) => l.path)))}>
            Collapse
          </button>
        </div>
      )}
      <div ref={scrollRef} className="pane-scroll" tabIndex={0} aria-label="JSON document">
        <div className="json" style={{ height: virtual.getTotalSize() + 16, position: 'relative' }}>
          {virtual.getVirtualItems().map((item) => {
            const line = lines[item.index]!;
            return (
              <div key={item.key} style={{ position: 'absolute', top: 8, left: 0, right: 0, transform: `translateY(${item.start}px)`, height: item.size }}>
                <Line line={line} needle={needle} selected={line.path === selected && line.kind !== 'close'} onToggle={toggle} onSelect={setSelected} />
              </div>
            );
          })}
        </div>
      </div>
      {search && (
        <form
          className="pathbar"
          onSubmit={(e) => {
            e.preventDefault();
            goToPath();
          }}
        >
          <span className="faint">path</span>
          <span className="truncate grow" title={selected}>
            {selected}
          </span>
          <CopyButton text={selected} label="Copy path" className="btn ghost icon sm" />
          <input
            className="input mono"
            style={{ width: 200, height: 22 }}
            placeholder="Go to path, e.g. data.object.id"
            aria-label="Go to JSON path"
            aria-invalid={pathError}
            value={pathInput}
            onChange={(e) => {
              setPathInput(e.target.value);
              setPathError(false);
            }}
          />
        </form>
      )}
    </div>
  );
}
