#!/usr/bin/env python3
"""Canonical installer boundaries with a recorded provider, including real PTY.

Provider mocks are deliberate: real build/proxy/ownership are covered by Docker
CI. These cases prove ordering, diagnostic and stdin contracts, not native support.
"""
import atexit
import importlib.util
import json
import os
from pathlib import Path
import shutil
import signal
import select
import shlex
import subprocess
import tempfile
import threading
import unittest
from concurrent.futures import ThreadPoolExecutor
import sys
import time

import public_release
from public_bundle import public_package
from public_release_test import SignedFixture, encoded
from release import public_bootstrap

ROOT = Path(__file__).resolve().parents[1]
DOCKER = r'''#!/usr/bin/env python3
import os,sys
# Use the same string encoder as json.dumps for the thousands of argv records.
try:
 from _json import encode_basestring_ascii as quote
except ImportError:
 from json.encoder import encode_basestring_ascii as quote
a=sys.argv[1:]
log=os.environ['TEST_DOCKER_LOG']
if 'compose' in a:
 def setting(name):
  return quote(os.environ[name]) if name in os.environ else 'null'
 with open(log+'.logging','a') as f:
  f.write('{"addr": %s, "environment": %s, "level": %s}\n' % (setting('GRAYLOG_ADDR'),setting('GRAYLOG_ENV'),setting('PANDBOX_LOG_LEVEL')))
with open(log,'a') as f:f.write('['+', '.join(map(quote,a))+']\n')
if a[:1]==['--context']:a=a[2:]
if any(value.startswith('moby/buildkit') for value in a):
 print('fixture BuildKit image is unavailable',file=sys.stderr)
 sys.exit(1)
engine='fixture-engine'
image='sha256:'+'4'*64
revision=os.environ.get('TEST_SOURCE_SHA','1'*40)
def sidecar(suffix):
 from pathlib import Path
 return Path(log+suffix)
def json_text(value,**options):
 import json
 return json.dumps(value,**options)
def previous_owners():
 # Services of an earlier installation as {service: [container, "running restarting paused"]}.
 import json
 return json.loads(os.environ.get('TEST_OWNERS','{}'))
def container(service):
 import json,re
 from pathlib import Path
 e=json.loads(sidecar('.runtime').read_text());state=e['PANDBOX_STATE_DIR'];meta=json.loads((Path(state)/'installation.json').read_text())
 labels={'io.pandbox.install.managed':'true','io.pandbox.install.project':meta['project_name'],'io.pandbox.install.state':state,'io.pandbox.install.attempt':meta['install_attempt_id'],'com.docker.compose.service':service}
 values={}
 recipe=(Path(__file__).parents[1]/'module/deploy/compose.yaml').read_text()
 for name,default in re.findall(r'^\s+([A-Z_]+): \$\{[A-Z_]+:-([^}]*)\}',recipe,re.M):values[name]=e.get(name,default)
 values.update({key:value for key,value in e.items() if key.startswith(('PANDBOX_','GRAYLOG_'))})
 values['PANDBOX_MONGO_URI']='mongodb://mongo:27017/pandbox'
 if service in ('pandbox','tool-worker'):
  labels['io.pandbox.install.defaults']='v1'
 if service=='pandbox':
  values.update(PANDBOX_LISTEN_ADDR='0.0.0.0:8080',PANDBOX_WEB_DIR='/app/web')
 mounts=[]
 for target,name in [('/run/pandbox-docker-config','PANDBOX_WORKER_DOCKER_CONFIG_DIR'),('/var/lib/pandbox/buildx','PANDBOX_BUILDX_STATE_DIR'),('/var/cache/pandbox','PANDBOX_TOOL_CACHE_DIR'),('/var/tmp/pandbox','PANDBOX_TOOL_TMP_DIR'),('/run/secrets/pandbox_encryption_key','PANDBOX_ENCRYPTION_KEY_FILE')]:mounts.append(dict(Type='bind',Source=e[name],Destination=target,RW=target not in ('/run/pandbox-docker-config','/run/secrets/pandbox_encryption_key')))
 mounts.extend([dict(Type='bind',Source=state+'/worker',Destination='/run/pandbox-worker',RW=True),dict(Type='bind',Source='/var/run/docker.sock',Destination='/var/run/docker.sock',RW=True)])
 return dict(Id=service,Image=image,Config=dict(User='65532:65532',Env=[k+'='+v for k,v in values.items()],Labels=labels),Mounts=mounts,State=dict(Running=True),HostConfig=dict(PortBindings={'8080/tcp':[dict(HostIp=e['PANDBOX_BIND_ADDRESS'],HostPort=e['PANDBOX_PORT'])]}))
if a==['context','show']:print('fixture-context')
elif a[:2]==['compose','version']:print('Docker Compose version v2.32.0')
elif a[:2]==['buildx','version']:print('Buildx v0.20.0')
elif a[:2]==['buildx','inspect']:print('Driver: docker')
elif a[:2]==['context','inspect']:print('unix:///var/run/docker.sock')
elif a[:1]==['version']:print('28.5.0')
elif a[:1]==['info']:
 if '--format' in a:
  driver='systemd' if os.environ.get('TEST_SYSTEMD') else 'cgroupfs'
  cpus=int(os.environ.get('TEST_NCPU','8'))
  if a[-1]=='{{json .}}':
   print('{"ID": "%s", "OSType": "linux", "Architecture": "amd64", "CgroupDriver": "%s", "CgroupVersion": "2", "NCPU": %d, "MemTotal": %d}' % (engine,driver,cpus,16<<30))
  else:print({'{{.OperatingSystem}}':'Docker Desktop','{{.ID}}':engine,'{{.CgroupVersion}}':'2','{{.OSType}}':'linux','{{.Architecture}}':'amd64'}.get(a[-1],''))
elif a[:2] in [['network','ls'],['volume','ls']] or a[:1]==['ps']:
 if a[:1]==['ps'] and os.environ.get('TEST_FOREIGN_PROJECT'):print('foreign-container')
 elif 'label=com.docker.compose.service=public-gateway' in a:
  if os.environ.get('TEST_EXISTING_GATEWAY'):print('public-gateway')
 elif a[:1]==['ps'] and os.path.exists(log+'.runtime'):print('pandbox tool-worker mongo docker-proxy')
elif a[:2]==['container','inspect']:
 item=container(a[2])
 if '--format' in a:print('true '+item['Config']['Labels']['io.pandbox.install.project']+' '+item['Config']['Labels']['io.pandbox.install.state']+' '+item['Config']['Labels']['io.pandbox.install.attempt'])
 else:print(json_text([item]))
elif a[:2]==['image','inspect']:
 if '--format' in a:
  t=a[-1]
  if os.environ.get('TEST_UNSTAMPED_BASE') and ('sandbox-base' in a[2] or 'sandbox_base@' in a[2]):
   image_revision=''
  else:
   image_revision=revision
  print({'{{.Id}}':image,'{{.Os}}/{{.Architecture}}':os.environ.get('TEST_IMAGE_PLATFORM','linux/amd64'),'{{index .Config.Labels "org.opencontainers.image.revision"}}':image_revision,'{{index .Config.Labels "io.pandbox.dependencies.base"}}':os.environ.get('TEST_PREREQUISITE_IDENTITY','example.invalid/sandbox_prerequisites@sha256:'+'2'*64)}.get(t,''))
 else:
  print('[{"Id": "%s", "Config": {"Labels": {"io.pandbox.install.defaults": "v1"}, "Env": ["PANDBOX_LISTEN_ADDR=0.0.0.0:8080", "PANDBOX_WEB_DIR=/app/web"]}}]' % image)
elif a[:2]==['image','rm'] or a[:1] in [['tag'],['pull'],['start']]:pass
elif a[0]=='build' and 'TEST_SOURCE_SHA' in os.environ:
 assert os.path.isfile(os.path.join(a[-1],'deploy/install.sh')), 'build context is missing the archived installer'
elif a[:1]==['inspect'] and a[a.index('--format')+1]=='{{.State.Running}} {{.State.Restarting}} {{.State.Paused}}':
 print({value[0]:value[1] for value in previous_owners().values()}[a[-1]])
elif a[:1]==['inspect']:
 t=a[a.index('--format')+1]
 print({'{{.State.Running}}':'false','{{.State.Health.Status}}':'healthy','{{.Image}}':image}.get(t,''))
elif a==['exec','--user','65532:65532','fixture-container','/usr/local/bin/pandbox-tool-worker','environment-probe','check']:
 assert not os.isatty(0) and os.read(0,1)==b'', 'worker confirmation check inherited stdin'
 if os.environ.get('TEST_CLOCK_BEFORE_RECONCILE') and not sidecar('.clock').exists():
  sidecar('.clock').write_text(os.environ['TEST_CLOCK_BEFORE_RECONCILE'])
elif a[:1]==['compose']:
 c=a[1:]
 if 'up' in c:
  sidecar('.runtime').write_text(json_text(dict(os.environ)))
  if 'tool-worker' in c and os.environ.get('TEST_DESKTOP'):
   from pathlib import Path
   overlay, = [Path(value) for flag,value in zip(c,c[1:]) if flag=='--file' and not value.endswith('/compose.yaml')]
   sidecar('.overlay').write_text(overlay.read_text())
 if 'run' in c or 'exec' in c:
  assert '-T' in c and '--interactive=false' in c, 'machine helper has interactive arguments'
  assert not os.isatty(0), 'machine helper inherited PTY stdin'
  assert os.read(0,1)==b'', 'machine helper consumed user input'
 if 'run' in c:
  if '--entrypoint' in c and 'tool-worker' in c:
   assert c[c.index('--entrypoint')+1]=='docker'
   if 'info' in c:
    print(os.environ.get('TEST_WORKER_ENGINE',engine))
   else:
    assert 'inspect' in c
    print(image+' '+os.environ.get('TEST_WORKER_PLATFORM','linux/amd64'))
  elif 'bootstrap-status' in c:
   owner=sidecar('.owner')
   generation=int(owner.read_text()) if owner.exists() else 0
   state=('password_setup_required' if generation else '') if os.environ.get('TEST_PUBLIC_INSTALL') else 'active'
   print(json_text({'setup_state':state,'installation_id':'a'*32,'bootstrap_generation':generation},separators=(',',':')))
  elif 'bootstrap' in c:
   sidecar('.owner').write_text('1')
   print('{"bootstrap_generation":1,"temporary_password":"fixture-intermediate-handoff"}')
  elif 'runtime' in c and 'verify' in c:
   print(json_text({'status':'ready','local_image':{'engine_id':os.environ.get('TEST_MANAGER_ENGINE',engine),'image_id':image,'platform':'linux/amd64'}}))
 elif 'ps' in c:
  if '-a' not in c:print('fixture-container')
  elif c[-1] in (owners:=previous_owners()):print(owners[c[-1]][0])
 elif 'stop' in c:
  if os.environ.get('TEST_CLOCK_AT_STOP'):sidecar('.at').write_text(os.environ['TEST_CLOCK_AT_STOP'])
  if os.environ.get('TEST_INTERRUPT_ON_STOP'):
   import signal
   os.kill(os.getsid(0),signal.SIGTERM)
  if os.environ.get('TEST_OCCUPY_ON_STOP'):
   from pathlib import Path
   for events in Path(os.environ['TEST_SYSTEMD'],'cgroups').glob('*/cgroup.events'):events.write_text('populated 1\n')
 elif 'exec' in c:
  if 'bootstrap-status' in c and os.environ.get('TEST_CLOCK_AT_CONFIRM'):sidecar('.at').write_text(os.environ['TEST_CLOCK_AT_CONFIRM'])
  if 'bootstrap-status' in c:print(json_text({'setup_state':'active','installation_id':os.environ.get('TEST_RUNNING_INSTALLATION','a'*32)}))
  elif 'version' in c:print(json_text({'revision':revision},separators=(',',':')))
  elif 'reconcile' in c or '--require-admitted' in c:
   if os.environ.get('TEST_CLOCK_AFTER_RECONCILE'):sidecar('.clock').write_text(os.environ['TEST_CLOCK_AFTER_RECONCILE'])
   if os.environ.get('TEST_RECONCILE_SILENT'):sys.exit(0)
   if os.environ.get('TEST_RECONCILE_FAILURE'):
    print('Default preparation failed: '+os.environ['TEST_RECONCILE_FAILURE'],file=sys.stderr)
    print('{"level":"ERROR","msg":"command failed","error":"default environment preparation failed: '+os.environ['TEST_RECONCILE_FAILURE']+'"}',file=sys.stderr)
    sys.exit(1)
   if os.environ.get('TEST_RECONCILE_OBSERVATION'):
    print(os.environ['TEST_RECONCILE_OBSERVATION'],file=sys.stderr)
    print('details: retry_wait at resolving_versions; source mise versions; attempt 6',file=sys.stderr)
    print('{"level":"ERROR","msg":"command failed","error":"wait for default profile: context deadline exceeded"}',file=sys.stderr)
    sys.exit(1)
   print('Default admits sandboxes on release '+'d'*64+'.' if '--require-admitted' in c else 'Default profile ready at revision 1')
  elif 'bootstrap-reissue' in c:
   owner=sidecar('.owner')
   assert owner.read_text() == '1' and c[c.index('--expected-generation')+1] == '1'
   owner.write_text('2')
   print('{"bootstrap_generation":2,"temporary_password":"fixture-final-handoff","expires_at":"2099-01-02T03:04:05Z"}')
  elif 'status' in c:print(os.environ.get('TEST_TOOLS_STATUS','{"status":"ready"}'))
 elif 'logs' in c:print(os.environ.get('TEST_WORKER_LOG',''))
else:print('unexpected fixture operation',a,file=sys.stderr);sys.exit(99)
'''

