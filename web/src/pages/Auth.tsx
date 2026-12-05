import { useQuery } from '@tanstack/react-query';
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { call, errorMessage, WrongEndpointError } from '../api';
import { Logo } from '../components/Logo';
import { Field, Spinner } from '../components/ui';
import { Link, navigate, useLocation, useParams } from '../router';
import { useSession } from '../session';

function AuthCard({ title, lede, children, footer }: { title: string; lede?: ReactNode; children: ReactNode; footer?: ReactNode }) {
  return (
    <main className="center">
      <div className="col gap-16" style={{ alignItems: 'center', width: '100%' }}>
        <Link to="/" className="brand">
          <Logo size={24} /> WrongEndpoint
        </Link>
        <div className="card">
          <div className="col gap-4">
            <h1>{title}</h1>
            {lede && <p className="muted">{lede}</p>}
          </div>
          {children}
        </div>
        {footer && <div className="muted">{footer}</div>}
      </div>
    </main>
  );
}

function useSubmit(action: () => Promise<unknown>, next: string) {
  const { refresh } = useSession();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError('');
    try {
      if (await action() === false) return;
      await refresh();
      navigate(next, { replace: true });
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, submit };
}

function Submit({ busy, children }: { busy: boolean; children: ReactNode }) {
  return (
    <button className="btn primary" type="submit" disabled={busy} style={{ height: 32 }}>
      {busy && <Spinner />}
      {children}
    </button>
  );
}

function FormError({ error }: { error: string }) {
  return error ? (
    <div className="notice red" role="alert">
      {error}
    </div>
  ) : null;
}

export function safeNext(value: string | null) {
  if (!value || !/^\/(app\/|invite\/|account\/(security|reset-links)$)/.test(value) || value.includes('\\')) return '/app/inbox';
  return value;
}

function FactorChallenge({challenge,next,restart}:{challenge:string;next:string;restart:()=>void}) {
  const [code,setCode] = useState('');
  const {busy,error,submit}=useSubmit(()=>call('post','/auth/mfa/complete',{body:{challenge,code}}),next);
  return <AuthCard title="Verify your sign-in" lede="Use your authenticator app or one unused recovery code."><form className="col gap-12" onSubmit={submit}>
    <Field label="Authenticator or recovery code">{id => <input id={id} className="input" autoComplete="one-time-code" autoFocus required value={code} onChange={e=>setCode(e.target.value)} />}</Field>
    <FormError error={error}/><Submit busy={busy}>Verify and sign in</Submit><button type="button" className="btn" onClick={restart}>Start again</button>
  </form></AuthCard>;
}

export function OIDCCallback(){
  const [next]=useState(()=>safeNext(sessionStorage.getItem('we.oidc.next')));
  const [challenge,setChallenge]=useState(''), [error,setError]=useState('');
  const started=useRef(false);const {refresh}=useSession();
  useEffect(()=>{if(started.current)return;started.current=true;const q=new URLSearchParams(location.search);history.replaceState(null,'','/oidc/callback');sessionStorage.removeItem('we.oidc.next');
    const state=q.get('state'),code=q.get('code');if(!state||!code){setError('The sign-in response is missing or was cancelled. Start again.');return;}
    void call('post','/auth/oidc/complete',{body:{state,code}}).then(async()=>{await refresh();navigate(next,{replace:true})}).catch((e:unknown)=>{if(e instanceof WrongEndpointError && e.code==='mfa_challenge_required' && e.challenge)setChallenge(e.challenge);else setError(errorMessage(e))});
  },[next,refresh]);
  if(challenge)return <FactorChallenge challenge={challenge} next={next} restart={()=>navigate('/login',{replace:true})}/>;
  return <AuthCard title="Single sign-on">{error ? <><FormError error={error}/><Link className="btn" to="/login">Return to sign-in</Link></> : <p role="status">Checking the identity provider response…</p>}</AuthCard>;
}

export function Login() {
  const { instance } = useSession();
  const { query } = useLocation();
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const next = safeNext(query.get('next'));
  const [challenge, setChallenge] = useState('');
  const oidc = useSubmit(async()=>{const {authorization_url:url}=await call('post','/auth/oidc/start');sessionStorage.setItem('we.oidc.next',next);window.location.assign(url);return false},next);
  const { busy, error, submit } = useSubmit(async () => {
    try { return await call('post', '/auth/login', {body: {email, password}}); }
    catch (err) {
      if (!(err instanceof WrongEndpointError) || err.code !== 'mfa_challenge_required' || !err.challenge) throw err;
      setPassword(''); setChallenge(err.challenge); return false;
    }
  }, next);
  const demo = useSubmit(() => call('post', '/auth/demo'), '/app/inbox');
  if (challenge) return <FactorChallenge challenge={challenge} next={next} restart={()=>setChallenge('')}/>;
  return (
    <AuthCard
      title="Sign in"
      footer={
        instance.setup_required ? (
          <span>
            New installation? <Link className="link" to="/setup">Create the first account</Link>
          </span>
        ) : instance.registration === 'open' ? (
          <span>
            No account yet? <Link className="link" to="/register">Create one</Link>
          </span>
        ) : (
          'Accounts are created by invitation.'
        )
      }
    >
      <form className="col gap-12" onSubmit={submit}>
        <Field label="Email">{(id) => <input id={id} className="input" type="email" autoComplete="username" required autoFocus value={email} onChange={(e) => setEmail(e.target.value)} />}</Field>
        <Field label="Password">{(id) => <input id={id} className="input" type="password" autoComplete="current-password" required value={password} onChange={(e) => setPassword(e.target.value)} />}</Field>
        <FormError error={error || demo.error} />
        <Submit busy={busy}>Sign in</Submit>
      </form>
      {instance.oidc_enabled && !instance.setup_required && <form onSubmit={oidc.submit}><FormError error={oidc.error}/><Submit busy={oidc.busy}>Continue with single sign-on</Submit></form>}
      {instance.demo && (
        <form onSubmit={demo.submit} className="col">
          <button className="btn" type="submit" disabled={demo.busy}>
            {demo.busy && <Spinner />}
            Open the demo workspace
          </button>
          <span className="hint faint">Creates a private, temporary workspace with synthetic data.</span>
        </form>
      )}
    </AuthCard>
  );
}

