"""Walk feature controls on a disposable loopback instance. Keep only counts and rule IDs."""
import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import threading
from urllib.request import Request, urlopen


class Browser:
    def __init__(self, config):
        self.prefix = ['agent-browser','--config',str(config),'--session','we-feature-'+secrets.token_hex(6)]

    def call(self, *args):
        p = subprocess.run(self.prefix+list(args), capture_output=True,text=True,timeout=45)
        if p.returncode and args[0]!='a11y': raise RuntimeError('browser operation failed: '+args[0])
        return p.stdout

    def js(self, expr):
        return json.loads(self.call('eval',expr,'--json'))['data'].get('result')

    def post(self, path, body, ws=''):
        headers = {'Content-Type':'application/json','X-WrongEndpoint-Workspace':ws}
        result = self.js('fetch('+json.dumps('/api/v1'+path)+',{method:"POST",headers:'+json.dumps(headers)+',body:JSON.stringify('+json.dumps(body)+')}).then(async r=>({ok:r.ok,data:await r.json()}))')
        if not result['ok']: raise RuntimeError('fixture operation failed: '+path)
        return result['data']

    def wait(self, text):
        self.call('wait','--fn','document.body.innerText.includes('+json.dumps(text)+')')

    def record(self, name, width, theme):
        refs = json.loads(self.call('snapshot','--json'))['data']['refs'].values()
        controls = [r for r in refs if r['role'] in ('button','link','textbox','checkbox','spinbutton','combobox')]
        issues = json.loads(self.call('a11y','--json'))['data']['violations']
        row = dict(state=name,width=width,theme=theme,controls=len(controls),unnamed=sum(not r.get('name') for r in controls),violations=[v['id'] for v in issues])
        if issues or row['unnamed']: raise RuntimeError(str(row))
        return row


class Failure(BaseHTTPRequestHandler):
    def do_POST(self):
        self.send_response(204 if self.path=='/ok' else 503); self.send_header('Content-Length','0'); self.end_headers()

    def log_message(self,*args): pass


def breaker(b,base,ws,width,theme,sink):
    rows=[]
    def record(name,text):
        b.wait(text); rows.append(b.record(name,width,theme))
    dest=b.post('/destinations',{'name':'Walk breaker','url':sink},ws)
    ep=b.post('/endpoints',{'name':'Walk breaker source'},ws)
    b.post('/routes',{'name':'Walk failures','endpoint_id':ep['id'],'destination_ids':[dest['id']]},ws)
    url=base+'/app/destinations/'+dest['id']
    b.call('open',url); record('disabled','Circuit breaker')
    b.call('find','role','button','click','--name','Edit','--exact'); record('edit','Circuit failure threshold')
    b.call('find','label','Circuit failure threshold','fill','1');record('configure','Circuit cooldown (seconds)')
    b.call('find','role','button','click','--name','Save','--exact');record('closed','closed · 1 failure')
    with urlopen(Request(ep['url'],data=b'fixture'),timeout=5) as r:
        if r.status!=200:raise RuntimeError('fixture capture failed')
    path='/api/v1/destinations/'+dest['id'];check='fetch('+json.dumps(path)+',{headers:'+json.dumps({'X-WrongEndpoint-Workspace':ws})+'}).then(r=>r.json()).then(d=>d.health.circuit_state==="open")'
    b.call('wait','--fn',check); b.call('open',url);record('open','open · 1 failure')
    return rows


def alerts(b,base,ws,width,theme,sink):
    rows=[]
    def record(name,text):
        b.wait(text);rows.append(b.record(name,width,theme))
    subject=b.post('/destinations',{'name':'Walk alert subject','url':sink+'/broken'},ws)
    target=b.post('/destinations',{'name':'Walk alert target','url':sink+'/ok'},ws)
    ep=b.post('/endpoints',{'name':'Walk source'},ws)
    b.post('/routes',{'name':'Walk source route','endpoint_id':ep['id'],'destination_ids':[subject['id']]},ws)
    with urlopen(Request(ep['url'],data=b'fixture'),timeout=5) as r:
        if r.status!=200:raise RuntimeError('fixture capture failed')
    b.call('wait','--fn','fetch('+json.dumps('/api/v1/destinations/'+subject['id'])+',{headers:'+json.dumps({'X-WrongEndpoint-Workspace':ws})+'}).then(r=>r.json()).then(d=>d.health.consecutive_failures>0)')
    b.call('open',base+'/app/settings/alerts');record('list','Firing history')
    b.call('find','role','button','click','--name','New alert rule');record('new','Rule name')
    b.call('find','label','Rule name','fill','Walk notification');b.call('find','label','Monitored destination ID','fill',subject['id']);b.call('find','label','Notification destination ID','fill',target['id']);b.call('find','role','button','click','--name','Save rule');record('saved','Walk notification');record('history',' · sent')
    b.call('find','role','button','click','--name','Edit Walk notification');record('edit','Edit alert rule');b.call('find','role','button','click','--name','Cancel')
    b.call('find','role','button','click','--name','Delete Walk notification');record('confirm','Delete rule');b.call('find','role','button','click','--name','Delete rule','--exact');b.call('wait','--fn',"!document.querySelector('[role=dialog]') && !document.querySelector('[aria-label=\"Edit Walk notification\"]')");record('deleted','Firing history');return rows