# systemctl over $TEST_SYSTEMD/units and $TEST_SYSTEMD/cgroups. Enabling a
# unit applies its limits to an empty cgroup; every call is recorded.
SYSTEMCTL = r'''#!/usr/bin/env python3
import json,os,sys
from pathlib import Path
a=sys.argv[1:]
root=Path(os.environ['TEST_SYSTEMD'])
with open(root/'calls.jsonl','a') as f:f.write(json.dumps(a)+'\n')
state=root/'enabled.json'
enabled=json.loads(state.read_text()) if state.exists() else []
if a[0]=='list-unit-files':pass
elif a[0]=='show':
 name,prop=a[1],a[2].split('=',1)[1]
 print({'ControlGroup':'/'+name if (root/'cgroups'/name).exists() else '','UnitFileState':'enabled' if name in enabled else 'disabled','NeedDaemonReload':'no'}[prop])
elif a[0]=='daemon-reload':pass
elif a[:2]==['enable','--now']:
 name=a[2]
 value=dict(line.split('=',1) for line in (root/'units'/name).read_text().splitlines() if '=' in line)
 group=root/'cgroups'/name
 group.mkdir(parents=True,exist_ok=True)
 if not (group/'cgroup.events').exists():(group/'cgroup.events').write_text('populated 0\n')
 (group/'cpu.max').write_text('%d 100000\n'%(int(value['CPUQuota'].rstrip('%'))*1000))
 (group/'memory.max').write_text(value['MemoryMax']+'\n')
 (group/'memory.swap.max').write_text('0\n')
 state.write_text(json.dumps(sorted(set(enabled)|{name})))
else:sys.exit(1)
'''


def owned_process_handles(parent):
    """Pin Linux CI fixture descendants across PTY sessions and PID reuse."""
    parents = {}
    groups = {}
    identities = {}
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            fields = (entry / "stat").read_text().rsplit(") ", 1)[1].split()
            pid = int(entry.name)
            parents[pid] = int(fields[1])
            groups[pid] = int(fields[2])
            identities[pid] = fields[19]
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
    owned = {parent} | {pid for pid, group in groups.items() if group == parent}
    while True:
        children = {pid for pid, ppid in parents.items() if ppid in owned}
        if children <= owned:
            break
        owned |= children
    handles = []
    for pid in owned:
        handle = None
        try:
            handle = os.pidfd_open(pid)
            current = Path(f"/proc/{pid}/stat").read_text().rsplit(") ", 1)[1].split()
            if current[19] == identities.get(pid):
                handles.append(handle)
                handle = None
        except (FileNotFoundError, ProcessLookupError):
            pass
        finally:
            if handle is not None:
                os.close(handle)
    return handles


def default_wait(operation):
    return 'reconcile' in operation or '--require-admitted' in operation


