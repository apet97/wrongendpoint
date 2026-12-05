"""Walk authenticator screens on a disposable, open-registration loopback instance."""
import argparse
import base64
import hashlib
import hmac
import json
from pathlib import Path
import secrets
import struct
import subprocess
import tempfile
import time


def walk(port, out):
    base = f"http://localhost:{port}"
    states = []
    with tempfile.TemporaryDirectory() as temp:
        config = Path(temp) / 'config.json'
        config.write_text('{}')
        for width in (390, 1440):
            for theme in ('light', 'dark'):
                prefix = ['agent-browser', '--config', str(config), '--session', 'we-mfa-' + secrets.token_hex(6)]
                def ab(*args):
                    p = subprocess.run(prefix + list(args), capture_output=True, text=True, timeout=45)
                    if p.returncode and args[0] != 'a11y':
                        raise RuntimeError('agent-browser failed: ' + args[0])
                    return p.stdout.strip()
                def js(expr):
                    return json.loads(ab('eval', expr, '--json'))['data'].get('result')
                def wait(expr):
                    ab('wait', '--fn', expr)
                def click(label):
                    ab('find', 'role', 'button', 'click', '--name', label, '--exact')
                def check(name):
                    tree = json.loads(ab('snapshot', '--json'))['data']
                    controls = [v for v in tree.get('refs', {}).values() if v['role'] in ('button','textbox','link','checkbox','combobox')]
                    a11y = json.loads(ab('a11y','--json'))['data']
                    states.append(dict(state=name,width=width,theme=theme,controls=len(controls),unnamed=sum(not c.get('name') for c in controls),violations=[v['id'] for v in a11y['violations']],heading=js("document.querySelector('h1')?.textContent")))
                    if states[-1]['unnamed'] or states[-1]['violations']:
                        raise RuntimeError('accessibility failure: ' + str(states[-1]))
                try:
                    email, password = 'walk-'+secrets.token_hex(6)+'@example.invalid', secrets.token_urlsafe(24)
                    ab('open',base+'/login')
                    ab('set','viewport',str(width),'860')
                    js('localStorage.setItem("we.theme",'+json.dumps(theme)+')')
                    data = json.dumps(dict(email=email,password=password,name='Walk fixture'))
                    if js("(async()=>{const r=await fetch('/api/v1/auth/register',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify("+data+")});return r.status})()") != 200:
                        raise RuntimeError('use a disposable installation with open registration')
                    ab('open',base+'/account/security');wait("document.querySelector('h1')?.textContent==='Authenticator security'")
                    check('start');click('Set up authenticator');wait("!!document.querySelector('[data-testid=setup-key]')")
                    check('enrollment')
                    key = base64.b32decode(js("document.querySelector('[data-testid=setup-key]').textContent"))
                    mac = hmac.digest(key, struct.pack('>Q',int(time.time())//30), 'sha1');i=mac[-1]&15
                    code = f'{(int.from_bytes(mac[i:i+4],"big") & 0x7fffffff)%1000000:06d}'
                    ab('find','label','Six-digit code','fill',code);click('Confirm authenticator');wait("document.querySelectorAll('ol li').length===10")
                    check('recovery-codes');recovery=js("document.querySelector('ol li code').textContent")
                    click('Sign out');wait("location.pathname==='/login' && !!document.querySelector('[autocomplete=username]')")
                    ab('find','label','Email','fill',email);ab('find','label','Password','fill',password);click('Sign in');wait("!!document.querySelector('[autocomplete=one-time-code]')")
                    check('challenge');ab('find','label','Authenticator or recovery code','fill','invalid');click('Verify and sign in');wait("!!document.querySelector('[role=alert]')");check('invalid-code')
                    ab('find','label','Authenticator or recovery code','fill',recovery);click('Verify and sign in');wait("location.pathname==='/app/inbox'")
                    ab('open',base+'/account/security');wait("document.body.innerText.includes('Your authenticator is enabled.')");check('enabled')
                finally:
                    ab('close')
    out.write_text(json.dumps(states,indent=2)+'\n');print(f'{len(states)} MFA states; no secret values retained')


if __name__ == '__main__':
    parser=argparse.ArgumentParser(description=__doc__);parser.add_argument('--port',type=int,required=True);parser.add_argument('--out',type=Path,required=True);args=parser.parse_args();walk(args.port,args.out)
