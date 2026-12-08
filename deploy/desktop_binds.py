"""Prove Docker Desktop aliases for protected worker binds in live snapshots."""
import json
from pathlib import Path, PurePosixPath
import sys

from update_diagnostics import CommandFailure, Refusal


DOCKER_SOCKET = '/var/run/docker.sock'
DESKTOP_SOCKET_ALIAS = '/run/host-services/docker.proxy.sock'
DESKTOP_DIRECTORY_PREFIX = '/host_mnt'
CONTEXT_HOST_FORMAT = '{{json .Endpoints.docker.Host}}'
SOCKET_ENGINE_QUERY = '''
const request = require('node:http').get({
  socketPath: '/var/run/docker.sock', path: '/info', agent: false,
  signal: AbortSignal.timeout(2000)
}, response => {
  if (response.statusCode !== 200) { process.exitCode = 1; response.resume(); return; }
  let body = '';
  response.setEncoding('utf8');
  response.on('data', chunk => {
    body += chunk;
    if (body.length > 1048576) request.destroy(new Error('response too large'));
  });
  response.on('end', () => {
    try {
      const id = JSON.parse(body).ID;
      if (typeof id !== 'string' || !id) throw new Error('invalid Engine ID');
      process.stdout.write(JSON.stringify(id));
    } catch { process.exitCode = 1; }
  });
  response.on('error', () => { process.exitCode = 1; });
});
request.on('error', () => { process.exitCode = 1; });
'''


def canonical_source(source):
    return (isinstance(source, str) and source.startswith('/') and not source.startswith('//')
            and source != '/' and '\x00' not in source and ':' not in source
            and str(PurePosixPath(source)) == source and '..' not in PurePosixPath(source).parts)


def desktop_source(source):
    return isinstance(source, str) and (source == DESKTOP_DIRECTORY_PREFIX
        or source.startswith(DESKTOP_DIRECTORY_PREFIX + '/') or source.startswith('/run/host-services/'))


def local_desktop(engine, installation):
    if sys.platform != 'darwin' or engine.context != installation['docker_context']:
        return False
    endpoint = json.loads(engine.call(['context', 'inspect', '--format', CONTEXT_HOST_FORMAT, engine.context], timeout=5))
    socket = Path.home() / '.docker/run/docker.sock'
    if not socket.is_socket():
        return False
    if endpoint != 'unix://' + str(socket):
        try:
            if endpoint != 'unix://' + DOCKER_SOCKET or not socket.samefile(DOCKER_SOCKET):
                return False
        except OSError:
            return False
    info = json.loads(engine.call(['info', '--format', '{{json .}}'], timeout=5))
    return (info.get('OperatingSystem') == 'Docker Desktop' and info.get('OSType') == 'linux'
            and info.get('ID') == installation['engine_id']
            and engine.identity() == (installation['engine_id'], installation['platform']))


def worker_socket_command(worker_id):
    return ['exec', '--env', 'NODE_OPTIONS=', '--env', 'NODE_V8_COVERAGE=', '--env',
            'NODE_DISABLE_COMPILE_CACHE=1', worker_id, '/usr/bin/node', '-e', SOCKET_ENGINE_QUERY]


def requested_binds(worker, target):
    host = worker.get('HostConfig') or {}
    found = []
    for entry in host.get('Binds') or ():
        source, _, destination = entry.rpartition(':')
        mode = ''
        if destination != target:
            mode = destination
            source, _, destination = source.rpartition(':')
        if destination == target:
            flags = mode.split(',')
            valid = canonical_source(source) and not ('ro' in flags and 'rw' in flags)
            found.append((source, 'ro' not in flags) if valid else None)
    for entry in host.get('Mounts') or ():
        if entry.get('Target') == target:
            read_only = entry.get('ReadOnly', False)
            found.append((entry.get('Source'), not read_only)
                         if entry.get('Type') == 'bind' and isinstance(read_only, bool) else None)
    return found


def matching_render(volumes, target, saved):
    items = [entry for entry in volumes if entry.get('target') == target]
    return (len(items) == 1 and items[0].get('type') == 'bind'
            and items[0].get('source') == saved['Source']
            and items[0].get('read_only', False) is (not saved['RW']))


def inspect_worker_socket(engine, worker):
    return json.loads(engine.call(worker_socket_command(worker['Id']), timeout=5))


