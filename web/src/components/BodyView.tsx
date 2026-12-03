import { EyeOff, FileWarning } from 'lucide-react';
import { useMemo, useState } from 'react';
import type { EventBody } from '../api';
import { base64ToBytes, bytes, hexDump } from '../lib/format';
import { JsonView } from './JsonView';
import { CopyButton, Empty, Segment } from './ui';

type Mode = 'pretty' | 'raw' | 'hex';

function formPairs(text: string): Array<[string, string]> {
  const out: Array<[string, string]> = [];
  for (const [k, v] of new URLSearchParams(text)) out.push([k, v]);
  return out;
}

/** Displays a request or response body: formatted, raw text, or a hex dump for binary data. */
export function BodyView({ body, contentType = '', actions, compact }: { body: EventBody; contentType?: string; actions?: React.ReactNode; compact?: boolean }) {
  const isText = body.encoding === 'utf8';
  const parsed = useMemo(() => {
    if (!isText || body.truncated || body.data.trim() === '') return undefined;
    try {
      return { value: JSON.parse(body.data) as unknown };
    } catch {
      return undefined;
    }
  }, [body, isText]);
  const isForm = isText && contentType.includes('x-www-form-urlencoded');
  const [mode, setMode] = useState<Mode>('pretty');
  const effective: Mode = !isText ? 'hex' : mode === 'pretty' && !parsed && !isForm ? 'raw' : mode;
  const raw = useMemo(() => (isText ? new TextEncoder().encode(body.data) : base64ToBytes(body.data)), [body, isText]);

  if (body.size === 0) return <Empty title="No body">The request was sent without a body.</Empty>;

  return (
    <div className="col" style={{ gap: 0, flex: 1, minHeight: 0 }}>
      <div className="toolbar">
        <Segment
          label="Body format"
          value={effective}
          onChange={setMode}
          options={[
            ...(parsed || isForm ? [{ value: 'pretty' as Mode, label: parsed ? 'JSON' : 'Form' }] : []),
            ...(isText ? [{ value: 'raw' as Mode, label: 'Raw' }] : []),
            { value: 'hex' as Mode, label: 'Hex' },
          ]}
        />
        <span className="faint num">{bytes(body.size)}</span>
        {contentType && <span className="faint truncate">{contentType}</span>}
        {body.redacted && (
          <span className="badge amber" title="This is a redacted display representation. The stored bytes are unchanged.">
            <EyeOff size={11} /> Redacted view
          </span>
        )}
        <span className="grow" />
        {isText && <CopyButton text={body.data} label="Copy" />}
        {actions}
      </div>
      {body.truncated && (
        <div className="notice amber" style={{ margin: 8 }}>
          <FileWarning />
          <span>Showing the first part of a {bytes(body.size)} body. Download the original to see all of it.</span>
        </div>
      )}
      {effective === 'pretty' && parsed && <JsonView value={parsed.value} search={!compact} />}
      {effective === 'pretty' && !parsed && isForm && (
        <div className="pane-scroll" tabIndex={0} role="region" aria-label="Form fields">
          <div className="kv">
            {formPairs(body.data).map(([k, v], i) => (
              <FragmentRow key={i} k={k} v={v} />
            ))}
          </div>
        </div>
      )}
      {effective === 'raw' && (
        <div className="pane-scroll" tabIndex={0} role="region" aria-label="Raw body">
          <pre className="code">{body.data}</pre>
        </div>
      )}
      {effective === 'hex' && (
        <div className="pane-scroll" tabIndex={0} role="region" aria-label="Hex dump">
          <pre className="hex">{hexDump(raw)}</pre>
        </div>
      )}
    </div>
  );
}

function FragmentRow({ k, v }: { k: string; v: string }) {
  return (
    <>
      <div className="k">{k}</div>
      <div className="v">{v}</div>
    </>
  );
}
