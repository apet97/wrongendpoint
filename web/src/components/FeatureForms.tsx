import { useRef, useState, type FormEvent, type ReactNode } from 'react';
import { CodeBlock, Dialog, toastError } from './ui';

export function FeatureForm({ children, submit, onSubmit }: {
  children: ReactNode;
  submit: string;
  onSubmit: (data: FormData, key: string) => Promise<unknown>;
}) {
  const [busy, setBusy] = useState(false);
  const draft = useRef<{ request: string; key: string } | null>(null);
  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy) return;
    const form = event.currentTarget;
    const data = new FormData(form);
    const request = JSON.stringify([...data.entries()]);
    const key = draft.current?.request === request ? draft.current.key : Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('');
    draft.current = { request, key };
    setBusy(true);
    try {
      await onSubmit(data, key);
      draft.current = null;
      form.reset();
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }
  return <form className="feature-form" onSubmit={save}>
    {children}
    <div><button className="btn primary" disabled={busy}>{busy ? 'Saving…' : submit}</button></div>
  </form>;
}

export function formValue(data: FormData, key: string): string {
  return String(data.get(key) ?? '');
}

export function FeaturePanel({ title, children }: { title: string; children: ReactNode }) {
  return <section className="panel feature-panel">
    <div className="panel-head"><h2>{title}</h2></div>
    <div className="panel-body">{children}</div>
  </section>;
}

export function IssuedSecret({ title, text, onClose }: { title: string; text: string; onClose: () => void }) {
  return <Dialog title={title} onClose={onClose} footer={<button className="btn primary" onClick={onClose}>Done</button>}>
    <p>Copy this credential now. It is displayed only when issued.</p>
    <CodeBlock code={text} />
  </Dialog>;
}

export function MoreFeatureResults({ query, label }: {
  query: { hasNextPage: boolean; isFetchingNextPage: boolean; fetchNextPage: () => Promise<unknown> };
  label: string;
}) {
  return query.hasNextPage ? <button type="button" className="btn sm" disabled={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()}>
    {query.isFetchingNextPage ? 'Loading…' : label}
  </button> : null;
}
