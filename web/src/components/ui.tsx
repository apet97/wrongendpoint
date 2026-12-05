import { AlertCircle, Check, CheckCircle2, Copy, X } from 'lucide-react';
import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState, useSyncExternalStore, type KeyboardEvent as ReactKeyboardEvent, type ReactNode } from 'react';
import { errorMessage } from '../api';

// ---------------------------------------------------------------- toasts

interface Toast {
  id: number;
  kind: 'ok' | 'error';
  text: string;
}
let toasts: Toast[] = [];
let nextToast = 1;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((l) => l());

export function toast(text: string, kind: Toast['kind'] = 'ok') {
  const id = nextToast++;
  toasts = [...toasts, { id, kind, text }];
  emit();
  setTimeout(() => dismiss(id), kind === 'error' ? 8000 : 3500);
}
export const toastError = (err: unknown) => toast(errorMessage(err), 'error');
function dismiss(id: number) {
  toasts = toasts.filter((t) => t.id !== id);
  emit();
}

export function Toasts() {
  const list = useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => toasts,
  );
  // Two live regions: confirmations are polite, errors are assertive. The regions stay
  // mounted, so that screen readers notice the text that is added to them. (An empty
  // role="alert" would do the same, but it would also count as an alert on every page.)
  const render = (t: Toast) => (
    <div key={t.id} className={`toast ${t.kind}`}>
      {t.kind === 'error' ? <AlertCircle /> : <CheckCircle2 />}
      <div className="grow">{t.text}</div>
      <button className="btn ghost icon sm" aria-label="Dismiss" onClick={() => dismiss(t.id)}>
        <X />
      </button>
    </div>
  );
  return (
    <div className="toasts">
      <div className="toast-region" aria-live="assertive" data-testid="toasts-errors">
        {list.filter((t) => t.kind === 'error').map(render)}
      </div>
      <div className="toast-region" role="status" aria-live="polite" data-testid="toasts-status">
        {list.filter((t) => t.kind !== 'error').map(render)}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- basics

export function Spinner({ label = 'Loading' }: { label?: string }) {
  return <span className="spinner" role="status" aria-label={label} />;
}

export function Loading({ label = 'Loading…' }: { label?: string }) {
  return (
    <div className="empty">
      <Spinner />
      <span>{label}</span>
    </div>
  );
}

export function Empty({ icon, title, children, action }: { icon?: ReactNode; title: string; children?: ReactNode; action?: ReactNode }) {
  return (
    <div className="empty">
      {icon}
      <h2>{title}</h2>
      {children && <p>{children}</p>}
      {action}
    </div>
  );
}

export function ErrorState({ error, retry }: { error: unknown; retry?: () => void }) {
  return (
    <div className="empty" role="alert">
      <AlertCircle />
      <h2>Something went wrong</h2>
      <p>{errorMessage(error)}</p>
      {retry && (
        <button className="btn" onClick={retry}>
          Try again
        </button>
      )}
    </div>
  );
}

export function Field({ label, hint, error, children }: { label: string; hint?: ReactNode; error?: string; children: (id: string) => ReactNode }) {
  const id = useId();
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children(id)}
      {error ? <span className="error">{error}</span> : hint ? <span className="hint">{hint}</span> : null}
    </div>
  );
}

export function CopyButton({ text, label = 'Copy', className = 'btn ghost sm' }: { text: string | (() => string | Promise<string>); label?: string; className?: string }) {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      className={className}
      aria-label={label}
      title={label}
      onClick={async (e) => {
        e.stopPropagation();
        try {
          await navigator.clipboard.writeText(typeof text === 'function' ? await text() : text);
          setDone(true);
          setTimeout(() => setDone(false), 1200);
        } catch (err) {
          toastError(err);
        }
      }}
    >
      {done ? <Check /> : <Copy />}
      {className.includes('icon') ? null : done ? 'Copied' : label}
    </button>
  );
}

export function CodeBlock({ code, wrap = true }: { code: string; wrap?: boolean }) {
  return (
    <div className="codeblock">
      <pre className={`code ${wrap ? '' : 'nowrap'}`} tabIndex={wrap ? undefined : 0}>
        {code}
      </pre>
      <span className="copy">
        <CopyButton text={code} className="btn ghost icon sm" />
      </span>
    </div>
  );
}

