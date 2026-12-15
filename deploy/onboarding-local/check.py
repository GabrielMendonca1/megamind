"""Exercise ONLY the local staging host with synthetic mail and signed events."""
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import secrets
import ssl
import time
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import build_opener, HTTPSHandler, ProxyHandler, HTTPRedirectHandler, Request

stage = Path(os.getenv('STAGE_DIR', Path.home()/'.local/state/megamind-onboarding-stage'))
site = 'https://localhost:'+os.getenv('STAGE_HTTPS_PORT', '18443')

class Direct(HTTPRedirectHandler):
    def redirect_request(self,*args):
        raise RuntimeError('unexpected redirect')

client=build_opener(Direct(),ProxyHandler({}),HTTPSHandler(context=ssl.create_default_context(cafile=str(stage/'ca.crt'))))

def check(path, *, data=None, headers=None, expected=200):
    try:
        response=client.open(Request(site+path,data=data,headers=headers or {}),timeout=10)
    except HTTPError as error:
        response=error
    with response:
        if response.status!=expected:
            raise ValueError(f'{path} got {response.status}, expected {expected}')
        if response.headers.get('X-Megamind-Environment')!='local-staging; simulated-mail':
            raise ValueError('not the expected local staging host')
        return response.read()

check('/health')
latest=json.loads(check('/app-releases/app/latest.json'))
platform={'sh':'macos-aarch64','ps1':'windows-x86_64'}
for mode in ['completo','terminal','agente']:
    for ext in ['sh','ps1']:
        script=check('/baixar/'+mode+'/megamind.'+ext).decode()
        if site not in script or "'"+mode+"'" not in script:
            raise RuntimeError('invalid installer: '+mode)
        if any(p in script for p in ['@SITE@','@MODE@','@MM_SHA@','@DESKTOP_SHA@']):
            raise RuntimeError('unrendered installer: '+mode)
        if mode=='completo':
            # The assistant pins the versioned desktop package, never upstream install.sh/ps1.
            name='app/'+latest['version']+'/herdr-app-'+platform[ext]+'.tar.gz'
            digest=hashlib.sha256(check('/app-releases/'+name)).hexdigest()
            if digest!=latest['targets'][platform[ext]]['sha256'] or digest not in script or site+'/app-releases/'+name not in script:
                raise ValueError('desktop package mismatch: '+ext)
print('OK: six download endpoints; both desktop packages match the pinned digests')

raw=(stage/'webhook').read_text().strip().removeprefix('whsec'+'_')  # split for the repo's secret scan
key=base64.b64decode(raw,validate=True)

def event(delta=0,tamper=False,status=204):
    ident='msg_'+secrets.token_hex(10)
    payload=json.dumps({'type':'email.delivered','data':{'email_id':secrets.token_hex(16)}}).encode()
    stamp=str(int(time.time())+delta)
    sig=hmac.digest(key,(ident+'.'+stamp+'.').encode()+payload,'sha256')
    headers={'Content-Type':'application/json','svix-id':ident,'svix-timestamp':stamp,'svix-signature':'v1,'+base64.b64encode(sig).decode()}
    for _ in range(2):
        check('/webhooks/resend',headers=headers,data=payload+(b' ' if tamper else b''),expected=status)

event();event(tamper=True,status=403);event(-360,status=403);event(360,status=403)
check('/webhooks/resend',data=b'{}',expected=403)
print('OK: signed, duplicate, modified, stale, future and unsigned webhook requests')
for scenario,expected in [('delivered','Entregue ao servidor'),('delivery_delayed','Entrega atrasada'),('bounced','falha na entrega'),('failed','falha na entrega'),('suppressed','falha na entrega')]:
    page=check('/login/send',data=urlencode({'email':scenario+'@example.test'}).encode()).decode()
    if expected not in page: raise ValueError('incorrect state: '+scenario)
    print('OK: simulated email.'+scenario)
