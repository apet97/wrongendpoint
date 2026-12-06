import { useState, type FormEvent } from 'react';
import { call, errorMessage } from '../api';
import { Field } from '../components/ui';
import { Link } from '../router';
import { useSession } from '../session';

export default function MFA({ returnTo }: { returnTo: string }) {
  const { me, refresh, signOut } = useSession();
  const [enrollment, setEnrollment] = useState<{secret: string; qr_png_base64: string}>();
  const [recovery, setRecovery] = useState<string[]>();
  const [code, setCode] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const submit = async (event: FormEvent) => {
    event.preventDefault(); setBusy(true); setError('');
    try {
      if (!enrollment) setEnrollment(await call('post', '/me/mfa/enroll'));
      else {
        const result = await call('post', '/me/mfa/confirm', {body: {code}});
        setRecovery(result.recovery_codes ?? []); setEnrollment(undefined); setCode(''); await refresh();
      }
    } catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  };
  return <main className="center"><div className="card col gap-12"><h1>Authenticator security</h1>
    {recovery ? <><h2 tabIndex={-1} ref={el=>el?.focus()}>Save your recovery codes</h2><p>Keep these ten single-use codes in a safe place. You cannot display them again.</p><ol>{recovery.map((value,i)=><li key={i}><code>{value}</code></li>)}</ol></>
      : me?.user.mfa_enabled ? <p>Your authenticator is enabled.</p>
      : <form className="col gap-12" onSubmit={submit}>
        {enrollment ? <><h2>Connect your authenticator</h2><img width="192" height="192" alt="Scan this QR code with your authenticator app, or enter the setup key below" src={'data:image/png;base64,'+enrollment.qr_png_base64}/><p>Setup key: <code data-testid="setup-key">{enrollment.secret}</code></p>
          <Field label="Six-digit code">{id=><input id={id} className="input" autoFocus required inputMode="numeric" pattern="[0-9]{6}" autoComplete="one-time-code" value={code} onChange={e=>setCode(e.target.value)}/>}</Field></>
          : <p>Use a time-based authenticator app for a second sign-in step. Start within ten minutes of signing in.</p>}
        <button className="btn primary" disabled={busy}>{enrollment?'Confirm authenticator':'Set up authenticator'}</button>
      </form>}
    {error && <p role="alert" className="notice red">{error}</p>}
    <Link className="link" to={returnTo}>Return to workspace</Link><button className="btn" onClick={()=>void signOut()}>Sign out</button>
  </div></main>;
}