export function Segment<T extends string>({ value, onChange, options, label }: { value: T; onChange: (v: T) => void; options: Array<{ value: T; label: string }>; label: string }) {
  return (
    <div className="segment" role="group" aria-label={label}>
      {options.map((o) => (
        <button key={o.value} type="button" aria-pressed={value === o.value} onClick={() => onChange(o.value)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

export function Tabs<T extends string>({ value, onChange, tabs, label }: { value: T; onChange: (v: T) => void; tabs: Array<{ id: T; label: ReactNode }>; label: string }) {
  const ref = useRef<HTMLDivElement>(null);
  return (
    <div
      className="tabs"
      role="tablist"
      aria-label={label}
      ref={ref}
      onKeyDown={(e) => {
        if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
        const i = tabs.findIndex((t) => t.id === value);
        const next = tabs[(i + (e.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length]!;
        onChange(next.id);
        requestAnimationFrame(() => ref.current?.querySelector<HTMLButtonElement>('[aria-selected="true"]')?.focus());
      }}
    >
      {tabs.map((t) => (
        <button key={t.id} role="tab" type="button" className="tab" aria-selected={value === t.id} tabIndex={value === t.id ? 0 : -1} onClick={() => onChange(t.id)}>
          {t.label}
        </button>
      ))}
    </div>
  );
}

// ---------------------------------------------------------------- dialog

export function Dialog({ title, onClose, children, footer, wide }: { title: string; onClose: () => void; children: ReactNode; footer?: ReactNode; wide?: boolean }) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  // showModal() traps focus inside the dialog. When the dialog closes, focus goes back to
  // the control that opened it. The browser does this only when close() runs while the
  // dialog is still in the document, and React removes it on unmount; so do it here.
  useLayoutEffect(() => {
    const d = ref.current;
    const opener = document.activeElement instanceof HTMLElement && document.activeElement !== document.body ? document.activeElement : null;
    if (d && !d.open) d.showModal();
    return () => {
      d?.close();
      if (opener?.isConnected) opener.focus();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      className={`dialog ${wide ? 'wide' : ''}`}
      aria-labelledby={titleId}
      onCancel={(e) => {
        e.preventDefault();
        onClose();
      }}
      onMouseDown={(e) => {
        if (e.target === ref.current) onClose();
      }}
    >
      <div className="dialog-head">
        <h2 id={titleId} className="grow">
          {title}
        </h2>
        <button type="button" className="btn ghost icon sm" aria-label="Close" onClick={onClose}>
          <X />
        </button>
      </div>
      <div className="dialog-body">{children}</div>
      {footer && <div className="dialog-foot">{footer}</div>}
    </dialog>
  );
}

export function ConfirmDialog({
  title,
  children,
  confirmLabel,
  danger,
  requireText,
  onConfirm,
  onClose,
}: {
  title: string;
  children: ReactNode;
  confirmLabel: string;
  danger?: boolean;
  requireText?: string;
  onConfirm: () => Promise<unknown> | void;
  onClose: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [typed, setTyped] = useState('');
  return (
    <Dialog
      title={title}
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose}>
            Cancel
          </button>
          <button
            className={`btn ${danger ? 'danger' : 'primary'}`}
            disabled={busy || (requireText !== undefined && typed !== requireText)}
            onClick={async () => {
              setBusy(true);
              try {
                await onConfirm();
                onClose();
              } catch (err) {
                toastError(err);
              } finally {
                setBusy(false);
              }
            }}
          >
            {busy && <Spinner />}
            {confirmLabel}
          </button>
        </>
      }
    >
      <div>{children}</div>
      {requireText !== undefined && (
        <Field label={`Type "${requireText}" to confirm`}>{(id) => <input id={id} className="input" value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" />}</Field>
      )}
    </Dialog>
  );
}

// ---------------------------------------------------------------- menu

/**
 * A menu button (WAI-ARIA menu pattern). Opening moves focus to the first item. Arrow keys,
 * Home and End move between items. Escape, Tab and choosing an item close the menu; Escape
 * and choosing an item return focus to the trigger.
 */
export function Menu({ trigger, children, align = 'right' }: { trigger: (props: { onClick: () => void; 'aria-expanded': boolean; 'aria-haspopup': 'menu' }) => ReactNode; children: (close: () => void) => ReactNode; align?: 'left' | 'right' }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const items = () => Array.from(menuRef.current?.querySelectorAll<HTMLElement>('[role="menuitem"]:not([disabled])') ?? []);
  const close = useCallback(() => {
    setOpen(false);
    ref.current?.querySelector<HTMLElement>('[aria-haspopup="menu"]')?.focus();
  }, []);
  useEffect(() => {
    if (!open) return;
    items()[0]?.focus();
    const onDown = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener('mousedown', onDown);
    return () => document.removeEventListener('mousedown', onDown);
  }, [open]);
  const onKeyDown = (e: ReactKeyboardEvent) => {
    const list = items();
    const i = list.indexOf(document.activeElement as HTMLElement);
    const move = (n: number) => {
      e.preventDefault();
      list[(n + list.length) % list.length]?.focus();
    };
    switch (e.key) {
      case 'Escape':
        e.preventDefault();
        e.stopPropagation();
        close();
        break;
      case 'Tab':
        setOpen(false);
        break;
      case 'ArrowDown':
        move(i + 1);
        break;
      case 'ArrowUp':
        move(i - 1);
        break;
      case 'Home':
        move(0);
        break;
      case 'End':
        move(list.length - 1);
        break;
    }
  };
  return (
    <div className="menu-wrap" ref={ref}>
      {trigger({ onClick: () => setOpen((o) => !o), 'aria-expanded': open, 'aria-haspopup': 'menu' })}
      {open && (
        <div className={`menu ${align === 'left' ? 'left' : ''}`} role="menu" ref={menuRef} onKeyDown={onKeyDown}>
          {children(close)}
        </div>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- domain badges

export function Method({ method }: { method: string }) {
  const cls = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].includes(method) ? method : 'OTHER';
  return <span className={`method ${cls}`}>{method}</span>;
}

const verificationTone: Record<string, string> = { valid: 'green', invalid: 'red', missing: 'red', expired: 'amber', error: 'amber', none: '' };
const verificationLabel: Record<string, string> = { valid: 'Verified', invalid: 'Invalid signature', missing: 'Signature missing', expired: 'Signature expired', error: 'Not verifiable', none: 'Unsigned' };

export function VerificationBadge({ status, short }: { status: string; short?: boolean }) {
  if (status === 'none' && short) return null;
  return <span className={`badge ${verificationTone[status] ?? ''}`}>{short ? status : (verificationLabel[status] ?? status)}</span>;
}

const deliveryTone: Record<string, string> = { succeeded: 'green', dead: 'red', pending: 'amber', running: 'blue', cancelled: '' };
const deliveryLabel: Record<string, string> = { succeeded: 'Delivered', dead: 'Dead letter', pending: 'Pending', running: 'Sending', cancelled: 'Cancelled' };

export function DeliveryBadge({ status }: { status: string }) {
  return <span className={`badge ${deliveryTone[status] ?? ''}`}>{deliveryLabel[status] ?? status}</span>;
}

export function HttpStatus({ code }: { code: number | undefined | null }) {
  if (!code) return <span className="faint">-</span>;
  const tone = code < 300 ? 'green' : code < 400 ? 'blue' : code < 500 ? 'amber' : 'red';
  return <span className={`badge ${tone} num`}>{code}</span>;
}

const healthTone: Record<string, string> = { healthy: 'green', degraded: 'amber', failing: 'red', paused: '', unknown: '' };
export function HealthBadge({ state }: { state: string }) {
  return (
    <span className="row gap-4">
      <span className={`dot ${healthTone[state] ?? ''}`} />
      <span style={{ textTransform: 'capitalize' }}>{state}</span>
    </span>
  );
}

// ---------------------------------------------------------------- imperative confirmation

interface ConfirmRequest {
  title: string;
  body: ReactNode;
  label: string;
  danger?: boolean;
  requireText?: string;
  resolve: (ok: boolean) => void;
}
let confirmRequest: ConfirmRequest | null = null;
const confirmListeners = new Set<() => void>();

/** Asks the user to confirm an action. Resolves to true when confirmed. */
export function confirm(options: Omit<ConfirmRequest, 'resolve'>): Promise<boolean> {
  return new Promise((resolve) => {
    confirmRequest = { ...options, resolve };
    confirmListeners.forEach((l) => l());
  });
}

export function ConfirmHost() {
  const req = useSyncExternalStore(
    (cb) => {
      confirmListeners.add(cb);
      return () => confirmListeners.delete(cb);
    },
    () => confirmRequest,
  );
  if (!req) return null;
  const finish = (ok: boolean) => {
    req.resolve(ok);
    confirmRequest = null;
    confirmListeners.forEach((l) => l());
  };
  return (
    <ConfirmDialog title={req.title} confirmLabel={req.label} danger={req.danger} requireText={req.requireText} onClose={() => finish(false)} onConfirm={() => finish(true)}>
      {req.body}
    </ConfirmDialog>
  );
}
