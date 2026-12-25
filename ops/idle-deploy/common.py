"""Protected local I/O and read-only router probes. Never log upstream bodies."""
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import sys
import urllib.request
import uuid

ROOT=Path('/DATA/AppData/CLIProxyAPI')
# Durable runner state: releases, status.json, rollback records and locks. Never
# under .tmp, which is scratch space that cleanups may empty.
STATE_DIR=ROOT/'ops-state/idle-deploy'


WATCHER_LOCK=STATE_DIR/'watcher.lock'
LAUNCH_LOCK=STATE_DIR/'launch.lock'
SINGLE_FLIGHT_WAIT=2


def _monotonic():
    import time
    return time.monotonic()


def _sleep(seconds):
    import time
    time.sleep(seconds)


def single_flight_held(lock=None):
    """True while a deployment controller holds the host-wide single-flight lock."""
    lock=Path(lock or WATCHER_LOCK);lock.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
    with lock.open('a+') as f:
        try:fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError:return True
        fcntl.flock(f,fcntl.LOCK_UN);return False


def acquire_single_flight(f,wait=SINGLE_FLIGHT_WAIT,clock=None,sleep=None):
    """Take the host-wide lock on an open file. A launcher's momentary probe is
    tolerated for a bounded time; a controller holding it longer wins."""
    clock=clock or _monotonic;sleep=sleep or _sleep
    deadline=clock()+wait
    while True:
        try:fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB);return
        except BlockingIOError:
            if clock()>=deadline:raise RuntimeError('another deployment controller holds the single-flight lock')
            sleep(.05)


def ack_path(release):
    return Path(release).parent/'controller-ack.json'


def acknowledge_controller(release):
    """Called by a worker only after it holds both the host and release locks.
    Managed workers always run under systemd; without an invocation identity the
    launch can never be confirmed, so the worker must not proceed."""
    invocation=os.environ.get('INVOCATION_ID','').strip()
    if not invocation:raise RuntimeError('deployment controller has no systemd invocation identity; refusing to proceed')
    atomic(ack_path(release),{'invocation_id':invocation,'pid':os.getpid()})


def active_recovery_units(listing=None):
    """Watchdog timers/rescue services that still own a transaction."""
    # A failed query raises: launches must fail closed when recovery is unknown.
    raw=listing if listing is not None else run(['systemctl','list-units','--all','--no-legend','--plain','cliproxy-idle-watchdog-*'],timeout=3).decode()
    units=[]
    for line in raw.splitlines():
        fields=line.split()
        if len(fields)>=3 and fields[2] in ('active','activating','reloading','deactivating'):units.append(fields[0])
    return units


def confirm_controller(release,unit,timeout=10,clock=None,sleep=None,state=None,invocation=None):
    """Wait for the acknowledgement written by this exact unit invocation."""
    clock=clock or _monotonic;sleep=sleep or _sleep
    state=state or (lambda: run(['systemctl','is-active',unit],timeout=3,check=False).decode().strip())
    invocation=invocation or (lambda: run(['systemctl','show','-p','InvocationID','--value',unit],timeout=3,check=False).decode().strip())
    expected=invocation()
    if not expected:raise RuntimeError('launched deployment controller has no systemd invocation')
    deadline=clock()+timeout
    while clock()<deadline:
        try:ack=json.loads(ack_path(release).read_text())
        except (OSError,ValueError):ack={}
        if ack.get('invocation_id')==expected:return True
        if state() in ('failed','inactive'):raise RuntimeError('deployment controller exited before taking the single-flight lock')
        sleep(.2)
    raise RuntimeError('deployment controller did not acknowledge the single-flight lock')


def launch_controller(release,unit,command,launch_lock=None,watcher_lock=None,**confirm):
    """Single-flight launch shared by every deployment entry point. Launchers are
    serialized; a held controller lock or a live watchdog refuses the launch."""
    launch_lock=Path(launch_lock or LAUNCH_LOCK);launch_lock.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
    with launch_lock.open('a+') as serial:
        fcntl.flock(serial,fcntl.LOCK_EX)
        if single_flight_held(watcher_lock):raise RuntimeError('another deployment controller holds the single-flight lock; refusing a concurrent release')
        recovering=active_recovery_units()
        if recovering:raise RuntimeError('a deployment watchdog is still active; refusing a concurrent release')
        ack_path(release).unlink(missing_ok=True)
        run(command,timeout=5)
        confirm_controller(release,unit,**confirm)
    return True


# Docker records every container state change with an fsync, which takes seconds
# on a busy disk although the process is long gone. This bounds one Docker call
# only: the watchdog and the outage budget still bound the whole cutover.
DOCKER_TIMEOUT=30


