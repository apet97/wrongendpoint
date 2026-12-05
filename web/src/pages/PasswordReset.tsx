import { useEffect, useState, type FormEvent } from 'react';
import { call, errorMessage, useGet, useInvalidate } from '../api';
import { Field } from '../components/ui';
import { Link } from '../router';
import { useSession } from '../session';

export function ResetPassword() {
  const [token, setToken] = useState(() => location.hash.slice(1));
  const [password, setPassword] = useState(''), [again, setAgain] = useState('');
  const [done, setDone] = useState(false), [busy, setBusy] = useState(false), [error, setError] = useState('');
  const { refresh } = useSession();
  useEffect(() => {
    const takeFragment = () => {
      if (!location.hash) return;
      setToken(location.hash.slice(1)); setDone(false); setPassword(''); setAgain(''); setError('');
      history.replaceState(null, '', '/reset-password');
    };
    takeFragment(); window.addEventListener('hashchange',takeFragment);
    return ()=>window.removeEventListener('hashchange',takeFragment);
  }, []);
  const save = async (e: FormEvent) => {
    e.preventDefault();setError('');
    if (again !== password) {setError('The passwords do not match.');return;}
    setBusy(true);
    try {await call('post','/auth/reset-password',{body:{token,password}});setToken('');setPassword('');setAgain('');setDone(true);await refresh();}
    catch(err){setError(errorMessage(err));}finally{setBusy(false);}
  };
  return <main className="center"><div className="card col gap-12"><h1>Reset password</h1>
    {done ? <><p role="status">Your password has changed. Old sessions and API tokens were revoked.</p><Link to="/login" className="btn primary">Sign in</Link></> : !token ? <p role="alert">Open the complete link from the instance administrator.</p> : <form className="col gap-12" onSubmit={save}>
      <Field label="New password" hint="Use at least ten characters.">{id=><input id={id} className="input" type="password" minLength={10} autoComplete="new-password" required value={password} onChange={e=>setPassword(e.target.value)}/>}</Field>
      <Field label="Confirm new password">{id=><input id={id} className="input" type="password" autoComplete="new-password" required value={again} onChange={e=>setAgain(e.target.value)}/>}</Field>
      {error && <p role="alert" className="notice red">{error}</p>}<button className="btn primary" disabled={busy}>Set new password</button>
    </form>}
  </div></main>;
}

export function ResetLinks(){
  const {me}=useSession();const admin=!!me?.user.is_instance_admin;
  const history=useGet('/admin/password-reset-links',undefined,{enabled:admin}),invalidate=useInvalidate();
  const [email,setEmail]=useState(''),[link,setLink]=useState(''),[error,setError]=useState(''),[busy,setBusy]=useState(false);
  const issue=async(e:FormEvent)=>{e.preventDefault();setLink('');setError('');setBusy(true);try{const created=await call('post','/admin/password-reset-links',{body:{email}});setLink(created.url);invalidate('/admin/password-reset-links');}catch(err){setError(errorMessage(err))}finally{setBusy(false)}};
  return <main className="center"><div className="card col gap-12"><h1>Password reset links</h1>{admin ? <><p>Verify the person's identity first. Send the link privately. It expires in one hour and can be used once.</p><form className="col gap-12" onSubmit={issue}>
    <Field label="Account email">{id=><input className="input" id={id} type="email" required value={email} onChange={e=>setEmail(e.target.value)}/>}</Field>
    <button className="btn primary" disabled={busy}>Create reset link</button></form>
    {error && <p role="alert">{error}</p>}{link && <><p role="status">A new one-time link is ready. Older links for this account no longer work.</p><Field label="One-time reset link">{id=><input id={id} className="input" value={link} readOnly/>}</Field></>}
    <h2>Recent reset activity</h2>{history.isError ? <p role="alert">{errorMessage(history.error)}</p> : <ul>{(history.data??[]).map(entry=><li key={entry.id}>{entry.created_at}: {entry.user_id} — {entry.used_at?'used':entry.revoked_at?'replaced':Date.parse(entry.expires_at)<Date.now()?'expired':'issued'}</li>)}</ul>}</> : <p role="alert">Only the instance administrator can manage reset links.</p>}
    <Link to="/app/settings/account" className="link">Return to account settings</Link></div></main>;
}