def providers(b,base,ws,width,theme,sink):
    ep=b.post('/endpoints',{'name':'Walk providers'},ws)
    b.call('open',base+'/app/inbox/'+ep['id']+'/settings?tab=verification')
    b.call('wait','--fn',"!!document.querySelector('select option[value=paddle]')?.parentElement.offsetParent")
    rows=[]
    for value,text in [('slack','v0, timestamp'),('twilio','exact public URL'),('paddle','5 seconds'),('square','notification URL'),('discord','hex public key'),('sendgrid','base64 PKIX')]:
        selector=b.js("Array.from(document.querySelectorAll('label')).find(l=>l.textContent.trim()==='Provider')?.htmlFor")
        if not selector: raise RuntimeError('provider selector not found')
        b.call('select','[id='+json.dumps(selector)+']',value);b.wait(text);rows.append(b.record(value,width,theme))
    return rows


def allowlist(b,base,ws,width,theme,sink):
    ep=b.post('/endpoints',{'name':'Walk sender ranges'},ws);rows=[]
    b.call('open',base+'/app/inbox/'+ep['id']+'/settings?tab=limits');b.wait('Allowed sender CIDRs');rows.append(b.record('unrestricted',width,theme))
    for value,state,status in [('192.0.2.0/24','restricted',403),('','cleared',200)]:
        if value:
            b.call('find','label','Allowed sender CIDRs','fill',value)
        else:
            b.call('find','label','Allowed sender CIDRs','click');b.call('press','Home');b.call('press','Shift+End');b.call('press','Backspace')
        b.call('wait','--fn',"[...document.querySelectorAll('button')].some(el=>el.textContent.trim()==='Save changes'&&!el.disabled)");rows.append(b.record(state+'-draft',width,theme))
        b.call('find','role','button','click','--name','Save changes','--exact');b.call('wait','--fn',"[...document.querySelectorAll('button')].some(el=>el.textContent.trim()==='Save changes'&&el.disabled) && !document.body.innerText.includes('Unsaved changes')")
        policy='fetch('+json.dumps('/api/v1/endpoints/'+ep['id'])+',{headers:'+json.dumps({'X-WrongEndpoint-Workspace':ws})+'}).then(r=>r.json()).then(ep=>JSON.stringify(ep.ip_allowlist)===JSON.stringify('+json.dumps([value] if value else [])+'))'
        b.call('wait','--fn',policy)
        actual=b.js('fetch('+json.dumps(ep['url'])+',{method:"POST",body:"walk",credentials:"omit"}).then(r=>r.status)')
        if actual!=status:raise RuntimeError(f'{state}: expected {status}, got {actual}')
        rows.append(b.record(state,width,theme))
    return rows


def walk(port,output,feature):
    base=f'http://localhost:{port}';rows=[];account=dict(email='owner@example.invalid',password=secrets.token_urlsafe(28))
    with ThreadingHTTPServer(('127.0.0.1',0),Failure) as sink, tempfile.TemporaryDirectory() as tmp:
        t=threading.Thread(target=sink.serve_forever,daemon=True);t.start();config=Path(tmp)/'config.json';config.write_text('{}')
        try:
            for width in (390,1440):
                for theme in ('light','dark'):
                    b=Browser(config)
                    try:
                        b.call('open',base+'/login');b.call('set','viewport',str(width),'860');b.js('localStorage.setItem("we.theme",'+json.dumps(theme)+')')
                        me=b.post('/auth/login',account) if rows else b.post('/auth/setup',dict(account,name='Walk owner',setup_token=os.environ['WE_SETUP_TOKEN']))
                        rows.extend(feature(b,base,me['workspaces'][0]['id'],width,theme,'http://127.0.0.1:'+str(sink.server_port)))
                    finally:b.call('close')
        finally:sink.shutdown();t.join()
    output.write_text(json.dumps(rows,indent=2)+'\n');print(f'{len(rows)} states')


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__);parser.add_argument('--port',type=int,required=True);parser.add_argument('--out',type=Path,required=True);parser.add_argument('--feature',choices=['breaker','alerts','providers','allowlist'],default='breaker');args=parser.parse_args();walk(args.port,args.out,{'breaker':breaker,'alerts':alerts,'providers':providers,'allowlist':allowlist}[args.feature])
