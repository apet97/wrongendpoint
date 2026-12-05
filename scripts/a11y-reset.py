"""Walk reset screens on a disposable loopback installation. Never retain the reset link."""
import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
from urllib.request import Request, urlopen


def walk(port,out):
    base=f'http://localhost:{port}'; rows=[]
    with tempfile.TemporaryDirectory() as tmp:
        config=Path(tmp)/'browser.json';config.write_text('{}')
        for width in (390,1440):
            for theme in ('light','dark'):
                email='reset-'+secrets.token_hex(6)+'@example.invalid';password=secrets.token_urlsafe(24)
                payload=json.dumps(dict(email=email,password=password,name='Walk fixture')).encode()
                with urlopen(Request(base+'/api/v1/auth/register',payload,{'Content-Type':'application/json'})) as response:
                    if response.status!=200:raise RuntimeError('open registration required')
                prefix=['agent-browser','--config',str(config),'--session','we-reset-'+secrets.token_hex(6)]
                def ab(*args):
                    p=subprocess.run(prefix+list(args),capture_output=True,text=True,timeout=45)
                    if p.returncode and args[0]!='a11y':raise RuntimeError('agent-browser failed: '+args[0])
                    return p.stdout.strip()
                def js(expr):return json.loads(ab('eval',expr,'--json'))['data'].get('result')
                def wait(expr):ab('wait','--fn',expr)
                def check(name):
                    refs=json.loads(ab('snapshot','--json'))['data']['refs'].values();controls=[r for r in refs if r['role'] in ('button','link','textbox','checkbox')];axe=json.loads(ab('a11y','--json'))['data'];row=dict(state=name,width=width,theme=theme,controls=len(controls),unnamed=sum(not r.get('name') for r in controls),violations=[v['id'] for v in axe['violations']]);rows.append(row)
                    if row['unnamed'] or row['violations']:raise RuntimeError(str(row))
                try:
                    ab('open',base+'/login');ab('set','viewport',str(width),'860');js('localStorage.setItem("we.theme",'+json.dumps(theme)+')');cred=json.dumps(dict(email='owner@example.com',password=os.environ['WE_WALK_OWNER_PASSWORD']))
                    if js("fetch('/api/v1/auth/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify("+cred+")}).then(r=>r.status)")!=200:raise RuntimeError('fixture sign-in failed')
                    ab('open',base+'/account/reset-links');wait("document.body.innerText.includes('Create reset link')");check('history')
                    ab('find','label','Account email','fill',email);ab('find','role','button','click','--name','Create reset link');wait("!!document.querySelector('input[readonly]')");check('issued');link=js("document.querySelector('input[readonly]').value");js("fetch('/api/v1/auth/logout',{method:'POST'}).then(r=>r.status)")
                    for attempt in (1,2):
                        ab('open',link);wait("!!document.querySelector('[autocomplete=new-password]') && location.hash===''");
                        if attempt==1:check('redeem')
                        for label in ('New password','Confirm new password'):ab('find','label',label,'fill',password,'--exact')
                        ab('find','role','button','click','--name','Set new password');wait("!!document.querySelector('main [role="+('status' if attempt==1 else 'alert')+"]')?.textContent.trim()");check('used' if attempt==1 else 'reused')
                    ab('open',base+'/reset-password');wait("document.querySelector('main [role=alert]')?.textContent.includes('complete link')");check('missing')
                finally:ab('close')
    out.write_text(json.dumps(rows,indent=2)+'\n');print(f'{len(rows)} states; no reset links retained')


if __name__=='__main__':
    p=argparse.ArgumentParser(description=__doc__);p.add_argument('--port',type=int,required=True);p.add_argument('--out',type=Path,required=True);a=p.parse_args();walk(a.port,a.out)