class SocketAliasProof:
    """Remember proof within one updater run, for an intentionally stopped worker."""
    def __init__(self):
        self.identity = None

    def verify(self, engine, installation, worker, proxy, expected_proxy_id, *, fresh=False):
        expected = installation['engine_id'], installation['platform'], engine.context
        if self.identity == expected and not fresh:
            return True
        state = worker['State']
        if state.get('Running') is True and not state.get('Restarting'):
            try:
                observed = inspect_worker_socket(engine, worker)
            except CommandFailure:
                if fresh:
                    return False  # The worker can exit between inspect and exec.
                self.verify_proxy(engine, expected[0], proxy, expected_proxy_id)
            else:
                if observed != expected[0]:
                    self.identity = None
                    raise Refusal('worker socket selected another Engine', code='worker_bind_drift')
        else:
            stopped = (state.get('Running') is False and not state.get('Restarting')
                       and state.get('Status') in ('created', 'exited'))
            if fresh and not stopped:
                return False
            if self.identity != expected:
                self.verify_proxy(engine, expected[0], proxy, expected_proxy_id)
        self.identity = expected
        return True

    def verify_proxy(self, engine, engine_id, proxy, expected_proxy_id):
        mounts = [item for item in proxy.get('Mounts', ()) if item.get('Destination') == DOCKER_SOCKET]
        if (not expected_proxy_id or proxy.get('Id') != expected_proxy_id or not proxy.get('State', {}).get('Running')
                or len(mounts) != 1 or mounts[0].get('Type') != 'bind' or mounts[0].get('RW') is not False
                or mounts[0].get('Source') != DESKTOP_SOCKET_ALIAS
                or requested_binds(proxy, DOCKER_SOCKET) != [(DESKTOP_SOCKET_ALIAS, False)]):
            raise Refusal('stopped worker socket lacks an independent Engine proof', code='worker_bind_drift')
        command = ['exec', proxy['Id'], 'wget', '-Y', 'off', '-q', '-O', '-', 'http://127.0.0.1:2375/info']
        if json.loads(engine.call(command, timeout=5)).get('ID') != engine_id:
            raise Refusal('socket proxy selected another Engine', code='worker_bind_drift')


def normalize_worker_binds(worker, saved_binds, render_graphs, prove_desktop):
    """Check the exact bind translation before applying the caller's socket proof."""
    observed = {}
    replacements = {}
    for target, saved in saved_binds.items():
        mounts = [item for item in worker.get('Mounts', ()) if item.get('Destination') == target]
        if (len(mounts) != 1 or saved.get('Destination') != target or saved.get('Type') != 'bind'
                or not isinstance(saved.get('Source'), str) or not saved['Source']
                or not isinstance(saved.get('RW'), bool) or mounts[0].get('Type') != 'bind'
                or mounts[0].get('RW') is not saved['RW']):
            raise Refusal('protected worker bind shape changed', code='worker_bind_drift')
        observed[target] = mounts[0]
        if mounts[0].get('Source') != saved.get('Source'):
            replacements[target] = saved
    if not replacements:
        return worker

    if not prove_desktop():
        raise Refusal('worker bind translation is not proven on this Engine', code='worker_bind_drift')
    rendered_graphs = render_graphs()
    if not rendered_graphs:
        raise Refusal('worker bind translation has no verified Compose render', code='worker_bind_drift')
    volumes = [graph['services']['tool-worker'].get('volumes', ()) for graph in rendered_graphs]
    for target, saved in saved_binds.items():
        source = saved.get('Source')
        actual = observed[target].get('Source')
        if (not canonical_source(target) or not canonical_source(source) or desktop_source(source)
                or not all(matching_render(items, target, saved) for items in volumes)
                or requested_binds(worker, target) != [(actual, saved['RW'])]):
            raise Refusal('worker bind request or render differs from the observation', code='worker_bind_drift')
        if target not in replacements:
            continue
        expected = DESKTOP_DIRECTORY_PREFIX + source
        if target == DOCKER_SOCKET:
            if source != DOCKER_SOCKET:
                raise Refusal('worker socket source is not supported', code='worker_bind_drift')
            expected = DESKTOP_SOCKET_ALIAS
        if actual != expected:
            raise Refusal('worker bind is not the exact Desktop alias', code='worker_bind_drift')
    return dict(worker, Mounts=[dict(item, Source=replacements[item['Destination']]['Source'])
                               if item.get('Destination') in replacements else item for item in worker['Mounts']])