def run(args,timeout=8,check=True):
    r=subprocess.run([str(a) for a in args],stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
    if check and r.returncode: raise RuntimeError(str(args[0])+' failed with exit '+str(r.returncode))
    return r.stdout


def atomic(path,value):
    path=Path(path);path.parent.mkdir(parents=True,exist_ok=True,mode=0o700)
    temp=path.with_name(path.name+'.'+str(os.getpid())+'.'+uuid.uuid4().hex+'.tmp')
    fd=os.open(temp,os.O_WRONLY|os.O_CREAT|os.O_TRUNC,0o600)
    with os.fdopen(fd,'w') as f:
        json.dump(value,f,indent=2);f.write('\n');f.flush();os.fsync(f.fileno())
    os.replace(temp,path)


def digest(path):return hashlib.sha256(Path(path).read_bytes()).hexdigest()

def inspect(name,optional=False):
    raw=run(['docker','inspect',name],check=not optional)
    return json.loads(raw)[0] if raw else None


def key(name):
    for line in (ROOT/'.env').read_text().splitlines():
        k,sep,value=line.partition('=')
        if sep and k.strip()==name:
            value=value.strip().strip('\"\'')
            if value and not any(c in value for c in '\r\n'):return value
    raise RuntimeError('required protected credential variable is unavailable')


def api(path,address='127.0.0.1',management=False,body=None,headers=None,timeout=1):
    hdr={'Authorization':'Bearer '+key('CLI_PROXY_MANAGEMENT_KEY' if management else 'CLI_PROXY_API_KEY'),'Content-Type':'application/json'}
    hdr.update(headers or {})
    req=urllib.request.Request('http://'+address+':8317'+path,headers=hdr,data=None if body is None else json.dumps(body).encode())
    with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req,timeout=timeout) as response:
        return response.status,dict(response.headers),response.read()


def probe(commit,all_interfaces=True):
    addresses=('127.0.0.1','192.168.178.156','100.82.251.30') if all_interfaces else ('127.0.0.1',)
    for address in addresses:
        for path in ('/healthz','/v1/models'):
            if api(path,address)[0]!=200:raise RuntimeError('router readiness failed')
    status,headers,_=api('/v8/management/config',management=True)
    got=next((v for k,v in headers.items() if k.lower()=='x-cpa-commit'),None)
    if status!=200 or got!=commit:raise RuntimeError('serving source commit does not match the reviewed release')
    s=json.loads(api('/v8/management/account-policy/diagnostics',management=True)[2])['settings']
    if not (s['enabled'] and s['automation_required'] and s['automation']=='auto_expiring' and not s.get('read_only',False) and s['expiry_guard_seconds']>=600 and 'codex_rate_limits' in s['credit_types']):
        raise RuntimeError('mandatory refill/authority guard failed')
    if not json.loads(api('/v1/account-policy/usage-history/status')[2])['healthy']:raise RuntimeError('usage history is not ready')
    return {'commit':commit,'mandatory_refills':True,'history_healthy':True,'interfaces':len(addresses)}


def write_in_place(path,raw):
    """Replace a bind-mounted file's bytes without changing its inode."""
    p=Path(path);inode=p.stat().st_ino
    with p.open('r+b') as f:f.write(raw);f.truncate();f.flush();os.fsync(f.fileno())
    if p.stat().st_ino!=inode:raise RuntimeError(p.name+' bind inode changed')


# Runner-created names: the pre-created candidate, the retired original and a
# candidate that failed. They carry the live container's compose labels.
RUNNER_SUFFIXES=('-idle-next-','-rollback-','-failed-')


def compose_leftovers(info,listing=None):
    """Other containers that carry this container's compose project/service labels.

    `docker compose up` treats each one as an extra replica: it removes them,
    recreates the service container and exits 0 without ever starting it. This is
    what left production in State "created" on 2026-11-14.
    """
    labels=(info.get('Config') or {}).get('Labels') or {}
    project,service=labels.get('com.docker.compose.project'),labels.get('com.docker.compose.service')
    if not project or not service:return []
    if listing is None:
        listing=run(['docker','ps','-a','--no-trunc','--filter','label=com.docker.compose.project='+project,'--filter','label=com.docker.compose.service='+service,'--format','{{.ID}} {{.Names}} {{.State}}'],timeout=5).decode()
    found=[]
    for line in listing.splitlines():
        fields=line.split()
        if len(fields)==3 and fields[0]!=info['Id']:found.append({'id':fields[0],'name':fields[1],'state':fields[2]})
    return found


