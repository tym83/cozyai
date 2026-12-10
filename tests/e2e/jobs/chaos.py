"""Coordinator for a bounded outage on a disposable ComputePlane worker."""
import base64
import json
import os
import ssl
import time
import urllib.error
import urllib.request

cfg = json.loads(os.environ['CONFIG'])


def api(cluster, method, path, body=None):
    settings = cfg[cluster]
    context = ssl.create_default_context(cadata=base64.b64decode(settings['ca']).decode())
    request = urllib.request.Request(settings['url'] + path,
        data=None if body is None else json.dumps(body).encode(), method=method,
        headers={'Authorization': 'Bearer ' + settings['token'],
                 'Content-Type': 'application/merge-patch+json' if method == 'PATCH' else 'application/json'})
    try:
        with urllib.request.urlopen(request, context=context, timeout=20) as response:
            return json.load(response)
    except Exception as error:
        # Do not retain URLs, tokens, request bodies or exception text.
        diagnostic = {'cluster': cluster, 'method': method,
                      'exception': type(error).__name__}
        if isinstance(error, urllib.error.HTTPError):
            diagnostic['status'] = error.code
        with open('/dev/termination-log', 'w') as output:
            json.dump(diagnostic, output)
        raise



namespace = cfg['namespace']
node = api('workload', 'GET', '/api/v1/nodes/' + cfg['node'])
if node['metadata']['uid'] != cfg['nodeUID'] or cfg['pool'] not in cfg['node']:
    raise ValueError('disposable node identity changed')
scale_path = '/apis/apps/v1/namespaces/cozy-ai/deployments/cozyai-meter/scale'
original = api('management', 'GET', scale_path)['spec']['replicas']
if original < 1:
    raise ValueError('meter must be running before chaos')
pod_path = '/api/v1/namespaces/' + namespace + '/pods/'
result = {'outageSeconds': 0, 'clockSkewSeconds': None, 'nodeStopped': False}

clock_script = r'''
import json, os, ssl, time, urllib.request
root='/var/run/secrets/kubernetes.io/serviceaccount/'
token=open(root+'token').read()
context=ssl.create_default_context(cafile=root+'ca.crt')
wall, mono=time.time(),time.monotonic()
time.clock_settime(time.CLOCK_REALTIME,wall+2)
skew=time.time()-(wall+time.monotonic()-mono)
try:
    time.sleep(15)
    payload=json.dumps({'data':{'skewSeconds':str(skew),'restored':'true','shutdownRequested':'true','shutdownAt':str(wall+time.monotonic()-mono)}}).encode()
    request=urllib.request.Request('https://kubernetes.default.svc/api/v1/namespaces/'+os.environ['NAMESPACE']+'/configmaps/clock-evidence',data=payload,method='PATCH',headers={'Authorization':'Bearer '+token,'Content-Type':'application/merge-patch+json'})
    # Restore the guest clock before shutting down its disposable VM.
    time.clock_settime(time.CLOCK_REALTIME,wall+time.monotonic()-mono)
    with urllib.request.urlopen(request,context=context,timeout=10) as response: response.read()
finally:
    time.clock_settime(time.CLOCK_REALTIME,wall+time.monotonic()-mono)
with open('/host-sysrq','w') as trigger: trigger.write('o')
'''
clock_job = {'apiVersion':'batch/v1','kind':'Job','metadata':{'name':'clock-and-stop','namespace':namespace},'spec':{
    'backoffLimit':0,'activeDeadlineSeconds':180,'template':{'spec':{'nodeName':cfg['node'],
    'serviceAccountName':cfg['serviceAccount'],'restartPolicy':'Never',
    'containers':[{'name':'clock','image':'python:3.12-slim','command':['python','-c',clock_script],
      'env':[{'name':'NAMESPACE','value':namespace}], 'securityContext':{'privileged':True},
      'resources':{'requests':{'cpu':'10m','memory':'32Mi'},'limits':{'cpu':'100m','memory':'64Mi'}},
      'volumeMounts':[{'name':'sysrq','mountPath':'/host-sysrq'}]}],
    'volumes':[{'name':'sysrq','hostPath':{'path':'/proc/sysrq-trigger','type':'File'}}]}}}}

# Long-lived baseline keeps the dedicated 0.1% comparison meaningful at 2s skew.
time.sleep(2100)
started = time.monotonic()
try:
    api('management', 'PATCH', scale_path, {'spec': {'replicas': 0}})
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        deployment = api('management', 'GET', '/apis/apps/v1/namespaces/cozy-ai/deployments/cozyai-meter')
        if deployment.get('status', {}).get('readyReplicas', 0) == 0:
            break
        time.sleep(1)
    else:
        raise RuntimeError('meter did not stop')
    started = time.monotonic()
    time.sleep(30)
    api('workload', 'DELETE', pod_path + 'deleted-during-outage', {'kind':'DeleteOptions','apiVersion':'v1'})
    api('workload', 'POST', '/apis/batch/v1/namespaces/' + namespace + '/jobs', clock_job)
    while time.monotonic() - started < 180:
        time.sleep(1)
    evidence = api('workload', 'GET', '/api/v1/namespaces/' + namespace + '/configmaps/clock-evidence')['data']
    result['clockSkewSeconds'] = float(evidence['skewSeconds'])
    result['shutdownUnixSeconds'] = float(evidence['shutdownAt'])
    result['nodeUID'] = cfg['nodeUID']
    result['nodeName'] = cfg['node']
    if abs(result['clockSkewSeconds'] - 2) > 0.05 or evidence['restored'] != 'true':
        raise RuntimeError('guest clock perturbation was not measured/restored')
    node = api('workload', 'GET', '/api/v1/nodes/' + cfg['node'])
    result['nodeStopped'] = not any(c['type']=='Ready' and c['status']=='True' for c in node['status']['conditions'])
    if not result['nodeStopped']:
        raise RuntimeError('disposable node did not stop')
finally:
    api('management', 'PATCH', scale_path, {'spec': {'replicas': original}})
    result['outageSeconds'] = time.monotonic() - started
print('COZYAI_RESULT=' + json.dumps(result))
