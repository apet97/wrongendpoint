"""Inspect local SSO screens on a disposable loopback identity fixture."""
import argparse
import json
from pathlib import Path
import secrets
import subprocess
import tempfile


def walk(port, out):
    base = f'http://localhost:{port}'
    rows = []
    with tempfile.TemporaryDirectory() as tmp:
        config = Path(tmp) / 'browser.json'
        config.write_text('{}')
        for width in (390, 1440):
            for theme in ('light', 'dark'):
                cmd = ['agent-browser', '--config', str(config), '--session', 'we-oidc-'+secrets.token_hex(6)]
                def ab(*args):
                    p = subprocess.run(cmd+list(args), capture_output=True, text=True, timeout=45)
                    if p.returncode and args[0] != 'a11y':
                        raise RuntimeError('agent-browser failed: '+args[0])
                    return p.stdout.strip()
                def check(name):
                    refs = json.loads(ab('snapshot','--json'))['data']['refs'].values()
                    controls = [r for r in refs if r['role'] in ('button','link','textbox','combobox')]
                    axe = json.loads(ab('a11y','--json'))['data']
                    row=dict(state=name, width=width, theme=theme, controls=len(controls),unnamed=sum(not r.get('name') for r in controls),violations=[v['id'] for v in axe['violations']]);rows.append(row)
                    if row['unnamed'] or row['violations']:raise RuntimeError(str(row))
                try:
                    ab('open',base+'/login');ab('set','viewport',str(width),'860');ab('eval','localStorage.setItem("we.theme",'+json.dumps(theme)+')');ab('open',base+'/login');ab('wait','--fn',"document.body.innerText.includes('Continue with single sign-on')");check('login')
                    ab('find','role','button','click','--name','Continue with single sign-on','--exact');ab('wait','--fn',"location.pathname==='/app/inbox' && !!document.querySelector('h1')");check('signed-in')
                    ab('eval',"fetch('/api/v1/auth/logout',{method:'POST'}).then(r=>r.status)")
                    for name,path in [('cancelled','/oidc/callback?error=access_denied'),('invalid-state','/oidc/callback?code=unused&state=unused')]:
                        ab('open',base+path);ab('wait','--fn',"!!document.querySelector('[role=alert]') && location.search===''");check(name)
                finally:
                    ab('close')
    out.write_text(json.dumps(rows,indent=2)+'\n');print(f'{len(rows)} OIDC states; no callback codes or tokens retained')


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__);parser.add_argument('--port',type=int,required=True);parser.add_argument('--out',type=Path,required=True);args=parser.parse_args();walk(args.port,args.out)