def host_ready(container,commit,limit=60,clock=None,sleep=None,check=None):
    """The container must be running and answer /healthz plus an authenticated
    /v1/models (and the commit/refill guards) through the published host port.
    Fails on timeout; never reports success without a passing probe."""
    clock=clock or _monotonic;sleep=sleep or _sleep
    check=check or (lambda: probe(commit,False))
    deadline=clock()+limit;last='not checked'
    while clock()<deadline:
        info=inspect(container,True)
        if not info or not info['State']['Running']:last='container is not running (state '+((info or {}).get('State',{}).get('Status') or 'missing')+')'
        else:
            try:
                report=check();report['state']='running';return report
            except Exception as error:last='probe failed: '+type(error).__name__
        sleep(1)
    raise RuntimeError('host verification failed within '+str(limit)+'s: '+last)


def activity():
    a=json.loads(api('/v8/management/account-policy/dashboard?range=1h',management=True)[2])['activity']
    if not a['available']:raise RuntimeError('request accounting is unavailable')
    return sum(x['active_requests'] for x in a['accounts'])


LOCKS=('owner.lock','history/writer.lock','redemption.lock')

def lock_available(path):
    with Path(path).open('rb') as f:
        try:fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError:return False
        fcntl.flock(f,fcntl.LOCK_UN);return True


def writers(state,held):
    for name in LOCKS[:2]:
        if lock_available(Path(state)/name)==held:raise RuntimeError('authoritative writer exclusion failed')


def _tcp_identity(endpoint):
    if not isinstance(endpoint,tuple) or len(endpoint)!=2:
        raise ValueError('TCP endpoint must be an (IP, port) tuple')
    address,port=endpoint
    if not isinstance(address,str) or '%' in address or type(port) is not int or not 1<=port<=65535:
        raise ValueError('TCP endpoint requires an unscoped IP and valid port')
    address=ipaddress.ip_address(address)
    if isinstance(address,ipaddress.IPv6Address) and address.ipv4_mapped is not None:
        address=address.ipv4_mapped
    return address,port


def _proc_tcp_endpoint(value,family):
    address,port=value.rsplit(':',1)
    if len(address)!=(8 if family=='tcp' else 32):
        raise ValueError('unexpected /proc TCP address width')
    # Linux renders each native-endian u32 separately, including for IPv6.
    packed=b''.join(int(address[i:i+8],16).to_bytes(4,sys.byteorder) for i in range(0,len(address),8))
    return _tcp_identity((str(ipaddress.ip_address(packed)),int(port,16)))


def connections(pid,ports,exclude=None):
    """Count active server sockets, optionally proving one control socket exists.

    exclude is ((server_ip, server_port), (client_ip, client_port)). IPv6
    sockaddr flow/scope fields must be removed by the caller; scoped IPs fail
    closed because /proc TCP rows cannot prove their interface identity.
    """
    expected=None
    if exclude is not None:
        try:
            if not isinstance(exclude,tuple) or len(exclude)!=2:
                raise ValueError('TCP exclusion must contain two endpoint tuples')
            expected=tuple(_tcp_identity(endpoint) for endpoint in exclude)
        except (TypeError,ValueError) as err:
            raise RuntimeError('malformed control TCP tuple') from err
    count=0;matched=0
    for family in ('tcp','tcp6'):
        for line in Path(f'/proc/{pid}/net/{family}').read_text().splitlines()[1:]:
            try:
                fields=line.split()
                if int(fields[1].rsplit(':',1)[1],16) not in ports or fields[3] in ('06','07','0A'):
                    continue
                if expected is not None and fields[3]=='01' and (_proc_tcp_endpoint(fields[1],family),_proc_tcp_endpoint(fields[2],family))==expected:
                    matched+=1
                else:
                    count+=1
            except (IndexError,TypeError,ValueError) as err:
                raise RuntimeError('malformed /proc TCP socket row') from err
    if expected is not None and matched!=1:
        raise RuntimeError('control TCP tuple must match exactly one established socket')
    return count


def owners(state):
    data=json.loads((Path(state)/'conversation-bindings.json').read_text())
    return {json.dumps(r['key'],sort_keys=True):r['owner'] for r in data['records']}


def preserve_owners(before,state):
    after=owners(state)
    if any(after.get(k)!=v for k,v in before.items()):raise RuntimeError('durable conversation ownership changed')
    return len(before)

def prefix_digest(path,size):
    sha=hashlib.sha256()
    with Path(path).open('rb') as f:
        remaining=size
        while remaining:
            chunk=f.read(min(1<<20,remaining))
            if not chunk:raise RuntimeError('retained history was truncated')
            sha.update(chunk);remaining-=len(chunk)
    return sha.hexdigest()
