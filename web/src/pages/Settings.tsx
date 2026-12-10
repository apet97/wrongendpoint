import { Download, KeyRound, Plus, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { atLeast, call, currentWorkspaceId, errorMessage, useGet, useInvalidate, type APIToken } from '../api';
import { CodeBlock, CopyButton, Dialog, Empty, ErrorState, Field, Loading, Spinner, Tabs, confirm, toast, toastError } from '../components/ui';
import { ago, bytes, dateTime, num } from '../lib/format';
import { Link, navigate, useParams } from '../router';
import { settingsTabs } from './Settings.navigation';
import { useSession, useWorkspace } from '../session';
import { AlertsTab } from './Alerts';
import { ConfigurationSettings } from '../components/ConfigurationSettings';
import { EnvironmentsTab, SecretsTab } from '../components/EnvironmentSettings';

const SCOPES = ['diagnostics:original', 'events:read', 'events:write', 'events:reveal', 'events:share', 'endpoints:read', 'endpoints:write', 'endpoint-secrets:sign', 'destinations:read', 'destinations:write', 'destinations:verify', 'auth-profiles:use', 'effects:reconcile', 'routes:read', 'routes:write', 'workflows:read', 'workflows:manage', 'workflows:run', 'workflows:approve', 'workflows:trigger-internal', 'deliveries:read', 'deliveries:write', 'receiver-results:reveal', 'replays:write', 'replays:release-original', 'mocks:read', 'mocks:write', 'proxy:read', 'proxy:manage', 'proxy:forward', 'proxy:mutate', 'proxy:mirror', 'proxy:raw', 'tests:read', 'tests:write', 'contracts:read', 'contracts:manage', 'contracts:verify', 'performance:read', 'performance:manage', 'performance:load', 'http-client:read', 'http-client:write', 'http-client:run', 'workspace:read', 'workspace:admin', 'portable:review', 'connectors:read', 'connectors:manage', 'connectors:invoke', 'connectors:http', 'connectors:postgres', 'connectors:kafka', 'connectors:nats', 'connectors:mqtt', 'connectors:amqp', 'connectors:s3', 'connectors:smtp', 'connectors:slack', 'connectors:pumble', 'connectors:teams', 'connectors:discord', 'publishing:read', 'publishing:admin', 'publishing:send', 'tunnels:read', 'tunnels:admin', 'tunnels:execute', 'tunnels:mirror'];
const READ_ONLY = SCOPES.filter((s) => s.endsWith(':read'));

function WorkspaceTab() {
  const initial = useWorkspace();
  const [ws, saved] = useState(initial);
  const { me, refresh, instance } = useSession();
  const usage = useGet('/workspace/usage');
  const admin = atLeast(ws, 'admin') && !ws.is_demo;
  const instanceAdmin = me?.user.is_instance_admin ?? false;
  const [name, setName] = useState(ws.name);
  const [retention, setRetention] = useState(ws.retention_days);
  const [maxEvents, setMaxEvents] = useState(ws.max_events);
  const [maxStorageMb, setMaxStorageMb] = useState(Math.round(ws.max_storage_bytes / 1024 / 1024));
  const [rate, setRate] = useState(ws.ingest_rate_per_sec);
  const [busy, setBusy] = useState(false);
  const save = async (body: Parameters<typeof call<'patch', '/workspace'>>[2] extends infer I ? (I extends { body?: infer B } ? B : never) : never) => {
    setBusy(true);
    try {
      saved(await call('patch', '/workspace', { baseline: ws, body }));
      await refresh();
      toast('Saved.');
    } catch (err) {
      toastError(err);
    } finally {
      setBusy(false);
    }
  };
  const remove = async () => {
    if (!(await confirm({ title: `Delete workspace ${ws.name}?`, body: 'This permanently deletes every endpoint, event, delivery, destination, mock and test of the workspace. It cannot be undone.', label: 'Delete workspace', danger: true, requireText: ws.name }))) return;
    try {
      await call('delete', '/workspace', { baseline: ws, query: { confirm: ws.name } });
      window.location.assign('/app/inbox');
    } catch (err) {
      toastError(err);
    }
  };
  const u = usage.data;
  return (
    <div className="content">
      <div className="col">
        <h2>General</h2>
        <div className="form-grid">
          <Field label="Workspace name">{(id) => <input id={id} className="input" disabled={!admin} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
          <Field label="Event retention (days)" hint="Older events are deleted with their delivery history. Events with pending deliveries are kept until those finish. Endpoints can set a shorter period.">
            {(id) => <input id={id} className="input" type="number" min={1} max={3650} disabled={!admin} value={retention} onChange={(e) => setRetention(Number(e.target.value))} />}
          </Field>
        </div>
        {admin && (
          <div>
            <button className="btn primary" disabled={busy || (name === ws.name && retention === ws.retention_days)} onClick={() => void save({ name, retention_days: retention })}>
              {busy && <Spinner />} Save
            </button>
          </div>
        )}
      </div>
      <div className="col">
        <h2>Event encryption</h2>
        <p>{ws.encrypt_events?'New event payloads are sealed.':'New event payloads are not sealed.'} Changing this setting does not rewrite existing events. For sealed events, search checks only the path.</p>
        {ws.role==='owner' && !ws.is_demo && <button className="btn" disabled={busy} onClick={()=>void save({encrypt_events:!ws.encrypt_events})}>{ws.encrypt_events?'Stop sealing new events':'Seal new event payloads'}</button>}
      </div><div className="col">
        <h2>Sign-in policy</h2>
        <p>{ws.require_mfa ? 'Members must use an authenticator.' : 'An authenticator is optional.'} This policy does not change API token access.</p>
        {ws.role === 'owner' && <button className="btn" disabled={busy || !me?.user.mfa_enabled || ws.is_demo} onClick={()=>void save({require_mfa:!ws.require_mfa})}>{ws.require_mfa?'Make MFA optional':'Require MFA'}</button>}
      </div><div className="col">
        <h2>Usage and quotas</h2>
        {u && (
          <div className="stats">
            <div className="stat"><div className="label">Events stored</div><div className="value">{num(u.event_count)}</div><div className="foot">of {num(u.max_events)}</div></div>
            <div className="stat"><div className="label">Payload storage</div><div className="value"><small>{bytes(u.storage_bytes)}</small></div><div className="foot">of {bytes(u.max_storage_bytes)}</div></div>
            <div className="stat"><div className="label">Endpoints</div><div className="value">{u.endpoint_count}</div><div className="foot">of {ws.max_endpoints}</div></div>
            <div className="stat"><div className="label">Destinations</div><div className="value">{u.destination_count}</div><div className="foot">of {ws.max_destinations}</div></div>
            <div className="stat"><div className="label">Mocks</div><div className="value">{u.mock_count}</div><div className="foot">of {ws.max_mocks}</div></div>
          </div>
        )}
        <p className="muted">
          When a quota is exhausted, new requests are answered with 507 until events are deleted or expire. Maximum body size is {bytes(ws.max_body_bytes)} (installation limit {bytes(instance.max_body_bytes)}); the ingest rate limit is {ws.ingest_rate_per_sec} requests per second.
          {instanceAdmin ? '' : ' Quotas are set by an instance administrator.'}
        </p>
        {instanceAdmin && !ws.is_demo && (
          <>
            <div className="form-grid">
              <Field label="Maximum events">{(id) => <input id={id} className="input" type="number" min={0} value={maxEvents} onChange={(e) => setMaxEvents(Number(e.target.value))} />}</Field>
              <Field label="Maximum payload storage (MiB)">{(id) => <input id={id} className="input" type="number" min={0} value={maxStorageMb} onChange={(e) => setMaxStorageMb(Number(e.target.value))} />}</Field>
              <Field label="Ingest rate (requests per second)">{(id) => <input id={id} className="input" type="number" min={1} value={rate} onChange={(e) => setRate(Number(e.target.value))} />}</Field>
            </div>
            <div>
              <button className="btn" disabled={busy} onClick={() => void save({ max_events: maxEvents, max_storage_bytes: maxStorageMb * 1024 * 1024, ingest_rate_per_sec: rate })}>
                Save quotas
              </button>
            </div>
          </>
        )}
      </div>
      {admin && (
        <div className="col">
          <h2>Export</h2>
          <p className="muted">Download workspace data as newline-delimited JSON. Event exports contain headers and original bodies, unredacted. Each export is recorded in the audit log.</p>
          <div className="row wrap">
            {[
              ['events', 'Events with bodies'],
              ['deliveries', 'Deliveries'],
              ['audit_log', 'Audit log'],
              ['configuration', 'Configuration (no secrets)'],
              ['portable_credentials', 'Portable credential bindings'],
            ].map(([type, label]) => (
              <a key={type} className="btn" href={`/api/v1/export?type=${type}&workspace_id=${currentWorkspaceId()}`}>
                <Download /> {label}
              </a>
            ))}
          </div>
        </div>
      )}
      {ws.role === 'owner' && !ws.is_demo && (
        <div className="col">
          <h2>Danger zone</h2>
          <div>
            <button className="btn danger" onClick={() => void remove()}>
              <Trash2 /> Delete this workspace
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

function MembersTab() {
  const ws = useWorkspace();
  const { me, instance } = useSession();
  const admin = atLeast(ws, 'admin') && !ws.is_demo;
  const members = useGet('/workspace/members');
  const invitations = useGet('/workspace/invitations', undefined, { enabled: admin && !instance.single_user });
  const invalidate = useInvalidate();
  const [email, setEmail] = useState('');
  const [role, setRole] = useState<'admin' | 'member' | 'viewer'>('member');
  const [link, setLink] = useState('');
  const invite = async () => {
    try {
      const inv = await call('post', '/workspace/invitations', { body: { email, role } });
      setLink(inv.accept_url ?? '');
      setEmail('');
      invalidate('/workspace/invitations');
    } catch (err) {
      toastError(err);
    }
  };
  const setMemberRole = async (userId: string, next: string) => {
    try {
      await call('patch', '/workspace/members/{user_id}', { path: { user_id: userId }, body: { role: next as 'viewer' } });
      invalidate('/workspace/members');
      toast('Role changed.');
    } catch (err) {
      toastError(err);
      invalidate('/workspace/members');
    }
  };
  const removeMember = async (userId: string, label: string) => {
    const self = userId === me?.user.id;
    if (!(await confirm({ title: self ? 'Leave this workspace?' : `Remove ${label}?`, body: self ? 'You lose access to this workspace.' : 'The person loses access immediately and the API tokens they created stop working.', label: self ? 'Leave workspace' : 'Remove member', danger: true }))) return;
    try {
      await call('delete', '/workspace/members/{user_id}', { path: { user_id: userId } });
      if (self) window.location.assign('/app/inbox');
      invalidate('/workspace/members');
    } catch (err) {
      toastError(err);
    }
  };
  return (
    <div className="content">
      <div className="notice">
        <span>
          <strong>Roles.</strong> Owner: everything, including deleting the workspace and managing administrators. Admin: members, tokens, audit log, export, deleting resources. Member: create and change endpoints, routes, destinations, mocks and tests; replay; reveal
          redacted values. Viewer: read only, always redacted.
        </span>
      </div>
      <div className="panel">
        {members.isPending ? (
          <Loading />
        ) : members.isError ? (
          <ErrorState error={members.error} />
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>Member</th>
                <th>Role</th>
                <th>Joined</th>
                <th className="tight"><span className="sr-only">Member actions</span></th>
              </tr>
            </thead>
            <tbody>
              {(members.data ?? []).map((m) => (
                <tr key={m.user_id}>
                  <td>
                    <strong>{m.name || m.email}</strong> {m.user_id === me?.user.id && <span className="badge">you</span>}
                    <div className="muted">{m.email}</div>
                  </td>
                  <td>
                    {admin && m.user_id !== me?.user.id && (ws.role === 'owner' || (m.role !== 'owner' && m.role !== 'admin')) ? (
                      <select className="select" style={{ width: 120 }} aria-label={`Role of ${m.email}`} value={m.role} onChange={(e) => void setMemberRole(m.user_id, e.target.value)}>
                        {ws.role === 'owner' && <option value="owner">owner</option>}
                        {ws.role === 'owner' && <option value="admin">admin</option>}
                        <option value="member">member</option>
                        <option value="viewer">viewer</option>
                      </select>
                    ) : (
                      m.role
                    )}
                  </td>
                  <td className="muted">{ago(m.created_at)}</td>
                  <td className="tight">
                    {admin && me?.user.mfa_enabled && m.user_id !== me.user.id && !ws.is_demo && <button className="btn ghost sm" aria-label={`Reset authenticator for ${m.email}`} onClick={async()=>{if(!await confirm({title:`Reset authenticator for ${m.email}?`,body:'This deletes their recovery codes and signs them out of every session. API tokens are not affected.',label:'Reset authenticator',danger:true})) return;try{await call('post','/workspace/members/{user_id}/reset-mfa',{path:{user_id:m.user_id}});toast('Authenticator reset.')}catch(err){toastError(err)}}}>Reset MFA</button>}
                    {(admin || m.user_id === me?.user.id) && !ws.is_demo && (
                      <button className="btn ghost sm" onClick={() => void removeMember(m.user_id, m.email)}>
                        {m.user_id === me?.user.id ? 'Leave' : 'Remove'}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {instance.single_user ? (
        <div className="notice">This installation runs in single-user mode: there is one account and invitations are disabled. Set WE_SINGLE_USER=false to work with a team.</div>
      ) : (
        admin && (
          <div className="col">
            <h2>Invite</h2>
            <p className="muted">WrongEndpoint does not send email. Create an invitation and share the link; it is valid for 7 days and bound to the email address.</p>
            <div className="row wrap">
              <input className="input" style={{ maxWidth: 280 }} type="email" placeholder="colleague@example.com" aria-label="Email address to invite" value={email} onChange={(e) => setEmail(e.target.value)} />
              <select className="select" style={{ width: 120 }} aria-label="Role" value={role} onChange={(e) => setRole(e.target.value as typeof role)}>
                {ws.role === 'owner' && <option value="admin">admin</option>}
                <option value="member">member</option>
                <option value="viewer">viewer</option>
              </select>
              <button className="btn primary" disabled={!email.includes('@')} onClick={() => void invite()}>
                <Plus /> Create invitation
              </button>
            </div>
            {link && (
              <div className="col gap-4">
                <span>Share this link. It is shown only once:</span>
                <CodeBlock code={link} />
              </div>
            )}
            {(invitations.data ?? []).length > 0 && (
              <div className="panel">
                <table className="table">
                  <tbody>
                    {(invitations.data ?? []).map((i) => (
                      <tr key={i.id}>
                        <td>{i.email}</td>
                        <td>{i.role}</td>
                        <td className="muted">expires {ago(i.expires_at)}</td>
                        <td className="tight">
                          <button
                            className="btn ghost sm"
                            onClick={async () => {
                              try {
                                await call('delete', '/workspace/invitations/{id}', { path: { id: i.id } });
                                invalidate('/workspace/invitations');
                              } catch (err) {
                                toastError(err);
                              }
                            }}
                          >
                            Revoke
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )
      )}
    </div>
  );
}

function TokensTab() {
  const { me } = useSession();
  const tokens = useGet('/tokens');
  const invalidate = useInvalidate();
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState('');
  const [scopes, setScopes] = useState<string[]>(READ_ONLY);
  const [expires, setExpires] = useState('90');
  const [approvalRequired, setApprovalRequired] = useState(false);
  const [secret, setSecret] = useState<APIToken | null>(null);
  const [error, setError] = useState('');
  const create = async () => {
    setError('');
    try {
      const t = await call('post', '/tokens', { body: { name, scopes, approval_required: approvalRequired, expires_in_days: expires ? Number(expires) : undefined } });
      setSecret(t);
      setCreating(false);
      setName('');
      invalidate('/tokens');
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  const revoke = async (t: APIToken) => {
    if (!(await confirm({ title: `Revoke ${t.name}?`, body: 'Applications that use this token lose access immediately.', label: 'Revoke token', danger: true }))) return;
    try {
      await call('delete', '/tokens/{id}', { path: { id: t.id } });
      invalidate('/tokens');
    } catch (err) {
      toastError(err);
    }
  };
  const rotate = async (t: APIToken) => {
    if (!(await confirm({ title: `Rotate ${t.name}?`, body: 'A new secret is issued and the current one stops working immediately.', label: 'Rotate token' }))) return;
    try {
      setSecret(await call('post', '/tokens/{id}/rotate', { path: { id: t.id } }));
      invalidate('/tokens');
    } catch (err) {
      toastError(err);
    }
  };
  const all = scopes.includes('*');
  return (
    <div className="content">
      <div className="row">
        <p className="muted grow">Tokens authenticate the CLI, the SDK, the MCP server and your scripts. A token belongs to this workspace, carries only the scopes you select, and can never do more than your own role allows. Only a SHA-256 digest is stored.</p>
        <button className="btn primary" onClick={() => setCreating(true)}>
          <Plus /> New token
        </button>
      </div>
      {secret && (
        <div className="notice green" role="status">
          <div className="col gap-4 grow">
            <strong>Copy the token now. It is not shown again.</strong>
            <div className="row">
              <code className="grow" style={{ overflowWrap: 'anywhere' }} data-testid="token-secret">
                {secret.secret}
              </code>
              <CopyButton text={secret.secret ?? ''} className="btn" />
            </div>
            <CodeBlock code={`export WRONGENDPOINT_URL=${window.location.origin}\nexport WRONGENDPOINT_TOKEN=${secret.secret}\nwrongendpoint whoami`} />
            <div>
              <button className="btn sm" onClick={() => setSecret(null)}>
                Done
              </button>
            </div>
          </div>
        </div>
      )}
      <div className="panel">
        {tokens.isPending ? (
          <Loading />
        ) : (tokens.data ?? []).length === 0 ? (
          <Empty icon={<KeyRound />} title="No API tokens">
            Create a token to use the CLI, SDK or MCP server.
          </Empty>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Token</th>
                <th>Scopes</th>
                <th>Last used</th>
                <th>Expires</th>
                <th className="tight"><span className="sr-only">Token actions</span></th>
              </tr>
            </thead>
            <tbody>
              {(tokens.data ?? []).map((t) => (
                <tr key={t.id}>
                  <td>
                    <strong>{t.name}</strong>
                    {t.approval_required && <div className="muted">Approval required</div>}
                  </td>
                  <td className="mono muted">{t.prefix}…</td>
                  <td className="muted truncate" style={{ maxWidth: 260 }} title={(t.scopes ?? []).join(', ')}>
                    {(t.scopes ?? []).includes('*') ? 'all scopes' : `${(t.scopes ?? []).length} scopes`}
                  </td>
                  <td className="muted">{t.last_used_at ? ago(t.last_used_at) : 'never'}</td>
                  <td className="muted">{t.expires_at ? dateTime(t.expires_at) : 'never'}</td>
                  <td className="tight">
                    {t.user_id === me?.user.id && (
                      <button className="btn ghost sm" aria-label={`Rotate ${t.name}`} onClick={() => void rotate(t)}>
                        Rotate
                      </button>
                    )}
                    <button className="btn ghost sm" aria-label={`Revoke ${t.name}`} onClick={() => void revoke(t)}>
                      Revoke
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {creating && (
        <Dialog
          title="New API token"
          onClose={() => setCreating(false)}
          footer={
            <>
              <button className="btn" onClick={() => setCreating(false)}>
                Cancel
              </button>
              <button className="btn primary" disabled={!name.trim() || scopes.length === 0} onClick={() => void create()}>
                Create token
              </button>
            </>
          }
        >
          <Field label="Name" hint="Where the token is used: CI, laptop, MCP.">
            {(id) => <input id={id} className="input" autoFocus value={name} maxLength={100} onChange={(e) => setName(e.target.value)} />}
          </Field>
          <label className="check">
            <input type="checkbox" checked={approvalRequired} onChange={(e) => setApprovalRequired(e.target.checked)} />
            Require independent approval for writes
          </label>
          <Field label="Expires after (days)" hint="Leave empty for a token that does not expire.">
            {(id) => <input id={id} className="input" type="number" min={1} max={3650} value={expires} onChange={(e) => setExpires(e.target.value)} />}
          </Field>
          <div className="field">
            <span className="label">Scopes</span>
            <div className="row wrap">
              <button type="button" className="chip" aria-pressed={!all && scopes.length === READ_ONLY.length && READ_ONLY.every((s) => scopes.includes(s))} onClick={() => setScopes(READ_ONLY)}>
                Read only
              </button>
              <button type="button" className="chip" aria-pressed={all} onClick={() => setScopes(['*'])}>
                Everything my role allows
              </button>
            </div>
            {!all && (
              <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(170px, 1fr))', gap: 4, marginTop: 6 }}>
                {SCOPES.map((s) => (
                  <label className="check mono" key={s}>
                    <input type="checkbox" checked={scopes.includes(s)} onChange={(e) => setScopes(e.target.checked ? [...scopes, s] : scopes.filter((x) => x !== s))} /> {s}
                  </label>
                ))}
              </div>
            )}
            <span className="hint faint">events:reveal allows reading original, unredacted payloads (needed for local forwarding with the CLI).</span>
          </div>
          {error && (
            <div className="notice red" role="alert">
              {error}
            </div>
          )}
        </Dialog>
      )}
    </div>
  );
}

function InstallationAudit() {
  const [cursors, setCursors] = useState<string[]>([]);
  const q = useGet('/admin/installation-audit', { query: { limit: 25, cursor: cursors.at(-1) } });
  if (q.isPending) return <Loading />;
  if (q.isError) return <ErrorState error={q.error} />;
  const next = q.data.next_cursor;
  return (
    <section aria-label="Installation deletion history">
      <h3>Workspace deletions</h3>
      {q.data.items?.length ? (
        <ul>
          {q.data.items.map((entry) => (
            <li key={entry.id}>
              {dateTime(entry.created_at)} · Workspace {entry.workspace_id} · {entry.actor_id ? `User ${entry.actor_id}` : 'Installation maintenance'} · Request {entry.request_id}
            </li>
          ))}
        </ul>
      ) : <p>No workspace deletions recorded.</p>}
      {(cursors.length > 0 || next) && (
        <div className="row">
          <button className="btn" disabled={!cursors.length} onClick={() => setCursors(cursors.slice(0, -1))}>Newer deletions</button>
          <button className="btn" disabled={!next} onClick={() => next && setCursors([...cursors, next])}>Older deletions</button>
        </div>
      )}
    </section>
  );
}

function AuditTab() {
  const [action, setAction] = useState('');
  const [cursors, setCursors] = useState<string[]>([]);
  const q = useGet('/audit-log', { query: { limit: 50, action: action || undefined, cursor: cursors[cursors.length - 1] } });
  return (
    <div className="content wide">
      <div className="row">
        <p className="muted grow">Administrative history of the workspace: who changed what, from where. Entries are kept for one year.</p>
        <select className="select" style={{ width: 200 }} aria-label="Filter by action" value={action} onChange={(e) => { setAction(e.target.value); setCursors([]); }}>
          <option value="">All actions</option>
          {['endpoint.', 'destination.', 'route.', 'replay.', 'delivery.', 'event.', 'mock.', 'token.', 'member.', 'invitation.', 'workspace.', 'project.'].map((a) => (
            <option key={a} value={a}>
              {a.slice(0, -1)}
            </option>
          ))}
        </select>
      </div>
      <div className="panel">
        {q.isPending ? (
          <Loading />
        ) : q.isError ? (
          <ErrorState error={q.error} />
        ) : (q.data.items ?? []).length === 0 ? (
          <Empty title="No entries" />
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>When</th>
                <th>Actor</th>
                <th>Action</th>
                <th>Target</th>
                <th>Detail</th>
                <th>Address</th>
              </tr>
            </thead>
            <tbody>
              {(q.data.items ?? []).map((e) => (
                <tr key={e.id}>
                  <td className="tight muted" title={e.request_id}>
                    {dateTime(e.created_at)}
                  </td>
                  <td>
                    {e.actor_label} {e.actor_type === 'token' && <span className="badge outline">token</span>}
                  </td>
                  <td className="mono">{e.action}</td>
                  <td className="mono muted">{e.target_id ? `${e.target_type} ${e.target_id.slice(-8)}` : e.target_type}</td>
                  <td className="mono muted truncate" style={{ maxWidth: 280 }} title={JSON.stringify(e.detail)}>
                    {Object.keys(e.detail ?? {}).length ? JSON.stringify(e.detail) : ''}
                  </td>
                  <td className="mono muted">{e.ip}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      <div className="row">
        <button className="btn" disabled={cursors.length === 0} onClick={() => setCursors(cursors.slice(0, -1))}>
          Newer
        </button>
        <button className="btn" disabled={!q.data?.has_more} onClick={() => q.data?.next_cursor && setCursors([...cursors, q.data.next_cursor])}>
          Older
        </button>
      </div>
    </div>
  );
}

function ProjectsTab() {
  const ws = useWorkspace();
  const canWrite = atLeast(ws, 'member');
  const q = useGet('/projects');
  const invalidate = useInvalidate();
  const [name, setName] = useState('');
  return (
    <div className="content">
      <p className="muted">Projects group endpoints, destinations, mocks and tests of the workspace, for example per product or environment. Deleting a project keeps its resources and unassigns them.</p>
      {canWrite && (
        <form
          className="row"
          onSubmit={async (e) => {
            e.preventDefault();
            try {
              await call('post', '/projects', { body: { name } });
              setName('');
              invalidate('/projects');
            } catch (err) {
              toastError(err);
            }
          }}
        >
          <input className="input" style={{ maxWidth: 280 }} placeholder="Project name" aria-label="Project name" value={name} onChange={(e) => setName(e.target.value)} />
          <button className="btn primary" disabled={!name.trim()}>
            <Plus /> Add project
          </button>
        </form>
      )}
      <div className="panel">
        {(q.data ?? []).length === 0 ? (
          <Empty title="No projects">Projects are optional.</Empty>
        ) : (
          <table className="table">
            <tbody>
              {(q.data ?? []).map((p) => (
                <tr key={p.id}>
                  <td>
                    <strong>{p.name}</strong>
                  </td>
                  <td className="muted">created {ago(p.created_at)}</td>
                  <td className="tight">
                    {canWrite && (
                      <button
                        className="btn ghost icon sm"
                        aria-label={`Delete project ${p.name}`}
                        onClick={async () => {
                          if (!(await confirm({ title: `Delete project ${p.name}?`, body: 'Its resources are kept and become unassigned.', label: 'Delete project', danger: true }))) return;
                          try {
                            await call('delete', '/projects/{id}', { baseline: p, path: { id: p.id } });
                            invalidate('/projects');
                          } catch (err) {
                            toastError(err);
                          }
                        }}
                      >
                        <Trash2 />
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </div>
  );
}

function AccountTab() {
  const { me, refresh, signOut } = useSession();
  const sessions = useGet('/auth/sessions');
  const invalidate = useInvalidate();
  const [name, setName] = useState(me?.user.name ?? '');
  const [current, setCurrent] = useState('');
  const [next, setNext] = useState('');
  const demo = me?.user.is_demo ?? false;
  const update = async (body: { name?: string; current_password?: string; new_password?: string }, message: string) => {
    try {
      await call('patch', '/auth/me', { body });
      await refresh();
      setCurrent('');
      setNext('');
      toast(message);
      invalidate('/auth/sessions');
    } catch (err) {
      toastError(err);
    }
  };
  return (
    <div className="content">
      <div className="col">
        <h2>Profile</h2>
        {!demo && <Link className="link" to="/account/security">Authenticator security</Link>}
        {me?.user.is_instance_admin && <InstallationAudit />}
        {me?.user.is_instance_admin && <Link className="link" to="/account/reset-links">Password reset links</Link>}
        <div className="form-grid">
          <Field label="Email">{(id) => <input id={id} className="input" readOnly value={me?.user.email ?? ''} />}</Field>
          <Field label="Name">{(id) => <input id={id} className="input" disabled={demo} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        </div>
        <div>
          <button className="btn" disabled={demo || name === me?.user.name} onClick={() => void update({ name }, 'Profile saved.')}>
            Save
          </button>
        </div>
      </div>
      {!demo && (
        <form
          className="col"
          onSubmit={(e) => {
            e.preventDefault();
            void update({ current_password: current, new_password: next }, 'Password changed. Other sessions were signed out.');
          }}
        >
          <h2>Password</h2>
          <div className="form-grid">
            <Field label="Current password">{(id) => <input id={id} className="input" type="password" autoComplete="current-password" value={current} onChange={(e) => setCurrent(e.target.value)} />}</Field>
            <Field label="New password" hint="At least 10 characters. Changing it signs out your other sessions.">
              {(id) => <input id={id} className="input" type="password" autoComplete="new-password" minLength={10} value={next} onChange={(e) => setNext(e.target.value)} />}
            </Field>
          </div>
          <div>
            <button className="btn" disabled={!current || next.length < 10}>
              Change password
            </button>
          </div>
        </form>
      )}
      <div className="col">
        <h2>Sessions</h2>
        <div className="panel">
          <table className="table">
            <tbody>
              {(sessions.data ?? []).map((s) => (
                <tr key={s.id}>
                  <td>
                    <span className="truncate" style={{ display: 'block', maxWidth: 420 }}>
                      {s.user_agent || 'Unknown client'}
                    </span>
                    <span className="muted mono">{s.ip}</span>
                  </td>
                  <td className="muted">active {ago(s.last_seen_at)}</td>
                  <td className="tight">
                    {s.current ? (
                      <span className="badge green">this session</span>
                    ) : (
                      <button
                        className="btn ghost sm"
                        onClick={async () => {
                          try {
                            await call('delete', '/auth/sessions/{id}', { path: { id: s.id } });
                            invalidate('/auth/sessions');
                          } catch (err) {
                            toastError(err);
                          }
                        }}
                      >
                        Sign out
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div>
          <button className="btn" onClick={() => void signOut()}>
            Sign out
          </button>
        </div>
      </div>
    </div>
  );
}

export default function Settings() {
  const { section = 'workspace' } = useParams('/app/settings/:section?');
  const ws = useWorkspace();
  const admin = atLeast(ws, 'admin');
  const tabs = settingsTabs.filter(tab => !('minRole' in tab) || atLeast(ws, tab.minRole));
  return (
    <div className="page">
      <header className="page-head">
        <div className="col grow" style={{ gap: 0 }}>
          <h1>Settings</h1>
          <span className="sub">
            {ws.name} · your role: {ws.role}
          </span>
        </div>
      </header>
      <Tabs label="Settings sections" value={section} onChange={(t) => navigate(`/app/settings/${t}`)} tabs={tabs} />
      <div className="page-body" role="tabpanel">
        {section === 'workspace' && <WorkspaceTab key={ws.id} />}
        {section === 'members' && <MembersTab />}
        {section === 'tokens' && <TokensTab />}
        {section === 'projects' && <ProjectsTab />}
        {section === 'audit' && admin && <AuditTab />}
        {section === 'alerts' && admin && <AlertsTab />}
        {section === 'environments' && admin && <EnvironmentsTab key={ws.id} />}
        {section === 'configuration' && admin && !ws.is_demo && <ConfigurationSettings key={ws.id} />}
        {section === 'secrets' && admin && <SecretsTab key={ws.id} />}
        {section === 'account' && <AccountTab />}
      </div>
    </div>
  );
}