def run_bounded(command, *, env, timeout=60, **kwargs):
    """Stop and observe this fixture's children before temporary cleanup.

    This bounds mocked subprocess scheduling, not production install latency.
    Concurrent validation can spend more than 25s starting these short helpers;
    the enclosing CI owner deadline and exact descendant cleanup remain strict.
    """
    with subprocess.Popen(command, env=env, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, text=True,
                          start_new_session=True, **kwargs) as process:
        try:
            stdout, stderr = process.communicate(timeout=timeout)
        except subprocess.TimeoutExpired:
            handles = owned_process_handles(process.pid)
            try:
                try:
                    os.killpg(process.pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
                try:
                    process.communicate(timeout=2)
                except subprocess.TimeoutExpired:
                    pass
                finally:
                    try:
                        os.killpg(process.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                    # A PTY may create another session. Signal only the pinned
                    # descendants, and observe exit rather than assuming that
                    # a successful SIGKILL syscall means they are already gone.
                    for handle in handles:
                        try:
                            signal.pidfd_send_signal(handle, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                    process.communicate(timeout=2)
                    pending = set(handles)
                    deadline = time.monotonic() + 2
                    while pending:
                        remaining = deadline - time.monotonic()
                        if remaining <= 0:
                            raise RuntimeError("fixture child cleanup was not confirmed")
                        ready, _, _ = select.select(list(pending), [], [], remaining)
                        pending.difference_update(ready)
            finally:
                for handle in handles:
                    os.close(handle)
            raise
        return subprocess.CompletedProcess(command, process.returncode, stdout, stderr)


# Each worker thread keeps its own clean systemd installation.
WORKER = threading.local()


class InstallerBoundaries(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='pandbox-install-contract-')
        self.root = Path(self.temporary.name)
        self.module = self.root/'module'
        shutil.copytree(ROOT/'deploy', self.module/'deploy')
        for asset in (ROOT/'deploy/assets.list').read_text().splitlines():
            target=self.module/asset
            if not target.exists():target.parent.mkdir(parents=True,exist_ok=True);shutil.copy2(ROOT/asset,target)
        self.bin = self.root/'bin'; self.bin.mkdir()
        # Provider-only success fixtures must not infer host capacity from TMPDIR:
        # CI intentionally keeps its control filesystem much smaller than 5 GiB.
        df_fixture = '#!/bin/sh\nprintf \"Filesystem 1024-blocks Used Available Capacity Mounted on\\nfixture 16777216 0 %s 0%% /fixture\\n\" \"${TEST_AVAILABLE_KB:-8388608}\"\n'
        for name, content in {'df': df_fixture, 'docker': DOCKER, 'ss': '#!/bin/sh\nexit 0\n', 'curl':'#!/bin/sh\nexit 0\n', 'id':'#!/bin/sh\n[ \"$1\" = -u ] && echo 0\n', 'chown':'#!/bin/sh\nexit 0\n', 'stat':'#!/bin/sh\ncase \"$2\" in %u) echo 0;; %u:%g) echo 65532:65532;; *) /usr/bin/stat \"$@\";; esac\n'}.items():
            path=self.bin/name;path.write_text(content);path.chmod(0o755)
        self.state=self.root/'state'
        self.config=self.root/'config.json'
        self.config.write_text(json.dumps({'project_name':'fixture-v1','state_dir':str(self.state),'public_url':'http://127.0.0.1:24391','tls_mode':'edge','bind_address':'127.0.0.1','port':24391,'bootstrap_owner':'alice'}));self.config.chmod(0o600)
        self.log=self.root/'docker.jsonl'
        self.env=dict(os.environ,PATH=str(self.bin)+':'+os.environ['PATH'],TEST_DOCKER_LOG=str(self.log),TEST_AVAILABLE_KB='8388608')
        for key in list(self.env):
            if key.startswith(('PANDBOX_','COMPOSE_')) or key=='DOCKER_HOST':del self.env[key]
        self.command=[str(self.module/'deploy/install.sh'),'--config-file',str(self.config),'--output','json']
        self.prepared=self.root/'prepared.env'
        digest=subprocess.check_output(['bash','-c','. "$1/deploy/release-assets.sh"; pandbox_release_assets_digest "$1"','bash',str(self.module)],text=True).strip()
        self.prepared.write_text('schema=2\nkind=current\nsource_sha='+('1'*40)+'\nplatform=linux/amd64\n'+''.join(k+'=example.invalid/'+k+'@sha256:'+('2'*64)+'\n' for k in ('manager','tool_worker','sandbox_base','sandbox_prerequisites'))+'assets_digest='+digest+'\n')

    def tearDown(self):self.temporary.cleanup()
    def run_installer(self,prepared=False):
        return run_bounded(self.command+(['--component-manifest',str(self.prepared)] if prepared else []),env=self.env)
    def mutations(self):
        return [a for a in map(json.loads,self.log.read_text().splitlines()) if any(x in a for x in ('create','pull','tag','run','up','stop','rm'))]

    def refresh_assets_digest(self):
        digest = subprocess.check_output(['bash', '-c',
            '. "$1/deploy/release-assets.sh"; pandbox_release_assets_digest "$1"', 'bash', str(self.module)], text=True).strip()
        self.prepared.write_text(self.prepared.read_text().split('assets_digest=')[0] + 'assets_digest=' + digest + '\n')

    def observe_desktop_cpus(self):
        # Keep Linux host primitives while exercising the installer's Darwin
        # dispatch, including the call to the shipped CPU helper.
        adapter = self.module / 'deploy/host-adapter.sh'
        adapter.write_text(adapter.read_text().replace('$INSTALL_HOST', 'Linux') + '\nINSTALL_HOST=Darwin\n')
        observer = self.module / 'deploy/desktop_cpu.py'
        observation = """
import os
sys.platform = 'darwin'
def read_cores(args, **kwargs):
    assert args == ['/usr/sbin/sysctl', '-n', 'hw.physicalcpu']
    return os.environ['TEST_DESKTOP']
subprocess.check_output = read_cores
"""
        observer.write_text(observer.read_text().replace('if __name__', observation + '\nif __name__'))
        self.env['TEST_DESKTOP'] = '8'

    def compose_files(self, operation):
        return [value for flag, value in zip(operation, operation[1:]) if flag == '--file']

    def test_managed_gateway_starts_with_the_same_runtime_overlay(self):
        # The private release appends the gateway. It waits for a healthy
        # Manager, so its start reconciles the Manager with the same files.
        spec = importlib.util.spec_from_file_location('private_release', ROOT.parent / 'ci/pandbox/private_release.py')
        private_release = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(private_release)
        compose = self.module / 'deploy/compose.yaml'
        compose.write_text(private_release.private_compose(compose.read_text()))
        config = json.loads(self.config.read_text())
        config.update(tls_mode='managed', public_url='https://example.invalid')
        self.config.write_text(json.dumps(config))
        (self.bin / 'getent').write_text('#!/bin/sh\nexit 0\n')
        (self.bin / 'getent').chmod(0o755)
        for overlay in (False, True):
            with self.subTest(overlay=overlay):
                if overlay:
                    self.observe_desktop_cpus()
                    # A separate fresh installation: no state and no fixture containers.
                    shutil.rmtree(self.state)
                    for recorded in self.root.glob(self.log.name + '*'):
                        recorded.unlink()
                self.refresh_assets_digest()
                result = self.run_installer(True)
                self.assertEqual(result.returncode, 0, result.stderr)
                starts = [operation for operation in map(json.loads, self.log.read_text().splitlines())
                          if 'compose' in operation and 'up' in operation]
                services, = [operation for operation in starts if 'tool-worker' in operation]
                gateway, = [operation for operation in starts if 'public-gateway' in operation]
                self.assertEqual(self.compose_files(gateway), self.compose_files(services))
                self.assertEqual(len(self.compose_files(gateway)), 2 if overlay else 1)
                self.assertNotIn('--no-deps', gateway)
                self.assertEqual((self.state / 'caddy/public.Caddyfile').read_text().split()[0], 'example.invalid')

    def simulate_systemd(self):
        """A local systemd Engine over temporary unit and cgroup directories."""
        self.systemd = self.root / 'systemd'
        (self.systemd / 'units').mkdir(parents=True)
        (self.systemd / 'cgroups').mkdir()
        (self.bin / 'systemctl').write_text(SYSTEMCTL)
        (self.bin / 'systemctl').chmod(0o755)
        pool = self.module / 'deploy/systemd_pool.py'
        override = """
# Test host: temporary directories stand in for the systemd ones.
if os.environ.get('TEST_SYSTEMD'):
    local_systemd = lambda: True
    UNITS = Path(os.environ['TEST_SYSTEMD']) / 'units'
    CGROUPS = Path(os.environ['TEST_SYSTEMD']) / 'cgroups'
"""
        pool.write_text(pool.read_text().replace("if __name__ == '__main__':", override + "\nif __name__ == '__main__':"))
        self.refresh_assets_digest()
        self.env['TEST_SYSTEMD'] = str(self.systemd)
        self.slice = 'pandbox' + 'a' * 32 + '.slice'

    def operations(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    def systemctl_calls(self):
        calls = self.systemd / 'calls.jsonl'
        return [json.loads(line) for line in calls.read_text().splitlines()] if calls.exists() else []

    def installed_systemd(self):
        """Continue from one clean installation, made once per worker.

        The manifest records state_dir, so each case gets a fresh copy under
        the paths of that installation. A worker runs one case at a time.
        """
        if not hasattr(WORKER, 'installed'):
            installed = type(self)()
            installed.setUp()
            atexit.register(installed.tearDown)
            installed.simulate_systemd()
            first = installed.run_installer(True)
            self.assertEqual(first.returncode, 0, first.stderr)
            installed.unit = (installed.systemd / 'units' / installed.slice).read_text()
            installed.log.unlink()
            (installed.systemd / 'calls.jsonl').unlink()
            pristine = tempfile.TemporaryDirectory(prefix='pandbox-install-pristine-')
            atexit.register(pristine.cleanup)
            shutil.copytree(installed.root, pristine.name, symlinks=True, dirs_exist_ok=True)
            WORKER.installed, WORKER.pristine = installed, pristine.name
        installed = WORKER.installed
        shutil.rmtree(installed.root)
        shutil.copytree(WORKER.pristine, installed.root, symlinks=True)
        for name in ('root', 'module', 'bin', 'state', 'config', 'log', 'command',
                     'prepared', 'systemd', 'slice', 'unit'):
            setattr(self, name, getattr(installed, name))
        self.env = dict(installed.env)

    def assert_nothing_stopped(self, result, reason):
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(reason, result.stderr)
        self.assertIn('nothing was stopped', result.stderr)
        self.assertFalse([operation for operation in self.operations()
                          if any(verb in operation for verb in ('stop', 'start', 'up', 'run'))])
        self.assertEqual((self.systemd / 'units' / self.slice).read_text(), self.unit)
        self.assertFalse([call for call in self.systemctl_calls() if call[0] != 'show' and call[0] != 'list-unit-files'])

    def test_fresh_systemd_install_prepares_the_slice_once_it_has_its_id(self):
        self.simulate_systemd()
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 0, result.stderr)
        operations = self.operations()
        self.assertFalse([operation for operation in operations if 'bootstrap-status' in operation and 'exec' in operation])
        status = max(index for index, operation in enumerate(operations) if 'bootstrap-status' in operation)
        start, = [index for index, operation in enumerate(operations) if 'up' in operation and 'tool-worker' in operation]
        self.assertLess(status, start)
        overlay = Path(self.compose_files(operations[start])[-1])
        self.assertTrue(overlay.name.startswith('pool-override.'))
        self.assertIn(['enable', '--now', self.slice], self.systemctl_calls())
        self.assertIn('CPUQuota=600%', (self.systemd / 'units' / self.slice).read_text().splitlines())

    def test_repeat_systemd_install_refuses_a_busy_slice_before_the_stop(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'true false false']})
        (self.systemd / 'cgroups' / self.slice / 'cgroup.events').write_text('populated 1\n')
        self.env['TEST_NCPU'] = '4'
        result = self.run_installer(True)
        self.assert_nothing_stopped(result, 'close sandboxes')
        exec_status = [operation for operation in self.operations() if 'exec' in operation and 'bootstrap-status' in operation]
        self.assertEqual(len(exec_status), 1)

    def test_a_slice_taken_after_the_check_starts_only_the_previous_owners_again(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'false false false']})
        # A smaller Engine resizes a free slice, but a room starts before the stop.
        self.env['TEST_NCPU'] = '4'
        self.env['TEST_OCCUPY_ON_STOP'] = '1'
        result = self.run_installer(True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('cannot prepare the systemd sandbox slice after the stop', result.stderr)
        self.assertIn('started pandbox again as it ran before; the sandbox slice may already have its new limits', result.stderr)
        self.assertNotIn('tool-worker', result.stderr.split('after the stop')[-1])
        operations = self.operations()
        stop, = [index for index, operation in enumerate(operations) if 'stop' in operation]
        self.assertEqual([operation[-2:] for operation in operations[stop:] if 'start' in operation], [['start', 'manager1']])
        self.assertFalse([operation for operation in operations[stop:] if 'up' in operation or 'run' in operation])
        self.assertEqual((self.systemd / 'units' / self.slice).read_text(), self.unit)
        self.assertNotIn('enable', [call[0] for call in self.systemctl_calls()])

    def test_an_interrupted_slice_stop_starts_the_previous_owners_again(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'true false false']})
        self.env['TEST_INTERRUPT_ON_STOP'] = '1'
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 130, result.stderr)
        for service in ('pandbox', 'tool-worker'):
            self.assertIn(f'started {service} again as it ran before', result.stderr)
        operations = self.operations()
        stop, = [index for index, operation in enumerate(operations) if 'stop' in operation]
        self.assertEqual([operation[-1] for operation in operations[stop:] if 'start' in operation], ['manager1', 'worker1'])
        self.assertFalse([operation for operation in operations[stop:] if 'up' in operation or 'run' in operation])
        self.assertEqual(json.loads((self.state / 'install-status.json').read_text())['reason_code'], 'installation_interrupted')

    # `date +%s` keeps real time until the docker fixture names a second of
    # the installation, counted from its first reading, in the .at file.
    FROZEN_DATE = ('#!/bin/sh\nif [ "$#" -eq 1 ] && [ "$1" = +%s ]; then now=$(/usr/bin/date +%s); '
                   '[ -f "$TEST_DOCKER_LOG.start" ] || echo "$now" >"$TEST_DOCKER_LOG.start"; '
                   'if [ -f "$TEST_DOCKER_LOG.at" ]; then echo $(( $(cat "$TEST_DOCKER_LOG.start") + $(cat "$TEST_DOCKER_LOG.at") )); '
                   'else echo "$now"; fi; else exec /usr/bin/date "$@"; fi\n')
    # install.sh: a 720 s budget whose last 20 s are kept for cleanup.
    WORK_SECONDS = 700

    def freeze_clock(self, **at):
        (self.bin / 'date').write_text(self.FROZEN_DATE)
        (self.bin / 'date').chmod(0o755)
        self.env.update({key: str(value) for key, value in at.items()})
        for recorded in (Path(str(self.log) + '.start'), Path(str(self.log) + '.at')):
            recorded.unlink(missing_ok=True)

    def test_a_slice_change_needs_time_for_the_stop_and_the_preparation(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'true false false']})
        # 30 s of work remain after the Manager confirms its ID: too little.
        self.freeze_clock(TEST_CLOCK_AT_CONFIRM=self.WORK_SECONDS - 30)
        result = self.run_installer(True)
        self.assert_nothing_stopped(result, 'too little installation time remains to stop the services')

    def test_a_slice_without_time_to_activate_starts_the_previous_owners_again(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'false false false']})
        self.env['TEST_NCPU'] = '4'
        # The stop takes all but 6 s of the work budget. The cleanup reserve remains.
        self.freeze_clock(TEST_CLOCK_AT_STOP=self.WORK_SECONDS - 6)
        result = self.run_installer(True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('too little time remains to activate the unit', result.stderr)
        self.assertIn('cannot prepare the systemd sandbox slice after the stop', result.stderr)
        self.assertIn('started pandbox again as it ran before', result.stderr)
        operations = self.operations()
        stop, = [index for index, operation in enumerate(operations) if 'stop' in operation]
        self.assertEqual([operation[-1] for operation in operations[stop:] if 'start' in operation], ['manager1'])
        self.assertFalse([operation for operation in operations[stop:] if 'up' in operation or 'run' in operation])
        self.assertEqual((self.systemd / 'units' / self.slice).read_text(), self.unit)
        self.assertFalse([call for call in self.systemctl_calls() if call[0] in ('daemon-reload', 'enable')])
        self.assertEqual(self.install_status()['reason_code'], 'installation_deadline_exceeded')

    def test_a_spent_work_budget_after_the_stop_is_named_once(self):
        self.installed_systemd()
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'false false false']})
        self.env['TEST_NCPU'] = '4'
        # No work time remains for the slice step after the stop; the cleanup
        # reserve does. The reason is recorded by the parent shell only.
        self.freeze_clock(TEST_CLOCK_AT_STOP=self.WORK_SECONDS - 3)
        result = self.run_installer(True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('installation work deadline reached before the sandbox slice step', result.stderr)
        self.assertIn('cannot prepare the systemd sandbox slice after the stop', result.stderr)
        self.assertIn('started pandbox again as it ran before', result.stderr)
        status = self.install_status()
        self.assertEqual((status['status'], status['reason_code']), ('failed', 'installation_deadline_exceeded'))
        self.assertIn('cannot prepare the systemd sandbox slice after the stop', status['message'])
        operations = self.operations()
        stop, = [index for index, operation in enumerate(operations) if 'stop' in operation]
        self.assertEqual([operation[-1] for operation in operations[stop:] if 'start' in operation], ['manager1'])
        self.assertFalse([operation for operation in operations[stop:] if 'up' in operation or 'run' in operation])
        self.assertEqual((self.systemd / 'units' / self.slice).read_text(), self.unit)
        self.assertFalse([call for call in self.systemctl_calls() if call[0] in ('daemon-reload', 'enable')])

    def install_status(self):
        return json.loads((self.state / 'install-status.json').read_text())

    def test_owners_without_a_confirmed_id_are_not_stopped(self):
        self.installed_systemd()
        for owners, running, reason in (
                ({'pandbox': ['manager1', 'false false false'], 'tool-worker': ['worker1', 'true false false']}, None,
                 'the tool worker runs without a Manager that confirms the installation ID'),
                ({'pandbox': ['manager1', 'true true false']}, None, 'pandbox is restarting or paused'),
                ({'pandbox': ['manager1', 'true false false']}, 'c' * 32, 'the running Manager belongs to another installation'),
                ({'pandbox': ['manager1', 'true false false']}, 'not-an-id', 'the running Manager did not confirm')):
            with self.subTest(reason=reason):
                self.env['TEST_OWNERS'] = json.dumps(owners)
                self.env.pop('TEST_RUNNING_INSTALLATION', None)
                if running:
                    self.env['TEST_RUNNING_INSTALLATION'] = running
                result = self.run_installer(True)
                self.assert_nothing_stopped(result, reason)
                self.log.unlink()
        # Without the slice the ordinary repair needs no running Manager.
        self.env.pop('TEST_RUNNING_INSTALLATION')
        self.env['TEST_OWNERS'] = json.dumps({'tool-worker': ['worker1', 'true false false']})
        del self.env['TEST_SYSTEMD']
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse([operation for operation in self.operations() if 'exec' in operation and 'bootstrap-status' in operation])

    def test_a_manifest_without_id_is_confirmed_by_the_running_manager(self):
        self.installed_systemd()
        manifest = self.state / 'installation.json'
        manifest.write_text(json.dumps(dict(json.loads(manifest.read_text()), installation_id='')))
        manifest.chmod(0o600)
        self.env['TEST_OWNERS'] = json.dumps({'pandbox': ['manager1', 'true false false'],
                                              'tool-worker': ['worker1', 'true false false']})
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 0, result.stderr)
        operations = self.operations()
        confirmed, = [index for index, operation in enumerate(operations) if 'exec' in operation and 'bootstrap-status' in operation]
        stop, = [index for index, operation in enumerate(operations) if 'stop' in operation and 'tool-worker' in operation]
        self.assertLess(confirmed, stop)
        self.assertEqual(json.loads(manifest.read_text())['installation_id'], 'a' * 32)
        start, = [index for index, operation in enumerate(operations) if 'up' in operation and 'tool-worker' in operation]
        self.assertEqual(len(self.compose_files(operations[start])), 2)

    def test_desktop_cpu_preflight_and_launch(self):
        self.observe_desktop_cpus()
        self.refresh_assets_digest()
        self.env['TEST_DESKTOP'] = '0'
        refused = self.run_installer(True)
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn('could not read physical Mac CPU count', refused.stderr)
        self.assertFalse(self.state.exists())
        self.assertEqual(self.mutations(), [])
        self.env['TEST_DESKTOP'] = '8'
        installed = self.run_installer(True)
        self.assertEqual(installed.returncode, 0, installed.stderr)
        services = json.loads(Path(str(self.log)+'.overlay').read_text())['services']
        self.assertEqual(services, {name: {'environment': {'PANDBOX_MAC_PHYSICAL_CPUS': '8'}}
                                    for name in ('pandbox', 'tool-worker')})
        self.assertFalse(list(self.state.glob('pool-override.*')))

    def test_prepared_prerequisites_are_required_immutable_and_match_runtime(self):
        original=self.prepared.read_text()
        for replacement in ('', 'sandbox_prerequisites=mutable:latest\n', 'sandbox_prerequisites=sha256:'+'2'*64+'\n'):
            self.prepared.write_text(''.join(line for line in original.splitlines(True) if not line.startswith('sandbox_prerequisites='))+replacement)
            result=self.run_installer(True)
            self.assertNotEqual(result.returncode,0,result.stderr)
            self.assertFalse(self.state.exists(),result.stderr)
        self.prepared.write_text(original)
        self.env['TEST_PREREQUISITE_IDENTITY']='example.invalid/other@sha256:'+'3'*64
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('runtime prerequisite identity',result.stderr)
        self.assertFalse(any('up' in a for a in self.mutations()))

    def test_prepared_platform_rejected_before_workloads(self):
        self.env['TEST_IMAGE_PLATFORM']='linux/arm64'
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('platform',result.stderr)
        self.assertFalse(any('up' in a for a in self.mutations()))

    # `date +%s` runs ahead by the seconds the docker fixture writes to .clock.
    DATE = '#!/bin/sh\nif [ "$#" -eq 1 ] && [ "$1" = +%s ] && [ -f "$TEST_DOCKER_LOG.clock" ]; then echo $(( $(/usr/bin/date +%s) + $(cat "$TEST_DOCKER_LOG.clock") )); else exec /usr/bin/date "$@"; fi\n'
    OBSERVATION = ('Default is waiting to look up GitHub CLI versions. The lookup failed on attempt 6. '
                   'Pandbox will retry at 2026-12-08 04:21:33 UTC.')

    def fail_default_wait(self, **clock):
        (self.bin/'date').write_text(self.DATE); (self.bin/'date').chmod(0o755)
        self.env.update(TEST_RECONCILE_OBSERVATION=self.OBSERVATION, **clock)
        started = time.monotonic()
        result = self.run_installer(True)
        elapsed = time.monotonic() - started
        self.assertNotEqual(result.returncode, 0, result.stderr)
        message = self.OBSERVATION + ' Run the installer again after that time.'
        self.assertIn('install.sh: ' + message + '\n', result.stderr)
        status = json.loads((self.state/'install-status.json').read_text())
        self.assertEqual((status['status'], status['stage'], status['reason_code'], status['message']),
                         ('failed', 'default_preparation', 'default_preparation_failed', message))
        operations = [json.loads(line) for line in self.log.read_text().splitlines()]
        reconcile = next(index for index, operation in enumerate(operations) if default_wait(operation))
        return operations[reconcile], operations[reconcile+1:], elapsed, result

    # A terminal failure is saved as the wait's plain line: the tool or file
    # and its remedy, with no generic advice to run the installer again.
    def test_terminal_default_failure_saves_its_reason(self):
        reason = ('This Pandbox build cannot prepare Default: the lock files of the GitHub CLI pin for linux/amd64 '
                  '(defaultpins/linux-amd64/github-cli) do not belong to it: mise.lock records no attested GitHub CLI '
                  'archive for this platform. Install another Pandbox release.')
        self.env['TEST_RECONCILE_FAILURE'] = reason
        result = self.run_installer(True)
        self.assertNotEqual(result.returncode, 0, result.stderr)
        message = 'Default preparation failed: ' + reason
        self.assertIn('Default preparation did not finish:\n', result.stderr)
        self.assertIn('install.sh: ' + message + '\n', result.stderr)
        self.assertNotIn('Run the installer again', result.stderr)
        status = json.loads((self.state/'install-status.json').read_text())
        self.assertEqual((status['status'], status['stage'], status['reason_code'], status['message']),
                         ('failed', 'default_preparation', 'default_preparation_failed', message))

    # A wait that exits without its mode's confirmation fails by naming the
    # confirmation it lacks, not a verdict on Default; a fresh install never
    # checked a revision.
    def test_each_wait_mode_names_its_missing_confirmation(self):
        self.env['TEST_RECONCILE_SILENT'] = '1'
        fresh = self.run_installer(True)
        self.assertNotEqual(fresh.returncode, 0, fresh.stderr)
        self.assertIn('install.sh: Pandbox did not confirm that Default admits sandboxes\n', fresh.stderr)
        self.assertNotIn('requested revision', fresh.stderr)
        strict = self.run_installer(True)
        self.assertNotEqual(strict.returncode, 0, strict.stderr)
        self.assertIn('install.sh: Pandbox did not confirm that Default is ready at the requested revision\n', strict.stderr)
        operations = [json.loads(line) for line in self.log.read_text().splitlines()]
        modes = [operation[operation.index('tools') + 1] for operation in operations if default_wait(operation)]
        self.assertEqual(modes, ['wait', 'reconcile'])

    # A fresh installation requests no reconcile: it waits until Default
    # admits sandboxes, and that line is its confirmation.
    def test_fresh_install_waits_for_admission_without_a_request(self):
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 0, result.stderr)
        operations = [json.loads(line) for line in self.log.read_text().splitlines()]
        waits = [operation for operation in operations if default_wait(operation)]
        self.assertEqual(len(waits), 1, waits)
        wait = waits[0]
        self.assertEqual(wait[wait.index('tools'):wait.index('--timeout')], ['tools', 'wait', '--require-admitted', 'default'])
        self.assertFalse([operation for operation in operations if 'reconcile' in operation])

    # Existing state, here an interrupted first apply, keeps the strict wait
    # for a requested reconcile; its confirmation is the reconcile line.
    def test_existing_state_keeps_the_strict_reconcile_wait(self):
        first, _, _, _ = self.fail_default_wait()
        self.assertIn('--require-admitted', first)
        del self.env['TEST_RECONCILE_OBSERVATION']
        self.log.write_text('')
        result = self.run_installer(True)
        self.assertEqual(result.returncode, 0, result.stderr)
        operations = [json.loads(line) for line in self.log.read_text().splitlines()]
        waits = [operation for operation in operations if default_wait(operation)]
        self.assertEqual(len(waits), 1, waits)
        self.assertEqual(waits[0][waits[0].index('tools'):waits[0].index('--timeout')], ['tools', 'reconcile', '--wait', '--require-ready', 'default'])

    # The outer work window is shorter than the 10 minute wait: the command is
    # given what is left of it, and its last observation is the saved reason.
    def test_default_wait_ends_inside_the_work_window_with_its_observation(self):
        reconcile, after, elapsed, _ = self.fail_default_wait(TEST_CLOCK_BEFORE_RECONCILE='400')
        timeout = reconcile[reconcile.index('--timeout')+1]
        self.assertRegex(timeout, r'^[0-9]+s$')
        # 720 s budget, 20 s cleanup reserve, 400 s already spent, 20 s margin.
        self.assertLessEqual(int(timeout[:-1]), 280)
        self.assertGreaterEqual(int(timeout[:-1]), 280 - int(elapsed) - 2)
        self.assertTrue(any('status' in operation for operation in after), after)

    # Near the deadline the optional diagnostics are skipped instead of
    # replacing the saved reason with the deadline message.
    def test_expired_default_diagnostics_keep_the_observation(self):
        _, after, _, _ = self.fail_default_wait(TEST_CLOCK_AFTER_RECONCILE='697')
        self.assertFalse([operation for operation in after if 'compose' in operation], after)
        self.assertFalse((self.state/'default-preparation-diagnostics.txt').exists())

    # Installer stderr may be published (hosted CI). The raw Worker state and
    # log go to a private file; stderr keeps the observation.
    def test_raw_default_diagnostics_stay_in_a_private_file(self):
        marker = 'unlisted-field-marker-1980'
        self.env.update(TEST_TOOLS_STATUS=json.dumps({'status': 'ready', 'unlisted': marker}),
                        TEST_WORKER_LOG=json.dumps({'event': 'catalog_attempt_result', 'component_id': 'github-cli', 'unlisted': marker}))
        _, _, _, result = self.fail_default_wait()
        self.assertNotIn(marker, result.stdout + result.stderr)
        self.assertIn(self.OBSERVATION, result.stderr)
        diagnostics = self.state/'default-preparation-diagnostics.txt'
        self.assertIn('Default preparation diagnostics: ' + str(diagnostics) + '\n', result.stderr)
        self.assertIn(marker, diagnostics.read_text())
        self.assertEqual(diagnostics.stat().st_mode & 0o777, 0o600)

    # Metadata, Builder and Materializer carry a nested status of their own.
    def test_tool_status_requires_the_worker_itself_ready(self):
        self.env['TEST_TOOLS_STATUS'] = '{"status":"blocked","builder":{"status":"ready"}}'
        result = self.run_installer(True)
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn('install.sh: tool builder is not ready\n', result.stderr)

    def test_registry_credentials_are_external_configuration(self):
        config=json.loads(self.config.read_text())
        auth=self.root/'external-docker-config'; auth.mkdir(); (auth/'config.json').write_text('{"auths":{}}')
        config['docker_config_dir']=str(auth); self.config.write_text(json.dumps(config))
        result=self.run_installer(True); self.assertEqual(result.returncode,0,result.stderr)
        self.assertFalse((self.state/'worker'/'docker-config'/'config.json').exists())

    def test_repeat_apply_accepts_the_previous_example_default(self):
        config = json.loads(self.config.read_text())
        config['workspace_build_cache'] = ''
        self.config.write_text(json.dumps(config))
        for _ in range(2):
            result = self.run_installer(True)
            self.assertEqual(result.returncode, 0, result.stderr)
        values = json.loads(Path(str(self.log) + '.runtime').read_text())
        self.assertNotIn('PANDBOX_WORKSPACE_BUILD_CACHE', values)

    def test_logging_is_canonical_and_repeat_apply_preserves_it(self):
        config=json.loads(self.config.read_text());config['logging']={'graylog_addr':'graylog.example.invalid:12201','environment':'fixture-v1','level':'debug'};self.config.write_text(json.dumps(config))
        self.env.update(GRAYLOG_ADDR='ambient.invalid:1',GRAYLOG_ENV='ambient')
        for _ in range(2):
            result=self.run_installer(True);self.assertEqual(result.returncode,0,result.stderr)
            report=json.loads(result.stdout.strip().splitlines()[-1])
            self.assertEqual(report['logging_mode'],'gelf_udp')
            self.assertEqual(report['logging_delivery'],'unverified')
            self.assertEqual(report['logging_environment'],'fixture-v1')
            manifest=json.loads((self.state/'installation.json').read_text())
            self.assertEqual(manifest['logging_mode'],'gelf_udp')
            self.assertEqual(manifest['logging_delivery'],'unverified')
        values=[json.loads(line) for line in Path(str(self.log)+'.logging').read_text().splitlines()]
        self.assertTrue(values);self.assertTrue(all(v=={'addr':'graylog.example.invalid:12201','environment':'fixture-v1','level':'debug'} for v in values))
        compose=(self.module/'deploy/compose.yaml').read_text()
        self.assertEqual(compose.count('GRAYLOG_ADDR: ${GRAYLOG_ADDR:-}'),2)
        self.assertEqual(compose.count('GRAYLOG_ENV: ${GRAYLOG_ENV:-}'),2)
        self.assertEqual(compose.count('PANDBOX_LOG_LEVEL: ${PANDBOX_LOG_LEVEL:-info}'),2)

    def test_logging_missing_or_empty_is_explicit_stdout_only(self):
        config=json.loads(self.config.read_text())
        for logging in [None,{}, {'graylog_addr':''}]:
            if logging is None: config.pop('logging',None)
            else: config['logging']=logging
            self.config.write_text(json.dumps(config))
            result=self.run_installer(True);self.assertEqual(result.returncode,0,result.stderr)
            report=json.loads(result.stdout.strip().splitlines()[-1])
            self.assertEqual(report['logging_mode'],'stdout_only')
            self.assertEqual(report['logging_delivery'],'not_configured')
            self.assertIn('no remote logs will be sent',result.stderr)
            values=[json.loads(line) for line in Path(str(self.log)+'.logging').read_text().splitlines()]
            self.assertTrue(values)
            self.assertTrue(all(value['level']=='info' for value in values))

    def test_http_logging_survives_repeat_apply_and_never_claims_indexing(self):
        config=json.loads(self.config.read_text())
        config['logging']={'transport':'http','endpoint':'https://graylog.example.invalid/gelf','environment':'http-fixture'}
        self.config.write_text(json.dumps(config))
        self.env.update(GRAYLOG_TRANSPORT='udp',GRAYLOG_ENDPOINT='https://ambient.invalid/gelf',GRAYLOG_OUTBOX_DIR='/ambient')
        for _ in range(2):
            result=self.run_installer(True);self.assertEqual(result.returncode,0,result.stderr)
            report=json.loads(result.stdout.strip().splitlines()[-1])
            self.assertEqual(report['logging_mode'],'gelf_http')
            self.assertEqual(report['logging_delivery'],'receiver_acceptance_pending')
            manifest=json.loads((self.state/'installation.json').read_text())
            self.assertEqual(manifest['logging_delivery'],'receiver_acceptance_pending')
            settings=(self.state/'settings.json').read_text()
            self.assertIn('https://graylog.example.invalid/gelf',settings)
            self.assertNotIn('ambient.invalid',settings)

    def test_logging_invalid_values_fail_before_state_or_mutation(self):
        original=json.loads(self.config.read_text())
        for logging in [{'graylog_addr':'http://unsafe:1'},{'graylog_addr':'host:0'},{'graylog_addr':'host:65536'},{'environment':'invalid\nvalue'},{'graylog_addr':42},{'token':'secret'},{'level':'trace'},{'level':4}, {'transport':42}, {'transport':'http','endpoint':42}, {'transport':'http','endpoint':'https://user:secret@host/gelf'}, {'transport':'http','endpoint':'https://host/gelf?secret=1'}, {'transport':'http','endpoint':''}, {'transport':'udp','endpoint':'https://host/gelf'}]:
            config=dict(original,logging=logging);self.config.write_text(json.dumps(config))
            result=self.run_installer(True);self.assertNotEqual(result.returncode,0)
            self.assertFalse(self.state.exists());self.assertEqual(self.mutations() if self.log.exists() else [],[])

    def test_source_archive_refuses_before_state_and_provider_mutation(self):
        result=self.run_installer()
        self.assertNotEqual(result.returncode,0)
        self.assertIn('source_checkout_required',result.stderr)
        self.assertIn('"stage":"source_identity"',result.stderr)
        self.assertFalse(self.state.exists())
        self.assertEqual(self.mutations(),[])

    def test_source_identity_options_reject_invalid_values_before_provider_access(self):
        cases = (
            (['--source-url', 'https://example.invalid/team/pand box'], 'invalid source identity'),
            (['--source-version', '1.2.3\nother'], 'invalid source identity'),
            (['--source-url', 'http://example.invalid/team/pandbox'], 'invalid source URL'),
            (['--source-version', '/1.2.3'], 'invalid source version'),
            (['--component-manifest', str(self.prepared), '--source-url', 'https://example.invalid/team/pandbox'],
             'source identity options require a source build'),
            (['--component-manifest', str(self.prepared), '--source-version', '1.2.3'],
             'source identity options require a source build'),
        )
        for args, reason in cases:
            with self.subTest(args=args):
                result = run_bounded(self.command + args, env=self.env)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(reason, result.stderr)
                self.assertFalse(self.state.exists())
                self.assertFalse(self.log.exists())

    def test_source_and_exported_graph_refuse_managed_tls_before_state_or_docker(self):
        config = json.loads(self.config.read_text())
        config.update(tls_mode='managed', public_url='https://example.invalid')
        self.config.write_text(json.dumps(config))
        for prepared in (False, True):
            with self.subTest(prepared=prepared):
                result = self.run_installer(prepared)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('managed_tls_unsupported', result.stderr)
                self.assertFalse(self.state.exists())
                self.assertFalse(self.log.exists())

    def capture_ingress_calls(self):
        for name, script in {'curl': 'printf "%s\\n" "$@" >>"$TEST_DOCKER_LOG.curl"',
                             'ss': 'printf "%s\\n" "$@" >>"$TEST_DOCKER_LOG.ports"',
                             'getent': 'exit 77'}.items():
            (self.bin / name).write_text('#!/bin/sh\n' + script + '\n')
            (self.bin / name).chmod(0o755)

    def assert_source_build_identity(self, args, source, version=None):
        def git(*arguments):
            return subprocess.check_output(['git', '-C', str(self.module), *arguments], env=self.env, text=True).strip()

        git('init', '--quiet')
        git('add', '.')
        git('-c', 'user.name=Installer fixture', '-c', 'user.email=installer@example.invalid',
            'commit', '--quiet', '--no-gpg-sign', '-m', 'Fixture checkout')
        revision = git('rev-parse', 'HEAD')
        self.env['TEST_SOURCE_SHA'] = revision
        if version is None:
            version = revision
        result = run_bounded(self.command + args, env=self.env)
        self.assertEqual(result.returncode, 0, result.stderr)
        builds = [args for args in map(json.loads, self.log.read_text().splitlines()) if 'build' in args]
        stamped = [args for args in builds if '--label' in args]
        self.assertEqual(len(stamped), 3, builds)
        runtime = next(args for args in builds if 'sandbox-base:' in args[args.index('-t') + 1])
        self.assertIn('SOURCE_DATE_EPOCH=0', runtime)
        self.assertNotIn(f'PANDBOX_REVISION={revision}', runtime)
        self.assertNotIn(f'PANDBOX_VERSION={version}', runtime)
        for build in stamped:
            self.assertIn(f'org.opencontainers.image.revision={revision}', build)
            self.assertIn(f'org.opencontainers.image.source={source}', build)
            self.assertIn(f'org.opencontainers.image.version={version}', build)
            self.assertIn(f'PANDBOX_SOURCE={source}', build)
            self.assertIn(f'PANDBOX_VERSION={version}', build)

    def test_source_build_uses_explicit_url_and_version(self):
        source = 'https://example.invalid/team/pandbox'
        version = '1.2.3-rc.1+build'
        config = json.loads(self.config.read_text())
        config.update(public_url='https://example.invalid', bind_address='0.0.0.0')
        self.config.write_text(json.dumps(config))
        self.capture_ingress_calls()
        args = ['--source-url', source, '--source-version', version]
        self.assert_source_build_identity(args, source, version)
        self.assert_edge_ingress()
        before = (self.state / 'installation.json').read_bytes()
        self.log.write_text('')
        self.env['TEST_EXISTING_GATEWAY'] = '1'
        result = run_bounded(self.command + args, env=self.env)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('managed_tls_unsupported', result.stderr)
        self.assertEqual(self.mutations(), [])
        self.assertEqual((self.state / 'installation.json').read_bytes(), before)
        # Once the verified old gateway is removed, the same source install
        # can resume with edge ingress without touching Caddy or its volumes.
        del self.env['TEST_EXISTING_GATEWAY']
        self.log.write_text('')
        retry = run_bounded(self.command + args, env=self.env)
        self.assertEqual(retry.returncode, 0, retry.stderr)
        self.assertEqual(json.loads(retry.stdout)['status'], 'already_configured')
        self.assertEqual((self.state / 'installation.json').read_bytes(), before)

    def test_source_build_defaults_to_unknown_source_and_git_version(self):
        self.assert_source_build_identity([], 'unknown')

    def test_prepared_archive_and_repeat_preserve_key_owner_and_engine(self):
        first=self.run_installer(True)
        self.assertEqual(first.returncode,0,first.stderr)
        key=(self.state/'secrets/pandbox_encryption_key').read_bytes()
        manifest=json.loads((self.state/'installation.json').read_text())
        self.assertEqual(manifest['manifest_version'],4)
        second=self.run_installer(True)
        self.assertEqual(second.returncode,0,second.stderr)
        self.assertEqual(key,(self.state/'secrets/pandbox_encryption_key').read_bytes())
        self.assertEqual(manifest,json.loads((self.state/'installation.json').read_text()))
        self.assertFalse((self.state/'registry').exists())
        self.assertIn('already_configured',second.stdout)

    def test_same_prepared_command_under_real_pty_needs_no_stdin_workaround(self):
        command=shlex.join(self.command+['--component-manifest',str(self.prepared)])
        result=run_bounded(['script','-q','-e','-c',command,'/dev/null'],env=dict(self.env,TERM='xterm'),stdin=subprocess.DEVNULL)
        self.assertEqual(result.returncode,0,result.stderr)
        rows=[line for line in result.stdout.splitlines() if 'already_configured' in line]
        self.assertEqual(len(rows),1,result.stdout)
        self.assertNotIn('\x1b',rows[0])
        self.assertEqual(json.loads(rows[0])['status'],'already_configured')

    def stage_public_release(self):
        inputs = self.root / 'signed-inputs'
        inputs.mkdir()
        fixture = SignedFixture(inputs, source_sha='1' * 40)
        stage = self.root / 'public-stage'
        stage.mkdir(mode=0o700)
        for platform in public_release.PLATFORMS:
            archive = stage / f'public-{platform.replace("/", "-")}.tar.gz'
            refs = fixture.manifest['platforms'][platform]['images']
            fixture.manifest['platforms'][platform] = public_package(
                ROOT, archive, fixture.version, '1' * 40, platform, refs, notices=b'Fixture notices\n')
            archive.chmod(0o600)
        manifest = encoded(fixture.manifest)
        signatures = fixture.signatures(manifest, 'old')
        public_release.protected_bytes(stage / public_release.MANIFEST_NAME, manifest)
        public_release.protected_bytes(stage / public_release.SIGNATURES_NAME, signatures)
        selected = public_release.verify_manifest(manifest, signatures, fixture.public_keys('old'), fixture.version, 'linux/amd64')
        public_release.materialize_bundle(public_release.verify_archive(selected, stage / selected.archive_name), stage / 'release')
        public_release.protected_bytes(stage / 'selection.json', encoded(dict(
            version=fixture.version, platform=selected.platform, archive=selected.archive_name,
            manifest_sha256=selected.manifest_sha256, engine_id='fixture-engine', context='fixture-context')))
        public_release.protected_bytes(stage / 'config.json', encoded(dict(
            project_name='fixture-v1', state_dir=str(self.state), public_url='https://example.invalid',
            bind_address='0.0.0.0', port=24391, bootstrap_owner='alice')))
        key = inputs / 'public.der'
        key.write_bytes(fixture.public_keys('old')[0])
        bootstrap = stage / 'bootstrap.py'
        public_bootstrap(bootstrap, [key])
        bootstrap.chmod(0o700)
        self.env.update(TEST_PUBLIC_INSTALL='1', TEST_PREREQUISITE_IDENTITY=selected.images['sandbox_prerequisites'])
        self.capture_ingress_calls()
        command = ['bash', str(stage / 'release/deploy/install.sh'), '--config-file', str(stage / 'config.json'),
                   '--output', 'json', '--component-manifest', str(stage / 'release/installer.env'),
                   '--public-release-dir', str(stage)]
        return stage, selected, command

    def assert_edge_ingress(self):
        self.assertEqual(Path(str(self.log) + '.ports').read_text().count('sport = :'), 1)
        curls = Path(str(self.log) + '.curl').read_text()
        self.assertIn('http://127.0.0.1:24391/api/v1/auth/status', curls)
        self.assertIn('--noproxy\n*\n', curls)
        self.assertNotIn('example.invalid', curls)
        operations = [json.loads(row) for row in self.log.read_text().splitlines()]
        self.assertFalse(any('public-gateway' in operation for operation in operations))
        runtime = json.loads(Path(str(self.log) + '.runtime').read_text())
        self.assertNotIn('PANDBOX_COOKIE_SECURE', runtime)
        self.assertEqual(runtime['PANDBOX_PUBLIC_ORIGIN'], 'https://example.invalid')
        self.assertFalse((self.state / 'caddy').exists())
        return operations

    def test_signed_release_refuses_managed_tls_before_state_or_docker(self):
        stage, _, command = self.stage_public_release()
        config = stage / 'config.json'
        config.write_text(json.dumps(dict(json.loads(config.read_text()), tls_mode='managed')))
        result = run_bounded(command, env=self.env)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('managed_tls_unsupported', result.stderr)
        self.assertFalse(self.state.exists())
        self.assertFalse(self.log.exists())

    def test_signed_public_apply_uses_local_readiness_preserves_identity_and_omits_gateway(self):
        stage, selected, command = self.stage_public_release()
        self.env['TEST_UNSTAMPED_BASE'] = '1'
        self.state.mkdir(mode=0o755)
        first = run_bounded(command, env=self.env)
        self.assertEqual(first.returncode, 0, first.stderr)
        first_result = json.loads(first.stdout)
        self.assertEqual(first_result['url'], 'https://example.invalid')
        self.assertEqual(first_result['temporary_password'], 'fixture-final-handoff')
        self.assertNotIn('fixture-intermediate-handoff', first.stdout + first.stderr)
        self.assertNotIn('fixture-final-handoff', first.stderr)
        operations = self.assert_edge_ingress()
        install = (self.state / 'installation.json').read_bytes()
        key = (self.state / 'secrets/pandbox_encryption_key').read_bytes()
        receipt = (self.state / 'deployment.json').read_bytes()
        identity = (self.state / 'public/manager/identity.json').read_bytes()
        self.assertEqual(json.loads(receipt)['current']['refs'], selected.images)
        self.assertEqual(json.loads(identity)['manifest_sha256'], selected.manifest_sha256)
        reconcile = next(index for index, operation in enumerate(operations) if default_wait(operation))
        socket_checks = [index for index, operation in enumerate(operations)
                         if operation[-2:] == ['environment-probe', 'check']]
        self.assertEqual(len(socket_checks), 2)
        self.assertLess(socket_checks[0], reconcile)
        self.assertLess(reconcile, socket_checks[1])
        settings = json.loads((self.state / 'settings.json').read_text())
        self.assertEqual(settings['compose']['PANDBOX_COOKIE_SECURE'], 'true')
        for path in self.state.rglob('*'):
            if path.is_file():
                self.assertNotIn(b'fixture-final-handoff', path.read_bytes(), path)
        repeat = run_bounded(command, env=self.env)
        self.assertEqual(repeat.returncode, 0, repeat.stderr)
        self.assertEqual(json.loads(repeat.stdout)['status'], 'handoff_pending')
        self.assertEqual((self.state / 'installation.json').read_bytes(), install)
        self.assertEqual((self.state / 'secrets/pandbox_encryption_key').read_bytes(), key)
        self.assertEqual((self.state / 'deployment.json').read_bytes(), receipt)
        shutil.rmtree(stage)
        self.assertEqual((self.state / 'public/manager/identity.json').read_bytes(), identity)

    def test_tampered_public_bundle_refuses_before_state_or_docker_mutations(self):
        stage, selected, command = self.stage_public_release()
        with (stage / selected.archive_name).open('ab') as archive:
            archive.write(b'tampered')
        result = run_bounded(command, env=self.env)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('archive', result.stderr)
        self.assertFalse(self.state.exists())
        self.assertFalse(self.log.exists() and self.mutations())

    def test_public_prepare_and_finish_failures_leave_first_handoff_retryable(self):
        _, selected, command = self.stage_public_release()
        python = self.bin / 'python3'
        python.write_text(f'''#!/bin/sh
if [ "${{1:-}}" = -I ] && [ "${{3:-}}" = _state ] && [ "${{4:-}}" = prepare ] && [ ! -e "$TEST_DOCKER_LOG.prepare-failed" ]; then
    mkdir -m 0700 "${{8}}/.public-install-testkill"
    (umask 077; printf '%s\n' "${{8}}" >"${{8}}/.public-install-testkill/.pandbox-public-prepare")
    mkdir -m 0700 "${{8}}/.public-install-testkill/public"
    touch "$TEST_DOCKER_LOG.prepare-failed"
    printf 'injected public prepare failure\n' >&2
    exit 1
fi
if [ "${{1:-}}" = -I ] && [ "${{3:-}}" = _state ] && [ "${{4:-}}" = finish ] && [ ! -e "$TEST_DOCKER_LOG.finish-failed" ]; then
    touch "$TEST_DOCKER_LOG.finish-failed"
    printf 'injected public finish failure\\n' >&2
    exit 1
fi
exec {shlex.quote(sys.executable)} "$@"
''')
        python.chmod(0o700)
        interrupted = run_bounded(command, env=self.env)
        self.assertNotEqual(interrupted.returncode, 0)
        self.assertIn('injected public prepare failure', interrupted.stderr)
        self.assertEqual(self.mutations(), [])
        self.assertEqual({entry.name for entry in self.state.iterdir()}, {'install.lock', '.public-install-testkill'})
        first = run_bounded(command, env=self.env)
        self.assertNotEqual(first.returncode, 0)
        self.assertIn('injected public finish failure', first.stderr)
        self.assertFalse((self.state / '.public-install-testkill').exists())
        self.assertNotIn('fixture-final-handoff', first.stdout + first.stderr)
        install = json.loads((self.state / 'installation.json').read_text())
        self.assertEqual((install['handoff_state'], install['bootstrap_generation']), ('prepared', 1))
        self.assertFalse((self.state / 'deployment.json').exists())

        retry = run_bounded(command, env=self.env)
        self.assertEqual(retry.returncode, 0, retry.stderr)
        self.assertEqual(json.loads(retry.stdout)['temporary_password'], 'fixture-final-handoff')
        install = json.loads((self.state / 'installation.json').read_text())
        self.assertEqual((install['handoff_state'], install['bootstrap_generation']), ('handed_off', 2))
        self.assertEqual(json.loads((self.state / 'deployment.json').read_text())['current']['manifest_sha256'], selected.manifest_sha256)

    def test_public_apply_rejects_a_nondedicated_state_directory(self):
        _, _, command = self.stage_public_release()
        self.state.mkdir(mode=0o755)
        unrelated = self.state / 'unrelated-service'
        unrelated.mkdir()
        result = run_bounded(command, env=self.env)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('state directory is not empty', result.stderr)
        self.assertEqual(self.state.stat().st_mode & 0o777, 0o755)
        self.assertEqual(set(self.state.iterdir()), {unrelated})
        self.assertFalse(self.log.exists() and self.mutations())

    def test_old_state_is_refused_before_mutation(self):
        self.state.mkdir();(self.state/'installation.env').write_text('MANIFEST_VERSION=3\n')
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('separate fresh V1',result.stderr)
        self.assertEqual(self.mutations(),[])
        self.assertEqual(list(self.state.iterdir()),[self.state/'installation.env'])

    def test_invalid_prepared_assets_are_refused_before_state(self):
        self.prepared.write_text(self.prepared.read_text().replace('assets_digest=','assets_digest=wrong'))
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('platform/assets',result.stderr)
        self.assertFalse(self.state.exists())
        self.assertEqual(self.mutations(),[])

    def test_low_state_capacity_refuses_before_state_and_docker_mutation(self):
        self.env['TEST_AVAILABLE_KB']='131072'
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('at least 5 GiB free disk space is required',result.stderr)
        self.assertIn('"stage":"preflight"',result.stderr)
        self.assertFalse(self.state.exists())
        self.assertEqual(self.mutations(),[])

    def test_foreign_project_refuses_before_state_or_stop(self):
        self.env['TEST_FOREIGN_PROJECT']='1'
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('unowned installation',result.stderr)
        self.assertFalse(self.state.exists())
        self.assertEqual(self.mutations(),[])

    def test_sudo_handoff_refuses_before_state_and_docker(self):
        for name,content in {
            'uname':'#!/bin/sh\necho Darwin\n',
            'id':'#!/bin/sh\necho 501\n',
            'sudo':'#!/bin/sh\nexit 1\n',
            'stat':'#!/bin/sh\ncase "$2" in %Lp) echo 600;; %u) echo 501;; *) exit 2;; esac\n'
        }.items():
            path=self.bin/name;path.write_text(content);path.chmod(0o755)
        (self.bin/'gtimeout').symlink_to(shutil.which('timeout'))
        result=self.run_installer(True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn('sudo_handoff_required',result.stderr)
        self.assertIn('sudo -v',result.stderr)
        self.assertFalse(self.state.exists())
        self.assertFalse(self.log.exists())


def run_parallel(cases):
    # Each case owns its temporary tree, environment dictionary and fake Docker
    # log. No real Engine or shared installation is used by these contracts.
    def run(case):
        result = unittest.TestResult()
        case.run(result)
        return result
    combined = unittest.TestResult()
    with ThreadPoolExecutor(max_workers=2) as pool:
        for result in pool.map(run, cases):
            combined.testsRun += result.testsRun
            for field in ('errors', 'failures', 'skipped', 'expectedFailures', 'unexpectedSuccesses'):
                getattr(combined, field).extend(getattr(result, field))
    return combined


if __name__=='__main__':
    if sys.argv[1:] == ['--parallel']:
        started = time.monotonic()
        result = run_parallel(unittest.defaultTestLoader.loadTestsFromTestCase(InstallerBoundaries))
        for case, detail in result.errors + result.failures:
            print(str(case) + '\n' + detail, file=sys.stderr)
        print(f'Ran {result.testsRun} installer contracts with two workers in {time.monotonic()-started:.3f}s', file=sys.stderr)
        print('OK' if result.wasSuccessful() else 'FAILED', file=sys.stderr)
        sys.exit(0 if result.wasSuccessful() else 1)
    unittest.main()