export function Setup() {
  const { instance } = useSession();
  const { query } = useLocation();
  const [form, setForm] = useState({ setup_token: query.get('token') ?? '', email: '', name: '', password: '', workspace_name: '' });
  const set = (k: keyof typeof form) => (e: { target: { value: string } }) => setForm({ ...form, [k]: e.target.value });
  const { busy, error, submit } = useSubmit(() => call('post', '/auth/setup', { body: form }), '/app/inbox');
  if (!instance.setup_required) {
    return (
      <AuthCard title="Already set up" lede="This installation has an account.">
        <Link className="btn primary" to="/login">
          Sign in
        </Link>
      </AuthCard>
    );
  }
  return (
    <AuthCard title="Set up WrongEndpoint" lede="Create the first account. It becomes the owner of the installation.">
      <form className="col gap-12" onSubmit={submit}>
        <Field label="Setup token" hint="WE_SETUP_TOKEN from your .env file, or the token printed in the server log at first start.">
          {(id) => <input id={id} className="input mono" required autoComplete="off" value={form.setup_token} onChange={set('setup_token')} />}
        </Field>
        <Field label="Your name">{(id) => <input id={id} className="input" autoComplete="name" value={form.name} onChange={set('name')} />}</Field>
        <Field label="Email">{(id) => <input id={id} className="input" type="email" required autoComplete="username" value={form.email} onChange={set('email')} />}</Field>
        <Field label="Password" hint="At least 10 characters.">
          {(id) => <input id={id} className="input" type="password" required minLength={10} autoComplete="new-password" value={form.password} onChange={set('password')} />}
        </Field>
        <Field label="Workspace name" hint="For example your team or project. You can change it later.">
          {(id) => <input id={id} className="input" placeholder="Default" value={form.workspace_name} onChange={set('workspace_name')} />}
        </Field>
        <FormError error={error} />
        <Submit busy={busy}>Create account</Submit>
      </form>
    </AuthCard>
  );
}

export function Register() {
  const { token = '' } = useParams('/invite/:token');
  const { me, instance } = useSession();
  const invitation = useQuery({ queryKey: ['invitation', token], queryFn: () => call('get', '/invitations/{token}', { path: { token } }), enabled: token !== '', retry: false });
  const [form, setForm] = useState({ email: '', name: '', password: '' });
  const set = (k: keyof typeof form) => (e: { target: { value: string } }) => setForm({ ...form, [k]: e.target.value });
  const email = invitation.data?.email ?? form.email;
  const register = useSubmit(() => call('post', '/auth/register', { body: { ...form, email, invitation_token: token || undefined } }), '/app/inbox');
  const accept = useSubmit(() => call('post', '/invitations/{token}/accept', { path: { token } }), '/app/inbox');

  if (token && invitation.isPending) return <AuthCard title="Checking the invitation…">{<Spinner />}</AuthCard>;
  if (token && invitation.isError) {
    return (
      <AuthCard title="Invitation not valid" lede="The invitation link is wrong, was revoked, was already used, or has expired. Ask a workspace administrator for a new one.">
        <Link className="btn" to="/login">
          Sign in
        </Link>
      </AuthCard>
    );
  }
  if (!token && instance.registration !== 'open') {
    return (
      <AuthCard title="Registration is closed" lede="Accounts on this installation are created by invitation.">
        <Link className="btn" to="/login">
          Sign in
        </Link>
      </AuthCard>
    );
  }
  if (token && me) {
    return (
      <AuthCard title={`Join ${invitation.data?.workspace_name}`} lede={`You are signed in as ${me.user.email}. The invitation is for ${invitation.data?.email} with the ${invitation.data?.role} role.`}>
        <form className="col gap-12" onSubmit={accept.submit}>
          <FormError error={accept.error} />
          <Submit busy={accept.busy}>Accept invitation</Submit>
        </form>
      </AuthCard>
    );
  }
  return (
    <AuthCard
      title={token ? `Join ${invitation.data?.workspace_name}` : 'Create an account'}
      lede={token ? `You were invited as ${invitation.data?.role}.` : undefined}
      footer={
        <span>
          Already have an account? <Link className="link" to={token ? `/login?next=/invite/${token}` : '/login'}>Sign in</Link>
        </span>
      }
    >
      <form className="col gap-12" onSubmit={register.submit}>
        <Field label="Email">{(id) => <input id={id} className="input" type="email" required readOnly={!!token} autoComplete="username" value={email} onChange={set('email')} />}</Field>
        <Field label="Your name">{(id) => <input id={id} className="input" autoComplete="name" value={form.name} onChange={set('name')} />}</Field>
        <Field label="Password" hint="At least 10 characters.">
          {(id) => <input id={id} className="input" type="password" required minLength={10} autoComplete="new-password" value={form.password} onChange={set('password')} />}
        </Field>
        <FormError error={register.error} />
        <Submit busy={register.busy}>Create account</Submit>
      </form>
    </AuthCard>
  );
}
