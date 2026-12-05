"""Inspect the encryption switch and search hint on a new loopback instance."""
import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile


def walk(port, output):
    base = f'http://localhost:{port}'
    account = dict(email='owner@example.invalid', password=secrets.token_urlsafe(28))
    results = []
    with tempfile.TemporaryDirectory() as tmp:
        config = Path(tmp) / 'browser.json'
        config.write_text('{}')
        for width in (390, 1440):
            for theme in ('light', 'dark'):
                prefix = ['agent-browser', '--config', str(config), '--session', 'we-seal-'+secrets.token_hex(5)]
                def ab(*args):
                    p = subprocess.run(prefix+list(args), capture_output=True, text=True, timeout=45)
                    if p.returncode and args[0] != 'a11y':
                        raise RuntimeError('agent-browser failed: '+args[0])
                    return p.stdout
                def js(script):
                    return json.loads(ab('eval', script, '--json'))['data'].get('result')
                def post(path, body, ws=''):
                    return js('fetch('+json.dumps('/api/v1'+path)+',{method:"POST",headers:'+json.dumps({'Content-Type':'application/json','X-WrongEndpoint-Workspace':ws})+',body:JSON.stringify('+json.dumps(body)+')}).then(async r=>({status:r.status, data:await r.json()}))')
                def check(state, text):
                    ab('wait','--fn','document.body.innerText.includes('+json.dumps(text)+')')
                    refs = json.loads(ab('snapshot','--json'))['data']['refs'].values()
                    controls = [r for r in refs if r['role'] in ('button','link','textbox','checkbox')]
                    violations = json.loads(ab('a11y','--json'))['data']['violations']
                    row = dict(state=state,width=width,theme=theme,controls=len(controls),unnamed=sum(not r.get('name') for r in controls),violations=[v['id'] for v in violations])
                    if row['unnamed'] or violations:
                        raise RuntimeError(str(row))
                    results.append(row)
                try:
                    ab('open',base+'/login'); ab('set','viewport',str(width),'860')
                    js('localStorage.setItem("we.theme",'+json.dumps(theme)+')')
                    if not results:
                        response = post('/auth/setup',dict(account,name='Walk owner',setup_token=os.environ['WE_SETUP_TOKEN']))
                        if response['status'] not in (200,201): raise RuntimeError('fresh fixture required')
                        ws=response['data']['workspaces'][0]['id']
                        ep=post('/endpoints',{'name':'Walk inbox'},ws)
                        if ep['status'] != 201: raise RuntimeError('fixture endpoint failed')
                        inbox=base+'/app/inbox/'+ep['data']['id']
                    elif post('/auth/login',account)['status'] != 200: raise RuntimeError('fixture login failed')
                    ab('open',base+'/app/settings/workspace'); check('off','Seal new event payloads')
                    ab('find','role','button','click','--name','Seal new event payloads');check('on','Stop sealing new events')
                    ab('open',inbox);check('search','For sealed events, search checks only the path.')
                    ab('open',base+'/app/settings/workspace');ab('wait','--fn',"document.body.innerText.includes('Stop sealing new events')");ab('find','role','button','click','--name','Stop sealing new events');check('disabled','Seal new event payloads')
                finally:
                    ab('close')
    output.write_text(json.dumps(results,indent=2)+'\n'); print(f'{len(results)} states')


if __name__ == '__main__':
    parser=argparse.ArgumentParser(description=__doc__);parser.add_argument('--port',required=True,type=int);parser.add_argument('--out',required=True,type=Path);args=parser.parse_args();walk(args.port,args.out)
