import { useState, type FormEvent } from 'react';
import { call, useGet, useInvalidate, type components } from '../api';
import { useWorkspace } from '../session';
import { Dialog, Empty, ErrorState, Field, Loading, confirm, toast, toastError } from './ui';

type S = components['schemas'];
type Credential = S['EnvironmentSecret'];
type Profile = S['AuthProfile'];
type Environment = S['Environment'];
type CredentialType = Credential['auth_type'];

export function EnvironmentsTab() {
  const environments = useGet('/environments');
  const invalidate = useInvalidate();
  const [name, setName] = useState('');
  const [busy, setBusy] = useState(false);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setBusy(true);
    try {
      await call('post', '/environments', { body: { name: name.trim() } });
      setName('');
      invalidate('/environments');
      toast('Environment created.');
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  return <div className="content col">
    <h2>Environments</h2>
    <form className="row wrap" onSubmit={(event) => void submit(event)}>
      <Field label="Environment name">{id => <input id={id} className="input" value={name} onChange={event => setName(event.target.value)} maxLength={100} required />}</Field>
      <button className="btn primary" disabled={busy || !name.trim()}>Create environment</button>
    </form>
    {environments.isPending ? <Loading /> : environments.isError ? <ErrorState error={environments.error} />
      : !environments.data?.length ? <Empty title="No environments">Create an environment to group its credentials.</Empty>
        : <ul>{environments.data.map(environment => <li key={environment.id}>{environment.name}</li>)}</ul>}
  </div>;
}

function CredentialDialog({ environments, current, close }: { environments: Environment[]; current?: Credential; close: () => void }) {
  const invalidate = useInvalidate();
  const [env, setEnv] = useState(current?.environment_id ?? environments[0]?.id ?? '');
  const [name, setName] = useState(current?.name ?? '');
  const [type, setType] = useState<CredentialType>(current?.auth_type ?? 'bearer');
  const [value, setValue] = useState('');
  const [label, setLabel] = useState('');
  const [busy, setBusy] = useState(false);
  const needsLabel = type === 'basic' || type === 'header';

  async function save() {
    setBusy(true);
    const auth: S['DestinationAuth'] = type === 'basic' ? { type, username: label, password: value }
      : type === 'header' ? { type, header: label, value }
        : type === 'hmac' ? { type, secret: value } : { type, token: value };
    try {
      if (current) {
        await call('post', '/environment-secrets/{id}/rotate', { path: { id: current.id }, body: { revision: current.revision, auth } });
        toast('Credential rotated. Update profiles that use its previous revision.');
      } else {
        await call('post', '/environment-secrets', { body: { environment_id: env, name: name.trim(), auth } });
        toast('Credential created.');
      }
      invalidate('/environment-secrets', '/auth-profiles');
      close();
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  return <Dialog title={current ? 'Rotate credential' : 'New credential'} onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !env || !name.trim() || !value || (needsLabel && !label.trim())}
      onClick={() => void save()}>{current ? 'Rotate credential' : 'Create credential'}</button>
  </>}>
    {!current && <div className="form-grid">
      <Field label="Environment">{id => <select id={id} className="select" value={env} onChange={event => setEnv(event.target.value)}>
        {environments.map(environment => <option key={environment.id} value={environment.id}>{environment.name}</option>)}
      </select>}</Field>
      <Field label="Credential name">{id => <input id={id} className="input" maxLength={100} value={name} onChange={event => setName(event.target.value)} />}</Field>
    </div>}
    <Field label="Authentication type">{id => <select id={id} className="select" value={type} onChange={event => {
      setType(event.target.value as CredentialType);
      setLabel('');
      setValue('');
    }}>
      <option value="bearer">Bearer token</option><option value="basic">Basic authentication</option>
      <option value="header">Custom header</option><option value="hmac">Standard Webhooks signature</option>
    </select>}</Field>
    {needsLabel && <Field label={type === 'basic' ? 'User name' : 'Header name'}>{id => <input id={id} className="input" value={label} onChange={event => setLabel(event.target.value)} />}</Field>}
    <Field label={type === 'basic' ? 'Password' : type === 'header' ? 'Header value' : type === 'hmac' ? 'Signing secret' : 'Token'}>
      {id => <input id={id} className="input" type="password" autoComplete="new-password" value={value} onChange={event => setValue(event.target.value)} />}
    </Field>
  </Dialog>;
}

function ProfileDialog({ environments, credentials, current, close }: {
  environments: Environment[]; credentials: Credential[]; current?: Profile; close: () => void;
}) {
  const invalidate = useInvalidate();
  const [env, setEnv] = useState(current?.environment_id ?? environments[0]?.id ?? '');
  const [secret, setSecret] = useState(current?.secret_id ?? '');
  const [name, setName] = useState(current?.name ?? '');
  const [origin, setOrigin] = useState(current?.origin ?? '');
  const [busy, setBusy] = useState(false);
  const choices = credentials.filter(row => row.environment_id === env && !row.revoked_at);
  const picked = choices.find(row => row.id === secret);

  async function save() {
    if (!picked) return;
    setBusy(true);
    try {
      const body = { name: name.trim(), environment_id: env, origin: origin.trim(), secret_id: picked.id, secret_revision: picked.revision };
      if (current) {
        await call('patch', '/auth-profiles/{id}', { path: { id: current.id }, body: { ...body, revision: current.revision } });
      } else {
        await call('post', '/auth-profiles', { body });
      }
      invalidate('/auth-profiles');
      toast('Auth profile saved.');
      close();
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  return <Dialog title={current ? 'Edit auth profile' : 'New auth profile'} onClose={close} footer={<>
    <button className="btn" onClick={close}>Cancel</button>
    <button className="btn primary" disabled={busy || !picked || !name.trim() || !origin.trim()} onClick={() => void save()}>Save profile</button>
  </>}>
    <div className="form-grid">
      <Field label="Profile name">{id => <input id={id} className="input" value={name} onChange={event => setName(event.target.value)} maxLength={100} />}</Field>
      <Field label="Allowed origin" hint="Include the scheme and port when applicable.">{id => <input id={id} className="input" type="url" value={origin} onChange={event => setOrigin(event.target.value)} />}</Field>
      <Field label="Environment">{id => <select id={id} className="select" value={env} onChange={event => { setEnv(event.target.value); setSecret(''); }}>
        {environments.map(environment => <option key={environment.id} value={environment.id}>{environment.name}</option>)}
      </select>}</Field>
      <Field label="Credential revision">{id => <select id={id} className="select" value={picked?.id ?? ''} onChange={event => setSecret(event.target.value)}>
        <option value="">Choose a credential</option>
        {choices.map(row => <option key={row.id} value={row.id}>{row.name} · revision {row.revision}</option>)}
      </select>}</Field>
    </div>
    <p className="muted">This profile authorizes tests of verified destinations on the allowed origin.</p>
  </Dialog>;
}

function ProfileTest({ profile, close }: { profile: Profile; close: () => void }) {
  const { role } = useWorkspace();
  const [pages, setPages] = useState<string[]>([]);
  const destinations = useGet('/destinations', { query: { cursor: pages.at(-1) } });
  const [selected, setSelected] = useState('');
  const [key] = useState(() => crypto.randomUUID());
  const [busy, setBusy] = useState(false);
  const [started, setStarted] = useState(false);
  const [operation, setOperation] = useState('');
  const [outcome, setOutcome] = useState<S['EffectOperation']['outcome']>('pending');
  const [diagnostic, setDiagnostic] = useState<S['EffectDiagnostic']>();
  const matches = (destinations.data?.items ?? []).filter(row =>
    row.verified && row.verification_expires_at && Date.parse(row.verification_expires_at) > Date.now() && row.verification_method !== 'local_enrollment' && !row.paused && !row.archived_at &&
    new URL(row.url).origin === new URL(profile.origin).origin);

  async function run() {
    setBusy(true);
    setStarted(true);
    try {
      const result = await call('post', '/auth-profiles/{id}/test-destination', {
        path: { id: profile.id }, idempotencyKey: key, body: { destination_id: selected, revision: profile.revision },
      });
      setOperation(result.id);
      setOutcome(result.outcome);
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  async function revealDiagnostic() {
    setBusy(true);
    try {
      setDiagnostic(await call('get', '/effects/{id}/diagnostic', { path: { id: operation } }));
    } catch (error) {
      toastError(error);
    } finally {
      setBusy(false);
    }
  }

  return <Dialog title="Test auth profile" onClose={close} footer={<>
    <button className="btn" onClick={close}>{outcome === 'pending' ? 'Cancel' : 'Done'}</button>
    {outcome === 'pending' && <button className="btn primary" disabled={busy || !selected} onClick={() => void run()}>{started ? 'Check effect' : 'Send test request'}</button>}
    {outcome === 'protected' && !diagnostic && (role === 'owner' || role === 'admin') &&
      <button className="btn primary" disabled={busy} onClick={() => void revealDiagnostic()}>Reveal test outcome</button>}
  </>}>
    {destinations.isPending ? <Loading /> : destinations.isError ? <ErrorState error={destinations.error} />
      : <Field label="Verified destination">{id => <select id={id} className="select" value={selected} disabled={started} onChange={event => setSelected(event.target.value)}>
        <option value="">{matches.length ? 'Choose a destination' : 'No verified destinations on this page'}</option>
        {matches.map(destination => <option key={destination.id} value={destination.id}>{destination.name}</option>)}
      </select>}</Field>}
    {!started && <div className="row">
      <button className="btn" disabled={!pages.length} onClick={() => { setSelected(''); setPages(pages.slice(0, -1)); }}>Previous destinations</button>
      <button className="btn" disabled={!destinations.data?.next_cursor} onClick={() => {
        const cursor = destinations.data?.next_cursor;
        if (cursor) { setSelected(''); setPages([...pages, cursor]); }
      }}>Next destinations</button>
    </div>}
    {operation && <p role="status">
      {diagnostic ? `HTTP ${diagnostic.http_status}. ${({ accepted: 'Credentials accepted.', authentication_rejected: 'The receiver rejected the credentials.', receiver_error: 'The receiver returned an error.' })[diagnostic.result]}`
        : outcome === 'held' ? `Receiver acknowledgement is uncertain. Effect ${operation} is held.`
          : outcome === 'cancelled' ? 'The effect was cancelled.'
            : outcome === 'protected' ? 'Receiver output is protected.' : `Effect ${operation} is pending.`}
    </p>}
  </Dialog>;
}

export function SecretsTab() {
  const env = useGet('/environments');
  const credentials = useGet('/environment-secrets');
  const profiles = useGet('/auth-profiles');
  const invalidate = useInvalidate();
  const [editor, setEditor] = useState<{ kind: 'credential'; current?: Credential } | { kind: 'profile'; current?: Profile } | { kind: 'test'; current: Profile } | null>(null);
  const environments = env.data ?? [];
  const rows = credentials.data ?? [];
  const nameOf = (id: string) => environments.find(row => row.id === id)?.name ?? 'Unavailable';

  async function revoke(row: Credential | Profile) {
    if (!await confirm({ title: `Revoke ${row.name}?`, body: 'Future test requests using this binding will be denied.', label: 'Revoke', danger: true })) return;
    try {
      const input = { path: { id: row.id }, body: { revision: row.revision } };
      if ('auth_type' in row) await call('post', '/environment-secrets/{id}/revoke', input);
      else await call('post', '/auth-profiles/{id}/revoke', input);
      invalidate('/environment-secrets', '/auth-profiles');
      toast('Revoked.');
    } catch (error) {
      toastError(error);
    }
  }

  if (env.isPending || credentials.isPending || profiles.isPending) return <Loading />;
  const error = env.error ?? credentials.error ?? profiles.error;
  if (error) return <ErrorState error={error} />;

  return <div className="content col">
    <div className="row wrap"><h2 className="grow">Credentials</h2><button className="btn" disabled={!environments.length} onClick={() => setEditor({ kind: 'credential' })}>New credential</button></div>
    {!rows.length ? <Empty title="No credentials">Create a credential in an environment to use it in an auth profile.</Empty> : <ul className="col">
      {rows.map(row => <li key={row.id} className="row wrap">
        <span className="grow"><strong>{row.name}</strong> · {nameOf(row.environment_id)} · revision {row.revision}{row.revoked_at && ' · Revoked'}</span>
        {!row.revoked_at && <>
          <button className="btn ghost" aria-label={`Rotate ${row.name}`} onClick={() => setEditor({ kind: 'credential', current: row })}>Rotate</button>
          <button className="btn ghost" aria-label={`Revoke ${row.name}`} onClick={() => void revoke(row)}>Revoke</button>
        </>}
      </li>)}
    </ul>}
    <div className="row wrap"><h2 className="grow">Auth profiles</h2><button className="btn" disabled={!rows.some(row => !row.revoked_at)} onClick={() => setEditor({ kind: 'profile' })}>New auth profile</button></div>
    {!profiles.data?.length ? <Empty title="No auth profiles">Bind a credential to an origin for destination tests.</Empty> : <ul className="col">
      {profiles.data.map(row => {
        const current = rows.find(secret => secret.id === row.secret_id && secret.revision === row.secret_revision && !secret.revoked_at);
        return <li key={row.id} className="row wrap">
          <span className="grow"><strong>{row.name}</strong> · {row.origin} · {current?.name ?? 'Credential revision unavailable'}{row.revoked_at && ' · Revoked'}</span>
          {!row.revoked_at && <>
            <button className="btn ghost" aria-label={`Edit ${row.name}`} onClick={() => setEditor({ kind: 'profile', current: row })}>Edit</button>
            <button className="btn ghost" disabled={!current} aria-label={`Test ${row.name}`} onClick={() => setEditor({ kind: 'test', current: row })}>Test</button>
            <button className="btn ghost" aria-label={`Revoke ${row.name}`} onClick={() => void revoke(row)}>Revoke</button>
          </>}
        </li>;
      })}
    </ul>}
    {editor?.kind === 'credential' && <CredentialDialog environments={environments} current={editor.current} close={() => setEditor(null)} />}
    {editor?.kind === 'profile' && <ProfileDialog environments={environments} credentials={rows} current={editor.current} close={() => setEditor(null)} />}
    {editor?.kind === 'test' && <ProfileTest profile={editor.current} close={() => setEditor(null)} />}
  </div>;
}
